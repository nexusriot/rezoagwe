package proto

import (
	"encoding/json"
	"os"
	"slices"
	"strings"
	"testing"
)

const rulesPath = "../../testdata/rules.json"

// ruleVectors are write rules every port has to judge the same way.
type ruleVectors struct {
	Cluster string      `json:"cluster"`
	Admin   string      `json:"admin"`
	Good    []WriteRule `json:"good"`
	Bad     []badRule   `json:"bad"`
	// Hash names the good ones together, and Holds says which prefix counts for a
	// key and which of Writers may change it.
	Hash    string     `json:"hash"`
	Writers []string   `json:"writers"`
	Holds   []ruleCase `json:"holds"`
}

type badRule struct {
	Why  string    `json:"why"`
	Rule WriteRule `json:"rule"`
}

type ruleCase struct {
	Key    string  `json:"key"`
	Prefix *string `json:"prefix"`
	May    []bool  `json:"may"`
}

func TestRuleVectors(t *testing.T) {
	if *updateVectors {
		writeRuleVectors(t)
	}
	data, err := os.ReadFile(rulesPath)
	if err != nil {
		t.Fatal(err)
	}
	var v ruleVectors
	if err := json.Unmarshal(data, &v); err != nil {
		t.Fatal(err)
	}
	if len(v.Good) == 0 || len(v.Bad) == 0 {
		t.Fatal("no cases")
	}
	for _, r := range v.Good {
		if r.Check() != nil || r.Admin(v.Cluster) != v.Admin || r.Admin("other") != "" {
			t.Errorf("refused: %+v", r)
		}
	}
	for _, b := range v.Bad {
		if b.Rule.Check() == nil && b.Rule.Admin(v.Cluster) != "" {
			t.Errorf("accepted: %s", b.Why)
		}
	}
}

func writeRuleVectors(t *testing.T) {
	id, err := NewIdentity()
	if err != nil {
		t.Fatal(err)
	}
	alice, bob := strings.Repeat("aa", 16), strings.Repeat("bb", 16)
	v := ruleVectors{Cluster: "home", Admin: id.Member(), Writers: []string{alice, bob, id.Member()}}
	for _, r := range []WriteRule{
		{Prefix: "config/", Writers: []string{alice}},
		{Prefix: "config/open/", Writers: []string{AnyWriter}},
		{Prefix: "config/closed/", Writers: []string{}},
		{Prefix: "config/was/", Writers: []string{}, Off: true},
		{Prefix: "é𝄞", Writers: []string{alice, bob}},
		{Prefix: "\uffff", Writers: []string{bob}},
	} {
		r.Seq, r.At = MaxTypedCount, 1767225600
		v.Good = append(v.Good, id.SignRule(v.Cluster, r))
	}
	bad := func(why string, sign bool, change func(*WriteRule)) {
		r := v.Good[0]
		r.Writers = slices.Clone(r.Writers)
		change(&r)
		if sign {
			r = id.SignRule(v.Cluster, r)
		}
		v.Bad = append(v.Bad, badRule{why, r})
	}
	bad("another prefix", false, func(r *WriteRule) { r.Prefix = "conf" })
	bad("another member", false, func(r *WriteRule) { r.Writers[0] = bob })
	bad("one member more", false, func(r *WriteRule) { r.Writers = append(r.Writers, bob) })
	bad("taken away", false, func(r *WriteRule) { r.Off, r.Writers = true, []string{} })
	bad("a higher number", false, func(r *WriteRule) { r.Seq-- })
	bad("another time", false, func(r *WriteRule) { r.At++ })
	bad("not signed", false, func(r *WriteRule) { r.By, r.Sig = "", "" })
	bad("members out of order", true, func(r *WriteRule) { r.Writers = []string{bob, alice} })
	bad("a member twice", true, func(r *WriteRule) { r.Writers = []string{alice, alice} })
	bad("anyone beside a member", true, func(r *WriteRule) { r.Writers = []string{AnyWriter, alice} })
	bad("the start of a member id", true, func(r *WriteRule) { r.Writers = []string{alice[:8]} })
	bad("two ids in one", true, func(r *WriteRule) { r.Writers = []string{alice + "," + bob} })
	bad("a member id in capitals", true, func(r *WriteRule) { r.Writers = []string{strings.ToUpper(alice)} })
	bad("off, and naming somebody", true, func(r *WriteRule) { r.Off = true })
	bad("a prefix too long", true, func(r *WriteRule) { r.Prefix = strings.Repeat("é", MaxRulePrefix/2) + "x" })
	hold := func(key, prefix string, may ...bool) { v.Holds = append(v.Holds, ruleCase{key, &prefix, may}) }
	hold("config/a", "config/", true, false, true)
	hold("config/", "config/", true, false, true)
	hold("config/open/x", "config/open/", true, true, true)
	hold("config/closed/x", "config/closed/", false, false, true)
	hold("config/was/x", "config/", true, false, true)
	hold("é𝄞x", "é𝄞", true, true, true)
	hold("\uffff\uffff", "\uffff", false, true, true)
	for _, key := range []string{"config", "Config/a", "", "é"} {
		v.Holds = append(v.Holds, ruleCase{key, nil, []bool{true, true, true}})
	}
	old := ruleVectors{}
	if data, err := os.ReadFile(rulesPath); err == nil {
		json.Unmarshal(data, &old)
	}
	v.Hash = old.Hash // pkg/members fills it in
	data, _ := json.MarshalIndent(v, "", "  ")
	if err := os.WriteFile(rulesPath, append(data, '\n'), 0o644); err != nil {
		t.Fatal(err)
	}
}
