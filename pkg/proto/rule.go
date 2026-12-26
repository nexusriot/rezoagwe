package proto

import (
	"encoding/base64"
	"errors"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"
)

const (
	ruleDomain = "rezoagwe/rule/v1"

	// AnyWriter in a rule's Writers stands for every member that may write at all.
	AnyWriter = "*"

	// MaxRules, MaxRuleWriters and MaxRulePrefix bound what one node can make the
	// others keep and send.
	MaxRules       = 1024
	MaxRuleWriters = 256
	MaxRulePrefix  = 512 // bytes
)

// WriteRule says who may change the keys that start with a prefix. Of the rules
// that fit a key the one with the longest prefix holds, alone. Administrators may
// always write. Like a MemberRecord it is an administrator's decision and proves
// itself.
type WriteRule struct {
	Prefix string `json:"prefix"`
	// Writers are member ids in order, or just AnyWriter. Empty leaves the
	// administrators.
	Writers []string `json:"writers"`
	// Off means that there is no rule for the prefix any more.
	Off bool   `json:"off,omitempty"`
	Seq uint64 `json:"seq"`
	At  int64  `json:"at"`
	By  string `json:"by"`
	Sig string `json:"sig"`
}

func (r WriteRule) signedParts(cluster string) [][]byte {
	return fields(cluster, r.Prefix, strconv.FormatBool(r.Off), strings.Join(r.Writers, ","),
		strconv.FormatUint(r.Seq, 10), strconv.FormatInt(r.At, 10))
}

// SignRule makes r a decision of this identity.
func (i *Identity) SignRule(cluster string, r WriteRule) WriteRule {
	r.By = base64.StdEncoding.EncodeToString(i.public)
	r.Sig = base64.StdEncoding.EncodeToString(i.sign(ruleDomain, r.signedParts(cluster)...))
	return r
}

// Admin is the member who signed the rule, or "" if nobody verifiably did.
func (r WriteRule) Admin(cluster string) string {
	return signer(r.By, r.Sig, ruleDomain, r.signedParts(cluster)...)
}

// Newer reports whether r replaces o, the way MemberRecord.Newer does.
func (r WriteRule) Newer(o WriteRule) bool {
	if r.Seq != o.Seq {
		return r.Seq > o.Seq
	}
	return r.Sig > o.Sig
}

// Check says what is wrong with the form of a rule. There is one way to write each.
func (r WriteRule) Check() error {
	switch {
	case len(r.Prefix) > MaxRulePrefix || !utf8.ValidString(r.Prefix):
		return errors.New("a prefix is text of at most 512 bytes")
	case len(r.Writers) > MaxRuleWriters:
		return errors.New("a rule names at most 256 members")
	case r.Off && len(r.Writers) > 0:
		return errors.New("a rule that is off names nobody")
	case len(r.Writers) == 1 && r.Writers[0] == AnyWriter:
		return nil
	}
	for i, w := range r.Writers {
		if id, err := ParseMember(w); err != nil || id != w {
			return errors.New("a rule names members by their ids")
		}
		if i > 0 && r.Writers[i-1] >= w {
			return errors.New("the members of a rule are in order, each once")
		}
	}
	return nil
}

// Allows reports whether the rule lets a member write that is no administrator.
func (r WriteRule) Allows(member string) bool {
	return member != "" && (slices.Contains(r.Writers, member) || slices.Contains(r.Writers, AnyWriter))
}
