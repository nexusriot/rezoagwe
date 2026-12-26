package server

import (
	"errors"
	"net"
	"time"

	log "github.com/sirupsen/logrus"

	discovery "github.com/nexusriot/rezoagwe/pkg/discovery/model"
	"github.com/nexusriot/rezoagwe/pkg/members"
	pb "github.com/nexusriot/rezoagwe/pkg/proto"
)

// A rendezvous with administrators goes by the same decisions as the nodes. They
// bring it the list of members, which proves itself. It is a member of a kind of its
// own (pb.RoleRendezvous): once approved it is handed a changed pre-shared key.

func openMembers(cfg Config, joining bool) (*members.List, error) {
	path := ""
	if cfg.DataPath != "" {
		path = cfg.DataPath + ".members"
	}
	if len(cfg.Admins) == 0 && !joining && !members.Peek(path, cfg.Vault, cfg.PSK).Joined {
		path = "" // one that serves whoever has the key has no use for an identity
	}
	for _, a := range cfg.Admins {
		if a == members.Self {
			return nil, errors.New("a rendezvous cannot be an administrator: name one by its member id")
		}
	}
	list, err := members.Open(members.Config{
		Path: path, Vault: cfg.Vault, Cluster: cfg.Cluster, Admins: cfg.Admins, Nick: "rendezvous", PSK: cfg.PSK,
	})
	if err == nil && list.Managed() && cfg.AllowUnencrypted {
		return nil, errors.New("-admin and -allow-unencrypted exclude each other: nodes from before encryption cannot prove who they are")
	}
	return list, err
}

// UseInvitation lets a rendezvous into the cluster of an invitation before it is
// started, as node.UseInvitation does for a node.
func UseInvitation(cfg Config, v pb.Invitation, timeout time.Duration) error {
	if cfg.DataPath == "" {
		return errors.New("a rendezvous needs a roster file to join with an invitation")
	}
	cfg.Cluster = v.Cluster
	list, err := openMembers(cfg, true)
	if err != nil {
		return err
	}
	dial := func(addr string) (net.Conn, error) { return net.DialTimeout("tcp", addr, timeout) }
	if cfg.Transport != nil {
		dial = cfg.Transport.Dial
	}
	return list.UseInvitation(v, pb.Join{Nick: "rendezvous", Rendezvous: true}, dial, timeout)
}

func (s *Server) useKeys() {
	k := s.Members.Keys()
	if !s.Members.Managed() {
		k.Older = nil
	}
	s.codec.SetKeys(s.cfg.Cluster, k.Current, k.Older, s.cfg.AcceptPSKs)
}

func (s *Server) keyState() *pb.KeyState {
	k := s.Members.Keys()
	if k.Seq == 0 {
		return nil
	}
	return &pb.KeyState{Seq: k.Seq, ID: s.codec.KeyFingerprint()}
}

// refuses says why somebody does not get the list of nodes, or "".
func (s *Server) refuses(f pb.Frame, claimed string) string {
	if !s.Members.Managed() {
		return ""
	}
	if f.Member == "" {
		return pb.RosterUnsigned
	}
	switch role := s.Members.Role(f.Member); {
	case role == pb.RoleRemoved:
		return pb.RosterRemoved
	case !s.Members.Belongs(f.Member):
		return pb.RosterWaiting
	case claimed != "" && !s.Members.At(discovery.NormalizeAddr(claimed), f.Member):
		return pb.RosterWaiting // another member is at that address
	}
	return ""
}

// administrators are the nodes somebody who waits may know about, so that they can
// ask to be let in. A key that was changed is no introduction any more.
func (s *Server) administrators(peers []pb.BootstrapPeer, why string, replaced bool) []pb.BootstrapPeer {
	out := []pb.BootstrapPeer{}
	if why != pb.RosterWaiting || replaced {
		return out
	}
	for _, p := range peers {
		if s.Members.Role(s.Members.MemberAt(discovery.NormalizeAddr(p.Addr))) == pb.RoleAdmin {
			out = append(out, p)
		}
	}
	return out
}

// introduce tells a node what this rendezvous does not know yet, when the node goes
// by another list or key. Once the key was changed it answers every time: that is
// how the nodes know that this rendezvous has it.
func (s *Server) introduce(f pb.Frame, reg pb.BootstrapRegister, reply func([]byte)) {
	if f.Member == "" {
		return
	}
	var ours, theirs pb.KeyState
	key := s.keyState()
	if key != nil {
		ours = *key
	}
	if reg.Key != nil {
		theirs = *reg.Key
	}
	approved := s.Members.SelfRole() == pb.RoleRendezvous
	if approved && reg.Members == s.Members.Hash() && theirs == ours && key == nil {
		return
	}
	pkt, err := s.codec.Message(pb.KindRendezvous, pb.Rendezvous{
		Seed: reg.Seed, Members: s.Members.Hash(), Key: key, Session: s.codec.SessionKey(),
	}).Reply(f)
	if err != nil {
		log.Errorf("encode introduction: %s", err)
		return
	}
	reply(pkt)
}

func (s *Server) takeMembers(m pb.Members) {
	changed, err := s.Members.Merge(m.Records)
	if err != nil {
		log.Errorf("save members: %s", err)
	}
	if !changed {
		return
	}
	// Whoever was removed must not be handed out until they time out.
	for _, addr := range s.Model.GetNodes() {
		if s.Members.Role(s.Members.MemberAt(discovery.NormalizeAddr(addr))) == pb.RoleRemoved {
			s.Model.Forget(addr)
		}
	}
	s.notify()
}

func (s *Server) takeKeys(k pb.Keys) {
	changed, err := s.Members.MergeKeys(k.Records)
	if err != nil {
		log.Errorf("save the pre-shared key: %s", err)
	}
	if changed {
		s.useKeys()
		log.Infof("an administrator changed the pre-shared key")
		s.notify()
	}
}
