package members

import (
	"encoding/json"
	"errors"
	"flag"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	pb "github.com/nexusriot/rezoagwe/pkg/proto"
)

// After `go test ./pkg/proto -run TestRuleVectors -update` this fills in the hash.
var updateVectors = flag.Bool("update", false, "rewrite the hash in testdata/rules.json")

func TestRulesHoldTheSameEverywhere(t *testing.T) {
	const path = "../../testdata/rules.json"
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var v struct {
		Cluster, Admin, Hash string
		Good                 []pb.WriteRule
		Bad                  []struct {
			Why  string
			Rule pb.WriteRule
		}
		Writers []string
		Holds   []struct {
			Key    string
			Prefix *string
			May    []bool
		}
	}
	if err := json.Unmarshal(data, &v); err != nil {
		t.Fatal(err)
	}
	l := open(t, Config{Admins: []string{v.Admin}, Cluster: v.Cluster})
	for _, b := range v.Bad {
		if changed, _ := l.MergeRules([]pb.WriteRule{b.Rule}); changed {
			t.Errorf("accepted: %s", b.Why)
		}
	}
	for i := range v.Good { // in any order
		if changed, _ := l.MergeRules(v.Good[len(v.Good)-1-i:][:1]); !changed {
			t.Errorf("refused: %+v", v.Good[len(v.Good)-1-i])
		}
	}
	if *updateVectors {
		data = []byte(strings.Replace(string(data), `"hash": "`+v.Hash+`"`, `"hash": "`+l.RuleHash()+`"`, 1))
		if err := os.WriteFile(path, data, 0o644); err != nil {
			t.Fatal(err)
		}
	} else if l.RuleHash() != v.Hash {
		t.Errorf("hash %s", l.RuleHash())
	}
	for _, c := range v.Holds {
		r, ok := l.RuleFor(c.Key)
		if ok != (c.Prefix != nil) || ok && r.Prefix != *c.Prefix {
			t.Errorf("%q: rule %+v", c.Key, r)
		}
		for i, m := range v.Writers {
			if l.MayChange(c.Key, m) != c.May[i] {
				t.Errorf("%q by %s: %v", c.Key, m, !c.May[i])
			}
		}
	}
	// Signed by nobody is as good as by anybody only where anybody may.
	if l.MayChange("config/a", "") || !l.MayChange("config/open/a", "") || !l.MayChange("free", "") {
		t.Error("a value without a signer")
	}
}

func TestRulesAreMadeKeptAndReplaced(t *testing.T) {
	path := filepath.Join(t.TempDir(), "m")
	a := open(t, Config{Path: path, Admins: []string{Self}, Node: "a"})
	if _, err := a.Decide(alice, pb.RoleWriter); err != nil {
		t.Fatal(err)
	}
	other := open(t, Config{Admins: []string{self(a)}, Node: "b"})
	if _, err := other.SetRule("x", nil, false); !errors.Is(err, ErrNotAdmin) {
		t.Errorf("made by a node that is no administrator: %v", err)
	}
	for _, c := range []struct {
		prefix  string
		writers []string
		off     bool
	}{
		{"x", []string{"ffffff"}, false}, // nobody known
		{"x", []string{pb.AnyWriter, alice}, false},
		{"x", nil, true}, // there is none
		{strings.Repeat("x", pb.MaxRulePrefix+1), nil, false},
		{"\xff", nil, false},
	} {
		if r, err := a.SetRule(c.prefix, c.writers, c.off); err == nil {
			t.Errorf("made %+v", r)
		}
	}
	if a.HasRules() || a.RuleHash() != "" {
		t.Error("a refused rule was kept")
	}
	first, err := a.SetRule("x/", []string{alice[:8], alice}, false)
	if err != nil || len(first.Writers) != 1 || first.Writers[0] != alice {
		t.Fatalf("%+v, %v", first, err)
	}
	if err := other.CheckKey("x/k"); !errors.Is(err, ErrNotWriter) { // not a member yet
		t.Error(err)
	}
	r, _ := a.Decide(self(other), pb.RoleWriter)
	other.Merge([]pb.MemberRecord{r})
	other.MergeRules([]pb.WriteRule{first})
	if err := other.CheckKey("x/k"); !errors.Is(err, ErrNotWriter) || !strings.Contains(err.Error(), `"x/"`) || !strings.Contains(err.Error(), alice[:8]) {
		t.Errorf("not allowed: %v", err)
	}
	if err := other.CheckKey("y"); err != nil {
		t.Error(err)
	}
	if err := a.CheckKey("x/k"); err != nil {
		t.Errorf("an administrator: %v", err)
	}
	second, _ := a.SetRule("x/", []string{self(other)}, false)
	other.MergeRules([]pb.WriteRule{second})
	if changed, _ := other.MergeRules([]pb.WriteRule{first}); changed || other.CheckKey("x/k") != nil {
		t.Error("the newer rule does not hold")
	}
	if a.RuleHash() != other.RuleHash() || a.RuleHash() == "" {
		t.Error("the hashes differ")
	}
	again := open(t, Config{Path: path, Admins: []string{Self}, Node: "a"})
	if again.RuleHash() != a.RuleHash() {
		t.Error("the rules were not kept")
	}
	off, err := a.SetRule("x/", nil, true)
	if err != nil || a.HasRules() || len(a.Overview().Rules) != 0 {
		t.Errorf("still there: %v", err)
	}
	other.MergeRules([]pb.WriteRule{off})
	if changed, _ := other.MergeRules([]pb.WriteRule{first, second}); changed || other.HasRules() {
		t.Error("an old rule came back")
	}
	// Of somebody who is no administrator here.
	stranger := open(t, Config{Admins: []string{Self}, Node: "s"})
	for range 9 { // as new as it likes
		theirs, _ := stranger.SetRule("x/", nil, false)
		elsewhere, _ := stranger.SetRule("y/", nil, false)
		if changed, _ := other.MergeRules([]pb.WriteRule{theirs, elsewhere}); changed {
			t.Fatal("anybody can make a rule")
		}
	}
	unmanaged := open(t, Config{})
	if changed, _ := unmanaged.MergeRules([]pb.WriteRule{second}); changed || unmanaged.CheckKey("x/k") != nil {
		t.Error("a rule without administrators")
	}
}

func TestARuleThatCannotBeSavedIsNotMade(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "d")
	a := open(t, Config{Path: filepath.Join(dir, "m"), Admins: []string{Self}, Node: "a"})
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dir, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := a.SetRule("x", nil, false); err == nil || a.HasRules() {
		t.Errorf("made: %v", err)
	}
}

func TestOffersCoverTheRules(t *testing.T) {
	a := open(t, Config{Admins: []string{Self}, Node: "a"})
	same := pb.Hello{Members: a.Hash(), Caps: []string{pb.CapRules}}
	if a.Offer("x", same) != nil {
		t.Error("offered to one that has the same")
	}
	if _, err := a.SetRule("x", nil, false); err != nil {
		t.Fatal(err)
	}
	if m := a.Offer("old", pb.Hello{Members: a.Hash()}); m != nil {
		t.Error("offered for ever to a version that knows no rules")
	}
	m := a.Offer("x", same)
	if m == nil || len(m.Rules) != 1 {
		t.Fatalf("%+v", m)
	}
	if a.Offer("x", same) != nil {
		t.Error("offered again at once")
	}
}

func TestParseWriters(t *testing.T) {
	for in, want := range map[string]string{
		"anyone": "[*] false", "*": "[*] false", "ADMINS": "[] false", "off": "[] true", "ab cd": "[ab cd] false",
	} {
		w, off, err := ParseWriters(strings.Fields(in))
		if got := strings.TrimSpace(strings.Join([]string{"[" + strings.Join(w, " ") + "]", map[bool]string{true: "true", false: "false"}[off]}, " ")); got != want || err != nil {
			t.Errorf("%s: %s, %v", in, got, err)
		}
	}
	if _, _, err := ParseWriters(nil); !errors.Is(err, ErrRules) {
		t.Error(err)
	}
}

// Every rule the documentation shows is one the program understands: a word it
// does not know is looked up as a member.
func TestDocumentedRulesAreUnderstood(t *testing.T) {
	member := regexp.MustCompile(`^[0-9a-f]{4,32}$`)
	seen := 0
	for _, name := range []string{"README.md", "MANUAL.md"} {
		text, err := os.ReadFile("../../" + name)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range regexp.MustCompile(`(?:rezoagwectl |/)rule (\S+) ([^#;\n<`+"`"+`]+)`).FindAllStringSubmatch(string(text), -1) {
			seen++
			writers, _, err := ParseWriters(strings.Fields(m[2]))
			if err != nil {
				t.Errorf("%s: %q: %v", name, m[0], err)
			}
			for _, w := range writers {
				if w != "*" && !member.MatchString(w) {
					t.Errorf("%s: %q: %q is neither a member id nor a word the command knows", name, m[0], w)
				}
			}
		}
	}
	if seen < 5 {
		t.Errorf("found only %d rules in the documentation", seen)
	}
}
