package model

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"os"
	"path/filepath"
	"sync"
	"time"

	log "github.com/sirupsen/logrus"

	pb "github.com/nexusriot/rezoagwe/pkg/proto"
	"github.com/nexusriot/rezoagwe/pkg/vault"
)

// Disk-backed storage: an append-only log of records in numbered segments.
// Keys, versions and hashes stay in memory; values above inlineValueBytes are
// read back when somebody asks for them. A flush appends what changed instead
// of rewriting the store, so both the memory and the write cost stop following
// the size of the data.
//
//	record  = length(4) crc32c(4) payload
//	payload = metaLength(4) meta(JSON) value
//
// An encrypted segment begins with the header that names its key, and each of
// its records holds
//
//	payload = sealedMark(4) nonce box
//
// with the payload above in the box. Every segment is one or the other. When the
// key changes, new segments use the new one and the old are compacted away.
//
// Later records win. Space is reclaimed from the oldest segment forward, which
// is what makes it safe to forget a removal: nothing older is left for it to
// be hiding.
const (
	inlineValueBytes = 64
	diskHistoryBytes = 16 << 20
	recordHeader     = 8
	// maxRecordBytes only has to exceed any legitimate record: a length beyond
	// it is damage, not data.
	maxRecordBytes = 2 * pb.MaxFrameBytes
)

// Variables so that tests can exercise rotation without writing gigabytes.
var (
	segmentBytes    int64 = 64 << 20
	compactMinBytes int64 = 32 << 20
)

// ErrUnreadable means a value could not be read back from the disk log.
var ErrUnreadable = errors.New("value could not be read from disk")

var castagnoli = crc32.MakeTable(crc32.Castagnoli)

// valueRef locates the record a key was last written in; seg 0 is "none".
type valueRef struct {
	seg uint32
	rec uint32 // whole record, header included
	at  int64  // record start
	off int64  // value start, unless it is encrypted
	n   uint32 // value length
	crc uint32 // of the value alone, checked on every read
}

type recordMeta struct {
	Kind string   `json:"t"` // e: entry, d: removal, m: identity and clock, c: chat
	Key  string   `json:"k,omitempty"`
	E    *kvEntry `json:"e,omitempty"`
	Hash string   `json:"h,omitempty"`

	NodeID  string     `json:"node_id,omitempty"`
	Clock   uint64     `json:"clock,omitempty"`
	ChatSeq uint64     `json:"chat_seq,omitempty"`
	Chat    pb.ChatLog `json:"chat,omitempty"`
}

type diskLog struct {
	dir   string
	vault *vault.Vault

	// mu guards the maps, not the files: appends are serialised by the
	// persister, and reads use ReadAt.
	mu    sync.RWMutex
	files map[uint32]*os.File
	keys  map[uint32]*vault.Key // nil for a segment that is not encrypted
	sizes map[uint32]int64
	dead  map[uint32]int64
	// active is the segment being appended to.
	active uint32

	lastMeta, lastChat string
	metaRef, chatRef   valueRef

	// readErr is the first failure to read a value back.
	readErr error

	// setAside is the copy made before damage was cut out while opening.
	setAside string
}

// sealedMark is where an unencrypted payload has a length, and larger than any.
var sealedMark = []byte{0xe3, 'r', 'z', 'g'}

// recordsAt is where the records of a segment begin.
func recordsAt(key *vault.Key) int64 {
	if key == nil {
		return 0
	}
	return int64(vault.HeaderLen)
}

// decodePayload takes the payload of a record apart.
func decodePayload(payload []byte, key *vault.Key) (m recordMeta, value []byte, err error) {
	if key != nil {
		if !bytes.HasPrefix(payload, sealedMark) {
			return m, nil, errors.New("not encrypted, in an encrypted segment")
		}
		if payload, err = key.Open(vault.Segment, payload[len(sealedMark):]); err != nil {
			return m, nil, err
		}
	}
	if len(payload) < 4 || 4+int64(binary.BigEndian.Uint32(payload)) > int64(len(payload)) {
		return m, nil, errors.New("implausible metadata length")
	}
	end := 4 + int64(binary.BigEndian.Uint32(payload))
	err = json.Unmarshal(payload[4:end], &m)
	return m, payload[end:], err
}

func segmentPath(dir string, seg uint32) string {
	return filepath.Join(dir, fmt.Sprintf("%08d.log", seg))
}

// openDiskLog opens a log and returns the state it records. When anything has to
// be left out it calls distrust first: a crash in the middle must not
// leave a log that looks whole with a file that vouches for it (writer.go).
func openDiskLog(dir string, v *vault.Vault, distrust func() error) (*diskLog, PersistState, error) {
	d := &diskLog{dir: dir, vault: v, keys: map[uint32]*vault.Key{}, files: map[uint32]*os.File{}, sizes: map[uint32]int64{}, dead: map[uint32]int64{}}
	state := PersistState{Entries: map[string]kvEntry{}}
	segs, err := listSegments(dir)
	if err != nil {
		return nil, state, err
	}
	for i, seg := range segs {
		if err := d.replaySegment(seg, i == len(segs)-1, &state, distrust); err != nil {
			d.close()
			if !errors.Is(err, errHole) {
				return nil, state, err
			}
			if err := distrust(); err != nil {
				return nil, state, err
			}
			aside, err := cutDamage(dir, segs, d.keys[seg])
			if err != nil {
				return nil, state, fmt.Errorf("%s is damaged, and could not be set aside: %w", segmentPath(dir, seg), err)
			}
			d, state, err := openDiskLog(dir, v, distrust) // every record is intact now
			if d != nil {
				d.setAside = aside
			}
			return d, state, err
		}
	}
	// Nothing may be added to a segment that is not stored the way it would be now.
	if len(segs) == 0 || !v.Current(d.keys[d.active]) {
		if err := d.roll(); err != nil {
			d.close()
			return nil, state, err
		}
	}
	return d, state, nil
}

func (d *diskLog) replaySegment(seg uint32, last bool, state *PersistState, distrust func() error) error {
	f, err := os.OpenFile(segmentPath(d.dir, seg), os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	info, err := f.Stat()
	if err != nil {
		f.Close()
		return err
	}
	d.files[seg], d.sizes[seg], d.active = f, info.Size(), seg
	head := make([]byte, vault.HeaderLen)
	if n, _ := f.ReadAt(head, 0); n == len(head) && vault.Sealed(head) {
		if d.keys[seg], err = d.vault.Key(head); err != nil {
			return err
		}
	}
	key := d.keys[seg]
	kill := func(r valueRef) {
		if r.seg != 0 {
			d.dead[r.seg] += int64(r.rec)
		}
	}
	end, err := scanSegment(f, info.Size(), key, func(m recordMeta, value []byte, ref valueRef) error {
		ref.seg = seg
		switch m.Kind {
		case "e":
			if m.E == nil {
				return errors.New("entry record without an entry")
			}
			e := *m.E
			if m.Hash != "" {
				raw, err := hex.DecodeString(m.Hash)
				if err != nil || len(raw) != len(e.sum) {
					return errors.New("entry record with a malformed hash")
				}
				copy(e.sum[:], raw)
			}
			if len(value) <= inlineValueBytes {
				e.Value = string(value)
			}
			e.ref = ref
			kill(state.Entries[m.Key].ref)
			state.Entries[m.Key] = e
			state.Clock = max(state.Clock, e.Version.Counter)
		case "d":
			kill(state.Entries[m.Key].ref)
			kill(ref)
			delete(state.Entries, m.Key)
		case "m":
			state.NodeID, state.ChatSeq = m.NodeID, m.ChatSeq
			state.Clock = max(state.Clock, m.Clock)
			kill(d.metaRef)
			d.metaRef = ref
		case "c":
			state.Chat = m.Chat
			kill(d.chatRef)
			d.chatRef = ref
		default:
			return fmt.Errorf("unknown record kind %q", m.Kind)
		}
		return nil
	})
	if errors.Is(err, errTorn) && last {
		if data, err := os.ReadFile(f.Name()); err != nil {
			return err
		} else if nextRecord(data, end+1, key) < int64(len(data)) {
			return errHole
		}
		// The write that was under way when the process died. Nothing after it
		// was ever acknowledged. A clean stop leaves none, so if there is a file
		// that speaks of one, this is damage after all.
		if err := distrust(); err != nil {
			return err
		}
		if err := f.Truncate(end); err != nil {
			return err
		}
		d.sizes[seg] = end
		return nil
	}
	if err != nil {
		return fmt.Errorf("%s at %d: %w", filepath.Base(f.Name()), end, err)
	}
	return nil
}

var errTorn = errors.New("incomplete record")

// errHole is damage that looks like a write cut short, but has intact records
// after it.
var errHole = errors.New("intact records after a damaged one")

// cutDamage rewrites the last of segs with its intact records alone, after
// setting the whole log aside under the name it returns. The copy is a log of
// its own, which `rezoagwectl inspect` and `recover` can read.
func cutDamage(dir string, segs []uint32, key *vault.Key) (string, error) {
	aside := fmt.Sprintf("%s.damaged-%d", dir, time.Now().UnixNano())
	if err := os.Mkdir(aside, 0o700); err != nil {
		return "", err
	}
	last := segs[len(segs)-1]
	data, err := os.ReadFile(segmentPath(dir, last))
	if err != nil {
		return "", err
	}
	for _, seg := range segs {
		from, to := segmentPath(dir, seg), segmentPath(aside, seg)
		// Earlier segments never change, so a link is as good as a copy. The
		// last one is replaced below, not written to, but it is copied all the
		// same: a later run would append to a shared file.
		if seg != last && os.Link(from, to) == nil {
			continue
		}
		body := data
		if seg != last {
			if body, err = os.ReadFile(from); err != nil {
				return "", err
			}
		}
		if err := writeSynced(to, body); err != nil {
			return "", err
		}
	}
	if err := syncDirectory(aside); err != nil {
		return "", err
	}
	if err := syncDirectory(filepath.Dir(aside)); err != nil {
		return "", err
	}

	intact := bytes.Clone(data[:recordsAt(key)])
	for at := nextRecord(data, recordsAt(key), key); at < int64(len(data)); {
		_, _, n, err := decodeRecord(data[at:], key)
		if err != nil {
			return "", err
		}
		intact = append(intact, data[at:at+n]...)
		at = nextRecord(data, at+n, key)
	}
	tmp := segmentPath(dir, last) + ".tmp"
	if err := os.Remove(tmp); err != nil && !os.IsNotExist(err) {
		return "", err
	}
	if err := writeSynced(tmp, intact); err != nil {
		return "", err
	}
	if err := os.Rename(tmp, segmentPath(dir, last)); err != nil {
		return "", err
	}
	return aside, syncDirectory(dir)
}

// writeSynced creates a file, which must not exist, and syncs it.
func writeSynced(path string, data []byte) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	if err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		os.Remove(path) // ours, and incomplete
	}
	return err
}

// scanSegment visits every record, returning the offset after the last intact
// one. errTorn is damage that runs to the end of the file.
func scanSegment(f *os.File, size int64, key *vault.Key, visit func(recordMeta, []byte, valueRef) error) (int64, error) {
	at := recordsAt(key)
	r := bufio.NewReaderSize(io.NewSectionReader(f, at, size-at), 1<<20)
	for at < size {
		var head [recordHeader]byte
		if _, err := io.ReadFull(r, head[:]); err != nil {
			return at, errTorn
		}
		n := int64(binary.BigEndian.Uint32(head[:4]))
		if at+recordHeader+n > size {
			return at, errTorn
		}
		if n < 4 || n > maxRecordBytes {
			return at, fmt.Errorf("implausible record length %d", n)
		}
		payload := make([]byte, n)
		if _, err := io.ReadFull(r, payload); err != nil {
			return at, err
		}
		next := at + recordHeader + n
		if crc32.Checksum(payload, castagnoli) != binary.BigEndian.Uint32(head[4:]) {
			if next == size {
				return at, errTorn
			}
			return at, errors.New("checksum mismatch")
		}
		m, value, err := decodePayload(payload, key)
		if err != nil {
			return at, err
		}
		ref := valueRef{
			rec: uint32(recordHeader + n), at: at, off: next - int64(len(value)),
			n: uint32(len(value)), crc: crc32.Checksum(value, castagnoli),
		}
		if err := visit(m, value, ref); err != nil {
			return at, err
		}
		at = next
	}
	return at, nil
}

func (d *diskLog) roll() error {
	seg := d.active + 1
	f, err := os.OpenFile(segmentPath(d.dir, seg), os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	key := d.vault.Sealer()
	if key != nil {
		// Synced, so that what a crash leaves of a segment with records in it
		// always says which key they need.
		if _, err = f.Write(key.Header()); err == nil {
			err = f.Sync()
		}
		if err != nil {
			f.Close()
			os.Remove(f.Name())
			return err
		}
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.files[seg], d.keys[seg], d.sizes[seg], d.active = f, key, recordsAt(key), seg
	return nil
}

// appendRecord writes one record to the active segment. A failed write is cut
// off again, so a disk that fills up does not leave damage behind it.
func (d *diskLog) appendRecord(m recordMeta, value string) (valueRef, error) {
	if d.sizes[d.active] >= segmentBytes {
		if err := d.files[d.active].Sync(); err != nil {
			return valueRef{}, err
		}
		if err := d.roll(); err != nil {
			return valueRef{}, err
		}
	}
	meta, err := json.Marshal(m)
	if err != nil {
		return valueRef{}, err
	}
	buf := make([]byte, recordHeader+4, recordHeader+4+len(meta)+len(value))
	binary.BigEndian.PutUint32(buf[recordHeader:], uint32(len(meta)))
	buf = append(append(buf, meta...), value...)
	if key := d.keys[d.active]; key != nil {
		box := key.Seal(vault.Segment, buf[recordHeader:])
		buf = append(append(buf[:recordHeader:recordHeader], sealedMark...), box...)
	}
	binary.BigEndian.PutUint32(buf, uint32(len(buf)-recordHeader))
	binary.BigEndian.PutUint32(buf[4:], crc32.Checksum(buf[recordHeader:], castagnoli))

	f, at := d.files[d.active], d.sizes[d.active]
	if _, err := f.WriteAt(buf, at); err != nil {
		f.Truncate(at)
		return valueRef{}, err
	}
	d.mu.Lock()
	d.sizes[d.active] = at + int64(len(buf))
	d.mu.Unlock()
	return valueRef{
		seg: d.active, rec: uint32(len(buf)), at: at, off: at + int64(len(buf)-len(value)),
		n: uint32(len(value)), crc: crc32.Checksum([]byte(value), castagnoli),
	}, nil
}

func (d *diskLog) appendEntry(key string, e kvEntry, value string) (valueRef, error) {
	p := e.persisted()
	p.Value = ""
	return d.appendRecord(recordMeta{Kind: "e", Key: key, E: &p, Hash: e.valueHash()}, value)
}

// appendState records identity, clock and chat, each only when it changed.
func (d *diskLog) appendState(s PersistState) error {
	meta := recordMeta{Kind: "m", NodeID: s.NodeID, Clock: s.Clock, ChatSeq: s.ChatSeq}
	id := fmt.Sprintf("%s/%d/%d", s.NodeID, s.Clock, s.ChatSeq)
	if id != d.lastMeta {
		ref, err := d.appendRecord(meta, "")
		if err != nil {
			return err
		}
		d.discard(d.metaRef)
		d.lastMeta, d.metaRef = id, ref
	}
	chat, err := json.Marshal(s.Chat)
	if err != nil {
		return err
	}
	if string(chat) != d.lastChat {
		ref, err := d.appendRecord(recordMeta{Kind: "c", Chat: s.Chat}, "")
		if err != nil {
			return err
		}
		d.discard(d.chatRef)
		d.lastChat, d.chatRef = string(chat), ref
	}
	return nil
}

func (d *diskLog) read(ref valueRef) (string, error) {
	d.mu.RLock()
	f, key := d.files[ref.seg], d.keys[ref.seg]
	d.mu.RUnlock()
	err := ErrUnreadable
	if f != nil {
		if buf, rerr := readValue(f, key, ref); rerr != nil {
			err = fmt.Errorf("%w: %s", ErrUnreadable, rerr)
		} else if crc32.Checksum(buf, castagnoli) == ref.crc {
			return string(buf), nil
		} else {
			err = fmt.Errorf("%w: checksum mismatch in segment %d at %d", ErrUnreadable, ref.seg, ref.at)
		}
	}
	d.mu.Lock()
	if d.readErr == nil {
		d.readErr = err
	}
	d.mu.Unlock()
	return "", err
}

func readValue(f *os.File, key *vault.Key, ref valueRef) ([]byte, error) {
	if key == nil {
		buf := make([]byte, ref.n)
		_, err := f.ReadAt(buf, ref.off)
		return buf, err
	}
	buf := make([]byte, ref.rec)
	if _, err := f.ReadAt(buf, ref.at); err != nil {
		return nil, err
	}
	_, value, err := decodePayload(buf[recordHeader:], key)
	return value, err
}

func (d *diskLog) readError() error {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return d.readErr
}

// discard counts a record as reclaimable.
func (d *diskLog) discard(ref valueRef) {
	if ref.seg == 0 {
		return
	}
	d.mu.Lock()
	d.dead[ref.seg] += int64(ref.rec)
	d.mu.Unlock()
}

func (d *diskLog) sync() error { return d.files[d.active].Sync() }

func (d *diskLog) close() {
	d.mu.Lock()
	defer d.mu.Unlock()
	for seg, f := range d.files {
		f.Close()
		delete(d.files, seg)
	}
}

// oldestToCompact is the segment to reclaim next, or 0 while less than half of
// a log worth compacting is reclaimable. A segment that is not stored the way it
// would be now is reclaimed too, after everything older than it.
func (d *diskLog) oldestToCompact() uint32 {
	d.mu.RLock()
	defer d.mu.RUnlock()
	var total, dead int64
	oldest, stale := d.active, false
	for seg, n := range d.sizes {
		total += n
		dead += d.dead[seg]
		oldest = min(oldest, seg)
		stale = stale || !d.vault.Current(d.keys[seg])
	}
	if stale {
		return oldest
	}
	if total <= compactMinBytes || dead*2 <= total {
		return 0
	}
	return oldest
}

func (d *diskLog) drop(seg uint32) error {
	d.mu.Lock()
	f := d.files[seg]
	delete(d.files, seg)
	delete(d.sizes, seg)
	delete(d.dead, seg)
	delete(d.keys, seg)
	d.mu.Unlock()
	f.Close()
	return os.Remove(segmentPath(d.dir, seg))
}

// attachDisk makes d the home of the store's values. The entries in the store
// are the ones d reported when it was opened.
func (kv *KVStore) attachDisk(d *diskLog) {
	kv.mu.Lock()
	kv.disk, kv.dirty = d, map[string]struct{}{}
	kv.mu.Unlock()
}

// flushDisk records everything that changed since the last flush. Flushes are
// serialised by the persister.
func (kv *KVStore) flushDisk(s PersistState, sync bool) error {
	d := kv.disk
	type change struct {
		key  string
		e    kvEntry
		held bool
	}
	kv.mu.Lock()
	s.Clock = kv.clock
	changes := make([]change, 0, len(kv.dirty))
	for k := range kv.dirty {
		e, ok := kv.store[k]
		changes = append(changes, change{k, e, ok})
	}
	kv.dirty = map[string]struct{}{}
	kv.mu.Unlock()

	// The clock goes first: a crash part way through must not leave a version
	// on disk that the clock would issue again.
	err := d.appendState(s)
	for i := range changes {
		c := &changes[i]
		var ref valueRef
		switch {
		case err != nil:
		case !c.held:
			if ref, err = d.appendRecord(recordMeta{Kind: "d", Key: c.key}, ""); err == nil {
				d.discard(ref)
			}
		case c.e.stale:
			if ref, err = d.appendEntry(c.key, c.e, c.e.Value); err == nil {
				kv.recorded(c.key, c.e, ref)
			}
		}
		if err != nil {
			kv.mu.Lock()
			for _, left := range changes[i:] {
				kv.dirty[left.key] = struct{}{}
			}
			kv.mu.Unlock()
			return err
		}
	}
	if err != nil {
		return err
	}
	if sync {
		if err := d.sync(); err != nil {
			// What reached the page cache may not have reached the disk, and a
			// second fsync would report success without writing it. Record it
			// all again.
			kv.mu.Lock()
			for _, c := range changes {
				if e, ok := kv.store[c.key]; ok && !e.stale {
					if v, ok := kv.valueOf(e); ok {
						e.Value, e.stale = v, true
						kv.store[c.key] = e
					}
				}
				kv.dirty[c.key] = struct{}{}
			}
			kv.mu.Unlock()
			d.lastMeta, d.lastChat = "", ""
			return err
		}
	}
	return kv.compactDisk(s)
}

// recorded notes where a key was just written, and releases the value from
// memory unless the key has changed again meanwhile.
func (kv *KVStore) recorded(key string, wrote kvEntry, ref valueRef) {
	kv.mu.Lock()
	defer kv.mu.Unlock()
	cur, ok := kv.store[key]
	if !ok {
		kv.disk.discard(ref)
		return
	}
	kv.disk.discard(cur.ref)
	current := cur == wrote
	cur.ref = ref
	if current {
		cur.stale = false
		if len(cur.Value) > inlineValueBytes {
			cur.Value = ""
		}
	}
	kv.store[key] = cur
}

// compactDisk reclaims the oldest segments while most of the log is garbage.
func (kv *KVStore) compactDisk(s PersistState) error {
	d := kv.disk
	for {
		seg := d.oldestToCompact()
		if seg == 0 {
			return nil
		}
		if seg == d.active {
			if err := d.sync(); err != nil {
				return err
			}
			if err := d.roll(); err != nil {
				return err
			}
		}
		type moved struct {
			key      string
			from, to valueRef
		}
		var moves []moved
		_, err := scanSegment(d.files[seg], d.sizes[seg], d.keys[seg], func(m recordMeta, value []byte, ref valueRef) error {
			if m.Kind != "e" {
				return nil
			}
			ref.seg = seg
			kv.mu.RLock()
			cur, ok := kv.store[m.Key]
			kv.mu.RUnlock()
			// The latest record of a key is kept even while a newer value is
			// waiting in memory: until that is written, this is what a crash
			// would come back to.
			if !ok || cur.ref != ref {
				return nil
			}
			to, err := d.appendRecord(m, string(value))
			moves = append(moves, moved{m.Key, ref, to})
			return err
		})
		if err == nil && d.metaRef.seg == seg {
			d.lastMeta = ""
		}
		if err == nil && d.chatRef.seg == seg {
			d.lastChat = ""
		}
		if err == nil {
			err = d.appendState(s)
		}
		// Synced whatever the mode, because the next step deletes the original.
		if err == nil {
			err = d.sync()
		}
		if err == nil {
			err = syncDirectory(d.dir)
		}
		if err != nil {
			for _, m := range moves {
				d.discard(m.to)
			}
			return err
		}
		kv.mu.Lock()
		for _, m := range moves {
			if cur, ok := kv.store[m.key]; ok && cur.ref == m.from {
				cur.ref = m.to
				kv.store[m.key] = cur
			} else {
				d.discard(m.to)
			}
		}
		kv.mu.Unlock()
		if err := d.drop(seg); err != nil {
			return err
		}
	}
}

func isDisk(mode string) bool { return mode == "disk" || mode == "disk-sync" }

func (p *Persister) diskDir() string { return diskDirOf(p.path) }

// loadDisk opens the log, creating it from an existing state file the first
// time a node runs in a disk mode. The log is built beside its final name and
// renamed, so its existence means it is complete; the state file is renamed
// rather than removed.
func (p *Persister) loadDisk() (PersistState, bool, error) {
	dir := p.diskDir()
	if _, err := os.Stat(dir); os.IsNotExist(err) {
		state, found, err := p.loadFile()
		if err != nil {
			// The unreadable file has been set aside, or saving is blocked.
			if p.blocked {
				return state, false, err
			}
			state, found = PersistState{}, false
			if mkErr := os.MkdirAll(dir, 0o700); mkErr != nil {
				return state, false, mkErr
			}
			d, _, openErr := openDiskLog(dir, p.vault, p.distrust)
			if openErr != nil {
				return state, false, openErr
			}
			p.disk = d
			return state, false, err
		}
		if err := p.migrateToDisk(state, found); err != nil {
			return PersistState{}, false, err
		}
	} else if err != nil {
		return PersistState{}, false, err
	}
	d, state, err := openDiskLog(dir, p.vault, p.distrust)
	if err != nil {
		return PersistState{}, false, fmt.Errorf("disk log %s: %w", dir, err)
	}
	p.disk = d
	p.noteDamage(d)
	p.retire(p.path, "migrated")
	p.retire(p.path+".wal", "migrated")
	return state, state.NodeID != "", nil
}

func (p *Persister) migrateToDisk(state PersistState, found bool) error {
	dir := p.diskDir()
	tmp := dir + ".tmp"
	if err := os.RemoveAll(tmp); err != nil {
		return err
	}
	if err := os.MkdirAll(tmp, 0o700); err != nil {
		return err
	}
	d, _, err := openDiskLog(tmp, p.vault, p.distrust)
	if err != nil {
		return err
	}
	defer d.close()
	if found {
		if err := d.appendState(state); err != nil {
			return err
		}
		for k, e := range state.Entries {
			e.sum = sumOf(e.Value)
			if _, err := d.appendEntry(k, e, e.Value); err != nil {
				return err
			}
		}
	}
	for _, f := range d.files {
		if err := f.Sync(); err != nil {
			return err
		}
	}
	if err := syncDirectory(tmp); err != nil {
		return err
	}
	if err := os.Rename(tmp, dir); err != nil {
		return err
	}
	return syncDirectory(filepath.Dir(dir))
}

// leaveDisk turns a disk log back into a state file, for a node started in
// another mode after running in a disk one.
func (p *Persister) leaveDisk() error {
	dir := p.diskDir()
	if _, err := os.Stat(dir); err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	d, state, err := openDiskLog(dir, p.vault, p.distrust)
	if err != nil {
		return fmt.Errorf("disk log %s: %w", dir, err)
	}
	defer d.close()
	p.noteDamage(d)
	for k, e := range state.Entries {
		if e.Value == "" && e.ref.n > 0 {
			v, err := d.read(e.ref)
			if err != nil {
				return err
			}
			e.Value = v
			state.Entries[k] = e
		}
	}
	mode := p.mode
	p.mode = "journal-sync" // for the fsync: the log is about to be set aside
	err = p.writeAtomic(state)
	p.mode = mode
	if err != nil {
		return err
	}
	p.retire(p.path+".wal", "migrated")
	return os.Rename(dir, fmt.Sprintf("%s.retired-%d", dir, time.Now().UnixNano()))
}

// distrust makes this start one that knows it may have lost something.
func (p *Persister) distrust() error {
	if err := discard(p.path + ".writer"); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

// noteDamage reports a log that lost records on opening.
func (p *Persister) noteDamage(d *diskLog) {
	if d.setAside == "" {
		return
	}
	p.healthMu.Lock()
	p.health.Damaged = d.setAside
	p.healthMu.Unlock()
	log.Errorf("part of %s was damaged and has been left out; the log as it was is in %s", d.dir, d.setAside)
}

// retire renames a superseded file, if it is there.
func (p *Persister) retire(path, why string) {
	os.Rename(path, fmt.Sprintf("%s.%s-%d", path, why, time.Now().UnixNano()))
}
