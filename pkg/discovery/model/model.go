package model

import (
	"errors"
	"net"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	log "github.com/sirupsen/logrus"

	pb "github.com/nexusriot/rezoagwe/pkg/proto"
	"github.com/nexusriot/rezoagwe/pkg/vault"
)

// chatRing bounds the in-memory (and persisted) chat history.
const chatRing = 500

// flushInterval is how long a mutation waits for company before the state file
// is rewritten.
//
// Persistence used to be synchronous on every mutation, which meant one PUT
// serialised the whole store — and a 128-entry anti-entropy repair serialised
// it 128 times. Coalescing trades up to this much unflushed work on a kill -9
// for a write cost that no longer grows with the store: a clean shutdown
// flushes, and anything lost to a hard kill is what anti-entropy re-fetches
// from a peer anyway.
const flushInterval = 250 * time.Millisecond

// A save that failed is tried again after retryFirst, then at twice the
// interval each time up to retryLimit.
var (
	retryFirst = time.Second
	retryLimit = time.Minute
)

// Config is everything a node needs to know about itself before it talks to
// anyone.
type Config struct {
	BootstrapAddrs []string
	NodeAddr       string
	// AdvertiseAddr is what peers are told to reach this node at, when that
	// differs from the bind address. Empty means "advertise the bind address".
	AdvertiseAddr string
	Nick          string
	DataPath      string // "" disables persistence
	Durability    string
	// ChatHistory is how many lines of chat are kept beyond the recent ones.
	ChatHistory int
	// Vault encrypts what is stored. Nil stores it as it is.
	Vault *vault.Vault
}

// Model owns a node's local state: its identity, its KV replica, who its peers
// are and what has been said in chat. It knows nothing about transports — the
// node engine does the talking.
type Model struct {
	Store    *KVStore
	Nodes    *sync.Map // address -> bool
	lastSeen sync.Map  // address -> time.Time (last packet observed)
	// heard is when a packet carrying this address as its sender last arrived.
	// lastSeen cannot answer that: adopting a peer from gossip stamps it too.
	heard sync.Map // address -> time.Time
	nicks sync.Map // address -> string (peer-reported nickname)
	views sync.Map // address -> PeerView (the peer list that peer last gossiped)
	// normalized is the peer set keyed by NormalizeAddr, so a lookup by the
	// address a datagram *came from* is O(1). Peers are stored under the
	// address they advertise, which is rarely the same string.
	normalized sync.Map // NormalizeAddr(address) -> address
	ids        sync.Map // node id -> idBinding (attributes a version to a peer)
	// impostors is the set of addresses seen announcing this node's own id.
	impostors      sync.Map // address -> bool
	BootstrapAddrs []string
	NodeAddr       string
	AdvertiseAddr  string
	NodeID         string
	DataPath       string
	// LoadError is why the state file could not be read, when there was one.
	//
	// A node that cannot read its state file does not fail to start — losing
	// the store is bad and refusing to start is worse — but it starts with an
	// empty replica *and a freshly minted identity*, and then rewrites the
	// unreadable file with that new state. Its earlier writes are outranked
	// until anti-entropy refills it, and every line it has ever said in chat
	// now reads as coming from a different author. None of that is visible
	// anywhere unless this is reported: the log is discarded without -logfile,
	// and the file that was the evidence is gone.
	LoadError string
	// ChatError is why some of the older chat could not be read.
	ChatError string

	nickMu   sync.RWMutex
	nodeNick string

	chatMu  sync.Mutex
	chatLog []pb.ChatEntry
	// chatKeep is how many lines are kept when that is more than chatRing, and
	// chatFile where, if anywhere (chathistory.go). chatFull says that what other
	// nodes had of the conversation has been fetched.
	chatKeep int
	chatFile *chatFile
	chatFull bool
	// chatSeq is how many broadcasts this node has sent, persisted alongside
	// the identity it counts against.
	chatSeq uint64
	// chatSkipped says that chatSeq has had its fresh start. See writer.go.
	chatSkipped bool

	saveMu     sync.Mutex // SaveNow
	persistMu  sync.Mutex
	persistGen uint64
	persister  *Persister

	// dirty has capacity 1: it is a "something changed" doorbell, not a queue.
	dirty     chan struct{}
	closeOnce sync.Once
	stopFlush chan struct{}
	flushDone chan struct{}
}

// NewModel is Open for a state that cannot be locked.
func NewModel(cfg Config) *Model {
	m, err := Open(cfg)
	if err != nil {
		panic(err)
	}
	return m
}

// Open builds a model from the state at cfg.DataPath. It fails only when that is
// encrypted and cfg.Vault does not open it: starting empty would throw away a
// state that is perfectly good, for want of a key.
func Open(cfg Config) (*Model, error) {
	nick := cfg.Nick
	if nick == "" {
		nick = "anon"
	}
	advertise := cfg.AdvertiseAddr
	if advertise == "" {
		advertise = cfg.NodeAddr
	}
	m := &Model{
		BootstrapAddrs: cfg.BootstrapAddrs,
		NodeAddr:       cfg.NodeAddr,
		AdvertiseAddr:  advertise,
		nodeNick:       nick,
		DataPath:       cfg.DataPath,
		Nodes:          &sync.Map{},
	}

	var state PersistState
	var found bool
	if cfg.DataPath != "" {
		m.persister = NewPersister(cfg.DataPath)
		if cfg.Durability != "" {
			if err := m.persister.SetDurability(cfg.Durability); err != nil {
				return nil, err
			}
		}
		m.persister.vault = cfg.Vault
		m.persister.health.Encrypted = cfg.Vault.Seals()
		var err error
		state, found, err = m.persister.Load()
		if errors.Is(err, vault.ErrLocked) {
			return nil, err
		}
		if err != nil {
			log.Errorf("load persisted state from %s: %s", cfg.DataPath, err)
			m.LoadError = err.Error()
			found = false
		}
	}

	// Identity is persisted, not derived from the listen address: a node that
	// moves to a different port is still the same writer, and its version
	// tiebreak has to stay stable or old and new writes from it sort oddly
	// against each other.
	m.NodeID = state.NodeID
	if m.NodeID == "" {
		m.NodeID = uuid.New().String()
	}

	m.Store = NewKVStore(m.NodeID)
	writer := ""
	if m.persister != nil {
		writer = takeWriter(cfg.DataPath, state, found)
	}
	// With no state there is a new identity, and nothing published under it.
	behind := found && writer == ""
	if writer == "" {
		writer = newWriterID()
	}
	m.Store.SetWriter(writer, behind)
	if found {
		m.Store.LoadState(state)
		m.chatSeq = state.ChatSeq
		if behind {
			// At once rather than with the next line, so that heartbeats give
			// the peers the new run's start and its first line can be missed.
			m.chatSeq, m.chatSkipped = freshStart(m.chatSeq, time.Now()), true
		}
		log.Debugf("loaded %d entries (clock=%d) and %d chat lines from %s",
			len(state.Entries), state.Clock, len(state.Chat), cfg.DataPath)
	}
	m.chatKeep = min(cfg.ChatHistory, pb.MaxChatHistory)
	m.openChat(state.Chat)
	if m.persister != nil && m.persister.disk != nil {
		m.Store.attachDisk(m.persister.disk)
	}
	if m.persister != nil {
		m.dirty = make(chan struct{}, 1)
		m.stopFlush = make(chan struct{})
		m.flushDone = make(chan struct{})
		go m.flushLoop()
		m.Store.SetOnChange(m.Persist)
		// A freshly generated identity has to reach disk even before the first
		// write, or a restart before any write would mint another one. This one
		// is synchronous: there may be no second write to coalesce it with.
		// So does a state that is not stored the way it should be from now on.
		if !found || state.NodeID != m.NodeID || m.persister.outdated() {
			m.Flush()
		}
	}
	return m, nil
}

// flushLoop rewrites the state file at most once per flushInterval, however
// many mutations arrived in between.
func (bn *Model) flushLoop() {
	defer close(bn.flushDone)
	timer := time.NewTimer(flushInterval)
	if !timer.Stop() {
		<-timer.C
	}
	pending := false
	retry := retryFirst
	for {
		select {
		case <-bn.stopFlush:
			return
		case <-bn.dirty:
			if !pending {
				pending = true
				timer.Reset(flushInterval)
			}

		case <-timer.C:
			pending = false
			bn.writeState()
			// A failed save used to wait for the next mutation, so a disk that
			// filled up and was then cleared left a quiet node unsaved until
			// somebody happened to write to it.
			if bn.persister.retryable() {
				timer.Reset(retry)
				retry = min(retry*2, retryLimit)
			} else {
				retry = retryFirst
			}
		}
	}
}

// Close flushes anything outstanding and stops the background writer. It is
// safe to call more than once, and a Model with no persistence ignores it.
func (bn *Model) Close() {
	if bn.persister == nil {
		return
	}
	bn.closeOnce.Do(func() {
		close(bn.stopFlush)
		<-bn.flushDone
		// Unconditional: a doorbell sitting in `dirty` races the stop signal in
		// the loop's select, so "was anything pending?" is not answerable here.
		// One write on shutdown is cheaper than reasoning about that race.
		bn.writeState()
		if h := bn.persister.Health(); h.Error == "" && !h.Pending {
			bn.leaveWriter()
		}
		bn.persister.close()
	})
}

// Flush writes the state file now and waits for it, which is what a clean
// shutdown and a test that restarts a node both need.
func (bn *Model) Flush() {
	if bn.persister == nil {
		return
	}
	bn.writeState()
}

// FlushDurable writes the state file now and reports whether everything
// changed before the call is synced to disk.
//
// Health alone cannot answer that: its Pending flag goes up again the moment
// any other writer touches the store, so under concurrent writes a caller
// whose own data was safely on disk was told it was not.
func (bn *Model) FlushDurable() error {
	if bn.persister == nil {
		return errors.New("persistence is disabled")
	}
	epoch := bn.persister.Epoch()
	bn.writeState()
	return bn.persister.durableSince(epoch)
}

// ErrNotPersistent means that this node keeps nothing on disk.
var ErrNotPersistent = errors.New("this node keeps nothing on disk")

// SaveNow writes everything changed so far and says whether it was synced to disk
// too. Callers that come at the same time share one write.
func (bn *Model) SaveNow() (synced bool, err error) {
	if bn.persister == nil {
		return false, ErrNotPersistent
	}
	epoch := bn.persister.Epoch()
	bn.saveMu.Lock()
	defer bn.saveMu.Unlock()
	written, synced, _ := bn.persister.saved(epoch)
	if !written {
		bn.writeState()
		if written, synced, err = bn.persister.saved(epoch); err == nil && !written {
			err = errors.New("the state is not being saved")
		}
	}
	return synced, err
}

// Nick returns this node's current nickname.
func (bn *Model) Nick() string {
	bn.nickMu.RLock()
	defer bn.nickMu.RUnlock()
	return bn.nodeNick
}

// SetOwnNick renames this node at runtime and reports the previous nickname.
func (bn *Model) SetOwnNick(nick string) string {
	bn.nickMu.Lock()
	defer bn.nickMu.Unlock()
	prev := bn.nodeNick
	bn.nodeNick = nick
	return prev
}

// Persist marks the state dirty. The write itself happens on the flush loop, so
// a burst of mutations — a repair batch, an import, a state sync — costs one
// serialisation of the store rather than one per entry.
func (bn *Model) Persist() {
	if bn.persister == nil {
		return
	}
	bn.persister.MarkDirty()
	select {
	case bn.dirty <- struct{}{}:
	default: // already rung
	}
}

// writeState builds the snapshot and hands it to the persister.
//
// The generation is taken while the snapshot is built, under one lock, so a
// slow write can never land after a newer one: the persister drops any
// generation it has already passed.
func (bn *Model) writeState() {
	bn.persistMu.Lock()
	bn.persistGen++
	gen := bn.persistGen
	epoch := bn.persister.Epoch()
	var state PersistState
	onDisk := bn.persister.disk != nil
	if !onDisk {
		state = bn.Store.State()
	}
	state.NodeID = bn.NodeID
	state.Chat = bn.ChatLog()
	state.ChatSeq = bn.ChatSeq()
	bn.persistMu.Unlock()
	if onDisk {
		bn.persister.SaveDisk(gen, bn.Store, state, epoch)
		return
	}
	bn.persister.SaveAt(gen, state, epoch)
}

func (bn *Model) GetNodes() []string {
	var res []string
	bn.Nodes.Range(func(key, value interface{}) bool {
		res = append(res, key.(string))
		return true
	})
	return res
}

// ValidPeerAddr reports whether addr is a usable host:port. Gossip is
// unauthenticated at the application level — anything a peer says about a third
// party is hearsay — so malformed entries are rejected at the door instead of
// lingering in the node list until eviction.
func ValidPeerAddr(addr string) bool {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return false
	}
	p, err := strconv.Atoi(port)
	if err != nil || p <= 0 || p > 65535 {
		return false
	}
	// An empty host (":3137") is allowed: it is what a node bound to the
	// wildcard address advertises, and it resolves to the loopback interface —
	// which is exactly the local multi-node setup this PoC is usually run in.
	return !strings.ContainsAny(host, " \t\r\n")
}

// NormalizeAddr canonicalises an address for identity comparison, so a node
// listening on ":3137" recognises "127.0.0.1:3137" and "localhost:3137" as
// itself instead of gossiping itself into its own peer list. It is also what
// keeps the topology graph from drawing one peer as two.
func NormalizeAddr(addr string) string {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return addr
	}
	switch host {
	case "", "0.0.0.0", "localhost", "::", "[::]":
		host = "127.0.0.1"
	}
	return net.JoinHostPort(host, port)
}

// IsSelf reports whether addr refers to this node, under either the address it
// binds or the one it advertises. Recognising only the bind address would make
// a node with -advertise add itself as a peer the first time gossip echoed its
// own advertised address back at it.
func (bn *Model) IsSelf(addr string) bool {
	if addr == bn.NodeAddr || addr == bn.AdvertiseAddr {
		return true
	}
	norm := NormalizeAddr(addr)
	return norm == NormalizeAddr(bn.NodeAddr) || norm == NormalizeAddr(bn.AdvertiseAddr)
}

// AddPeer returns true if peer was newly learned.
func (bn *Model) AddPeer(addr string) bool {
	if addr == "" || bn.IsSelf(addr) || !ValidPeerAddr(addr) {
		return false
	}
	bn.lastSeen.Store(addr, time.Now())
	bn.normalized.Store(NormalizeAddr(addr), addr)
	_, loaded := bn.Nodes.LoadOrStore(addr, true)
	return !loaded
}

// HasPeerNormalized reports whether addr — in any spelling — is a known peer.
// It exists for the packet path, which sees the source address the transport
// observed rather than the one the peer advertises.
func (bn *Model) HasPeerNormalized(addr string) bool {
	if _, ok := bn.Nodes.Load(addr); ok {
		return true
	}
	_, ok := bn.normalized.Load(NormalizeAddr(addr))
	return ok
}

func (bn *Model) HasPeer(addr string) bool {
	_, ok := bn.Nodes.Load(addr)
	return ok
}

// TouchPeer records a fresh contact from addr without changing membership.
func (bn *Model) TouchPeer(addr string) {
	if addr == "" || bn.IsSelf(addr) {
		return
	}
	now := time.Now()
	bn.lastSeen.Store(addr, now)
	bn.heard.Store(addr, now)
}

// GossipPeers is the peer list worth passing on: the peers this node has heard
// from itself within window. A peer adopted from gossip and never heard is
// hearsay, and repeating hearsay is how a dead address outlives its owner —
// each node evicts it after the threshold, but re-teaches it to the others
// first, so an address nobody answers from circulates for as long as the
// cluster runs. Found when a phone moved from IPv6 to IPv4: its old address
// was still on every graph, and every send to it failed, minutes later.
func (bn *Model) GossipPeers(window time.Duration) []string {
	cutoff := time.Now().Add(-window)
	var res []string
	bn.Nodes.Range(func(key, value interface{}) bool {
		addr := key.(string)
		if t, ok := bn.heard.Load(addr); ok && t.(time.Time).After(cutoff) {
			res = append(res, addr)
		}
		return true
	})
	return res
}

// RemovePeer drops a peer entirely.
func (bn *Model) RemovePeer(addr string) {
	bn.Nodes.Delete(addr)
	bn.lastSeen.Delete(addr)
	bn.heard.Delete(addr)
	bn.nicks.Delete(addr)
	bn.views.Delete(addr)
	bn.normalized.Delete(NormalizeAddr(addr))
	bn.ids.Range(func(key, value interface{}) bool {
		if value.(idBinding).Addr == addr {
			bn.ids.Delete(key)
		}
		return true
	})
}

// PeerView is the peer list one peer last gossiped, and when.
//
// Keeping it is what makes a cluster graph possible without a byte of extra
// protocol: gossip already carries each node's own view, and the difference
// between "both ends claim this link" and "only one does" is the whole
// diagnostic.
type PeerView struct {
	Peers []string
	At    time.Time
}

// RecordPeerView stores what a peer said its own peer list was.
func (bn *Model) RecordPeerView(from string, peers []string) {
	if from == "" {
		return
	}
	cp := make([]string, len(peers))
	copy(cp, peers)
	bn.views.Store(from, PeerView{Peers: cp, At: time.Now()})
}

// PeerViews returns every gossiped peer list this node has heard.
func (bn *Model) PeerViews() map[string]PeerView {
	out := make(map[string]PeerView)
	bn.views.Range(func(key, value interface{}) bool {
		out[key.(string)] = value.(PeerView)
		return true
	})
	return out
}

// SetNick records the nickname reported by a peer.
func (bn *Model) SetNick(addr, nick string) {
	if addr == "" || nick == "" {
		return
	}
	bn.nicks.Store(addr, nick)
}

// NickOf returns the last-known nick for addr, or "" if unknown.
func (bn *Model) NickOf(addr string) string {
	if v, ok := bn.nicks.Load(addr); ok {
		return v.(string)
	}
	return ""
}

// SetNodeID maps a peer's stable id to its address, so a version stamped with
// that id can be attributed to a nickname.
//
// It also notices when one id is claimed by more than one address. A node id
// is what every version is stamped with, so two nodes sharing one — a copied
// state file, a cloned image, a restored backup — write versions that compare
// equal while holding different values. Neither side is newer, so neither ever
// accepts the other and the two stay split permanently, which is the one
// divergence anti-entropy cannot repair.
func (bn *Model) SetNodeID(id, addr string) {
	if id == "" || addr == "" {
		return
	}
	// A peer announcing this node's own id is the unambiguous case: no
	// address change explains it, so one of the two is running on a copy of
	// this node's identity.
	if id == bn.NodeID && addr != bn.AdvertiseAddr && addr != bn.NodeAddr {
		bn.impostors.Store(addr, true)
	}
	now := time.Now().Unix()
	prev, ok := bn.ids.Load(id)
	if !ok {
		bn.ids.Store(id, idBinding{Addr: addr, At: now})
		return
	}
	b := prev.(idBinding)
	if b.Addr == addr {
		return
	}
	// A node that genuinely moved address rebinds once and then stays put;
	// two nodes sharing an id rebind on every heartbeat either one sends, so
	// the count is what tells the two apart.
	bn.ids.Store(id, idBinding{Addr: addr, Other: b.Addr, Flips: b.Flips + 1, At: now})
}

// AddrOfID resolves a version's node id back to a peer address.
func (bn *Model) AddrOfID(id string) string {
	if v, ok := bn.ids.Load(id); ok {
		return v.(idBinding).Addr
	}
	return ""
}

// idBinding is what this node has seen claim one node id.
type idBinding struct {
	// Addr is the address that claimed it most recently, and Other the one
	// before, where they differ.
	Addr  string
	Other string
	// Flips counts how often the claim moved between addresses.
	Flips uint64
	At    int64
}

// IDConflict is one node id claimed by two different addresses.
type IDConflict struct {
	ID    string   `json:"id"`
	Addrs []string `json:"addrs"`
	Flips uint64   `json:"flips"`
	At    int64    `json:"at"`
}

// Impostors lists every peer address seen announcing this node's own node id,
// sorted. Nothing legitimate produces one: a node generates its id once and
// keeps it, so another address claiming it means a state file was copied.
func (bn *Model) Impostors() []string {
	out := make([]string, 0)
	bn.impostors.Range(func(key, _ interface{}) bool {
		out = append(out, key.(string))
		return true
	})
	sort.Strings(out)
	return out
}

// IDConflicts lists every node id this node has seen claimed by more than one
// address, worst first. A single flip is reported too: it is how a legitimate
// address change looks, and the rule that reads this decides what to say.
func (bn *Model) IDConflicts() []IDConflict {
	out := make([]IDConflict, 0)
	bn.ids.Range(func(key, value interface{}) bool {
		b := value.(idBinding)
		if b.Flips == 0 || b.Other == "" {
			return true
		}
		out = append(out, IDConflict{
			ID: key.(string), Addrs: []string{b.Other, b.Addr}, Flips: b.Flips, At: b.At,
		})
		return true
	})
	sort.Slice(out, func(i, j int) bool {
		if out[i].Flips != out[j].Flips {
			return out[i].Flips > out[j].Flips
		}
		return out[i].ID < out[j].ID
	})
	return out
}

// WriterName renders a version's origin as something a human can read: "you"
// for local writes, the peer's nickname when known, and the raw id otherwise.
func (bn *Model) WriterName(id string) string {
	switch {
	case id == "":
		return "?"
	case id == bn.NodeID:
		return "you"
	}
	addr := bn.AddrOfID(id)
	if addr == "" {
		return short(id)
	}
	if nick := bn.NickOf(addr); nick != "" {
		return nick
	}
	return addr
}

func short(id string) string {
	if len(id) > 8 {
		return id[:8]
	}
	return id
}

// EvictedPeer is the (addr, last-known-nick) pair for a removed peer.
type EvictedPeer struct {
	Addr string
	Nick string
}

// EvictStalePeers removes peers whose last-seen time is older than threshold
// and returns the (addr, nick) of every removed peer.
func (bn *Model) EvictStalePeers(threshold time.Duration) []EvictedPeer {
	now := time.Now()
	var evicted []EvictedPeer
	bn.lastSeen.Range(func(key, value interface{}) bool {
		addr := key.(string)
		ts := value.(time.Time)
		if now.Sub(ts) > threshold {
			nick, member := bn.NickOf(addr), bn.HasPeer(addr)
			bn.RemovePeer(addr)
			// lastSeen covers every sender, member or not. A packet that lands
			// just after its sender's goodbye re-stamps it, and evicting that
			// stamp must not announce a second departure.
			if member {
				evicted = append(evicted, EvictedPeer{Addr: addr, Nick: nick})
			}
		}
		return true
	})
	return evicted
}

// LastSeen reports when a packet last arrived from addr.
func (bn *Model) LastSeen(addr string) (time.Time, bool) {
	if v, ok := bn.lastSeen.Load(addr); ok {
		return v.(time.Time), true
	}
	return time.Time{}, false
}

// ChatSeq reports how many broadcasts this node has sent.
func (bn *Model) ChatSeq() uint64 {
	bn.chatMu.Lock()
	defer bn.chatMu.Unlock()
	return bn.chatSeq
}

// NextChatSeq stamps the next broadcast and remembers it, so a restart with a
// state file continues the author's numbering rather than restarting it —
// which every peer would otherwise read as the whole conversation going
// missing.
func (bn *Model) NextChatSeq() uint64 {
	bn.chatMu.Lock()
	defer bn.chatMu.Unlock()
	bn.chatSeq++
	return bn.chatSeq
}

// CheckChatSeq looks through lines a peer holds for one of this node's own that
// it does not know it said, and starts a new run of numbers if there is one.
// Once is enough, and two nodes sharing an identity would never stop.
func (bn *Model) CheckChatSeq(entries []pb.ChatEntry) {
	bn.chatMu.Lock()
	defer bn.chatMu.Unlock()
	for _, e := range entries {
		if e.Node == bn.NodeID && e.Seq > bn.chatSeq && !bn.chatSkipped {
			bn.chatSeq, bn.chatSkipped = freshStart(max(bn.chatSeq, min(e.Seq, MaxVersionCounter)), time.Now()), true
		}
	}
}

// OwnChat returns this node's own broadcasts with the named sequence numbers,
// and the ones it no longer holds because the ring has moved past them.
//
// Ownership is decided by node id, not address. The id is what the sequence
// numbering belongs to and it outlives a restart; the address does not. A node
// whose address changes under it — a phone losing Wi-Fi falls back to
// advertising loopback and comes back on a different address — would otherwise
// stop recognising every line it had written, and answer a pull for its own
// seq 7 with "gone for good" while that line sat on its own screen. The asker
// then counts it lost, which is the one outcome this whole mechanism exists to
// avoid. Address is kept as a fallback for entries written before the node id
// was carried in a chat entry.
func (bn *Model) OwnChat(self, selfID string, seqs []uint64) (found []pb.ChatEntry, gone []uint64) {
	bn.chatMu.Lock()
	defer bn.chatMu.Unlock()
	bySeq := make(map[uint64]pb.ChatEntry, len(bn.chatLog))
	for _, e := range bn.chatLog {
		if e.Seq == 0 {
			continue
		}
		mine := e.Node == selfID || (e.Node == "" && e.Sender == self)
		if mine {
			bySeq[e.Seq] = e
		}
	}
	for _, s := range seqs {
		if e, ok := bySeq[s]; ok {
			found = append(found, e)
		} else {
			gone = append(gone, s)
		}
	}
	return found, gone
}

// InsertChat places a line that arrived out of order where it belongs, rather
// than at the bottom.
//
// A recovered line is by definition older than what is already on screen —
// appending it would answer "which line did I miss?" by putting the answer
// after the lines that followed it, which reads as a new message rather than a
// repair. Timestamps are per second, so two lines in the same second from the
// same author are separated by their sequence, which is exactly what it is
// for.
func (bn *Model) InsertChat(entry pb.ChatEntry) {
	bn.chatMu.Lock()
	bn.placeChatLocked(entry)
	bn.noteChatLocked(entry)
	bn.trimChatLocked()
	bn.chatMu.Unlock()
	bn.Persist()
}

func (bn *Model) AppendChat(entry pb.ChatEntry) {
	bn.chatMu.Lock()
	bn.chatLog = append(bn.chatLog, entry)
	bn.noteChatLocked(entry)
	bn.trimChatLocked()
	bn.chatMu.Unlock()
	bn.Persist()
}

// ChatLog returns the recent conversation, oldest first; ChatPage has the rest.
func (bn *Model) ChatLog() []pb.ChatEntry {
	bn.chatMu.Lock()
	defer bn.chatMu.Unlock()
	return slices.Clone(bn.chatLog[max(0, len(bn.chatLog)-chatRing):])
}

// PrependChat inserts synced history ahead of the lines already in the log,
// keeping the newest. Used when a joining node receives a peer's chat history:
// the peer's lines come first, then whatever this node logged locally (its own
// "joined" observations) while the state sync was in flight.
func (bn *Model) PrependChat(history []pb.ChatEntry) {
	bn.chatMu.Lock()
	changed := bn.mergeChatLocked(history)
	bn.trimChatLocked()
	bn.chatMu.Unlock()
	if changed {
		bn.Persist()
	}
}

// mergeChatLocked adds what a history has over the log, and says if it did.
func (bn *Model) mergeChatLocked(history []pb.ChatEntry) bool {
	// A snapshot repeats history this node may already hold — a joiner that syncs
	// from two peers is handed the same conversation twice, and asking one peer
	// again is enough on its own. Appending it wholesale showed every line as many
	// times as it had been synced, so take only what the snapshot has over what
	// is already here and put the result back in time order rather than
	// remote-then-local.
	//
	// Counted, not a set. Two identical lines are two things that were said:
	// nothing in a chat entry distinguishes them, so a set keeps one, and
	// saying "ok" twice in the same second used to delete one of them on the
	// next state sync — silently, and from the persisted log.
	held := make(map[pb.ChatEntry]int, len(bn.chatLog))
	for _, e := range bn.chatLog {
		held[e.Bare()]++
	}
	offered := make(map[pb.ChatEntry]int, len(history))
	for _, e := range history {
		offered[e.Bare()]++
	}
	merged := append(make([]pb.ChatEntry, 0, len(bn.chatLog)+len(history)), bn.chatLog...)
	for _, e := range history {
		if b := e.Bare(); offered[b] > held[b] {
			merged = append(merged, e)
			bn.noteChatLocked(e)
			held[b]++
		}
	}
	if len(merged) == len(bn.chatLog) {
		return false
	}
	sort.SliceStable(merged, func(i, j int) bool { return merged[i].TS < merged[j].TS })
	bn.chatLog = merged
	return true
}

// SyncsToDisk reports whether a completed save has reached the disk itself.
func (bn *Model) SyncsToDisk() bool { return bn.persister != nil && bn.persister.syncs() }

func (bn *Model) PersistenceHealth() PersistenceHealth {
	if bn.persister == nil {
		return PersistenceHealth{}
	}
	return bn.persister.Health()
}
