package model

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	pb "github.com/nexusriot/rezoagwe/pkg/proto"
)

func wide(s string) string { return strings.Repeat(s+" ", 100) }

// saved writes a store in mode, one flush per key, and leaves it as a crash
// would, or a clean stop.
func saved(t *testing.T, mode string, clean bool) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "node.json")
	m := diskModel(t, path, mode)
	for i := range 5 {
		m.Store.Set(fmt.Sprintf("k%d", i), wide(fmt.Sprint("v", i)))
		m.Flush()
	}
	m.Store.Increment("hits", 3)
	m.Store.Delete("k0")
	m.AppendChat(pb.ChatEntry{TS: 1, Text: "hello", Node: m.NodeID, Seq: m.NextChatSeq()})
	m.Flush()
	if clean {
		m.Close()
	} else {
		crash(m)
		os.Remove(path + ".writer") // a killed process leaves none
	}
	return path
}

// contents maps every file under a state's directory to its bytes.
func contents(t *testing.T, path string) map[string]string {
	t.Helper()
	out := map[string]string{}
	err := filepath.Walk(filepath.Dir(path), func(p string, info os.FileInfo, err error) error {
		if err == nil && info.Mode().IsRegular() {
			var data []byte
			data, err = os.ReadFile(p)
			out[p] = string(data)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func damage(t *testing.T, file string, change func([]byte) []byte) {
	t.Helper()
	data, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, change(data), 0o600); err != nil {
		t.Fatal(err)
	}
}

// flip damages one byte of the last occurrence of text.
func flip(text string) func([]byte) []byte {
	return func(b []byte) []byte {
		b[bytes.LastIndex(b, []byte(text))] ^= 1
		return b
	}
}

// recovered checks that recovery left the originals alone, and starts a node
// from what it wrote.
func recovered(t *testing.T, path, mode string) (*Model, StateReport) {
	t.Helper()
	before := contents(t, path)
	if _, err := InspectState(path, true, nil); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(t.TempDir(), "new.json")
	r, err := RecoverState(path, out, nil)
	if err != nil {
		t.Fatal(err)
	}
	if after := contents(t, path); !reflect.DeepEqual(before, after) {
		t.Fatal("the original files changed")
	}
	m := diskModel(t, out, mode)
	t.Cleanup(m.Close)
	if m.LoadError != "" {
		t.Fatalf("a node cannot load it: %s", m.LoadError)
	}
	return m, r
}

func read(m *Model, keys ...string) (out []string) {
	for _, k := range keys {
		v, ok := m.Store.Get(k)
		if !ok {
			v = "-"
		}
		out = append(out, strings.SplitN(v, " ", 2)[0])
	}
	return out
}

func TestInspectingAHealthyState(t *testing.T) {
	for _, mode := range DurabilityModes {
		for _, clean := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s clean=%t", mode, clean), func(t *testing.T) {
				path := saved(t, mode, clean)
				m, r := recovered(t, path, "snapshot")
				format := strings.TrimSuffix(mode, "-sync")
				if r.Format != format || !r.Complete || r.Outcome != StateLoads || r.CleanStop != clean {
					t.Fatalf("%+v", r)
				}
				if r.Keys != 5 || r.Tombstones != 1 || r.ChatLines != 1 {
					t.Fatalf("%+v", r)
				}
				if got := fmt.Sprint(read(m, "k0", "k1", "k4", "hits")); got != "[- v1 v4 3]" {
					t.Fatal(got)
				}
				if m.NodeID != r.NodeID || r.NodeID == "" {
					t.Fatalf("identity %q, was %q", m.NodeID, r.NodeID)
				}
				// The copy cannot know what the original did afterwards.
				if u := m.Store.Set("x", "y"); u.Version.Counter < r.Clock+minSkip {
					t.Fatalf("version %d after %d: no fresh start", u.Version.Counter, r.Clock)
				}
			})
		}
	}
}

func TestInspectingDamage(t *testing.T) {
	wal := func(p string) string { return p + ".wal" }
	itself := func(p string) string { return p }
	segment := func(p string) string { return segmentPath(diskDirOf(p), 1) }
	// The record that holds k2, whole.
	record := func(b []byte) (start, end int) {
		for at := 0; ; {
			m, _, n, err := decodeRecord(b[at:], nil)
			if err != nil {
				panic(err)
			}
			if m.Kind == "e" && m.Key == "k2" {
				return at, at + int(n)
			}
			at += int(n)
		}
	}
	for name, tc := range map[string]struct {
		mode    string
		file    func(string) string
		change  func([]byte) []byte
		want    string // k0 k1 k2 k3 k4 hits
		outcome StateOutcome
		intact  bool
	}{
		"journal, unfinished last record": {"journal", wal,
			func(b []byte) []byte { return append(b, `{"data":"{\"no`...) }, "[- v1 v2 v3 v4 3]", StateLoads, true},
		"journal, record in the middle": {"journal", wal, flip("v2"), "[- v1 - v3 v4 3]", StateBlocked, false},
		"journal, not JSON":             {"journal", wal, func(b []byte) []byte { b[0] = 'x'; return b }, "", StateBlocked, false},
		"snapshot, cut short": {"snapshot", itself,
			func(b []byte) []byte { return b[:bytes.Index(b, []byte("v3"))] }, "[- v1 v2 - - 3]", StateSetAside, false},
		"snapshot, not JSON inside": {"snapshot", itself,
			func(b []byte) []byte { b[bytes.Index(b, []byte(`"k3"`))-1] = '!'; return b }, "[- v1 v2 - - 3]", StateSetAside, false},
		"disk, unfinished last record": {"disk", segment,
			func(b []byte) []byte { return append(b, 0, 0, 1) }, "[- v1 v2 v3 v4 3]", StateLoads, true},
		"disk, value": {"disk", segment, flip("v2"), "[- v1 - v3 v4 3]", StateBlocked, false},
		"disk, length that runs past the end": {"disk", segment, func(b []byte) []byte {
			at, _ := record(b)
			b[at] = 0x7f
			return b
		}, "[- v1 - v3 v4 3]", StateRepairs, false},
		"disk, length that is too short": {"disk", segment, func(b []byte) []byte {
			at, _ := record(b)
			b[at+3] ^= 0x10
			return b
		}, "[- v1 - v3 v4 3]", StateBlocked, false},
		"disk, bytes gone": {"disk", segment, func(b []byte) []byte {
			at, end := record(b)
			return append(b[:at+20:at+20], b[end-30:]...)
		}, "[- v1 - v3 v4 3]", StateBlocked, false},
	} {
		t.Run(name, func(t *testing.T) {
			path := saved(t, tc.mode, false)
			damage(t, tc.file(path), tc.change)
			m, r := recovered(t, path, "snapshot")
			if r.Outcome != tc.outcome || r.Complete != tc.intact {
				t.Errorf("outcome %q, complete %t", r.Outcome, r.Complete)
			}
			if got := fmt.Sprint(read(m, "k0", "k1", "k2", "k3", "k4", "hits")); tc.want != "" && got != tc.want {
				t.Errorf("recovered %s, want %s", got, tc.want)
			}
			problems := 0
			for _, f := range r.Files {
				problems += len(f.Problems)
			}
			if problems != 1 {
				t.Errorf("%d problems for one damaged place: %+v", problems, r.Files)
			}

			// The outcome is a claim about what a node does. Hold it to it.
			n := NewModel(Config{NodeAddr: ":1", DataPath: path, Durability: tc.mode})
			defer n.Close()
			switch r.Outcome {
			case StateLoads:
				if n.LoadError != "" || n.NodeID != r.NodeID {
					t.Errorf("the node did not load it: %q", n.LoadError)
				}
			case StateRepairs:
				if got := fmt.Sprint(read(n, "k0", "k1", "k2", "k3", "k4", "hits")); n.LoadError != "" || got != tc.want {
					t.Errorf("the node has %s, want %s: %q", got, tc.want, n.LoadError)
				}
			case StateSetAside:
				if h := n.persister.Health(); n.LoadError == "" || h.RecoveryFile == "" || n.persister.blocked {
					t.Errorf("not set aside: %+v", h)
				}
			case StateBlocked:
				if n.LoadError == "" || !n.persister.blocked {
					t.Error("the node was not blocked")
				}
			}
		})
	}
}

// A journal lists changes. Without its checkpoint, a key that did not change
// since is gone, and nothing may suggest otherwise.
func TestAJournalWithoutItsCheckpointIsIncomplete(t *testing.T) {
	path := saved(t, "snapshot", true)
	m := diskModel(t, path, "journal")
	m.Store.Set("k9", "changed since")
	m.Flush()
	crash(m)
	os.Remove(path)
	n, r := recovered(t, path, "snapshot")
	if r.Complete || r.Outcome != StateBlocked || !strings.Contains(r.Files[0].Problems[0].Message, "missing") {
		t.Fatalf("%+v", r)
	}
	if got := fmt.Sprint(read(n, "k1", "k9")); got != "[- changed]" {
		t.Fatal(got)
	}
}

func TestAMissingSegmentIsNoticed(t *testing.T) {
	old := segmentBytes
	segmentBytes = 600
	defer func() { segmentBytes = old }()
	path := saved(t, "disk", false)
	if err := os.Remove(segmentPath(diskDirOf(path), 2)); err != nil {
		t.Fatal(err)
	}
	// Named by its directory as well, as a retired log has to be.
	r, err := InspectState(diskDirOf(path), false, nil)
	if err != nil || r.Complete || r.Format != "disk" {
		t.Fatalf("%+v %v", r, err)
	}
}

func TestRecoveryNeverOverwrites(t *testing.T) {
	path := saved(t, "snapshot", true)
	for _, taken := range []string{"new.json", "new.json.wal", "new.json.writer", "new.db"} {
		dir := t.TempDir()
		os.WriteFile(filepath.Join(dir, taken), []byte("mine"), 0o600)
		if _, err := RecoverState(path, filepath.Join(dir, "new.json"), nil); err == nil {
			t.Errorf("wrote beside an existing %s", taken)
		}
		if data, _ := os.ReadFile(filepath.Join(dir, taken)); string(data) != "mine" {
			t.Errorf("%s was changed", taken)
		}
	}
	if _, err := InspectState(filepath.Join(t.TempDir(), "none.json"), false, nil); err == nil {
		t.Error("found a state where there is none")
	}
	empty := filepath.Join(t.TempDir(), "empty.json")
	os.WriteFile(empty, nil, 0o600)
	if _, err := RecoverState(empty, filepath.Join(t.TempDir(), "new.json"), nil); err == nil {
		t.Error("recovered something from an empty file")
	}
}
