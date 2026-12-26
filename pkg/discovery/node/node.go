// Package node is the rezoagwe peer engine: membership, replication, chat and
// anti-entropy over an injectable transport.
//
// It deliberately knows nothing about tview. The TUI, the HTTP gateway and the
// multi-node tests are three front ends onto the same engine, which is what
// makes convergence testable without driving a terminal.
package node

import (
	"errors"
	"fmt"
	"math/rand"
	"net"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	log "github.com/sirupsen/logrus"

	"github.com/nexusriot/rezoagwe/pkg/discovery/mdns"
	"github.com/nexusriot/rezoagwe/pkg/discovery/model"
	"github.com/nexusriot/rezoagwe/pkg/hooks"
	"github.com/nexusriot/rezoagwe/pkg/members"
	"github.com/nexusriot/rezoagwe/pkg/metrics"
	pb "github.com/nexusriot/rezoagwe/pkg/proto"
	"github.com/nexusriot/rezoagwe/pkg/transport"
	"github.com/nexusriot/rezoagwe/pkg/vault"
)

// activityRing bounds the in-memory replication activity feed. It is a live
// view, not history: it is neither persisted nor synced.
const activityRing = 300

// Events is how the engine tells a front end that something changed. Every
// method may be called from any goroutine, and must not block.
type Events interface {
	KVChanged()
	PeersChanged()
	ChatChanged()
	ActivityChanged()
}

// NopEvents ignores every notification, for headless nodes and tests.
type NopEvents struct{}

func (NopEvents) KVChanged()       {}
func (NopEvents) PeersChanged()    {}
func (NopEvents) ChatChanged()     {}
func (NopEvents) ActivityChanged() {}

// Config describes a node. Zero-valued durations and sizes take their defaults.
type Config struct {
	Durability string
	// ChatHistory is how many lines of chat are kept beyond the recent ones.
	ChatHistory    int
	BootstrapAddrs []string
	// DefaultSeeds are used when there are neither BootstrapAddrs nor seeds that
	// came with an invitation.
	DefaultSeeds []string
	NodeAddr     string
	// AdvertiseAddr is the address peers are told to reach this node at. Empty
	// means "whatever NodeAddr says", which is right on one machine and wrong
	// on a LAN: a node bound to ":3137" advertises ":3137", and every peer
	// resolves that to its own loopback.
	AdvertiseAddr string
	Nick          string
	DataPath      string
	PSK           string
	Cluster       string
	// AcceptPSKs are other keys whose packets are accepted, for moving a
	// running cluster to a new one.
	AcceptPSKs []string
	// AllowUnencrypted also talks to nodes from before encryption, while a
	// cluster is being upgraded.
	AllowUnencrypted bool
	// Admins are the member ids whose decisions about members count, or
	// members.Self. Without any, whoever has the PSK belongs.
	Admins []string
	// Vault encrypts what is stored: state and snapshots. Nil stores it as it is.
	Vault *vault.Vault
	// Version is what the binary reports, carried so a diagnostics report says
	// which build produced it.
	Version string

	GossipInterval    time.Duration
	HeartbeatInterval time.Duration
	EvictThreshold    time.Duration
	SweepInterval     time.Duration
	// TombstoneTTL is how long a tombstone is retained before GC reclaims it.
	// Zero disables GC, which is the safe choice for a cluster that partitions
	// for longer than it.
	TombstoneTTL time.Duration

	// DigestBatch caps how many keys one anti-entropy digest advertises, and
	// MaxPush/MaxPull cap the repair traffic a single round can trigger.
	//
	// DigestBatch must not exceed either budget: the sender's cursor advances
	// by the whole digest, so a range that identified more repairs than one
	// round can carry has its tail stranded until the cursor wraps the entire
	// keyspace. applyDefaults clamps it rather than letting that happen
	// quietly.
	DigestBatch int
	MaxPush     int
	MaxPull     int

	// RepairRate is the most bytes a second anti-entropy may send, all peers
	// together, so that it leaves room on a slow link. Zero is no limit.
	RepairRate int

	// Limits bound what the store will hold. The zero value is unbounded.
	Limits model.Limits

	// Snapshot configures periodic export to disk. The zero value disables it.
	Snapshot SnapshotConfig

	// MDNS advertises this node on the LAN and adopts the peers it finds, so a
	// single-LAN cluster forms with no seeds configured at all.
	MDNS bool

	// Hooks are what to run when keys change.
	Hooks []hooks.Hook

	// Transport is injectable so tests can run a whole cluster in memory over a
	// lossy network. Nil means real UDP + TCP on NodeAddr.
	Transport transport.Transport

	// keys are the stored pre-shared keys (saved).
	keys *members.Keys
}

func (c *Config) codec(self *pb.Identity, managed bool) *pb.Codec {
	return pb.NewCodecWith(pb.CodecOptions{
		PSK: c.PSK, Cluster: c.Cluster, Accept: c.AcceptPSKs, AllowUnencrypted: c.AllowUnencrypted,
		Identity: self, AlwaysSign: managed,
	})
}

func (c *Config) applyDefaults() {
	if c.NodeAddr == "" {
		c.NodeAddr = ":3137"
	}
	if c.GossipInterval == 0 {
		c.GossipInterval = 10 * time.Second
	}
	if c.HeartbeatInterval == 0 {
		c.HeartbeatInterval = 5 * time.Second
	}
	if c.EvictThreshold == 0 {
		c.EvictThreshold = 15 * time.Second
	}
	if c.SweepInterval == 0 {
		c.SweepInterval = 5 * time.Second
	}
	if c.DigestBatch == 0 {
		c.DigestBatch = 128
	}
	if c.MaxPush == 0 {
		c.MaxPush = 128
	}
	if c.MaxPull == 0 {
		c.MaxPull = 128
	}
	if budget := min(c.MaxPush, c.MaxPull); c.DigestBatch > budget {
		log.Debugf("digest batch %d exceeds the repair budget %d; clamping",
			c.DigestBatch, budget)
		c.DigestBatch = budget
	}
	if c.Cluster == "" {
		c.Cluster = pb.DefaultCluster
	}
	if c.AdvertiseAddr == "" {
		c.AdvertiseAddr = c.NodeAddr
	}
	// -mdns says "I am on a LAN", and ":3137" is exactly the address that
	// cannot be used on one: every peer resolves it to its own loopback. The
	// mDNS record has to carry a real address to be worth publishing, so the
	// node would otherwise be known by two names — the one it tells peers and
	// the one it tells the LAN — and gossip would hand it its own address back
	// as a peer it did not recognise. Observed on a real LAN: a two-node
	// cluster in which both nodes listed themselves.
	if c.MDNS {
		if host, port, err := net.SplitHostPort(c.AdvertiseAddr); err == nil && unspecifiedHost(host) {
			if local := LocalIPv4(); local != "" {
				c.AdvertiseAddr = net.JoinHostPort(local, port)
			}
		}
	}
	if c.Snapshot.Dir != "" {
		c.Snapshot.applyDefaults()
	}
}

// unspecifiedHost reports whether a host part names no particular address —
// the empty host of ":3137", or an explicit 0.0.0.0 / [::].
func unspecifiedHost(host string) bool {
	if host == "" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsUnspecified()
}

// Node is a running peer.
type Node struct {
	// streams caps concurrent inbound stream handlers (transport.MaxInboundStreams).
	streams    transport.StreamLimiter
	repairs    *repairQueues
	limitsMu   sync.Mutex
	peerLimits map[string]pb.StoreLimits
	// peerTrees names the peers that said they understand KindTree.
	peerTrees map[string]bool
	// peerCaps are the optional features each peer said it has.
	peerCaps map[string]map[string]bool
	// peerLists are the hashes of the member lists peers go by.
	peerLists map[string]string

	repairMu    sync.Mutex
	repairPlans map[string]RepairPlan

	restoreMu   sync.Mutex
	restoreJobs []*restoreJob

	cfg     Config
	Model   *model.Model
	Members *members.List
	Metrics *metrics.Metrics

	codec *pb.Codec
	tr    transport.Transport
	ev    Events
	// changes is ev, for Follow.
	changes *changes

	startedAt time.Time

	stopOnce sync.Once
	stop     chan struct{}
	wg       sync.WaitGroup

	// One cursor per peer. A single shared cursor divided the keyspace among
	// whichever peers the random target picked, so each peer only ever heard
	// about its share of the ranges and a divergence with one peer waited on
	// rounds spent talking to the others.
	aeMu      sync.Mutex
	aeCursors map[string]string

	// strangers are source addresses that sent packets without being a peer —
	// the signature of a node whose advertised address is not the one its
	// packets come from (a NAT, or a wrong -advertise).
	strangerMu sync.Mutex
	strangers  map[string]int64
	// rendezvous are source addresses that have answered with a roster. A
	// rendezvous service is a configured counterparty that by design never
	// becomes a peer, so keying strangers on the peer table alone reported a
	// correctly configured seed as an anomaly — in the words of a NAT
	// misconfiguration — whenever the roster arrived by datagram rather than
	// over the stream. Recording where the roster actually came from, rather
	// than matching the seed string, also covers a seed written as a hostname,
	// whose packets arrive from a resolved IP that never equals what was typed.
	rendezvous map[string]struct{}

	actMu    sync.Mutex
	activity []string

	// chatSeq numbers this node's own broadcasts; chatGaps follows everyone
	// else's. Chat is the one payload with no repair path of its own — see
	// chatseq.go.
	chatSeqMu sync.Mutex
	chatSeq   uint64
	chatGaps  *chatTracker

	rndMu sync.Mutex
	rnd   *rand.Rand

	// watchers are live subscriptions to store mutations. The engine already
	// knew the instant a key changed and told nobody but the UI, which is why
	// every consumer polled.
	watchMu      sync.Mutex
	watchers     map[uint64]*Watcher
	watchSeq     uint64
	eventSeq     uint64
	watchEpoch   string
	watchHistory []model.KVEvent
	watchBytes   int
	// resumedAt is the event the last run ended with (watchfile.go).
	resumedAt    uint64
	hooks        *hooks.Runner
	hooksPending map[string][]hooks.Change

	// mdns is nil unless LAN discovery is enabled.
	mdns *mdns.Server

	// seen is where a rendezvous service last saw this node's packets come
	// from, which is the one fact about a node that it cannot observe itself.
	seen seenAt

	// key is what this node says about its pre-shared key, and keyMu makes changes
	// of it follow each other.
	key   atomic.Pointer[pb.KeyState]
	keyMu sync.Mutex

	// refused is why the rendezvous that answered last gave no roster.
	refusedMu sync.Mutex
	refused   string
}

// New builds a node. It does not touch the network until Start.
func New(cfg Config, ev Events) (*Node, error) {
	cfg = cfg.saved()
	cfg.applyDefaults()
	// time.NewTicker panics on a non-positive interval, and in TUI mode that
	// panic also left the terminal unusable.
	if cfg.Snapshot.Dir != "" && cfg.Snapshot.Interval < 0 {
		return nil, fmt.Errorf("snapshot interval must be positive, got %s", cfg.Snapshot.Interval)
	}
	if cfg.TombstoneTTL < 0 {
		return nil, fmt.Errorf("tombstone TTL must not be negative, got %s", cfg.TombstoneTTL)
	}
	if cfg.RepairRate < 0 {
		return nil, fmt.Errorf("repair rate must not be negative, got %d", cfg.RepairRate)
	}
	if cfg.ChatHistory < 0 || cfg.ChatHistory > pb.MaxChatHistory {
		return nil, fmt.Errorf("chat history must be 0 to %d lines, got %d", pb.MaxChatHistory, cfg.ChatHistory)
	}
	if cfg.Durability != "" && !model.ValidDurability(cfg.Durability) {
		return nil, fmt.Errorf("invalid durability mode %q", cfg.Durability)
	}
	if ev == nil {
		ev = NopEvents{}
	}
	tr := cfg.Transport
	if tr == nil {
		udp, err := transport.ListenUDP(cfg.NodeAddr)
		if err != nil {
			return nil, err
		}
		tr = udp
	}
	m, err := model.Open(model.Config{
		BootstrapAddrs: cfg.BootstrapAddrs,
		NodeAddr:       cfg.NodeAddr,
		AdvertiseAddr:  cfg.AdvertiseAddr,
		Nick:           cfg.Nick,
		DataPath:       cfg.DataPath,
		Durability:     cfg.Durability,
		ChatHistory:    cfg.ChatHistory,
		Vault:          cfg.Vault,
	})
	if err != nil {
		tr.Close()
		return nil, err
	}
	list, err := openMembers(cfg, m)
	if err != nil {
		m.Close()
		tr.Close()
		return nil, err
	}
	m.Store.SetWriteGuard(list.CheckKey)
	m.Store.SetSigner(func(u *pb.KVUpdate) { list.Identity().SignValue(cfg.Cluster, u) })
	m.Store.SetPrivacy(list)
	m.Store.SetLimits(cfg.Limits)
	m.Store.SetTextOnly(cfg.AllowUnencrypted)
	fan := &changes{front: ev, followers: map[*Follower]struct{}{}}
	n := &Node{
		repairs: newRepairQueues(cfg.RepairRate), peerLimits: make(map[string]pb.StoreLimits),
		peerTrees:  make(map[string]bool),
		peerLists:  make(map[string]string),
		peerCaps:   make(map[string]map[string]bool),
		cfg:        cfg,
		Model:      m,
		Members:    list,
		Metrics:    metrics.New(),
		codec:      cfg.codec(list.Identity(), list.Managed()),
		tr:         tr,
		ev:         fan,
		changes:    fan,
		startedAt:  time.Now(),
		stop:       make(chan struct{}),
		streams:    transport.NewStreamLimiter(transport.MaxInboundStreams),
		rnd:        rand.New(rand.NewSource(time.Now().UnixNano())),
		aeCursors:  make(map[string]string),
		strangers:  make(map[string]int64),
		rendezvous: make(map[string]struct{}),
		chatGaps:   newChatTracker(),
		chatSeq:    m.ChatSeq(),
		watchers:   make(map[uint64]*Watcher),
	}
	n.useKeys()
	n.hooksPending = n.resumeWatches()
	if len(cfg.Hooks) > 0 {
		n.hooks = hooks.New(cfg.Hooks, n.hookEvent, n.logActivity)
	}
	m.Store.SetOnMutate(n.publishMutations)
	n.rulesChanged()
	// The log on disk knows how far each author had got. Without this the
	// tracker starts blank and the first line from any author sets a fresh
	// baseline, so anything said while this node was down is lost in silence.
	n.chatGaps.Seed(m.ChatLog())
	n.Metrics.SetGauges(func() metrics.Gauges {
		return metrics.Gauges{
			Peers:        len(n.Model.GetNodes()),
			Keys:         n.Model.Store.Len(),
			Tombstones:   n.Model.Store.Tombstones(),
			ValueBytes:   n.Model.Store.ValueBytes(),
			Clock:        n.Model.Store.Clock(),
			UptimeSec:    int64(n.Uptime().Seconds()),
			Watchers:     n.WatcherCount(),
			RepairQueued: n.repairs.queued(),
		}
	})
	return n, nil
}

// Addr is the address this node advertises, which is what a peer needs and
// what every message body carries. BindAddr is the socket it actually listens
// on; the two differ whenever -advertise is set.
func (n *Node) Addr() string { return n.cfg.AdvertiseAddr }

// BindAddr is the address the transport listens on.
func (n *Node) BindAddr() string { return n.cfg.NodeAddr }

// Uptime is how long the node has been running.
func (n *Node) Uptime() time.Duration { return time.Since(n.startedAt) }

// Cluster is the cluster label this node authenticates with.
func (n *Node) Cluster() string { return n.cfg.Cluster }

// Start begins serving: it binds the loops but reaches out to nobody. Call Join
// to contact bootstrap and pull state — separating the two keeps "serving" and
// "joining" independently controllable, which is what lets a test wire a
// cluster up by hand.
func (n *Node) Start() {
	n.loop(n.packetLoop)
	n.loop(n.streamLoop)
	n.loop(n.gossipLoop)
	n.loop(n.heartbeatLoop)
	n.loop(n.evictLoop)
	n.loop(n.sweepLoop)
	n.startHooks()
	if n.cfg.Snapshot.Dir != "" {
		n.loop(n.snapshotLoop)
	}
	if n.cfg.MDNS {
		// A LAN that will not carry multicast is a reason to run without
		// discovery, not a reason to refuse to start: the node still has its
		// seeds.
		if err := n.startMDNS(); err != nil {
			log.Errorf("lan discovery: %s", err)
			n.logActivity("LAN discovery unavailable: %s", err)
		}
	}
}

func (n *Node) loop(f func()) {
	n.wg.Add(1)
	go func() {
		defer n.wg.Done()
		f()
	}()
}

// Stop announces departure, shuts the transport down and waits for the loops.
func (n *Node) Stop() {
	n.stopOnce.Do(func() {
		// Announce first: UDP writes only hand the datagram to the kernel, so
		// peers learn of the departure immediately instead of waiting out the
		// eviction timeout.
		n.broadcast(pb.KindGoodbye, pb.Goodbye{From: n.cfg.AdvertiseAddr, Nick: n.Model.Nick()})
		n.Members.KeepContacts(n.Model.GossipPeers(n.cfg.EvictThreshold))
		n.restoreMu.Lock()
		close(n.stop)
		n.restoreMu.Unlock()
		n.repairs.close()
		n.tr.Close()
		n.wg.Wait()
		if n.hooks != nil {
			n.hooks.Stop()
		}
		// Last, so nothing written during shutdown is lost to the debounce.
		n.Model.Close()
		n.keepWatches()
		n.Members.Flush()
	})
}

// join announces this node to bootstrap and to any peer it already remembers.
func (n *Node) join() {
	n.registerWithBootstrap()
	n.discoverFromBootstrap()
	n.lookUpContacts()
	n.helloAllPeers()
	n.requestStateFromPeers()
}

func (n *Node) send(addr string, kind pb.MessageKind, v interface{}) {
	for _, pkt := range n.framesFor(n.codec.Message(kind, v), addr, kind) {
		n.sendRaw(addr, kind, pkt)
	}
}

// framesFor is what to send one peer so that it understands the message. It is
// one frame unless nodes from before encryption are allowed.
func (n *Node) framesFor(m *pb.Message, addr string, kind pb.MessageKind) [][]byte {
	if !n.maySend(addr, kind) {
		return nil
	}
	pkts, err := m.Frames(model.NormalizeAddr(addr))
	if err != nil {
		log.Errorf("encode %s: %s", kind, err)
	}
	return pkts
}

func (n *Node) sendRaw(addr string, kind pb.MessageKind, pkt []byte) {
	err := n.tr.Send(addr, pkt)
	if errors.Is(err, transport.ErrPacketTooLarge) {
		// Too big for a datagram is not a network failure: the stream path
		// carries the identical authenticated frame, and the peer dispatches
		// it exactly as it would a datagram. Without this an entry larger than
		// a packet is counted as a send error and dropped on every gossip
		// tick, so the cluster stays divergent for as long as the key lives —
		// and anti-entropy, whose whole job is to repair that, is the very
		// thing retrying the send that cannot work.
		if n.sendStream(addr, kind, pkt) {
			return
		}
	}
	if err != nil {
		n.Metrics.SendFailed(model.NormalizeAddr(addr), kind, err, time.Now().Unix())
		log.Debugf("send %s to %s: %s", kind, addr, err)
		return
	}
	n.Metrics.SentTo(model.NormalizeAddr(addr), kind, len(pkt))
}

// sendStream delivers one already-encoded frame over a stream and reports
// whether the peer took it. One-way: unlike exchangeStream there is no reply
// to wait for, so the connection closes as soon as the frame is written.
func (n *Node) sendStream(addr string, kind pb.MessageKind, pkt []byte) bool {
	if !n.tr.StreamsAvailable() {
		return false
	}
	conn, err := n.tr.Dial(addr)
	if err != nil {
		log.Debugf("stream dial %s: %s", addr, err)
		return false
	}
	defer conn.Close()
	// The deadline scales with the frame: a fixed one is a throughput
	// assumption, and this path exists precisely for the frames big enough to
	// break it.
	if err := transport.WriteFrameTo(conn, streamTimeout, pkt); err != nil {
		n.Metrics.StreamErrors.Add(1)
		log.Debugf("stream write %s to %s: %s", kind, addr, err)
		return false
	}
	n.Metrics.SentTo(model.NormalizeAddr(addr), kind, len(pkt))
	return true
}

// broadcast sends one message to every known peer.
func (n *Node) broadcast(kind pb.MessageKind, v interface{}) {
	m := n.codec.Message(kind, v)
	type delivery struct {
		addr string
		pkt  []byte
	}
	var out []delivery
	large := false
	n.Model.Nodes.Range(func(key, _ interface{}) bool {
		addr := key.(string)
		for _, pkt := range n.framesFor(m, addr, kind) {
			out = append(out, delivery{addr, pkt})
			large = large || len(pkt) > transport.MaxDatagramPayload
		}
		return true
	})
	// A packet that has to travel by stream costs a TCP dial per peer, and an
	// unreachable peer costs the whole dial timeout. Sent in turn, a handful
	// of dead peers would block the caller — and the gossip loop behind it —
	// for as long as it takes every one of them to time out, so an oversized
	// packet fans out at once and the wait is one timeout instead of N.
	// Datagrams stay in line: they never block, and a goroutine apiece would
	// be churn for nothing.
	var wg sync.WaitGroup
	for _, d := range out {
		if !large {
			n.sendRaw(d.addr, kind, d.pkt)
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			n.sendRaw(d.addr, kind, d.pkt)
		}()
	}
	wg.Wait()
}

// randomPeer returns a random known peer, or "" when the node is alone.
func (n *Node) randomPeer() string {
	peers := n.Model.GetNodes()
	if len(peers) == 0 {
		return ""
	}
	n.rndMu.Lock()
	i := n.rnd.Intn(len(peers))
	n.rndMu.Unlock()
	return peers[i]
}

func (n *Node) helloMessage() pb.Hello {
	return pb.Hello{
		From: n.cfg.AdvertiseAddr, Nick: n.Model.Nick(), ID: n.Model.NodeID,
		ChatSeq: n.Model.ChatSeq(),
		Limits:  &pb.StoreLimits{MaxValueBytes: n.cfg.Limits.MaxValueBytes, MaxKeys: n.cfg.Limits.MaxKeys},
		Caps:    []string{pb.CapTree, pb.CapSealed, pb.CapSigned, pb.CapHistory, pb.CapConfirm, pb.CapMaps, pb.CapRules, pb.CapKeys, pb.CapPrivate},
		Members: n.Members.Hash(),
		Rules:   n.Members.RuleHash(),
		Private: n.Members.PrivateHash(),
		Session: n.codec.SessionKey(),
		Key:     n.keyState(),
	}
}

func (n *Node) helloAllPeers() {
	n.broadcast(pb.KindHello, n.helloMessage())
}

func (n *Node) gossipLoop() {
	t := time.NewTicker(n.cfg.GossipInterval)
	defer t.Stop()
	// Lateness is measured against when the tick was *due*, not against the
	// previous tick: a ticker drops ticks rather than queueing them, so
	// comparing consecutive arrivals hides exactly the overrun this is here to
	// catch. A node whose round takes longer than its peers' eviction
	// threshold is evicted while working perfectly, and until now the only
	// evidence was a peer list that emptied for no reason.
	due := time.Now().Add(n.cfg.GossipInterval)
	for {
		select {
		case <-n.stop:
			return
		case <-t.C:
			// The clock now, not the time the tick carries: a tick that waited
			// in the channel behind a slow round is stamped with when it was
			// sent, which would report the overrun as punctual.
			started := time.Now()
			var late time.Duration
			late, due = tickLateness(started, due, n.cfg.GossipInterval)
			n.Metrics.GossipLate.Observe(late)
			peers := n.Model.GetNodes()
			if len(peers) == 0 {
				continue
			}
			target := n.randomPeer()
			n.send(target, pb.KindPeerGossip, pb.PeerGossip{
				From:  n.cfg.AdvertiseAddr,
				Nick:  n.Model.Nick(),
				ID:    n.Model.NodeID,
				Peers: n.Model.GossipPeers(n.cfg.EvictThreshold),
			})
			// Piggyback reconciliation on the same tick: gossip already picked a
			// random peer, and the digest is what turns "eventually consistent"
			// from a hope into a mechanism.
			n.antiEntropyRound(target)
			// And the same for chat, which has no digest of its own: a gap in
			// an author's sequence is asked for here rather than the instant
			// it appears, because most gaps are a reordering that closes on
			// its own within milliseconds.
			n.pullChatGaps()
			n.Metrics.GossipRound.Observe(time.Since(started))
		}
	}
}

// tickLateness is how far behind its due time a tick was handled, and when the
// next one is due. The next due time stays on the ticker's grid: measuring it
// from a late arrival would forgive every overrun as soon as it happened.
func tickLateness(now, due time.Time, interval time.Duration) (late time.Duration, next time.Time) {
	if late = now.Sub(due); late < 0 {
		return 0, due.Add(interval)
	}
	return late, due.Add(interval * (late/interval + 1))
}

// heartbeatLoop keeps bootstrap and peers aware that we are still alive.
func (n *Node) heartbeatLoop() {
	t := time.NewTicker(n.cfg.HeartbeatInterval)
	defer t.Stop()
	for {
		select {
		case <-n.stop:
			return
		case <-t.C:
			n.registerWithBootstrap()
			// Alone? The initial join may have raced bootstrap's startup or lost
			// its packet — re-ask bootstrap.
			if len(n.Model.GetNodes()) == 0 {
				n.discoverFromBootstrap()
				n.lookUpContacts()
			}
			n.helloAllPeers()
			n.Members.Flush()
		}
	}
}

// evictLoop drops peers from which no packet has arrived for a while.
func (n *Node) evictLoop() {
	t := time.NewTicker(n.cfg.HeartbeatInterval)
	defer t.Stop()
	for {
		select {
		case <-n.stop:
			return
		case <-t.C:
			evicted := n.Model.EvictStalePeers(n.cfg.EvictThreshold)
			for _, ep := range evicted {
				log.Debugf("evicted stale peer %s", ep.Addr)
				n.forgetPeerCursor(ep.Addr)
				n.announceLeave(ep.Addr, ep.Nick)
			}
			if len(evicted) > 0 {
				n.ev.PeersChanged()
			}
		}
	}
}

// sweepLoop applies TTL expiry and, if enabled, tombstone GC.
func (n *Node) sweepLoop() {
	t := time.NewTicker(n.cfg.SweepInterval)
	defer t.Stop()
	for {
		select {
		case <-n.stop:
			return
		case <-t.C:
			if expired := n.Model.Store.SweepExpired(); expired > 0 {
				n.Metrics.KVExpired.Add(uint64(expired))
				n.logActivity("%d key(s) expired", expired)
				n.ev.KVChanged()
			}
			if n.cfg.TombstoneTTL > 0 {
				if gced := n.Model.Store.GCTombstones(n.cfg.TombstoneTTL); gced > 0 {
					n.Metrics.KVGCed.Add(uint64(gced))
					n.logActivity("%d tombstone(s) reclaimed", gced)
				}
			}
		}
	}
}

// Note puts a line into the activity feed for the person at this node.
func (n *Node) Note(format string, args ...interface{}) { n.logActivity(format, args...) }

// logActivity records a line in the replication activity feed.
func (n *Node) logActivity(format string, args ...interface{}) {
	line := time.Now().Format("15:04:05") + " " + fmt.Sprintf(format, args...)
	n.actMu.Lock()
	n.activity = append(n.activity, line)
	if len(n.activity) > activityRing {
		n.activity = n.activity[len(n.activity)-activityRing:]
	}
	n.actMu.Unlock()
	n.ev.ActivityChanged()
}

// noteStranger records traffic that nothing ties to a known peer.
//
// from is the source address the transport saw; claimed is the address the body
// says it came from, empty when the packet never authenticated. A packet is
// only a stranger when *neither* identifies a peer: on any network where peers
// advertise a hostname the source address never matches one, so keying on it
// alone made every healthy peer a permanent anomaly.
func (n *Node) noteStranger(from, claimed string) {
	// This runs on every inbound packet, so both checks have to be map lookups
	// rather than scans.
	if claimed != "" && (n.Model.HasPeerNormalized(claimed) || n.Model.IsSelf(claimed)) {
		return
	}
	if from == "" || n.Model.HasPeerNormalized(from) || n.Model.IsSelf(from) {
		return
	}
	if n.isRendezvous(from) {
		return
	}
	n.strangerMu.Lock()
	if n.strangers == nil {
		n.strangers = make(map[string]int64)
	}
	n.strangers[from] = time.Now().Unix()
	n.strangerMu.Unlock()
}

// noteRendezvous records that a roster arrived from this source address, which
// only a rendezvous service sends. It is not a peer and never will be, so it
// must not be reported as one that failed to introduce itself.
func (n *Node) noteRendezvous(from string) {
	if from == "" {
		return
	}
	n.strangerMu.Lock()
	if n.rendezvous == nil {
		n.rendezvous = make(map[string]struct{})
	}
	n.rendezvous[from] = struct{}{}
	// It may already have been filed as a stranger by the packet that carried
	// the roster, or by a register sent before the first roster came back.
	delete(n.strangers, from)
	n.strangerMu.Unlock()
}

// isRendezvous reports whether a roster has ever arrived from this address.
func (n *Node) isRendezvous(from string) bool {
	n.strangerMu.Lock()
	_, ok := n.rendezvous[from]
	n.strangerMu.Unlock()
	return ok
}

// Stranger is a source address that sent packets without being a peer.
type Stranger struct {
	Addr      string `json:"addr"`
	LastSeen  int64  `json:"last_seen"`
	PacketsIn uint64 `json:"packets_in"`
	Rejected  uint64 `json:"rejected"`
}

// StrangerQuietWindow is how long an address stays on the unknown-source list
// after its last packet.
//
// The list answers "who is talking to us wrongly *now*", and a misconfigured
// node talks continuously, so it stays. One packet from an address that then
// goes quiet is the other case entirely: a peer evicted a moment before its
// last gossip landed, or a node that left. Keeping those forever turned every
// departure into a permanent anomaly, reported in the words of a NAT
// misconfiguration.
const StrangerQuietWindow = 5 * time.Minute

// Strangers lists the addresses seen sending packets that never became peers.
func (n *Node) Strangers() []Stranger {
	cutoff := time.Now().Add(-StrangerQuietWindow).Unix()
	n.strangerMu.Lock()
	out := make([]Stranger, 0, len(n.strangers))
	for addr, at := range n.strangers {
		if n.Model.HasPeerNormalized(addr) {
			continue // it introduced itself since
		}
		if at < cutoff {
			delete(n.strangers, addr) // it stopped; nothing is wrong now
			continue
		}
		s := Stranger{Addr: addr, LastSeen: at}
		if c, ok := n.Metrics.PeerCounters(addr); ok {
			s.PacketsIn = c.PacketsIn
			s.Rejected = c.Rejected
		}
		out = append(out, s)
	}
	n.strangerMu.Unlock()
	sort.Slice(out, func(i, j int) bool { return out[i].Addr < out[j].Addr })
	return out
}

// Activity returns the replication activity feed, oldest first.
func (n *Node) Activity() []string {
	n.actMu.Lock()
	defer n.actMu.Unlock()
	out := make([]string, len(n.activity))
	copy(out, n.activity)
	return out
}
