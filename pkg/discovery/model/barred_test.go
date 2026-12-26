package model

import (
	"slices"
	"testing"
	"time"

	pb "github.com/nexusriot/rezoagwe/pkg/proto"
)

func TestABarredEntryCountsAsAbsentBetweenNodes(t *testing.T) {
	kv, other := NewKVStore("a"), NewKVStore("b")
	now := time.Unix(1000, 0)
	kv.SetClock(func() time.Time { return now })
	for range 5 {
		kv.Set("k", "mine")
	}
	kv.Write("ttl", "x", WriteOptions{ExpiresAt: 1010})
	other.Set("k", "theirs") // an older version
	empty, _ := NewKVStore("e").TreeNode("")
	kv.SetBar(func(u pb.KVUpdate) bool { return u.Version.Node == "a" })
	if got := kv.Barred(); !slices.Equal(got, []string{"k", "ttl"}) {
		t.Fatalf("barred %v", got)
	}
	if root, _ := kv.TreeNode(""); root != empty {
		t.Errorf("in the tree: %+v", root)
	}
	if d := kv.Digest("", 10); len(d.Entries) != 0 {
		t.Errorf("in the digest: %+v", d.Entries)
	}
	if v, ok := kv.Get("k"); !ok || v != "mine" || kv.Len() != 2 {
		t.Errorf("not readable: %q", v)
	}
	// It is asked for, and taken, although what is here is newer.
	if push, pull := kv.Reconcile(other.Digest("", 10), 9, 9); len(push) != 0 || !slices.Equal(pull, []string{"k"}) {
		t.Errorf("push %v, pull %v", push, pull)
	}
	leaf := pb.TreeLeaf{Entries: []pb.KeyVersion{{Key: "k", Version: pb.Version{Counter: 1, Node: "b"}}}}
	if push, pull := kv.ReconcileLeaf(leaf); len(push) != 0 || !slices.Equal(pull, []string{"k"}) {
		t.Errorf("push %v, pull %v", push, pull)
	}
	theirs := other.UpdatesFor([]string{"k"})[0]
	if !kv.Wants(theirs) {
		t.Error("not wanted")
	}
	if ok, err := kv.ApplyWithReason(theirs); !ok {
		t.Error(err)
	}
	if v, _ := kv.Get("k"); v != "theirs" || !slices.Equal(kv.Barred(), []string{"ttl"}) {
		t.Errorf("%q, barred %v", v, kv.Barred())
	}
	// Expiring makes it no better.
	now = time.Unix(1020, 0)
	if kv.SweepExpired() != 1 || !slices.Equal(kv.Barred(), []string{"ttl"}) {
		t.Errorf("after expiring: %v", kv.Barred())
	}
	a, _ := kv.TreeNode("")
	b, _ := other.TreeNode("")
	if a != b {
		t.Errorf("the trees differ: %+v, %+v", a, b)
	}
	now = time.Unix(9000, 0)
	if kv.GCTombstones(time.Second) != 1 || len(kv.Barred()) != 0 {
		t.Errorf("after collecting it: %v", kv.Barred())
	}
	// The tree has to be what it would be, had nothing ever been barred.
	kv.Set("z", "v")
	kv.SetBar(nil)
	fresh := NewKVStore("f")
	fresh.LoadState(kv.State())
	a, _ = kv.TreeNode("")
	if b, _ = fresh.TreeNode(""); a != b || a.Keys != 2 {
		t.Errorf("%+v, afresh %+v", a, b)
	}
}
