package members

import (
	"cmp"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	pb "github.com/nexusriot/rezoagwe/pkg/proto"
)

// Private rules say who can read the values under a prefix (pb.PrivateRule). They
// are kept, passed on and believed like write rules. Unlike those they need no
// honesty from other nodes: a member that is no reader does not have the key.

// senderLife is how long a node encrypts with the same temporary key pair.
const senderLife = time.Hour

var (
	// ErrPrivate refuses what private values cannot do.
	ErrPrivate = errors.New("not possible with private values")
	// ErrNoReader means that this node has not got the key of a prefix.
	ErrNoReader = errors.New("this node is not one of the readers")
)

type privateRule struct {
	pb.PrivateRule
	admin string // who made it
}

type sender struct {
	*pb.PrivateSender
	until time.Time
}

// privates is the part of a List about private values.
type privates struct {
	rules   map[string]privateRule // by prefix
	inForce map[string]pb.PrivateRule
	lens    []int // of the prefixes in force, longest first
	hash    string
	reader  *pb.PrivateReader
	senders map[string]sender // by public key
	// publics are the public keys of members that were heard, in base64.
	publics map[string]string
}

func newPrivates() privates {
	return privates{
		rules: map[string]privateRule{}, inForce: map[string]pb.PrivateRule{}, reader: pb.NewPrivateReader(),
		senders: map[string]sender{}, publics: map[string]string{},
	}
}

// indexPrivate works out what is asked for on every read and write.
func (l *List) indexPrivate() {
	p := &l.private
	p.inForce, p.lens, p.hash, p.reader = map[string]pb.PrivateRule{}, nil, "", pb.NewPrivateReader()
	var sigs []string
	self := l.self.BoxKey()
	for prefix, r := range p.rules {
		if !l.admins[r.admin] {
			continue
		}
		sigs = append(sigs, r.Sig)
		for _, k := range r.Keys(l.cfg.Cluster, self) {
			p.reader.Add(k)
		}
		if r.Off {
			continue
		}
		p.inForce[prefix] = r.PrivateRule
		if !slices.Contains(p.lens, len(prefix)) {
			p.lens = append(p.lens, len(prefix))
		}
	}
	slices.SortFunc(p.lens, func(a, b int) int { return b - a })
	if len(sigs) > 0 {
		slices.Sort(sigs)
		sum := sha256.Sum256([]byte(strings.Join(sigs, "\n")))
		p.hash = hex.EncodeToString(sum[:])[:32]
	}
}

func (l *List) privateFor(key string) (pb.PrivateRule, bool) {
	for _, n := range l.private.lens {
		if n <= len(key) {
			if r, ok := l.private.inForce[key[:n]]; ok {
				return r, true
			}
		}
	}
	return pb.PrivateRule{}, false
}

// PrivateFor is the rule that makes the values of a key private, if one does.
func (l *List) PrivateFor(key string) (pb.PrivateRule, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.privateFor(key)
}

func publicID(public string) string {
	raw, _ := base64.StdEncoding.DecodeString(public)
	return pb.KeyID(raw)
}

// SealValue is how a value of a key is stored: encrypted if a rule says so. What is
// encrypted already, in a backup for instance, stays that way unless this node can
// do it the way the rules want it now.
func (l *List) SealValue(key, value string) (string, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	r, ok := l.privateFor(key)
	if id := pb.PrivateKeyOf(value); id != "" {
		if ok && id == publicID(r.Public) {
			return value, nil
		}
		plain, err := l.private.reader.Open(l.cfg.Cluster, key, value)
		if err != nil {
			return value, nil
		}
		value = plain
	}
	if !ok {
		return value, nil
	}
	now := l.now()
	s, ok := l.private.senders[r.Public]
	if !ok || !now.Before(s.until) {
		made, err := pb.NewPrivateSender(r.Public)
		if err != nil {
			return "", fmt.Errorf("the value cannot be encrypted: %w", err)
		}
		if len(l.private.senders) >= pb.MaxPrivateRules {
			clear(l.private.senders)
		}
		s = sender{made, now.Add(senderLife)}
		l.private.senders[r.Public] = s
	}
	return s.Seal(l.cfg.Cluster, key, value)
}

// OpenValue reads a stored value. private says that it is encrypted, and ok is
// false when it is and this node cannot read it.
func (l *List) OpenValue(key, stored string) (value string, private, ok bool) {
	if pb.PrivateKeyOf(stored) == "" {
		return stored, false, true
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	value, err := l.private.reader.Open(l.cfg.Cluster, key, stored)
	return value, true, err == nil
}

// SealedRight reports whether a stored value is encrypted the way the rules want it
// now, or not at all if they do not.
func (l *List) SealedRight(key, stored string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	id := pb.PrivateKeyOf(stored)
	r, ok := l.privateFor(key)
	if !ok {
		return id == ""
	}
	return id == publicID(r.Public)
}

// CheckTyped refuses a counter, a set or a map where values are private: nodes that
// cannot read them could not merge them.
func (l *List) CheckTyped(key string) error {
	if r, ok := l.PrivateFor(key); ok {
		return fmt.Errorf("%w: keys that start with %q hold ordinary values only, no counters, sets or maps", ErrPrivate, r.Prefix)
	}
	return nil
}

// Learn keeps the public key of a member, which it takes to encrypt for them.
func (l *List) Learn(member, public string) {
	if member == "" || public == "" {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.private.publics[member] == public {
		return
	}
	if len(l.private.publics) >= maxAddrs {
		clear(l.private.publics)
	}
	l.private.publics[member] = public
	if belongs(l.role(member)) && l.admins[l.self.Member()] {
		l.save() // it may be away when it is needed
	}
}

func (l *List) publicOf(member string) string {
	if member == l.self.Member() {
		return base64.StdEncoding.EncodeToString(l.self.Public())
	}
	return l.private.publics[member]
}

// knownPublics are the keys to store: those of members.
func (l *List) knownPublics() map[string]string {
	out := map[string]string{}
	for m, p := range l.private.publics {
		if belongs(l.role(m)) {
			out[m] = p
		}
	}
	return out
}

// PrivateHash names the private rules as they stand, and is "" when there never was
// one.
func (l *List) PrivateHash() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.private.hash
}

// PrivateRules are the rules as they are passed on, those that are off included.
func (l *List) PrivateRules() []pb.PrivateRule {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.sortedPrivate(false)
}

func (l *List) sortedPrivate(all bool) []pb.PrivateRule {
	var out []pb.PrivateRule
	for _, r := range l.private.rules {
		if all || l.admins[r.admin] {
			out = append(out, r.PrivateRule)
		}
	}
	slices.SortFunc(out, func(a, b pb.PrivateRule) int { return strings.Compare(a.Prefix, b.Prefix) })
	return out
}

func canonicalPrivate(r pb.PrivateRule) pb.PrivateRule {
	if r.Readers == nil {
		r.Readers = []string{}
	}
	if r.Boxes == nil {
		r.Boxes = []pb.PrivateBox{}
	}
	return r
}

// MergePrivate takes in what a peer passed on and reports whether anything changed.
//
// Two administrators can change one prefix at the same time, and then the rule of
// one of them loses. Values were encrypted with its key for a moment. So that node
// puts the key into the rule that won.
func (l *List) MergePrivate(in []pb.PrivateRule) (changed bool, err error) {
	if !l.Managed() || len(in) == 0 {
		return false, nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	var lost []privateRule
	for _, r := range in {
		old, known := l.private.rules[r.Prefix]
		counts := known && l.admins[old.admin]
		if counts && !r.Newer(old.PrivateRule) || !known && len(l.private.rules) >= pb.MaxPrivateRules || r.Check() != nil {
			continue
		}
		admin := r.Admin(l.cfg.Cluster)
		if !l.admins[admin] {
			continue
		}
		l.private.rules[r.Prefix] = privateRule{canonicalPrivate(r), admin}
		changed = true
		if counts && old.admin == l.self.Member() {
			lost = append(lost, old)
		}
	}
	if !changed {
		return false, nil
	}
	for _, old := range lost {
		l.keepLost(old)
	}
	l.indexPrivate()
	return true, l.save()
}

func (l *List) keepLost(old privateRule) {
	self := l.self.BoxKey()
	now := l.private.rules[old.Prefix]
	have, mine := now.Keys(l.cfg.Cluster, self), old.Keys(l.cfg.Cluster, self)
	if len(have) == 0 || len(mine) == 0 ||
		slices.ContainsFunc(have, func(k *pb.BoxKey) bool { return k.ID() == mine[0].ID() }) {
		return
	}
	readers := map[string]string{}
	for _, b := range now.Boxes {
		if readers[b.Member] = l.publicOf(b.Member); readers[b.Member] == "" {
			return // the next change of the rule will have to do
		}
	}
	keys := append([]*pb.BoxKey{have[0], mine[0]}, have[1:]...)
	r := now.PrivateRule
	r.Seq, r.At = r.Seq+1, l.now().Unix()
	if r.Fill(l.cfg.Cluster, keys, readers) == nil {
		l.private.rules[r.Prefix] = privateRule{l.self.SignPrivate(l.cfg.Cluster, r), l.self.Member()}
	}
}

// SetReaders decides who can read the values under a prefix, as this node's
// administrator. Readers are member ids or the starts of known ones; administrators
// read too. off ends it.
//
// Somebody who is no reader any more keeps the key they have, so there is a new one
// for what is written from then on.
func (l *List) SetReaders(prefix string, readers []string, off bool) (pb.PrivateRule, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if !l.admins[l.self.Member()] {
		return pb.PrivateRule{}, ErrNotAdmin
	}
	r := pb.PrivateRule{Prefix: prefix, Readers: []string{}, Off: off}
	for _, w := range readers {
		id, err := l.find(w)
		if err != nil {
			return r, err
		}
		if l.admins[id] {
			continue
		}
		if !belongs(l.role(id)) {
			return r, fmt.Errorf("%w: %s is no member that could read", ErrPrivate, id)
		}
		r.Readers = append(r.Readers, id)
	}
	slices.Sort(r.Readers)
	r.Readers = slices.Compact(r.Readers)
	return l.setReaders(r)
}

func (l *List) setReaders(r pb.PrivateRule) (pb.PrivateRule, error) {
	before, had := l.private.rules[r.Prefix]
	counts := had && l.admins[before.admin]
	if r.Off && !counts {
		return r, fmt.Errorf("%w: there is no rule for %q", ErrPrivate, r.Prefix)
	}
	if r.Off && before.Off {
		return before.PrivateRule, nil // the caller decrypts what came in since
	}
	if !had && len(l.private.rules) >= pb.MaxPrivateRules {
		return r, fmt.Errorf("%w: a cluster can have %d private prefixes", ErrPrivate, pb.MaxPrivateRules)
	}
	publics := map[string]string{}
	for _, m := range r.Readers {
		if publics[m] = l.publicOf(m); publics[m] == "" {
			return r, fmt.Errorf("%w: %s was not heard by this node yet, so it has no key to encrypt for; try again when it is connected", ErrPrivate, l.named(m))
		}
	}
	for a := range l.admins {
		if p := l.publicOf(a); p != "" {
			publics[a] = p
		}
	}
	var keys []*pb.BoxKey
	if counts {
		if keys = before.Keys(l.cfg.Cluster, l.self.BoxKey()); len(keys) == 0 {
			return r, fmt.Errorf("%w for %q: another administrator, who is, has to change it", ErrNoReader, r.Prefix)
		}
	}
	if r.Off {
		for _, b := range before.Boxes { // whoever could read what is left still can
			if p := l.publicOf(b.Member); p != "" {
				publics[b.Member] = p
			}
		}
	}
	fresh := len(keys) == 0
	for _, b := range before.Boxes {
		fresh = fresh || counts && publics[b.Member] == ""
	}
	if fresh {
		k, err := pb.NewBoxKey()
		if err != nil {
			return r, err
		}
		keys = append([]*pb.BoxKey{k}, keys...)
	}
	if err := r.Fill(l.cfg.Cluster, keys, publics); err != nil {
		return r, err
	}
	if err := r.Check(); err != nil {
		return r, fmt.Errorf("%w: %s", ErrPrivate, err)
	}
	r.Seq, r.At = before.Seq+1, l.now().Unix()
	r = l.self.SignPrivate(l.cfg.Cluster, r)
	unsaved := l.saveErr
	l.private.rules[r.Prefix] = privateRule{r, l.self.Member()}
	l.indexPrivate()
	if err := l.save(); err != nil {
		// Nobody was told yet, so nothing was decided.
		if delete(l.private.rules, r.Prefix); had {
			l.private.rules[r.Prefix] = before
		}
		l.indexPrivate()
		l.saveErr = unsaved
		return r, err
	}
	return r, nil
}

// ReadersWithout takes somebody who was removed out of every rule, and returns the
// prefixes that changed.
func (l *List) ReadersWithout(member string) (prefixes []string, err error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, old := range l.sortedPrivate(false) {
		if old.Off || !slices.Contains(old.Readers, member) {
			continue
		}
		left := slices.DeleteFunc(slices.Clone(old.Readers), func(m string) bool { return m == member })
		if _, e := l.setReaders(pb.PrivateRule{Prefix: old.Prefix, Readers: left}); e != nil {
			err = cmp.Or(err, e)
			continue
		}
		prefixes = append(prefixes, old.Prefix)
	}
	return prefixes, err
}

func (l *List) named(member string) string {
	nick := l.waiting[member].Nick
	if r, ok := l.record(member); ok {
		nick = r.Nick
	}
	if nick == "" {
		return member[:8]
	}
	return fmt.Sprintf("%q (%s)", nick, member[:8])
}

// ReadersOf names those a rule lets read.
func (l *List) ReadersOf(r pb.PrivateRule) string {
	l.mu.Lock()
	defer l.mu.Unlock()
	const most = 4
	names := []string{}
	for i, m := range r.Readers {
		if i == most {
			names = append(names, fmt.Sprintf("%d more", len(r.Readers)-most))
			break
		}
		names = append(names, l.named(m))
	}
	if len(names) == 0 {
		return "administrators"
	}
	return strings.Join(names, ", ") + " and administrators"
}

// Private is a prefix whose values are private, for people.
type Private struct {
	Prefix  string   `json:"prefix"`
	Readers []string `json:"readers"`
	// Readable says that this node is one of them.
	Readable bool `json:"readable"`
	// Without are administrators that have not got the key: this node had not heard
	// them when the rule was made.
	Without []string `json:"without,omitempty"`
	At      int64    `json:"at"`
}

func (l *List) listPrivate() []Private {
	out := []Private{}
	for _, r := range l.sortedPrivate(false) {
		if r.Off {
			continue
		}
		p := Private{Prefix: r.Prefix, Readers: r.Readers, Readable: r.Reads(l.self.Member()), At: r.At}
		for a := range l.admins {
			if !r.Reads(a) {
				p.Without = append(p.Without, a)
			}
		}
		slices.Sort(p.Without)
		out = append(out, p)
	}
	return out
}

// ParseReaders reads who can read a prefix as a person says it: member ids, or one
// word: "admins" alone, or "off".
func ParseReaders(words []string) (readers []string, off bool, err error) {
	if len(words) == 1 {
		switch strings.ToLower(words[0]) {
		case "admins":
			return []string{}, false, nil
		case "off":
			return nil, true, nil
		}
	}
	if len(words) == 0 {
		return nil, false, fmt.Errorf("%w: name members, or say: admins or off", ErrPrivate)
	}
	return words, false, nil
}
