package model

import (
	"bytes"
	"errors"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	pb "github.com/nexusriot/rezoagwe/pkg/proto"
)

func diskModel(t *testing.T, path, mode string) *Model {
	t.Helper()
	m := NewModel(Config{NodeAddr: ":1", DataPath: path, Durability: mode})
	if m.LoadError != "" {
		t.Fatalf("load: %s", m.LoadError)
	}
	return m
}

func smallSegments(t *testing.T) {
	seg, minimum := segmentBytes, compactMinBytes
	segmentBytes, compactMinBytes = 8<<10, 16<<10
	t.Cleanup(func() { segmentBytes, compactMinBytes = seg, minimum })
}

func big(i int) string { return strings.Repeat(fmt.Sprintf("value-%d ", i), 30) }

func TestDiskModeKeepsValuesOutOfMemoryAndSurvivesARestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "node.json")
	m := diskModel(t, path, "disk")
	for i := 0; i < 20; i++ {
		m.Store.Set(fmt.Sprintf("k%d", i), big(i))
	}
	m.Store.Set("small", "x")
	m.Store.Delete("k3")
	if _, err := m.Store.Increment("hits", 7); err != nil {
		t.Fatal(err)
	}
	m.AppendChat(pb.ChatEntry{Text: "hello"})
	before := m.Store.Updates()
	m.Flush()
	for k, e := range m.Store.store {
		if e.stale || len(e.Value) > inlineValueBytes {
			t.Fatalf("%s is still in memory after a flush", k)
		}
	}
	if got := m.Store.Updates(); !reflect.DeepEqual(got, before) {
		t.Fatal("reading back from disk changed the store")
	}
	root, _ := m.Store.TreeNode("")
	id, clock := m.NodeID, m.Store.Clock()
	m.Close()

	m = diskModel(t, path, "disk")
	defer m.Close()
	if got := m.Store.Updates(); !reflect.DeepEqual(got, before) {
		t.Fatal("a restart changed the store")
	}
	if again, _ := m.Store.TreeNode(""); again != root {
		t.Fatalf("tree root %v after a restart, was %v", again, root)
	}
	if m.NodeID != id || m.Store.Clock() != clock || len(m.ChatLog()) != 1 {
		t.Fatalf("identity, clock or chat lost: %s %d %v", m.NodeID, m.Store.Clock(), m.ChatLog())
	}
}

// Random mutations over tiny segments, with restarts: whatever compaction does
// to the files, the store has to match one that never touched a disk.
func TestDiskLogMatchesAMemoryStoreThroughCompaction(t *testing.T) {
	smallSegments(t)
	path := filepath.Join(t.TempDir(), "node.json")
	rnd := rand.New(rand.NewSource(1))
	now := time.Unix(1_800_000_000, 0)
	m := diskModel(t, path, "disk")
	mem := NewKVStore(m.NodeID)
	writer, _, _ := m.Store.Writer()
	mem.SetWriter(writer, false)
	mem.SetClock(func() time.Time { return now })
	m.Store.SetClock(func() time.Time { return now })
	for i := 0; i < 3000; i++ {
		k := fmt.Sprintf("k%d", rnd.Intn(40))
		for _, kv := range []*KVStore{mem, m.Store} {
			switch i % 10 {
			case 0:
				kv.Delete(k)
			case 1:
				kv.Increment("c"+k, 1)
			case 2:
				kv.GCTombstones(30 * time.Second)
			default:
				kv.Set(k, big(i))
			}
		}
		now = now.Add(time.Second)
		if i%7 == 0 {
			m.Flush()
		}
		if i%500 == 499 {
			m.Close()
			m = diskModel(t, path, "disk")
			m.Store.SetClock(func() time.Time { return now })
		}
	}
	m.Flush()
	if h := m.PersistenceHealth(); h.Error != "" {
		t.Fatal(h.Error)
	}
	m.Close()
	m = diskModel(t, path, "disk")
	defer m.Close()
	if !reflect.DeepEqual(m.Store.Updates(), mem.Updates()) {
		t.Fatal("the disk store differs from the memory one")
	}
	segs, _ := filepath.Glob(filepath.Join(filepath.Dir(path), "node.db", "*.log"))
	var total int64
	for _, s := range segs {
		info, _ := os.Stat(s)
		total += info.Size()
	}
	if total > 10*compactMinBytes {
		t.Fatalf("%d bytes in %d segments: nothing was reclaimed", total, len(segs))
	}
}

func TestDiskLogRecoversFromATornWriteAndRefusesDamage(t *testing.T) {
	path := filepath.Join(t.TempDir(), "node.json")
	m := diskModel(t, path, "disk")
	m.Store.Set("a", big(1))
	m.Flush()
	m.Store.Set("b", big(2))
	m.Close()
	seg := segmentPath(filepath.Join(filepath.Dir(path), "node.db"), 1)
	whole, _ := os.ReadFile(seg)

	os.WriteFile(seg, whole[:len(whole)-5], 0o600)
	m = diskModel(t, path, "disk")
	if v, _ := m.Store.Get("a"); v != big(1) {
		t.Fatal("the record before the torn one was lost")
	}
	if _, ok := m.Store.Get("b"); ok {
		t.Fatal("a torn record was read")
	}
	m.Close()

	damaged := append([]byte{}, whole...)
	damaged[20] ^= 1
	os.WriteFile(seg, damaged, 0o600)
	m = NewModel(Config{NodeAddr: ":1", DataPath: path, Durability: "disk"})
	if m.LoadError == "" {
		t.Fatal("damage in the middle of the log was accepted")
	}
	m.Store.Set("c", "new")
	m.Close()
	if after, _ := os.ReadFile(seg); !reflect.DeepEqual(after, damaged) {
		t.Fatal("a log that could not be read was written to")
	}
}

func TestAValueThatCannotBeReadIsNotServedAsEmpty(t *testing.T) {
	path := filepath.Join(t.TempDir(), "node.json")
	m := diskModel(t, path, "disk")
	defer m.Close()
	m.Store.Set("a", big(1))
	m.Flush()
	seg := segmentPath(filepath.Join(filepath.Dir(path), "node.db"), 1)
	f, _ := os.OpenFile(seg, os.O_RDWR, 0)
	f.WriteAt([]byte("XX"), m.Store.store["a"].ref.off)
	f.Close()
	if v, ok := m.Store.Get("a"); ok {
		t.Fatalf("read %q", v)
	}
	if len(m.Store.Updates()) != 0 || len(m.Store.UpdatesFor([]string{"a"})) != 0 {
		t.Fatal("an unreadable value was offered to peers")
	}
	m.Store.Set("b", "x")
	m.Flush()
	if m.PersistenceHealth().Error == "" {
		t.Fatal("the unreadable value is not reported")
	}
}

func TestChangingModeCarriesTheStoreBothWays(t *testing.T) {
	path := filepath.Join(t.TempDir(), "node.json")
	id := ""
	for i, mode := range []string{"snapshot", "disk", "journal", "disk-sync", "snapshot"} {
		m := diskModel(t, path, mode)
		if i == 0 {
			id = m.NodeID
		}
		if m.NodeID != id {
			t.Fatalf("%s: identity changed", mode)
		}
		for j := 0; j < i; j++ {
			if v, _ := m.Store.Get(fmt.Sprintf("k%d", j)); v != big(j) {
				t.Fatalf("%s: k%d = %q", mode, j, v)
			}
		}
		m.Store.Set(fmt.Sprintf("k%d", i), big(i))
		if mode == "disk-sync" {
			if err := m.FlushDurable(); err != nil {
				t.Fatal(err)
			}
		}
		m.Close()
	}
}

func TestAFailedSaveIsRetriedWithoutAnotherWrite(t *testing.T) {
	first := retryFirst
	retryFirst = 20 * time.Millisecond
	defer func() { retryFirst = first }()
	for _, mode := range []string{"snapshot", "disk"} {
		path := filepath.Join(t.TempDir(), "node.json")
		m := diskModel(t, path, mode)
		failing := make(chan struct{}, 100)
		m.persister.mu.Lock()
		m.persister.write = func(PersistState) error {
			failing <- struct{}{}
			return errors.New("no space left on device")
		}
		m.persister.mu.Unlock()
		m.Store.Set("k", "v")
		<-failing
		<-failing // retried, with nothing new to save
		m.persister.mu.Lock()
		m.persister.write = nil
		m.persister.mu.Unlock()
		deadline := time.Now().Add(5 * time.Second)
		for h := m.PersistenceHealth(); h.Pending || h.Error != ""; h = m.PersistenceHealth() {
			if time.Now().After(deadline) {
				t.Fatalf("%s: still %+v", mode, h)
			}
			time.Sleep(5 * time.Millisecond)
		}
		m.Close()
		m = diskModel(t, path, mode)
		if v, _ := m.Store.Get("k"); v != "v" {
			t.Fatalf("%s: the retried save did not hold the write", mode)
		}
		m.Close()
	}
}

func BenchmarkFlushOneChange(b *testing.B) {
	for _, mode := range []string{"snapshot", "journal", "disk"} {
		b.Run(mode, func(b *testing.B) {
			m := NewModel(Config{NodeAddr: ":1", DataPath: filepath.Join(b.TempDir(), "n.json"), Durability: mode})
			defer m.Close()
			value := strings.Repeat("x", 1024)
			for i := 0; i < 20_000; i++ {
				m.Store.Set(fmt.Sprintf("k%d", i), value)
			}
			m.Flush()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				m.Store.Set("k7", fmt.Sprint(i))
				m.Flush()
			}
		})
	}
}

// A damaged length in the newest segment looks like a write cut short. Everything
// after it used to be cut off with it, for good and without a word.
func TestDamageInTheNewestSegmentCostsOnlyItself(t *testing.T) {
	old := segmentBytes
	segmentBytes = 1200
	defer func() { segmentBytes = old }()
	for _, mode := range []string{"disk", "snapshot"} { // the latter converts the log
		t.Run(mode, func(t *testing.T) {
			path := saved(t, "disk", true) // even a clean stop cannot vouch for it now
			dir := diskDirOf(path)
			segs, err := listSegments(dir)
			if err != nil || len(segs) < 2 {
				t.Fatalf("segments %v, %v", segs, err)
			}
			last := segmentPath(dir, segs[len(segs)-1])
			damage(t, last, func(b []byte) []byte { b[0] = 0x7f; return b })
			was := map[string]string{}
			for p, data := range contents(t, path) {
				if filepath.Dir(p) == dir {
					was[filepath.Base(p)] = data
				}
			}
			want, err := InspectState(path, false, nil)
			if err != nil || want.Outcome != StateRepairs {
				t.Fatalf("%+v %v", want, err)
			}

			m := NewModel(Config{NodeAddr: ":1", DataPath: path, Durability: mode})
			h := m.PersistenceHealth()
			if m.LoadError != "" || h.Damaged == "" || h.Error != "" {
				t.Fatalf("%q, %+v", m.LoadError, h)
			}
			if m.NodeID != want.NodeID || len(m.ChatLog()) != want.ChatLines || m.Store.Len() != want.Keys {
				t.Fatalf("started with %d keys as %s, want %+v", m.Store.Len(), m.NodeID, want)
			}
			// The copy is the log exactly as it was, and stays so.
			before := m.Store.Clock()
			for i := range 20 {
				u := m.Store.Set("later", wide(fmt.Sprint(i)))
				if i == 0 && u.Version.Counter < before+minSkip {
					t.Errorf("version %d after %d: no fresh start", u.Version.Counter, before)
				}
				m.Flush()
			}
			m.Close()
			got := map[string]string{}
			for p, data := range contents(t, filepath.Join(h.Damaged, "x")) {
				got[filepath.Base(p)] = data
			}
			if !reflect.DeepEqual(got, was) {
				t.Error("the copy differs from the log as it was")
			}
			if r, err := RecoverState(h.Damaged, filepath.Join(t.TempDir(), "new.json"), nil); err != nil || r.Keys != want.Keys {
				t.Errorf("the copy cannot be recovered from: %+v %v", r, err)
			}

			// And it is over: the next start finds nothing wrong.
			m = NewModel(Config{NodeAddr: ":1", DataPath: path, Durability: mode})
			defer m.Close()
			if h := m.PersistenceHealth(); h.Damaged != "" || m.LoadError != "" || !strings.HasPrefix(first(m, "later"), "19") {
				t.Errorf("%+v %q", h, m.LoadError)
			}
		})
	}
}

func first(m *Model, key string) string { v, _ := m.Store.Get(key); return v }

// If the log cannot be set aside, nothing is cut out of it.
func TestDamageIsNotCutOutWithoutACopy(t *testing.T) {
	path := saved(t, "disk", false)
	seg := segmentPath(diskDirOf(path), 1)
	damage(t, seg, func(b []byte) []byte { b[0] = 0x7f; return b })
	before, _ := os.ReadFile(seg)
	if _, err := cutDamage(filepath.Join(diskDirOf(path), "missing"), []uint32{1}, nil); err == nil {
		t.Fatal("cut without a log")
	}
	parent := filepath.Dir(path)
	if err := os.Chmod(parent, 0o500); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(parent, 0o700)
	if f, err := os.Create(filepath.Join(parent, "probe")); err == nil {
		f.Close()
		t.Skip("permissions do not apply to this user")
	}
	m := NewModel(Config{NodeAddr: ":1", DataPath: path, Durability: "disk"})
	defer m.Close()
	if m.LoadError == "" || !m.persister.blocked {
		t.Fatal("went on without a copy")
	}
	if after, _ := os.ReadFile(seg); !bytes.Equal(before, after) {
		t.Fatal("the log changed")
	}
}

// The newest record alone can be damaged after a clean stop. That it was one is
// then no longer worth anything: the counts in it would be used again.
func TestATornRecordEndsTheTrustInACleanStop(t *testing.T) {
	path := filepath.Join(t.TempDir(), "node.json")
	peer := NewKVStore("peer")
	m := diskModel(t, path, "disk")
	incr(t, m.Store, 3)
	m.Flush()
	incr(t, m.Store, 4)
	share(m.Store, peer)
	m.Close()
	damage(t, segmentPath(diskDirOf(path), 1), func(b []byte) []byte { return b[:len(b)-1] })
	if r, err := InspectState(path, false, nil); err != nil || r.CleanStop {
		t.Errorf("%+v %v", r, err)
	}
	m = diskModel(t, path, "disk")
	defer m.Close()
	incr(t, m.Store, 2)
	share(m.Store, peer)
	if got := hits(peer); got != "9" {
		t.Errorf("the peer reads %s, want 9", got)
	}
}
