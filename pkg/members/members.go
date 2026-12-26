// Package members knows who belongs to a cluster: this node's own key, what the
// administrators decided about the others, and which node ids and addresses go
// with which member.
//
// Without administrators (Config.Admins) it checks nobody, and everybody who has
// the pre-shared key belongs.
package members

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	pb "github.com/nexusriot/rezoagwe/pkg/proto"
	"github.com/nexusriot/rezoagwe/pkg/vault"
)

const (
	// Self stands for this node's own id among the administrators.
	Self = "self"

	// addrMemory is how long an address goes with the member last heard there:
	// several heartbeats, and short enough for another to take the address over.
	addrMemory = 30 * time.Second
	// waitingMemory is how long somebody who asks to join stays listed.
	waitingMemory = 10 * time.Minute
	maxWaiting    = 128
	maxAddrs      = 4096
	// offerEvery is how often one peer is sent the same list again.
	offerEvery = 30 * time.Second
	// minPrefix is how much of a member id has to be given.
	minPrefix = 6
)

var (
	ErrNotAdmin = errors.New("this node is not an administrator of the cluster")
	// ErrNotWriter refuses a local write that every other node would refuse.
	ErrNotWriter = errors.New("this node may not write")
	ErrUnknown   = errors.New("no such member")
)

type Config struct {
	// Path is the file the key and the list are kept in; "" keeps them in memory.
	Path    string
	Vault   *vault.Vault
	Cluster string
	// Admins are the member ids whose decisions count, or Self.
	Admins []string
	// Node is this node's id, and Nick its name when it starts.
	Node, Nick string
	// PSK is the pre-shared key this node is started with (keyring.go).
	PSK string
}

type claim struct {
	member string
	at     time.Time
}

// Waiting is somebody who has the pre-shared key and was not decided about.
type Waiting struct {
	Member string `json:"member"`
	Nick   string `json:"nick,omitempty"`
	Node   string `json:"node,omitempty"`
	Addr   string `json:"addr"`
	Seen   int64  `json:"seen"`
	// Rendezvous says that it is one, and no node. Approving it makes it one.
	Rendezvous bool `json:"rendezvous,omitempty"`
}

// List is safe for concurrent use.
type List struct {
	cfg    Config
	self   *pb.Identity
	admins map[string]bool
	now    func() time.Time
	// LoadError says why an earlier file could not be used. This node then has a
	// new key, and has to be approved again.
	LoadError string

	mu      sync.Mutex
	records map[string]record
	listed  map[string]string // node id -> the member decided about with it
	hash    string            // of the records that count
	rules   map[string]rule   // by prefix
	inForce map[string]pb.WriteRule
	// ruleLens are the lengths of the prefixes in force, longest first.
	ruleLens []int
	ruleHash string
	nodes    map[string]string // node id -> the member heard using it
	addrs    map[string]claim
	waiting  map[string]Waiting
	offered  map[string]claim // address -> hash of the list it was sent
	invited  string           // an administrator, when this node names none
	saveErr  error            // why the file is not up to date; Flush tries again
	ring     keyring
	joined   *Joined
	invites  []invite
	private  privates
}

type file struct {
	Key     string            `json:"key"`
	Members []pb.MemberRecord `json:"members"`
	Rules   []pb.WriteRule    `json:"rules,omitempty"`
	Ring    *keyring          `json:"ring,omitempty"`
	Joined  *Joined           `json:"joined,omitempty"`
	Invites []invite          `json:"invites,omitempty"`
	Private []pb.PrivateRule  `json:"private,omitempty"`
	// Publics are the public keys of members, to encrypt for them.
	Publics map[string]string `json:"publics,omitempty"`
}

// record is a decision whose signature is good.
type record struct {
	pb.MemberRecord
	admin string // who made it
}

// Open loads the list, or starts one with a new key.
func Open(cfg Config) (*List, error) {
	l := &List{
		cfg: cfg, admins: map[string]bool{}, now: time.Now,
		records: map[string]record{}, nodes: map[string]string{}, addrs: map[string]claim{},
		waiting: map[string]Waiting{}, offered: map[string]claim{}, rules: map[string]rule{},
		private: newPrivates(),
	}
	save, err := l.load()
	if err != nil {
		return nil, err
	}
	if len(cfg.Admins) == 0 && l.joined != nil {
		cfg.Admins = l.joined.Admins
	}
	save = l.settle(cfg.PSK) || save
	for _, a := range cfg.Admins {
		if a == Self {
			a = l.self.Member()
		}
		id, err := pb.ParseMember(a)
		if err != nil {
			return nil, fmt.Errorf("administrator %q: %w", a, err)
		}
		l.admins[id] = true
	}
	l.index()
	l.indexRules()
	l.indexPrivate()
	if l.admins[l.self.Member()] {
		// Their own record is how administrators' node ids become known as theirs.
		if r, ok := l.record(l.self.Member()); !ok || r.Node != cfg.Node {
			l.decide(l.self.Member(), pb.RoleAdmin, cfg.Nick, cfg.Node)
			save = true
		}
	}
	if save {
		l.save() // a full disk is no reason not to run
	}
	return l, nil
}

func (l *List) load() (save bool, err error) {
	var f file
	if l.cfg.Path != "" {
		data, err := os.ReadFile(l.cfg.Path)
		if err != nil && !os.IsNotExist(err) {
			return false, err
		}
		if err == nil {
			plain, current, err := l.cfg.Vault.Open(vault.Members, data)
			if errors.Is(err, vault.ErrLocked) {
				return false, fmt.Errorf("%s: %w", l.cfg.Path, err)
			}
			if err == nil {
				err = json.Unmarshal(plain, &f)
			}
			if err == nil {
				l.self, err = pb.LoadIdentity(f.Key)
			}
			if err != nil {
				l.LoadError = err.Error()
				aside := fmt.Sprintf("%s.corrupt-%d", l.cfg.Path, l.now().UnixNano())
				if err := os.Rename(l.cfg.Path, aside); err != nil {
					return false, err
				}
			}
			save = !current
		}
	}
	if l.self == nil {
		if l.self, err = pb.NewIdentity(); err != nil {
			return false, err
		}
		return true, nil
	}
	if f.Ring != nil {
		l.ring = *f.Ring
	}
	if j := f.Joined; j != nil && j.Cluster != "" && j.Cluster != l.cfg.Cluster {
		// Everything here is signed for that one, and would be dropped.
		return false, fmt.Errorf("%s is from a node that joined the cluster %q, not %q: name that one, or use another state file", l.cfg.Path, j.Cluster, l.cfg.Cluster)
	}
	l.joined, l.invites = f.Joined, f.Invites
	for _, r := range f.Members {
		if admin := r.Admin(l.cfg.Cluster); admin != "" {
			l.records[r.Member] = record{r, admin}
		}
	}
	for _, r := range f.Rules {
		if admin := r.Admin(l.cfg.Cluster); admin != "" && r.Check() == nil {
			l.rules[r.Prefix] = rule{canonical(r), admin}
		}
	}
	for _, r := range f.Private {
		if admin := r.Admin(l.cfg.Cluster); admin != "" && r.Check() == nil {
			l.private.rules[r.Prefix] = privateRule{canonicalPrivate(r), admin}
		}
	}
	for m, p := range f.Publics {
		l.private.publics[m] = p
	}
	return save, nil
}

// save replaces the file, synced: losing the key means having to be approved
// again, and losing an administrator's means losing the administrator.
func (l *List) save() error {
	if l.cfg.Path != "" {
		l.saveErr = l.write()
	}
	return l.saveErr
}

// Flush tries a save that failed again. It reports whether that settled it.
func (l *List) Flush() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.saveErr != nil && l.save() == nil
}

func (l *List) write() error {
	f := file{Key: l.self.Secret(), Members: l.sorted(true), Rules: l.sortedRules(true), Joined: l.joined, Invites: l.invites,
		Private: l.sortedPrivate(true), Publics: l.knownPublics()}
	if l.ring.set() {
		f.Ring = &l.ring
	}
	data, err := json.Marshal(f)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(l.cfg.Path), 0o755); err != nil {
		return err
	}
	tmp, err := os.OpenFile(l.cfg.Path+".tmp", os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	_, err = tmp.Write(l.cfg.Vault.Seal(vault.Members, data))
	if err == nil {
		err = tmp.Sync()
	}
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	return os.Rename(l.cfg.Path+".tmp", l.cfg.Path)
}

// sorted lists the records that count, or all that are kept.
func (l *List) sorted(all bool) []pb.MemberRecord {
	out := []pb.MemberRecord{}
	for m, r := range l.records {
		if _, ok := l.record(m); ok || all {
			out = append(out, r.MemberRecord)
		}
	}
	slices.SortFunc(out, func(a, b pb.MemberRecord) int { return cmp.Compare(a.Member, b.Member) })
	return out
}

// record is the decision that holds about a member. One by somebody who is no
// administrator any more is kept, in case they are again, but does not hold.
func (l *List) record(member string) (pb.MemberRecord, bool) {
	r, ok := l.records[member]
	return r.MemberRecord, ok && l.admins[r.admin]
}

// index works out what is asked for on every packet. It is called after every
// change of the records.
func (l *List) index() {
	h := sha256.New()
	l.listed = map[string]string{}
	at := map[string]int64{}
	for _, r := range l.sorted(false) {
		h.Write([]byte(r.Sig + "\n"))
		// A node that lost its key keeps its node id and is approved a second time.
		if _, ok := l.listed[r.Node]; r.Node != "" && (!ok || r.At > at[r.Node]) {
			l.listed[r.Node], at[r.Node] = r.Member, r.At
		}
	}
	l.hash = hex.EncodeToString(h.Sum(nil))[:32]
}

// Identity is this node's key.
func (l *List) Identity() *pb.Identity { return l.self }

// Managed reports whether there are administrators, and so whether anybody is
// checked.
func (l *List) Managed() bool { return len(l.admins) > 0 }

func (l *List) role(member string) string {
	if l.admins[member] {
		return pb.RoleAdmin
	}
	r, ok := l.record(member)
	if !ok || r.Role == pb.RoleAdmin {
		return "" // a role only -admin gives
	}
	return r.Role
}

// Role is a member's role, or "" while nobody decided.
func (l *List) Role(member string) string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.role(member)
}

// SelfRole is this node's own.
func (l *List) SelfRole() string { return l.Role(l.self.Member()) }

func belongs(role string) bool {
	return role != "" && role != pb.RoleRemoved && role != pb.RoleRendezvous
}

func writes(role string) bool { return role == pb.RoleAdmin || role == pb.RoleWriter }

// Belongs reports whether a member is talked to.
func (l *List) Belongs(member string) bool { return belongs(l.Role(member)) }

// MayWrite reports whether what a member sends into the store is taken.
func (l *List) MayWrite(member string) bool { return writes(l.Role(member)) }

// CheckWrite says why this node may not write, or nil.
func (l *List) CheckWrite() error {
	if !l.Managed() {
		return nil
	}
	switch role := l.SelfRole(); role {
	case "":
		return fmt.Errorf("%w: it is waiting for an administrator to approve it (member %s)", ErrNotWriter, l.self.Member())
	case pb.RoleReader:
		return fmt.Errorf("%w: it is a read-only member", ErrNotWriter)
	case pb.RoleRendezvous:
		return fmt.Errorf("%w: it was approved as a rendezvous", ErrNotWriter)
	case pb.RoleRemoved:
		return fmt.Errorf("%w: an administrator removed it", ErrNotWriter)
	}
	return nil
}

// owner is the member a node id belongs to: the one it was approved with, or
// else whoever was heard using it first.
func (l *List) owner(node string) string {
	if m := l.listed[node]; m != "" {
		return m
	}
	if node == l.cfg.Node {
		return l.self.Member()
	}
	return l.nodes[node]
}

// Wrote reports whether a member can have signed a value with this node id in its
// version, or "" for one that names no author. Values outlive memberships, so
// those of somebody who was removed since still count.
func (l *List) Wrote(node, member string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if member == "" || l.role(member) == "" && member != l.self.Member() {
		return false
	}
	if r, ok := l.record(member); node == "" || ok && r.Node == node {
		return true // approved a second time, with another key, the id is on both records
	}
	owner := l.owner(node)
	return owner == "" || owner == member
}

// Claim reports whether a member may use a node id, and keeps it for them.
func (l *List) Claim(node, member string) bool {
	if node == "" {
		return true
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if owner := l.owner(node); owner != "" {
		return owner == member
	}
	if len(l.nodes) >= maxAddrs {
		clear(l.nodes)
	}
	l.nodes[node] = member
	return true
}

// At records that a member was heard at an address, and reports false when
// another one was only just heard there.
func (l *List) At(addr, member string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	if c, ok := l.addrs[addr]; ok && c.member != member && now.Sub(c.at) < addrMemory {
		return false
	}
	if len(l.addrs) >= maxAddrs {
		for a, c := range l.addrs {
			if now.Sub(c.at) >= addrMemory {
				delete(l.addrs, a)
			}
		}
		if len(l.addrs) >= maxAddrs {
			clear(l.addrs)
		}
	}
	l.addrs[addr] = claim{member, now}
	return true
}

// MemberAt is the member lately heard at an address, or "".
func (l *List) MemberAt(addr string) string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.memberAt(addr)
}

func (l *List) memberAt(addr string) string {
	if c, ok := l.addrs[addr]; ok && l.now().Sub(c.at) < addrMemory {
		return c.member
	}
	return ""
}

// Trusted reports whether what the cluster holds may be sent to an address.
func (l *List) Trusted(addr string) bool {
	if !l.Managed() {
		return true
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return belongs(l.role(l.memberAt(addr)))
}

// Wait lists somebody nobody decided about, and reports whether they are new.
func (l *List) Wait(w Waiting) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	w.Seen = l.now().Unix()
	_, known := l.waiting[w.Member]
	if !known && len(l.waiting) >= maxWaiting {
		var oldest string
		for m, o := range l.waiting {
			if oldest == "" || o.Seen < l.waiting[oldest].Seen {
				oldest = m
			}
		}
		delete(l.waiting, oldest)
	}
	l.waiting[w.Member] = w
	return !known
}

// Hash names the list as it stands, so that two nodes can tell whether they have
// the same one. It is "" when nobody is checked.
func (l *List) Hash() string {
	if !l.Managed() {
		return ""
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.hash
}

// Offer returns the list and the rules for a peer that has others, going by the
// hashes in its greeting, unless it was sent these very ones a moment ago.
func (l *List) Offer(addr string, h pb.Hello) *pb.Members {
	if !l.Managed() {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	ours := l.hash + l.ruleHash + l.private.hash
	// One that does not know rules would never have the same.
	if h.Members == l.hash && (h.Rules == l.ruleHash || !slices.Contains(h.Caps, pb.CapRules)) &&
		(h.Private == l.private.hash || !slices.Contains(h.Caps, pb.CapPrivate)) {
		return nil
	}
	now := l.now()
	if o, ok := l.offered[addr]; ok && o.member == ours && now.Sub(o.at) < offerEvery {
		return nil
	}
	if len(l.offered) >= maxAddrs {
		clear(l.offered)
	}
	l.offered[addr] = claim{ours, now}
	if m := l.memberAt(addr); m != "" && l.role(m) == pb.RoleRemoved {
		return &pb.Members{Records: l.only(m)}
	}
	return &pb.Members{Records: l.sorted(false), Rules: l.sortedRules(false), Private: l.sortedPrivate(false)}
}

// Only is what somebody who was removed is told: that, and nothing about others.
func (l *List) Only(member string) []pb.MemberRecord {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.only(member)
}

func (l *List) only(member string) []pb.MemberRecord {
	r, _ := l.record(member)
	return []pb.MemberRecord{r}
}

// Records is the list as it is passed on.
func (l *List) Records() []pb.MemberRecord {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.sorted(false)
}

// Merge takes in what a peer passed on and reports whether anything changed.
// Only what an administrator of this node signed counts.
func (l *List) Merge(in []pb.MemberRecord) (changed bool, err error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, r := range in {
		old, known := l.record(r.Member)
		if known && !r.Newer(old) {
			continue
		}
		if id, err := pb.ParseMember(r.Member); err != nil || id != r.Member || !validRole(r.Role) {
			continue
		}
		if !l.Managed() {
			// Worth knowing, but not worth believing: anybody can sign a list.
			if l.invited == "" {
				l.invited = r.Admin(l.cfg.Cluster)
			}
			continue
		}
		admin := r.Admin(l.cfg.Cluster)
		if !l.admins[admin] {
			continue
		}
		l.records[r.Member] = record{r, admin}
		delete(l.waiting, r.Member)
		changed = true
	}
	if changed {
		l.index()
		err = l.save()
	}
	return changed, err
}

func validRole(role string) bool {
	return slices.Contains([]string{pb.RoleAdmin, pb.RoleWriter, pb.RoleReader, pb.RoleRemoved, pb.RoleRendezvous}, role)
}

// Decide gives a member a role, as this node's administrator. member may be the
// start of an id that is known here.
func (l *List) Decide(member, role string) (pb.MemberRecord, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if !l.admins[l.self.Member()] {
		return pb.MemberRecord{}, ErrNotAdmin
	}
	if role == pb.RoleAdmin || !validRole(role) {
		return pb.MemberRecord{}, fmt.Errorf("a role is %s, %s, %s or %s", pb.RoleWriter, pb.RoleReader, pb.RoleRendezvous, pb.RoleRemoved)
	}
	id, err := l.find(member)
	if err != nil {
		return pb.MemberRecord{}, err
	}
	if l.admins[id] {
		return pb.MemberRecord{}, errors.New("an administrator's role is set where the nodes are started, with -admin")
	}
	old, _ := l.record(id)
	nick, node := old.Nick, old.Node
	if w, ok := l.waiting[id]; ok {
		nick, node = w.Nick, w.Node
		if w.Rendezvous && writes(role) {
			role = pb.RoleRendezvous // that is what was approved
		}
	}
	before, had := l.records[id]
	unsaved := l.saveErr
	r := l.decide(id, role, nick, node)
	if err := l.save(); err != nil {
		// Nobody was told yet, so nothing was decided.
		if delete(l.records, id); had {
			l.records[id] = before
		}
		l.index()
		l.saveErr = unsaved // the file has what there was
		return pb.MemberRecord{}, err
	}
	delete(l.waiting, id)
	return r, nil
}

func (l *List) decide(member, role, nick, node string) pb.MemberRecord {
	r := l.self.SignMember(l.cfg.Cluster, pb.MemberRecord{
		Member: member, Role: role, Nick: nick, Node: node,
		Seq: l.records[member].Seq + 1, At: l.now().Unix(),
	})
	l.records[member] = record{r, l.self.Member()}
	l.index()
	return r
}

func (l *List) find(s string) (string, error) {
	if id, err := pb.ParseMember(s); err == nil {
		return id, nil
	}
	s = strings.ToLower(strings.ReplaceAll(s, "-", ""))
	if len(s) < minPrefix {
		return "", fmt.Errorf("give at least the first %d digits of a member id", minPrefix)
	}
	found := map[string]bool{}
	for m := range l.records {
		found[m] = true
	}
	for m := range l.waiting {
		found[m] = true
	}
	match := ""
	for m := range found {
		if strings.HasPrefix(m, s) {
			if match != "" {
				return "", fmt.Errorf("more than one member id starts with %s", s)
			}
			match = m
		}
	}
	if match == "" {
		return "", fmt.Errorf("%w: %s", ErrUnknown, s)
	}
	return match, nil
}

// Member is one line of an overview.
type Member struct {
	Member string `json:"member"`
	Role   string `json:"role"`
	Nick   string `json:"nick,omitempty"`
	Node   string `json:"node,omitempty"`
	Addr   string `json:"addr,omitempty"` // where it was lately heard
	Since  int64  `json:"since,omitempty"`
}

// Overview is everything a person needs to see.
type Overview struct {
	// Managed is false when nobody is checked.
	Managed bool `json:"managed"`
	// Self is this node's member id, and Role what it may do.
	Self string `json:"self"`
	Role string `json:"role,omitempty"`
	// Admin says that this node can decide.
	Admin   bool      `json:"admin"`
	Admins  []string  `json:"admins"`
	Members []Member  `json:"members"`
	Waiting []Waiting `json:"waiting"`
	// Rules are the write rules in force.
	Rules []pb.WriteRule `json:"rules"`
	// Private are the prefixes whose values only some can read.
	Private []Private `json:"private"`
	// Invites are the invitations this node gave out, newest first.
	Invites []Invite `json:"invites"`
	// Invited is an administrator other nodes go by while this one names none.
	Invited   string `json:"invited,omitempty"`
	LoadError string `json:"load_error,omitempty"`
	// SaveError says why the key and the list are not stored as they are.
	SaveError string `json:"save_error,omitempty"`
}

// NickOf is the name a member was approved or asked to join under, or "".
func (l *List) NickOf(member string) string {
	l.mu.Lock()
	defer l.mu.Unlock()
	if r, ok := l.record(member); ok {
		return r.Nick
	}
	return l.waiting[member].Nick
}

func (l *List) Overview() Overview {
	l.mu.Lock()
	defer l.mu.Unlock()
	self := l.self.Member()
	o := Overview{
		Managed: l.Managed(), Self: self, Role: l.role(self), Admin: l.admins[self], Admins: []string{},
		Members: []Member{}, Waiting: []Waiting{}, Invited: l.invited, LoadError: l.LoadError,
		Rules:   slices.DeleteFunc(l.sortedRules(false), func(r pb.WriteRule) bool { return r.Off }),
		Invites: l.listInvites(),
		Private: l.listPrivate(),
	}
	if l.saveErr != nil {
		o.SaveError = l.saveErr.Error()
	}
	at := map[string]string{}
	for a := range l.addrs {
		if m := l.memberAt(a); m != "" {
			at[m] = a
		}
	}
	for a := range l.admins {
		o.Admins = append(o.Admins, a)
		if _, ok := l.record(a); !ok {
			o.Members = append(o.Members, Member{Member: a, Role: pb.RoleAdmin, Addr: at[a]})
		}
	}
	for _, r := range l.sorted(false) {
		role := l.role(r.Member)
		if role == "" {
			continue
		}
		o.Members = append(o.Members, Member{r.Member, role, r.Nick, r.Node, at[r.Member], r.At})
	}
	cutoff := l.now().Add(-waitingMemory).Unix()
	for m, w := range l.waiting {
		if w.Seen < cutoff {
			delete(l.waiting, m)
			continue
		}
		o.Waiting = append(o.Waiting, w)
	}
	slices.Sort(o.Admins)
	slices.SortFunc(o.Members, func(a, b Member) int { return cmp.Compare(a.Member, b.Member) })
	slices.SortFunc(o.Waiting, func(a, b Waiting) int { return cmp.Compare(a.Member, b.Member) })
	return o
}
