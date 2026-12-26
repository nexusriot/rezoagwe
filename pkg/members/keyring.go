package members

import (
	"cmp"
	"encoding/json"
	"os"
	"slices"

	pb "github.com/nexusriot/rezoagwe/pkg/proto"
	"github.com/nexusriot/rezoagwe/pkg/vault"
)

// The pre-shared key a node is started with is only the first one: an administrator
// can change it while the cluster runs (pb.KeyRecord), and a node that joined with
// an invitation was started with none. What holds since is kept here, beside this
// node's own key.

// keyring is what is stored. It is empty as long as the key the node is started with
// is the only one there was.
type keyring struct {
	// First is the key from before any change.
	First string `json:"first,omitempty"`
	// Bare means that there was none: First is the empty key, which the name of the
	// cluster stands in for.
	Bare bool `json:"bare,omitempty"`
	// Changes are the keys that came after it, newest first.
	Changes []pb.KeyRecord `json:"changes,omitempty"`
	// Given is the key the node was started with when this was written. As long as
	// it is still started with that one, or with none, what is here holds.
	Given string `json:"given,omitempty"`
}

func (k keyring) set() bool { return k.First != "" || k.Bare || len(k.Changes) > 0 }

func (k keyring) keys() []string {
	var out []string
	for _, r := range k.Changes {
		out = append(out, r.Key)
	}
	if k.First != "" || k.Bare {
		out = append(out, k.First)
	}
	return out
}

// Joined is how the node was set up by an invitation. It stands in for what the
// node is not told when it is started.
type Joined struct {
	// Cluster is the one it joined, so that a start that names another is noticed.
	Cluster string   `json:"cluster,omitempty"`
	Admins  []string `json:"admins"`
	Seeds   []string `json:"seeds,omitempty"`
	// Invite is the id of the invitation.
	Invite string `json:"invite"`
	// Contacts are nodes that were there last, for one that has no rendezvous.
	Contacts []string `json:"contacts,omitempty"`
}

const maxContacts = 8

// Contacts are where to look for the cluster when no rendezvous knows.
func (l *List) Contacts() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.joined == nil {
		return nil
	}
	return slices.Clone(l.joined.Contacts)
}

// KeepContacts remembers them, for a node that joined with an invitation.
func (l *List) KeepContacts(addrs []string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	addrs = addrs[:min(len(addrs), maxContacts)]
	if l.joined == nil || len(addrs) == 0 || slices.Equal(addrs, l.joined.Contacts) {
		return
	}
	j := *l.joined
	j.Contacts = slices.Clone(addrs)
	l.joined = &j
	l.save()
}

// Keys are the pre-shared keys as they stand.
type Keys struct {
	Current string
	// Older are the ones it replaced, newest first.
	Older []string
	// Seq counts the changes, and At is when the last one was made.
	Seq uint64
	At  int64
}

func (k keyring) state(given string) Keys {
	keys := k.keys()
	if len(keys) == 0 {
		return Keys{Current: given}
	}
	out := Keys{Current: keys[0], Older: keys[1:]}
	if len(k.Changes) > 0 {
		out.Seq, out.At = k.Changes[0].Seq, k.Changes[0].At
	}
	return out
}

// settle compares the stored keys with the one the node is started with. One that is
// neither the same as before nor known here was changed by hand, and holds.
func (l *List) settle(given string) (save bool) {
	if !l.ring.set() || given == "" || given == l.ring.Given {
		return false
	}
	if !slices.Contains(l.ring.keys(), given) {
		l.ring = keyring{}
		return true
	}
	l.ring.Given = given
	return true
}

// Keys are the pre-shared keys to use.
func (l *List) Keys() Keys {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.ring.state(l.cfg.PSK)
}

// KeyRecords are the changes of the key, for a member that does not have them.
func (l *List) KeyRecords() []pb.KeyRecord {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Clone(l.ring.Changes)
}

// MergeKeys takes in what a member handed over and reports whether anything changed.
func (l *List) MergeKeys(in []pb.KeyRecord) (changed bool, err error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	before := l.ring
	if !l.mergeKeys(in) {
		return false, nil
	}
	if err := l.save(); err != nil {
		// It is used all the same: the others are about to. A restart begins with
		// the old one and is given this one again.
		return true, err
	}
	return !slices.Equal(before.Changes, l.ring.Changes), nil
}

func (l *List) mergeKeys(in []pb.KeyRecord) bool {
	changes := slices.Clone(l.ring.Changes)
	for _, r := range in {
		if r.Key == "" || !l.admins[r.Admin(l.cfg.Cluster)] || slices.Contains(changes, r) {
			continue
		}
		if len(changes) >= pb.MaxOlderKeys && !r.Newer(changes[len(changes)-1]) {
			continue
		}
		changes = append(changes, r)
	}
	return l.setChanges(changes)
}

func (l *List) setChanges(changes []pb.KeyRecord) bool {
	slices.SortFunc(changes, func(a, b pb.KeyRecord) int {
		return cmp.Or(cmp.Compare(b.Seq, a.Seq), cmp.Compare(b.Sig, a.Sig))
	})
	ring := l.ring
	if !ring.set() {
		ring = keyring{First: l.cfg.PSK, Bare: l.cfg.PSK == "", Given: l.cfg.PSK}
	}
	if len(changes) > pb.MaxOlderKeys {
		changes, ring.First, ring.Bare = changes[:pb.MaxOlderKeys+1], "", false
	}
	if slices.Equal(changes, l.ring.Changes) {
		return false
	}
	ring.Changes = changes
	l.ring = ring
	return true
}

// ChangeKey makes a new pre-shared key, as this node's administrator.
func (l *List) ChangeKey() (Keys, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if !l.admins[l.self.Member()] {
		return Keys{}, ErrNotAdmin
	}
	psk, err := pb.NewPSK()
	if err != nil {
		return Keys{}, err
	}
	before, unsaved := l.ring, l.saveErr
	r := l.self.SignKey(l.cfg.Cluster, pb.KeyRecord{
		Seq: l.ring.state("").Seq + 1, Key: psk, At: l.now().Unix(),
	})
	l.setChanges(append(slices.Clone(l.ring.Changes), r))
	if err := l.save(); err != nil {
		l.ring, l.saveErr = before, unsaved // nobody was told yet
		return Keys{}, err
	}
	return l.ring.state(l.cfg.PSK), nil
}

// Join takes over what an administrator answered an invitation with.
func (l *List) Join(admin, invite string, j pb.Joined) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	joined := &Joined{Cluster: l.cfg.Cluster, Admins: []string{admin}, Seeds: j.Seeds, Invite: invite}
	for _, a := range j.Admins {
		if id, err := pb.ParseMember(a); err == nil && !slices.Contains(joined.Admins, id) {
			joined.Admins = append(joined.Admins, id)
		}
	}
	for _, p := range j.Peers {
		if len(joined.Contacts) < maxContacts && !slices.Contains(joined.Contacts, p) {
			joined.Contacts = append(joined.Contacts, p)
		}
	}
	for _, a := range joined.Admins {
		l.admins[a] = true
	}
	l.joined, l.ring = joined, keyring{First: j.First, Bare: j.Bare, Given: l.cfg.PSK}
	l.mergeKeys(j.Keys)
	for _, r := range j.Records {
		if by := r.Admin(l.cfg.Cluster); l.admins[by] && validRole(r.Role) {
			l.records[r.Member] = record{r, by}
		}
	}
	for _, r := range j.Rules {
		if by := r.Admin(l.cfg.Cluster); l.admins[by] && r.Check() == nil {
			l.rules[r.Prefix] = rule{canonical(r), by}
		}
	}
	for _, r := range j.Private {
		if by := r.Admin(l.cfg.Cluster); l.admins[by] && r.Check() == nil {
			l.private.rules[r.Prefix] = privateRule{canonicalPrivate(r), by}
		}
	}
	l.index()
	l.indexRules()
	l.indexPrivate()
	return l.save()
}

// usedInvite reports whether this node came in with an invitation.
func (l *List) usedInvite(id string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.joined != nil && l.joined.Invite == id
}

// AdminIDs are the administrators this node goes by.
func (l *List) AdminIDs() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := []string{}
	for a := range l.admins {
		out = append(out, a)
	}
	slices.Sort(out)
	return out
}

// Saved is what a node was told while it ran before, for whoever has to know it
// before the list is opened.
type Saved struct {
	Keys   Keys
	Seeds  []string
	Joined bool
}

// Peek reads it without changing anything. A file that is not there, or cannot be
// read, says nothing; Open deals with that.
func Peek(path string, v *vault.Vault, given string) Saved {
	out := Saved{Keys: Keys{Current: given}}
	data, err := os.ReadFile(path)
	if path == "" || err != nil {
		return out
	}
	var f file
	if data, _, err = v.Open(vault.Members, data); err != nil || json.Unmarshal(data, &f) != nil {
		return out
	}
	if f.Ring != nil {
		l := List{ring: *f.Ring}
		l.settle(given)
		out.Keys = l.ring.state(given)
	}
	if f.Joined != nil {
		out.Seeds, out.Joined = f.Joined.Seeds, true
	}
	return out
}
