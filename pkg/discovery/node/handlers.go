package node

import (
	"encoding/json"
	"errors"
	"net"
	"slices"
	"strings"
	"time"

	log "github.com/sirupsen/logrus"

	"github.com/nexusriot/rezoagwe/pkg/discovery/model"
	pb "github.com/nexusriot/rezoagwe/pkg/proto"
	"github.com/nexusriot/rezoagwe/pkg/transport"
)

// packetLoop authenticates and dispatches inbound datagrams.
func (n *Node) packetLoop() {
	packets := n.tr.Packets()
	for {
		select {
		case <-n.stop:
			return
		case pkt, ok := <-packets:
			if !ok {
				return
			}
			n.handlePacket(pkt.From, pkt.Data)
		}
	}
}

// handlePacket authenticates one datagram. from is the source address the
// transport observed, which is generally *not* the address the sender
// advertises: a peer is keyed by the host:port it tells the cluster about, and
// its packets arrive from a resolved IP and an ephemeral-looking source.
//
// Received traffic is therefore attributed to the address the body claims,
// falling back to the source when there is none. Keying it on the source
// instead left every peer's receive count at zero on any network where the
// advertised address is a hostname — which then read, to the diagnostics, as
// "this peer never answered".
func (n *Node) handlePacket(from string, frame []byte) {
	src := model.NormalizeAddr(from)
	f, err := n.codec.Open(frame)
	kind, body := f.Kind, f.Body
	if err != nil {
		n.reject(src, f, err)
		return
	}
	claimed := senderOf(body)
	// A chat line names its author, who may not be the peer that sent it.
	if kind == pb.KindChat {
		n.codec.Heard(src, f)
	} else {
		n.heard(src, claimed, f)
	}
	attribution := src
	if claimed != "" {
		attribution = model.NormalizeAddr(claimed)
	}
	n.Metrics.RecvFrom(attribution, kind, len(frame))
	// A roster only ever comes from a rendezvous service, which is not a peer
	// and never will be. Noting it first keeps the configured seed out of the
	// strangers list when the roster arrives by datagram — the fallback path,
	// taken whenever the stream exchange cannot be made.
	if kind == pb.KindBootstrapRoster {
		n.noteRendezvous(src)
	}
	if kind == pb.KindRendezvous {
		n.handleRendezvous(src, f)
		return
	}
	if !n.admit(f, claimed) {
		return
	}
	n.noteStranger(src, claimed)
	n.dispatch(kind, body)
}

// heard records which form of packet a peer uses, under the address it is known
// by.
func (n *Node) heard(src, claimed string, f pb.Frame) {
	if claimed != "" {
		src = model.NormalizeAddr(claimed)
	}
	n.codec.Heard(src, f)
}

// reject counts a packet that could not be opened. src is empty for a stream.
func (n *Node) reject(src string, f pb.Frame, err error) {
	switch {
	case errors.Is(err, pb.ErrTwin):
		return // the message arrived; this is its other form
	case errors.Is(err, pb.ErrOldSession):
		// The next greeting tells its sender this node's new key.
		n.Metrics.OldSessionDrops.Add(1)
		log.Debugf("drop packet from %q: %s", src, err)
		return
	case errors.Is(err, pb.ErrUnencrypted):
		// Genuine, so the body can say who needs upgrading.
		n.Metrics.UnencryptedDrops.Add(1)
		n.heard(src, senderOf(f.Body), f)
		return
	case errors.Is(err, pb.ErrBadMAC):
		n.Metrics.AuthFailures.Add(1)
	case errors.Is(err, pb.ErrReplay):
		n.Metrics.ReplayDrops.Add(1)
	case errors.Is(err, pb.ErrClockSkew):
		n.Metrics.SkewDrops.Add(1)
	default:
		n.Metrics.MalformedDrops.Add(1)
	}
	log.Debugf("drop packet from %q: %s", src, err)
	if src != "" {
		// Nothing in it can be trusted, so there is nothing to attribute it to
		// but where it came from.
		n.Metrics.RejectedFrom(src)
		n.noteStranger(src, "")
	}
}

// senderOf reads the address a body claims to come from. Almost every message
// carries one — "from" on the protocol messages, "sender" on chat — and it is
// the address the cluster knows the peer by. Protocol code trusts the body over
// the transport for exactly this reason (see transport.Packet).
func senderOf(body []byte) string {
	var v struct {
		From   string `json:"from"`
		Sender string `json:"sender"`
	}
	// A field of the wrong type is skipped, and must not hide the other: whoever
	// handles the body may never look at it.
	_ = json.Unmarshal(body, &v)
	if v.From != "" {
		return v.From
	}
	return v.Sender
}

func (n *Node) dispatch(kind pb.MessageKind, body []byte) {
	switch kind {
	case pb.KindKV:
		n.handleKV(body)
	case pb.KindKVBatch, pb.KindTyped:
		n.handleKVBatch(body)
	case pb.KindTree:
		n.handleTree(body)
	case pb.KindChat:
		n.handleChat(body)
	case pb.KindDirectMessage:
		n.handleDirectMessage(body)
	case pb.KindStateRequest:
		n.handleStateRequest(body)
	case pb.KindStateResponse:
		n.handleStateResponse(body)
	case pb.KindPeerGossip:
		n.handlePeerGossip(body)
	case pb.KindHello:
		n.handleHello(body)
	case pb.KindMembers:
		n.handleMembers(body)
	case pb.KindKeys:
		n.handleKeys(body)
	case pb.KindGoodbye:
		n.handleGoodbye(body)
	case pb.KindDigest:
		n.handleDigest(body)
	case pb.KindPullRequest:
		n.handlePullRequest(body)
	case pb.KindFingerprint:
		n.handleFingerprint(body)
	case pb.KindFingerprintReply:
		n.handleFingerprintReply(body)
	case pb.KindChatPull:
		n.handleChatPull(body)
	case pb.KindChatBacklog:
		n.handleChatBacklog(body)
	case pb.KindBootstrapRoster:
		n.handleBootstrapRoster(body)
	default:
		n.Metrics.MalformedDrops.Add(1)
		log.Debugf("unknown kind: %d", kind)
	}
}

func (n *Node) unmarshal(body []byte, v interface{}) bool {
	if err := json.Unmarshal(body, v); err != nil {
		n.Metrics.MalformedDrops.Add(1)
		log.Debugf("unmarshal: %s", err)
		return false
	}
	return true
}

// applyRemote merges one remote update, counting and narrating the outcome.
// A rejected update is not an error — it is a conflict that last-write-wins
// resolved — but it is invisible without the activity feed, which is exactly
// when replication bugs hide.
func (n *Node) applyRemote(u pb.KVUpdate) bool {
	applied, refused := n.merge(u)
	if applied {
		n.Metrics.KVApplied.Add(1)
		who := n.Model.WriterName(u.Version.Node)
		if u.Action == pb.KVDelete {
			n.logActivity("%s deleted %s (v%d)", who, preview(u.Key), u.Version.Counter)
		} else {
			n.logActivity("%s set %s = %s (v%d)", who, preview(u.Key), preview(pb.RenderTyped(u.Type, u.Value)), u.Version.Counter)
		}
		return true
	}
	// "Stale" and "refused" are not the same event and must not share a
	// counter. A node at its key limit used to narrate every entry it would
	// never hold as "ignored stale", for keys it had never seen, while its
	// diagnostics reported it healthy — the one node in the cluster that could
	// not converge was the one claiming nothing was wrong.
	if refused != nil {
		if !errors.Is(refused, ErrUnproven) {
			n.Metrics.KVRefused.Add(1)
		}
		n.logActivity("refused %s for %s (v%d from %s): %s",
			u.Action, u.Key, u.Version.Counter, n.Model.WriterName(u.Version.Node), refused)
		return false
	}
	n.Metrics.KVRejectedStale.Add(1)
	n.logActivity("ignored stale %s for %s (v%d from %s)",
		u.Action, u.Key, u.Version.Counter, n.Model.WriterName(u.Version.Node))
	return false
}

func (n *Node) handleKV(body []byte) {
	var u pb.KVUpdate
	if !n.unmarshal(body, &u) {
		return
	}
	if n.applyRemote(u) {
		n.ev.KVChanged()
	}
}

func (n *Node) handleKVBatch(body []byte) {
	var b pb.KVBatch
	if !n.unmarshal(body, &b) {
		return
	}
	changed := false
	for _, u := range b.Updates {
		if n.applyRemote(u) {
			changed = true
		}
	}
	if changed {
		n.ev.KVChanged()
	}
}

func (n *Node) handleChat(body []byte) {
	var m pb.ChatMessage
	if !n.unmarshal(body, &m) {
		return
	}
	if !n.authentic(m) {
		return
	}
	n.Model.TouchPeer(m.Sender)
	if m.Nick != "" {
		n.Model.SetNick(m.Sender, m.Nick)
	}
	if !n.acceptChat(m) {
		return
	}
	n.relayChat(m)
	// Learn about a chat sender we did not know as a peer.
	if n.Model.AddPeer(m.Sender) {
		n.announceJoin(m.Sender, m.Nick)
		n.ev.PeersChanged()
		n.send(m.Sender, pb.KindHello, n.helloMessage())
	}
}

// acceptChat runs one broadcast past the sequence tracker and appends it if it
// is new, reporting whether it was.
//
// A duplicate is dropped rather than appended. That matters more now than it
// did: re-delivering a line is exactly what the repair path does, so without
// this the cure would put a second copy of every recovered line on screen.
func (n *Node) acceptChat(m pb.ChatMessage) bool {
	// Nothing legitimate ever delivers this node its own broadcast: it appends
	// its own lines on send, and no peer echoes them back. A message claiming
	// to be ours is therefore either a bug or a forgery, and taking it is how
	// one bad line spreads — it lands in *our* log, is handed out in every
	// state snapshot afterwards, and every node that syncs seeds its
	// high-water mark for us from it. A single forged sequence then silences
	// this node across the whole cluster. Measured: one datagram, and three
	// peers stopped hearing the author entirely.
	if m.Node != "" && m.Node == n.Model.NodeID {
		n.Metrics.ChatSelfAttributed.Add(1)
		return false
	}
	if m.Node == "" && m.Sender != "" && m.Sender == n.cfg.AdvertiseAddr {
		n.Metrics.ChatSelfAttributed.Add(1)
		return false
	}
	before := n.chatGaps.outstanding()
	recovered := false
	switch n.chatGaps.Observe(m) {
	case chatDuplicate:
		n.Metrics.ChatDuplicates.Add(1)
		return false
	case chatFilledGap:
		n.Metrics.ChatRecovered.Add(1)
		recovered = true
	default:
		if grew := n.chatGaps.outstanding() - before; grew > 0 {
			n.Metrics.ChatGapsFound.Add(uint64(grew))
		}
	}
	kind := pb.ChatMsg
	if m.Action {
		kind = pb.ChatAction
	}
	e := pb.ChatEntry{
		TS:     m.TS,
		Sender: m.Sender,
		Nick:   m.Nick,
		Text:   m.Text,
		Kind:   kind,
		Seq:    m.Seq,
		Node:   m.Node,
		Key:    m.Key,
		Sig:    m.Sig,
	}
	if recovered {
		// Back where it belongs, not at the bottom: a repaired line is older
		// than everything that followed it.
		if e.TS == 0 {
			e.TS = time.Now().Unix()
		}
		n.Model.InsertChat(e)
		n.ev.ChatChanged()
		return true
	}
	n.appendChat(e)
	return true
}

// handleChatPull answers a peer asking for lines it never received: ours, or
// signed ones of an author it cannot get them from.
func (n *Node) handleChatPull(body []byte) {
	var req pb.ChatPull
	if !n.unmarshal(body, &req) {
		return
	}
	if req.From == "" || len(req.Seqs) == 0 {
		return
	}
	if len(req.Seqs) > pb.MaxChatPull {
		req.Seqs = req.Seqs[:pb.MaxChatPull]
	}
	if req.Author != "" && req.Author != n.Model.NodeID {
		n.answerForAuthor(req)
		return
	}
	entries, gone := n.Model.OwnChat(n.cfg.AdvertiseAddr, n.Model.NodeID, req.Seqs)
	reply := pb.ChatBacklog{From: n.cfg.AdvertiseAddr, Unavailable: gone}
	for _, e := range entries {
		m := e.Message()
		m.Node = n.Model.NodeID
		n.Members.Identity().SignChat(&m)
		reply.Messages = append(reply.Messages, m)
	}
	n.Metrics.ChatPullsServed.Add(1)
	n.send(req.From, pb.KindChatBacklog, reply)
}

// handleChatBacklog folds a backlog into the log, and records what the author
// said it can no longer supply.
func (n *Node) handleChatBacklog(body []byte) {
	var reply pb.ChatBacklog
	if !n.unmarshal(body, &reply) {
		return
	}
	if reply.Author != "" {
		n.takeForAuthor(reply)
		return
	}
	for _, m := range reply.Messages {
		if !n.authentic(m) {
			continue
		}
		// A repair repairs; it never introduces. Anything in a backlog that
		// this node is not already waiting for from this peer is dropped: see
		// chatTracker.Expecting for what accepting it costs.
		if !n.chatGaps.Expecting(authorOf(m), reply.From, m.Seq) {
			n.Metrics.ChatUnsolicited.Add(1)
			n.logActivity("ignored an unasked-for chat line in a backlog from %s",
				n.Model.NickOf(reply.From))
			continue
		}
		n.acceptChat(m)
	}
	if len(reply.Unavailable) > 0 {
		n.chatGaps.MarkUnavailable(reply.From, reply.Unavailable)
		n.logActivity("%s can no longer supply %d chat line(s) this node missed",
			n.Model.NickOf(reply.From), len(reply.Unavailable))
	}
}

func (n *Node) handleDirectMessage(body []byte) {
	var m pb.ChatMessage
	if !n.unmarshal(body, &m) {
		return
	}
	n.Model.TouchPeer(m.Sender)
	if m.Nick != "" {
		n.Model.SetNick(m.Sender, m.Nick)
	}
	n.appendChat(pb.ChatEntry{
		TS:     m.TS,
		Sender: m.Sender,
		Nick:   m.Nick,
		Text:   m.Text,
		Kind:   pb.ChatDirect,
		To:     n.cfg.AdvertiseAddr,
	})
}

func (n *Node) handleStateRequest(body []byte) {
	var req pb.StateRequest
	if !n.unmarshal(body, &req) {
		return
	}
	n.Model.TouchPeer(req.From)
	if !n.maySend(req.From, pb.KindStateResponse) {
		return
	}
	// The datagram path has to stay inside one packet, so it ships a bounded
	// slice of the store. A peer that used the stream path gets everything.
	n.Metrics.StateSyncOut.Add(1)
	if req.Session != "" {
		n.codec.LearnSession(model.NormalizeAddr(req.From), req.Session)
	}
	n.send(req.From, pb.KindStateResponse, n.stateResponse(req.Have, datagramSyncLimit))
}

func (n *Node) handleStateResponse(body []byte) {
	var resp pb.StateResponse
	if !n.unmarshal(body, &resp) {
		return
	}
	n.mergeState(resp)
}

// stateTally is what a state answer brought, over all of its parts.
type stateTally struct {
	parts, entries, applied, unproven int
}

func (n *Node) mergeState(resp pb.StateResponse) {
	var got stateTally
	n.takeState(resp, &got)
	n.finishState(got)
}

// takeState merges one part of a peer snapshot under last-write-wins rather than
// overwriting, so a local edit made before the sync arrived is not clobbered by
// a stale value from the responder.
func (n *Node) takeState(resp pb.StateResponse, got *stateTally) {
	got.parts++
	got.entries += len(resp.KV) + len(resp.Typed)
	applied := got.applied
	for _, u := range append(resp.KV, resp.Typed...) {
		ok, refused := n.merge(u)
		switch {
		case ok:
			n.Metrics.KVApplied.Add(1)
			got.applied++
		case errors.Is(refused, ErrUnproven):
			got.unproven++
		case refused != nil:
			n.Metrics.KVRefused.Add(1)
		default:
			n.Metrics.KVRejectedStale.Add(1)
		}
	}
	if n.Members.Managed() {
		resp.Chat = slices.DeleteFunc(resp.Chat, func(e pb.ChatEntry) bool { return !n.provenLine(e) })
	}
	if len(resp.Chat) > 0 {
		n.Model.PrependChat(resp.Chat)
		// A snapshot delivers history in bulk rather than line by line, so the
		// tracker has to be told what it contains — otherwise this node keeps
		// asking the author for lines it is now holding.
		n.chatGaps.Seed(resp.Chat)
		n.Model.CheckChatSeq(resp.Chat)
		n.ev.ChatChanged()
	}
	if got.applied > applied {
		n.ev.KVChanged()
	}
}

func (n *Node) finishState(got stateTally) {
	if got.parts > 0 {
		n.Metrics.StateSyncIn.Add(1)
	}
	if got.unproven > 0 {
		n.logActivity("state sync: refused %d entr%s that no member who may write there signed", got.unproven, plural(got.unproven))
	}
	if got.applied > 0 {
		n.logActivity("state sync merged %d entries", got.entries)
	}
}

func (n *Node) handlePeerGossip(body []byte) {
	var g pb.PeerGossip
	if !n.unmarshal(body, &g) {
		return
	}
	n.Model.TouchPeer(g.From)
	if g.Nick != "" {
		n.Model.SetNick(g.From, g.Nick)
	}
	if g.ID != "" {
		n.Model.SetNodeID(g.ID, g.From)
	}
	n.Model.RecordPeerView(g.From, g.Peers)
	changed := false
	if n.Model.AddPeer(g.From) {
		changed = true
		n.announceJoin(g.From, g.Nick)
		n.send(g.From, pb.KindHello, n.helloMessage())
	}
	for _, p := range g.Peers {
		if n.Model.AddPeer(p) {
			changed = true
			n.announceJoin(p, n.Model.NickOf(p))
			n.send(p, pb.KindHello, n.helloMessage())
		}
	}
	if changed {
		n.ev.PeersChanged()
	}
}

func (n *Node) handleHello(body []byte) {
	var h pb.Hello
	if !n.unmarshal(body, &h) {
		return
	}
	n.limitsMu.Lock()
	if h.Limits != nil {
		n.peerLimits[h.From] = *h.Limits
	} else {
		delete(n.peerLimits, h.From)
	}
	n.peerLists[h.From] = h.Members
	caps := make(map[string]bool, len(h.Caps))
	for _, c := range h.Caps {
		caps[c] = true
	}
	n.peerCaps[h.From] = caps
	n.peerTrees[h.From] = slices.Contains(h.Caps, pb.CapTree)
	n.limitsMu.Unlock()
	if n.codec.LearnSession(model.NormalizeAddr(h.From), h.Session) {
		// Until it has this node's, what it sends is only as safe as the shared key.
		defer n.send(h.From, pb.KindHello, n.helloMessage())
	}
	if slices.Contains(h.Caps, pb.CapSealed) {
		n.codec.Understands(model.NormalizeAddr(h.From))
	}
	if slices.Contains(h.Caps, pb.CapSigned) {
		n.codec.UnderstandsSigned(model.NormalizeAddr(h.From))
	}
	if at := model.NormalizeAddr(h.From); n.Members.Managed() {
		session := h.Session
		if !slices.Contains(h.Caps, pb.CapKeys) {
			session = "" // it would not know what to do with one
		}
		n.compareKeys(h.From, n.Members.MemberAt(at), h.Key, session)
		if ours := n.keyState(); h.Key != nil && (ours == nil || ours.Seq < h.Key.Seq) {
			defer n.send(h.From, pb.KindHello, n.helloMessage()) // which asks for it
		}
	}
	n.offerMembers(h)
	n.Model.TouchPeer(h.From)
	if h.Nick != "" {
		n.Model.SetNick(h.From, h.Nick)
	}
	if h.ID != "" {
		n.Model.SetNodeID(h.ID, h.From)
	}
	// The heartbeat says how far this author's own numbering has got, which is
	// how a quiet peer's lines become recoverable at all: without it the
	// baseline waits for them to speak, and anything they said before that is
	// neither delivered nor reported.
	author := h.ID
	if author == "" {
		author = h.From
	}
	before := n.chatGaps.outstanding()
	n.chatGaps.Announce(author, h.From, h.ChatSeq)
	if grew := n.chatGaps.outstanding() - before; grew > 0 {
		n.Metrics.ChatGapsFound.Add(uint64(grew))
	}
	if n.Model.AddPeer(h.From) {
		n.announceJoin(h.From, h.Nick)
		n.ev.PeersChanged()
	}
}

// handleGoodbye drops a peer that announced a clean shutdown. The nick is
// resolved before removal (RemovePeer forgets it) so the "left" line renders
// the same way an eviction would.
func (n *Node) handleGoodbye(body []byte) {
	var g pb.Goodbye
	if !n.unmarshal(body, &g) {
		return
	}
	n.codec.LearnSession(model.NormalizeAddr(g.From), "") // its key is gone with it
	if !n.Model.HasPeer(g.From) {
		return
	}
	nick := g.Nick
	if nick == "" {
		nick = n.Model.NickOf(g.From)
	}
	n.Model.RemovePeer(g.From)
	n.forgetPeerCursor(g.From)
	n.announceLeave(g.From, nick)
	n.ev.PeersChanged()
}

func (n *Node) handleBootstrapRoster(body []byte) {
	var roster pb.BootstrapRoster
	if !n.unmarshal(body, &roster) {
		return
	}
	n.refusedMu.Lock()
	n.refused = roster.Refused
	n.refusedMu.Unlock()
	n.applyRoster(roster)
}

// streamLoop serves inbound reliable streams. A stream carries exactly one
// request frame and one response frame, which is all state sync needs and
// keeps the connection short-lived.
func (n *Node) streamLoop() {
	streams := n.tr.Streams()
	for {
		select {
		case <-n.stop:
			return
		case conn, ok := <-streams:
			if !ok {
				return
			}
			if !n.streams.TryAcquire() {
				n.Metrics.StreamErrors.Add(1)
				log.Debugf("refuse stream from %s: %d already open", conn.RemoteAddr(), transport.MaxInboundStreams)
				conn.Close()
				continue
			}
			go func() {
				defer n.streams.Release()
				n.serveStream(conn)
			}()
		}
	}
}

func (n *Node) serveStream(conn net.Conn) {
	defer conn.Close()

	frame, err := transport.ReadFrameFrom(conn, streamTimeout)
	if err != nil {
		n.Metrics.StreamErrors.Add(1)
		log.Debugf("read stream frame: %s", err)
		return
	}
	if n.serveInvitation(conn, frame) {
		return
	}
	f, err := n.codec.Open(frame)
	if err != nil {
		n.reject("", f, err)
		return
	}
	kind, body := f.Kind, f.Body
	if kind != pb.KindChat {
		n.heard("", senderOf(body), f)
	}
	n.Metrics.Recv(kind, len(frame))
	if !n.admit(f, senderOf(body)) {
		return
	}

	switch kind {
	case pb.KindStateRequest:
		var req pb.StateRequest
		if !n.unmarshal(body, &req) {
			return
		}
		n.Model.TouchPeer(req.From)
		if !n.maySend(req.From, pb.KindStateResponse) {
			return // a read-only node's copy is nobody's source
		}
		n.Metrics.StateSyncOut.Add(1)
		f.AnswerTo(req.Session)
		n.serveState(req, func(resp pb.StateResponse) bool { return n.replyTo(conn, f, pb.KindStateResponse, resp) })
	case pb.KindConfirm:
		var req pb.Confirm
		if n.unmarshal(body, &req) {
			n.replyTo(conn, f, pb.KindConfirmed, n.confirmFor(req, f.Member))
		}
	case pb.KindFingerprint:
		var req pb.Fingerprint
		if !n.unmarshal(body, &req) {
			return
		}
		n.Model.TouchPeer(req.From)
		// A stream has no datagram ceiling, so this is where a request that
		// named buckets gets the keys in them answered.
		n.replyTo(conn, f, pb.KindFingerprintReply, n.fingerprintResponse(req))
	default:
		// Everything else belongs on the datagram path.
		n.dispatch(kind, body)
	}
}

// replyTo writes one frame of an answer, in the form the request came in. A
// large one has a deadline that follows its size.
func (n *Node) replyTo(conn net.Conn, req pb.Frame, kind pb.MessageKind, v any) bool {
	resp, err := n.codec.Message(kind, v).Reply(req)
	if err != nil {
		log.Errorf("encode %s: %s", kind, err)
		return false
	}
	if err := transport.WriteFrameTo(conn, streamTimeout, resp); err != nil {
		n.Metrics.StreamErrors.Add(1)
		log.Debugf("write %s: %s", kind, err)
		return false
	}
	n.Metrics.Sent(kind, len(resp))
	return true
}

// preview renders a key or a value for a one-line activity entry.
//
// A key and a value are both arbitrary UTF-8. A newline in either one breaks
// the line in two in every pane that shows it, so one entry reads as two — and
// slicing by byte rather than by rune cuts a multi-byte character in half.
// Both were only ever applied to the value, and only the length half of it.
func preview(v string) string {
	const max = 40
	v = pb.DescribeValue(v)
	v = strings.ReplaceAll(v, "\n", " ⏎ ")
	v = strings.ReplaceAll(v, "\r", "")
	v = strings.ReplaceAll(v, "\t", " ")
	r := []rune(v)
	if len(r) > max {
		return string(r[:max-3]) + "..."
	}
	return v
}
