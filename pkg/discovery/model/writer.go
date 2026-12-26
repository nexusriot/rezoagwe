package model

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"os"
	"time"

	log "github.com/sirupsen/logrus"
)

// A counter merges by taking, for each writer, the highest number seen. That is
// right only while a writer never uses a number twice, and a node that comes
// back with older state than it had published would: its next increments repeat
// numbers its peers already hold, and vanish into them.
//
// Versions have the same weakness. A node that issues one twice, for different
// values, splits the cluster on that key: neither value is newer, so neither
// replica gives way.
//
// So has chat: peers drop a line whose number they have already seen.
//
// So a node has to tell whether anything was lost. A clean shutdown leaves a
// file beside the state file with the clock and the chat number that were saved,
// and the next start takes it away before relying on it. After a crash the file
// is not there, and after an older state is put back one of the two differs,
// since every local change and every line raises one. Either way the node counts
// under a new writer id — it has one of its own rather than its node id for that
// reason — and numbers its versions and its chat from a fresh start.

const (
	// RunAlign is what every fresh start is a multiple of. A receiver of chat
	// relies on it to tell where a run of numbers began.
	RunAlign = 1 << 10
	// minSkip is how far a fresh start is past the numbers known when the wall
	// clock is of no use: more than a crash or an old backup loses.
	minSkip = 1 << 24
)

// freshStart returns a number past any this node can have used, given the last
// one it knows of. It follows the wall clock, because the numbers issued after
// one loss can be lost too, and a fixed distance would then lead to them again.
func freshStart(after uint64, now time.Time) uint64 {
	start := after - after%RunAlign + minSkip
	if ms := now.UnixMilli(); ms > 0 && ms < MaxVersionCounter/RunAlign {
		start = max(start, uint64(ms)*RunAlign)
	}
	if after >= MaxVersionCounter || start >= MaxVersionCounter {
		return after // no room left to skip in
	}
	return start
}

// writerFile is what a clean shutdown leaves in <state file>.writer.
type writerFile struct {
	Writer  string `json:"writer"`
	Node    string `json:"node_id"`
	Clock   uint64 `json:"clock"`
	ChatSeq uint64 `json:"chat_seq"`
}

func newWriterID() string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic(err) // no source of randomness: nothing here can be made safe
	}
	return hex.EncodeToString(b[:])
}

// takeWriter returns the id a clean shutdown left for this exact state, or "".
// The file is gone, durably, before the id is used again.
func takeWriter(path string, state PersistState, found bool) string {
	file := path + ".writer"
	data, err := os.ReadFile(file)
	if err != nil {
		return ""
	}
	if err := discard(file); err != nil {
		log.Errorf("remove %s: %s", file, err)
		return ""
	}
	if !found {
		return ""
	}
	return writerOf(data, state)
}

// writerOf returns the id in a writer file if it vouches for this very state.
func writerOf(data []byte, state PersistState) string {
	var w writerFile
	if json.Unmarshal(data, &w) != nil || w.Node != state.NodeID ||
		w.Clock != state.Clock || w.ChatSeq != state.ChatSeq {
		return ""
	}
	return w.Writer
}

// discard empties a file, syncs that, and removes it. Not every system can sync a
// removal, and one that a power cut undid would hand out the id a second time.
func discard(file string) error {
	f, err := os.OpenFile(file, os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	err = f.Sync()
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	return os.Remove(file)
}

// leaveWriter vouches for the state to the next start, after a last save that
// succeeded. Without it the next start assumes a loss, which is always safe and
// costs an entry in each counter it then changes. A node that is still behind,
// having written nothing since it started, must not vouch for anything.
func (bn *Model) leaveWriter() {
	id, behind, clock := bn.Store.Writer()
	if behind {
		return
	}
	data, _ := json.Marshal(writerFile{Writer: id, Node: bn.NodeID, Clock: clock, ChatSeq: bn.ChatSeq()})
	if err := os.WriteFile(bn.DataPath+".writer", data, 0o600); err != nil {
		log.Errorf("write %s.writer: %s", bn.DataPath, err)
	}
}
