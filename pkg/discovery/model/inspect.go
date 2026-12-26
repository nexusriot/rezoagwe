package model

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/nexusriot/rezoagwe/pkg/vault"
)

// Reading a stopped node's state without starting it. Starting is not harmless:
// a node cuts off an unfinished last record, renames a state file it cannot
// read, and converts between formats. Nothing here writes to what it reads.

// StateReport is what InspectState found.
type StateReport struct {
	Path   string `json:"path"`
	Format string `json:"format"` // snapshot, journal or disk
	// Encrypted says that at least one of the files is.
	Encrypted bool        `json:"encrypted"`
	Files     []StateFile `json:"files"`

	// Outcome is what a node started on these files would do.
	Outcome StateOutcome `json:"outcome"`
	// Complete says that every record is intact. An unfinished last one is not
	// counted against it: nothing has relied on it.
	Complete bool `json:"complete"`
	// CleanStop says that the node will take up its numbering where it left off
	// rather than make a fresh start (writer.go).
	CleanStop bool `json:"clean_stop"`

	// What can be read, damaged records left out.
	NodeID     string `json:"node_id"`
	Clock      uint64 `json:"clock"`
	Keys       int    `json:"keys"`
	Tombstones int    `json:"tombstones"`
	ChatLines  int    `json:"chat_lines"`
}

// StateOutcome is what a node does with a state.
type StateOutcome string

const (
	// StateLoads — it starts with everything there is.
	StateLoads StateOutcome = "loads"
	// StateRepairs — it sets a copy aside, removes what is damaged, and starts
	// with the rest.
	StateRepairs StateOutcome = "repairs"
	// StateSetAside — it renames the file and starts empty, as a new node.
	StateSetAside StateOutcome = "set-aside"
	// StateBlocked — it starts empty, as a new node, and saves nothing.
	StateBlocked StateOutcome = "blocked"
)

// StateFile is one file of a state.
type StateFile struct {
	Path     string         `json:"path"`
	Kind     string         `json:"kind"` // state, journal or segment
	Bytes    int64          `json:"bytes"`
	Intact   int            `json:"intact"` // records
	Problems []StateProblem `json:"problems,omitempty"`
	Records  []StateRecord  `json:"records,omitempty"`
}

// StateProblem is a stretch of a file that could not be read.
type StateProblem struct {
	Offset  int64  `json:"offset"`
	Bytes   int64  `json:"bytes"`
	Message string `json:"message"`
	// Unfinished marks the record that was being written when the node stopped.
	Unfinished bool `json:"unfinished,omitempty"`
}

// StateRecord is one intact record.
type StateRecord struct {
	Offset int64    `json:"offset"`
	Bytes  int64    `json:"bytes"`
	Kind   string   `json:"kind"` // delta, entry, removal, identity or chat
	Set    []string `json:"set,omitempty"`
	Remove []string `json:"remove,omitempty"`
}

// InspectState examines the state kept at path: a state file with its journal,
// or a disk log given by the state file's name or its own. records lists every
// intact record as well.
//
// v opens files that are encrypted.
func InspectState(path string, records bool, v *vault.Vault) (StateReport, error) {
	r := stateReader{records: records, vault: v}
	_, err := r.read(path)
	return r.report, err
}

// RecoverState writes what can be read of the state at path to out, as a new
// state file any node can start from. The originals stay as they are. A node
// started from it knows that something may be missing, because no .writer file
// vouches for it, and neither repeats a version nor a chat number.
//
// The report says what was lost. A record that is damaged leaves its keys as
// earlier records have them, or missing. The new file is encrypted if v encrypts.
func RecoverState(path, out string, v *vault.Vault) (StateReport, error) {
	r := stateReader{values: true, vault: v}
	state, err := r.read(path)
	if err != nil {
		return r.report, err
	}
	if state.NodeID == "" && len(state.Entries) == 0 && len(state.Chat) == 0 {
		return r.report, errors.New("nothing could be read")
	}
	// Anything beside the new file under these names would be taken for part of
	// the same state.
	for _, taken := range []string{out, out + ".wal", out + ".writer", diskDirOf(out)} {
		if _, err := os.Lstat(taken); err == nil {
			return r.report, fmt.Errorf("%s already exists", taken)
		} else if !errors.Is(err, os.ErrNotExist) {
			return r.report, err
		}
	}
	data, err := json.Marshal(state)
	if err != nil {
		return r.report, err
	}
	return r.report, writeSynced(out, v.Seal(vault.State, data))
}

type stateReader struct {
	records bool // list them
	values  bool // keep them
	vault   *vault.Vault
	report  StateReport
}

func (r *stateReader) read(path string) (PersistState, error) {
	r.report = StateReport{Path: path, Complete: true, Outcome: StateLoads}
	state := PersistState{Entries: map[string]kvEntry{}}
	dir := diskDirOf(path)
	info, err := os.Stat(path)
	writer := path + ".writer"
	if err == nil && info.IsDir() {
		dir, writer = path, strings.TrimSuffix(path, ".db")+".json.writer"
	}
	if info, dirErr := os.Stat(dir); dirErr == nil && info.IsDir() {
		// Whatever the mode, a node reads the log first if there is one.
		r.report.Format = "disk"
		err = r.readDisk(dir, &state)
	} else {
		_, walErr := os.Stat(path + ".wal")
		if errors.Is(err, os.ErrNotExist) && errors.Is(walErr, os.ErrNotExist) {
			return state, fmt.Errorf("no state at %s", path)
		}
		r.report.Format = "snapshot"
		err = r.readCheckpoint(path, &state)
		if err == nil && walErr == nil {
			r.report.Format = "journal"
			err = r.readJournal(path+".wal", &state)
		}
	}
	if err != nil {
		return state, err
	}
	problems := false
	for _, f := range r.report.Files {
		for _, p := range f.Problems {
			problems = true
			r.report.Complete = r.report.Complete && p.Unfinished
		}
	}
	for _, e := range state.Entries {
		state.Clock = max(state.Clock, e.Version.Counter, e.BaseCounter)
		if e.Deleted {
			r.report.Tombstones++
		} else {
			r.report.Keys++
		}
	}
	r.report.NodeID, r.report.Clock, r.report.ChatLines = state.NodeID, state.Clock, len(state.Chat)
	data, err := os.ReadFile(writer)
	r.report.CleanStop = err == nil && !problems && writerOf(data, state) != ""
	return state, nil
}

func (r *stateReader) file(path, kind string, size int64) *StateFile {
	r.report.Files = append(r.report.Files, StateFile{Path: path, Kind: kind, Bytes: size})
	return &r.report.Files[len(r.report.Files)-1]
}

func (r *stateReader) intact(f *StateFile, rec StateRecord) {
	f.Intact++
	if r.records {
		sort.Strings(rec.Set)
		sort.Strings(rec.Remove)
		f.Records = append(f.Records, rec)
	}
}

// readCheckpoint reads a state file. When it is damaged, it keeps what comes
// before the damage; the format has no checksum, so only damage that breaks the
// JSON shows.
func (r *stateReader) readCheckpoint(path string, state *PersistState) error {
	in, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		// Only a journal: it lists changes, and what had not changed since the
		// checkpoint is nowhere else.
		f := r.file(path, "state", 0)
		f.Problems = append(f.Problems, StateProblem{Message: "missing: keys that did not change since it was written are lost"})
		r.report.Outcome = StateBlocked
		return nil
	}
	if err != nil {
		return err
	}
	defer in.Close()
	info, err := in.Stat()
	if err != nil {
		return err
	}
	f := r.file(path, "state", info.Size())
	var body io.Reader = in
	head := make([]byte, vault.HeaderLen)
	if n, _ := in.ReadAt(head, 0); vault.Sealed(head[:n]) {
		data, err := io.ReadAll(in)
		if err != nil {
			return err
		}
		r.report.Encrypted = true
		plain, _, err := r.vault.Open(vault.State, data)
		if errors.Is(err, vault.ErrLocked) {
			return fmt.Errorf("%s: %w", path, err)
		}
		if err != nil {
			// It is authenticated as a whole, so there is no intact beginning.
			f.Problems = append(f.Problems, StateProblem{Bytes: info.Size(), Message: err.Error()})
			r.report.Outcome = StateSetAside
			return nil
		}
		body = bytes.NewReader(plain)
	}
	at, err := decodeState(body, state)
	if err == nil {
		f.Intact = 1
		return nil
	}
	f.Problems = append(f.Problems, StateProblem{Offset: at, Bytes: info.Size() - at, Message: err.Error()})
	r.report.Outcome = StateSetAside
	return nil
}

// decodeState reads a state file entry by entry, and returns where it stopped.
func decodeState(in io.Reader, state *PersistState) (int64, error) {
	d := json.NewDecoder(bufio.NewReader(in))
	open := func() error {
		t, err := d.Token()
		if err == nil && t != json.Delim('{') {
			err = fmt.Errorf("found %v where an object should be", t)
		}
		return err
	}
	// Reads the fields of an object that has been opened.
	fields := func(read func(name string) error) error {
		for d.More() {
			t, err := d.Token()
			if err != nil {
				return err
			}
			if err := read(t.(string)); err != nil { // a key, or Token had failed
				return err
			}
		}
		_, err := d.Token()
		return err
	}
	err := open()
	if err == nil {
		err = fields(func(name string) error {
			switch name {
			case "node_id":
				return d.Decode(&state.NodeID)
			case "clock":
				return d.Decode(&state.Clock)
			case "chat":
				return d.Decode(&state.Chat)
			case "chat_seq":
				return d.Decode(&state.ChatSeq)
			case "entries":
				if t, err := d.Token(); err != nil || t == nil { // null: none
					return err
				} else if t != json.Delim('{') {
					return fmt.Errorf("found %v where the entries should be", t)
				}
				return fields(func(key string) error {
					var e kvEntry
					if err := d.Decode(&e); err != nil {
						return err
					}
					state.Entries[key] = e
					return nil
				})
			}
			var other json.RawMessage
			return d.Decode(&other)
		})
	}
	at := d.InputOffset()
	if err == nil {
		if _, err = d.Token(); err == io.EOF {
			return at, nil
		}
		err = errors.New("more follows the end of the state")
	}
	if err == io.EOF {
		err = io.ErrUnexpectedEOF
	}
	return at, err
}

func (r *stateReader) readJournal(path string, state *PersistState) error {
	in, err := os.Open(path)
	if err != nil {
		return err
	}
	defer in.Close()
	info, err := in.Stat()
	if err != nil {
		return err
	}
	f := r.file(path, "journal", info.Size())
	lines := bufio.NewReader(in)
	for at := int64(0); ; {
		line, err := lines.ReadBytes('\n')
		n := int64(len(line))
		if err == io.EOF {
			if n > 0 {
				f.Problems = append(f.Problems, StateProblem{Offset: at, Bytes: n, Message: "unfinished record", Unfinished: true})
			}
			return nil
		}
		if err != nil {
			return err
		}
		d, _, err := decodeDelta(line, r.vault)
		if errors.Is(err, vault.ErrLocked) {
			return fmt.Errorf("%s: %w", path, err)
		}
		if err != nil {
			f.Problems = append(f.Problems, StateProblem{Offset: at, Bytes: n, Message: err.Error()})
			if r.report.Outcome == StateLoads {
				r.report.Outcome = StateBlocked
			}
		} else {
			// Each delta holds whole entries, so the ones after a damaged record
			// are as good as they would have been with it.
			d.apply(state)
			rec := StateRecord{Offset: at, Bytes: n, Kind: "delta", Remove: d.Remove}
			for k := range d.Set {
				rec.Set = append(rec.Set, k)
			}
			r.intact(f, rec)
		}
		at += n
	}
}

func (r *stateReader) readDisk(dir string, state *PersistState) error {
	segs, err := listSegments(dir)
	if err != nil {
		return err
	}
	for i, seg := range segs {
		if i > 0 && seg != segs[i-1]+1 {
			f := r.file(segmentPath(dir, segs[i-1]+1), "segment", 0)
			f.Problems = append(f.Problems, StateProblem{Message: fmt.Sprintf("missing: %d segment(s) before %08d.log", seg-segs[i-1]-1, seg)})
		}
		data, err := os.ReadFile(segmentPath(dir, seg))
		if err != nil {
			return err
		}
		var key *vault.Key
		if vault.Sealed(data) && len(data) >= vault.HeaderLen {
			r.report.Encrypted = true
			if key, err = r.vault.Key(data); err != nil {
				return fmt.Errorf("%s: %w", segmentPath(dir, seg), err)
			}
		}
		r.readSegment(r.file(segmentPath(dir, seg), "segment", int64(len(data))), data, key, i == len(segs)-1, state)
	}
	return nil
}

func (r *stateReader) readSegment(f *StateFile, data []byte, key *vault.Key, last bool, state *PersistState) {
	size := int64(len(data))
	for at := recordsAt(key); at < size; {
		m, value, n, err := decodeRecord(data[at:], key)
		if err == nil {
			err = m.apply(state, value, r.values)
		}
		if err == nil {
			r.intact(f, StateRecord{Offset: at, Bytes: n, Kind: recordKinds[m.Kind], Set: m.sets(), Remove: m.removes()})
			at += n
			continue
		}
		// Its length may be what is damaged, so look for the next record rather
		// than trust it.
		next := nextRecord(data, at+1, key)
		// A node cuts off a write that a crash cut short. In the last segment
		// it also starts with damage that looks like one (cutDamage).
		torn := last && errors.Is(err, errTorn)
		p := StateProblem{Offset: at, Bytes: next - at, Message: err.Error(), Unfinished: torn && next == size}
		f.Problems = append(f.Problems, p)
		switch {
		case p.Unfinished:
		case !torn:
			r.report.Outcome = StateBlocked
		case r.report.Outcome == StateLoads:
			r.report.Outcome = StateRepairs
		}
		at = next
	}
}

var recordKinds = map[string]string{"e": "entry", "d": "removal", "m": "identity", "c": "chat"}

func (m recordMeta) sets() []string {
	if m.Kind == "e" {
		return []string{m.Key}
	}
	return nil
}

func (m recordMeta) removes() []string {
	if m.Kind == "d" {
		return []string{m.Key}
	}
	return nil
}

func (m recordMeta) apply(state *PersistState, value []byte, keep bool) error {
	switch m.Kind {
	case "e":
		if m.E == nil {
			return errors.New("entry record without an entry")
		}
		e := *m.E
		if keep {
			e.Value = string(value)
		}
		state.Entries[m.Key] = e
	case "d":
		delete(state.Entries, m.Key)
	case "m":
		state.NodeID, state.ChatSeq, state.Clock = m.NodeID, m.ChatSeq, max(state.Clock, m.Clock)
	case "c":
		state.Chat = m.Chat
	default:
		return fmt.Errorf("unknown record kind %q", m.Kind)
	}
	return nil
}

// nextRecord returns the offset of the first intact record at or after from, or
// the length of data.
func nextRecord(data []byte, from int64, key *vault.Key) int64 {
	for ; from < int64(len(data)); from++ {
		if _, _, _, err := decodeRecord(data[from:], key); err == nil {
			return from
		}
	}
	return int64(len(data))
}

// decodeRecord reads the record data begins with. Its errors are the ones
// scanSegment gives, so that both agree on what a crash can have left.
func decodeRecord(data []byte, key *vault.Key) (m recordMeta, value []byte, size int64, err error) {
	if len(data) < recordHeader {
		return m, nil, 0, errTorn
	}
	n := int64(binary.BigEndian.Uint32(data))
	size = recordHeader + n
	if size > int64(len(data)) {
		return m, nil, 0, errTorn
	}
	if n < 4 || n > maxRecordBytes {
		return m, nil, 0, fmt.Errorf("implausible record length %d", n)
	}
	payload := data[recordHeader:size]
	// Cheap, and what keeps a search from computing a checksum at every byte.
	shaped := bytes.HasPrefix(payload[4:], []byte(`{"t":"`))
	if key != nil {
		shaped = bytes.HasPrefix(payload, sealedMark)
	}
	if !shaped || crc32.Checksum(payload, castagnoli) != binary.BigEndian.Uint32(data[4:]) {
		if size == int64(len(data)) {
			return m, nil, 0, errTorn
		}
		return m, nil, 0, errors.New("checksum mismatch")
	}
	m, value, err = decodePayload(payload, key)
	return m, value, size, err
}

// decodeDelta reads a line of a journal. current is that of Vault.Open.
func decodeDelta(line []byte, v *vault.Vault) (d journalDelta, current bool, err error) {
	line = bytes.TrimSpace(line)
	var data []byte
	if bytes.HasPrefix(line, []byte("{")) {
		var rec journalRecord
		if err := json.Unmarshal(line, &rec); err != nil {
			return d, false, err
		}
		sum := sha256.Sum256([]byte(rec.Data))
		if hex.EncodeToString(sum[:]) != rec.SHA256 {
			return d, false, errors.New("checksum mismatch")
		}
		data, current = []byte(rec.Data), !v.Seals()
	} else {
		sealed, err := base64.StdEncoding.DecodeString(string(line))
		if err != nil || !vault.Sealed(sealed) {
			return d, false, errors.New("neither a record nor an encrypted one")
		}
		if data, current, err = v.Open(vault.Journal, sealed); err != nil {
			return d, false, err
		}
	}
	if err := json.Unmarshal(data, &d); err != nil {
		return d, false, err
	}
	return d, current, json.Unmarshal(d.Chat, &d.chat)
}

func (d journalDelta) apply(state *PersistState) {
	state.NodeID, state.Clock, state.ChatSeq, state.Chat = d.NodeID, d.Clock, d.ChatSeq, d.chat
	for k, e := range d.Set {
		state.Entries[k] = e
	}
	for _, k := range d.Remove {
		delete(state.Entries, k)
	}
}

func diskDirOf(path string) string { return strings.TrimSuffix(path, ".json") + ".db" }

// listSegments returns the numbers of a disk log's segments in order.
func listSegments(dir string) ([]uint32, error) {
	names, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var segs []uint32
	for _, de := range names {
		var seg uint32
		if _, err := fmt.Sscanf(de.Name(), "%08d.log", &seg); err == nil && seg > 0 && de.Name() == filepath.Base(segmentPath(dir, seg)) {
			segs = append(segs, seg)
		}
	}
	sort.Slice(segs, func(i, j int) bool { return segs[i] < segs[j] })
	return segs, nil
}
