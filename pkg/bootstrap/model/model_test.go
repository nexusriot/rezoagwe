package model

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/nexusriot/rezoagwe/pkg/vault"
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

func TestTheRosterIsEncrypted(t *testing.T) {
	path := filepath.Join(t.TempDir(), "roster.json")
	NewModel(9999, time.Minute, path).RegisterNode("10.0.0.1:3137", "alice")
	readable := func() bool {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return bytes.Contains(data, []byte("alice"))
	}
	if !readable() {
		t.Fatal("no roster in the clear to begin with")
	}
	for _, v := range []*vault.Vault{vault.New("a"), vault.New("b", "a")} {
		m, err := Open(9999, time.Minute, path, v)
		if err != nil || len(m.GetNodes()) != 1 {
			t.Fatal(err)
		}
		if readable() {
			t.Error("the roster can be read once a key is set")
		}
	}
	before, _ := os.ReadFile(path)
	if _, err := Open(9999, time.Minute, path, vault.New("a")); !errors.Is(err, vault.ErrWrongKey) {
		t.Errorf("with the wrong key: %v", err)
	}
	if after, _ := os.ReadFile(path); !bytes.Equal(before, after) {
		t.Error("a roster that could not be read was replaced")
	}
}
