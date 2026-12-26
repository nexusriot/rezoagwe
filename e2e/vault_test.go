package e2e

import (
	"strings"
	"testing"
)

// The script of node-vault stops and starts one node with and without its keys,
// and stores what it saw at each step.
func TestStoredDataIsEncryptedAndNeedsItsKey(t *testing.T) {
	eventually(t, "node-vault to get through its script", settle, func() (bool, string) {
		if err := vaulted.ready(); err != nil {
			return false, err.Error()
		}
		_, _, ok := vaulted.get(t, "after")
		return ok, "not yet"
	})
	note := func(key string) string {
		v, _, _ := vaulted.get(t, key)
		return strings.TrimSpace(v)
	}
	if got := note("shown"); !strings.HasSuffix(got, " then 0") || strings.HasPrefix(got, "0") {
		t.Errorf("files that show data before and after a key was given: %q", got)
	}
	if got := note("args"); got != "0" {
		t.Errorf("the pre-shared key is in the process list %s times", got)
	}
	if got := note("export"); got != "0" {
		t.Errorf("an export with a password shows its values: %q", got)
	}
	if got := note("refused"); !strings.Contains(got, "-password-file") {
		t.Errorf("import without the password said %q", got)
	}
	if got := note("imported"); !strings.Contains(got, "applied") {
		t.Errorf("import with the password said %q", got)
	}
	if got := note("started"); !strings.HasPrefix(got, "1 1 ") || !strings.Contains(got, "no key was given") {
		t.Errorf("starting without the key, and with a wrong one, ended with %q", got)
	}
	if got := note("after"); got != "0" {
		t.Errorf("files that show data after the key was changed: %q", got)
	}
	if got := note("secret"); !strings.HasPrefix(got, "plainly-visible 123") {
		t.Errorf("the value is gone: %.40q", got)
	}
	if id := vaulted.health(t).NodeID; !strings.Contains(note("id"), id) {
		t.Errorf("came back as another node: %s, was %s", id, note("id"))
	}
}
