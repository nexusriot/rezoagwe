package members

import (
	"cmp"
	"errors"
	"fmt"
	"slices"
	"time"

	pb "github.com/nexusriot/rezoagwe/pkg/proto"
)

// An invitation (pb.Invitation) is kept by the administrator's node that made it and
// by no other. So that node has to be there when it is used, and it is the one that
// sees to it that this happens once.

const (
	// DefaultInvite is how long an invitation is good for, and MaxInvite the most.
	DefaultInvite = 24 * time.Hour
	MaxInvite     = 30 * 24 * time.Hour
	// inviteMemory is how long one that was used or expired stays listed.
	inviteMemory = 7 * 24 * time.Hour
	maxInvites   = 256
)

// ErrInvites refuses an invitation that cannot be made or found.
var ErrInvites = errors.New("invitation")

// Invite is an invitation as it is listed: without what is secret about it.
type Invite struct {
	ID   string `json:"id"`
	Role string `json:"role"`
	// Made, Expires and Used are unix times. Used is 0 while it was not.
	Made    int64 `json:"made"`
	Expires int64 `json:"expires"`
	Used    int64 `json:"used,omitempty"`
	// Member and Nick are who used it.
	Member string `json:"member,omitempty"`
	Nick   string `json:"nick,omitempty"`
}

type invite struct {
	Invite
	Key []byte `json:"key"`
}

// Open reports whether the invitation can still be used.
func (i Invite) Open(now time.Time) bool { return i.Used == 0 && now.Unix() < i.Expires }

func (l *List) pruneInvites() {
	cutoff := l.now().Add(-inviteMemory).Unix()
	l.invites = slices.DeleteFunc(slices.Clone(l.invites), func(i invite) bool {
		return cmp.Or(i.Used, i.Expires) < cutoff
	})
}

func (l *List) listInvites() []Invite {
	l.pruneInvites()
	out := []Invite{}
	for _, i := range l.invites {
		out = append(out, i.Invite)
	}
	slices.Reverse(out)
	return out
}

// keepInvites saves the list with other invitations, or leaves it as it was.
func (l *List) keepInvites(now []invite) error {
	before, unsaved := l.invites, l.saveErr
	l.invites = now
	if err := l.save(); err != nil {
		l.invites, l.saveErr = before, unsaved
		return err
	}
	return nil
}

// Invite makes an invitation for one device, as this node's administrator, and
// returns the secret that belongs into its code.
func (l *List) Invite(role string, life time.Duration, secret []byte) (Invite, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if !l.admins[l.self.Member()] {
		return Invite{}, ErrNotAdmin
	}
	role = cmp.Or(role, pb.RoleWriter)
	if role != pb.RoleWriter && role != pb.RoleReader && role != pb.RoleRendezvous {
		return Invite{}, fmt.Errorf("%w: it is for a %s, a %s or a %s", ErrInvites, pb.RoleWriter, pb.RoleReader, pb.RoleRendezvous)
	}
	life = cmp.Or(life, DefaultInvite)
	if life < time.Second || life > MaxInvite {
		return Invite{}, fmt.Errorf("%w: it is good for at most %d days", ErrInvites, MaxInvite/(24*time.Hour))
	}
	l.pruneInvites()
	if len(l.invites) >= maxInvites {
		return Invite{}, fmt.Errorf("%w: there are %d already; cancel some", ErrInvites, maxInvites)
	}
	key := pb.InviteKey(secret, l.cfg.Cluster)
	id := pb.KeyID(key)
	if slices.ContainsFunc(l.invites, func(i invite) bool { return i.ID == id }) {
		return Invite{}, fmt.Errorf("%w: try again", ErrInvites) // 32 bits, by chance
	}
	now := l.now()
	i := invite{Invite{ID: id, Role: role, Made: now.Unix(), Expires: now.Add(life).Unix()}, key}
	if err := l.keepInvites(append(slices.Clone(l.invites), i)); err != nil {
		return Invite{}, err
	}
	return i.Invite, nil
}

// CancelInvite takes an invitation back.
func (l *List) CancelInvite(id string) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	rest := slices.DeleteFunc(slices.Clone(l.invites), func(i invite) bool { return i.ID == id })
	if len(rest) == len(l.invites) {
		return fmt.Errorf("%w: %w: there is none called %q", ErrInvites, ErrUnknown, id)
	}
	return l.keepInvites(rest)
}

// InviteKey is what the frames of an invitation are sealed with, or nil.
func (l *List) InviteKey(id string) []byte {
	if id == "" {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, i := range l.invites {
		if i.ID == id {
			return i.Key
		}
	}
	return nil
}

// Redeem lets in the member who proved that it has an invitation. Asking again, as
// after an answer that got lost, gives the same; anybody else is refused.
func (l *List) Redeem(id, member string, j pb.Join) (pb.MemberRecord, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	at := slices.IndexFunc(l.invites, func(i invite) bool { return i.ID == id })
	if at < 0 || !l.admins[l.self.Member()] || member == "" {
		return pb.MemberRecord{}, fmt.Errorf("%w: it was cancelled", ErrInvites)
	}
	i := l.invites[at]
	now := l.now().Unix()
	old, known := l.record(member)
	switch {
	case i.Used != 0 && i.Member != member:
		return pb.MemberRecord{}, fmt.Errorf("%w: it was used already, by another device", ErrInvites)
	case now >= i.Expires:
		return pb.MemberRecord{}, fmt.Errorf("%w: it has expired", ErrInvites)
	case i.Used != 0 && known && old.Role != pb.RoleRemoved:
		return old, nil
	case i.Used != 0:
		return pb.MemberRecord{}, fmt.Errorf("%w: it was used already", ErrInvites)
	case known && old.Role == pb.RoleRemoved && old.At > i.Made:
		// One they still had must not undo that.
		return pb.MemberRecord{}, fmt.Errorf("%w: this device was removed after it was made", ErrInvites)
	case (i.Role == pb.RoleRendezvous) != j.Rendezvous:
		return pb.MemberRecord{}, fmt.Errorf("%w: it is for a %s", ErrInvites, i.Role)
	case l.admins[member]:
		return pb.MemberRecord{}, fmt.Errorf("%w: this device is an administrator", ErrInvites)
	}
	if owner := l.owner(j.Node); j.Node != "" && owner != "" && owner != member {
		return pb.MemberRecord{}, fmt.Errorf("%w: another member uses this device's node id", ErrInvites)
	}
	before, had := l.records[member]
	r := l.decide(member, i.Role, j.Nick, j.Node)
	used := slices.Clone(l.invites)
	used[at].Used, used[at].Member, used[at].Nick = now, member, j.Nick
	if err := l.keepInvites(used); err != nil {
		if delete(l.records, member); had {
			l.records[member] = before
		}
		l.index()
		return pb.MemberRecord{}, err
	}
	delete(l.waiting, member)
	return r, nil
}
