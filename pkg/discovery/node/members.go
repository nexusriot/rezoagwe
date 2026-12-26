package node

import (
	"cmp"
	"encoding/json"
	"errors"
	"slices"

	log "github.com/sirupsen/logrus"

	"github.com/nexusriot/rezoagwe/pkg/discovery/model"
	"github.com/nexusriot/rezoagwe/pkg/members"
	pb "github.com/nexusriot/rezoagwe/pkg/proto"
)

// Every frame says which member sent it, and with administrators set (-admin)
// this file decides what that member may do. What a member passes on for others
// (repairs, state, chat history) is taken on that member's word; what they send
// as their own has to be their own.

// openMembers loads this node's key and the member list.
func openMembers(cfg Config, m *model.Model) (*members.List, error) {
	path := ""
	if cfg.DataPath != "" {
		path = cfg.DataPath + ".members"
	}
	list, err := members.Open(members.Config{
		Path: path, Vault: cfg.Vault, Cluster: cfg.Cluster, Admins: cfg.Admins, Node: m.NodeID, Nick: m.Nick(),
		PSK: cfg.PSK,
	})
	if err == nil && list.Managed() && cfg.AllowUnencrypted {
		return nil, errors.New("-admin and -allow-unencrypted exclude each other: nodes from before encryption cannot prove who they are")
	}
	return list, err
}

// admit decides whether an opened frame is acted on. claimed is the address its
// body gives.
func (n *Node) admit(f pb.Frame, claimed string) bool {
	switch f.Kind {
	case pb.KindMembers, // proves itself
		pb.KindBootstrapRoster, pb.KindBootstrapRegister, pb.KindBootstrapDiscover: // from a rendezvous, which only knows addresses
		return true
	}
	n.Members.Learn(f.Member, f.Public)
	addr := model.NormalizeAddr(claimed)
	if !n.Members.Managed() {
		if f.Member != "" && f.Kind != pb.KindChat && claimed != "" {
			n.Members.At(addr, f.Member) // only to show who is where
		}
		return true
	}
	refuse := func(why string) bool {
		n.Metrics.MemberDrops.Add(1)
		log.Debugf("refuse %s from %s (member %q): %s", f.Kind, claimed, f.Member, why)
		return false
	}
	impostor := func(why string) bool {
		n.Metrics.MemberImpostors.Add(1)
		n.logActivity("refused a %s from %s: member %s %s", f.Kind, preview(claimed), f.Member, why)
		return refuse(why)
	}
	role := n.Members.Role(f.Member)
	if f.Member == "" || role == "" || role == pb.RoleRemoved || role == pb.RoleRendezvous {
		if f.Kind == pb.KindHello {
			n.meet(f, role)
		}
		return refuse("not a member")
	}
	// Who sent it is known. What it says about that has to agree.
	if f.Kind != pb.KindChat && claimed != "" && !n.Members.At(addr, f.Member) {
		return impostor("claims the address of another")
	}
	switch f.Kind {
	case pb.KindHello, pb.KindPeerGossip:
		var id struct{ ID string }
		if json.Unmarshal(f.Body, &id) == nil && !n.Members.Claim(id.ID, f.Member) {
			return impostor("claims the node id of another")
		}
	case pb.KindKV:
		var u struct{ Version pb.Version }
		if json.Unmarshal(f.Body, &u) == nil && !n.Members.Claim(u.Version.Node, f.Member) {
			return impostor("writes as another")
		}
	}
	switch f.Kind {
	case pb.KindKV, pb.KindKVBatch, pb.KindTyped, pb.KindStateResponse:
		if !n.Members.MayWrite(f.Member) {
			return refuse("read-only")
		}
	}
	return true
}

// authentic reports whether a chat line is by the member whose node id it bears.
// It may have come through others.
func (n *Node) authentic(m pb.ChatMessage) bool {
	if !n.Members.Managed() {
		return true
	}
	author := m.Author()
	if author != "" && n.Members.Belongs(author) && m.Node != "" && n.Members.Claim(m.Node, author) {
		return true
	}
	n.Metrics.MemberDrops.Add(1)
	return false
}

// meet answers a greeting from somebody who does not belong, or not yet.
func (n *Node) meet(f pb.Frame, role string) {
	var h pb.Hello
	if json.Unmarshal(f.Body, &h) != nil || h.From == "" {
		return
	}
	if f.Member == "" {
		// It does not sign because it does not know that this node reads that.
		for _, c := range h.Caps {
			if c == pb.CapSigned {
				n.send(h.From, pb.KindHello, n.helloMessage())
				return
			}
		}
		return
	}
	if role == "" && n.codec.Replaced(f.Key) {
		return // that key was changed to keep somebody out: it is no introduction
	}
	if role == "" && n.Members.Wait(members.Waiting{Member: f.Member, Nick: h.Nick, Node: h.ID, Addr: h.From}) {
		n.logActivity("%s (%s) asks to join: member %s", preview(h.Nick), h.From, f.Member)
		n.ev.PeersChanged()
	}
	n.offerMembers(h)
}

// offerMembers sends the list to a peer that has another.
func (n *Node) offerMembers(h pb.Hello) {
	if m := n.Members.Offer(model.NormalizeAddr(h.From), h); m != nil {
		m.From = n.cfg.AdvertiseAddr
		n.send(h.From, pb.KindMembers, *m)
	}
}

// unchecking are the members that have no administrators set. They take part, and
// let in whoever has the pre-shared key.
func (n *Node) unchecking() []string {
	if !n.Members.Managed() {
		return nil
	}
	var out []string
	peers := n.Model.GetNodes()
	n.limitsMu.Lock()
	defer n.limitsMu.Unlock()
	for _, addr := range peers {
		if list, heard := n.peerLists[addr]; heard && list == "" {
			out = append(out, addr)
		}
	}
	slices.Sort(out)
	return out
}

func (n *Node) handleMembers(body []byte) {
	var m pb.Members
	if !n.unmarshal(body, &m) {
		return
	}
	before := n.Members.SelfRole()
	changed, err := n.Members.Merge(m.Records)
	ruled, ruleErr := n.Members.MergeRules(m.Rules)
	private, privateErr := n.Members.MergePrivate(m.Private)
	err = cmp.Or(err, ruleErr, privateErr)
	if private {
		n.logActivity("who can read private values changed")
		if !changed && !ruled {
			n.broadcast(pb.KindMembers, n.memberList())
			n.helloAllPeers()
		}
		n.ev.PeersChanged()
		n.ev.KVChanged() // some can be read now, or no longer
	}
	if ruled {
		n.rulesChanged()
		n.logActivity("the write rules changed")
		if !changed {
			n.broadcast(pb.KindMembers, n.memberList())
			n.helloAllPeers()
			n.ev.PeersChanged()
		}
	}
	if err != nil {
		n.logActivity("the member list could not be saved: %s", err)
	}
	if changed {
		n.membersChanged(before)
		if m.From != "" {
			n.send(m.From, pb.KindHello, n.helloMessage()) // it may be nobody's peer yet
		}
	}
}

// membersChanged acts on a new list and passes it on.
func (n *Node) membersChanged(before string) {
	for _, addr := range n.Model.GetNodes() {
		if m := n.Members.MemberAt(model.NormalizeAddr(addr)); m != "" && n.Members.Role(m) == pb.RoleRemoved {
			nick := n.Model.NickOf(addr)
			n.send(addr, pb.KindMembers, pb.Members{From: n.cfg.AdvertiseAddr, Records: n.Members.Only(m)})
			n.Model.RemovePeer(addr)
			n.forgetPeerCursor(addr)
			n.announceLeave(addr, nick)
		}
	}
	n.broadcast(pb.KindMembers, n.memberList())
	role := n.Members.SelfRole()
	if role != before {
		switch role {
		case pb.RoleRemoved:
			n.system("an administrator removed this node from the cluster")
		case pb.RoleReader:
			n.system("this node is a read-only member of the cluster")
		case pb.RoleWriter:
			n.system("this node is a member of the cluster")
		}
	}
	n.helloAllPeers()
	if before == "" || before == pb.RoleRemoved {
		go n.requestStateFromPeers() // it dials peers, and this may be the packet loop
	}
	n.ev.PeersChanged()
}

// SetMember gives a member a role. Only an administrator's node can, and other
// nodes follow within seconds.
func (n *Node) SetMember(member, role string) (pb.MemberRecord, error) {
	var addr string
	before := n.Members.SelfRole()
	overview := n.Members.Overview()
	r, err := n.Members.Decide(member, role)
	if err != nil {
		return r, err
	}
	for _, w := range overview.Waiting {
		if w.Member == r.Member {
			addr = w.Addr
		}
	}
	name := r.Nick
	if name == "" {
		name = "member"
	}
	n.logActivity("%s %s is now: %s", preview(name), r.Member, r.Role)
	n.membersChanged(before)
	if r.Role == pb.RoleRemoved {
		n.dropReader(r.Member) // now that it is nobody's peer any more
	}
	if addr != "" {
		// It is nobody's peer yet, and hears of this now instead of at its next hello.
		n.send(addr, pb.KindMembers, n.memberList())
		n.send(addr, pb.KindHello, n.helloMessage())
	}
	return r, nil
}

// maySend keeps what the cluster holds from addresses no member was heard at.
// Requests may go out: the answer says who gave it.
func (n *Node) maySend(addr string, kind pb.MessageKind) bool {
	if !n.Members.Managed() {
		return true
	}
	switch kind {
	case pb.KindHello, pb.KindGoodbye, pb.KindMembers, pb.KindStateRequest, pb.KindFingerprint,
		pb.KindBootstrapRegister, pb.KindBootstrapDiscover:
		return true
	case pb.KindKV, pb.KindKVBatch, pb.KindTyped, pb.KindStateResponse:
		if !n.Members.MayWrite(n.Members.Identity().Member()) {
			return false // everybody would refuse it
		}
	}
	return n.Members.Trusted(model.NormalizeAddr(addr))
}
