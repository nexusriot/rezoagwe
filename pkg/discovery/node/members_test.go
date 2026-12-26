package node

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nexusriot/rezoagwe/pkg/discovery/model"
	"github.com/nexusriot/rezoagwe/pkg/members"
	pb "github.com/nexusriot/rezoagwe/pkg/proto"
	"github.com/nexusriot/rezoagwe/pkg/transport"
)

func memberNode(t *testing.T, net *transport.MemNet, addr, dir string, admins ...string) *Node {
	t.Helper()
	cfg := Config{
		NodeAddr: addr, Nick: "n" + addr, PSK: "k", Transport: net.Node(addr), Admins: admins,
		GossipInterval: 40 * time.Millisecond, HeartbeatInterval: 40 * time.Millisecond,
		EvictThreshold: 2 * time.Second, SweepInterval: 50 * time.Millisecond,
	}
	if dir != "" {
		cfg.DataPath = filepath.Join(dir, strings.ReplaceAll(addr, ":", "_")+".json")
	}
	n, err := New(cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	n.Start()
	t.Cleanup(n.Stop)
	return n
}

func id(n *Node) string { return n.Members.Identity().Member() }

func holds(n *Node, key, want string) func() bool {
	return func() bool { v, _ := n.Get(key); return v == want }
}

func meetEachOther(nodes ...*Node) {
	for _, a := range nodes {
		for _, b := range nodes {
			if a != b {
				a.Model.AddPeer(b.Addr())
			}
		}
	}
}

func isWaiting(admin, n *Node) func() bool {
	return func() bool {
		for _, w := range admin.Members.Overview().Waiting {
			if w.Member == id(n) {
				return true
			}
		}
		return false
	}
}

// managed is an administrator with two approved members.
func managed(t *testing.T, net *transport.MemNet) (admin, b, c *Node) {
	admin = memberNode(t, net, "10.0.0.1:1", "", members.Self)
	b = memberNode(t, net, "10.0.0.2:1", "", id(admin))
	c = memberNode(t, net, "10.0.0.3:1", "", id(admin))
	meetEachOther(admin, b, c)
	for _, n := range []*Node{b, c} {
		waitFor(t, "a request to join", isWaiting(admin, n))
		if _, err := admin.SetMember(id(n), pb.RoleWriter); err != nil {
			t.Fatal(err)
		}
	}
	for _, n := range []*Node{b, c} {
		waitFor(t, "the approval to arrive", func() bool { return n.Members.SelfRole() == pb.RoleWriter })
	}
	waitFor(t, "everybody to know everybody", func() bool {
		for _, n := range []*Node{admin, b, c} {
			if len(n.Model.GetNodes()) != 2 || n.Members.Hash() != admin.Members.Hash() {
				return false
			}
			for _, a := range n.Model.GetNodes() {
				if !n.Members.Trusted(a) {
					return false
				}
			}
		}
		return true
	})
	return admin, b, c
}

func TestOnlyApprovedNodesGetAnything(t *testing.T) {
	net := transport.NewMemNet(1)
	admin := memberNode(t, net, "10.0.0.1:1", "", members.Self)
	if _, err := admin.Set("secret", "s", 0); err != nil {
		t.Fatal(err)
	}
	joiner := memberNode(t, net, "10.0.0.2:1", "", id(admin))
	if _, err := joiner.Set("k", "v", 0); !errors.Is(err, members.ErrNotWriter) {
		t.Errorf("a node nobody approved wrote: %v", err)
	}
	meetEachOther(admin, joiner)
	joiner.Join()
	waitFor(t, "a request to join", isWaiting(admin, joiner))
	admin.SendChat("private")
	if _, err := admin.Set("later", "s", 0); err != nil {
		t.Fatal(err)
	}
	time.Sleep(300 * time.Millisecond)
	for _, key := range []string{"secret", "later"} {
		if _, ok := joiner.Get(key); ok {
			t.Fatalf("a node nobody approved was given %s", key)
		}
	}
	for _, e := range joiner.Chat() {
		if e.Text == "private" {
			t.Fatal("a node nobody approved was given the chat")
		}
	}

	// The start of the id is enough.
	if _, err := admin.SetMember(id(joiner)[:8], pb.RoleWriter); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the store after the approval", holds(joiner, "secret", "s"))
	if _, err := joiner.Set("k", "v", 0); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "its write", holds(admin, "k", "v"))
}

func TestARemovedNodeIsShutOut(t *testing.T) {
	admin, b, c := managed(t, transport.NewMemNet(1))
	if _, err := b.SetMember(id(c), pb.RoleRemoved); !errors.Is(err, members.ErrNotAdmin) {
		t.Errorf("a member that is no administrator decided: %v", err)
	}
	if _, err := admin.SetMember(id(c), pb.RoleRemoved); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "everybody to drop it", func() bool {
		return len(admin.Model.GetNodes()) == 1 && len(b.Model.GetNodes()) == 1
	})
	waitFor(t, "it to be told", func() bool { return c.Members.SelfRole() == pb.RoleRemoved })
	if _, err := c.Set("k", "late", 0); !errors.Is(err, members.ErrNotWriter) {
		t.Errorf("it still writes: %v", err)
	}
	b.Set("after", "x", 0)
	waitFor(t, "a write between the others", holds(admin, "after", "x"))
	time.Sleep(200 * time.Millisecond)
	if _, ok := c.Get("after"); ok {
		t.Error("the removed node still gets writes")
	}
	// And back.
	if _, err := admin.SetMember(id(c), pb.RoleWriter); err != nil {
		t.Fatal(err)
	}
	meetEachOther(admin, b, c)
	waitFor(t, "what it missed", holds(c, "after", "x"))
}

func TestAReadOnlyMemberReadsAndChats(t *testing.T) {
	admin, b, c := managed(t, transport.NewMemNet(1))
	if _, err := admin.SetMember(id(c), pb.RoleReader); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the roles to arrive", func() bool {
		return c.Members.SelfRole() == pb.RoleReader && !b.Members.MayWrite(id(c))
	})
	for what, err := range map[string]error{
		"set":    func() error { _, err := c.Set("k", "v", 0); return err }(),
		"delete": func() error { _, err := c.Delete("k"); return err }(),
		"incr":   func() error { _, err := c.Increment("n", 1); return err }(),
		"import": func() error { _, err := c.Import([]byte(`{"entries":[]}`), false); return err }(),
	} {
		if !errors.Is(err, members.ErrNotWriter) {
			t.Errorf("%s on a read-only node: %v", what, err)
		}
	}
	// One that writes all the same is not listened to.
	c.Model.Store.SetWriteGuard(func(string) error { return nil })
	u, err := c.Model.Store.Write("k", "forced", model.WriteOptions{})
	if err != nil {
		t.Fatal(err)
	}
	for _, kind := range []pb.MessageKind{pb.KindKV, pb.KindKVBatch, pb.KindStateResponse} {
		var body interface{} = u
		if kind == pb.KindKVBatch {
			body = pb.KVBatch{Updates: []pb.KVUpdate{u}}
		} else if kind == pb.KindStateResponse {
			body = pb.StateResponse{KV: []pb.KVUpdate{u}}
		}
		pkt, _ := c.codec.Message(kind, body).Proven()
		c.sendRaw(b.Addr(), kind, pkt)
	}
	b.Set("still", "read", 0)
	waitFor(t, "it to read", holds(c, "still", "read"))
	c.SendChat("hello from the reader")
	waitFor(t, "its chat", func() bool { return chatted(b, "hello from the reader") })
	if _, ok := b.Get("k"); ok {
		t.Error("a read-only member changed the store")
	}
}

func chatted(n *Node, text string) bool {
	for _, e := range n.Chat() {
		if e.Text == text {
			return true
		}
	}
	return false
}

// One member acts as another, in every way there is.
func TestNobodyPassesForAnother(t *testing.T) {
	admin, b, c := managed(t, transport.NewMemNet(1))
	send := func(kind pb.MessageKind, v interface{}) {
		t.Helper()
		pkt, err := c.codec.Message(kind, v).Proven()
		if err != nil {
			t.Fatal(err)
		}
		c.sendRaw(admin.Addr(), kind, pkt)
	}
	line := pb.ChatMessage{Sender: b.Addr(), Nick: b.Model.Nick(), Text: "I resign", TS: time.Now().Unix(), Seq: 1 << 40, Node: b.Model.NodeID}
	send(pb.KindChat, line) // no signature
	c.Members.Identity().SignChat(&line)
	send(pb.KindChat, line) // signed, but not by its author
	send(pb.KindDirectMessage, line)
	send(pb.KindKV, pb.KVUpdate{Action: pb.KVSet, Key: "k", Value: "forged", Version: pb.Version{Counter: 9999, Node: b.Model.NodeID}})
	send(pb.KindHello, pb.Hello{From: c.Addr(), ID: b.Model.NodeID, Nick: "b"})
	send(pb.KindGoodbye, pb.Goodbye{From: b.Addr()})
	send(pb.KindGoodbye, map[string]any{"from": b.Addr(), "sender": 5})
	c.Set("done", "x", 0)
	waitFor(t, "the packets to be through", holds(admin, "done", "x"))
	if chatted(admin, "I resign") {
		t.Error("a line under another's name was shown")
	}
	if _, ok := admin.Get("k"); ok {
		t.Error("a write under another's name was taken")
	}
	if !admin.Model.HasPeer(b.Addr()) {
		t.Error("one member logged another off")
	}
	if got := admin.Metrics.MemberImpostors.Load(); got != 5 {
		t.Errorf("%d impostors counted, want 5", got)
	}
	// The real one, through somebody else.
	b.Members.Identity().SignChat(&line)
	line.Text = "changed on the way"
	send(pb.KindChat, line)
	line.Text = "I resign"
	line.Hops = 1
	send(pb.KindChat, line)
	waitFor(t, "a line passed on unchanged", func() bool { return chatted(admin, "I resign") })
	if chatted(admin, "changed on the way") {
		t.Error("a line changed on the way was shown")
	}
}

func TestThePSKAloneGetsNobodyIn(t *testing.T) {
	net := transport.NewMemNet(1)
	admin, _, _ := managed(t, net)
	// It has the key but knows of no administrators, and sends what it likes.
	stranger := memberNode(t, net, "10.0.0.9:1", "")
	stranger.Model.AddPeer(admin.Addr())
	stranger.Set("k", "v", 0)
	waitFor(t, "it to be listed", isWaiting(admin, stranger))
	waitFor(t, "it to learn why", func() bool { return stranger.Members.Overview().Invited == id(admin) })
	time.Sleep(200 * time.Millisecond)
	if _, ok := admin.Get("k"); ok {
		t.Error("its write was taken")
	}
	if admin.Model.HasPeer(stranger.Addr()) {
		t.Error("it became a peer")
	}
	// A list it signs itself is worth nothing.
	r := stranger.Members.Identity().SignMember(admin.Cluster(), pb.MemberRecord{Member: id(stranger), Role: pb.RoleWriter, Seq: 9})
	stranger.send(admin.Addr(), pb.KindMembers, pb.Members{From: stranger.Addr(), Records: []pb.MemberRecord{r}})
	time.Sleep(100 * time.Millisecond)
	if admin.Members.Belongs(id(stranger)) {
		t.Error("it approved itself")
	}
}

func TestMembershipSurvivesARestart(t *testing.T) {
	net, dir := transport.NewMemNet(1), t.TempDir()
	admin := memberNode(t, net, "10.0.0.1:1", dir, members.Self)
	b := memberNode(t, net, "10.0.0.2:1", dir, id(admin))
	meetEachOther(admin, b)
	waitFor(t, "a request to join", isWaiting(admin, b))
	admin.SetMember(id(b), pb.RoleWriter)
	waitFor(t, "the approval", func() bool { return b.Members.SelfRole() == pb.RoleWriter })
	was, adminWas := id(b), id(admin)
	b.Stop()
	admin.Stop()

	net = transport.NewMemNet(2)
	b = memberNode(t, net, "10.0.0.2:1", dir, adminWas)
	if id(b) != was || b.Members.SelfRole() != pb.RoleWriter {
		t.Fatalf("after a restart: %s, role %q", id(b), b.Members.SelfRole())
	}
	if _, err := b.Set("k", "v", 0); err != nil {
		t.Error(err)
	}
}

// Nodes that check nobody go on as they were, signed or not.
func TestAnOpenClusterStaysOpen(t *testing.T) {
	net := transport.NewMemNet(1)
	a, b := memberNode(t, net, "10.0.0.1:1", ""), memberNode(t, net, "10.0.0.2:1", "")
	meetEachOther(a, b)
	a.Set("k", "v", 0)
	waitFor(t, "the write", holds(b, "k", "v"))
	waitFor(t, "signatures between them", func() bool { return b.Members.MemberAt(a.Addr()) == id(a) })
}
