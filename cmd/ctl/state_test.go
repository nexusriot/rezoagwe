package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nexusriot/rezoagwe/pkg/discovery/model"
)

func TestInspectAndRecoverSayWhatIsMissing(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "node.json")
	os.WriteFile(path, []byte(`{"node_id":"n","clock":2,"entries":{"a":{"value":"1","version":{"counter":1,"node":"n"}},"b":{"val`), 0o600)

	r, err := model.InspectState(path, true, nil)
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := printState(&out, r); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"DAMAGED", "node id    n", "keys       1", "starts empty, as a new node"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("no %q in:\n%s", want, out.String())
		}
	}

	if code, err := (&command{args: []string{path}}).inspect(); code != exitDamaged || err != nil {
		t.Errorf("inspect = %d, %v", code, err)
	}
	to := filepath.Join(dir, "new.json")
	if code, err := (&command{args: []string{path, to}}).recoverState(); code != exitDamaged || err != nil {
		t.Errorf("recover = %d, %v", code, err)
	}
	if code, err := (&command{args: []string{to}}).inspect(); code != exitOK || err != nil {
		t.Errorf("inspect of the recovered file = %d, %v", code, err)
	}
	if code, err := (&command{args: []string{path, to}}).recoverState(); code != exitError || err == nil {
		t.Errorf("recover over an existing file = %d, %v", code, err)
	}
}
