package members

import (
	"encoding/base64"
	"path/filepath"
	"testing"

	pb "github.com/nexusriot/rezoagwe/pkg/proto"
)

func TestPrivateRulesAreKeptAndOnlyAnAdministratorMakesThem(t *testing.T) {
	path := filepath.Join(t.TempDir(), "m")
	open := func(cfg Config) *List {
		cfg.Cluster = "c"
		l, err := Open(cfg)
		if err != nil {
			t.Fatal(err)
		}
		return l
	}
	set := func(l *List, readers ...string) {
		t.Helper()
		if _, err := l.SetReaders("s/", readers, false); err != nil {
			t.Fatal(err)
		}
	}
	a := open(Config{Path: path, Admins: []string{Self}})
	reader := open(Config{Admins: []string{self(a)}})
	if _, err := a.Decide(self(reader), pb.RoleReader); err != nil {
		t.Fatal(err)
	}
	a.Learn(self(reader), base64.StdEncoding.EncodeToString(reader.Identity().Public()))
	set(a, self(reader))
	first, err := a.SealValue("s/x", "v")
	if err != nil {
		t.Fatal(err)
	}
	if again := open(Config{Path: path, Admins: []string{Self}}); again.PrivateHash() != a.PrivateHash() || again.PrivateHash() == "" {
		t.Error("the rule was not kept")
	} else if v, _, ok := again.OpenValue("s/x", first); !ok || v != "v" {
		t.Errorf("%q, %v", v, ok)
	}
	if changed, err := reader.MergePrivate(a.PrivateRules()); !changed || err != nil {
		t.Errorf("%v, %v", changed, err)
	}

	// Somebody who is administrator for himself only, with a rule that looks newer.
	stranger := open(Config{Admins: []string{Self}})
	set(stranger)
	set(stranger)
	hash := reader.PrivateHash()
	if changed, _ := reader.MergePrivate(stranger.PrivateRules()); changed || reader.PrivateHash() != hash {
		t.Error("a stranger's rule was taken")
	}
	if v, _, ok := reader.OpenValue("s/x", first); !ok || v != "v" {
		t.Errorf("a stranger's rule took the value away: %q, %v", v, ok)
	}

	// Encrypted with a key that was replaced, a value is encrypted anew when it is written.
	set(a)
	if a.SealedRight("s/x", first) {
		t.Error("the key was not replaced")
	}
	if now, err := a.SealValue("s/x", first); err != nil || !a.SealedRight("s/x", now) {
		t.Errorf("still with the old key: %v", err)
	}
	// It belongs to its key: under another name nobody can read it.
	if kept, _ := reader.SealValue("other", first); kept != first {
		t.Errorf("%q", kept)
	}
}
