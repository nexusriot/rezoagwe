package node

import (
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/nexusriot/rezoagwe/pkg/discovery/model"
	pb "github.com/nexusriot/rezoagwe/pkg/proto"
)

// A write is done as soon as this node has it, and reaches the others a moment
// later. Whoever wants to know that it would survive this node asks its peers to
// save it and to say so. That is no vote: two parts of a cluster that do not see
// each other can each confirm another value.

const (
	// DefaultConfirmTimeout is how long peers get to answer, MaxConfirmTimeout the
	// longest a caller may give them.
	DefaultConfirmTimeout = 5 * time.Second
	MaxConfirmTimeout     = time.Minute
	// confirmRetry is the pause before a peer that could not be reached is asked
	// again.
	confirmRetry = 500 * time.Millisecond
)

// PeerCopy is what one peer said about a value.
type PeerCopy struct {
	Addr string `json:"addr"`
	Nick string `json:"nick,omitempty"`
	// State is one of the pb.Confirm… values, or empty when it has not said.
	State string `json:"state,omitempty"`
	// Reason says why it does not count.
	Reason string `json:"reason,omitempty"`

	id string
}

// Confirmation says who has saved a value.
type Confirmation struct {
	Key     string `json:"key"`
	Version string `json:"version"`
	// Wanted is how many other nodes had to save it; 0 is all of them.
	Wanted    int  `json:"wanted"`
	Confirmed int  `json:"confirmed"`
	OK        bool `json:"ok"`
	// Synced says that only copies that survive a power cut counted.
	Synced bool `json:"synced,omitempty"`
	// Superseded means that a peer already had something newer for the key.
	Superseded bool       `json:"superseded,omitempty"`
	Peers      []PeerCopy `json:"peers"`
}

func (c Confirmation) String() string {
	s := fmt.Sprintf("%d other node(s) saved it", c.Confirmed)
	if c.Wanted > 0 && !c.OK {
		s = fmt.Sprintf("%d of %d other node(s) saved it", c.Confirmed, c.Wanted)
	}
	for _, p := range c.Peers {
		name := p.Nick
		if name == "" {
			name = p.Addr
		}
		what := p.State
		if p.Reason != "" {
			what = p.Reason
		}
		s += fmt.Sprintf("; %s: %s", preview(name), what)
	}
	return s
}

// ConfirmOptions say when a value counts as confirmed.
type ConfirmOptions struct {
	// Copies is how many other nodes have to save it, 0 for all that there are.
	Copies int
	// Synced asks for copies that survive a power cut, which needs journal-sync
	// or disk-sync there.
	Synced  bool
	Timeout time.Duration
}

// ConfirmKey has peers save what this node holds for a key. False means that
// there is nothing.
func (n *Node) ConfirmKey(key string, opt ConfirmOptions) (Confirmation, bool) {
	held := n.Model.Store.UpdatesFor([]string{key})
	if len(held) == 0 {
		return Confirmation{}, false
	}
	return n.Confirm(held[0], opt), true
}

// Confirm has peers save an update, and returns once enough of them did, all
// have answered, or the time is up.
func (n *Node) Confirm(u pb.KVUpdate, opt ConfirmOptions) Confirmation {
	if opt.Timeout <= 0 {
		opt.Timeout = DefaultConfirmTimeout
	}
	opt.Timeout = min(opt.Timeout, MaxConfirmTimeout)
	deadline := time.Now().Add(opt.Timeout)
	peers := n.Model.GetNodes()
	sort.Strings(peers)
	out := Confirmation{Key: u.Key, Version: formatVersion(u.Version), Wanted: opt.Copies, Synced: opt.Synced, Peers: make([]PeerCopy, len(peers))}
	type answer struct {
		i int
		c PeerCopy
	}
	answers := make(chan answer, len(peers))
	done := make(chan struct{})
	defer close(done)
	for i, addr := range peers {
		out.Peers[i] = PeerCopy{Addr: addr, Nick: n.Model.NickOf(addr), Reason: "no answer in time"}
		go func() { answers <- answer{i, n.askConfirm(addr, u, deadline, done)} }()
	}
	counted := map[string]bool{n.Model.NodeID: true}
	enough := func() bool { return opt.Copies > 0 && out.Confirmed >= opt.Copies }
	timer := time.NewTimer(opt.Timeout)
	defer timer.Stop()
	for waiting := len(peers); waiting > 0 && !enough(); waiting-- {
		select {
		case <-timer.C:
			waiting = 0
		case <-n.stop:
			waiting = 0
		case a := <-answers:
			a.c.Addr, a.c.Nick = peers[a.i], out.Peers[a.i].Nick
			saved := a.c.State == pb.ConfirmSynced || a.c.State == pb.ConfirmSaved && !opt.Synced
			switch {
			case saved && counted[a.c.id]:
				a.c.Reason = "the same node under another address"
			case saved:
				counted[a.c.id] = true
				out.Confirmed++
			case a.c.State == pb.ConfirmSaved:
				a.c.Reason = "saved, but it would not survive a power cut there"
			case a.c.State == pb.ConfirmMemory:
				a.c.Reason = "it keeps nothing on disk"
			case a.c.State == pb.ConfirmSuperseded:
				a.c.Reason = "it has a newer value for the key"
				out.Superseded = true
			}
			out.Peers[a.i] = a.c
		}
	}
	out.OK = enough() || opt.Copies == 0 && len(peers) > 0 && out.Confirmed == len(peers)
	if out.OK {
		n.Metrics.ConfirmOK.Add(1)
	} else {
		n.Metrics.ConfirmFailed.Add(1)
	}
	return out
}

func (n *Node) askConfirm(addr string, u pb.KVUpdate, deadline time.Time, done <-chan struct{}) PeerCopy {
	if known, can := n.peerCan(addr, pb.CapConfirm); known && !can {
		return PeerCopy{Reason: "its version cannot confirm"}
	}
	if !n.maySend(addr, pb.KindConfirm) {
		return PeerCopy{Reason: "no approved member is known there"}
	}
	for {
		c, err := n.askConfirmOnce(addr, u, time.Until(deadline))
		if err == nil {
			return c
		}
		select {
		case <-done:
		case <-n.stop:
		case <-time.After(confirmRetry):
			if time.Until(deadline) > 0 {
				continue
			}
		}
		return PeerCopy{Reason: "not reached: " + err.Error()}
	}
}

func (n *Node) askConfirmOnce(addr string, u pb.KVUpdate, timeout time.Duration) (PeerCopy, error) {
	f, err := n.roundTrip(addr, pb.KindConfirm, pb.Confirm{From: n.cfg.AdvertiseAddr, Update: u}, max(timeout, time.Millisecond), nil)
	if err != nil {
		return PeerCopy{}, err
	}
	if f.Kind != pb.KindConfirmed || !n.admit(f, "") {
		return PeerCopy{}, errors.New("the answer is not from a member")
	}
	var r pb.Confirmed
	if err := json.Unmarshal(f.Body, &r); err != nil {
		return PeerCopy{}, err
	}
	c := PeerCopy{State: r.State, id: r.ID}
	if r.State == pb.ConfirmRefused {
		c.Reason = "it refused: " + preview(r.Reason)
	}
	if n.Members.Managed() {
		c.id = f.Member // which it cannot make up
	}
	return c, nil
}

// confirmFor takes an update for a peer and saves it.
func (n *Node) confirmFor(req pb.Confirm, member string) pb.Confirmed {
	out := pb.Confirmed{From: n.cfg.AdvertiseAddr, ID: n.Model.NodeID, State: pb.ConfirmRefused}
	n.Model.TouchPeer(req.From)
	n.Metrics.ConfirmServed.Add(1)
	if n.Members.CheckWrite() != nil {
		out.Reason = "it is read-only, so nobody could get the value back from it"
		return out
	}
	u := req.Update
	if n.Model.Store.Wants(u) {
		if n.Members.Managed() && !n.Members.MayWrite(member) {
			out.Reason = "the sender is read-only"
			return out
		}
		if n.applyRemote(u) {
			n.ev.KVChanged()
		}
	}
	switch n.Model.Store.Holds(u) {
	case model.HoldsOther:
		out.State = pb.ConfirmSuperseded
		return out
	case model.HoldsNot:
		if _, err := n.merge(u); err != nil {
			out.Reason = err.Error()
		} else {
			out.Reason = "it holds another value under the same version"
		}
		return out
	}
	synced, err := n.Model.SaveNow()
	switch {
	case errors.Is(err, model.ErrNotPersistent):
		out.State = pb.ConfirmMemory
	case err != nil:
		out.Reason = "it could not save it: " + err.Error()
	case synced:
		out.State = pb.ConfirmSynced
	default:
		out.State = pb.ConfirmSaved
	}
	return out
}

// peerCan reports whether a peer said it has an optional feature, and whether it
// has said anything yet.
func (n *Node) peerCan(addr, feature string) (known, can bool) {
	n.limitsMu.Lock()
	defer n.limitsMu.Unlock()
	caps, known := n.peerCaps[addr]
	return known, caps[feature]
}
