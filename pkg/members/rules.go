package members

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"

	pb "github.com/nexusriot/rezoagwe/pkg/proto"
)

// Write rules say who may change which keys (pb.WriteRule). They are kept, passed
// on and believed like the decisions about members, and count for nothing without
// administrators.

type rule struct {
	pb.WriteRule
	admin string // who made it
}

// ErrRules refuses a rule for its form or for being one too many.
var ErrRules = errors.New("not a write rule")

// indexRules works out what is asked for on every write.
func (l *List) indexRules() {
	l.inForce, l.ruleLens, l.ruleHash = map[string]pb.WriteRule{}, nil, ""
	var sigs []string
	for prefix, r := range l.rules {
		if !l.admins[r.admin] {
			continue
		}
		sigs = append(sigs, r.Sig)
		if r.Off {
			continue
		}
		l.inForce[prefix] = r.WriteRule
		if !slices.Contains(l.ruleLens, len(prefix)) {
			l.ruleLens = append(l.ruleLens, len(prefix))
		}
	}
	slices.SortFunc(l.ruleLens, func(a, b int) int { return b - a })
	if len(sigs) > 0 {
		slices.Sort(sigs) // not the prefixes: not every language orders those alike
		sum := sha256.Sum256([]byte(strings.Join(sigs, "\n")))
		l.ruleHash = hex.EncodeToString(sum[:])[:32]
	}
}

func (l *List) ruleFor(key string) (pb.WriteRule, bool) {
	for _, n := range l.ruleLens {
		if n <= len(key) {
			if r, ok := l.inForce[key[:n]]; ok {
				return r, true
			}
		}
	}
	return pb.WriteRule{}, false
}

// RuleFor is the rule that holds for a key, if there is one.
func (l *List) RuleFor(key string) (pb.WriteRule, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.ruleFor(key)
}

// HasRules reports whether any rule is in force.
func (l *List) HasRules() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.inForce) > 0
}

// MayChange reports whether the rules let a member write a key. Whether they may
// write at all is a question of their role.
func (l *List) MayChange(key, member string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	r, ok := l.ruleFor(key)
	return !ok || l.admins[member] || r.Allows(member) || r.Allows(pb.AnyWriter)
}

// CheckKey says why this node may not write a key, or nil.
func (l *List) CheckKey(key string) error {
	if err := l.CheckWrite(); err != nil || l.MayChange(key, l.self.Member()) {
		return err
	}
	r, _ := l.RuleFor(key)
	return fmt.Errorf("%w here: only %s may change keys that start with %q", ErrNotWriter, l.WritersOf(r), r.Prefix)
}

// WritersOf names those a rule lets write.
func (l *List) WritersOf(r pb.WriteRule) string {
	if r.Allows(pb.AnyWriter) {
		return "every writer"
	}
	const most = 4
	names := []string{}
	for i, m := range r.Writers {
		if i == most {
			names = append(names, fmt.Sprintf("%d more", len(r.Writers)-most))
			break
		}
		name := m[:8]
		if nick := l.NickOf(m); nick != "" {
			name = fmt.Sprintf("%q (%s)", nick, name)
		}
		names = append(names, name)
	}
	if len(names) == 0 {
		return "administrators"
	}
	return strings.Join(names, ", ") + " and administrators"
}

// RuleHash names the rules as they stand, and is "" when there never was one.
func (l *List) RuleHash() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.ruleHash
}

// Rules are the rules as they are passed on, those that are off included.
func (l *List) Rules() []pb.WriteRule {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.sortedRules(false)
}

func (l *List) sortedRules(all bool) []pb.WriteRule {
	out := []pb.WriteRule{}
	for _, r := range l.rules {
		if all || l.admins[r.admin] {
			out = append(out, r.WriteRule)
		}
	}
	slices.SortFunc(out, func(a, b pb.WriteRule) int { return strings.Compare(a.Prefix, b.Prefix) })
	return out
}

// MergeRules takes in what a peer passed on and reports whether anything changed.
func (l *List) MergeRules(in []pb.WriteRule) (changed bool, err error) {
	if !l.Managed() {
		return false, nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, r := range in {
		old, known := l.rules[r.Prefix]
		counts := known && l.admins[old.admin]
		if counts && !r.Newer(old.WriteRule) || !known && len(l.rules) >= pb.MaxRules || r.Check() != nil {
			continue
		}
		admin := r.Admin(l.cfg.Cluster)
		if !l.admins[admin] {
			continue
		}
		l.rules[r.Prefix] = rule{canonical(r), admin}
		changed = true
	}
	if changed {
		l.indexRules()
		err = l.save()
	}
	return changed, err
}

// canonical has no nil in it, which JSON would write another way.
func canonical(r pb.WriteRule) pb.WriteRule {
	if r.Writers == nil {
		r.Writers = []string{}
	}
	return r
}

// ParseWriters reads whom a rule lets write as a person says it: member ids, or
// one word: "anyone" that may write at all, "admins" alone, or "off" for no rule.
func ParseWriters(words []string) (writers []string, off bool, err error) {
	if len(words) == 1 {
		switch strings.ToLower(words[0]) {
		case "anyone", pb.AnyWriter:
			return []string{pb.AnyWriter}, false, nil
		case "admins":
			return []string{}, false, nil
		case "off":
			return nil, true, nil
		}
	}
	if len(words) == 0 {
		return nil, false, fmt.Errorf("%w: name members, or say: anyone, admins or off", ErrRules)
	}
	return words, false, nil
}

// SetRule decides who may change the keys that start with a prefix, as this node's
// administrator. Writers are member ids or the starts of known ones, or
// pb.AnyWriter alone; with none only administrators may. off takes the rule away.
func (l *List) SetRule(prefix string, writers []string, off bool) (pb.WriteRule, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if !l.admins[l.self.Member()] {
		return pb.WriteRule{}, ErrNotAdmin
	}
	r := pb.WriteRule{Prefix: prefix, Writers: []string{}, Off: off}
	for _, w := range writers {
		if w != pb.AnyWriter {
			id, err := l.find(w)
			if err != nil {
				return pb.WriteRule{}, err
			}
			w = id
		}
		r.Writers = append(r.Writers, w)
	}
	slices.Sort(r.Writers)
	r.Writers = slices.Compact(r.Writers)
	if err := r.Check(); err != nil {
		return pb.WriteRule{}, fmt.Errorf("%w: %s", ErrRules, err)
	}
	before, had := l.rules[prefix]
	if off && (!had || before.Off || !l.admins[before.admin]) {
		return pb.WriteRule{}, fmt.Errorf("%w: there is none for %q", ErrRules, prefix)
	}
	if !had && len(l.rules) >= pb.MaxRules {
		return pb.WriteRule{}, fmt.Errorf("%w: a cluster can have rules for %d prefixes", ErrRules, pb.MaxRules)
	}
	r.Seq, r.At = before.Seq+1, l.now().Unix()
	r = l.self.SignRule(l.cfg.Cluster, r)
	unsaved := l.saveErr
	l.rules[prefix] = rule{r, l.self.Member()}
	l.indexRules()
	if err := l.save(); err != nil {
		// Nobody was told yet, so nothing was decided.
		if delete(l.rules, prefix); had {
			l.rules[prefix] = before
		}
		l.indexRules()
		l.saveErr = unsaved
		return pb.WriteRule{}, err
	}
	return r, nil
}
