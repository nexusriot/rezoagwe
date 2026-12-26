package model

import (
	"bytes"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	pb "github.com/nexusriot/rezoagwe/pkg/proto"
	"github.com/nexusriot/rezoagwe/pkg/vault"
)

// A key that is there from the first page to the last is listed once, whatever is
// written and deleted around it.
func TestPagesNeitherSkipNorRepeat(t *testing.T) {
	kv := NewKVStore("n")
	rnd := rand.New(rand.NewSource(1))
	for i := range 300 {
		kv.Set(fmt.Sprintf("stay/%03d", i), "v")
	}
	seen, after := map[string]int{}, ""
	for {
		p := kv.PageAfter("", "", after, 7)
		for _, e := range p.Entries {
			seen[e.Key]++
		}
		for range 5 {
			key := fmt.Sprintf("s%c/%d", 'a'+rnd.Intn(26), rnd.Intn(50))
			if rnd.Intn(2) == 0 {
				kv.Set(key, "x")
			} else {
				kv.Delete(key)
			}
		}
		if after = p.Next; after == "" {
			break
		}
	}
	for i := range 300 {
		if k := fmt.Sprintf("stay/%03d", i); seen[k] != 1 {
			t.Fatalf("%s was listed %d times", k, seen[k])
		}
	}
	for k, n := range seen {
		if n != 1 {
			t.Fatalf("%s was listed %d times", k, n)
		}
	}
	// The index against the truth, tombstones included.
	want := make([]string, 0, len(kv.store))
	for k := range kv.store {
		want = append(want, k)
	}
	slices.Sort(want)
	if !slices.Equal(kv.index.keys(), want) {
		t.Fatal("the index differs from the store")
	}
}

func TestPageFiltersAndIndexFollowsDrops(t *testing.T) {
	kv := NewKVStore("n")
	for _, k := range []string{"b/2", "a", "b/10", "c", "b/1"} {
		kv.Set(k, "v")
	}
	names := func(p Page) string {
		var out []string
		for _, e := range p.Entries {
			out = append(out, e.Key)
		}
		return strings.Join(out, " ") + "|" + p.Next
	}
	for _, c := range []struct {
		want string
		page Page
	}{
		{"b/1 b/10|b/10", kv.PageAfter("b/", "", "", 2)},
		{"b/2|", kv.PageAfter("b/", "", "b/10", 2)},
		{"b/1 b/10|b/10", kv.PageAfter("", "/1", "", 2)},
		{"|", kv.PageAfter("zz", "", "", 2)},
	} {
		if got := names(c.page); got != c.want {
			t.Errorf("got %q, want %q", got, c.want)
		}
	}
	kv.mu.Lock()
	kv.dropLocked("b/1")
	kv.mu.Unlock()
	if entries, total := kv.PageAt("b/", 0, 5); total != 2 || kv.PageAfter("b/", "", "", 5).Entries[0].Key != "b/10" {
		t.Fatalf("a dropped key is still listed: %d, %v", total, entries)
	}
	kv.Set("b/1", "again")
	if entries, total := kv.PageAt("b/", 1, 5); total != 3 || len(entries) != 2 || entries[0].Key != "b/10" {
		t.Fatalf("%d of %d", len(entries), total)
	}
}

func TestPartsAreBoundedByBytes(t *testing.T) {
	kv := NewKVStore("n")
	for _, k := range []string{"a", "b", "c"} {
		kv.Set(k, strings.Repeat("x", 600))
	}
	for _, c := range []struct{ maxBytes, want int }{{1500, 2}, {100, 1}, {1 << 20, 3}} {
		if out, covered := kv.UpdatesUpTo([]string{"a", "b", "c"}, 10, c.maxBytes); len(out) != c.want || covered != c.want {
			t.Errorf("within %d bytes: %d entries, %d keys, want %d", c.maxBytes, len(out), covered, c.want)
		}
	}
	if out, covered := kv.UpdatesUpTo([]string{"a", "gone", "b", "c"}, 2, 1<<20); len(out) != 2 || covered != 3 {
		t.Errorf("%d entries, %d keys", len(out), covered)
	}
}

func TestHoldsATypedValueOnlyWithEveryPartOfIt(t *testing.T) {
	a, b := NewKVStore("a"), NewKVStore("b")
	a.Increment("n", 1)
	mine, _ := b.Increment("n", 1)
	held := b.UpdatesFor([]string{"n"})[0]
	if b.Holds(mine) != HoldsIt {
		t.Error("its own value is not held")
	}
	other := held
	other.Value = `[["a",5,0]]`
	if b.Holds(other) == HoldsIt {
		t.Error("claims an increment that it does not have")
	}
	b.Apply(other)
	if b.Holds(other) != HoldsIt {
		t.Error("the merged value does not hold its part")
	}
}

func TestOnlySignedLinesAreGivenForAnAuthor(t *testing.T) {
	m := NewModel(Config{NodeAddr: ":1"})
	signed := chatLine(1)
	signed.Key, signed.Sig = "k", "s"
	m.AppendChat(chatLine(0))
	m.AppendChat(signed)
	if got := m.ChatOf("ann", []uint64{1, 2, 3}); len(got) != 1 || got[0].Seq != 2 {
		t.Errorf("%+v", got)
	}
}

func chatLine(i int) pb.ChatEntry {
	return pb.ChatEntry{TS: int64(1000 + i), Sender: "s:1", Nick: "ann", Text: fmt.Sprintf("line %d", i), Seq: uint64(i + 1), Node: "ann"}
}

func openChatModel(t *testing.T, path string, keep int, v *vault.Vault) *Model {
	t.Helper()
	m, err := Open(Config{NodeAddr: ":1", DataPath: path, ChatHistory: keep, Vault: v})
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func readBack(t *testing.T, m *Model, query string) (out []string) {
	t.Helper()
	for before := ""; ; {
		lines, next, err := m.ChatPage(before, query, 70)
		if err != nil {
			t.Fatal(err)
		}
		var page []string
		for _, e := range lines {
			page = append(page, e.Text)
		}
		out = append(page, out...)
		if before = next; before == "" {
			return out
		}
	}
}

func TestChatHistoryOutlivesTheRecentLines(t *testing.T) {
	for name, v := range map[string]*vault.Vault{"plain": nil, "encrypted": vault.New("key")} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "s.json")
			m := openChatModel(t, path, 1000, v)
			for i := range 1200 {
				if i != 900 {
					m.AppendChat(chatLine(i))
				}
			}
			m.InsertChat(chatLine(900)) // recovered late
			m.Close()
			raw, err := os.ReadFile(ChatPath(path))
			if err != nil || bytes.Contains(raw, []byte("line 900")) != (v == nil) {
				t.Fatalf("history file: %v", err)
			}

			m = openChatModel(t, path, 1000, v)
			got := readBack(t, m, "")
			if len(got) != 1000 || got[0] != "line 200" || got[999] != "line 1199" || got[700] != "line 900" {
				t.Fatalf("%d lines, %s … %s", len(got), got[0], got[len(got)-1])
			}
			if n := len(m.ChatLog()); n != chatRing {
				t.Fatalf("%d recent lines", n)
			}
			if hits := readBack(t, m, "LINE 90"); len(hits) != 10 {
				t.Fatalf("found %v", hits)
			}
			m.Close()

			// Less is kept from now on, and then none but the recent ones.
			m = openChatModel(t, path, 600, v)
			if got := readBack(t, m, ""); len(got) != 600 || got[0] != "line 600" {
				t.Fatalf("%d lines from %s", len(got), got[0])
			}
			m.Close()
			m = openChatModel(t, path, 0, v)
			m.Close()
			if _, err := os.Stat(ChatPath(path)); !os.IsNotExist(err) {
				t.Fatal("the history is still there")
			}
		})
	}
}

func TestDamagedChatHistoryIsKeptAndTheRestRead(t *testing.T) {
	path := filepath.Join(t.TempDir(), "s.json")
	m := openChatModel(t, path, 1000, nil)
	for i := range 700 {
		m.AppendChat(chatLine(i))
	}
	m.Close()
	raw, _ := os.ReadFile(ChatPath(path))
	lines := bytes.SplitAfter(raw, []byte("\n"))
	lines[3] = []byte("{\"ts\":oops\n")
	damaged := append(bytes.Join(lines, nil), []byte(`{"ts":17`)...) // cut off
	os.WriteFile(ChatPath(path), damaged, 0o600)
	m = openChatModel(t, path, 1000, nil)
	if got := readBack(t, m, ""); len(got) != 699 || got[3] != "line 4" {
		t.Fatalf("%d lines", len(got))
	}
	if !strings.Contains(m.ChatError, "1 line(s) cannot be read") || m.LoadError != "" {
		t.Fatalf("ChatError = %q, LoadError = %q", m.ChatError, m.LoadError)
	}
	kept, _ := filepath.Glob(ChatPath(path) + ".corrupt-*")
	if len(kept) != 1 {
		t.Fatalf("set aside: %v", kept)
	}
	m.AppendChat(chatLine(700))
	m.Close()
	m = openChatModel(t, path, 1000, nil)
	defer m.Close()
	if got := readBack(t, m, ""); len(got) != 700 || m.ChatError != "" {
		t.Fatalf("%d lines, %q", len(got), m.ChatError)
	}
}

// A cursor stays where it is when lines arrive on either side of it, and the same
// words twice in one second are two lines.
func TestChatPagesHoldStillWhileLinesArrive(t *testing.T) {
	m := NewModel(Config{NodeAddr: ":1", ChatHistory: 5000})
	same := pb.ChatEntry{TS: 5000, Text: "ok"}
	for i := range 50 {
		m.AppendChat(chatLine(i))
	}
	for range 5 {
		m.AppendChat(same)
	}
	count, before := map[string]int{}, ""
	for i := 0; ; i++ {
		lines, next, err := m.ChatPage(before, "", 3)
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range lines {
			count[e.Text]++
		}
		m.AppendChat(pb.ChatEntry{TS: 5000, Text: fmt.Sprint("new ", i)})
		if before = next; before == "" {
			break
		}
	}
	if count["ok"] != 5 {
		t.Fatalf("ok was listed %d times", count["ok"])
	}
	for i := range 50 {
		if n := count[fmt.Sprintf("line %d", i)]; n != 1 {
			t.Fatalf("line %d was listed %d times", i, n)
		}
	}
	if _, _, err := m.ChatPage("nonsense", "", 3); err == nil {
		t.Fatal("a malformed cursor was taken")
	}
}
