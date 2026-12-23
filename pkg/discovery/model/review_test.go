package model

import (
	"errors"
	"sync"
	"testing"
	"time"

	pb "github.com/nexusriot/rezoagwe/pkg/proto"
)

// A watcher that sees the older of two writes last keeps the wrong value, so
// concurrent writers have to publish in the order the store applied them.
func TestMutationsArePublishedInTheOrderTheyWereAccepted(t *testing.T) {
	kv := NewKVStore("n")
	var seen []uint64 // delivery is serialised, so no lock of its own
	kv.SetOnMutate(func(events []KVEvent) {
		for _, ev := range events {
			seen = append(seen, ev.Update.Version.Counter)
		}
		time.Sleep(10 * time.Microsecond) // widen the window to be overtaken in
	})
	const writers, each = 8, 200
	var wg sync.WaitGroup
	for w := 0; w < writers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < each; i++ {
				kv.Set("k", "v")
			}
		}()
	}
	wg.Wait()
	if len(seen) != writers*each {
		t.Fatalf("published %d events, want %d", len(seen), writers*each)
	}
	for i, c := range seen {
		if c != uint64(i+1) {
			t.Fatalf("event %d carries version %d: published out of order", i, c)
		}
	}
}

// An update that lost the race would not have been stored at any size. Calling
// it refused reports a permanent divergence where there is none.
func TestAStaleUpdateIsNotReportedAsRefused(t *testing.T) {
	kv := NewKVStore("a")
	kv.Set("k", "small")
	kv.Set("k", "newer")
	kv.SetLimits(Limits{MaxValueBytes: 8})

	stale := pb.KVUpdate{Action: pb.KVSet, Key: "k", Value: "far too large", Version: pb.Version{Counter: 1, Node: "0"}}
	if applied, err := kv.ApplyWithReason(stale); applied || err != nil {
		t.Fatalf("stale update: applied=%v err=%v, want neither", applied, err)
	}
	stale.Version.Counter = 9
	if _, err := kv.ApplyWithReason(stale); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("newer oversized update: err=%v, want %v", err, ErrTooLarge)
	}
}

func TestEvictionReportsOnlyMembers(t *testing.T) {
	m := NewModel(Config{NodeAddr: "10.0.0.1:3137"})
	m.AddPeer("10.0.0.2:3137")
	m.RemovePeer("10.0.0.2:3137") // its goodbye
	m.TouchPeer("10.0.0.2:3137")  // a packet that was still in flight
	m.AddPeer("10.0.0.3:3137")
	time.Sleep(5 * time.Millisecond)

	got := m.EvictStalePeers(time.Millisecond)
	if len(got) != 1 || got[0].Addr != "10.0.0.3:3137" {
		t.Fatalf("evicted %+v, want only the member", got)
	}
	if _, ok := m.LastSeen("10.0.0.2:3137"); ok {
		t.Fatal("the stranger's stamp was left behind")
	}
}
