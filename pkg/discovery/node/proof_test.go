package node

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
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

// lie sends what a member made up, or altered, for others to believe.
func lie(from, to *Node, updates ...pb.KVUpdate) {
	from.send(to.Addr(), pb.KindKVBatch, pb.KVBatch{Updates: updates})
}

func sameTree(a, b *Node) bool {
	x, _ := a.Model.Store.TreeNode("")
	y, _ := b.Model.Store.TreeNode("")
	return x.Hash == y.Hash
}

func held(t *testing.T, n *Node, key string) pb.KVUpdate {
	t.Helper()
	u := n.Model.Store.UpdatesFor([]string{key})
	if len(u) != 1 {
		t.Fatalf("%s does not hold %s", n.Addr(), key)
	}
	return u[0]
}

func TestAMemberCannotPassOnWhatNobodyWrote(t *testing.T) {
	admin, b, c := managed(t, transport.NewMemNet(1))
	if _, err := c.Set("k", "true", time.Hour); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Increment("n", 1); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the counter", holds(admin, "n", "1"))
	waitFor(t, "the counter", holds(b, "n", "1"))
	waitFor(t, "the value", holds(admin, "k", "true"))
	stranger, _ := pb.NewIdentity()
	genuine, count := held(t, c, "k"), held(t, c, "n")
	clock := admin.Model.Store.Clock()

	cases := map[string]func() pb.KVUpdate{
		"an altered value": func() pb.KVUpdate { u := genuine; u.Value, u.Version.Counter = "false", 90; return u },
		"no signature": func() pb.KVUpdate {
			return pb.KVUpdate{Action: pb.KVSet, Key: "k", Value: "false", Version: pb.Version{Counter: 90, Node: c.Model.NodeID}}
		},
		"another's name": func() pb.KVUpdate {
			u := pb.KVUpdate{Action: pb.KVSet, Key: "k", Value: "false", Version: pb.Version{Counter: 90, Node: c.Model.NodeID}}
			b.Members.Identity().SignValue(b.cfg.Cluster, &u)
			return u
		},
		"a stranger's value": func() pb.KVUpdate {
			u := pb.KVUpdate{Action: pb.KVSet, Key: "k", Value: "false", Version: pb.Version{Counter: 90, Node: "nobody"}}
			stranger.SignValue(b.cfg.Cluster, &u)
			return u
		},
		"a delete nobody made": func() pb.KVUpdate {
			return pb.KVUpdate{Action: pb.KVDelete, Key: "k", Version: pb.Version{Counter: 90, Node: c.Model.NodeID}, DeletedAt: 1}
		},
		"an altered counter": func() pb.KVUpdate {
			u := count
			u.Value = strings.Replace(u.Value, ",1,", ",1000,", 1)
			return u
		},
		// Stored, it would read differently, and prove nothing any more.
		"a state written oddly": func() pb.KVUpdate {
			u := count
			u.Value, u.Version.Counter = " "+u.Value, u.Version.Counter+1
			c.Members.Identity().SignValue(c.cfg.Cluster, &u)
			return u
		},
		// Would have used up every version there is.
		"a counter far ahead": func() pb.KVUpdate {
			u := genuine
			u.Type, u.Version.Counter = pb.TypeCounter, model.MaxVersionCounter-1
			return u
		},
	}
	for what, forged := range cases {
		before := admin.Metrics.KVUnproven.Load()
		lie(b, admin, forged())
		waitFor(t, what+" to be refused", func() bool { return admin.Metrics.KVUnproven.Load() > before })
	}
	// The other ways in.
	before := admin.Metrics.KVUnproven.Load()
	b.send(admin.Addr(), pb.KindStateResponse, pb.StateResponse{KV: []pb.KVUpdate{cases["another's name"]()}, Typed: []pb.KVUpdate{cases["an altered counter"]()}})
	waitFor(t, "the state to be refused", func() bool { return admin.Metrics.KVUnproven.Load() >= before+2 })
	if v, _ := admin.Get("k"); v != "true" {
		t.Errorf("the value is now %q", v)
	}
	if v, _ := admin.Get("n"); v != "1" {
		t.Errorf("the counter is now %q", v)
	}
	if got := admin.Model.Store.Clock(); got > clock+10 {
		t.Errorf("a refused update moved the clock from %d to %d", clock, got)
	}

	// Saying early that something has expired is a way of deleting it.
	early := genuine
	sum := sha256.Sum256([]byte("true"))
	early.Action, early.Value, early.Was, early.DeletedAt = pb.KVDelete, "", hex.EncodeToString(sum[:]), 1
	if early.Signer(admin.cfg.Cluster) != id(c) {
		t.Fatal("the signature has to be good for this to show anything")
	}
	if admin.proven(early) != "" {
		t.Error("a value that has not expired was taken for expired")
	}
}

// What a member does pass on for others is taken, whoever they are by now.
func TestANewMemberGetsEverybodysValuesFromOne(t *testing.T) {
	net := transport.NewMemNet(1)
	admin, b, c := managed(t, net)
	c.Set("by-c", "1", 0)
	c.Set("gone", "x", 0)
	c.Delete("gone")
	c.Set("short", "x", time.Second)
	c.SendChat("hello from c")
	waitFor(t, "c's writes", func() bool {
		_, gone := b.Get("gone")
		return holds(b, "by-c", "1")() && !gone && len(b.Model.Store.UpdatesFor([]string{"gone", "short"})) == 2
	})
	// Two at the same time, so that nobody but the merging nodes has the sum.
	net.Partition(b.Addr(), admin.Addr(), true)
	net.Partition(b.Addr(), c.Addr(), true)
	b.Increment("n", 2)
	c.Increment("n", 3)
	b.AddElement("s", "b")
	c.AddElement("s", "c")
	net.Partition(b.Addr(), admin.Addr(), false)
	net.Partition(b.Addr(), c.Addr(), false)
	waitFor(t, "the sum", func() bool { return holds(b, "n", "5")() && holds(admin, "n", "5")() && holds(b, "s", `["b","c"]`)() })
	waitFor(t, "the expiry", func() bool { return held(t, b, "short").Action == pb.KVDelete })
	if _, err := admin.SetMember(id(c), pb.RoleRemoved); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "b to know", func() bool { return b.Members.Role(id(c)) == pb.RoleRemoved })
	c.Stop()

	d := memberNode(t, net, "10.0.0.4:1", "", id(admin))
	d.Model.AddPeer(admin.Addr())
	waitFor(t, "d to ask", isWaiting(admin, d))
	if _, err := admin.SetMember(id(d), pb.RoleWriter); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "b to know d", func() bool { return b.Members.Belongs(id(d)) })
	waitFor(t, "d to belong", func() bool { return d.Members.SelfRole() == pb.RoleWriter })
	d.Model.RemovePeer(admin.Addr())
	d.Model.AddPeer(b.Addr())
	b.Model.AddPeer(d.Addr())
	waitFor(t, "everything", func() bool {
		return holds(d, "by-c", "1")() && holds(d, "n", "5")() && holds(d, "s", `["b","c"]`)() &&
			len(d.Model.Store.UpdatesFor([]string{"gone", "short"})) == 2
	})
	waitFor(t, "the conversation", func() bool {
		return slices.ContainsFunc(d.Chat(), func(e pb.ChatEntry) bool { return e.Text == "hello from c" })
	})
	if n := d.Metrics.KVUnproven.Load(); n != 0 {
		t.Errorf("%d genuine updates were refused", n)
	}
	for key, who := range map[string]*Node{"by-c": c, "gone": c, "short": c} {
		if s, ok := d.Signature(key); !ok || s.Member != id(who) || !s.Proven {
			t.Errorf("%s: %+v", key, s)
		}
	}
	if s, _ := d.Signature("n"); !s.Proven {
		t.Errorf("the counter: %+v", s)
	}
}

func TestAMemberCannotMakeUpAConversation(t *testing.T) {
	admin, b, c := managed(t, transport.NewMemNet(1))
	c.SendChat("said")
	waitFor(t, "the line", func() bool {
		return slices.ContainsFunc(b.Chat(), func(e pb.ChatEntry) bool { return e.Text == "said" })
	})
	var said pb.ChatEntry
	for _, e := range b.Chat() {
		if e.Text == "said" {
			said = e
		}
	}
	altered, bare, system := said, said, pb.ChatEntry{TS: 1, Text: "never announced", Kind: pb.ChatSystem}
	altered.Text = "never said"
	bare.Text, bare.Key, bare.Sig = "never signed", "", ""
	syncs := admin.Metrics.StateSyncIn.Load()
	b.send(admin.Addr(), pb.KindStateResponse, pb.StateResponse{Chat: pb.ChatLog{altered, bare, system, said}})
	waitFor(t, "the state", func() bool { return admin.Metrics.StateSyncIn.Load() > syncs })
	time.Sleep(50 * time.Millisecond)
	n := 0
	for _, e := range admin.Chat() {
		if strings.HasPrefix(e.Text, "never") {
			t.Errorf("it took %q", e.Text)
		}
		if e.Text == "said" {
			n++
		}
	}
	if n != 1 {
		t.Errorf("the genuine line is there %d times", n)
	}
}

// A cluster that starts checking has values from before, some of them signed.
func TestVouchingForWhatNobodySigned(t *testing.T) {
	net, dir := transport.NewMemNet(1), t.TempDir()
	old := memberNode(t, net, "10.0.0.1:1", dir)
	if _, err := old.Set("signed", "1", 0); err != nil {
		t.Fatal(err)
	}
	version := func(c uint64) pb.Version { return pb.Version{Counter: c, Node: "before"} }
	for _, u := range []pb.KVUpdate{
		{Action: pb.KVSet, Key: "plain", Value: "p", Version: version(1), ExpiresAt: time.Now().Add(time.Hour).Unix()},
		{Action: pb.KVSet, Key: "count", Value: `[["w",7,0]]`, Type: pb.TypeCounter, Version: version(2)},
		{Action: pb.KVDelete, Key: "gone", Version: version(3), DeletedAt: time.Now().Unix()},
	} {
		if ok, err := old.Model.Store.ApplyWithReason(u); !ok {
			t.Fatal(err)
		}
	}
	old.Stop()

	admin := memberNode(t, net, "10.0.0.1:1", dir, members.Self)
	want := []string{"count", "gone", "plain"}
	if got := admin.unproven(); !slices.Equal(got, want) {
		t.Fatalf("not signed: %v", got)
	}
	b := memberNode(t, net, "10.0.0.2:1", "", id(admin))
	meetEachOther(admin, b)
	waitFor(t, "a request", isWaiting(admin, b))
	admin.SetMember(id(b), pb.RoleWriter)
	waitFor(t, "what is signed", holds(b, "signed", "1"))
	time.Sleep(200 * time.Millisecond)
	if _, ok := b.Get("plain"); ok || b.Metrics.KVUnproven.Load() != 0 {
		t.Error("what nobody signed was sent")
	}
	b.Increment("count", 1) // a counter of its own, for want of the other
	r, err := admin.Vouch([]string{"plain", "nothing"})
	if err != nil || r.Signed != 1 {
		t.Fatalf("%+v, %v", r, err)
	}
	if r, err = admin.Vouch(nil); err != nil || r.Signed != 2 {
		t.Fatalf("%+v, %v", r, err)
	}
	waitFor(t, "the rest", func() bool {
		return holds(b, "plain", "p")() && len(b.Model.Store.UpdatesFor([]string{"gone"})) == 1 && b.Model.Store.UpdatesFor([]string{"count"})[0].Value != ""
	})
	if u := held(t, b, "plain"); u.ExpiresAt == 0 || u.Version.Node != admin.Model.NodeID {
		t.Errorf("%+v", u)
	}
	waitFor(t, "agreement", func() bool { return sameTree(admin, b) })
	if r, _ := admin.Vouch(nil); r.Signed != 0 {
		t.Errorf("signed again: %+v", r)
	}
	// A counter keeps its base: what others add at the same time still counts.
	if u := held(t, admin, "count"); u.BaseCounter != 0 {
		t.Errorf("the counter was started over: %+v", u)
	}
	admin.SetMember(id(b), pb.RoleReader)
	waitFor(t, "the role", func() bool { return b.Members.SelfRole() == pb.RoleReader })
	if _, err := b.Vouch(nil); !errors.Is(err, members.ErrNotWriter) {
		t.Errorf("a reader vouched: %v", err)
	}
}

func TestAnImportHasToProveItself(t *testing.T) {
	admin, b, _ := managed(t, transport.NewMemNet(1))
	b.Set("k", "v", 0)
	waitFor(t, "the write", holds(admin, "k", "v"))
	good, err := admin.Export()
	if err != nil {
		t.Fatal(err)
	}
	bad := strings.Replace(string(good), `"value": "v"`, `"value": "w"`, 1)
	bad = strings.Replace(bad, `"counter": `, `"counter": 9`, 1)
	if bad == string(good) {
		t.Fatal("nothing was altered")
	}
	res, err := admin.ImportEntries([]byte(bad), false)
	if err != nil || res.Applied != 0 || res.Refused != 1 || !strings.Contains(res.Refusal, "signed") {
		t.Errorf("%+v, %v", res, err)
	}
	// Written anew, it is this node's own.
	if res, err = admin.ImportEntries([]byte(bad), true); err != nil || res.Applied != 1 {
		t.Errorf("%+v, %v", res, err)
	}
	waitFor(t, "the seed", holds(b, "k", "w"))
}

// With values on disk, only their hashes are in memory.
func TestSignaturesOfValuesOnDisk(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	start := func() *Node {
		n, err := New(Config{NodeAddr: "10.0.0.1:1", Transport: transport.NewMemNet(1).Node("10.0.0.1:1"), DataPath: path, Durability: "disk", Admins: []string{members.Self}}, nil)
		if err != nil {
			t.Fatal(err)
		}
		n.Start()
		return n
	}
	n := start()
	big := strings.Repeat("x", 20000)
	if _, err := n.Set("k", big, 0); err != nil {
		t.Fatal(err)
	}
	n.Increment("n", 2)
	n.Set("short", big, time.Second)
	if ok, err := n.Model.Store.ApplyWithReason(pb.KVUpdate{Action: pb.KVSet, Key: "old", Value: big, Version: pb.Version{Counter: 90, Node: "before"}}); !ok {
		t.Fatal(err)
	}
	time.Sleep(1100 * time.Millisecond)
	n.Model.Store.SweepExpired()
	n.Stop()

	n = start()
	defer n.Stop()
	for _, key := range []string{"k", "n", "short"} {
		if s, ok := n.Signature(key); !ok || !s.Proven {
			t.Errorf("%s: %+v", key, s)
		}
	}
	if r, err := n.Vouch(nil); err != nil || r.Signed != 1 {
		t.Fatalf("%+v, %v", r, err)
	}
	if s, _ := n.Signature("old"); !s.Proven || held(t, n, "old").Value != big {
		t.Errorf("after vouching: %+v", s)
	}
}
