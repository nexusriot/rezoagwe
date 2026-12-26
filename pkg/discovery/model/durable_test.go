package model

import (
	"path/filepath"
	"sync"
	"testing"
)

func durableModel(t *testing.T, mode string) *Model {
	t.Helper()
	m := NewModel(Config{NodeAddr: ":1", DataPath: filepath.Join(t.TempDir(), "s.json"), Durability: mode})
	t.Cleanup(m.Close)
	return m
}

// Another writer re-marking the state dirty says nothing about whether this
// caller's write reached the disk.
func TestDurableFlushIsConfirmedUnderConcurrentWrites(t *testing.T) {
	m := durableModel(t, "journal-sync")
	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
				m.Store.Set("noise", "x")
			}
		}
	}()
	for i := 0; i < 10; i++ {
		m.Store.Set("mine", "v")
		if err := m.FlushDurable(); err != nil {
			t.Errorf("flush %d not confirmed: %v", i, err)
			break
		}
	}
	close(stop)
	wg.Wait()
}

func TestDurableFlushIsNotConfirmedWithoutSync(t *testing.T) {
	m := durableModel(t, "journal")
	m.Store.Set("k", "v")
	if err := m.FlushDurable(); err == nil {
		t.Fatal("journal mode never syncs, so durability cannot be confirmed")
	}
	m = durableModel(t, "journal-sync")
	m.Store.Set("k", "v")
	m.persister.mu.Lock() // the background flush may be reading it
	m.persister.write = func(PersistState) error { return filepath.ErrBadPattern }
	m.persister.mu.Unlock()
	if err := m.FlushDurable(); err == nil {
		t.Fatal("a failed write was confirmed as durable")
	}
}

// The background flush rewrites what an explicit one just synced.
func TestARedundantSaveDoesNotClearDurability(t *testing.T) {
	m := durableModel(t, "journal-sync")
	m.Store.Set("k", "v")
	if err := m.FlushDurable(); err != nil {
		t.Fatal(err)
	}
	during := PersistenceHealth{}
	real := m.persister.writeState
	m.persister.mu.Lock() // held around every call of the hook too
	m.persister.write = func(s PersistState) error {
		during = m.persister.Health()
		return real(s)
	}
	m.persister.mu.Unlock()
	m.Flush()
	m.persister.mu.Lock()
	defer m.persister.mu.Unlock()
	if !during.Durable || during.Pending {
		t.Fatalf("health during a redundant save = %+v, want it still durable", during)
	}
}
