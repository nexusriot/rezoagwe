package node

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/nexusriot/rezoagwe/pkg/discovery/model"
	pb "github.com/nexusriot/rezoagwe/pkg/proto"
)

// ReadersReport is what choosing the readers of a prefix did.
type ReadersReport struct {
	Prefix  string   `json:"prefix"`
	Readers []string `json:"readers"`
	Off     bool     `json:"off,omitempty"`
	// Rewritten is how many values this node encrypted, encrypted anew or decrypted.
	Rewritten int `json:"rewritten"`
	// Typed are the counters, sets and maps under the prefix, which everybody can
	// go on reading.
	Typed int `json:"typed"`
	// Failed counts values that are still stored as before, and Failure explains the
	// first of them.
	Failed  int    `json:"failed"`
	Failure string `json:"failure,omitempty"`
}

// String says it in a sentence or two.
func (r ReadersReport) String() string {
	s := fmt.Sprintf("%q is private: %d value(s) encrypted", r.Prefix, r.Rewritten)
	if r.Off {
		s = fmt.Sprintf("%q is not private any more: %d value(s) decrypted", r.Prefix, r.Rewritten)
	}
	if r.Typed > 0 {
		s += fmt.Sprintf("; %d counter(s), sets or maps there stay readable for everybody", r.Typed)
	}
	if r.Failed > 0 {
		s += fmt.Sprintf("; %d value(s) stay as they were, first %s", r.Failed, r.Failure)
	}
	return s
}

func (r *ReadersReport) fail(key string, err error) {
	if r.Failed++; r.Failure == "" {
		r.Failure = fmt.Sprintf("%s: %s", preview(key), err)
	}
}

// SetReaders decides who can read the values under a prefix (members.List.SetReaders)
// and rewrites those that are there, so that the decision holds for them too. What
// somebody read or kept before, nobody can take back.
func (n *Node) SetReaders(prefix string, readers []string, off bool) (ReadersReport, error) {
	r, err := n.Members.SetReaders(prefix, readers, off)
	if err != nil {
		return ReadersReport{}, err
	}
	if off {
		n.logActivity("values under %q are not private any more", preview(prefix))
	} else {
		n.logActivity("only %s can read values under %q", n.Members.ReadersOf(r), preview(prefix))
	}
	out := n.privateChanged(prefix)
	out.Prefix, out.Readers, out.Off = r.Prefix, r.Readers, r.Off
	return out, nil
}

// privateChanged tells the others of a rule made here and rewrites the values.
func (n *Node) privateChanged(prefix string) ReadersReport {
	// The rule goes first: a reader could not read the values without it.
	n.broadcast(pb.KindMembers, n.memberList())
	n.helloAllPeers()
	out := n.reseal(prefix)
	n.ev.PeersChanged()
	n.ev.KVChanged()
	return out
}

func (n *Node) reseal(prefix string) (out ReadersReport) {
	var done []string
	keys := n.Model.Store.Unlike(func(u pb.KVUpdate) bool {
		return u.Action == pb.KVDelete || !strings.HasPrefix(u.Key, prefix)
	})
	for _, key := range keys {
		held := n.Model.Store.UpdatesFor([]string{key})
		if len(held) == 0 || held[0].Action == pb.KVDelete {
			continue
		}
		u := held[0]
		if u.Type != "" {
			if _, private := n.Members.PrivateFor(key); private {
				out.Typed++
			}
			continue
		}
		if n.Members.SealedRight(key, u.Value) {
			continue
		}
		switch _, ok, err := n.Model.Store.Reseal(key, u.Version); {
		case errors.Is(err, model.ErrVersionMismatch): // somebody wrote it just now
		case err != nil:
			out.fail(key, err)
		case !ok:
			out.fail(key, errors.New("it is encrypted with a key this node does not have"))
		default:
			out.Rewritten++
			done = append(done, key)
		}
	}
	if len(done) > 0 {
		n.Metrics.KVLocalWrites.Add(uint64(len(done)))
		for _, peer := range n.Model.GetNodes() {
			n.queueRepair(peer, done)
		}
	}
	return out
}

// dropReader takes a removed member out of the readers.
func (n *Node) dropReader(member string) {
	prefixes, err := n.Members.ReadersWithout(member)
	if err != nil {
		n.logActivity("%s can still read some private values: %s", member, err)
	}
	for _, p := range prefixes {
		if r := n.privateChanged(p); r.Failed > 0 {
			n.logActivity("%d value(s) under %q could not be encrypted anew, first %s", r.Failed, preview(p), r.Failure)
		}
	}
}

// exposed are the keys whose values should be private and are stored in plain, by a
// node that did not know the rule.
func (n *Node) exposed() []string {
	if len(n.Members.Overview().Private) == 0 {
		return nil
	}
	return n.Model.Store.Exposed(func(key string) bool { _, private := n.Members.PrivateFor(key); return private })
}

// unprivate are the members whose version does not encrypt what is private.
func (n *Node) unprivate() []string {
	if len(n.Members.Overview().Private) == 0 {
		return nil
	}
	var out []string
	for _, addr := range n.Model.GetNodes() {
		if known, can := n.peerCan(addr, pb.CapPrivate); known && !can {
			out = append(out, addr)
		}
	}
	slices.Sort(out)
	return out
}
