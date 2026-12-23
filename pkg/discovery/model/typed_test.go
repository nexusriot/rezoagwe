package model

import (
	"fmt"
	"math/rand"
	"reflect"
	"testing"
	"time"

	pb "github.com/nexusriot/rezoagwe/pkg/proto"
)

// Replicas that have seen the same updates have to hold the same store, in
// whatever order and however often each arrived — over plain writes, deletes
// and both typed values on the same few keys, since it is where the kinds meet
// that a merge rule goes wrong.
func TestAnyDeliveryOrderConverges(t *testing.T) {
	for seed := int64(0); seed < 300; seed++ {
		rnd := rand.New(rand.NewSource(seed))
		now := time.Unix(1_800_000_000, 0)
		nodes := make([]*KVStore, 3)
		for i := range nodes {
			nodes[i] = NewKVStore(fmt.Sprintf("n%d", i))
			nodes[i].SetClock(func() time.Time { return now })
		}
		var sent []pb.KVUpdate
		for i := 0; i < 40; i++ {
			kv, key := nodes[rnd.Intn(3)], fmt.Sprintf("k%d", rnd.Intn(3))
			var u pb.KVUpdate
			switch rnd.Intn(7) {
			case 0:
				u, _ = kv.Write(key, fmt.Sprint(i), WriteOptions{Replace: true})
			case 1:
				u, _ = kv.Remove(key, WriteOptions{})
			case 2, 3:
				u, _ = kv.Increment(key, int64(rnd.Intn(9)-4))
			case 4:
				u, _ = kv.AddElement(key, fmt.Sprint(rnd.Intn(4)))
			case 5:
				u, _ = kv.RemoveElement(key, fmt.Sprint(rnd.Intn(4)))
			case 6:
				if len(sent) > 0 {
					kv.Apply(sent[rnd.Intn(len(sent))])
				}
			}
			if !u.Version.Zero() {
				sent = append(sent, u)
			}
		}
		for _, kv := range nodes {
			for range 2 {
				for _, i := range rnd.Perm(len(sent)) {
					kv.Apply(sent[i])
				}
			}
		}
		want, _ := nodes[0].TreeNode("")
		for i, kv := range nodes[1:] {
			if !reflect.DeepEqual(kv.Updates(), nodes[0].Updates()) {
				t.Fatalf("seed %d: node %d holds\n%+v\nnode 0 holds\n%+v", seed, i+1, kv.Updates(), nodes[0].Updates())
			}
			if got, _ := kv.TreeNode(""); got != want {
				t.Fatalf("seed %d: equal stores, different roots", seed)
			}
		}
	}
}

func TestConcurrentIncrementsAllCount(t *testing.T) {
	a, b := NewKVStore("a"), NewKVStore("b")
	ua, _ := a.Increment("hits", 3)
	ub, _ := b.Increment("hits", 4)
	a.Apply(ub)
	b.Apply(ua)
	for _, kv := range []*KVStore{a, b} {
		if v, _ := kv.Get("hits"); v != "7" {
			t.Fatalf("total %s, want 7", v)
		}
	}
}

// The tree is updated in place, so it has to equal one built from scratch.
func TestTheTreeMatchesARebuild(t *testing.T) {
	kv := NewKVStore("n")
	now := time.Unix(1_800_000_000, 0)
	kv.SetClock(func() time.Time { return now })
	for i := 0; i < 2000; i++ {
		k := fmt.Sprintf("k%d", i%300)
		switch i % 5 {
		case 0:
			kv.Delete(k)
		case 1:
			kv.Write(k, "v", WriteOptions{ExpiresAt: now.Unix() + 3})
		default:
			kv.Set(k, fmt.Sprint(i))
		}
		now = now.Add(time.Second)
		kv.SweepExpired()
		if i%100 == 0 {
			kv.GCTombstones(50 * time.Second)
		}
	}
	fresh := NewKVStore("n")
	fresh.LoadState(kv.State())
	if fresh.tree.hash != kv.tree.hash || fresh.tree.keys != kv.tree.keys {
		t.Fatal("the maintained tree drifted from the store")
	}
}
