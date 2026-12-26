// Package server is the rezoagwe rendezvous service: it knows the set of node
// addresses, with administrators also who belongs, and nothing else — no KV data,
// no chat.
package server

import (
	"encoding/json"
	"fmt"
	"net"
	"sync"
	"time"

	log "github.com/sirupsen/logrus"

	"github.com/nexusriot/rezoagwe/pkg/bootstrap/model"
	"github.com/nexusriot/rezoagwe/pkg/members"
	pb "github.com/nexusriot/rezoagwe/pkg/proto"
	"github.com/nexusriot/rezoagwe/pkg/transport"
	"github.com/nexusriot/rezoagwe/pkg/vault"
)

// streamTimeout bounds one request/response exchange on a stream.
const streamTimeout = 10 * time.Second

type Config struct {
	Port        int
	NodeTimeout time.Duration
	DataPath    string
	PSK         string
	// AcceptPSKs and AllowUnencrypted are those of node.Config.
	AcceptPSKs       []string
	AllowUnencrypted bool
	Cluster          string
	// Vault encrypts the roster on disk. Nil stores it as it is.
	Vault *vault.Vault
	// Admins are the member ids whose decisions count. With any, only members get
	// the list of nodes, and the rendezvous has to be approved as one to be given a
	// pre-shared key that was changed.
	Admins []string

	// Transport is injectable for tests; nil means UDP + TCP on :Port.
	Transport transport.Transport
}

// Server answers REGISTER and DISCOVER.
type Server struct {
	// streams caps concurrent inbound stream handlers (transport.MaxInboundStreams).
	streams transport.StreamLimiter
	Model   *model.Model

	// Members is who belongs. It checks nobody without administrators.
	Members *members.List

	cfg   Config
	codec *pb.Codec
	tr    transport.Transport

	stopOnce sync.Once
	stop     chan struct{}
	wg       sync.WaitGroup

	changeMu sync.Mutex
	onChange func()
}

func New(cfg Config) (*Server, error) {
	if cfg.NodeTimeout == 0 {
		cfg.NodeTimeout = 30 * time.Second
	}
	if cfg.Cluster == "" {
		cfg.Cluster = pb.DefaultCluster
	}
	m, err := model.Open(cfg.Port, cfg.NodeTimeout, cfg.DataPath, cfg.Vault)
	if err != nil {
		return nil, err
	}
	list, err := openMembers(cfg, false)
	if err != nil {
		return nil, err
	}
	tr := cfg.Transport
	if tr == nil {
		udp, err := transport.ListenUDP(fmt.Sprintf(":%d", cfg.Port))
		if err != nil {
			return nil, err
		}
		tr = udp
	}
	o := pb.CodecOptions{
		PSK: cfg.PSK, Cluster: cfg.Cluster, Accept: cfg.AcceptPSKs, AllowUnencrypted: cfg.AllowUnencrypted,
	}
	if list.Managed() {
		o.Identity, o.AlwaysSign = list.Identity(), true
	}
	s := &Server{
		Model: m, Members: list, cfg: cfg,
		codec:   pb.NewCodecWith(o),
		tr:      tr,
		stop:    make(chan struct{}),
		streams: transport.NewStreamLimiter(transport.MaxInboundStreams),
	}
	s.useKeys()
	return s, nil
}

// OnChange registers a callback fired whenever the roster changes.
func (s *Server) OnChange(f func()) {
	s.changeMu.Lock()
	s.onChange = f
	s.changeMu.Unlock()
}

func (s *Server) notify() {
	s.changeMu.Lock()
	f := s.onChange
	s.changeMu.Unlock()
	if f != nil {
		f()
	}
}

func (s *Server) Start() {
	s.loop(s.packetLoop)
	s.loop(s.streamLoop)
	s.loop(s.sweepLoop)
}

func (s *Server) loop(f func()) {
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		f()
	}()
}

func (s *Server) Stop() {
	s.stopOnce.Do(func() {
		close(s.stop)
		s.tr.Close()
		s.wg.Wait()
	})
}

func (s *Server) packetLoop() {
	packets := s.tr.Packets()
	for {
		select {
		case <-s.stop:
			return
		case pkt, ok := <-packets:
			if !ok {
				return
			}
			f, err := s.codec.Open(pkt.Data)
			if err != nil {
				// An unauthenticated packet is not a protocol event worth
				// reporting: on an open port it is background noise.
				log.Debugf("drop %s packet from %s: %s", f.Kind, pkt.From, err)
				continue
			}
			s.handle(f, pkt.From, func(reply []byte) {
				s.tr.Send(replyAddr(pkt.From, f.Body, f.Kind), reply)
			})
		}
	}
}

// replyAddr decides where a datagram answer goes. The address a node advertises
// is authoritative — a node bound to a wildcard address is reachable there,
// while the source port of its datagram may be ephemeral.
func replyAddr(from string, body []byte, kind pb.MessageKind) string {
	if kind == pb.KindBootstrapDiscover {
		var req pb.BootstrapDiscover
		if err := json.Unmarshal(body, &req); err == nil && req.From != "" {
			return req.From
		}
	}
	return from
}

func (s *Server) streamLoop() {
	streams := s.tr.Streams()
	for {
		select {
		case <-s.stop:
			return
		case conn, ok := <-streams:
			if !ok {
				return
			}
			if !s.streams.TryAcquire() {
				log.Debugf("refuse stream from %s: %d already open", conn.RemoteAddr(), transport.MaxInboundStreams)
				conn.Close()
				continue
			}
			go func() {
				defer s.streams.Release()
				s.serveStream(conn)
			}()
		}
	}
}

func (s *Server) serveStream(conn net.Conn) {
	defer conn.Close()

	// Deadlines scale with what is actually on the wire. A roster is small
	// today, but a fixed deadline is a throughput assumption, and this is the
	// same stream code the nodes use.
	frame, err := transport.ReadFrameFrom(conn, streamTimeout)
	if err != nil {
		log.Debugf("read stream frame: %s", err)
		return
	}
	f, err := s.codec.Open(frame)
	if err != nil {
		log.Debugf("drop stream frame: %s", err)
		return
	}
	// The observed address of a stream carries an ephemeral source port, which
	// is why only its host is ever compared (see pb.BootstrapRoster.SeenAt).
	from := ""
	if remote := conn.RemoteAddr(); remote != nil {
		from = remote.String()
	}
	s.handle(f, from, func(reply []byte) {
		if err := transport.WriteFrameTo(conn, streamTimeout, reply); err != nil {
			log.Debugf("write stream reply: %s", err)
		}
	})
}

// handle processes one authenticated message, calling reply with an encoded
// response when there is one.
//
// from is the source address the transport observed, which is reported back in
// the roster: it is the one thing about a node that only this service knows.
func (s *Server) handle(f pb.Frame, from string, reply func([]byte)) {
	kind, body := f.Kind, f.Body
	switch kind {
	case pb.KindBootstrapRegister:
		var reg pb.BootstrapRegister
		if err := json.Unmarshal(body, &reg); err != nil {
			return
		}
		if reg.From == "" {
			return
		}
		if s.Members.Managed() {
			s.introduce(f, reg, reply)
		}
		if s.refuses(f, reg.From) != "" {
			return
		}
		if s.Model.RegisterNode(reg.From, reg.Nick) {
			log.Debugf("registered node %s (%s)", reg.From, reg.Nick)
			s.notify()
		}
	case pb.KindBootstrapDiscover:
		var req pb.BootstrapDiscover
		if err := json.Unmarshal(body, &req); err != nil {
			return
		}
		// A node that asks for the roster is alive: record it, so discovery
		// alone is enough to join even if the REGISTER was lost.
		refused := s.refuses(f, req.From)
		if refused == "" && req.From != "" && s.Model.RegisterNode(req.From, "") {
			s.notify()
		}
		roster := s.Model.Roster(req.From)
		if refused != "" {
			roster.Peers, roster.Refused = s.administrators(roster.Peers, refused, s.codec.Replaced(f.Key)), refused
		}
		roster.SeenAt = from
		pkt, err := s.codec.Message(pb.KindBootstrapRoster, roster).Reply(f)
		if err != nil {
			log.Errorf("encode roster: %s", err)
			return
		}
		reply(pkt)
	case pb.KindMembers:
		var m pb.Members
		if err := json.Unmarshal(body, &m); err == nil {
			s.takeMembers(m)
		}
	case pb.KindKeys:
		var k pb.Keys
		if err := json.Unmarshal(body, &k); err == nil && s.Members.Belongs(f.Member) {
			s.takeKeys(k)
		}
	default:
		log.Debugf("unexpected kind on bootstrap: %s", kind)
	}
}

func (s *Server) sweepLoop() {
	interval := s.Model.NodeTimeout / 2
	if interval <= 0 {
		interval = time.Second
	}
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-s.stop:
			return
		case <-t.C:
			if removed := s.Model.RemoveStaleNodes(); len(removed) > 0 {
				for _, n := range removed {
					log.Debugf("dropped stale node %s", n.Addr)
				}
				s.notify()
			}
		}
	}
}
