package node

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nexusriot/rezoagwe/pkg/transport"
	"github.com/nexusriot/rezoagwe/pkg/vault"
)

func storedNode(t *testing.T, dir string, v *vault.Vault) (*Node, error) {
	t.Helper()
	n, err := New(Config{
		NodeAddr: "10.0.0.1:3137", Transport: transport.NewMemNet(1).Node("10.0.0.1:3137"),
		DataPath: filepath.Join(dir, "n.json"), Vault: v,
		Snapshot: SnapshotConfig{Dir: filepath.Join(dir, "snap"), Interval: idleInterval},
	}, nil)
	if err == nil {
		n.Start()
		t.Cleanup(n.Stop)
	}
	return n, err
}

func TestSnapshotsAreEncryptedAndRestorable(t *testing.T) {
	dir := t.TempDir()
	n, err := storedNode(t, dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	n.Set("colour", "visible", 0)
	plain, err := n.WriteSnapshot()
	if err != nil {
		t.Fatal(err)
	}
	n.Stop()
	// Snapshot names go by the second.
	older := filepath.Join(filepath.Dir(plain), "rezoagwe-20200101-000000.json")
	if err := os.Rename(plain, older); err != nil {
		t.Fatal(err)
	}

	if n, err = storedNode(t, dir, vault.New("k")); err != nil {
		t.Fatal(err)
	}
	path, err := n.WriteSnapshot()
	if err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(path)
	if !vault.Sealed(data) || bytes.Contains(data, []byte("visible")) {
		t.Fatal("the snapshot can be read")
	}
	if files := n.Diagnostics().PlainFiles; len(files) != 1 || files[0] != older {
		t.Errorf("readable files named: %v", files)
	}
	if r := n.DiagnosticsReport(); !strings.Contains(r, "1 older file(s) are not encrypted") || !strings.Contains(r, "stored data     encrypted\n") {
		t.Errorf("report:\n%s", r)
	}

	n.Set("colour", "changed", 0)
	if res, err := n.ImportEntries(data, true); err != nil || res.Applied != 1 {
		t.Errorf("import of its own snapshot: %+v, %v", res, err)
	}
	if v, _ := n.Model.Store.Get("colour"); v != "visible" {
		t.Errorf("colour = %q", v)
	}
	if _, err := n.PreviewRestore(data, nil, false, false); err != nil {
		t.Errorf("preview: %v", err)
	}
	other := vault.New("a password").Seal(vault.Export, []byte("{}"))
	if _, err := n.ImportEntries(other, false); !errors.Is(err, vault.ErrLocked) || !strings.Contains(err.Error(), "password") {
		t.Errorf("import of a password-protected export: %v", err)
	}
	n.Stop()

	if _, err := storedNode(t, dir, vault.New("wrong")); !errors.Is(err, vault.ErrWrongKey) || !strings.Contains(err.Error(), "n.json") {
		t.Errorf("start with the wrong key: %v", err)
	}
}
