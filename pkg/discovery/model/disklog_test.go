package model

import (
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
