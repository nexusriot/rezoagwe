package model

import (
	"errors"
	"testing"

	pb "github.com/nexusriot/rezoagwe/pkg/proto"
)

// One update carrying MaxUint64 used to exhaust the Lamport clock: every later
// local write failed with ErrClockExhausted, the clock was persisted, and the
// entry spread by anti-entropy to every replica.
func TestAnUpdatePastTheCounterCeilingIsRefused(t *testing.T) {
	kv := NewKVStore("me")
	for _, c := range []uint64{^uint64(0), MaxVersionCounter + 1} {
		applied, err := kv.ApplyWithReason(pb.KVUpdate{
			Action: pb.KVSet, Key: "k", Value: "v",
			Version: pb.Version{Counter: c, Node: "evil"},
		})
		if applied || !errors.Is(err, ErrImplausibleVersion) {
			t.Fatalf("counter %d: applied=%v err=%v, want ErrImplausibleVersion", c, applied, err)
		}
	}
	if kv.Clock() != 0 {
		t.Fatalf("a refused update moved the clock to %d", kv.Clock())
	}
	if _, err := kv.Write("k", "mine", WriteOptions{}); err != nil {
		t.Fatalf("local write after the refused update: %v", err)
	}
}

// The ceiling itself is still a legal counter, and the clock stops cleanly
// beneath it rather than wrapping.
func TestTheCounterCeilingIsAcceptedButNeverIssued(t *testing.T) {
	kv := NewKVStore("me")
	applied, err := kv.ApplyWithReason(pb.KVUpdate{
		Action: pb.KVSet, Key: "k", Value: "v",
		Version: pb.Version{Counter: MaxVersionCounter, Node: "peer"},
	})
	if !applied || err != nil {
		t.Fatalf("counter at the ceiling: applied=%v err=%v", applied, err)
	}
	if _, err := kv.Write("j", "x", WriteOptions{}); !errors.Is(err, ErrClockExhausted) {
		t.Fatalf("write past the ceiling: err=%v, want ErrClockExhausted", err)
	}
}
