package node

import (
	"crypto/rand"
	"errors"
	"fmt"
	"net"
	"slices"
	"strings"
	"time"

	log "github.com/sirupsen/logrus"

	"github.com/nexusriot/rezoagwe/pkg/discovery/model"
	"github.com/nexusriot/rezoagwe/pkg/members"
	pb "github.com/nexusriot/rezoagwe/pkg/proto"
	"github.com/nexusriot/rezoagwe/pkg/qr"
	"github.com/nexusriot/rezoagwe/pkg/transport"
)

// This file is how nodes come in with an invitation (members/invites.go), and how
// the pre-shared key changes for those who stay (members/keyring.go).

// saved completes the configuration by what the node was told while it ran before.
func (c Config) saved() Config {
	if c.DataPath == "" {
		c.BootstrapAddrs = seedsOf(c.BootstrapAddrs, nil, c.DefaultSeeds)
		return c
	}
	s := members.Peek(c.DataPath+".members", c.Vault, c.PSK)
	c.BootstrapAddrs = seedsOf(c.BootstrapAddrs, s.Seeds, c.DefaultSeeds)
	c.keys = &s.Keys
	return c
}

func seedsOf(given, saved, otherwise []string) []string {
	for _, s := range [][]string{given, saved} {
		if len(s) > 0 {
			return s
		}
	}
	return otherwise
}

// UseInvitation lets this node into the cluster of an invitation, before it is
// started. What it learns stays beside the state file, so that starting the node
// takes no key, administrator or seed any more. Doing it again does nothing.
func UseInvitation(cfg Config, v pb.Invitation, timeout time.Duration) error {
	if cfg.DataPath == "" {
		return errors.New("a node needs a state file to join with an invitation")
	}
	cfg.Cluster = v.Cluster
	cfg.applyDefaults()
	m, err := model.Open(model.Config{NodeAddr: cfg.NodeAddr, AdvertiseAddr: cfg.AdvertiseAddr, Nick: cfg.Nick,
		DataPath: cfg.DataPath, Durability: cfg.Durability, ChatHistory: cfg.ChatHistory, Vault: cfg.Vault})
	if err != nil {
		return err
	}
	defer m.Close()
	list, err := openMembers(cfg, m)
	if err != nil {
		return err
	}
	dial := func(addr string) (net.Conn, error) { return net.DialTimeout("tcp", addr, timeout) }
	if cfg.Transport != nil {
		dial = cfg.Transport.Dial
	}
	return list.UseInvitation(v, pb.Join{Nick: m.Nick(), Node: m.NodeID}, dial, timeout)
}

// lookUpContacts finds the cluster again without a rendezvous.
func (n *Node) lookUpContacts() {
	if len(n.Model.GetNodes()) > 0 {
		return
	}
	for _, c := range n.Members.Contacts() {
		if n.Model.AddPeer(c) {
			log.Debugf("looking for the cluster at %s", c)
		}
	}
}

// Invitation is a new one, to be shown once: nobody can read its code again.
type Invitation struct {
	members.Invite
	Code string `json:"code"`
	// QR is the code as a QR code, line by line, with # for dark.
	QR []string `json:"qr"`
	// Addrs are where the new device will look for this node.
	Addrs []string `json:"addrs"`
}

// Invite makes an invitation for one device. addrs are where it can reach this
// node; without any that is the address the node advertises.
func (n *Node) Invite(role string, life time.Duration, addrs []string) (Invitation, error) {
	if len(addrs) == 0 {
		host, port, err := net.SplitHostPort(n.cfg.AdvertiseAddr)
		if err != nil {
			return Invitation{}, err
		}
		if unspecifiedHost(host) {
			if host = LocalIPv4(); host == "" {
				return Invitation{}, fmt.Errorf("%w: nobody can reach this node at %s; name an address where they can", members.ErrInvites, n.cfg.AdvertiseAddr)
			}
		}
		addrs = []string{net.JoinHostPort(host, port)}
	}
	for _, a := range addrs {
		if host, _, err := net.SplitHostPort(a); err != nil || unspecifiedHost(host) || !model.ValidPeerAddr(a) {
			return Invitation{}, fmt.Errorf("%w: %q is not an address like 192.168.1.5:3137", members.ErrInvites, a)
		}
	}
	if !n.tr.StreamsAvailable() {
		return Invitation{}, fmt.Errorf("%w: this node cannot be asked, as it has no TCP port", members.ErrInvites)
	}
	v := pb.Invitation{
		Cluster: n.cfg.Cluster, Admin: n.Members.Identity().Member(), Addrs: addrs, Secret: make([]byte, pb.InviteSecretLen),
	}
	if _, err := rand.Read(v.Secret); err != nil {
		return Invitation{}, err
	}
	if _, err := v.Code(); err != nil {
		return Invitation{}, fmt.Errorf("%w: %w", members.ErrInvites, err)
	}
	i, err := n.Members.Invite(role, life, v.Secret)
	if err != nil {
		return Invitation{}, err
	}
	out := Invitation{Invite: i, Addrs: addrs}
	v.Expires = i.Expires
	if out.Code, err = v.Code(); err != nil {
		return Invitation{}, err
	}
	if code, err := qr.Encode(out.Code); err == nil {
		out.QR = code.Rows()
	}
	n.logActivity("made invitation %s for a %s, good until %s", i.ID, i.Role, time.Unix(i.Expires, 0).Format("2006-01-02 15:04"))
	n.ev.PeersChanged()
	return out, nil
}

// CancelInvite takes an invitation back.
func (n *Node) CancelInvite(id string) error {
	if err := n.Members.CancelInvite(id); err != nil {
		return err
	}
	n.logActivity("cancelled invitation %s", id)
	n.ev.PeersChanged()
	return nil
}

// serveInvitation answers a frame that is sealed for an invitation, and reports
// whether it was one.
func (n *Node) serveInvitation(conn net.Conn, frame []byte) bool {
	before := n.Members.SelfRole()
	answer, mine, joined, err := n.Members.AnswerInvitation(frame, n.sharedSeeds(),
		append(n.Model.GossipPeers(n.cfg.EvictThreshold), n.cfg.AdvertiseAddr))
	if !mine {
		return false
	}
	if err != nil {
		n.reject("", pb.Frame{}, err)
		return true
	}
	if err := transport.WriteFrameTo(conn, streamTimeout, answer); err != nil {
		n.Metrics.StreamErrors.Add(1)
		log.Debugf("answer an invitation: %s", err)
	}
	if joined != nil {
		n.logActivity("%s joined with an invitation: member %s, %s", preview(joined.Nick), joined.Member, joined.Role)
		n.membersChanged(before)
	}
	return true
}

// sharedSeeds are this node's seeds as another machine can use them.
func (n *Node) sharedSeeds() []string {
	own, _, _ := net.SplitHostPort(n.cfg.AdvertiseAddr)
	if unspecifiedHost(own) {
		own = LocalIPv4()
	}
	var out []string
	for _, s := range n.cfg.BootstrapAddrs {
		host, port, err := net.SplitHostPort(s)
		if err != nil {
			continue
		}
		if ip := net.ParseIP(host); unspecifiedHost(host) || host == "localhost" || ip != nil && ip.IsLoopback() {
			host = own
		}
		if host != "" {
			out = append(out, net.JoinHostPort(host, port))
		}
	}
	return out
}

// useKeys has the codec go by the keys as they stand.
func (n *Node) useKeys() {
	n.keyMu.Lock()
	defer n.keyMu.Unlock()
	k := n.Members.Keys()
	if !n.Members.Managed() {
		k.Older = nil // without proof of who sent it, a replaced key says nothing
	}
	n.codec.SetKeys(n.cfg.Cluster, k.Current, k.Older, n.cfg.AcceptPSKs)
	if k.Seq > 0 {
		n.key.Store(&pb.KeyState{Seq: k.Seq, ID: n.codec.KeyFingerprint()})
	} else {
		n.key.Store(nil)
	}
}

// keyState names this node's key for the others, once it was changed.
func (n *Node) keyState() *pb.KeyState { return n.key.Load() }

// ChangeKey makes a new pre-shared key. Members that are here have it within
// seconds, others when they come back, and nobody else gets it. Nothing is
// interrupted: a member is talked to with the old one until it has the new.
func (n *Node) ChangeKey() (KeyStatus, error) {
	if _, err := n.Members.ChangeKey(); err != nil {
		return KeyStatus{}, err
	}
	n.logActivity("changed the pre-shared key; members get the new one by themselves")
	n.keyChanged()
	return n.KeyStatus(), nil
}

func (n *Node) keyChanged() {
	n.useKeys()
	n.helloAllPeers()
	n.registerWithBootstrap()
	n.ev.PeersChanged()
}

// compareKeys looks at which key a peer says it has, and gives it the newer ones or
// asks for them. session is the temporary key from the same greeting: a member that
// was only just heard at an address must not be answered with one from before.
func (n *Node) compareKeys(addr, member string, theirs *pb.KeyState, session string) {
	at := model.NormalizeAddr(addr)
	var t, o pb.KeyState
	if theirs != nil {
		t = *theirs
	}
	n.codec.SaysKey(at, t.ID)
	if ours := n.keyState(); ours != nil {
		o = *ours
	}
	if t == o {
		return
	}
	role := n.Members.Role(member)
	if t.Seq > o.Seq || role == "" || role == pb.RoleRemoved {
		return
	}
	m := n.codec.Message(pb.KindKeys, pb.Keys{From: n.cfg.AdvertiseAddr, Records: n.Members.KeyRecords()})
	pkt, err := m.ForSession(at, session)
	if err != nil || pkt == nil {
		log.Debugf("no key for %s: %v", addr, err)
		return
	}
	n.sendRaw(addr, pb.KindKeys, pkt)
}

func (n *Node) handleKeys(body []byte) {
	var k pb.Keys
	if !n.unmarshal(body, &k) {
		return
	}
	changed, err := n.Members.MergeKeys(k.Records)
	if err != nil {
		n.logActivity("the new pre-shared key could not be saved: %s", err)
	}
	if changed {
		n.logActivity("an administrator changed the pre-shared key; this node has the new one")
		// Making a key out of it is slow on purpose, and packets wait for this loop.
		// Until it is done the old one goes on.
		n.loop(n.keyChanged)
	}
}

// handleRendezvous is a rendezvous that checks members saying who it is.
func (n *Node) handleRendezvous(src string, f pb.Frame) {
	var r pb.Rendezvous
	if !n.unmarshal(f.Body, &r) || !n.Members.Managed() || f.Member == "" {
		return
	}
	n.noteRendezvous(src)
	addr := src
	if slices.Contains(n.cfg.BootstrapAddrs, r.Seed) {
		addr = r.Seed
	}
	at := model.NormalizeAddr(addr)
	n.codec.Heard(at, f)
	n.Members.At(at, f.Member)
	role := n.Members.Role(f.Member)
	if role == "" && !n.codec.Replaced(f.Key) &&
		n.Members.Wait(members.Waiting{Member: f.Member, Nick: "rendezvous", Addr: addr, Rendezvous: true}) {
		n.logActivity("the rendezvous %s asks to join: member %s", addr, f.Member)
		n.ev.PeersChanged()
	}
	if m := n.Members.Offer(at, pb.Hello{Members: r.Members, Rules: n.Members.RuleHash()}); m != nil {
		m.From, m.Rules, m.Private = n.cfg.AdvertiseAddr, nil, nil
		n.send(addr, pb.KindMembers, *m)
	}
	n.compareKeys(addr, f.Member, r.Key, r.Session)
}

// KeyStatus says how far a change of the pre-shared key has come.
type KeyStatus struct {
	// ID is the fingerprint of the key, Seq how often it was changed and At when it
	// was the last time.
	ID  string `json:"id"`
	Seq uint64 `json:"seq"`
	At  int64  `json:"at,omitempty"`
	// Behind are those that are here and do not have it.
	Behind []KeyBehind `json:"behind"`
	// Away are the names of members that are not here. They get it when they return.
	Away []string `json:"away"`
}

// KeyBehind is a node or rendezvous that does not have the newest key.
type KeyBehind struct {
	Addr       string `json:"addr"`
	Nick       string `json:"nick,omitempty"`
	Rendezvous bool   `json:"rendezvous,omitempty"`
	// Old means that its version does not know how to take a new key.
	Old bool `json:"old,omitempty"`
}

func (n *Node) KeyStatus() KeyStatus {
	k := n.Members.Keys()
	out := KeyStatus{ID: n.codec.KeyFingerprint(), Seq: k.Seq, At: k.At, Behind: []KeyBehind{}, Away: []string{}}
	if k.Seq == 0 {
		return out
	}
	here := map[string]bool{n.Members.Identity().Member(): true}
	for _, addr := range n.Model.GetNodes() {
		at := model.NormalizeAddr(addr)
		here[n.Members.MemberAt(at)] = true
		if has := n.codec.KeyOf(at); has == "" || has == out.ID {
			continue
		}
		known, can := n.peerCan(addr, pb.CapKeys)
		out.Behind = append(out.Behind, KeyBehind{Addr: addr, Nick: n.Model.NickOf(addr), Old: known && !can})
	}
	unnamed := false // a rendezvous that has not said which member it is
	for _, s := range n.cfg.BootstrapAddrs {
		at := model.NormalizeAddr(s)
		who := n.Members.MemberAt(at)
		here[who], unnamed = true, unnamed || who == ""
		if s != "" && n.codec.KeyOf(at) != out.ID {
			out.Behind = append(out.Behind, KeyBehind{Addr: s, Rendezvous: true})
		}
	}
	slices.SortFunc(out.Behind, func(a, b KeyBehind) int { return strings.Compare(a.Addr, b.Addr) })
	for _, m := range n.Members.Overview().Members {
		if m.Role != pb.RoleRemoved && !here[m.Member] && !(unnamed && m.Role == pb.RoleRendezvous) {
			out.Away = append(out.Away, nameOf(m))
		}
	}
	return out
}

// String says it for a person, each line on its own.
func (k KeyStatus) String() string {
	var b strings.Builder
	if k.Seq == 0 {
		fmt.Fprintf(&b, "key %s: it was never changed here\n", k.ID)
		return b.String()
	}
	fmt.Fprintf(&b, "key %s: change %d, made %s\n", k.ID, k.Seq, time.Unix(k.At, 0).Format("2006-01-02 15:04"))
	for _, x := range k.Behind {
		fmt.Fprintf(&b, "%s: %s\n", x.name(), x.why())
	}
	if len(k.Away) > 0 {
		fmt.Fprintf(&b, "not here, and given the key when they return: %s\n", strings.Join(k.Away, ", "))
	}
	if len(k.Behind)+len(k.Away) == 0 {
		b.WriteString("every member has it\n")
	}
	return b.String()
}

func (x KeyBehind) name() string {
	switch {
	case x.Rendezvous:
		return "rendezvous " + x.Addr
	case x.Nick != "":
		return fmt.Sprintf("%s (%s)", x.Nick, x.Addr)
	}
	return x.Addr
}

func (x KeyBehind) why() string {
	switch {
	case x.Rendezvous:
		return "it has not said that it has this key. It only gets it if it checks members (-admin) and was approved"
	case x.Old:
		return "its version cannot take a new key, so it is talked to with the old one. Upgrade it"
	}
	return "it does not have this key yet"
}

func nameOf(m members.Member) string {
	if m.Nick != "" {
		return m.Nick
	}
	return m.Member[:8]
}

// RemoveMember shuts a member out, and with changeKey also makes the pre-shared key
// it has worthless.
func (n *Node) RemoveMember(member string, changeKey bool) (pb.MemberRecord, error) {
	r, err := n.SetMember(member, pb.RoleRemoved)
	if err == nil && changeKey {
		if _, err = n.ChangeKey(); err != nil {
			err = fmt.Errorf("%s was removed, but the key was not changed: %w", r.Member, err)
		}
	}
	return r, err
}
