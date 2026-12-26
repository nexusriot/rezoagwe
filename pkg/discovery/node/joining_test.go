package node

import (
	"encoding/json"
	"fmt"
	"net"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nexusriot/rezoagwe/pkg/bootstrap/server"
	"github.com/nexusriot/rezoagwe/pkg/discovery/diagnostics"
	"github.com/nexusriot/rezoagwe/pkg/members"
	pb "github.com/nexusriot/rezoagwe/pkg/proto"
	"github.com/nexusriot/rezoagwe/pkg/qr"
	"github.com/nexusriot/rezoagwe/pkg/transport"
)

const seedAddr = "10.0.0.99:9999"

func memberConfig(tr transport.Transport, addr, dir, psk string, admins ...string) Config {
	return Config{
		NodeAddr: addr, Nick: "n" + addr, PSK: psk, Transport: tr, Admins: admins,
		DataPath:       filepath.Join(dir, strings.ReplaceAll(addr, ":", "_")+".json"),
		GossipInterval: 40 * time.Millisecond, HeartbeatInterval: 40 * time.Millisecond,
		EvictThreshold: 2 * time.Second, SweepInterval: 50 * time.Millisecond,
	}
}

func startNode(t *testing.T, cfg Config) *Node {
	t.Helper()
	n, err := New(cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	n.Start()
	t.Cleanup(n.Stop)
	return n
}

func rendezvous(t *testing.T, mem *transport.MemNet, dir, psk string, admins ...string) *server.Server {
	t.Helper()
	s, err := server.New(server.Config{Port: 9999, NodeTimeout: time.Hour, PSK: psk, Admins: admins,
		DataPath: filepath.Join(dir, "roster.json"), Transport: mem.Node(seedAddr)})
	if err != nil {
		t.Fatal(err)
	}
	s.Start()
	t.Cleanup(s.Stop)
	return s
}

func invite(t *testing.T, admin *Node, role string) (Invitation, pb.Invitation) {
	t.Helper()
	i, err := admin.Invite(role, time.Hour, nil)
	if err != nil {
		t.Fatal(err)
	}
	v, err := pb.ParseInvitation(i.Code)
	if err != nil {
		t.Fatal(err)
	}
	return i, v
}

func keyOf(n *Node) string { return n.codec.KeyFingerprint() }

func hasKeyOf(n, admin *Node) func() bool {
	return func() bool { return keyOf(n) == keyOf(admin) }
}

func TestAnInvitationIsAllADeviceNeeds(t *testing.T) {
	mem, dir := transport.NewMemNet(1), t.TempDir()
	admin := startNode(t, memberConfig(mem.Node("10.0.0.1:1"), "10.0.0.1:1", dir, "k", members.Self))
	if _, err := admin.Set("a", "1", 0); err != nil {
		t.Fatal(err)
	}
	i, v := invite(t, admin, "")
	if strings.Contains(i.Code, "k") && v.Cluster == "k" {
		t.Error("the code holds the key")
	}
	if code, _ := qr.Encode(i.Code); len(i.QR) == 0 || !slices.Equal(i.QR, code.Rows()) {
		t.Error("no QR code")
	}
	cfg := memberConfig(mem.Node("10.0.0.2:1"), "10.0.0.2:1", dir, "")
	if err := UseInvitation(cfg, v, time.Second); err != nil {
		t.Fatal(err)
	}
	b := startNode(t, cfg)
	b.Join()
	waitFor(t, "the store", holds(b, "a", "1"))
	if role := b.Members.SelfRole(); role != pb.RoleWriter {
		t.Errorf("it is a %q", role)
	}
	if _, err := b.Set("b", "2", 0); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "its write", holds(admin, "b", "2"))
	// Removed, it needs a new code, and that one counts although it had one before.
	if _, err := admin.RemoveMember(id(b), true); err != nil {
		t.Fatal(err)
	}
	b.Stop()
	_, second := invite(t, admin, pb.RoleReader)
	cfg.Transport = mem.Node("10.0.0.2:1")
	if err := UseInvitation(cfg, v, time.Second); err != nil {
		t.Errorf("the code it has used: %v", err)
	}
	if err := UseInvitation(cfg, second, time.Second); err != nil {
		t.Fatal(err)
	}
	b = startNode(t, cfg)
	b.Join()
	waitFor(t, "to be back", func() bool { return b.Members.SelfRole() == pb.RoleReader && keyOf(b) == keyOf(admin) })
	v = second

	list := admin.Members.Overview().Invites
	if len(list) != 2 || list[0].Used == 0 || list[0].Member != id(b) {
		t.Errorf("the invitation is listed as %+v", list)
	}

	// Started again it needs neither the code nor anything else, and the code does no
	// harm. It is not asked for again, so an old one is fine.
	b.Stop()
	v.Expires = 1
	cfg.Transport = mem.Node("10.0.0.2:1")
	if err := UseInvitation(cfg, v, time.Second); err != nil {
		t.Errorf("with the code it joined with: %v", err)
	}
	b = startNode(t, cfg)
	b.Join()
	if b.Members.SelfRole() != pb.RoleReader || keyOf(b) != keyOf(admin) {
		t.Errorf("after a restart it is a %q with key %s", b.Members.SelfRole(), keyOf(b))
	}

	// With its cluster forgotten it would be alone in another one, and lose the list.
	b.Stop()
	cfg.Cluster, cfg.Transport = "another", mem.Node("10.0.0.2:1")
	if n, err := New(cfg, NopEvents{}); err == nil {
		n.Stop()
		t.Error("it started in another cluster")
	} else if !strings.Contains(err.Error(), fmt.Sprintf("%q", v.Cluster)) {
		t.Errorf("%v does not name the cluster", err)
	}
}

func TestAnInvitationWorksOnce(t *testing.T) {
	mem, dir := transport.NewMemNet(1), t.TempDir()
	admin := startNode(t, memberConfig(mem.Node("10.0.0.1:1"), "10.0.0.1:1", dir, "k", members.Self))
	use := func(addr string, v pb.Invitation) (Config, error) {
		cfg := memberConfig(mem.Node(addr), addr, dir, "")
		t.Cleanup(func() { cfg.Transport.Close() })
		return cfg, UseInvitation(cfg, v, time.Second)
	}
	refused := func(what string, v pb.Invitation, why string) {
		t.Helper()
		cfg, err := use("10.0.0.9:1", v)
		if err == nil || !strings.Contains(err.Error(), why) {
			t.Errorf("%s: %v", what, err)
		}
		if s := members.Peek(cfg.DataPath+".members", nil, ""); s.Joined || s.Keys.Current != "" {
			t.Errorf("%s: it learned %+v", what, s)
		}
	}
	_, v := invite(t, admin, pb.RoleReader)
	if _, err := use("10.0.0.2:1", v); err != nil {
		t.Fatal(err)
	}
	refused("used by another", v, "used already")

	i, cancelled := invite(t, admin, "")
	if err := admin.CancelInvite(i.ID); err != nil {
		t.Fatal(err)
	}
	refused("cancelled", cancelled, "does not know this invitation")

	_, other := invite(t, admin, "")
	guessed := other
	guessed.Secret = make([]byte, pb.InviteSecretLen)
	refused("a guess", guessed, "does not know this invitation")
	impostor := other
	impostor.Admin = "00112233445566778899aabbccddeeff"
	refused("answered by somebody else", impostor, "not from the administrator")
	_, forSeed := invite(t, admin, pb.RoleRendezvous)
	refused("for a rendezvous", forSeed, "for a rendezvous")

	short, err := admin.Invite("", time.Second, nil)
	if err != nil {
		t.Fatal(err)
	}
	expired, _ := pb.ParseInvitation(short.Code)
	time.Sleep(1100 * time.Millisecond)
	refused("expired", expired, "expired")
	expired.Expires += 1000 // the device may have a wrong clock, or be told so
	refused("expired at the administrator", expired, "expired")

	// The device that got an answer from somebody else was let in there, and left.
	roles := map[string]int{}
	for _, m := range admin.Members.Overview().Members {
		roles[m.Role]++
	}
	if roles[pb.RoleReader] != 1 || roles[pb.RoleWriter] != 1 {
		t.Errorf("members by role: %v", roles)
	}
}

func TestOnlyAnAdministratorInvites(t *testing.T) {
	_, b, _ := managed(t, transport.NewMemNet(1))
	if _, err := b.Invite("", 0, nil); err == nil || !strings.Contains(err.Error(), "administrator") {
		t.Errorf("a writer made an invitation: %v", err)
	}
	if _, err := b.ChangeKey(); err == nil {
		t.Error("a writer changed the key")
	}
	// A key somebody else signed is no key, whoever hands it over.
	id := b.Members.Identity()
	forged := id.SignKey(b.Cluster(), pb.KeyRecord{Seq: 9, Key: "mine", At: 1})
	if changed, _ := b.Members.MergeKeys([]pb.KeyRecord{forged}); changed {
		t.Error("a node took a key no administrator signed")
	}
}

// answerOnWire uses an invitation and returns both frames as they went over the
// network.
func answerOnWire(t *testing.T, admin *Node, v pb.Invitation) (ask, answer []byte) {
	t.Helper()
	who, _ := pb.NewIdentity()
	codec := pb.NewCodecWith(pb.CodecOptions{Key: pb.InviteKey(v.Secret, v.Cluster), Cluster: v.Cluster, Identity: who, AlwaysSign: true})
	ask, err := codec.Message(pb.KindJoin, pb.Join{Nick: "x", Session: codec.SessionKey()}).Proven()
	if err != nil {
		t.Fatal(err)
	}
	near, far := net.Pipe()
	go func() { defer far.Close(); admin.serveInvitation(far, ask) }()
	answer, err = transport.ReadFrameFrom(near, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	return ask, answer
}

func TestACodeFoundLaterOpensNothing(t *testing.T) {
	mem := transport.NewMemNet(1)
	admin := memberNode(t, mem, "10.0.0.1:1", "", members.Self)
	_, v := invite(t, admin, "")
	_, answer := answerOnWire(t, admin, v)
	late := pb.NewCodecWith(pb.CodecOptions{Key: pb.InviteKey(v.Secret, v.Cluster), Cluster: v.Cluster})
	if _, err := late.Open(answer); err == nil {
		t.Fatal("whoever has the code can read a recorded answer, and with it the key")
	}
	// A request that gives no temporary key must not be answered in a way that could.
	who, _ := pb.NewIdentity()
	_, v = invite(t, admin, "")
	codec := pb.NewCodecWith(pb.CodecOptions{Key: pb.InviteKey(v.Secret, v.Cluster), Cluster: v.Cluster, Identity: who, AlwaysSign: true})
	ask, _ := codec.Message(pb.KindJoin, pb.Join{Nick: "x"}).Proven()
	if out, mine, joined, err := admin.Members.AnswerInvitation(ask, nil, nil); out != nil || !mine || joined != nil || err == nil {
		t.Errorf("answered without a temporary key: %v %v", joined, err)
	}
}

func TestAnAnswerThatGotLostIsGivenAgain(t *testing.T) {
	mem := transport.NewMemNet(1)
	admin := memberNode(t, mem, "10.0.0.1:1", "", members.Self)
	_, v := invite(t, admin, "")
	who, _ := pb.NewIdentity()
	for range 2 {
		codec := pb.NewCodecWith(pb.CodecOptions{Key: pb.InviteKey(v.Secret, v.Cluster), Cluster: v.Cluster, Identity: who, AlwaysSign: true})
		ask, _ := codec.Message(pb.KindJoin, pb.Join{Session: codec.SessionKey()}).Proven()
		out, _, _, err := admin.Members.AnswerInvitation(ask, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		f, err := codec.Open(out)
		var j pb.Joined
		if err != nil || json.Unmarshal(f.Body, &j) != nil || j.Refused != "" || j.First != "k" {
			t.Fatalf("%v %+v", err, j)
		}
	}
	if _, err := admin.RemoveMember(who.Member(), false); err != nil {
		t.Fatal(err)
	}
	codec := pb.NewCodecWith(pb.CodecOptions{Key: pb.InviteKey(v.Secret, v.Cluster), Cluster: v.Cluster, Identity: who, AlwaysSign: true})
	ask, _ := codec.Message(pb.KindJoin, pb.Join{Session: codec.SessionKey()}).Proven()
	out, _, joined, _ := admin.Members.AnswerInvitation(ask, nil, nil)
	f, _ := codec.Open(out)
	if joined != nil || !strings.Contains(string(f.Body), "refused") || strings.Contains(string(f.Body), `"first"`) {
		t.Errorf("a removed member came back with its old invitation: %s", f.Body)
	}
}

func TestChangingTheKeyInterruptsNothing(t *testing.T) {
	admin, b, c := managed(t, transport.NewMemNet(1))
	old := keyOf(admin)
	dropped := func(x *Node) [2]uint64 {
		s := x.Metrics.Snapshot()
		return [2]uint64{s.AuthFailures, s.MemberDrops}
	}
	before := map[*Node][2]uint64{}
	for _, x := range []*Node{admin, b, c} {
		before[x] = dropped(x) // nobody was approved at first
	}
	stop, done := make(chan struct{}), make(chan int)
	go func() { // somebody writes all the while
		n := 0
		for {
			select {
			case <-stop:
				done <- n
				return
			default:
			}
			n++
			if n <= 200 { // what the recent chat holds
				b.SendChat("line")
			}
			_, _ = b.Set("k", strings.Repeat("x", n), 0)
			time.Sleep(15 * time.Millisecond)
		}
	}()
	for range 2 {
		status, err := admin.ChangeKey()
		if err != nil {
			t.Fatal(err)
		}
		if status.ID == old || status.ID != keyOf(admin) {
			t.Fatalf("the key is %s, before %s", status.ID, old)
		}
		old = status.ID
		waitFor(t, "the key at b", hasKeyOf(b, admin))
		waitFor(t, "the key at c", hasKeyOf(c, admin))
	}
	waitFor(t, "everybody to be told", func() bool { return len(admin.KeyStatus().Behind) == 0 })
	close(stop)
	n := <-done
	waitFor(t, "the last write", holds(c, "k", strings.Repeat("x", n)))
	lines := 0
	defer func() { t.Logf("%d of %d lines", lines, min(n, 200)) }()
	waitFor(t, "every line", func() bool {
		lines = 0
		for _, e := range c.Chat() {
			if e.Text == "line" {
				lines++
			}
		}
		return lines == min(n, 200)
	})
	for _, x := range []*Node{admin, b, c} {
		if now := dropped(x); now != before[x] {
			t.Errorf("%s dropped packets, unreadable and refused: %v, before %v", x.Addr(), now, before[x])
		}
	}
}

func TestARemovedMemberDoesNotGetTheNewKey(t *testing.T) {
	mem := transport.NewMemNet(1)
	admin, b, c := managed(t, mem)
	old := keyOf(admin)
	if _, err := admin.RemoveMember(id(c), true); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the key at b", hasKeyOf(b, admin))
	waitFor(t, "c to hear of it", func() bool { return c.Members.SelfRole() == pb.RoleRemoved })
	c.helloAllPeers()
	for _, a := range []string{admin.Addr(), b.Addr()} {
		c.send(a, pb.KindHello, c.helloMessage())
	}
	time.Sleep(300 * time.Millisecond)
	if keyOf(c) != old {
		t.Fatal("a removed member was given the new key")
	}
	if n := len(c.Members.Records()); n > 4 {
		t.Errorf("it knows %d members", n)
	}
	// It learns nothing more about the others either.
	if _, err := admin.SetMember("00112233445566778899aabbccddeeff", pb.RoleReader); err != nil {
		t.Fatal(err)
	}
	c.send(admin.Addr(), pb.KindHello, c.helloMessage())
	time.Sleep(100 * time.Millisecond)
	if c.Members.Role("00112233445566778899aabbccddeeff") != "" {
		t.Error("a removed member is told who joined after it")
	}
}

func TestTheOldKeyIsNoIntroduction(t *testing.T) {
	mem := transport.NewMemNet(1)
	admin, b, _ := managed(t, mem)
	if _, err := admin.ChangeKey(); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the key at b", hasKeyOf(b, admin))
	thief := memberNode(t, mem, "10.0.0.8:1", "", id(admin)) // has the old one
	meetEachOther(thief, admin)
	thief.Join()
	time.Sleep(300 * time.Millisecond)
	if isWaiting(admin, thief)() {
		t.Error("the old key still puts somebody on the list of those who wait")
	}
	if keyOf(thief) == keyOf(admin) {
		t.Error("the old key buys the new one")
	}
}

func TestAMemberThatWasAwayGetsTheKey(t *testing.T) {
	mem, dir := transport.NewMemNet(1), t.TempDir()
	admin := startNode(t, memberConfig(mem.Node("10.0.0.1:1"), "10.0.0.1:1", dir, "k", members.Self))
	_, v := invite(t, admin, "")
	cfg := memberConfig(mem.Node("10.0.0.2:1"), "10.0.0.2:1", dir, "")
	if err := UseInvitation(cfg, v, time.Second); err != nil {
		t.Fatal(err)
	}
	b := startNode(t, cfg)
	b.Join()
	waitFor(t, "b to be a peer", func() bool { return admin.Model.HasPeer(b.Addr()) && b.Model.HasPeer(admin.Addr()) })
	b.Stop()
	waitFor(t, "b to be gone", func() bool { return !admin.Model.HasPeer(b.Addr()) })
	for range pb.MaxOlderKeys {
		if _, err := admin.ChangeKey(); err != nil {
			t.Fatal(err)
		}
	}
	if away := admin.KeyStatus().Away; !slices.Equal(away, []string{"n10.0.0.2:1"}) {
		t.Errorf("away: %v", away)
	}
	if _, err := admin.Set("since", "v", 0); err != nil {
		t.Fatal(err)
	}
	cfg.Transport = mem.Node("10.0.0.2:1")
	b = startNode(t, cfg)
	b.Join()
	waitFor(t, "the key", hasKeyOf(b, admin))
	waitFor(t, "what it missed", holds(b, "since", "v"))

	// The administrator's node starts with the key it was given first, and goes on
	// with the newest.
	want := keyOf(admin)
	admin.Stop()
	again := memberConfig(mem.Node("10.0.0.1:1"), "10.0.0.1:1", dir, "k", members.Self)
	admin = startNode(t, again)
	if keyOf(admin) != want {
		t.Error("after a restart the key is the old one")
	}
	// One that was changed by hand holds.
	admin.Stop()
	again.PSK, again.Transport = "by hand", mem.Node("10.0.0.1:1")
	admin = startNode(t, again)
	if got := admin.Members.Keys(); got.Current != "by hand" || got.Seq != 0 {
		t.Errorf("started with another key it uses change %d", got.Seq)
	}
}

func TestTwoAdministratorsChangeTheKeyAtOnce(t *testing.T) {
	mem, dir := transport.NewMemNet(1), t.TempDir()
	addrs := []string{"10.0.0.1:1", "10.0.0.2:1", "10.0.0.3:1"}
	var ids []string
	for _, a := range addrs {
		l, err := members.Open(members.Config{Path: memberConfig(nil, a, dir, "k").DataPath + ".members", Cluster: pb.DefaultCluster})
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, l.Identity().Member())
	}
	var nodes []*Node
	for _, a := range addrs {
		nodes = append(nodes, startNode(t, memberConfig(mem.Node(a), a, dir, "k", ids[0], ids[1])))
	}
	a, b, c := nodes[0], nodes[1], nodes[2]
	if _, err := a.SetMember(ids[2], pb.RoleWriter); err != nil {
		t.Fatal(err)
	}
	// Each changes it without having heard from the other. Neither can read what the
	// other sends then, apart from a greeting with the key from before.
	for _, n := range []*Node{a, b} {
		if _, err := n.ChangeKey(); err != nil {
			t.Fatal(err)
		}
	}
	if keyOf(a) == keyOf(b) {
		t.Fatal("they made the same key")
	}
	meetEachOther(nodes...)
	waitFor(t, "one key everywhere", func() bool { return keyOf(a) == keyOf(b) && keyOf(c) == keyOf(a) })
}

func TestARendezvousThatChecksMembers(t *testing.T) {
	mem, dir := transport.NewMemNet(1), t.TempDir()
	cfg := memberConfig(mem.Node("10.0.0.1:1"), "10.0.0.1:1", dir, "k", members.Self)
	cfg.BootstrapAddrs = []string{seedAddr}
	admin := startNode(t, cfg)
	s := rendezvous(t, mem, dir, "k", id(admin))
	admin.Join()
	seed := s.Members.Identity().Member()
	asks := func() bool {
		return slices.ContainsFunc(admin.Members.Overview().Waiting, func(w members.Waiting) bool { return w.Member == seed && w.Rendezvous })
	}
	waitFor(t, "the rendezvous to ask", asks)
	// Approved like any other it still becomes no more than it is.
	if r, err := admin.SetMember(seed, pb.RoleWriter); err != nil || r.Role != pb.RoleRendezvous {
		t.Fatalf("%+v %v", r, err)
	}
	waitFor(t, "it to know", func() bool { return s.Members.SelfRole() == pb.RoleRendezvous })

	// Who only has the key is told about the administrator, to ask there.
	c := memberConfig(mem.Node("10.0.0.3:1"), "10.0.0.3:1", dir, "k", id(admin))
	c.BootstrapAddrs = cfg.BootstrapAddrs
	stranger := startNode(t, c)
	stranger.Join()
	waitFor(t, "a request to join", isWaiting(admin, stranger))
	if n := s.Model.GetNodes(); !slices.Equal(n, []string{admin.Addr()}) {
		t.Errorf("it lists %v", n)
	}
	plain := memberConfig(mem.Node("10.0.0.4:1"), "10.0.0.4:1", dir, "k")
	plain.BootstrapAddrs = cfg.BootstrapAddrs
	outsider := startNode(t, plain)
	outsider.Join()
	if got := outsider.Model.GetNodes(); len(got) != 0 {
		t.Errorf("a node that proves nothing was told of %v", got)
	}
	if !slices.ContainsFunc(outsider.HealthChecks(), func(c diagnostics.Check) bool { return strings.Contains(c.Title, "only serves members") }) {
		t.Error("and does not say why it is alone")
	}

	if _, err := admin.SetMember(id(stranger), pb.RoleWriter); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the new member on the list", func() bool { return slices.Contains(s.Model.GetNodes(), stranger.Addr()) })

	// Removing it changes the key, for the rendezvous as well.
	if _, err := admin.RemoveMember(id(stranger), true); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the rendezvous to have the key", func() bool { return s.Members.Keys().Current == admin.Members.Keys().Current })
	waitFor(t, "nobody to be behind", func() bool { return len(admin.KeyStatus().Behind) == 0 })
	waitFor(t, "the removed one to be off the list", func() bool { return !slices.Contains(s.Model.GetNodes(), stranger.Addr()) })
	stranger.discoverFromBootstrap()
	time.Sleep(100 * time.Millisecond)
	if slices.Contains(s.Model.GetNodes(), stranger.Addr()) || stranger.rosterRefused() != pb.RosterRemoved {
		t.Errorf("a removed member asked and got %q", stranger.rosterRefused())
	}

	// A new device finds everybody through it, knowing nothing but the code.
	_, v := invite(t, admin, "")
	d := memberConfig(mem.Node("10.0.0.5:1"), "10.0.0.5:1", dir, "")
	if err := UseInvitation(d, v, time.Second); err != nil {
		t.Fatal(err)
	}
	joined := startNode(t, d)
	if !slices.Equal(joined.cfg.BootstrapAddrs, []string{seedAddr}) {
		t.Errorf("seeds %v", joined.cfg.BootstrapAddrs)
	}
	joined.Join()
	waitFor(t, "it on the list", func() bool { return slices.Contains(s.Model.GetNodes(), joined.Addr()) })

	// A rendezvous can be removed as well, and does not get what comes after.
	if _, err := admin.RemoveMember(seed, true); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "it to know", func() bool { return s.Members.SelfRole() == pb.RoleRemoved })
	admin.registerWithBootstrap()
	joined.registerWithBootstrap()
	time.Sleep(100 * time.Millisecond)
	if s.Members.Keys().Current == admin.Members.Keys().Current {
		t.Error("a removed rendezvous was given the new key")
	}
}

func TestAReplacedKeyIntroducesNoRendezvous(t *testing.T) {
	mem := transport.NewMemNet(1)
	cfg := memberConfig(mem.Node("10.0.0.1:1"), "10.0.0.1:1", t.TempDir(), "k", members.Self)
	cfg.BootstrapAddrs = []string{seedAddr}
	admin := startNode(t, cfg)
	if _, err := admin.ChangeKey(); err != nil {
		t.Fatal(err)
	}
	s := rendezvous(t, mem, t.TempDir(), "k", id(admin))
	admin.registerWithBootstrap()
	waitFor(t, "the two to be in touch", func() bool { return admin.Members.MemberAt(seedAddr) == s.Members.Identity().Member() })
	time.Sleep(20 * time.Millisecond)
	if w := admin.Members.Overview().Waiting; len(w) != 0 {
		t.Errorf("the old key still introduces %+v", w)
	}
}

func TestARendezvousWithAnInvitation(t *testing.T) {
	mem, dir := transport.NewMemNet(1), t.TempDir()
	cfg := memberConfig(mem.Node("10.0.0.1:1"), "10.0.0.1:1", dir, "k", members.Self)
	cfg.BootstrapAddrs = []string{seedAddr}
	admin := startNode(t, cfg)
	_, v := invite(t, admin, pb.RoleRendezvous)
	sc := server.Config{Port: 9999, NodeTimeout: time.Hour, DataPath: filepath.Join(dir, "r.json"), Transport: mem.Node(seedAddr)}
	if err := server.UseInvitation(sc, v, time.Second); err != nil {
		t.Fatal(err)
	}
	s, err := server.New(sc)
	if err != nil {
		t.Fatal(err)
	}
	s.Start()
	defer s.Stop()
	admin.Join()
	waitFor(t, "the administrator on the list", func() bool { return slices.Contains(s.Model.GetNodes(), admin.Addr()) })
	if _, err := admin.ChangeKey(); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the key", func() bool { return s.Members.Keys().Current == admin.Members.Keys().Current })
}

func TestARendezvousWithoutAdministratorsIsNamed(t *testing.T) {
	mem, dir := transport.NewMemNet(1), t.TempDir()
	cfg := memberConfig(mem.Node("10.0.0.1:1"), "10.0.0.1:1", dir, "k", members.Self)
	cfg.BootstrapAddrs = []string{seedAddr}
	admin := startNode(t, cfg)
	s := rendezvous(t, mem, dir, "k")
	if _, err := admin.ChangeKey(); err != nil {
		t.Fatal(err)
	}
	admin.Join()
	// It is still told where the node is, with the key it has.
	waitFor(t, "the node on its list", func() bool { return slices.Contains(s.Model.GetNodes(), admin.Addr()) })
	if b := admin.KeyStatus().Behind; len(b) != 1 || !b[0].Rendezvous {
		t.Errorf("behind: %+v", b)
	}
}

// An administrator's node may hear a member at an address before that member's
// greeting. What was known about the address then belongs to somebody else.
func TestTheKeyGoesToTheTemporaryKeyOfTheGreeting(t *testing.T) {
	mem, sent := transport.NewMemNet(1), make(chan []byte, 1)
	admin, err := New(Config{NodeAddr: "10.0.0.1:1", PSK: "k", Admins: []string{members.Self},
		Transport: &tapped{Transport: mem.Node("10.0.0.1:1"), sent: sent}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Stop()
	var others []*Node
	for _, a := range []string{"10.0.0.2:1", "10.0.0.3:1"} {
		n, err := New(Config{NodeAddr: a, PSK: "k", Admins: []string{id(admin)}, Transport: mem.Node(a)}, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer n.Stop()
		if _, err := admin.SetMember(id(n), pb.RoleWriter); err != nil {
			t.Fatal(err)
		}
		others = append(others, n)
	}
	b, c := others[0], others[1]
	if _, err := admin.ChangeKey(); err != nil {
		t.Fatal(err)
	}
	admin.codec.LearnSession(b.Addr(), c.codec.SessionKey()) // left by another
	// It greeted with the old key.
	hello, _ := b.codec.Message(pb.KindHello, b.helloMessage()).Proven()
	f, err := admin.codec.Open(hello)
	if err != nil {
		t.Fatal(err)
	}
	admin.codec.Heard(b.Addr(), f)
	admin.compareKeys(b.Addr(), id(b), nil, b.codec.SessionKey())
	pkt := <-sent
	if f, err := c.codec.Open(pkt); err == nil {
		t.Fatalf("another node could open the %s", f.Kind)
	}
	if f, err := b.codec.Open(pkt); err != nil || f.Kind != pb.KindKeys {
		t.Errorf("the member it is for: %v %v", f.Kind, err)
	}
}

type tapped struct {
	transport.Transport
	sent chan []byte
}

func (t *tapped) Send(addr string, data []byte) error {
	if data[0] == 0xE5 {
		select {
		case t.sent <- data:
		default:
		}
	}
	return nil
}

func TestTheCodeStaysOutOfTheChat(t *testing.T) {
	admin, _, _ := managed(t, transport.NewMemNet(1))
	admin.Submit("/invite reader")
	code := ""
	for _, l := range admin.Activity() {
		if _, c, ok := strings.Cut(l, "rezoagwe:"); ok {
			code = "rezoagwe:" + c
		}
	}
	if _, err := pb.ParseInvitation(code); err != nil {
		t.Fatalf("no code in the activity feed: %v", err)
	}
	for _, e := range admin.Chat() {
		if strings.Contains(e.Text, "rezoagwe:") {
			t.Fatal("the code is in the chat history, which other members are given")
		}
	}
	for _, c := range [][2]string{
		{"/invites", "open until"}, {"/invite nobody", "nothing was changed"}, {"/key", "never changed"}, {"/changekey", "change 1"},
		{"/uninvite x", "nothing was changed"}, {"/remove abcdef writer x", "usage"},
	} {
		line, want := c[0], c[1]
		admin.Submit(line)
		said := admin.Chat()
		if got := said[max(0, len(said)-3):]; !slices.ContainsFunc(got, func(e pb.ChatEntry) bool { return strings.Contains(e.Text, want) }) {
			t.Errorf("%s said %q", line, said[len(said)-1].Text)
		}
	}
}
