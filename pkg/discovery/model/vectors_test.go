package model

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"os"
	"reflect"
	"testing"
	"time"

	pb "github.com/nexusriot/rezoagwe/pkg/proto"
)

// The scenarios in testdata/vectors.json are run by all three implementations
// (vectors.test.js, VectorsTest.kt), so a rule that means something different in
// one of them fails there rather than in a cluster. After adding one, fill in
// what this implementation does and read the result before keeping it:
//
//	go test ./pkg/discovery/model -run TestVectors -update
var updateVectors = flag.Bool("update", false, "rewrite the expected results in testdata/vectors.json")

const vectorsPath = "../../../testdata/vectors.json"

type typedVector struct {
	Op    string `json:"op"`
	Type  string `json:"type"`
	A     string `json:"a"`
	B     string `json:"b,omitempty"`
	Node  string `json:"node,omitempty"`
	Arg   string `json:"arg,omitempty"`
	To    string `json:"to,omitempty"`
	By    int64  `json:"by,omitempty"`
	Out   string `json:"out"`
	View  string `json:"view"`
	Error bool   `json:"error,omitempty"`
}

type vectorStep struct {
	Op     string       `json:"op"`
	Key    string       `json:"key,omitempty"`
	Value  string       `json:"value,omitempty"`
	To     string       `json:"to,omitempty"`
	By     int64        `json:"by,omitempty"`
	Update *pb.KVUpdate `json:"update,omitempty"`
	// Result is "applied", "stale" or the name of a refusal.
	Result string `json:"result"`
}

type vectorExpect struct {
	Clock       uint64            `json:"clock"`
	Entries     []pb.KVUpdate     `json:"entries"`
	Views       map[string]string `json:"views"`
	Fingerprint []string          `json:"fingerprint"`
	Tree        []pb.TreeNode     `json:"tree"`
	// Summary is what a StateRequest would carry.
	Summary string `json:"summary"`
}

type vectorScenario struct {
	Name   string          `json:"name"`
	Limits *pb.StoreLimits `json:"limits,omitempty"`
	Steps  []vectorStep    `json:"steps"`
	Expect vectorExpect    `json:"expect"`
}

type vectorFile struct {
	Typed     []typedVector    `json:"typed"`
	Scenarios []vectorScenario `json:"scenarios"`
}

func outcome(applied bool, err error) string {
	switch {
	case errors.Is(err, ErrTooLarge):
		return "too_large"
	case errors.Is(err, ErrTooManyKeys):
		return "too_many_keys"
	case errors.Is(err, ErrImplausibleVersion):
		return "implausible_version"
	case errors.Is(err, ErrWrongType):
		return "wrong_type"
	case errors.Is(err, pb.ErrBadTypedState):
		return "bad_typed_state"
	case err != nil:
		return err.Error()
	case applied:
		return "applied"
	}
	return "stale"
}

func runTyped(v typedVector) typedVector {
	var err error
	v.Out, v.View, v.Error = "", "", false
	switch v.Op {
	case "normalize":
		v.Out, err = pb.NormalizeTyped(v.Type, v.A)
	case "merge":
		v.Out, err = pb.MergeTyped(v.Type, v.A, v.B)
	case "incr":
		v.Out, err = pb.IncrementCounter(v.A, v.Node, v.By)
	case "add":
		v.Out, err = pb.AddToSet(v.A, v.Node, v.Arg)
	case "remove":
		v.Out, _, err = pb.RemoveFromSet(v.A, v.Arg)
	case "hset":
		v.Out, err = pb.SetField(v.A, v.Node, v.Arg, v.To)
	case "hdel":
		v.Out, _, err = pb.RemoveField(v.A, v.Node, v.Arg)
	}
	if err != nil {
		v.Out, v.Error = "", true
		return v
	}
	v.View = pb.RenderTyped(v.Type, v.Out)
	return v
}

func runScenario(s vectorScenario) vectorScenario {
	kv := NewKVStore("self")
	kv.SetClock(func() time.Time { return time.Unix(1_800_000_000, 0) })
	if s.Limits != nil {
		kv.SetLimits(Limits{MaxValueBytes: s.Limits.MaxValueBytes, MaxKeys: s.Limits.MaxKeys})
	}
	steps := append([]vectorStep{}, s.Steps...)
	for i := range steps {
		st := &steps[i]
		var u pb.KVUpdate
		var err error
		applied := true
		switch st.Op {
		case "set":
			u, err = kv.Write(st.Key, st.Value, WriteOptions{})
		case "delete":
			u, err = kv.Remove(st.Key, WriteOptions{})
		case "incr":
			u, err = kv.Increment(st.Key, st.By)
		case "add":
			u, err = kv.AddElement(st.Key, st.Value)
		case "remove":
			u, err = kv.RemoveElement(st.Key, st.Value)
		case "hset":
			u, err = kv.SetField(st.Key, st.Value, st.To)
		case "hdel":
			u, err = kv.RemoveField(st.Key, st.Value)
		case "apply":
			applied, err = kv.ApplyWithReason(*st.Update)
		case "sweep":
			applied = kv.SweepExpired() > 0
		}
		if st.Op == "remove" || st.Op == "hdel" {
			applied = !u.Version.Zero()
		}
		st.Result = outcome(applied, err)
	}
	s.Steps = steps
	views := kv.Snapshot()
	for k, v := range views {
		views[k] = pb.DescribeValue(v) // JSON has no way to hold the bytes
	}
	s.Expect = vectorExpect{
		Clock: kv.Clock(), Entries: kv.Updates(), Views: views,
		Fingerprint: kv.FingerprintVersion(pb.FingerprintBuckets, 2).Buckets,
		Summary:     kv.TreeSummary(pb.TreeDepth),
	}
	// The root, and every occupied node beneath it.
	var walk func(prefix string)
	walk = func(prefix string) {
		n, ok := kv.TreeNode(prefix)
		if !ok || n.Keys == 0 {
			return
		}
		s.Expect.Tree = append(s.Expect.Tree, n)
		for _, d := range "0123456789abcdef" {
			walk(prefix + string(d))
		}
	}
	walk("")
	return s
}

func TestVectors(t *testing.T) {
	raw, err := os.ReadFile(vectorsPath)
	if err != nil {
		t.Fatal(err)
	}
	var want vectorFile
	if err := json.Unmarshal(raw, &want); err != nil {
		t.Fatal(err)
	}
	var got vectorFile
	for _, v := range want.Typed {
		got.Typed = append(got.Typed, runTyped(v))
	}
	for _, s := range want.Scenarios {
		got.Scenarios = append(got.Scenarios, runScenario(s))
	}
	if *updateVectors {
		var b bytes.Buffer
		enc := json.NewEncoder(&b)
		enc.SetEscapeHTML(false)
		enc.SetIndent("", " ")
		if err := enc.Encode(got); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(vectorsPath, b.Bytes(), 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	for i := range want.Typed {
		if want.Typed[i] != got.Typed[i] {
			t.Errorf("typed %d:\n got %+v\nwant %+v", i, got.Typed[i], want.Typed[i])
		}
	}
	for i := range want.Scenarios {
		if !reflect.DeepEqual(want.Scenarios[i], got.Scenarios[i]) {
			g, _ := json.Marshal(got.Scenarios[i])
			w, _ := json.Marshal(want.Scenarios[i])
			t.Errorf("%s:\n got %s\nwant %s", want.Scenarios[i].Name, g, w)
		}
	}
}
