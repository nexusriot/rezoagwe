package node

import (
	"errors"
	"fmt"
	"net"
	"sync"
	"time"

	log "github.com/sirupsen/logrus"

	"github.com/nexusriot/rezoagwe/pkg/discovery/model"
	pb "github.com/nexusriot/rezoagwe/pkg/proto"
	"github.com/nexusriot/rezoagwe/pkg/transport"
)

const (
	// streamTimeout bounds a whole request/response exchange on a stream.
	streamTimeout = 10 * time.Second
	// datagramSyncLimit caps the entries in a state response that has to fit in
	// one datagram. The stream path has no such limit — this only applies when
	// a peer could not be reached over a stream.
	datagramSyncLimit = 200
	// stateSyncChatLines caps how much chat history a joiner is given.
	stateSyncChatLines = 200
)

// stateResponse builds a snapshot for a joining peer, without what its summary
// shows it has. A limit of 0 means "all of it", which is only safe on the
// stream path.
func (n *Node) stateResponse(have string, limit int) pb.StateResponse {
	updates := n.provable(n.Model.Store.UpdatesBeyond(have))
	if limit > 0 && len(updates) > limit {
		updates = updates[:limit]
	}
	resp := stateOf(updates)
	resp.Chat = lastChat(n.Model.ChatLog(), stateSyncChatLines)
	return resp
}

func stateOf(updates []pb.KVUpdate) pb.StateResponse {
	resp := pb.StateResponse{KV: []pb.KVUpdate{}}
	for _, u := range updates {
		if u.Type != "" {
			resp.Typed = append(resp.Typed, u)
		} else {
			resp.KV = append(resp.KV, u)
		}
	}
	return resp
}

// lastChat returns the newest n entries a joiner may see.
//
// Direct messages are stripped: they live in the same log as public chat, and
// handing a joining node someone else's private conversation because it asked
// for history would be a quiet privacy leak.
func lastChat(entries []pb.ChatEntry, n int) []pb.ChatEntry {
	out := make([]pb.ChatEntry, 0, len(entries))
	for _, e := range entries {
		if e.Kind == pb.ChatDirect {
			continue
		}
		out = append(out, e)
	}
	if len(out) <= n {
		return out
	}
	return out[len(out)-n:]
}

// stateSyncPeers is how many peers a joining node pulls from.
const stateSyncPeers = 3

// stateSyncStagger is how long a joiner waits for one peer's answer before it
// also asks the next.
const stateSyncStagger = 2 * time.Second

// requestStateFromPeers pulls the snapshots of a few random peers and merges
// them. One peer's snapshot carries that peer's gaps; what several hold between
// them carries far fewer, and merging is safe in any order.
//
// They are asked in turn, because each request says what the joiner holds by
// then: the first peer sends the store and the others only what it lacked. One
// from which nothing has come for stateSyncStagger holds up the next no longer.
func (n *Node) requestStateFromPeers() {
	peers := n.Model.GetNodes()
	n.rndMu.Lock()
	n.rnd.Shuffle(len(peers), func(i, j int) { peers[i], peers[j] = peers[j], peers[i] })
	n.rndMu.Unlock()
	var wg sync.WaitGroup
	for _, peer := range peers[:min(len(peers), stateSyncPeers)] {
		wg.Add(1)
		done, progress := make(chan struct{}), make(chan struct{}, 1)
		go func() {
			defer wg.Done()
			defer close(done)
			n.requestStateFrom(peer, progress)
		}()
		quiet := time.NewTimer(stateSyncStagger)
		for waiting := true; waiting; {
			select {
			case <-progress:
				quiet.Reset(stateSyncStagger)
				continue
			case <-done:
			case <-n.stop:
			case <-quiet.C:
			}
			waiting = false
		}
		quiet.Stop()
	}
	wg.Wait()
}

// requestStateFrom pulls a peer's snapshot, preferring the stream path so the
// response is not capped by the datagram size. A store or chat history larger
// than a datagram used to sync as nothing at all: the send simply failed.
// progress is told of every part that arrives.
func (n *Node) requestStateFrom(peer string, progress chan<- struct{}) {
	started := time.Now()
	req := pb.StateRequest{From: n.cfg.AdvertiseAddr, Have: n.Model.Store.TreeSummary(pb.TreeDepth), Chunks: true, Session: n.codec.SessionKey()}
	req.ChatLines, req.ChatSince = n.Model.WantedChat()
	var got stateTally
	more := false
	_, err := n.roundTrip(peer, pb.KindStateRequest, req, streamTimeout, func(f pb.Frame) bool {
		more = false
		if !n.admit(f, "") {
			return false
		}
		if f.Kind != pb.KindStateResponse {
			n.dispatch(f.Kind, f.Body)
			return false
		}
		var resp pb.StateResponse
		if !n.unmarshal(f.Body, &resp) {
			return false
		}
		n.takeState(resp, &got)
		select {
		case progress <- struct{}{}:
		default:
		}
		// An empty part that is not the last would let a peer keep this up.
		more = resp.More && len(resp.KV)+len(resp.Typed)+len(resp.Chat) > 0
		return more
	})
	n.Metrics.StreamExchange.Observe(time.Since(started))
	n.finishState(got)
	if got.parts > 0 {
		// What a broken transfer brought is kept, and the next request, to this
		// peer or another, says so.
		if err != nil || more {
			n.logActivity("state sync from %s broke off after %d entries: %v", n.peerName(peer), got.entries, err)
			return
		}
		n.Model.GotChatHistory()
		n.Metrics.StateSync.Observe(time.Since(started))
		return
	}
	if err == nil {
		return
	}
	log.Debugf("state request to %s: %s", peer, err)
	// The datagram fallback is fire-and-forget, so there is no round trip to
	// time: the response arrives later on the packet loop. Timing the send
	// would record a number that means nothing.
	req = pb.StateRequest{From: req.From, Have: n.Model.Store.TreeSummary(2), Session: req.Session} // deeper would not fit a datagram
	n.send(peer, pb.KindStateRequest, req)
}

// serveState answers a state request on a stream. A joiner that reads parts gets
// parts; to any other the whole store has to go in one frame.
func (n *Node) serveState(req pb.StateRequest, reply func(pb.StateResponse) bool) {
	if !req.Chunks {
		reply(n.stateResponse(req.Have, 0))
		return
	}
	keys := n.Model.Store.KeysBeyond(req.Have)
	chat := n.Model.SharedChat(req.ChatSince, min(req.ChatLines, pb.MaxChatHistory))
	for {
		updates, covered := n.Model.Store.UpdatesUpTo(keys, pb.StateChunkEntries, pb.StateChunkBytes)
		keys = keys[covered:]
		resp := stateOf(n.provable(updates))
		if len(keys) == 0 {
			taken, size := 0, 0
			for taken < len(chat) && taken < pb.StateChunkEntries && size < pb.StateChunkBytes {
				size += len(chat[taken].Text) + 300
				taken++
			}
			resp.Chat, chat = chat[:taken], chat[taken:]
		}
		resp.More = len(keys) > 0 || len(chat) > 0
		if resp.More && len(resp.KV)+len(resp.Typed)+len(resp.Chat) == 0 {
			continue // none of these keys can be passed on
		}
		if !reply(resp) || !resp.More {
			return
		}
	}
}

// exchangeStream performs one framed request/response round trip and reports
// whether it succeeded.
func (n *Node) exchangeStream(peer string, kind pb.MessageKind, v interface{}) bool {
	started := time.Now()
	defer func() { n.Metrics.StreamExchange.Observe(time.Since(started)) }()
	// The reply to a state request is a whole store, so the read deadline has
	// to be set from the size on the wire rather than guessed beforehand.
	f, err := n.roundTrip(peer, kind, v, streamTimeout, nil)
	if err != nil {
		log.Debugf("%s exchange with %s: %s", kind, peer, err)
		return false
	}
	if !n.admit(f, "") {
		return false
	}
	n.dispatch(f.Kind, f.Body)
	return true
}

// roundTrip sends a request over a stream and reads the answer. A peer that may
// be from before encryption hangs up on an encrypted request, and is then asked
// again in the form it knows.
//
// An answer in several frames is read with next, which is given each of them and
// says whether there is another. An error then means that it broke off.
func (n *Node) roundTrip(peer string, kind pb.MessageKind, v interface{}, timeout time.Duration, next func(pb.Frame) bool) (pb.Frame, error) {
	pkts, err := n.codec.Message(kind, v).Frames(model.NormalizeAddr(peer))
	if err != nil {
		return pb.Frame{}, err
	}
	err = errors.New("nothing to send")
	for i, pkt := range pkts {
		conn, dialErr := n.tr.Dial(peer)
		if dialErr != nil {
			return pb.Frame{}, dialErr
		}
		var f pb.Frame
		f, err = n.ask(conn, kind, pkt, timeout)
		if err == nil {
			n.codec.Heard(model.NormalizeAddr(peer), f)
			for next != nil && next(f) {
				if f, err = n.readAnswer(conn, timeout); err != nil {
					n.Metrics.StreamErrors.Add(1)
					break
				}
			}
			conn.Close()
			return f, err
		}
		conn.Close()
		if i == len(pkts)-1 && !errors.Is(err, errNotOpened) {
			n.Metrics.StreamErrors.Add(1)
		}
	}
	return pb.Frame{}, err
}

var errNotOpened = errors.New("answer refused")

func (n *Node) ask(conn net.Conn, kind pb.MessageKind, pkt []byte, timeout time.Duration) (pb.Frame, error) {
	if err := transport.WriteFrameTo(conn, timeout, pkt); err != nil {
		return pb.Frame{}, err
	}
	n.Metrics.Sent(kind, len(pkt))
	return n.readAnswer(conn, timeout)
}

func (n *Node) readAnswer(conn net.Conn, timeout time.Duration) (pb.Frame, error) {
	frame, err := transport.ReadFrameFrom(conn, timeout)
	if err != nil {
		return pb.Frame{}, err
	}
	f, err := n.codec.Open(frame)
	if err != nil {
		n.reject("", f, err) // counts it
		return f, fmt.Errorf("%w: %w", errNotOpened, err)
	}
	n.Metrics.Recv(f.Kind, len(frame))
	return f, nil
}

// registerWithBootstrap announces this node to every configured seed. Several
// seeds mean the rendezvous service is no longer a single point of failure for
// joiners.
func (n *Node) registerWithBootstrap() {
	reg := pb.BootstrapRegister{From: n.cfg.AdvertiseAddr, Nick: n.Model.Nick()}
	if n.Members.Managed() {
		reg.Members, reg.Key = n.Members.Hash(), n.keyState()
	}
	for _, seed := range n.cfg.BootstrapAddrs {
		if seed == "" {
			continue
		}
		reg.Seed = seed
		n.send(seed, pb.KindBootstrapRegister, reg)
	}
}

// discoverFromBootstrap asks the seeds for the roster. The stream path is tried
// first (an unbounded roster), and the datagram path is the fallback — its
// reply arrives asynchronously through the normal packet loop, so a dead
// bootstrap can never stall startup.
func (n *Node) discoverFromBootstrap() {
	req := pb.BootstrapDiscover{From: n.cfg.AdvertiseAddr}
	for _, seed := range n.cfg.BootstrapAddrs {
		if seed == "" {
			continue
		}
		if n.exchangeStream(seed, pb.KindBootstrapDiscover, req) {
			return
		}
	}
	for _, seed := range n.cfg.BootstrapAddrs {
		if seed == "" {
			continue
		}
		n.send(seed, pb.KindBootstrapDiscover, req)
	}
}

// applyRoster adopts the peers a bootstrap reported.
//
// Learning a peer here is announced like learning one any other way. Eviction
// always announces a departure, so a roster entry adopted in silence and never
// heard from produced a "left" for a node that had never been seen to join —
// which reads as a node leaving twice.
func (n *Node) applyRoster(roster pb.BootstrapRoster) {
	n.recordSeenAt(roster.SeenAt)
	learned := false
	for _, p := range roster.Peers {
		if p.Nick != "" {
			n.Model.SetNick(p.Addr, p.Nick)
		}
		if n.Model.AddPeer(p.Addr) {
			learned = true
			n.announceJoin(p.Addr, n.Model.NickOf(p.Addr))
		}
	}
	if !learned {
		return
	}
	n.ev.PeersChanged()
	n.helloAllPeers()
	n.requestStateFromPeers()
}
