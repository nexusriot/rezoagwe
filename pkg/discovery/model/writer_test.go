package model

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	pb "github.com/nexusriot/rezoagwe/pkg/proto"
)

func incr(t *testing.T, kv *KVStore, n int64) {
	t.Helper()
	if _, err := kv.Increment("hits", n); err != nil {
		t.Fatal(err)
	}
}

func hits(kv *KVStore) string { v, _ := kv.Get("hits"); return v }

func share(from, to *KVStore) {
	for _, u := range from.Updates() {
		to.Apply(u)
	}
}

// crash abandons a model as a killed process would: nothing more is saved.
func crash(m *Model) {
	m.persister.mu.Lock()
	m.persister.blocked = true
	m.persister.mu.Unlock()
	m.Close()
}

func copyFile(t *testing.T, from, to string) {
	t.Helper()
	data, err := os.ReadFile(from)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(to, data, 0o600); err != nil {
		t.Fatal(err)
	}
}

// A node that comes back with less than it had published used to repeat the
// numbers it had already used, and its peers took those increments for old ones.
func TestIncrementsAfterLostStateStillCount(t *testing.T) {
	for _, mode := range []string{"snapshot", "journal", "disk"} {
		t.Run(mode+" crash", func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "node.json")
			peer := NewKVStore("peer")
			m := diskModel(t, path, mode)
			incr(t, m.Store, 3)
			m.Flush()
			incr(t, m.Store, 4) // published, never saved
			share(m.Store, peer)
			crash(m)

			m = diskModel(t, path, mode)
			defer m.Close()
			incr(t, m.Store, 2)
			share(m.Store, peer)
			share(peer, m.Store)
			if hits(peer) != "9" || hits(m.Store) != "9" {
				t.Fatalf("peer reads %s and the node %s, want 9", hits(peer), hits(m.Store))
			}
		})
	}

	t.Run("older state file put back", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "node.json")
		peer := NewKVStore("peer")
		m := diskModel(t, path, "")
		incr(t, m.Store, 3)
		m.Close()
		copyFile(t, path, path+".backup")
		m = diskModel(t, path, "")
		incr(t, m.Store, 4)
		share(m.Store, peer)
		m.Close()
		copyFile(t, path+".backup", path)

		m = diskModel(t, path, "")
		defer m.Close()
		incr(t, m.Store, 2)
		share(m.Store, peer)
		if hits(peer) != "9" {
			t.Fatalf("peer reads %s, want 9", hits(peer))
		}
	})
}

// Nothing on this machine can tell when every file was put back together. The
// first peer to answer can.
func TestAWriterThatFindsItsOwnNumbersElsewhereStartsAgain(t *testing.T) {
	peer, kv := NewKVStore("peer"), NewKVStore("n")
	kv.SetWriter("w", false)
	incr(t, kv, 3)
	kv.AddElement("tags", "x")
	old := kv.State()
	incr(t, kv, 4)
	share(kv, peer)

	back := NewKVStore("n")
	back.LoadState(old)
	back.SetWriter("w", false)
	share(peer, back)
	if w, _, _ := back.Writer(); w == "w" {
		t.Fatalf("still writing as %s", w)
	}
	incr(t, back, 2)
	share(back, peer)
	if hits(peer) != "9" {
		t.Fatalf("peer reads %s, want 9", hits(peer))
	}

	// Its own state coming back is not a sign of anything.
	w, _, _ := back.Writer()
	share(peer, back)
	if now, _, _ := back.Writer(); now != w {
		t.Fatal("took a new writer id with nothing lost")
	}
}

// Every new id is an entry each counter keeps for good, so an ordinary restart
// must not cost one.
func TestACleanRestartKeepsTheWriter(t *testing.T) {
	for _, mode := range []string{"snapshot", "journal-sync", "disk"} {
		path := filepath.Join(t.TempDir(), "node.json")
		m := diskModel(t, path, mode)
		incr(t, m.Store, 1)
		first, _, _ := m.Store.Writer()
		for i := 0; i < 3; i++ {
			m.Close()
			m = diskModel(t, path, mode)
			if _, err := os.Stat(path + ".writer"); err == nil {
				t.Fatalf("%s: the file is still there while the node runs", mode)
			}
			if w, _, _ := m.Store.Writer(); w != first {
				t.Fatalf("%s: writer changed from %s to %s", mode, first, w)
			}
			before := m.Store.Clock()
			if u := m.Store.Set("other", mode); u.Version.Counter != before+1 {
				t.Fatalf("%s: a clean restart skipped versions: %d to %d", mode, before, u.Version.Counter)
			}
		}
		m.Close()
	}
}

// A plain write made after a rollback used to take a version the node had
// already published for another value. Neither is newer, so the replicas
// disagreed for good.
func TestAWriteAfterLostStateIsNewerThanWhatWasLost(t *testing.T) {
	path := filepath.Join(t.TempDir(), "node.json")
	peer := NewKVStore("peer")
	m := diskModel(t, path, "")
	m.Store.Set("k", "saved")
	m.Flush()
	m.Store.Set("k", "lost")
	m.Store.Set("other", "lost too")
	share(m.Store, peer)
	crash(m)

	// A restart that writes nothing must not make the next one look clean.
	m = diskModel(t, path, "")
	m.Close()
	if _, err := os.Stat(path + ".writer"); err == nil {
		t.Fatal("vouched for a state that is behind")
	}

	m = diskModel(t, path, "")
	defer m.Close()
	m.Store.Set("k", "after")
	next := m.Store.Set("n", "1").Version.Counter
	share(m.Store, peer)
	share(peer, m.Store)
	for _, kv := range []*KVStore{m.Store, peer} {
		if v, _ := kv.Get("k"); v != "after" {
			t.Errorf("%s reads %q, want the newest write", kv.NodeID(), v)
		}
		if v, _ := kv.Get("other"); v != "lost too" {
			t.Errorf("%s did not recover the lost write: %q", kv.NodeID(), v)
		}
	}
	if u := m.Store.Set("n", "2"); u.Version.Counter != next+1 {
		t.Errorf("skipped again: %d to %d", next, u.Version.Counter)
	}
}

// With state and vouching file put back together, the first of its own lost
// writes to come back is the sign, and more may still be on the way.
func TestANodeShownAWriteItLostSkipsTheRest(t *testing.T) {
	kv, peer := NewKVStore("n"), NewKVStore("peer")
	first := kv.Set("a", "1")
	second := kv.Set("b", "lost")
	peer.Apply(first)
	peer.Apply(second)

	back := NewKVStore("n")
	back.Apply(first)
	back.Set("b", "new")
	share(back, peer)
	if v, _ := peer.Get("b"); v != "new" {
		t.Fatalf("peer reads %q, want the newest write", v)
	}
	// Once only, or two nodes sharing an identity would use up the counter.
	before := back.Clock()
	u := first
	u.Version.Counter = before + 10
	back.Apply(u)
	if got := back.Set("b", "newer").Version.Counter; got != before+11 {
		t.Fatalf("clock went from %d to %d", before, got)
	}
}

// The versions issued after one loss can be lost as well. A skip of a fixed
// distance from the same saved clock then led to the same versions again.
func TestLosingStateTwiceDoesNotRepeatAVersion(t *testing.T) {
	path := filepath.Join(t.TempDir(), "node.json")
	m := diskModel(t, path, "")
	m.Store.Set("k", "saved")
	m.Flush()
	crash(m)
	var versions []uint64
	var lines []uint64
	for range 2 {
		time.Sleep(3 * time.Millisecond) // no process restarts within one
		m = diskModel(t, path, "")
		versions = append(versions, m.Store.Set("k", "lost").Version.Counter)
		lines = append(lines, m.NextChatSeq())
		crash(m)
	}
	if versions[1] <= versions[0] || lines[1] <= lines[0] {
		t.Fatalf("repeated itself: versions %v, lines %v", versions, lines)
	}
}

func TestAFreshStartNeedsNoWorkingClock(t *testing.T) {
	for _, now := range []time.Time{{}, time.UnixMilli(0), time.UnixMilli(1 << 60)} {
		if got := freshStart(2*RunAlign+7, now); got != 2*RunAlign+minSkip {
			t.Errorf("at %v: %d", now, got)
		}
	}
	const full = MaxVersionCounter - 5
	if got := freshStart(full, time.Now()); got != full {
		t.Errorf("no room left, but went to %d", got)
	}
}

func say(m *Model, text string) pb.ChatEntry {
	e := pb.ChatEntry{TS: 1, Text: text, Node: m.NodeID, Seq: m.NextChatSeq()}
	m.AppendChat(e)
	return e
}

// Peers drop a line whose number they have seen, so a node that came back with
// older state was not heard until it had caught up with itself.
func TestChatNumbersAreNotReusedAfterLostState(t *testing.T) {
	path := filepath.Join(t.TempDir(), "node.json")
	m := diskModel(t, path, "")
	say(m, "one")
	m.Close()

	m = diskModel(t, path, "")
	if e := say(m, "two"); e.Seq != 2 {
		t.Fatalf("a clean restart went on at %d, want 2", e.Seq)
	}
	m.Flush()
	copyFile(t, path, path+".old")
	last := say(m, "three")
	m.Close()

	// Only chat tells the copy from the current state: the clock is the same.
	copyFile(t, path+".old", path)
	m = diskModel(t, path, "")
	start := m.ChatSeq()
	if start <= last.Seq || start%RunAlign != 0 {
		t.Fatalf("starts at %d after losing line %d", start, last.Seq)
	}
	m.Store.Set("k", "v") // no longer behind, so the next start is a clean one
	m.Close()
	m = diskModel(t, path, "")
	defer m.Close()
	if e := say(m, "four"); e.Seq != start+1 {
		t.Fatalf("went on at %d, want %d", e.Seq, start+1)
	}
}

// With state and vouching file put back together, its own line coming back from
// a peer is what gives it away.
func TestANodeShownALineItLostStartsAFreshRun(t *testing.T) {
	m := NewModel(Config{})
	defer m.Close()
	say(m, "one")
	m.CheckChatSeq([]pb.ChatEntry{{Node: m.NodeID, Seq: 1}, {Node: "peer", Seq: 9}})
	if got := m.ChatSeq(); got != 1 {
		t.Fatalf("moved to %d with nothing lost", got)
	}
	m.CheckChatSeq([]pb.ChatEntry{{Node: m.NodeID, Seq: 4}})
	start := m.ChatSeq()
	if start <= 4 || start%RunAlign != 0 {
		t.Fatalf("starts at %d", start)
	}
	m.CheckChatSeq([]pb.ChatEntry{{Node: m.NodeID, Seq: start + 9}})
	if got := m.ChatSeq(); got != start {
		t.Fatalf("moved again, to %d: two nodes sharing an identity would never stop", got)
	}
}
