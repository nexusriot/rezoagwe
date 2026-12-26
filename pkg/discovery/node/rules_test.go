package node

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nexusriot/rezoagwe/pkg/discovery/model"
	"github.com/nexusriot/rezoagwe/pkg/members"
	pb "github.com/nexusriot/rezoagwe/pkg/proto"
	"github.com/nexusriot/rezoagwe/pkg/transport"
)

func ruled(nodes ...*Node) func() bool {
	return func() bool {
		for _, n := range nodes {
			if n.Members.RuleHash() != nodes[0].Members.RuleHash() || n.Members.RuleHash() == "" {
				return false
			}
		}
		return true
	}
}

func setRule(t *testing.T, admin *Node, prefix string, writers ...*Node) RuleReport {
	t.Helper()
	who := []string{}
	for _, n := range writers {
		who = append(who, id(n))
	}
	r, err := admin.SetRule(prefix, who, false)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestOnlyWhoARuleNamesChangesAKey(t *testing.T) {
	admin, b, c := managed(t, transport.NewMemNet(1))
	setRule(t, admin, "config/", b)
	waitFor(t, "the rule everywhere", ruled(admin, b, c))
	if _, err := b.SetRule("x", nil, false); !errors.Is(err, members.ErrNotAdmin) {
		t.Errorf("a member that is no administrator made a rule: %v", err)
	}
	for what, err := range map[string]error{
		"set":    func() error { _, err := c.Set("config/a", "v", 0); return err }(),
		"delete": func() error { _, err := c.Delete("config/a"); return err }(),
		"incr":   func() error { _, err := c.Increment("config/n", 1); return err }(),
	} {
		if !errors.Is(err, members.ErrNotWriter) {
			t.Errorf("%s: %v", what, err)
		}
	}
	res, err := c.ImportEntries([]byte(`{"cluster":"rezoagwe","entries":[{"action":"set","key":"config/a","value":"x"},{"action":"set","key":"free","value":"x"}]}`), true)
	if err != nil || res.Applied != 1 || res.Refused != 1 {
		t.Errorf("import: %+v, %v", res, err)
	}
	if _, err := b.Set("config/a", "by b", 0); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the write of the one named", holds(c, "config/a", "by b"))
	if _, err := admin.Set("config/a", "by admin", 0); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the administrator's", holds(c, "config/a", "by admin"))

	// A changed program does not get past the others.
	c.Model.Store.SetWriteGuard(func(string) error { return nil })
	clock := admin.Model.Store.Clock()
	u, err := c.Model.Store.Write("config/a", "forced", model.WriteOptions{AfterCounter: clock + 50})
	if err != nil {
		t.Fatal(err)
	}
	c.published(u)
	lie(c, admin, u)
	lie(c, b, u)
	waitFor(t, "it to be refused", func() bool {
		return admin.Metrics.KVBarred.Load() > 0 && b.Metrics.KVBarred.Load() > 0
	})
	if admin.Model.Store.Clock() >= clock+50 {
		t.Error("a refused write moved the clock")
	}
	if v, _ := admin.Get("config/a"); v != "by admin" {
		t.Errorf("now %q", v)
	}
	// And c itself comes back to what all others have, although its own is newer.
	waitFor(t, "the forced value to give way", holds(c, "config/a", "by admin"))
	waitFor(t, "the same stores", func() bool { return sameTree(admin, c) && sameTree(admin, b) })
}

// A write made while a rule was on its way must not keep its node from what the
// others hold, however high its version.
func TestAWriteFromBeforeTheRuleGivesWay(t *testing.T) {
	net := transport.NewMemNet(1)
	admin, b, c := managed(t, net)
	b.Set("config/a", "first", 0)
	waitFor(t, "the value", holds(c, "config/a", "first"))
	waitFor(t, "the value", holds(admin, "config/a", "first"))
	cutOff(net, true, c, admin, b)
	for i := range 20 {
		if _, err := c.Set("config/a", strings.Repeat("x", i+1), 0); err != nil {
			t.Fatal(err)
		}
	}
	c.Set("config/only", "c's own", 0)
	setRule(t, admin, "config/", b)
	waitFor(t, "the rule", ruled(admin, b))
	b.Set("config/a", "second", 0)
	cutOff(net, false, c, admin, b)
	meetEachOther(admin, b, c)
	waitFor(t, "the rule to reach it", ruled(admin, c))
	waitFor(t, "the permitted value", holds(c, "config/a", "second"))
	waitFor(t, "the same trees", func() bool { return sameTree(admin, c) && sameTree(b, c) })
	// What nobody else has stays readable, here alone, and is named.
	if v, _ := c.Get("config/only"); v != "c's own" {
		t.Errorf("lost: %q", v)
	}
	if d := c.Diagnostics(); !slices.Equal(d.Barred, []string{"config/only"}) || len(d.Unproven) != 0 {
		t.Errorf("barred %v, unproven %v", d.Barred, d.Unproven)
	}
	if s, _ := c.Signature("config/only"); !s.Barred || s.Proven || !strings.Contains(s.String(), "may not change this key") {
		t.Errorf("%+v", s)
	}
	if u := c.provable(c.Model.Store.UpdatesFor([]string{"config/only"})); len(u) != 0 {
		t.Error("it is offered to those who will refuse it")
	}
	time.Sleep(200 * time.Millisecond)
	if _, ok := admin.Get("config/only"); ok {
		t.Error("it was passed on")
	}
	// Signing everything leaves out what this node may not.
	if r, err := c.Vouch(nil); err != nil || r.Refused != 0 || r.Signed != 0 {
		t.Errorf("%+v, %v", r, err)
	}
	if r, _ := c.Vouch([]string{"config/only"}); r.Refused != 1 {
		t.Errorf("signed what it may not change: %+v", r)
	}
	// Without the rule it counts again.
	if _, err := admin.SetRule("config/", nil, true); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "its value once more", holds(admin, "config/only", "c's own"))
}

func cutOff(net *transport.MemNet, cut bool, n *Node, others ...*Node) {
	for _, o := range others {
		net.Partition(n.Addr(), o.Addr(), cut)
	}
}

func TestARuleKeepsWhatIsThere(t *testing.T) {
	net := transport.NewMemNet(1)
	admin, b, c := managed(t, net)
	b.Set("config/a", "by b", 0)
	c.Increment("config/n", 3)
	c.Set("config/gone", "x", 0)
	c.Delete("config/gone")
	c.Set("free", "by c", 0)
	waitFor(t, "the values", func() bool { return sameTree(admin, b) && sameTree(admin, c) && admin.Model.Store.Len() == 3 })
	if r := setRule(t, admin, "config/"); r.Adopted != 3 {
		t.Errorf("%+v", r)
	}
	waitFor(t, "the same everywhere", func() bool {
		return ruled(admin, b, c)() && sameTree(admin, b) && sameTree(admin, c) && len(b.Model.Store.Barred()) == 0 && len(c.Model.Store.Barred()) == 0
	})
	// So a node that comes later gets it all.
	d := memberNode(t, net, "10.0.0.4:1", "", id(admin))
	meetEachOther(admin, d)
	waitFor(t, "a request to join", isWaiting(admin, d))
	admin.SetMember(id(d), pb.RoleWriter)
	waitFor(t, "the values", func() bool { return sameTree(admin, d) })
	if s, _ := d.Signature("free"); s.Member != id(c) {
		t.Errorf("a key without a rule was signed anew: %+v", s)
	}
	if v, _ := d.Get("config/n"); v != "3" {
		t.Errorf("counter %q", v)
	}
}

// A node that may not write a counter merges it all the same, and has to end up
// with what the others have.
func TestAMergeUnderARuleCounts(t *testing.T) {
	admin, b, c := managed(t, transport.NewMemNet(1))
	setRule(t, admin, "n", b)
	waitFor(t, "the rule", ruled(admin, b, c))
	// Two that write at once, and c is the first to have both.
	x, err1 := admin.Model.Store.Increment("n", 1)
	y, err2 := b.Model.Store.Increment("n", 1)
	if err1 != nil || err2 != nil {
		t.Fatal(err1, err2)
	}
	c.Model.Store.Apply(x)
	c.Model.Store.Apply(y)
	if v, _ := c.Get("n"); v != "2" {
		t.Errorf("counter %q", v)
	}
	if barred := c.Model.Store.Barred(); len(barred) != 0 {
		t.Errorf("what c made of two permitted parts is barred: %v", barred)
	}
}

func TestCountersUnderARule(t *testing.T) {
	net := transport.NewMemNet(1)
	admin, b, c := managed(t, net)
	setRule(t, admin, "n", b)
	waitFor(t, "the rule", ruled(admin, b, c))
	for range 5 {
		admin.Increment("n", 1)
		b.Increment("n", 1)
	}
	waitFor(t, "the sum", func() bool { return holds(admin, "n", "10")() && holds(b, "n", "10")() && holds(c, "n", "10")() })
	waitFor(t, "the same trees", func() bool { return sameTree(admin, c) && sameTree(admin, b) })
	if d := c.Diagnostics(); len(d.Unproven)+len(d.Barred) != 0 {
		t.Errorf("unproven %v, barred %v", d.Unproven, d.Barred)
	}
}

func TestRulesAreGoneByAfterARestart(t *testing.T) {
	net := transport.NewMemNet(1)
	dir := t.TempDir()
	admin := memberNode(t, net, "10.0.0.1:1", dir, members.Self)
	stranger, _ := pb.NewIdentity()
	admin.SetRule("k", nil, false)
	u := pb.KVUpdate{Action: pb.KVSet, Key: "kept", Value: "v", Version: pb.Version{Counter: 9, Node: "x"}}
	stranger.SignValue(admin.cfg.Cluster, &u)
	admin.Model.Store.SetBar(nil)
	admin.Model.Store.Apply(u)
	admin.Stop()
	again := memberNode(t, net, "10.0.0.1:1", dir, members.Self)
	if got := again.Model.Store.Barred(); !slices.Equal(got, []string{"kept"}) {
		t.Errorf("barred: %v", got)
	}
}

func TestRuleCommands(t *testing.T) {
	admin, b, _ := managed(t, transport.NewMemNet(1))
	said := func() string {
		log := admin.Chat()
		return log[len(log)-1].Text
	}
	admin.Submit("/rules")
	if !strings.Contains(said(), "no write rules") {
		t.Error(said())
	}
	for in, want := range map[string]string{
		"/rule config/ " + id(b)[:8]: id(b)[:8],
		"/rule * anyone":             "every writer",
		"/rule config/ admins":       "administrators",
		"/rule config/":              "usage",
		"/rule config/ 123456":       "nothing was changed",
		"/rule other/ off":           "nothing was changed",
	} {
		admin.Submit(in)
		found := false
		for _, e := range admin.Chat() {
			found = found || strings.Contains(e.Text, want)
		}
		if !found {
			t.Errorf("%s: %s", in, said())
		}
	}
	if _, ok := admin.Members.RuleFor("anything"); !ok {
		t.Error("* is not every key")
	}
}

func TestAnOlderVersionIsNamed(t *testing.T) {
	net := transport.NewMemNet(1)
	admin, b, c := managed(t, net)
	if d := admin.Diagnostics(); len(d.Unruled) != 0 {
		t.Errorf("without a rule: %v", d.Unruled)
	}
	setRule(t, admin, "x")
	cutOff(net, true, b, admin, c) // or its next greeting says otherwise
	admin.limitsMu.Lock()
	admin.peerCaps[b.Addr()] = map[string]bool{}
	admin.limitsMu.Unlock()
	if d := admin.Diagnostics(); !slices.Equal(d.Unruled, []string{b.Addr()}) {
		t.Errorf("%v", d.Unruled)
	}
}

// ---- temporary keys ----

// Who hears a key it did not know says its own at once, not at the next heartbeat.
func TestANewTemporaryKeyIsAnswered(t *testing.T) {
	net := transport.NewMemNet(1)
	quiet := func(addr string) *Node {
		n, err := New(Config{
			NodeAddr: addr, Nick: addr, PSK: "k", Transport: net.Node(addr),
			GossipInterval: time.Hour, HeartbeatInterval: time.Hour, EvictThreshold: 3 * time.Hour, SweepInterval: time.Hour,
		}, nil)
		if err != nil {
			t.Fatal(err)
		}
		n.Start()
		t.Cleanup(n.Stop)
		return n
	}
	a, b := quiet("10.0.0.1:1"), quiet("10.0.0.2:1")
	meetEachOther(a, b)
	has := func(n, of *Node) func() bool {
		return func() bool {
			pkts, err := n.codec.Message(pb.KindKV, pb.KVUpdate{}).Frames(of.Addr())
			return err == nil && pkts[0][0] == 0xE5
		}
	}
	b.send(a.Addr(), pb.KindHello, b.helloMessage())
	waitFor(t, "the answer", func() bool { return has(a, b)() && has(b, a)() })
	time.Sleep(50 * time.Millisecond) // whatever else is on its way
	for _, n := range []*Node{a, b} {
		n.codec.LearnSession(a.Addr(), "")
		n.codec.LearnSession(b.Addr(), "")
	}
	b.send(a.Addr(), pb.KindHello, b.helloMessage())
	waitFor(t, "the answer to one it already knows", has(b, a))
}

func TestNodesUseTemporaryKeysOnceTheyMet(t *testing.T) {
	net := transport.NewMemNet(1)
	a, b := memberNode(t, net, "10.0.0.1:1", ""), memberNode(t, net, "10.0.0.2:1", "")
	meetEachOther(a, b)
	temporary := func(n *Node) func() bool {
		return func() bool { l := n.codec.Links(); return len(l) == 1 && l[0].Temporary }
	}
	waitFor(t, "both keys", func() bool { return temporary(a)() && temporary(b)() })
	pkts := a.framesFor(a.codec.Message(pb.KindKV, pb.KVUpdate{Key: "k"}), b.Addr(), pb.KindKV)
	if len(pkts) != 1 || pkts[0][0] != 0xE5 {
		t.Fatalf("a write goes as %#x", pkts[0][0])
	}
	a.Set("k", "v", 0)
	waitFor(t, "the write", holds(b, "k", "v"))
	if r := a.CheckConsistency(); !r.Converged {
		t.Errorf("%+v", r)
	}
	// It comes back with another key, and no memory of the last one.
	b.Stop()
	waitFor(t, "the key to go with the goodbye", func() bool {
		pkts, err := a.codec.Message(pb.KindKV, pb.KVUpdate{}).Frames(b.Addr())
		return err == nil && pkts[0][0] != 0xE5
	})
	b = memberNode(t, net, "10.0.0.2:1", "")
	b.Model.AddPeer(a.Addr())
	a.Set("k", "w", 0)
	waitFor(t, "the store after a restart", holds(b, "k", "w"))
	a.Set("k", "x", 0)
	waitFor(t, "writes after a restart", holds(b, "k", "x"))
	if a.Metrics.AuthFailures.Load()+b.Metrics.AuthFailures.Load() != 0 {
		t.Error("an old temporary key was taken for a wrong pre-shared one")
	}
}

// The first answer a node ever gets already is under a temporary key: the two
// have not greeted each other.
func TestTheFirstSyncUsesATemporaryKey(t *testing.T) {
	net := transport.NewMemNet(1)
	quiet := func(addr string) *Node {
		n, err := New(Config{NodeAddr: addr, PSK: "k", Transport: net.Node(addr), HeartbeatInterval: time.Hour, GossipInterval: time.Hour}, nil)
		if err != nil {
			t.Fatal(err)
		}
		n.Start()
		t.Cleanup(n.Stop)
		return n
	}
	a, b := quiet("10.0.0.1:1"), quiet("10.0.0.2:1")
	a.Set("k", "v", 0)
	first := byte(0)
	conn, err := b.tr.Dial(a.Addr())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	pkt, _ := b.codec.Encode(pb.KindStateRequest, pb.StateRequest{From: b.Addr(), Session: b.codec.SessionKey()})
	if err := transport.WriteFrameTo(conn, time.Second, pkt); err != nil {
		t.Fatal(err)
	}
	frame, err := transport.ReadFrameFrom(conn, time.Second)
	if err == nil {
		first = frame[0]
	}
	if _, openErr := b.codec.Open(frame); first != 0xE5 || openErr != nil {
		t.Errorf("answered with %#x: %v, %v", first, err, openErr)
	}
	b.Model.AddPeer(a.Addr())
	b.requestStateFromPeers()
	if v, _ := b.Get("k"); v != "v" {
		t.Errorf("got %q", v)
	}
}
