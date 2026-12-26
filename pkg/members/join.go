package members

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"time"

	pb "github.com/nexusriot/rezoagwe/pkg/proto"
	"github.com/nexusriot/rezoagwe/pkg/transport"
)

// UseInvitation asks the administrator's node that an invitation names to let this
// one in, and keeps what it answers. If this node has joined with it already it does
// nothing, so that it can be started with the same code again.
func (l *List) UseInvitation(v pb.Invitation, ask pb.Join, dial func(addr string) (net.Conn, error), timeout time.Duration) (err error) {
	id := pb.KeyID(pb.InviteKey(v.Secret, v.Cluster))
	if l.usedInvite(id) {
		return nil
	}
	if v.Cluster != l.cfg.Cluster {
		return fmt.Errorf("%w: it is for the cluster %q", ErrInvites, v.Cluster)
	}
	if l.now().Unix() >= v.Expires {
		return fmt.Errorf("%w: it has expired", ErrInvites)
	}
	for _, addr := range v.Addrs {
		var answer pb.Joined
		if answer, err = l.askToJoin(v, addr, ask, dial, timeout); err != nil {
			err = fmt.Errorf("%s: %w", addr, err)
			continue
		}
		if answer.Refused != "" {
			return errors.New(answer.Refused)
		}
		answer.Peers = append([]string{addr}, answer.Peers...)
		return l.Join(v.Admin, id, answer)
	}
	return err
}

func (l *List) askToJoin(v pb.Invitation, addr string, ask pb.Join, dial func(string) (net.Conn, error), timeout time.Duration) (pb.Joined, error) {
	var out pb.Joined
	codec := pb.NewCodecWith(pb.CodecOptions{
		Key: pb.InviteKey(v.Secret, v.Cluster), Cluster: v.Cluster, Identity: l.self, AlwaysSign: true,
	})
	ask.Session = codec.SessionKey()
	pkt, err := codec.Message(pb.KindJoin, ask).Proven()
	if err != nil {
		return out, err
	}
	conn, err := dial(addr)
	if err != nil {
		return out, fmt.Errorf("the administrator's node cannot be reached: %w", err)
	}
	defer conn.Close()
	if err := transport.WriteFrameTo(conn, timeout, pkt); err != nil {
		return out, err
	}
	frame, err := transport.ReadFrameFrom(conn, timeout)
	if err != nil {
		return out, errors.New("the administrator's node gave no answer: it does not know this invitation any more, or the clocks of the two devices differ by more than half a minute")
	}
	f, err := codec.Open(frame)
	if err != nil {
		return out, fmt.Errorf("the answer cannot be read: %w", err)
	}
	if f.Kind != pb.KindJoined || f.Member != v.Admin {
		return out, errors.New("the answer is not from the administrator who made the invitation")
	}
	return out, json.Unmarshal(f.Body, &out)
}

// AnswerInvitation is the other side: it opens a frame sealed for an invitation, and
// returns the answer. mine is false when the frame is no such thing. joined is set
// when somebody was let in who did not belong before.
func (l *List) AnswerInvitation(frame []byte, seeds, peers []string) (answer []byte, mine bool, joined *pb.MemberRecord, err error) {
	id := pb.FrameKey(frame)
	key := l.InviteKey(id)
	if key == nil {
		return nil, false, nil, nil
	}
	codec := pb.NewCodecWith(pb.CodecOptions{Key: key, Cluster: l.cfg.Cluster, Identity: l.self, AlwaysSign: true})
	f, err := codec.Open(frame)
	var ask pb.Join
	if err == nil && f.Kind == pb.KindJoin {
		err = json.Unmarshal(f.Body, &ask)
	}
	if err != nil {
		return nil, true, nil, err
	}
	f.AnswerTo(ask.Session)
	if f.Kind != pb.KindJoin || !f.HasSession() {
		// Without it the answer could be read by whoever finds the code later.
		return nil, true, nil, errors.New("not a request to join")
	}
	before := l.Role(f.Member)
	r, refused := l.Redeem(id, f.Member, ask)
	var out pb.Joined
	if refused != nil {
		out.Refused = refused.Error()
	} else {
		out = pb.Joined{
			Role: r.Role, Admins: l.AdminIDs(), Seeds: seeds, Peers: peers, Records: l.Records(), Rules: l.Rules(),
			Private: l.PrivateRules(),
			Keys:    l.KeyRecords(),
		}
		out.First, out.Bare = l.firstKey()
		if !belongs(before) && before != pb.RoleRendezvous {
			joined = &r
		}
	}
	answer, err = codec.Message(pb.KindJoined, out).Reply(f)
	return answer, true, joined, err
}

func (l *List) firstKey() (key string, bare bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.ring.set() {
		return l.ring.First, l.ring.Bare
	}
	return l.cfg.PSK, l.cfg.PSK == ""
}
