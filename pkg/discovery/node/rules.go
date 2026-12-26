package node

import (
	"slices"
	"strings"

	pb "github.com/nexusriot/rezoagwe/pkg/proto"
)

// Write rules (pkg/members/rules.go) are checked where a value enters: a local
// write by the store's guard, anybody else's by merge. What is already here when a
// rule comes is barred if its signer may not have written it (model/barred.go).

func (n *Node) memberList() pb.Members {
	return pb.Members{From: n.cfg.AdvertiseAddr, Records: n.Members.Records(), Rules: n.Members.Rules(), Private: n.Members.PrivateRules()}
}

// rulesChanged has the store go by the rules as they are now.
func (n *Node) rulesChanged() {
	if !n.Members.HasRules() {
		n.Model.Store.SetBar(nil)
		return
	}
	n.Model.Store.SetBar(func(u pb.KVUpdate) bool { return !n.Members.MayChange(u.Key, u.SignerNamed()) })
}

// RuleReport is what setting a rule did.
type RuleReport struct {
	Rule pb.WriteRule `json:"rule"`
	// Adopted is how many values that were there already this node signed.
	Adopted int `json:"adopted"`
}

// SetRule decides who may change the keys under a prefix (members.List.SetRule).
//
// Values that others wrote there before would stop counting. The administrator who
// makes the rule means to protect what is there, so this node signs those it holds
// as its own.
func (n *Node) SetRule(prefix string, writers []string, off bool) (RuleReport, error) {
	r, err := n.Members.SetRule(prefix, writers, off)
	if err != nil {
		return RuleReport{}, err
	}
	out := RuleReport{Rule: r}
	if off {
		n.logActivity("no write rule for %q any more", preview(prefix))
	} else {
		n.logActivity("only %s may change keys that start with %q", n.Members.WritersOf(r), preview(prefix))
	}
	n.rulesChanged()
	n.broadcast(pb.KindMembers, n.memberList())
	n.helloAllPeers()
	keys := slices.DeleteFunc(n.Model.Store.Barred(), func(k string) bool { return !strings.HasPrefix(k, prefix) })
	if len(keys) > 0 {
		var v VouchReport
		if v, err = n.Vouch(keys); err == nil {
			out.Adopted = v.Signed
		}
	}
	n.ev.PeersChanged()
	return out, nil
}

// unruled are the members whose version does not know write rules, while there are
// any. They take and pass on what the others refuse.
func (n *Node) unruled() []string {
	if !n.Members.HasRules() {
		return nil
	}
	var out []string
	for _, addr := range n.Model.GetNodes() {
		if known, can := n.peerCan(addr, pb.CapRules); known && !can {
			out = append(out, addr)
		}
	}
	slices.Sort(out)
	return out
}
