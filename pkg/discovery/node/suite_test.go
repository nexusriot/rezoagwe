package node

import (
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nexusriot/rezoagwe/pkg/discovery/model"
	"github.com/nexusriot/rezoagwe/pkg/members"
	pb "github.com/nexusriot/rezoagwe/pkg/proto"
	"github.com/nexusriot/rezoagwe/pkg/transport"
)

func suiteNode(t *testing.T, net *transport.MemNet, i int, change func(*Config)) *Node {
	t.Helper()
	addr := fmt.Sprintf("10.0.0.%d:1", i)
	cfg := Config{
		NodeAddr: addr, Nick: fmt.Sprint("n", i), PSK: "k", Transport: net.Node(addr),
		// Slow, so that nothing but what the test asks for moves data.
		GossipInterval: time.Hour, HeartbeatInterval: time.Hour, EvictThreshold: 2 * time.Hour,
	}
	if change != nil {
		change(&cfg)
	}
	n, err := New(cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	n.Start()
	t.Cleanup(n.Stop)
	return n
}

func greet(nodes ...*Node) {
	meetEachOther(nodes...)
	for _, n := range nodes {
		n.helloAllPeers()
	}
}

func copyOf(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(t.TempDir(), "copy")
	if err := os.WriteFile(out, data, 0o600); err != nil {
		t.Fatal(err)
	}
	return out
}

// breakingTransport cuts streams off after a number of bytes read from them.
type breakingTransport struct {
	transport.Transport
	after int
}

type breakingConn struct {
	net.Conn
	left int
}

func (b *breakingTransport) Dial(addr string) (net.Conn, error) {
	c, err := b.Transport.Dial(addr)
	if err != nil || b.after == 0 {
		return c, err
	}
	return &breakingConn{c, b.after}, nil
}

func (c *breakingConn) Read(p []byte) (int, error) {
	if c.left <= 0 {
		c.Conn.Close()
		return 0, net.ErrClosed
	}
	n, err := c.Conn.Read(p[:min(len(p), c.left)])
	c.left -= n
	return n, err
}

func TestAStoreLargerThanAFrameReachesAJoiner(t *testing.T) {
	net := transport.NewMemNet(1)
	a := suiteNode(t, net, 1, nil)
	for i := range 5 {
		if _, err := a.Set(fmt.Sprint("big/", i), strings.Repeat("x", 15<<20), 0); err != nil {
			t.Fatal(err)
		}
	}
	b := suiteNode(t, net, 2, nil)
	b.requestStateFrom(a.Addr(), nil)
	if got := b.Model.Store.Len(); got != 5 {
		t.Fatalf("the joiner has %d of 5 values, %d MiB in all", got, 75)
	}
}

func TestABrokenSyncKeepsWhatArrived(t *testing.T) {
	mem := transport.NewMemNet(1)
	a := suiteNode(t, mem, 1, func(c *Config) { c.ChatHistory = 5000 })
	const keys = 3500
	for i := range keys {
		a.Model.Store.Set(fmt.Sprintf("k/%05d", i), "value")
	}
	for i := range 2300 {
		a.Model.AppendChat(pb.ChatEntry{TS: int64(100000 + i), Sender: a.Addr(), Text: fmt.Sprint("said ", i)})
	}
	a.announceJoin("10.0.0.9:1", "a notice")
	var link *breakingTransport
	b := suiteNode(t, mem, 2, func(c *Config) {
		link = &breakingTransport{Transport: c.Transport, after: 700 << 10}
		c.Transport, c.ChatHistory = link, 5000
	})
	b.Model.AppendChat(pb.ChatEntry{TS: 100000 + 2299, Sender: a.Addr(), Text: "said 2299"}) // heard live
	b.requestStateFrom(a.Addr(), nil)
	part := b.Model.Store.Len()
	if part == 0 || part >= keys {
		t.Fatalf("%d of %d keys arrived before the break", part, keys)
	}
	if _, since := b.Model.WantedChat(); since != 0 {
		t.Fatal("a broken sync counts as having all of the history")
	}
	link.after = 0
	in := b.Metrics.KVRejectedStale.Load()
	b.requestStateFrom(a.Addr(), nil)
	if b.Model.Store.Len() != keys {
		t.Fatalf("%d of %d keys", b.Model.Store.Len(), keys)
	}
	if again := b.Metrics.KVRejectedStale.Load() - in; again > uint64(part)/2 {
		t.Errorf("%d of %d entries were sent again", again, part)
	}
	lines, _, _ := b.Model.ChatPage("", "", 5000)
	if len(lines) != 2300 || lines[0].Text != "said 0" {
		t.Fatalf("%d lines of history", len(lines))
	}
	if _, since := b.Model.WantedChat(); since == 0 {
		t.Fatal("the whole history would be asked for again")
	}
}

// A peer that says "more" and sends nothing would keep a joiner reading for ever.
func TestAnEmptyPartEndsASync(t *testing.T) {
	net := transport.NewMemNet(1)
	b := suiteNode(t, net, 2, nil)
	codec := suiteNode(t, net, 3, nil).codec
	liar := net.Node("10.0.0.9:1")
	defer liar.Close()
	sent := make(chan int, 1)
	go func() {
		conn := <-liar.Streams()
		defer conn.Close()
		if _, err := transport.ReadFrameFrom(conn, time.Second); err != nil {
			return
		}
		n := 0
		for ; n < 50; n++ {
			pkt, _ := codec.Encode(pb.KindStateResponse, pb.StateResponse{KV: []pb.KVUpdate{}, More: true})
			if transport.WriteFrameTo(conn, time.Second, pkt) != nil {
				break
			}
		}
		sent <- n
	}()
	b.requestStateFrom("10.0.0.9:1", nil)
	if n := <-sent; n > 5 {
		t.Fatalf("read %d empty parts", n)
	}
}

// A peer from before parts gets the one frame it understands.
func TestAStateRequestWithoutPartsGetsOne(t *testing.T) {
	net := transport.NewMemNet(1)
	a, b := suiteNode(t, net, 1, nil), suiteNode(t, net, 2, nil)
	for i := range 2500 {
		a.Model.Store.Set(fmt.Sprint("k", i), "v")
	}
	if !b.exchangeStream(a.Addr(), pb.KindStateRequest, pb.StateRequest{From: b.Addr()}) || b.Model.Store.Len() != 2500 {
		t.Fatalf("%d of 2500", b.Model.Store.Len())
	}
}

func TestALineIsRecoveredFromSomebodyElse(t *testing.T) {
	for _, how := range []string{"author gone", "author lost it"} {
		t.Run(how, func(t *testing.T) {
			net := transport.NewMemNet(1)
			a, b, c := suiteNode(t, net, 1, nil), suiteNode(t, net, 2, nil), suiteNode(t, net, 3, nil)
			greet(a, b, c)
			waitFor(t, "greetings", func() bool { _, can := c.peerCan(b.Addr(), pb.CapHistory); return can })
			a.SendChat("first")
			waitForChat(t, c, "first")
			net.Partition(a.Addr(), c.Addr(), true)
			a.SendChat("missed by c")
			waitForChat(t, b, "missed by c")
			net.Partition(a.Addr(), c.Addr(), false)
			if how == "author gone" {
				c.chatGaps.Announce(a.Model.NodeID, a.Addr(), 2)
				net.Partition(a.Addr(), c.Addr(), true)
				c.Model.RemovePeer(a.Addr())
			} else {
				for i := range 600 { // more than it keeps
					a.system("notice %d", i)
				}
				c.chatGaps.Announce(a.Model.NodeID, a.Addr(), 2)
			}
			waitFor(t, "the line", func() bool {
				c.pullChatGaps()
				time.Sleep(20 * time.Millisecond)
				lines, _, _ := c.Model.ChatPage("", "missed by c", 5)
				return len(lines) == 1
			})
			if c.Metrics.ChatRecovered.Load() != 1 {
				t.Fatal("it was not recovered as a missing line")
			}
		})
	}
}

// Somebody else's word is not enough: the line has to be signed by its author.
func TestAForgedLineIsNotTakenFromSomebodyElse(t *testing.T) {
	net := transport.NewMemNet(1)
	a, b, c := suiteNode(t, net, 1, nil), suiteNode(t, net, 2, nil), suiteNode(t, net, 3, nil)
	greet(a, b, c)
	a.SendChat("first")
	waitForChat(t, c, "first")
	c.chatGaps.Announce(a.Model.NodeID, a.Addr(), 4)
	own := pb.ChatMessage{Sender: a.Addr(), Nick: "n1", Text: "forged", TS: 5, Seq: 2, Node: a.Model.NodeID}
	b.Members.Identity().SignChat(&own)
	bare := own
	bare.Seq, bare.Key, bare.Sig = 3, "", ""
	good := pb.ChatMessage{Sender: a.Addr(), Nick: "n1", Text: "genuine", TS: 5, Seq: 4, Node: a.Model.NodeID}
	a.Members.Identity().SignChat(&good)
	unasked := pb.ChatMessage{Sender: a.Addr(), Nick: "n1", Text: "unasked", TS: 5, Seq: 9, Node: a.Model.NodeID}
	a.Members.Identity().SignChat(&unasked)
	c.takeForAuthor(pb.ChatBacklog{From: b.Addr(), Author: a.Model.NodeID, Messages: []pb.ChatMessage{own, bare, unasked, good}})
	var got []string
	for _, e := range c.Chat() {
		if e.Kind == pb.ChatMsg {
			got = append(got, e.Text)
		}
	}
	if strings.Join(got, ",") != "genuine,first" && strings.Join(got, ",") != "first,genuine" {
		t.Fatalf("took %v", got)
	}
}

func TestConfirm(t *testing.T) {
	dir := t.TempDir()
	disk := func(mode string) func(*Config) {
		return func(c *Config) {
			c.DataPath, c.Durability = filepath.Join(dir, strings.ReplaceAll(c.NodeAddr, ":", "_")), mode
		}
	}
	net := transport.NewMemNet(1)
	a := suiteNode(t, net, 1, disk("snapshot"))
	b := suiteNode(t, net, 2, disk("journal-sync"))
	c := suiteNode(t, net, 3, disk("snapshot"))
	d := suiteNode(t, net, 4, nil)
	greet(a, b, c, d)
	states := func(r Confirmation) string {
		var out []string
		for _, p := range r.Peers {
			out = append(out, p.State)
		}
		return strings.Join(out, ",")
	}
	u, err := a.Set("k", "v", 0)
	if err != nil {
		t.Fatal(err)
	}
	if r := a.Confirm(u, ConfirmOptions{Copies: 2}); !r.OK || r.Confirmed != 2 {
		t.Fatalf("%+v", r)
	}
	// Really in the file of c, which nobody has flushed.
	if saved := model.NewModel(model.Config{NodeAddr: ":9", DataPath: copyOf(t, c.cfg.DataPath)}); saved.Store.Len() != 1 {
		t.Fatal("c said that it saved the value and did not")
	}
	if r := a.Confirm(u, ConfirmOptions{}); r.OK || r.Confirmed != 2 || states(r) != "synced,saved,memory" {
		t.Fatalf("%+v", r)
	}
	if r := a.Confirm(u, ConfirmOptions{Copies: 2, Synced: true}); r.OK || r.Confirmed != 1 {
		t.Fatalf("a copy that is not synced counted: %+v", r)
	}
	if r := a.Confirm(u, ConfirmOptions{Copies: 1, Synced: true}); !r.OK {
		t.Fatalf("%+v", r)
	}

	// b has something newer, and says so rather than confirming what is lost.
	net.Partition(a.Addr(), b.Addr(), true)
	b.Set("k", "newer", 0)
	b.Set("k", "newest", 0)
	net.Partition(a.Addr(), b.Addr(), false)
	r := a.Confirm(u, ConfirmOptions{Copies: 3, Timeout: 2 * time.Second})
	if r.OK || !r.Superseded {
		t.Fatalf("%+v", r)
	}

	// A counter that others added to meanwhile still holds this one's part.
	for _, n := range []*Node{a, b, c} {
		if _, err := n.Increment("n", 2); err != nil {
			t.Fatal(err)
		}
	}
	if r, ok := a.ConfirmKey("n", ConfirmOptions{Copies: 2}); !ok || !r.OK {
		t.Fatalf("%+v", r)
	}
	del, _ := a.Delete("k")
	if r := a.Confirm(del, ConfirmOptions{Copies: 2}); !r.OK {
		t.Fatalf("a delete: %+v", r)
	}

	// Nobody answers: it says so when the time is up, and not later.
	for _, n := range []*Node{b, c, d} {
		net.Partition(a.Addr(), n.Addr(), true)
	}
	u, _ = a.Set("alone", "v", 0)
	started := time.Now()
	r = a.Confirm(u, ConfirmOptions{Copies: 1, Timeout: 300 * time.Millisecond})
	if took := time.Since(started); r.OK || r.Confirmed != 0 || took > 2*time.Second {
		t.Fatalf("after %s: %+v", took, r)
	}
	if _, ok := a.ConfirmKey("no such key", ConfirmOptions{}); ok {
		t.Fatal("confirmed nothing")
	}
}

// Only what is really there counts, and only once.
func TestWhatDoesNotConfirm(t *testing.T) {
	net, dir := transport.NewMemNet(1), t.TempDir()
	at := func(name string) func(*Config) { return func(c *Config) { c.DataPath = filepath.Join(dir, name) } }
	a, b := suiteNode(t, net, 1, nil), suiteNode(t, net, 2, at("b"))
	u, _ := a.Set("k", "v", 0)
	if r := a.Confirm(u, ConfirmOptions{}); r.OK {
		t.Fatalf("confirmed by all of nobody: %+v", r)
	}
	if _, err := b.Model.SaveNow(); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(copyOf(t, b.cfg.DataPath), filepath.Join(dir, "twin")); err != nil {
		t.Fatal(err)
	}
	twin := suiteNode(t, net, 3, at("twin"))
	if twin.Model.NodeID != b.Model.NodeID {
		t.Fatal("the copy is not the same node")
	}
	greet(a, b, twin)
	r := a.Confirm(u, ConfirmOptions{Copies: 2, Timeout: 2 * time.Second})
	if r.OK || r.Confirmed != 1 || !strings.Contains(r.String(), "the same node under another address") {
		t.Fatalf("one node counted twice: %+v", r)
	}

	divergeAtTheSameVersion(t, a, b, "colour", "blue", "green")
	twin.Stop()
	if r, _ := a.ConfirmKey("colour", ConfirmOptions{Copies: 1, Timeout: time.Second}); r.Confirmed != 0 ||
		!strings.Contains(r.String(), "another value under the") {
		t.Fatalf("another value was confirmed: %+v", r)
	}
}

func TestAMapWaitsForPeersThatHaveNone(t *testing.T) {
	net := transport.NewMemNet(1)
	a, b := suiteNode(t, net, 1, nil), suiteNode(t, net, 2, nil)
	a.Model.AddPeer(b.Addr())
	hello := func(caps ...string) {
		a.limitsMu.Lock()
		defer a.limitsMu.Unlock()
		a.peerCaps[b.Addr()] = map[string]bool{}
		for _, c := range caps {
			a.peerCaps[b.Addr()][c] = true
		}
	}
	hello(pb.CapTree)
	if _, err := a.SetField("m", "f", "v"); !errors.Is(err, ErrNoMaps) || !strings.Contains(err.Error(), "n2") && !strings.Contains(err.Error(), b.Addr()) {
		t.Fatalf("a map that a peer would refuse: %v", err)
	}
	hello(pb.CapTree, pb.CapMaps)
	if e, err := a.SetField("m", "f", "v"); err != nil || e.Value != `{"f":"v"}` {
		t.Fatalf("%+v, %v", e, err)
	}
}

// Among members a node is who signed the answer, not who it says it is.
func TestAMemberCountsOnceWhateverItCallsItself(t *testing.T) {
	net, dir := transport.NewMemNet(1), t.TempDir()
	admin := memberNode(t, net, "10.0.0.1:1", dir, members.Self)
	b := memberNode(t, net, "10.0.0.2:1", dir, id(admin))
	meetEachOther(admin, b)
	waitFor(t, "a request to join", isWaiting(admin, b))
	if _, err := admin.SetMember(id(b), pb.RoleWriter); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the approval", func() bool { return b.Members.SelfRole() == pb.RoleWriter })
	if _, err := b.Model.SaveNow(); err != nil {
		t.Fatal(err)
	}
	files, _ := filepath.Glob(b.cfg.DataPath + "*")
	for _, f := range files {
		os.Rename(copyOf(t, f), strings.Replace(f, "10.0.0.2_1", "10.0.0.3_1", 1))
	}
	state := filepath.Join(dir, "10.0.0.3_1.json")
	data, err := os.ReadFile(state)
	if err != nil {
		t.Fatal(err)
	}
	os.WriteFile(state, []byte(strings.ReplaceAll(string(data), b.Model.NodeID, strings.Repeat("7", len(b.Model.NodeID)))), 0o600)
	twin := memberNode(t, net, "10.0.0.3:1", dir, id(admin))
	if id(twin) != id(b) || twin.Model.NodeID == b.Model.NodeID {
		t.Fatalf("want one member with two node ids: %s %s", twin.Model.NodeID, b.Model.NodeID)
	}
	meetEachOther(admin, b, twin)
	waitFor(t, "the twin to be trusted", func() bool { return admin.Members.Trusted(twin.Addr()) && admin.Members.Trusted(b.Addr()) })
	u, err := admin.Set("k", "v", 0)
	if err != nil {
		t.Fatal(err)
	}
	if r := admin.Confirm(u, ConfirmOptions{Copies: 2, Timeout: 2 * time.Second}); r.OK || r.Confirmed != 1 {
		t.Fatalf("one member counted twice: %+v", r)
	}
}

func TestConfirmAmongMembers(t *testing.T) {
	admin, b, c := managed(t, transport.NewMemNet(1))
	u, err := admin.Set("k", "v", 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := admin.SetMember(id(c), pb.RoleReader); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "c to be read-only", func() bool { return c.Members.SelfRole() == pb.RoleReader })
	r := admin.Confirm(u, ConfirmOptions{Copies: 2, Timeout: time.Second})
	for _, p := range r.Peers {
		if p.Addr == c.Addr() && !strings.Contains(p.Reason, "read-only") || p.Addr == b.Addr() && p.State != pb.ConfirmMemory {
			t.Errorf("%+v", p)
		}
	}
	// A reader passes on no value that b does not have, even a signed one.
	fresh := u
	fresh.Key, fresh.Version.Counter, fresh.By, fresh.Sig = "unseen", u.Version.Counter+1, "", ""
	admin.Members.Identity().SignValue(admin.Cluster(), &fresh)
	if got := b.confirmFor(pb.Confirm{From: c.Addr(), Update: fresh}, id(c)); got.State != pb.ConfirmRefused || !strings.Contains(got.Reason, "sender is read-only") {
		t.Fatalf("%+v", got)
	}
	// What nobody signed is not taken this way either.
	forged := u
	forged.Value, forged.Version.Counter = "forged", u.Version.Counter+5
	if got := b.confirmFor(pb.Confirm{From: admin.Addr(), Update: forged}, id(admin)); got.State != pb.ConfirmRefused || !strings.Contains(got.Reason, "no member signed it") {
		t.Fatalf("%+v", got)
	}
	if v, _ := b.Get("k"); v != "v" {
		t.Fatalf("b holds %q", v)
	}
}
