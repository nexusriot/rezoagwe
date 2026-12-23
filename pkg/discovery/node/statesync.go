package node

import (
	"sync"
	"time"

	log "github.com/sirupsen/logrus"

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

// stateResponse builds a snapshot for a joining peer. A limit of 0 means "the
// whole store", which is only safe on the stream path.
func (n *Node) stateResponse(limit int) pb.StateResponse {
	updates := n.Model.Store.Updates()
	if limit > 0 && len(updates) > limit {
		updates = updates[:limit]
	}
	resp := pb.StateResponse{Chat: lastChat(n.Model.ChatLog(), stateSyncChatLines), KV: []pb.KVUpdate{}}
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

// requestStateFromPeers pulls the snapshots of a few random peers and merges
// them. One peer's snapshot carries that peer's gaps; what several hold between
// them carries far fewer, and merging is safe in any order.
//
// The pulls run at once, so a peer that does not answer costs the join its
// timeout and not the state the others would have given it.
func (n *Node) requestStateFromPeers() {
	peers := n.Model.GetNodes()
	n.rndMu.Lock()
	n.rnd.Shuffle(len(peers), func(i, j int) { peers[i], peers[j] = peers[j], peers[i] })
	n.rndMu.Unlock()
	var wg sync.WaitGroup
	for _, peer := range peers[:min(len(peers), stateSyncPeers)] {
		wg.Add(1)
		go func() {
			defer wg.Done()
			n.requestStateFrom(peer)
		}()
	}
	wg.Wait()
}

// requestStateFrom pulls a peer's snapshot, preferring the stream path so the
// response is not capped by the datagram size. A store or chat history larger
// than a datagram used to sync as nothing at all: the send simply failed.
func (n *Node) requestStateFrom(peer string) {
	started := time.Now()
	req := pb.StateRequest{From: n.cfg.AdvertiseAddr}
	if n.exchangeStream(peer, pb.KindStateRequest, req) {
		n.Metrics.StateSync.Observe(time.Since(started))
		return
	}
	// The datagram fallback is fire-and-forget, so there is no round trip to
	// time: the response arrives later on the packet loop. Timing the send
	// would record a number that means nothing.
	n.send(peer, pb.KindStateRequest, req)
}

// exchangeStream performs one framed request/response round trip and reports
// whether it succeeded.
func (n *Node) exchangeStream(peer string, kind pb.MessageKind, v interface{}) bool {
	started := time.Now()
	defer func() { n.Metrics.StreamExchange.Observe(time.Since(started)) }()
	conn, err := n.tr.Dial(peer)
	if err != nil {
		log.Debugf("stream dial %s: %s", peer, err)
		return false
	}
	defer conn.Close()

	pkt, err := n.codec.Encode(kind, v)
	if err != nil {
		log.Errorf("encode %s: %s", kind, err)
		return false
	}
	if err := transport.WriteFrameTo(conn, streamTimeout, pkt); err != nil {
		n.Metrics.StreamErrors.Add(1)
		return false
	}
	n.Metrics.Sent(kind, len(pkt))

	// The reply to a state request is a whole store, so the read deadline has
	// to be set from the size on the wire rather than guessed beforehand.
	frame, err := transport.ReadFrameFrom(conn, streamTimeout)
	if err != nil {
		n.Metrics.StreamErrors.Add(1)
		log.Debugf("stream read from %s: %s", peer, err)
		return false
	}
	respKind, body, err := n.codec.Decode(frame)
	if err != nil {
		n.Metrics.AuthFailures.Add(1)
		return false
	}
	n.Metrics.Recv(respKind, len(frame))
	n.dispatch(respKind, body)
	return true
}

// registerWithBootstrap announces this node to every configured seed. Several
// seeds mean the rendezvous service is no longer a single point of failure for
// joiners.
func (n *Node) registerWithBootstrap() {
	reg := pb.BootstrapRegister{From: n.cfg.AdvertiseAddr, Nick: n.Model.Nick()}
	for _, seed := range n.cfg.BootstrapAddrs {
		if seed == "" {
			continue
		}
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
