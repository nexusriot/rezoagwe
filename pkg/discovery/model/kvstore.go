package model

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	pb "github.com/nexusriot/rezoagwe/pkg/proto"
)

// historyPerKey bounds the in-memory version history kept for each key. History
// is a debugging aid, not replicated state, so it is neither persisted nor
// synced.
const historyPerKey = 20

// kvEntry is a versioned value. Deleted keys are kept as tombstones (with the
// version of the delete) so a stale set can't resurrect a concurrently-deleted
// key.
type kvEntry struct {
	Value   string     `json:"value"`
	Version pb.Version `json:"version"`
	Deleted bool       `json:"deleted,omitempty"`
	// ExpiresAt is a unix second at which this entry becomes invisible on every
	// replica. Expiry is deterministic, so it needs no replication of its own.
	ExpiresAt int64 `json:"expires_at,omitempty"`
	// DeletedAt is when the tombstone appeared, used only by tombstone GC.
	DeletedAt int64 `json:"deleted_at,omitempty"`
	// Type and the base are those of pb.KVUpdate: set for a mergeable value,
	// whose Value is then its state rather than what a reader is shown.
	Type        string `json:"type,omitempty"`
	BaseCounter uint64 `json:"base_counter,omitempty"`
	BaseNode    string `json:"base_node,omitempty"`
	// By, Sig and Was are those of pb.KVUpdate too.
	By  string `json:"by,omitempty"`
	Sig string `json:"sig,omitempty"`
	Was string `json:"was,omitempty"`

	// sum is sha256 of Value, kept so that a hash of the entry never needs the
	// value itself; zero for an empty one.
	sum [sha256.Size]byte
	// ref is where the disk log last recorded this key. While stale is set that
	// record is out of date and Value is the only copy of the current one.
	ref   valueRef
	stale bool
}

type plainEntry kvEntry

type fileEntry struct {
	plainEntry
	Enc string `json:"enc,omitempty"`
}

// MarshalJSON writes a value that is not text in base64, as pb.KVUpdate does.
func (e kvEntry) MarshalJSON() ([]byte, error) {
	f := fileEntry{plainEntry: plainEntry(e)}
	f.Value, f.Enc = pb.EncodeValue(e.Value)
	return json.Marshal(f)
}

func (e *kvEntry) UnmarshalJSON(data []byte) error {
	var f fileEntry
	if err := json.Unmarshal(data, &f); err != nil {
		return err
	}
	value, err := pb.DecodeValue(f.Value, f.Enc)
	if err != nil {
		return err
	}
	*e = kvEntry(f.plainEntry)
	e.Value = value
	return nil
}

// persisted is the entry without what is derived from it or says where it is.
func (e kvEntry) persisted() kvEntry {
	e.sum, e.ref, e.stale = [sha256.Size]byte{}, valueRef{}, false
	return e
}

// epoch is what entries are first ordered by: the version for an ordinary
// value or a tombstone, and the version it was created over for a typed one.
func (e kvEntry) epoch() pb.Version {
	if e.Type != "" {
		return pb.Version{Counter: e.BaseCounter, Node: e.BaseNode}
	}
	return e.Version
}

// size is the length of the value, wherever it is held.
func (e kvEntry) size() int {
	if e.Value == "" && !e.stale {
		return int(e.ref.n)
	}
	return len(e.Value)
}

// order compares two entries for one key: positive when e supersedes o,
// negative when o supersedes e, zero when neither does — they are the same
// ordinary write, or two states of one typed value that have to be merged.
//
// Epoch first, then type, then the merge. That is a lexicographic product of
// two total orders and a join, so the result does not depend on the order in
// which replicas learn of the entries.
func (e kvEntry) order(o kvEntry) int {
	a, b := e.epoch(), o.epoch()
	switch {
	case a.Newer(b):
		return 1
	case b.Newer(a):
		return -1
	}
	return pb.TypeRank(e.Type) - pb.TypeRank(o.Type)
}

// compare decides what a repair has to do about one advertised entry.
func (e kvEntry) compare(adv pb.KeyVersion) (push, pull bool) {
	o := kvEntry{Version: adv.Version, Type: adv.Type, BaseCounter: adv.BaseCounter, BaseNode: adv.BaseNode}
	switch c := e.order(o); {
	case c > 0:
		return true, false
	case c < 0:
		return false, true
	}
	if e.Type != "" && (!e.Version.Equal(adv.Version) || e.valueHash() != adv.ValueHash) {
		return true, true // each side may hold what the other lacks
	}
	return false, false
}

func (e kvEntry) keyVersion(key string) pb.KeyVersion {
	return pb.KeyVersion{
		Key: key, Version: e.Version, Deleted: e.Deleted, ValueHash: e.valueHash(), ExpiresAt: e.ExpiresAt,
		Type: e.Type, BaseCounter: e.BaseCounter, BaseNode: e.BaseNode,
	}
}

// hashInto writes what two replicas must agree on for a key. Version 2 adds the
// expiry; a typed value adds its type and base to either.
func (e kvEntry) hashInto(h io.Writer, key string, version int) {
	io.WriteString(h, key)
	fmt.Fprintf(h, "\x00%d/%s/%t\x00%s", e.Version.Counter, e.Version.Node, e.Deleted, e.valueHash())
	if version == 2 {
		fmt.Fprintf(h, "\x00%d", e.ExpiresAt)
	}
	if e.Type != "" {
		fmt.Fprintf(h, "\x00%s\x00%d/%s", e.Type, e.BaseCounter, e.BaseNode)
	}
}

func (e kvEntry) treeHash(key string) (out treeHash) {
	h := sha256.New()
	e.hashInto(h, key, 2)
	copy(out[:], h.Sum(nil))
	return out
}

func (e kvEntry) expired(now int64) bool {
	return e.ExpiresAt != 0 && now >= e.ExpiresAt
}

// visible reports whether the entry should be readable at now.
func (e kvEntry) visible(now int64) bool {
	return !e.Deleted && !e.expired(now)
}

// valueHash summarises the value for the consistency check, which compares
// replicas without shipping what they hold.
//
// A tombstone always hashes as empty. Apply stores whatever Value rides along
// with a remote delete, and nothing on the wire guarantees that field is
// cleared, so folding it in would let a harmless difference in an unused field
// read as divergence. What a tombstone means is carried by Deleted.
func (e kvEntry) valueHash() string {
	if e.Deleted || e.sum == ([sha256.Size]byte{}) {
		return ""
	}
	return hex.EncodeToString(e.sum[:])
}

// PersistState is the on-disk form of a node: its identity, the Lamport clock,
// every entry (tombstones included) and the chat ring, so versions, write
// ordering and conversation all survive a restart.
type PersistState struct {
	NodeID  string             `json:"node_id,omitempty"`
	Clock   uint64             `json:"clock"`
	Entries map[string]kvEntry `json:"entries"`
	Chat    pb.ChatLog         `json:"chat,omitempty"`
	// ChatSeq is how many chat broadcasts this node has sent. It is persisted
	// for the same reason the node id is: a restart that began counting again
	// at 1 would make every peer read the whole conversation as a gap.
	ChatSeq uint64 `json:"chat_seq,omitempty"`
}

// Entry is the exported view of a stored key.
type Entry struct {
	Key       string
	Value     string
	Version   pb.Version
	Deleted   bool
	ExpiresAt int64
	// Type is empty for an ordinary value, or "counter", "set" or "map", in which case
	// Value is the total or the elements rather than the replicated state.
	Type string
	// Private says whether the value is stored encrypted, and if this node cannot
	// read it. The value is empty then.
	Private PrivateState
	// Rev tells states of a typed value apart. Merging a peer's state can change
	// the value and leave the version, which is only the newer of the two.
	Rev string
}

// HistoryEntry is one observed version of a key.
type HistoryEntry struct {
	Version pb.Version
	Value   string
	Deleted bool
	Type    string
	Private PrivateState
	// Local distinguishes a write made on this node from one merged in from a
	// peer, which is the first thing you want to know when a value surprises
	// you.
	Local bool
	At    time.Time
}

// Limits bound what a store will hold. Both are off (0) by default.
//
// A limit is a choice to stay up rather than to converge: an update refused for
// size is a deliberate divergence from the peer that sent it, and nothing on
// the wire reports that. Set them only when an unbounded store is the worse
// failure — and set the same values on every replica, or the cluster splits
// along whichever node was configured tightest.
type Limits struct {
	// MaxValueBytes refuses any value longer than this.
	MaxValueBytes int
	// MaxKeys refuses a write that would introduce a new key beyond this many
	// live keys. Updates to keys already held are always allowed, so a full
	// store still converges on the keys it has.
	MaxKeys int
}

// These say why a write was refused; a plain "false" is indistinguishable from
// a failed compare-and-swap, which is how a refused write came to be reported
// to HTTP clients as a 204.
var (
	ErrTooLarge        = errors.New("value exceeds the configured size limit")
	ErrTooManyKeys     = errors.New("store is at its configured key limit")
	ErrVersionMismatch = errors.New("key does not hold the expected version")
	ErrClockExhausted  = errors.New("version counter exhausted")
	// ErrWrongType refuses an operation on a key that holds another type of
	// value. A plain write over a live counter, set or map is refused too: it would
	// discard what every other replica has added, which is what the type is
	// there to prevent. Deleting the key first says that is meant.
	ErrWrongType = errors.New("key holds a value of another type; delete it first")
	// ErrTypedTTL refuses an expiry on a counter, a set or a map.
	ErrTypedTTL = errors.New("a counter, a set or a map cannot expire")
	// ErrImplausibleVersion refuses a remote update whose counter is past
	// MaxVersionCounter. See that constant.
	ErrImplausibleVersion = errors.New("version counter beyond the protocol maximum")
	// ErrUnshippable is not a configured limit but a fact about the protocol:
	// a value this large cannot be replicated by any path. The datagram
	// refuses it on size, the stream refuses the frame, and a state sync
	// builds that same frame — so accepting it would mean storing it here,
	// reporting success, and leaving it on one replica forever with nothing
	// able to repair it. Refusing the write is the only honest answer.
	ErrUnshippable = errors.New("value is too large to replicate to any peer")
	// ErrNotRepresentable refuses a key, or an element of a set, that is not
	// valid UTF-8. Every JSON encoder replaces such bytes with U+FFFD, so the
	// entry would exist under one name here and another on every other replica,
	// and a later delete would tombstone only one of them. A value may hold any
	// bytes: it is written in base64 when it has to be (pb.EncodeValue).
	ErrNotRepresentable = errors.New("not valid UTF-8, so it cannot survive the wire intact")
	// ErrBinaryNotYet refuses a local write of a value that is not text while
	// this node still talks to nodes from before encryption, which would never
	// be sent it.
	ErrBinaryNotYet = errors.New("a binary value cannot be stored while unencrypted nodes are allowed: they could not read it")
)

// representable reports whether a key can cross the wire unchanged.
//
// It is checked on every path, including deletes, because a mangled key
// tombstones something else. Remote updates are checked too, although a JSON
// decoder cannot produce an invalid string: that makes this an invariant of
// the store rather than of whoever remembered to call it.
func representable(key string) error {
	if !utf8.ValidString(key) {
		return fmt.Errorf("key is %w", ErrNotRepresentable)
	}
	return nil
}

// WriteOptions modifies a write. The zero value is an unconditional write with
// no expiry.
type WriteOptions struct {
	ExpectMissing bool // exact absence, including absence of a tombstone (restore guard)
	// AfterCounter stamps explicit repairs after the peer clocks observed before applying.
	AfterCounter uint64
	// ExpectUpdate guards a repair against any change since its preview, including tombstones.
	ExpectUpdate *pb.KVUpdate
	// ExpiresAt is an absolute unix second; 0 means the key never expires.
	ExpiresAt int64
	// Expect turns the write into a compare-and-swap: it only lands if the
	// current version matches. A zero Version requires the key to be absent
	// (or tombstoned/expired) on this replica. It does not coordinate peers.
	Expect *pb.Version
	// Type makes the value a typed state (pb.KVUpdate), installed whole: it
	// replaces what is there instead of merging with it. Restores use it.
	Type string
	// Replace permits a write over a live value of another type.
	Replace bool
}

// KVEventSource says what caused a mutation, which is the first thing a
// watcher wants to know: a local write is this process's own doing, a remote
// one arrived from a peer, and an expiry happened on every replica at once
// without anything being sent.
type KVEventSource string

const (
	KVSourceLocal  KVEventSource = "local"
	KVSourceRemote KVEventSource = "remote"
	KVSourceExpiry KVEventSource = "expiry"
)

// KVEvent is one mutation, as it would be replicated, plus how it arrived.
//
// Tombstone GC deliberately raises nothing. It reclaims a key that has already
// been invisible for as long as the configured age, so an event for it would
// tell a watcher a key was "deleted" long after the delete it is still holding.
type KVEvent struct {
	ID     string        `json:"id,omitempty"`
	Source KVEventSource `json:"source"`
	Update pb.KVUpdate   `json:"update"`
	// View is what a reader of a typed key sees; Update.Value is its state.
	View string `json:"view,omitempty"`
	// Private says that the value is stored encrypted. The store raises events with
	// what it stores; a watcher gets the value, or none if this node cannot read it.
	Private PrivateState `json:"private,omitempty"`
}

// KVStore is a version-aware KV store with last-write-wins merge. Every local
// mutation stamps a per-key pb.Version (a Lamport counter with this node's id
// as tiebreak); an incoming update is applied only when its version is newer
// than the one held.
type KVStore struct {
	// writer is what this store's own counts are recorded under in counters and
	// sets. behind means this node may have published versions it no longer
	// knows of, so the next one it issues has to skip past them; skipped, that
	// it has done so. See writer.go.
	writer  string
	behind  bool
	skipped bool

	mu       sync.RWMutex
	node     string // this node's stable id, used as the version tiebreaker
	clock    uint64 // Lamport counter
	store    map[string]kvEntry
	tree     *keyTree
	index    *keyIndex
	history  map[string][]HistoryEntry
	onChange func()
	onMutate func([]KVEvent)
	limits   Limits
	textOnly bool
	// guard refuses every local write when it returns an error.
	guard func(key string) error
	// bar decides which entries are barred, and barred names those that are. See
	// barred.go.
	bar    func(pb.KVUpdate) bool
	barred map[string]struct{}
	// sign signs what this node writes or merges, or is nil.
	sign func(*pb.KVUpdate)
	// privacy encrypts what is private, or is nil.
	privacy Privacy
	// signers holds each public key once: most entries share a few.
	signers map[string]string

	// pending holds events accepted but not yet delivered; guarded by mu.
	pending []KVEvent
	// emitMu serialises delivery. It is taken before mu, never while holding it.
	emitMu sync.Mutex

	// disk holds values that are not in memory, or is nil when all of them are.
	// dirty names the keys whose latest state it has not recorded.
	disk         *diskLog
	dirty        map[string]struct{}
	historyBytes int

	// now is overridable so expiry and GC can be tested without sleeping.
	now func() time.Time
}

func NewKVStore(node string) *KVStore {
	return &KVStore{
		node:    node,
		writer:  node,
		store:   make(map[string]kvEntry),
		tree:    &keyTree{},
		index:   &keyIndex{},
		history: make(map[string][]HistoryEntry),
		signers: make(map[string]string),
		now:     time.Now,
	}
}

// SetLimits bounds what the store will accept, from a local writer or a peer.
func (kv *KVStore) SetLimits(l Limits) {
	kv.mu.Lock()
	kv.limits = l
	kv.mu.Unlock()
}

// SetTextOnly refuses local writes of binary values (ErrBinaryNotYet).
func (kv *KVStore) SetTextOnly(on bool) {
	kv.mu.Lock()
	kv.textOnly = on
	kv.mu.Unlock()
}

// SetWriteGuard has f asked before every local write; its error refuses it. What
// peers send is not a local write. It is called before the store is in use.
func (kv *KVStore) SetWriteGuard(f func(key string) error) { kv.guard = f }

// SetSigner has f sign every local write, and every merge of two signed states of
// a counter or a set. It is called before the store is in use.
func (kv *KVStore) SetSigner(f func(*pb.KVUpdate)) { kv.sign = f }

func (kv *KVStore) signed(key string, e kvEntry) kvEntry {
	e.By, e.Sig = "", ""
	if kv.sign != nil {
		u := entryUpdate(key, e)
		kv.sign(&u)
		e.By, e.Sig = u.By, u.Sig
	}
	return e
}

func (kv *KVStore) guarded(key string) error {
	if kv.guard == nil {
		return nil
	}
	return kv.guard(key)
}

// Limits reports the configured bounds.
func (kv *KVStore) Limits() Limits {
	kv.mu.RLock()
	defer kv.mu.RUnlock()
	return kv.limits
}

// admitLocked reports why a value of this size for this key cannot be stored.
// Callers hold the lock.
func (kv *KVStore) admitLocked(key, value string, now int64) error {
	// Measured as the value will be written on the wire, not as it sits in
	// memory: a byte the encoder has to escape costs up to six times its own
	// length, and a raw length check would wave such a value through to strand
	// itself.
	//
	// The cheap length test first, because the exact one walks the value and
	// almost every value is nowhere near: six is the worst any single byte can
	// cost (an ASCII control, written \u0001), so nothing shorter than a sixth
	// of the ceiling can exceed it however badly it escapes. That bound is
	// pinned by a test rather than trusted, because it is the encoder's number
	// and not ours.
	//
	if len(value) > pb.MaxReplicableValueBytes/6 &&
		pb.EncodedLen(value) > pb.MaxReplicableValueBytes {
		return ErrUnshippable
	}
	if kv.limits.MaxValueBytes > 0 && len(value) > kv.limits.MaxValueBytes {
		return ErrTooLarge
	}
	if kv.limits.MaxKeys <= 0 {
		return nil
	}
	if e, ok := kv.store[key]; ok && e.visible(now) {
		return nil // already counted; an update never grows the keyspace
	}
	live := 0
	for _, e := range kv.store {
		if e.visible(now) {
			live++
		}
	}
	if live >= kv.limits.MaxKeys {
		return ErrTooManyKeys
	}
	return nil
}

// SetClock replaces the store's time source. Tests use it to drive TTL expiry
// and tombstone GC deterministically.
func (kv *KVStore) SetClock(f func() time.Time) {
	kv.mu.Lock()
	kv.now = f
	kv.mu.Unlock()
}

// SetOnChange registers a callback invoked (outside the lock) after every
// mutation. The callback is what drives persistence; it pulls the state itself
// so the store does not have to know what persistence looks like.
func (kv *KVStore) SetOnChange(f func()) {
	kv.mu.Lock()
	kv.onChange = f
	kv.mu.Unlock()
}

// SetOnMutate registers a callback invoked (outside the lock) with every
// mutation the store accepts, whatever caused it.
//
// It lives here rather than at the six call sites that mutate a store because
// a watch that is assembled by remembering to publish is a watch that is
// complete until the next mutation path is added. Everything that changes an
// entry goes through this file; nothing that changes an entry can miss this.
func (kv *KVStore) SetOnMutate(f func([]KVEvent)) {
	kv.mu.Lock()
	kv.onMutate = f
	kv.mu.Unlock()
}

// queueLocked records an event in the order its mutation was accepted. The
// caller holds kv.mu and calls deliver once it has released it.
func (kv *KVStore) queueLocked(ev KVEvent) {
	if kv.onMutate != nil {
		if ev.Update.Type != "" {
			ev.View = pb.RenderTyped(ev.Update.Type, ev.Update.Value)
		}
		kv.pending = append(kv.pending, ev)
	}
}

// deliver hands every queued event to the mutation callback, in the order the
// store accepted them.
//
// Each mutation used to call the callback itself after unlocking, so two
// concurrent writers could publish in the opposite order to the one the store
// applied: a watcher saw the older value last and kept it. Queueing under the
// store's lock and draining under a second one makes the order the store's.
// By the time a mutation returns its own event has been delivered, whether by
// it or by a writer that drained the queue first.
//
// The callback may read the store but must not mutate it.
func (kv *KVStore) deliver() {
	kv.emitMu.Lock()
	defer kv.emitMu.Unlock()
	kv.mu.Lock()
	f, events := kv.onMutate, kv.pending
	kv.pending = nil
	kv.mu.Unlock()
	if f != nil && len(events) > 0 {
		f(events)
	}
}

func (kv *KVStore) NodeID() string {
	kv.mu.RLock()
	defer kv.mu.RUnlock()
	return kv.node
}

// SetWriter names what this store's counts are recorded under (writer.go).
// behind says that the loaded state may be older than what was published.
func (kv *KVStore) SetWriter(id string, behind bool) {
	kv.mu.Lock()
	defer kv.mu.Unlock()
	kv.writer, kv.behind = id, behind
}

// Writer returns the writer id, whether the store may still be behind what it
// published, and the clock as of the same moment.
func (kv *KVStore) Writer() (id string, behind bool, clock uint64) {
	kv.mu.RLock()
	defer kv.mu.RUnlock()
	return kv.writer, kv.behind, kv.clock
}

// checkWriterLocked retires the writer id if a replica holds counts under it
// that this one does not: they were lost here, and counting on from the older
// number would repeat them.
func (kv *KVStore) checkWriterLocked(in, cur kvEntry) {
	if in.Type == "" || !strings.Contains(in.Value, kv.writer) {
		return
	}
	mine := ""
	if cur.Type == in.Type {
		var ok bool
		if mine, ok = kv.valueOf(cur); !ok {
			return
		}
	}
	if pb.TypedAhead(in.Type, in.Value, mine, kv.writer) {
		kv.writer = newWriterID()
	}
}

// LoadState installs a persisted state without firing onChange (used at
// startup, before the persister is wired).
func (kv *KVStore) LoadState(state PersistState) {
	kv.mu.Lock()
	defer kv.mu.Unlock()
	kv.clock = state.Clock
	kv.store = make(map[string]kvEntry, len(state.Entries))
	kv.tree, kv.index, kv.barred = &keyTree{}, &keyIndex{}, nil
	for k, e := range state.Entries {
		if e.sum == ([sha256.Size]byte{}) {
			e.sum = sumOf(e.Value)
		}
		e.By = kv.signerLocked(e.By)
		kv.store[k] = e
		kv.tree.add(k, e.treeHash(k))
		kv.index.put(k)
	}
}

func (kv *KVStore) signerLocked(by string) string {
	if held, ok := kv.signers[by]; ok || by == "" {
		return held
	}
	if len(kv.signers) >= 1024 {
		clear(kv.signers) // only costs memory
	}
	kv.signers[by] = by
	return by
}

func sumOf(value string) (sum [sha256.Size]byte) {
	if value != "" {
		sum = sha256.Sum256([]byte(value))
	}
	return sum
}

// putLocked installs an entry. Every change to the map goes through here or
// dropLocked, so the tree and the disk log cannot miss one.
func (kv *KVStore) putLocked(key string, e kvEntry) kvEntry {
	e.sum, e.By = sumOf(e.Value), kv.signerLocked(e.By)
	old, had := kv.store[key]
	if !had {
		kv.index.put(key)
	} else if !kv.isBarred(key) {
		kv.tree.remove(key, old.treeHash(key))
	}
	if kv.disk != nil {
		e.ref, e.stale = old.ref, true
		kv.dirty[key] = struct{}{}
	}
	kv.store[key] = e
	if kv.bar != nil && kv.bar(entryUpdate(key, e)) {
		kv.barLocked(key)
	} else {
		delete(kv.barred, key)
		kv.tree.add(key, e.treeHash(key))
	}
	return e
}

func (kv *KVStore) dropLocked(key string) {
	e, ok := kv.store[key]
	if !ok {
		return
	}
	if kv.isBarred(key) {
		delete(kv.barred, key)
	} else {
		kv.tree.remove(key, e.treeHash(key))
	}
	kv.index.drop(key)
	delete(kv.store, key)
	kv.forgetHistoryLocked(key)
	if kv.disk != nil {
		kv.disk.discard(e.ref)
		kv.dirty[key] = struct{}{}
	}
}

// valueOf is an entry's value, read from disk if that is where it is. False
// means the disk could not produce it, which must never be passed on as an
// empty value: at this version, that is a different one.
func (kv *KVStore) valueOf(e kvEntry) (string, bool) {
	if e.stale || e.Value != "" || e.ref.n == 0 {
		return e.Value, true
	}
	v, err := kv.disk.read(e.ref)
	return v, err == nil
}

// updateOf is entryUpdate for an entry whose value may be on disk.
func (kv *KVStore) updateOf(key string, e kvEntry) (pb.KVUpdate, bool) {
	v, ok := kv.valueOf(e)
	e.Value = v
	return entryUpdate(key, e), ok
}

// entryOf is the reader's view of an entry.
func (kv *KVStore) entryOf(key string, e kvEntry) (Entry, bool) {
	v, ok := kv.valueOf(e)
	out := Entry{Key: key, Version: e.Version, ExpiresAt: e.ExpiresAt, Type: e.Type}
	out.Value, out.Private = kv.Reveal(key, e.Type, v)
	if e.Type != "" {
		out.Rev = hex.EncodeToString(e.sum[:8])
	}
	return out, ok
}

// State returns the persistable snapshot of the store.
func (kv *KVStore) State() PersistState {
	kv.mu.RLock()
	defer kv.mu.RUnlock()
	return kv.stateLocked()
}

func (kv *KVStore) stateLocked() PersistState {
	entries := make(map[string]kvEntry, len(kv.store))
	for k, e := range kv.store {
		v, _ := kv.valueOf(e)
		e = e.persisted()
		e.Value = v
		entries[k] = e
	}
	return PersistState{Clock: kv.clock, Entries: entries}
}

// changed captures the callback while holding the lock; callers invoke the
// returned function after unlocking so persistence I/O never blocks writers.
func (kv *KVStore) changed() func() {
	return kv.onChange
}

func (kv *KVStore) recordLocked(key string, e kvEntry, local bool) {
	h := append(kv.history[key], HistoryEntry{
		Version: e.Version,
		Value:   e.Value,
		Deleted: e.Deleted,
		Type:    e.Type,
		Local:   local,
		At:      kv.now(),
	})
	kv.historyBytes += len(e.Value)
	for len(h) > historyPerKey {
		kv.historyBytes -= len(h[0].Value)
		h = h[1:]
	}
	kv.history[key] = h
	// With values on disk, their history would otherwise keep twenty of each in
	// memory. It is a debugging aid, so other keys' is what gives way.
	if kv.disk != nil && kv.historyBytes > diskHistoryBytes {
		for k := range kv.history {
			if k != key {
				kv.forgetHistoryLocked(k)
			}
			if kv.historyBytes <= diskHistoryBytes/2 {
				break
			}
		}
	}
}

func (kv *KVStore) forgetHistoryLocked(key string) {
	for _, h := range kv.history[key] {
		kv.historyBytes -= len(h.Value)
	}
	delete(kv.history, key)
}

// Write records a local set and returns the versioned update to replicate.
// The bool is false only when a compare-and-swap precondition failed.
func (kv *KVStore) Write(key, value string, opt WriteOptions) (pb.KVUpdate, error) {
	return kv.mutate(key, value, false, opt)
}

// Remove records a local tombstone and returns the versioned update to
// replicate.
func (kv *KVStore) Remove(key string, opt WriteOptions) (pb.KVUpdate, error) {
	return kv.mutate(key, "", true, opt)
}

// Set is an unconditional write with no expiry.
func (kv *KVStore) Set(key, value string) pb.KVUpdate {
	u, _ := kv.Write(key, value, WriteOptions{})
	return u
}

// Delete is an unconditional tombstone.
func (kv *KVStore) Delete(key string) pb.KVUpdate {
	u, _ := kv.Remove(key, WriteOptions{})
	return u
}

func (kv *KVStore) mutate(key, value string, remove bool, opt WriteOptions) (pb.KVUpdate, error) {
	if err := kv.guarded(key); err != nil {
		return pb.KVUpdate{}, err
	}
	// Before the lock: this reads nothing the store owns, and a caller handing
	// over bytes that cannot be replicated should not have to wait on writers
	// to be told so.
	if err := representable(key); err != nil {
		return pb.KVUpdate{}, err
	}
	if opt.Type != "" && !remove {
		if opt.ExpiresAt != 0 {
			return pb.KVUpdate{}, ErrTypedTTL
		}
		canonical, err := pb.NormalizeTyped(opt.Type, value)
		if err != nil {
			return pb.KVUpdate{}, err
		}
		value = canonical
	}
	if !remove {
		sealed, err := kv.seal(key, opt.Type, value)
		if err != nil {
			return pb.KVUpdate{}, err
		}
		value = sealed
	}
	kv.mu.Lock()
	now := kv.now().Unix()
	if opt.ExpectMissing {
		if _, ok := kv.store[key]; ok {
			kv.mu.Unlock()
			return pb.KVUpdate{}, ErrVersionMismatch
		}
	}
	if opt.ExpectUpdate != nil {
		cur, ok := kv.store[key]
		expected := opt.ExpectUpdate
		if !ok || !cur.Version.Equal(expected.Version) || cur.Deleted != (expected.Action == pb.KVDelete) || cur.sum != sumOf(expected.Value) || cur.ExpiresAt != expected.ExpiresAt || cur.Type != expected.Type {
			kv.mu.Unlock()
			return pb.KVUpdate{}, ErrVersionMismatch
		}
	}
	if !remove {
		if kv.textOnly && pb.IsBinary(value) {
			kv.mu.Unlock()
			return pb.KVUpdate{}, ErrBinaryNotYet
		}
		if err := kv.admitLocked(key, value, now); err != nil {
			kv.mu.Unlock()
			return pb.KVUpdate{}, err
		}
	}
	if opt.Expect != nil {
		cur, ok := kv.store[key]
		// A caller that expects "absent" is satisfied by a key that is missing,
		// tombstoned or expired — all three read as absent through Get.
		if !ok || !cur.visible(now) {
			if !opt.Expect.Zero() {
				kv.mu.Unlock()
				return pb.KVUpdate{}, ErrVersionMismatch
			}
		} else if !cur.Version.Equal(*opt.Expect) {
			kv.mu.Unlock()
			return pb.KVUpdate{}, ErrVersionMismatch
		}
	}
	if cur, ok := kv.store[key]; ok && !remove && !opt.Replace && cur.Type != opt.Type && cur.Type != "" && cur.visible(now) {
		kv.mu.Unlock()
		return pb.KVUpdate{}, ErrWrongType
	}
	ver, err := kv.tickLocked(opt.AfterCounter)
	if err != nil {
		kv.mu.Unlock()
		return pb.KVUpdate{}, err
	}
	e := kvEntry{Value: value, Version: ver, Deleted: remove, ExpiresAt: opt.ExpiresAt}
	if remove {
		e.Value = ""
		e.ExpiresAt = 0
		e.DeletedAt = now
	} else if opt.Type != "" {
		// Based on this very version, which nothing else has: it outranks every
		// state that exists, and later operations merge with it.
		e.Type, e.BaseCounter, e.BaseNode = opt.Type, ver.Counter, ver.Node
	}
	return kv.commitLocal(key, e), nil
}

// tickLocked issues the next local version, after floor if that is higher.
func (kv *KVStore) tickLocked(floor uint64) (pb.Version, error) {
	next := max(kv.clock, floor)
	if kv.behind {
		next = freshStart(next, kv.now())
		kv.behind, kv.skipped = false, true
	}
	if next >= MaxVersionCounter {
		return pb.Version{}, ErrClockExhausted
	}
	kv.clock = next + 1
	return pb.Version{Counter: kv.clock, Node: kv.node}, nil
}

// commitLocal installs a local write and publishes it. It is entered holding
// kv.mu and releases it.
func (kv *KVStore) commitLocal(key string, e kvEntry) pb.KVUpdate {
	e = kv.putLocked(key, kv.signed(key, e))
	kv.recordLocked(key, e, true)
	u := entryUpdate(key, e)
	kv.queueLocked(KVEvent{Source: KVSourceLocal, Update: u})
	cb := kv.changed()
	kv.mu.Unlock()
	if cb != nil {
		cb()
	}
	kv.deliver()
	return u
}

// Increment adds delta to a counter, creating it at zero.
func (kv *KVStore) Increment(key string, delta int64) (pb.KVUpdate, error) {
	return kv.operate(key, pb.TypeCounter, func(state string) (string, bool, error) {
		next, err := pb.IncrementCounter(state, kv.writer, delta)
		return next, true, err
	})
}

// AddElement adds an element to a set, creating it empty.
func (kv *KVStore) AddElement(key, elem string) (pb.KVUpdate, error) {
	if !pb.ValidElement(elem) {
		return pb.KVUpdate{}, fmt.Errorf("element is %w", ErrNotRepresentable)
	}
	return kv.operate(key, pb.TypeSet, func(state string) (string, bool, error) {
		next, err := pb.AddToSet(state, kv.writer, elem)
		return next, true, err
	})
}

// RemoveElement removes an element from a set. An update with no key means it
// was not there, and nothing changed.
func (kv *KVStore) RemoveElement(key, elem string) (pb.KVUpdate, error) {
	return kv.operate(key, pb.TypeSet, func(state string) (string, bool, error) {
		return pb.RemoveFromSet(state, elem)
	})
}

// SetField gives one field of a map a value, creating the map empty.
func (kv *KVStore) SetField(key, name, value string) (pb.KVUpdate, error) {
	if !pb.ValidElement(name) || !pb.ValidElement(value) {
		return pb.KVUpdate{}, fmt.Errorf("a field and its value are %w", ErrNotRepresentable)
	}
	return kv.operate(key, pb.TypeMap, func(state string) (string, bool, error) {
		next, err := pb.SetField(state, kv.writer, name, value)
		return next, true, err
	})
}

// RemoveField removes one field. An update with no key means it was not there,
// and nothing changed.
func (kv *KVStore) RemoveField(key, name string) (pb.KVUpdate, error) {
	return kv.operate(key, pb.TypeMap, func(state string) (string, bool, error) {
		return pb.RemoveField(state, kv.writer, name)
	})
}

// operate applies one operation to a typed value. The operation reports whether
// it changed anything.
func (kv *KVStore) operate(key, typ string, op func(state string) (string, bool, error)) (pb.KVUpdate, error) {
	if err := kv.guarded(key); err != nil {
		return pb.KVUpdate{}, err
	}
	if err := representable(key); err != nil {
		return pb.KVUpdate{}, err
	}
	if _, err := kv.seal(key, typ, ""); err != nil {
		return pb.KVUpdate{}, err
	}
	kv.mu.Lock()
	now := kv.now().Unix()
	cur, ok := kv.store[key]
	e := kvEntry{Type: typ}
	state := ""
	switch {
	case ok && cur.visible(now) && cur.Type != typ:
		kv.mu.Unlock()
		return pb.KVUpdate{}, ErrWrongType
	case ok && cur.visible(now):
		e.BaseCounter, e.BaseNode = cur.BaseCounter, cur.BaseNode
		if state, ok = kv.valueOf(cur); !ok {
			kv.mu.Unlock()
			return pb.KVUpdate{}, ErrUnreadable
		}
	case ok:
		// Over a tombstone: based on it, so that replicas which have both seen
		// the delete start the same new value.
		base := cur.epoch()
		e.BaseCounter, e.BaseNode = base.Counter, base.Node
	}
	next, changed, err := op(state)
	if err == nil && changed {
		err = kv.admitLocked(key, next, now)
	}
	if err != nil || !changed {
		kv.mu.Unlock()
		return pb.KVUpdate{}, err
	}
	if e.Version, err = kv.tickLocked(0); err != nil {
		kv.mu.Unlock()
		return pb.KVUpdate{}, err
	}
	e.Value = next
	return kv.commitLocal(key, e), nil
}

// MaxVersionCounter is the largest Lamport counter any replica will accept or
// issue: 2^53-1, the largest integer the JavaScript port can hold exactly.
//
// The clock advances past every counter it sees, so without a ceiling one
// update carrying MaxUint64 — even one then refused for size — left the clock
// exhausted and every later local write failing with ErrClockExhausted. The
// clock is persisted and the entry spreads by anti-entropy, so one packet
// disabled writes on every replica, across restarts. No real cluster comes
// near 2^53 writes; a counter past it is a fault or an attack, and refusing it
// costs nothing legitimate.
const MaxVersionCounter = 1<<53 - 1

// Apply merges a remote update under last-write-wins and reports whether it
// changed local state. The Lamport clock is advanced past any counter seen so
// this node's later writes sort after it.
func (kv *KVStore) Apply(u pb.KVUpdate) bool {
	applied, _ := kv.ApplyWithReason(u)
	return applied
}

// ApplyWithReason is Apply, and additionally says why an update did not land.
//
// A bare bool collapses two outcomes that need opposite responses. "Not
// newer" is the ordinary result of last-write-wins and means the cluster is
// working; a refusal from admitLocked means this node will not hold the entry
// at all, so it can never converge with the peer that sent it and an operator
// has to raise a limit or free a key. Callers that reported both as "stale"
// counted a store at its limit as healthy, which is the one state where the
// counters most need to say otherwise.
//
// A nil error with applied=false is the genuinely-stale case.
func (kv *KVStore) ApplyWithReason(u pb.KVUpdate) (bool, error) {
	if err := representable(u.Key); err != nil {
		return false, err
	}
	if u.Version.Counter > MaxVersionCounter || u.BaseCounter > MaxVersionCounter {
		return false, ErrImplausibleVersion
	}
	if u.Type != "" && u.Action == pb.KVDelete {
		u.Type, u.BaseCounter, u.BaseNode = "", 0, "" // a tombstone has no type
	}
	if u.Type != "" {
		canonical, err := pb.NormalizeTyped(u.Type, u.Value)
		if err != nil {
			return false, err
		}
		u.Value, u.ExpiresAt, u.DeletedAt = canonical, 0, 0
	}
	kv.mu.Lock()
	if u.Version.Counter > kv.clock {
		// Its own write, and one it does not know of. Once is enough: the skip
		// clears whatever else is still to come back, and two nodes sharing an
		// identity would set each other off without end.
		if u.Version.Node == kv.node && !kv.skipped {
			kv.behind = true
		}
		kv.clock = u.Version.Counter
	}
	// Staleness first: an update that lost the race would not have been stored
	// whatever its size, so calling it refused reports a divergence that does
	// not exist. A refusal means "newer than what is here, and still not held".
	e := kvEntry{
		Value:       u.Value,
		Version:     u.Version,
		Deleted:     u.Action == pb.KVDelete,
		ExpiresAt:   u.ExpiresAt,
		DeletedAt:   u.DeletedAt,
		Type:        u.Type,
		BaseCounter: u.BaseCounter,
		BaseNode:    u.BaseNode,
		By:          u.By,
		Sig:         u.Sig,
		Was:         u.Was,
	}
	joined := false
	if cur, ok := kv.store[u.Key]; ok && !kv.isBarred(u.Key) {
		c := e.order(cur)
		if c >= 0 {
			kv.checkWriterLocked(e, cur)
		}
		if c == 0 && e.Type != "" {
			in := e
			var err error
			if e, err = kv.mergeLocked(cur, e); err != nil {
				kv.mu.Unlock()
				return false, err
			}
			if !e.Version.Equal(cur.Version) || sumOf(e.Value) != cur.sum {
				c = 1
				if e.Value != in.Value || !e.Version.Equal(in.Version) {
					// Nobody has signed this. If both parts were, this node does.
					if e.By, e.Sig = "", ""; cur.Sig != "" && in.Sig != "" {
						e, joined = kv.signed(u.Key, e), true
					}
				}
			}
		}
		if c <= 0 {
			kv.mu.Unlock()
			return false, nil
		}
	} else {
		kv.checkWriterLocked(e, kvEntry{})
	}
	if !e.Deleted {
		if err := kv.admitLocked(u.Key, e.Value, kv.now().Unix()); err != nil {
			kv.mu.Unlock()
			return false, err
		}
	}
	if e.Deleted && e.DeletedAt == 0 {
		e.DeletedAt = kv.now().Unix()
	}
	e = kv.putLocked(u.Key, e)
	if joined {
		// Every node that may write the key makes the same of the same two parts,
		// and signs that, so this one agrees with them although it may not.
		kv.unbarLocked(u.Key)
	}
	kv.recordLocked(u.Key, e, false)
	kv.queueLocked(KVEvent{Source: KVSourceRemote, Update: entryUpdate(u.Key, e)})
	cb := kv.changed()
	kv.mu.Unlock()
	if cb != nil {
		cb()
	}
	kv.deliver()
	return true, nil
}

// mergeLocked joins two states of one typed value. The result carries the newer
// of the two versions, so replicas that have merged the same states hold the
// same entry whichever order they did it in.
func (kv *KVStore) mergeLocked(cur, in kvEntry) (kvEntry, error) {
	mine, ok := kv.valueOf(cur)
	if !ok {
		return in, ErrUnreadable
	}
	merged, err := pb.MergeTyped(in.Type, mine, in.Value)
	if err != nil {
		return in, err
	}
	in.Value = merged
	if cur.Version.Newer(in.Version) {
		in.Version = cur.Version
	}
	return in, nil
}

func (kv *KVStore) Get(key string) (string, bool) {
	kv.mu.RLock()
	defer kv.mu.RUnlock()
	e, ok := kv.store[key]
	if !ok || !e.visible(kv.now().Unix()) {
		return "", false
	}
	view, ok := kv.entryOf(key, e)
	return view.Value, ok
}

// GetEntry returns the full entry for a key, which callers need to build a
// compare-and-swap precondition.
func (kv *KVStore) GetEntry(key string) (Entry, bool) {
	kv.mu.RLock()
	defer kv.mu.RUnlock()
	e, ok := kv.store[key]
	if !ok || !e.visible(kv.now().Unix()) {
		return Entry{}, false
	}
	return kv.entryOf(key, e)
}

// Snapshot returns a copy of the live (non-tombstoned, non-expired) values.
func (kv *KVStore) Snapshot() map[string]string {
	kv.mu.RLock()
	defer kv.mu.RUnlock()
	now := kv.now().Unix()
	out := make(map[string]string, len(kv.store))
	for k, e := range kv.store {
		if e.visible(now) {
			if view, ok := kv.entryOf(k, e); ok {
				out[k] = view.Value
			}
		}
	}
	return out
}

// Entries returns every live key with its version and expiry, sorted by key.
func (kv *KVStore) Entries() []Entry {
	kv.mu.RLock()
	defer kv.mu.RUnlock()
	now := kv.now().Unix()
	out := make([]Entry, 0, len(kv.store))
	for _, k := range kv.index.keys() {
		e := kv.store[k]
		if !e.visible(now) {
			continue
		}
		if view, ok := kv.entryOf(k, e); ok {
			out = append(out, view)
		}
	}
	return out
}

// Updates returns every entry (tombstones included) as versioned updates, for
// shipping a full snapshot to a joining peer to merge.
func (kv *KVStore) Updates() []pb.KVUpdate {
	kv.mu.RLock()
	defer kv.mu.RUnlock()
	out := make([]pb.KVUpdate, 0, len(kv.store))
	for _, k := range kv.index.keys() {
		if u, ok := kv.updateOf(k, kv.store[k]); ok {
			out = append(out, u)
		}
	}
	return out
}

// UpdatesBeyond is Updates without the entries a joiner already holds, going by
// its tree summary (TreeSummary). A summary it cannot read excludes nothing.
func (kv *KVStore) UpdatesBeyond(summary string) []pb.KVUpdate {
	theirs, depth, ok := parseTreeSummary(summary)
	if !ok {
		return kv.Updates()
	}
	kv.mu.RLock()
	defer kv.mu.RUnlock()
	var out []pb.KVUpdate
	kv.beyondLocked(theirs, depth, func(k string) {
		if u, ok := kv.updateOf(k, kv.store[k]); ok {
			out = append(out, u)
		}
	})
	sort.Slice(out, func(i, j int) bool { return out[i].Key < out[j].Key })
	return out
}

// beyondLocked visits the keys under every branch that differs from a summary.
func (kv *KVStore) beyondLocked(theirs []treeHash, depth int, f func(key string)) {
	for pos, h := range theirs {
		if kv.tree.hash[levelStart(depth)+pos] != h {
			kv.tree.each(fmt.Sprintf("%0*x", depth, pos), f)
		}
	}
}

// UpdatesFor returns updates for the named keys that this node actually holds,
// which is how a pull request is answered.
func (kv *KVStore) UpdatesFor(keys []string) []pb.KVUpdate {
	kv.mu.RLock()
	defer kv.mu.RUnlock()
	out := make([]pb.KVUpdate, 0, len(keys))
	for _, k := range keys {
		if e, ok := kv.store[k]; ok {
			if u, ok := kv.updateOf(k, e); ok {
				out = append(out, u)
			}
		}
	}
	return out
}

func entryUpdate(key string, e kvEntry) pb.KVUpdate {
	action := pb.KVSet
	if e.Deleted {
		action = pb.KVDelete
	}
	return pb.KVUpdate{
		Action:    action,
		Key:       key,
		Value:     e.Value,
		Version:   e.Version,
		ExpiresAt: e.ExpiresAt,
		DeletedAt: e.DeletedAt,

		Type:        e.Type,
		BaseCounter: e.BaseCounter,
		BaseNode:    e.BaseNode,

		By:  e.By,
		Sig: e.Sig,
		Was: e.Was,
	}
}

// Wants reports whether an update would change anything here, so that one that
// would not need not be checked. A counter past the clock is a change as well.
func (kv *KVStore) Wants(u pb.KVUpdate) bool {
	kv.mu.RLock()
	defer kv.mu.RUnlock()
	if u.Version.Counter > kv.clock {
		return true
	}
	cur, ok := kv.store[u.Key]
	if !ok || kv.isBarred(u.Key) {
		return true
	}
	e := kvEntry{Version: u.Version, Type: u.Type, BaseCounter: u.BaseCounter, BaseNode: u.BaseNode}
	if u.Action == pb.KVDelete {
		e.Type, e.BaseCounter, e.BaseNode = "", 0, ""
	}
	c := e.order(cur)
	return c > 0 || c == 0 && e.Type != "" && (!e.Version.Equal(cur.Version) || sumOf(u.Value) != cur.sum)
}

// What a store has for an update.
type Holding int

const (
	HoldsNot   Holding = iota // nothing, or something older
	HoldsIt                   // the update, or a merge with it
	HoldsOther                // something newer
)

// Holds compares an update with what is stored.
func (kv *KVStore) Holds(u pb.KVUpdate) Holding {
	kv.mu.RLock()
	defer kv.mu.RUnlock()
	cur, ok := kv.store[u.Key]
	if !ok {
		return HoldsNot
	}
	e := kvEntry{Value: u.Value, Version: u.Version, Deleted: u.Action == pb.KVDelete, Type: u.Type, BaseCounter: u.BaseCounter, BaseNode: u.BaseNode}
	switch c := cur.order(e); {
	case c > 0:
		return HoldsOther
	case c < 0:
		return HoldsNot
	case e.Type != "":
		if mine, ok := kv.valueOf(cur); ok {
			if merged, err := pb.MergeTyped(e.Type, mine, e.Value); err == nil && merged == mine {
				return HoldsIt
			}
		}
		return HoldsNot
	case cur.Deleted != e.Deleted || !e.Deleted && cur.sum != sumOf(e.Value):
		return HoldsNot
	}
	return HoldsIt
}

// Unlike lists the keys whose entry fails a check, sorted, tombstones included.
// The check is not given the value.
func (kv *KVStore) Unlike(check func(pb.KVUpdate) bool) []string {
	kv.mu.RLock()
	defer kv.mu.RUnlock()
	var out []string
	for k, e := range kv.store {
		if !check(entryUpdate(k, e)) {
			out = append(out, k)
		}
	}
	sort.Strings(out)
	return out
}

// Vouch signs an entry as this node's, under a new version, if it still has the
// one given. Unlike a rewrite it keeps the base of a counter or a set, so that
// operations made elsewhere at the same time are not lost.
func (kv *KVStore) Vouch(key string, expect pb.Version) (pb.KVUpdate, error) {
	if err := kv.guarded(key); err != nil {
		return pb.KVUpdate{}, err
	}
	kv.mu.Lock()
	e, ok := kv.store[key]
	if !ok || !e.Version.Equal(expect) {
		kv.mu.Unlock()
		return pb.KVUpdate{}, ErrVersionMismatch
	}
	value, ok := kv.valueOf(e)
	if !ok {
		kv.mu.Unlock()
		return pb.KVUpdate{}, ErrUnreadable
	}
	ver, err := kv.tickLocked(0)
	if err != nil {
		kv.mu.Unlock()
		return pb.KVUpdate{}, err
	}
	e = e.persisted()
	e.Value, e.Version, e.Was = value, ver, ""
	if e.Deleted {
		e.Value, e.ExpiresAt = "", 0
		if e.DeletedAt == 0 {
			e.DeletedAt = kv.now().Unix()
		}
	}
	return kv.commitLocal(key, e), nil
}

// Digest is the exchange for peers older than the tree (tree.go), which are
// also the peers that cannot hold a typed value, so typed keys are left out.
//
// It advertises what this node holds for up to limit keys starting after
// the cursor, and returns the key range (lo, hi) the digest covers — lo and hi
// both exclusive. An empty hi means the digest reaches the end of the keyspace,
// and the caller should restart its cursor.
//
// The range is the point of the whole exchange: without it the receiver could
// not tell "the sender has nothing for this key" from "the key was outside
// this batch", and keys missing entirely from the sender would never be
// repaired.
func (kv *KVStore) Digest(after string, limit int) pb.Digest {
	kv.mu.RLock()
	defer kv.mu.RUnlock()
	keys := make([]string, 0, len(kv.store))
	for k, e := range kv.store {
		if (k > after || after == "") && e.Type == "" && !kv.isBarred(k) {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)

	d := pb.Digest{Lo: after}
	if len(keys) > limit {
		keys = keys[:limit]
		// hi is exclusive, so the next batch starts exactly where this stops.
		d.Hi = keys[len(keys)-1] + "\x00"
	}
	for _, k := range keys {
		e := kv.store[k]
		d.Entries = append(d.Entries, pb.KeyVersion{Key: k, Version: e.Version, Deleted: e.Deleted})
	}
	return d
}

// inDigestRange reports whether key falls in the range a digest covers. Lo is
// exclusive because it is the sender's cursor — the last key it already
// advertised in the previous round.
func inDigestRange(key, lo, hi string) bool {
	if lo != "" && key <= lo {
		return false
	}
	return hi == "" || key < hi
}

// Reconcile compares a peer's digest against local state and returns what to
// push back (entries where this node is newer, or that the peer is missing
// entirely) and what to pull (entries where the peer is newer, or that this
// node has never seen).
func (kv *KVStore) Reconcile(d pb.Digest, maxPush, maxPull int) (push []pb.KVUpdate, pull []string) {
	kv.mu.RLock()
	defer kv.mu.RUnlock()

	seen := make(map[string]struct{}, len(d.Entries))
	for _, adv := range d.Entries {
		seen[adv.Key] = struct{}{}
		local, ok := kv.store[adv.Key]
		if !ok || kv.isBarred(adv.Key) {
			pull = append(pull, adv.Key)
			continue
		}
		give, take := local.compare(adv)
		if give && local.Type == "" {
			if u, ok := kv.updateOf(adv.Key, local); ok {
				push = append(push, u)
			}
		}
		if take {
			pull = append(pull, adv.Key)
		}
	}
	for k, e := range kv.store {
		if _, ok := seen[k]; ok {
			continue
		}
		if e.Type == "" && !kv.isBarred(k) && inDigestRange(k, d.Lo, d.Hi) {
			if u, ok := kv.updateOf(k, e); ok {
				push = append(push, u)
			}
		}
	}
	sort.Slice(push, func(i, j int) bool { return push[i].Key < push[j].Key })
	sort.Strings(pull)
	if len(push) > maxPush {
		push = push[:maxPush]
	}
	if len(pull) > maxPull {
		pull = pull[:maxPull]
	}
	return push, pull
}

// Fingerprint summarises the whole store as a fixed set of bucket digests.
//
// A key's bucket comes from the hash of its **name alone**, and what is folded
// into that bucket is the hash of the whole entry. Both halves matter:
//
//   - Bucketing on the name means a key stays in the same bucket however its
//     value changes, so a bucket that differs names a stable region of the
//     keyspace — which is the only thing that makes "they differ in bucket 7"
//     more useful than "they differ". Bucketing on the whole entry (as this
//     did first) relocates a key whenever it is written, so a single stale
//     value lights up two buckets and neither corresponds to anything.
//   - Folding with XOR means a bucket does not depend on the order entries were
//     learned in, so two replicas that took the same writes by different routes
//     agree.
//
// Tombstones are included: two replicas that disagree about whether a key is
// deleted have diverged just as much as two that disagree about its value.
func (kv *KVStore) Fingerprint(buckets int) pb.FingerprintReply {
	return kv.FingerprintVersion(buckets, 0)
}

// FingerprintVersion preserves legacy digests unless version 2 is requested.
func (kv *KVStore) FingerprintVersion(buckets, version int) pb.FingerprintReply {
	if buckets <= 0 {
		buckets = pb.FingerprintBuckets
	}
	kv.mu.RLock()
	defer kv.mu.RUnlock()

	folds := make([][sha256.Size]byte, buckets)
	keys, tombstones := 0, 0
	now := kv.now().Unix()
	for k, e := range kv.store {
		if e.Deleted {
			tombstones++
		} else if e.visible(now) {
			keys++
		}
		idx := bucketOf(k, buckets)

		h := sha256.New()
		e.hashInto(h, k, version)
		var sum [sha256.Size]byte
		copy(sum[:], h.Sum(nil))

		for i := range folds[idx] {
			folds[idx][i] ^= sum[i]
		}
	}

	out := make([]string, buckets)
	for i, f := range folds {
		out[i] = hex.EncodeToString(f[:])
	}
	return pb.FingerprintReply{
		Keys:       keys,
		Tombstones: tombstones,
		Clock:      kv.clock,
		Buckets:    out,
	}
}

// bucketOf is which bucket a key name folds into. The one definition, so a
// digest and a listing can never disagree about where a key lives.
func bucketOf(key string, buckets int) int {
	nameHash := sha256.Sum256([]byte(key))
	return int(binary.BigEndian.Uint32(nameHash[:4]) % uint32(buckets))
}

// BucketEntries lists what this store holds in the named buckets, sorted by
// key, tombstones included.
//
// This is the second half of a consistency check: the digests say which
// sixteenth of the keyspace two replicas disagree about, and this says which
// keys. Bounded by the buckets asked for, so naming the divergence costs a
// slice of the store rather than all of it — a check that had to ship the
// whole keyspace to be useful would not be run.
func (kv *KVStore) BucketEntries(buckets int, want []int) []pb.KeyVersion {
	if buckets <= 0 {
		buckets = pb.FingerprintBuckets
	}
	if len(want) == 0 {
		return nil
	}
	wanted := make(map[int]bool, len(want))
	for _, b := range want {
		wanted[b] = true
	}

	kv.mu.RLock()
	out := make([]pb.KeyVersion, 0, 16)
	for k, e := range kv.store {
		if !wanted[bucketOf(k, buckets)] {
			continue
		}
		out = append(out, e.keyVersion(k))
	}
	kv.mu.RUnlock()

	sortKeyVersions(out)
	return out
}

func sortKeyVersions(v []pb.KeyVersion) {
	sort.Slice(v, func(i, j int) bool { return v[i].Key < v[j].Key })
}

// History returns the recorded versions of a key, oldest first.
func (kv *KVStore) History(key string) []HistoryEntry {
	kv.mu.RLock()
	defer kv.mu.RUnlock()
	h := kv.history[key]
	out := make([]HistoryEntry, len(h))
	copy(out, h)
	for i := range out {
		out[i].Value, out[i].Private = kv.Reveal(key, out[i].Type, out[i].Value)
	}
	return out
}

// SweepExpired converts entries whose TTL has passed into tombstones, keeping
// each entry's existing version.
//
// Keeping the version is what makes expiry safe: bumping the Lamport clock here
// would let a sweep outrank a concurrent legitimate write to the same key, and
// every replica sweeps independently. Since expiry is deterministic, replicas
// reach the same state without exchanging a single message.
func (kv *KVStore) SweepExpired() int {
	kv.mu.Lock()
	now := kv.now().Unix()
	n := 0
	for k, e := range kv.store {
		if e.Deleted || !e.expired(now) {
			continue
		}
		if e.Sig != "" {
			e.Was = e.valueHash()
		}
		e.Deleted = true
		e.Value = ""
		e.DeletedAt = now
		e = kv.putLocked(k, e)
		n++
		kv.queueLocked(KVEvent{Source: KVSourceExpiry, Update: entryUpdate(k, e)})
	}
	var cb func()
	if n > 0 {
		cb = kv.changed()
	}
	kv.mu.Unlock()
	if cb != nil {
		cb()
	}
	kv.deliver()
	return n
}

// GCTombstones drops tombstones older than the given age.
//
// This is the one operation that can resurrect a key: a peer that never saw the
// delete and still holds the old value will re-push it after the tombstone is
// gone. Anti-entropy makes that unlikely rather than impossible, so the default
// age is long — it has to exceed the longest partition you expect to heal.
func (kv *KVStore) GCTombstones(olderThan time.Duration) int {
	if olderThan <= 0 {
		return 0
	}
	kv.mu.Lock()
	cutoff := kv.now().Add(-olderThan).Unix()
	n := 0
	for k, e := range kv.store {
		if e.Deleted && e.DeletedAt != 0 && e.DeletedAt < cutoff {
			kv.dropLocked(k)
			n++
		}
	}
	var cb func()
	if n > 0 {
		cb = kv.changed()
	}
	kv.mu.Unlock()
	if cb != nil {
		cb()
	}
	return n
}

// Len reports the number of live keys.
func (kv *KVStore) Len() int {
	kv.mu.RLock()
	defer kv.mu.RUnlock()
	now := kv.now().Unix()
	n := 0
	for _, e := range kv.store {
		if e.visible(now) {
			n++
		}
	}
	return n
}

// Clock reports the Lamport counter, which is the one number that says whether
// a node is keeping up with the writes around it.
func (kv *KVStore) Clock() uint64 {
	kv.mu.RLock()
	defer kv.mu.RUnlock()
	return kv.clock
}

// ValueBytes totals the live values held, which is the store's real footprint
// rather than its key count.
func (kv *KVStore) ValueBytes() int {
	kv.mu.RLock()
	defer kv.mu.RUnlock()
	now := kv.now().Unix()
	n := 0
	for _, e := range kv.store {
		if e.visible(now) {
			n += e.size()
		}
	}
	return n
}

// Tombstones reports how many tombstones are being retained.
func (kv *KVStore) Tombstones() int {
	kv.mu.RLock()
	defer kv.mu.RUnlock()
	n := 0
	for _, e := range kv.store {
		if e.Deleted {
			n++
		}
	}
	return n
}
