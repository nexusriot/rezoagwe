package model

import (
	"path/filepath"
	"testing"
	"time"
)

// A save that queued behind another used to write the roster as it was before
// it queued, so the last file on disk could be older than the one before it.
func TestAQueuedSaveWritesTheCurrentRoster(t *testing.T) {
	path := filepath.Join(t.TempDir(), "roster.json")
	m := NewModel(9999, time.Minute, path)

	m.saveMu.Lock() // another save is in progress
	done := make(chan struct{})
	go func() { m.RegisterNode("10.0.0.1:3137", ""); close(done) }()
	for len(m.GetNodes()) == 0 {
		time.Sleep(time.Millisecond)
	}
	time.Sleep(20 * time.Millisecond) // let it reach the queue
	m.mu.Lock()
	m.nodes["10.0.0.2:3137"] = NodeInfo{Addr: "10.0.0.2:3137"}
	m.mu.Unlock()
	m.saveMu.Unlock()
	<-done

	if got := NewModel(9999, time.Minute, path).GetNodes(); len(got) != 2 {
		t.Fatalf("on disk: %v, want both nodes", got)
	}
}
