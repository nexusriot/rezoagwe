package model

import (
	"bytes"
	"encoding/base64"
	"errors"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nexusriot/rezoagwe/pkg/vault"
)

func openSealed(t *testing.T, path, mode string, v *vault.Vault) *Model {
	t.Helper()
	m, err := Open(Config{NodeAddr: ":1", DataPath: path, Durability: mode, Vault: v})
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func allFiles(t *testing.T, dir string) map[string]string {
	t.Helper()
	out := map[string]string{}
	filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			data, _ := os.ReadFile(p)
			out[p] = string(data)
		}
		return err
	})
	return out
}

// readable returns the files that show any of the test's data.
func readableFiles(t *testing.T, dir string) (names []string) {
	t.Helper()
	for name, data := range allFiles(t, dir) {
		for _, line := range strings.Split(data, "\n") {
			raw, _ := base64.StdEncoding.DecodeString(line)
			if strings.Contains(line, "visible") || bytes.Contains(raw, []byte("visible")) {
				names = append(names, name)
				break
			}
		}
	}
	return names
}

var bigValue = strings.Repeat("visible value ", 50) // not kept in memory in the disk modes

func fillVisible(m *Model) {
	m.Store.Set("visible-key", "visible")
	m.Store.Set("visible-big", bigValue)
	m.Store.Set("visible-gone", "visible")
	m.Store.Delete("visible-gone")
	m.Flush()
	m.Store.Set("visible-late", "visible")
	m.Flush()
}

func checkFilled(t *testing.T, m *Model, id string) {
	t.Helper()
	if m.NodeID != id {
		t.Fatal("the node lost its identity")
	}
	for k, want := range map[string]string{"visible-key": "visible", "visible-big": bigValue, "visible-late": "visible"} {
		if got, ok := m.Store.Get(k); !ok || got != want {
			t.Errorf("%s = %.20q, %v", k, got, ok)
		}
	}
	if m.Store.Len() != 3 || m.Store.Tombstones() != 1 {
		t.Errorf("%d keys, %d tombstones", m.Store.Len(), m.Store.Tombstones())
	}
	if h := m.PersistenceHealth(); h.Error != "" || h.Damaged != "" || h.RecoveryFile != "" {
		t.Errorf("health: %+v", h)
	}
}

func TestStoredDataIsEncryptedAndChangesKey(t *testing.T) {
	for _, mode := range DurabilityModes {
		t.Run(mode, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "n.json")
			m := openSealed(t, path, mode, nil)
			id := m.NodeID
			fillVisible(m)
			m.Close()
			if len(readableFiles(t, dir)) == 0 {
				t.Fatal("the check for readable data finds none where there is some")
			}

			steps := []struct {
				name   string
				v      func() *vault.Vault
				hidden bool
			}{
				{"turned on", func() *vault.Vault { return vault.New("one") }, true},
				{"started again", func() *vault.Vault { return vault.New("one") }, true},
				{"another key", func() *vault.Vault { return vault.New("two", "one") }, true},
				{"old key dropped", func() *vault.Vault { return vault.New("two") }, true},
				{"turned off", func() *vault.Vault { return vault.New("", "two") }, false},
				{"no key", func() *vault.Vault { return nil }, false},
			}
			for _, s := range steps {
				m := openSealed(t, path, mode, s.v())
				// Before anything is written, and while the node runs.
				if got := readableFiles(t, dir); (len(got) == 0) != s.hidden {
					t.Errorf("%s: readable: %v", s.name, got)
				}
				if behind := m.chatSkipped; behind {
					t.Errorf("%s: a clean stop was not recognised", s.name)
				}
				checkFilled(t, m, id)
				m.Store.Set("visible-key", "changed")
				m.Store.Set("visible-key", "visible")
				m.Flush()
				m.Close()
				if got := readableFiles(t, dir); (len(got) == 0) != s.hidden {
					t.Errorf("%s, after closing: readable: %v", s.name, got)
				}
			}
		})
	}
}

// Starting without the right key used to be indistinguishable from damage, which
// is set aside, and the node starts over as a new one.
func TestALockedStateIsLeftAlone(t *testing.T) {
	for _, mode := range DurabilityModes {
		dir := t.TempDir()
		path := filepath.Join(dir, "n.json")
		m := openSealed(t, path, mode, vault.New("right"))
		id := m.NodeID
		fillVisible(m)
		m.Close()
		before := allFiles(t, dir)
		for _, other := range DurabilityModes {
			for want, v := range map[error]*vault.Vault{vault.ErrNoKey: nil, vault.ErrWrongKey: vault.New("wrong")} {
				if _, err := Open(Config{NodeAddr: ":1", DataPath: path, Durability: other, Vault: v}); !errors.Is(err, want) {
					t.Fatalf("%s read as %s: %v, want %v", mode, other, err, want)
				}
			}
		}
		if !maps.Equal(before, allFiles(t, dir)) {
			t.Fatalf("%s: files were changed", mode)
		}
		if _, err := InspectState(path, false, nil); !errors.Is(err, vault.ErrNoKey) {
			t.Errorf("inspect: %v", err)
		}
		m = openSealed(t, path, mode, vault.New("right"))
		checkFilled(t, m, id)
		m.Close()
	}
}

func TestAnEncryptedStateMovesBetweenModes(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "n.json")
	v := func() *vault.Vault { return vault.New("k") }
	m := openSealed(t, path, "snapshot", v())
	id := m.NodeID
	fillVisible(m)
	m.Close()
	for _, mode := range []string{"disk", "journal", "disk-sync", "snapshot", "journal-sync", "disk"} {
		m := openSealed(t, path, mode, v())
		checkFilled(t, m, id)
		m.Store.Set("visible-key", "visible")
		m.Close()
		if got := readableFiles(t, dir); len(got) > 0 {
			t.Fatalf("%s: readable: %v", mode, got)
		}
	}
	if got := PlainLeftovers(path); len(got) != 0 {
		t.Errorf("encrypted copies reported as readable: %v", got)
	}
}

func TestAnEncryptedStateSurvivesACrash(t *testing.T) {
	for _, mode := range []string{"journal", "disk"} {
		dir := t.TempDir()
		path := filepath.Join(dir, "n.json")
		m := openSealed(t, path, mode, vault.New("k"))
		id := m.NodeID
		fillVisible(m)
		crashed := t.TempDir()
		for name, data := range allFiles(t, dir) {
			to := filepath.Join(crashed, strings.TrimPrefix(name, dir))
			os.MkdirAll(filepath.Dir(to), 0o700)
			if err := os.WriteFile(to, []byte(data), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		m.Close()
		last := filepath.Join(crashed, "n.json.wal")
		if mode == "disk" {
			last = segmentPath(filepath.Join(crashed, "n.db"), 1)
		}
		f, err := os.OpenFile(last, os.O_APPEND|os.O_WRONLY, 0)
		if err != nil {
			t.Fatal(err)
		}
		f.Write([]byte{0, 0, 1, 0, 9, 9, 9}) // a record cut short
		f.Close()
		m = openSealed(t, filepath.Join(crashed, "n.json"), mode, vault.New("k"))
		if m.NodeID != id || !m.chatSkipped {
			t.Errorf("%s: identity kept: %v, fresh start: %v", mode, m.NodeID == id, m.chatSkipped)
		}
		checkFilled(t, m, id)
		m.Close()
	}
}

func TestDamageInAnEncryptedState(t *testing.T) {
	flip := func(t *testing.T, file string, at int) {
		data, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		if at < 0 {
			at += len(data)
		}
		data[at] ^= 1
		os.WriteFile(file, data, 0o600)
	}
	t.Run("snapshot", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "n.json")
		m := openSealed(t, path, "snapshot", vault.New("k"))
		fillVisible(m)
		m.Close()
		flip(t, path, -40)
		r, err := InspectState(path, false, vault.New("k"))
		if err != nil || r.Outcome != StateSetAside || r.Complete {
			t.Fatalf("%+v, %v", r, err)
		}
		m = openSealed(t, path, "snapshot", vault.New("k"))
		defer m.Close()
		if m.LoadError == "" || m.PersistenceHealth().RecoveryFile == "" {
			t.Error("damage was not reported, or the file not kept")
		}
	})
	t.Run("disk", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "n.json")
		seg := segmentPath(diskDirOf(path), 1)
		m := openSealed(t, path, "disk", vault.New("k"))
		id := m.NodeID
		m.Store.Set("first", bigValue)
		m.Flush()
		size := func() int {
			info, err := os.Stat(seg)
			if err != nil {
				t.Fatal(err)
			}
			return int(info.Size())
		}
		at := size()
		m.Store.Set("second", bigValue)
		m.Flush()
		m.Store.Set("third", bigValue)
		m.Close()
		flip(t, seg, at+1) // the length of the first record after "first"

		r, err := InspectState(path, false, vault.New("k"))
		if err != nil || r.Outcome != StateRepairs || !r.Encrypted {
			t.Fatalf("%+v, %v", r, err)
		}
		out := filepath.Join(t.TempDir(), "out.json")
		if _, err := RecoverState(path, out, vault.New("k")); err != nil {
			t.Fatal(err)
		}
		if data, _ := os.ReadFile(out); !vault.Sealed(data) {
			t.Error("what was recovered is not encrypted")
		}
		for _, p := range []string{path, out} {
			m = openSealed(t, p, "disk", vault.New("k"))
			for _, k := range []string{"first", "third"} {
				if v, _ := m.Store.Get(k); v != bigValue {
					t.Errorf("%s is gone", k)
				}
			}
			if m.NodeID != id {
				t.Error("the identity is gone")
			}
			m.Close()
		}
	})
}

func TestAnEncryptedLogIsCompacted(t *testing.T) {
	defer func(s, c int64) { segmentBytes, compactMinBytes = s, c }(segmentBytes, compactMinBytes)
	segmentBytes, compactMinBytes = 8_000, 16_000
	path := filepath.Join(t.TempDir(), "n.json")
	m := openSealed(t, path, "disk", vault.New("k"))
	m.Store.Set("kept", bigValue)
	for i := 0; i < 90; i++ {
		m.Store.Set("churn", strings.Repeat("x", 1000)+string(rune('a'+i%26)))
		m.Flush()
	}
	segs, _ := listSegments(diskDirOf(path))
	if len(segs) > 5 || segs[0] == 1 {
		t.Errorf("segments %v", segs)
	}
	m.Close()
	m = openSealed(t, path, "disk", vault.New("k"))
	defer m.Close()
	if v, _ := m.Store.Get("kept"); v != bigValue || m.Store.Len() != 2 {
		t.Error("compaction lost something")
	}
}

func TestReadableLeftoversAreNamed(t *testing.T) {
	root := t.TempDir()
	legacy := filepath.Join(root, "n[1].json")
	m := NewModel(Config{NodeAddr: ":1", DataPath: legacy})
	fillVisible(m)
	m.Close()
	path, err := ProfileDataPath(legacy, "c")
	if err != nil {
		t.Fatal(err)
	}
	m = openSealed(t, path, "disk", vault.New("k"))
	m.Close()
	got := PlainLeftovers(path)
	if len(got) != 2 || got[0] != legacy || !strings.Contains(got[1], ".migrated-") {
		t.Errorf("leftovers: %v", got)
	}
}
