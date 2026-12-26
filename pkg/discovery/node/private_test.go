package node

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nexusriot/rezoagwe/pkg/discovery/model"
	"github.com/nexusriot/rezoagwe/pkg/members"
	pb "github.com/nexusriot/rezoagwe/pkg/proto"
	"github.com/nexusriot/rezoagwe/pkg/transport"
)

func setReaders(t *testing.T, admin *Node, prefix string, readers ...*Node) ReadersReport {
	t.Helper()
	who := []string{}
	for _, n := range readers {
		who = append(who, id(n))
	}
	r, err := admin.SetReaders(prefix, who, false)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func samePrivacy(nodes ...*Node) func() bool {
	return func() bool {
		for _, n := range nodes {
			if n.Members.PrivateHash() != nodes[0].Members.PrivateHash() || n.Members.PrivateHash() == "" {
				return false
			}
		}
		return true
	}
}

// locked reports whether a node has the key and cannot read it.
func locked(n *Node, key string) func() bool {
	return func() bool {
		e, ok := n.Entry(key)
		return ok && e.Private == model.PrivateLocked && e.Value == ""
	}
}

func inSync(nodes ...*Node) func() bool {
	return func() bool {
		for _, n := range nodes[1:] {
			if !sameTree(nodes[0], n) {
				return false
			}
		}
		return true
	}
}

func TestOnlyReadersReadAPrivateValue(t *testing.T) {
	admin, b, c := managed(t, transport.NewMemNet(1))
	c.Set("secret/old", "written before", time.Hour)
	c.Increment("secret/n", 1)
	waitFor(t, "the old values", inSync(admin, b, c))
	before, _ := admin.Entry("secret/old")
	report := setReaders(t, admin, "secret/", b)
	if report.Rewritten != 1 || report.Typed != 1 || report.Failed != 0 {
		t.Errorf("%+v", report)
	}
	waitFor(t, "the rule everywhere", samePrivacy(admin, b, c))
	waitFor(t, "the old value to be locked", locked(c, "secret/old"))
	waitFor(t, "the reader to read it", holds(b, "secret/old", "written before"))
	if after, _ := admin.Entry("secret/old"); after.ExpiresAt != before.ExpiresAt || after.Private != model.PrivateOpen {
		t.Errorf("%+v, was %+v", after, before)
	}

	// Somebody who cannot read may still write.
	for _, v := range []string{"from c", "", "\xff\x00"} {
		u, err := c.Set("secret/new", v, 0)
		if err != nil {
			t.Fatal(err)
		}
		if v != "" && strings.Contains(u.Value, v) || pb.PrivateKeyOf(u.Value) == "" {
			t.Errorf("stored as %q", u.Value)
		}
		waitFor(t, "the value at the reader", func() bool {
			e, ok := b.Entry("secret/new")
			return ok && e.Value == v && e.Private == model.PrivateOpen && e.Version == u.Version
		})
		waitFor(t, "it to be locked where it was written", locked(c, "secret/new"))
	}
	if _, err := c.Set("open", "x", 0); err != nil {
		t.Fatal(err)
	}
	if e, _ := c.Entry("open"); e.Private != model.NotPrivate || e.Value != "x" {
		t.Errorf("%+v", e)
	}
	// Nothing shows it by another way.
	for _, h := range c.History("secret/new") {
		if h.Private != model.PrivateLocked || h.Value != "" {
			t.Errorf("history: %+v", h)
		}
	}
	for _, line := range append(b.Activity(), c.Activity()...) {
		if strings.Contains(line, "rezoagwe:private") || strings.Contains(line, "from c") {
			t.Errorf("the activity feed says %q", line)
		}
	}
	export, _ := c.Export()
	if strings.Contains(string(export), "written before") || strings.Contains(string(export), "from c") {
		t.Error("an export has it in plain")
	}
	for what, err := range map[string]error{
		"incr": func() error { _, err := b.Increment("secret/n", 1); return err }(),
		"sadd": func() error { _, err := b.AddElement("secret/s", "x"); return err }(),
		"hset": func() error { _, err := b.SetField("secret/m", "x", "y"); return err }(),
	} {
		if !errors.Is(err, members.ErrPrivate) {
			t.Errorf("%s: %v", what, err)
		}
	}
	if _, err := b.SetReaders("x", nil, false); !errors.Is(err, members.ErrNotAdmin) {
		t.Errorf("a member that is no administrator chose readers: %v", err)
	}
	waitFor(t, "the same stores", inSync(admin, b, c))
}

func TestChangingWhoReads(t *testing.T) {
	admin, b, c := managed(t, transport.NewMemNet(1))
	setReaders(t, admin, "secret/", b)
	waitFor(t, "the rule", samePrivacy(admin, b, c))
	b.Set("secret/a", "one", 0)
	waitFor(t, "it", locked(c, "secret/a"))
	waitFor(t, "it", holds(admin, "secret/a", "one"))
	first, _ := admin.Members.PrivateFor("secret/a")

	// A new reader gets the key there is, and nothing has to be written again.
	if r := setReaders(t, admin, "secret/", b, c); r.Rewritten != 0 {
		t.Errorf("%+v", r)
	}
	waitFor(t, "the new reader", holds(c, "secret/a", "one"))

	// One that is a reader no more has the old key, so there is a new one.
	if r := setReaders(t, admin, "secret/", c); r.Rewritten != 1 {
		t.Errorf("%+v", r)
	}
	if now, _ := admin.Members.PrivateFor("secret/a"); now.Public == first.Public {
		t.Error("the key was not replaced")
	}
	waitFor(t, "b to be locked out", locked(b, "secret/a"))
	waitFor(t, "c", holds(c, "secret/a", "one"))
	c.Set("secret/b", "two", 0)
	waitFor(t, "b to have it, locked", locked(b, "secret/b"))
	waitFor(t, "it", holds(admin, "secret/b", "two"))

	// Removed from the cluster, a member stops being a reader too.
	if _, err := admin.SetMember(id(c), pb.RoleRemoved); err != nil {
		t.Fatal(err)
	}
	if r, _ := admin.Members.PrivateFor("secret/a"); len(r.Readers) != 0 || r.Reads(id(c)) {
		t.Errorf("%+v", r)
	}

	r, err := admin.SetReaders("secret/", nil, true)
	if err != nil || r.Rewritten != 2 {
		t.Fatalf("%+v, %v", r, err)
	}
	waitFor(t, "everybody to read", func() bool { return holds(b, "secret/a", "one")() && holds(b, "secret/b", "two")() })
	if u := held(t, b, "secret/a"); u.Value != "one" {
		t.Errorf("still stored as %q", u.Value)
	}
	// Once more decrypts what somebody wrote who did not know yet, and nothing else.
	if r, err := admin.SetReaders("secret/", nil, true); err != nil || r.Rewritten != 0 {
		t.Errorf("%+v, %v", r, err)
	}
	if _, err := admin.SetReaders("other/", nil, true); err == nil {
		t.Error("ended what never was")
	}
}

// The longest prefix decides, alone.
func TestPrivatePrefixesInsideEachOther(t *testing.T) {
	admin, b, c := managed(t, transport.NewMemNet(1))
	admin.Set("s/in/x", "v", 0)
	setReaders(t, admin, "s/", b)
	if r := setReaders(t, admin, "s/in/", c); r.Rewritten != 1 {
		t.Errorf("%+v", r)
	}
	waitFor(t, "the rules", samePrivacy(admin, b, c))
	waitFor(t, "c alone to read", func() bool { return holds(c, "s/in/x", "v")() && locked(b, "s/in/x")() })
	if r, err := admin.SetReaders("s/in/", nil, true); err != nil || r.Rewritten != 1 {
		t.Errorf("%+v, %v", r, err)
	}
	waitFor(t, "b alone to read", func() bool { return holds(b, "s/in/x", "v")() && locked(c, "s/in/x")() })
}

// A write with a key that was just replaced still reaches the readers.
func TestAWriteWithTheKeyFromBefore(t *testing.T) {
	net := transport.NewMemNet(1)
	admin, b, c := managed(t, net)
	setReaders(t, admin, "secret/", b, c)
	waitFor(t, "the rule", samePrivacy(admin, b, c))
	cutOff(net, true, c, admin, b)
	setReaders(t, admin, "secret/", b)
	c.Set("secret/a", "from outside", 0)
	cutOff(net, false, c, admin, b)
	waitFor(t, "the late value", holds(b, "secret/a", "from outside"))
	waitFor(t, "the rule at c", samePrivacy(admin, b, c))
	if got := admin.exposed(); len(got) != 0 {
		t.Errorf("exposed: %v", got)
	}
}

// Two administrators at once: one rule wins, and no value is lost with the other.
func TestTwoAdministratorsChooseAtOnce(t *testing.T) {
	net := transport.NewMemNet(1)
	a := memberNode(t, net, "10.0.0.1:1", "", members.Self)
	b := memberNode(t, net, "10.0.0.2:1", "", members.Self, id(a))
	a.Stop()
	a = memberNodeAs(t, net, "10.0.0.3:1", a, members.Self, id(b))
	b.Stop()
	b = memberNodeAs(t, net, "10.0.0.4:1", b, members.Self, id(a))
	meetEachOther(a, b)
	waitFor(t, "them to meet", func() bool {
		return a.Members.MemberAt(b.Addr()) == id(b) && b.Members.MemberAt(a.Addr()) == id(a)
	})
	waitFor(t, "their keys", func() bool { return a.Members.Hash() == b.Members.Hash() })
	cutOff(net, true, a, b)
	setReaders(t, a, "s/")
	setReaders(t, b, "s/")
	a.Set("s/a", "by a", 0)
	b.Set("s/b", "by b", 0)
	cutOff(net, false, a, b)
	// What either offered during the cut is lost, and is not offered again for a while.
	a.broadcast(pb.KindMembers, a.memberList())
	b.broadcast(pb.KindMembers, b.memberList())
	waitFor(t, "one rule", samePrivacy(a, b))
	waitFor(t, "every value at both", func() bool {
		return holds(a, "s/b", "by b")() && holds(b, "s/a", "by a")()
	})
}

func memberNodeAs(t *testing.T, net *transport.MemNet, addr string, was *Node, admins ...string) *Node {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, strings.ReplaceAll(addr, ":", "_")+".json.members")
	if err := os.WriteFile(path, []byte(`{"key":"`+was.Members.Identity().Secret()+`","members":[]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	return memberNode(t, net, addr, dir, admins...)
}

// What a node that does not know the rule writes is reported, and can be put right.
func TestAPlainValueUnderAPrivatePrefix(t *testing.T) {
	net := transport.NewMemNet(1)
	admin, b, c := managed(t, net)
	cutOff(net, true, c, admin, b)
	setReaders(t, admin, "secret/", b)
	c.Set("secret/a", "plain", 0)
	cutOff(net, false, c, admin, b)
	waitFor(t, "the plain value", holds(admin, "secret/a", "plain"))
	if got := admin.Diagnostics().Exposed; !slices.Equal(got, []string{"secret/a"}) {
		t.Errorf("exposed: %v", got)
	}
	waitFor(t, "the rule", samePrivacy(admin, b, c))
	if r := setReaders(t, admin, "secret/", b); r.Rewritten != 1 {
		t.Errorf("%+v", r)
	}
	waitFor(t, "it to be private", locked(c, "secret/a"))
	if got := admin.exposed(); got != nil {
		t.Errorf("exposed: %v", got)
	}
}

func TestRestoringPrivateValues(t *testing.T) {
	admin, b, c := managed(t, transport.NewMemNet(1))
	admin.Set("secret/a", "plain once", 0)
	old, _ := admin.Export()
	setReaders(t, admin, "secret/", b)
	waitFor(t, "the rule", samePrivacy(admin, b, c))
	if p, err := admin.PreviewRestore(old, nil, false, false); err != nil || p.Total != 0 {
		t.Errorf("the same value differs: %+v, %v", p.Items, err)
	}
	backup, _ := admin.Export()
	admin.Set("secret/a", "changed", 0)
	for name, data := range map[string][]byte{"plain": old, "encrypted": backup} {
		admin.Set("secret/a", "changed", 0)
		p, err := admin.PreviewRestore(data, nil, false, false)
		if err != nil || p.Total != 1 {
			t.Fatalf("%s: %+v, %v", name, p, err)
		}
		if r, err := admin.ApplyRestore(p.ID, []string{"secret/a"}); err != nil || r.Rewritten != 1 {
			t.Fatalf("%s: %+v, %v", name, r, err)
		}
		if u := held(t, admin, "secret/a"); pb.PrivateKeyOf(u.Value) == "" {
			t.Errorf("%s: restored in plain", name)
		}
		waitFor(t, "the restored value", holds(b, "secret/a", "plain once"))
	}
	waitFor(t, "it at c", locked(c, "secret/a"))
}

func TestWatchingPrivateValues(t *testing.T) {
	admin, b, c := managed(t, transport.NewMemNet(1))
	setReaders(t, admin, "secret/", b)
	waitFor(t, "the rule", samePrivacy(admin, b, c))
	reader, other := b.Watch("secret/"), c.Watch("secret/")
	defer reader.Close()
	defer other.Close()
	admin.Set("secret/a", "v", 0)
	if ev := nextEvent(t, reader); ev.Update.Value != "v" || ev.Private != model.PrivateOpen {
		t.Errorf("%+v", ev)
	}
	if ev := nextEvent(t, other); ev.Update.Value != "" || ev.Private != model.PrivateLocked {
		t.Errorf("%+v", ev)
	}
	for _, ev := range b.watchHistory {
		if ev.Update.Key == "secret/a" && pb.PrivateKeyOf(ev.Update.Value) == "" {
			t.Error("the event history has it in plain")
		}
	}
}
