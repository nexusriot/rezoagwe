package node

import (
	"errors"
	"fmt"
	"time"

	"github.com/nexusriot/rezoagwe/pkg/discovery/model"
	pb "github.com/nexusriot/rezoagwe/pkg/proto"
)

// With administrators, a value has to prove who it is from, whoever passes it on
// (pkg/proto/signed.go). Without them nothing is checked, but values are signed
// all the same, so that they can prove themselves once there are.

// ErrUnproven refuses a value that no member can be shown to have written.
var ErrUnproven = errors.New("no member signed it")

// ErrBarred refuses a value whose signer may not write the key. It is an
// ErrUnproven too: the value does not prove that it belongs here.
var ErrBarred error = barred{}

type barred struct{}

func (barred) Error() string        { return "the member who signed it may not change this key" }
func (barred) Is(target error) bool { return target == ErrUnproven }

// expirySlack is how far another node's clock may be ahead when it says that a
// value has expired.
const expirySlack = time.Minute

// merge applies an update that came from elsewhere, if it proves itself.
func (n *Node) merge(u pb.KVUpdate) (bool, error) {
	if n.Members.Managed() && n.Model.Store.Wants(u) {
		signer := n.provenSigner(u)
		if signer == "" {
			n.Metrics.KVUnproven.Add(1)
			return false, ErrUnproven
		}
		if !n.Members.MayChange(u.Key, signer) {
			n.Metrics.KVBarred.Add(1)
			return false, ErrBarred
		}
	}
	return n.Model.Store.ApplyWithReason(u)
}

// writtenAs is the node id a value's signer has to own. The version of a counter
// or a set is that of its latest operation, which need not be the signer's.
func writtenAs(u pb.KVUpdate) string {
	if u.Type != "" {
		return ""
	}
	return u.Version.Node
}

// proven is the member an update is shown to be from, if they may write the key,
// or "".
func (n *Node) proven(u pb.KVUpdate) string {
	if signer := n.provenSigner(u); n.Members.MayChange(u.Key, signer) {
		return signer
	}
	return ""
}

func (n *Node) provenSigner(u pb.KVUpdate) string {
	if u.Action == pb.KVDelete && u.ExpiresAt > time.Now().Add(expirySlack).Unix() {
		return "" // it has not expired
	}
	if u.Type != "" {
		// What is stored is the canonical form.
		if canonical, err := pb.NormalizeTyped(u.Type, u.Value); err != nil || canonical != u.Value {
			return ""
		}
	}
	member := u.Signer(n.cfg.Cluster)
	if !n.Members.Wrote(writtenAs(u), member) {
		return ""
	}
	n.Members.Claim(writtenAs(u), member)
	return member
}

// likelyProven is proven without the arithmetic, for what this node holds: that
// was checked when it came, or is from before anything was.
func (n *Node) likelyProven(u pb.KVUpdate) bool {
	signer := u.SignerNamed()
	return n.Members.Wrote(writtenAs(u), signer) && n.Members.MayChange(u.Key, signer)
}

// provable leaves out what every other node would refuse.
func (n *Node) provable(updates []pb.KVUpdate) []pb.KVUpdate {
	if !n.Members.Managed() {
		return updates
	}
	out := updates[:0]
	for _, u := range updates {
		if n.likelyProven(u) {
			out = append(out, u)
		}
	}
	return out
}

// unproven names the keys that provable leaves out, except those it leaves out
// because of a write rule: barred ones, and counters and sets this node merged.
func (n *Node) unproven() []string {
	if !n.Members.Managed() {
		return nil
	}
	return n.Model.Store.Unlike(func(u pb.KVUpdate) bool {
		return n.likelyProven(u) || !n.Members.MayChange(u.Key, u.SignerNamed())
	})
}

// provenLine reports whether a line of somebody's history is by its author.
func (n *Node) provenLine(e pb.ChatEntry) bool {
	return e.Node != "" && (e.Kind == pb.ChatMsg || e.Kind == pb.ChatAction) && n.Members.Wrote(e.Node, e.Message().Author())
}

// Signature says who an entry is from.
type Signature struct {
	Key     string `json:"key"`
	Version string `json:"version"`
	// Member signed it. Empty when nobody did, or the signature is not good.
	Member string `json:"member,omitempty"`
	Nick   string `json:"nick,omitempty"`
	// Proven means that the member may have written it. Without administrators
	// nobody is known, and it is always false.
	Proven bool `json:"proven"`
	// Barred means that a write rule does not let them change this key, so that no
	// other node takes the value.
	Barred bool `json:"barred,omitempty"`
	// Writers says in words who may change the key, when a write rule holds for it.
	Writers string `json:"writers,omitempty"`
	// Readers says who can read its values, when they are private.
	Readers string `json:"readers,omitempty"`
}

// String is the signature in a few words.
func (s Signature) String() string {
	switch {
	case s.Barred:
		return fmt.Sprintf("signed by %s (member %s), who may not change this key", preview(s.Nick), s.Member)
	case s.Member == "":
		return "not signed"
	case s.Proven:
		return fmt.Sprintf("signed by %s (member %s)", preview(s.Nick), s.Member)
	}
	return fmt.Sprintf("signed by %s, who is not a known member", s.Member)
}

// Signature checks the signature of a stored key. False means that there is no
// such key.
func (n *Node) Signature(key string) (Signature, bool) {
	held := n.Model.Store.UpdatesFor([]string{key})
	if len(held) == 0 {
		return Signature{}, false
	}
	u := held[0]
	s := Signature{Key: key, Version: formatVersion(u.Version), Member: u.Signer(n.cfg.Cluster)}
	if s.Member != "" {
		s.Proven = n.Members.Managed() && n.proven(u) != ""
		s.Nick = n.Members.NickOf(s.Member)
		s.Barred = n.Members.Managed() && !n.Members.MayChange(key, s.Member)
	}
	if r, ok := n.Members.RuleFor(key); ok {
		s.Writers = n.Members.WritersOf(r)
	}
	if r, ok := n.Members.PrivateFor(key); ok {
		s.Readers = n.Members.ReadersOf(r)
	}
	return s, true
}

// VouchReport is what a Vouch did.
type VouchReport struct {
	Signed int `json:"signed"`
	// Changed are keys that somebody wrote meanwhile, which needs no vouching.
	Changed int `json:"changed"`
	Refused int `json:"refused"`
	// Refusal explains the first refusal, naming its key.
	Refusal string `json:"refusal,omitempty"`
}

func (r VouchReport) String() string {
	s := fmt.Sprintf("signed %d key(s) as this node's", r.Signed)
	if r.Refused > 0 {
		s += fmt.Sprintf("; %d refused, first %s", r.Refused, r.Refusal)
	}
	return s
}

// Vouch signs what this node holds and no member is shown to have written, under
// new versions, so that other nodes take it. That says this node's owner believes
// the values, and nothing about where they came from. With no keys named it
// covers all of them.
func (n *Node) Vouch(keys []string) (VouchReport, error) {
	var r VouchReport
	if err := n.Members.CheckWrite(); err != nil {
		return r, err
	}
	if len(keys) == 0 {
		self := n.Members.Identity().Member()
		keys = n.Model.Store.Unlike(func(u pb.KVUpdate) bool { return n.Members.Managed() && !n.Members.MayChange(u.Key, self) })
	}
	var signed []string
	for _, key := range dedupe(keys) {
		held := n.Model.Store.UpdatesFor([]string{key})
		if len(held) == 0 || n.vouched(held[0]) {
			continue
		}
		switch _, err := n.Model.Store.Vouch(key, held[0].Version); {
		case errors.Is(err, model.ErrVersionMismatch):
			r.Changed++
		case err != nil:
			if r.Refused++; r.Refusal == "" {
				r.Refusal = fmt.Sprintf("%s: %s", preview(key), err)
			}
		default:
			r.Signed++
			signed = append(signed, key)
		}
	}
	if r.Signed > 0 {
		n.Metrics.KVLocalWrites.Add(uint64(r.Signed))
		n.logActivity("%s", r)
		for _, peer := range n.Model.GetNodes() {
			n.queueRepair(peer, signed)
		}
		n.ev.KVChanged()
	}
	return r, nil
}

// vouched reports whether an entry needs no vouching.
func (n *Node) vouched(u pb.KVUpdate) bool {
	if n.Members.Managed() {
		return n.proven(u) != ""
	}
	return u.Signer(n.cfg.Cluster) != ""
}
