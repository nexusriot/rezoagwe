package node

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nexusriot/rezoagwe/pkg/hooks"
	"github.com/nexusriot/rezoagwe/pkg/transport"
	"github.com/nexusriot/rezoagwe/pkg/vault"
)

func stored(t *testing.T, change func(*Config)) func() *Node {
	t.Helper()
	dir, net := t.TempDir(), transport.NewMemNet(1)
	return func() *Node {
		cfg := memberConfig(net.Node("10.0.0.1:1"), "10.0.0.1:1", dir, "k")
		if change != nil {
			change(&cfg)
		}
		return startNode(t, cfg)
	}
}

func TestAWatchSurvivesARestart(t *testing.T) {
	for _, mode := range []string{"snapshot", "journal-sync", "disk"} {
		t.Run(mode, func(t *testing.T) {
			start := stored(t, func(c *Config) { c.Durability = mode })
			n := start()
			w := n.Watch("a")
			cursor := w.Cursor
			n.Set("a1", "one", 0)
			n.Set("b1", "skip", 0)
			n.Increment("a2", 5)
			n.Set("a1", "gone", 0)
			n.Delete("a1")
			n.Stop()

			n = start()
			if _, err := os.Stat(watchPath(n.cfg)); !os.IsNotExist(err) {
				t.Errorf("the file is still there: %v", err)
			}
			n.Set("a3", "after", 0)
			w, replay, err := n.WatchFrom("a", cursor)
			if err != nil {
				t.Fatal(err)
			}
			got := ""
			for _, ev := range replay {
				got += string(ev.Update.Action) + " " + ev.Update.Key + " " + ev.View + ev.Update.Value[:min(3, len(ev.Update.Value))] + "\n"
			}
			if len(replay) != 5 || !strings.Contains(got, "a2 5") || !strings.HasSuffix(got, "delete a1 \nset a3 aft\n") {
				t.Errorf("replayed:\n%s", got)
			}
			// And over another one.
			cursor = w.Token(replay[4].ID)
			n.Stop()
			n = start()
			if _, replay, err := n.WatchFrom("a", cursor); err != nil || len(replay) != 0 {
				t.Errorf("%v, %v", replay, err)
			}
		})
	}
}

// Anything but a clean stop with nothing changed since means a new snapshot.
func TestAWatchDoesNotGoOnFromSomethingElse(t *testing.T) {
	for name, meddle := range map[string]func(t *testing.T, path string){
		"no file":        func(t *testing.T, path string) { os.Remove(path + ".events") },
		"damaged":        func(t *testing.T, path string) { os.WriteFile(path+".events", []byte("{"), 0o600) },
		"another store":  func(t *testing.T, path string) { os.Remove(path) },
		"an older store": func(t *testing.T, path string) { os.Rename(path+".old", path) },
	} {
		t.Run(name, func(t *testing.T) {
			var path string
			start := stored(t, func(c *Config) { path = c.DataPath })
			n := start()
			n.Set("k", "1", 0)
			n.Model.Flush()
			data, _ := os.ReadFile(path)
			os.WriteFile(path+".old", data, 0o600)
			n.Set("k", "2", 0)
			w := n.Watch("")
			n.Stop()
			meddle(t, path)
			n = start()
			if _, _, err := n.WatchFrom("", w.Cursor); !errors.Is(err, ErrResnapshot) {
				t.Errorf("resumed: %v", err)
			}
		})
	}
}

func TestTheEventsOnDiskAreEncrypted(t *testing.T) {
	var path string
	start := stored(t, func(c *Config) { c.Vault, path = vault.New("key"), c.DataPath })
	n := start()
	w := n.Watch("")
	n.Set("k", "swordfish", 0)
	n.Stop()
	data, err := os.ReadFile(path + ".events")
	if err != nil || strings.Contains(string(data), "swordfish") {
		t.Fatalf("%v: %.80s", err, data)
	}
	if info, _ := os.Stat(path + ".events"); info.Mode().Perm() != 0o600 {
		t.Errorf("mode %v", info.Mode())
	}
	if _, replay, err := start().WatchFrom("", w.Cursor); err != nil || len(replay) != 1 {
		t.Errorf("%v, %v", replay, err)
	}
}

func hook(t *testing.T, text string) []hooks.Hook {
	t.Helper()
	list, err := hooks.Parse([]byte(text))
	if err != nil {
		t.Fatal(err)
	}
	return list
}

func TestAHookRunsWhenAKeyChanges(t *testing.T) {
	out := filepath.Join(t.TempDir(), "out")
	list := hook(t, `[{"name":"h","prefix":"c/","run":["sh","-c","echo \"$REZOAGWE_ACTION $REZOAGWE_KEY $(cat) $REZOAGWE_SOURCE\" >> `+out+`"]}]`)
	says := func(want string) func() bool {
		return func() bool { data, _ := os.ReadFile(out); return string(data) == want }
	}
	net := transport.NewMemNet(1)
	a := newTestNode(t, net, "10.0.0.1:1")
	cfg := memberConfig(net.Node("10.0.0.2:1"), "10.0.0.2:1", t.TempDir(), "")
	cfg.Hooks = list
	b := startNode(t, cfg)
	meetEachOther(a, b)
	a.Set("other", "x", 0)
	a.Set("c/a", "one", 0)
	want := "set c/a one remote\n"
	waitFor(t, "a peer's write", says(want))
	b.Set("c/b", "two", 0)
	want += "set c/b two local\n"
	waitFor(t, "its own", says(want))
	a.Delete("c/a")
	want += "delete c/a  remote\n"
	waitFor(t, "a delete", says(want))
	waitFor(t, "the count", func() bool { s := b.HookStatus(); return len(s) == 1 && s[0].Runs == 3 && s[0].Failed == 0 })
}

// What a hook had not handled when the node stopped, it handles after the start.
func TestAHookGoesOnAfterARestart(t *testing.T) {
	dir := t.TempDir()
	out, gate := filepath.Join(dir, "out"), filepath.Join(dir, "gate")
	list := hook(t, `[{"name":"h","prefix":"","run":["sh","-c","test -e `+gate+` && echo $REZOAGWE_KEY=$(cat) >> `+out+`"]},
		{"name":"all","prefix":"","catch_up":true,"run":["sh","-c","echo $REZOAGWE_KEY >> `+out+`.all"]}]`)
	start := stored(t, func(c *Config) { c.Hooks = list })
	n := start()
	n.Set("k", "v", 0)
	waitFor(t, "a failure", func() bool { return n.HookStatus()[0].Error != "" })
	n.Set("k2", "v2", 0)
	n.Stop()
	os.WriteFile(gate, nil, 0o600)
	n = start()
	waitFor(t, "both", func() bool { data, _ := os.ReadFile(out); return string(data) == "k=v\nk2=v2\n" })
	time.Sleep(50 * time.Millisecond)
	if data, _ := os.ReadFile(out + ".all"); string(data) != "k\nk2\n" {
		t.Errorf("nothing was missed, and it ran for %q", data)
	}
	n.Stop()
	os.Remove(watchPath(n.cfg)) // as after a crash
	start()
	waitFor(t, "every key once more", func() bool { data, _ := os.ReadFile(out + ".all"); return string(data) == "k\nk2\nk\nk2\n" })
}
