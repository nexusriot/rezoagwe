package model

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	log "github.com/sirupsen/logrus"

	pb "github.com/nexusriot/rezoagwe/pkg/proto"
	"github.com/nexusriot/rezoagwe/pkg/vault"
)

// The state holds the last chatRing lines of the conversation, and is rewritten
// as a whole. What is older is only in memory and in a file of its own, one line
// each, that is appended to: <state file>.chat.

// ChatPath is where the chat history of a state is.
func ChatPath(dataPath string) string { return dataPath + ".chat" }

type chatFile struct {
	path  string
	vault *vault.Vault
	// lines are in the file, and pending are not yet, in the order they came.
	lines   int
	pending []pb.ChatEntry
	// rewrite says that the file has to be written anew.
	rewrite bool
}

// openChat reads the history, if this node keeps one, and adds what only the
// state has.
func (bn *Model) openChat(state []pb.ChatEntry) {
	if bn.persister != nil {
		path := ChatPath(bn.DataPath)
		if bn.chatKeep <= chatRing {
			// Kept no longer.
			if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
				log.Errorf("remove the chat history: %s", err)
			}
		} else {
			bn.chatFile = &chatFile{path: path, vault: bn.persister.vault}
			lines, err := bn.chatFile.load()
			if err != nil {
				log.Errorf("read the chat history: %s", err)
				bn.ChatError = err.Error()
			}
			bn.chatFull = len(lines) > 0
			for _, e := range lines {
				bn.placeChatLocked(e)
			}
			bn.persister.chat = bn.saveChat
		}
	}
	if bn.chatFile == nil {
		bn.chatLog = append(bn.chatLog, state...)
		return
	}
	bn.mergeChatLocked(state)
	bn.trimChatLocked()
}

func (f *chatFile) load() ([]pb.ChatEntry, error) {
	data, err := os.ReadFile(f.path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []pb.ChatEntry
	bad := 0
	r := bufio.NewReader(bytes.NewReader(data))
	for {
		line, err := r.ReadBytes('\n')
		if err == io.EOF {
			f.rewrite = f.rewrite || len(line) > 0 // cut off while it was written
			break
		}
		f.lines++
		e, current, err := f.decode(bytes.TrimSpace(line))
		if err != nil {
			bad++
			continue
		}
		f.rewrite = f.rewrite || !current
		out = append(out, e)
	}
	if bad == 0 {
		return out, nil
	}
	backup := fmt.Sprintf("%s.corrupt-%d", f.path, time.Now().UnixNano())
	f.rewrite = true
	if err := os.WriteFile(backup, data, 0o600); err != nil {
		return out, fmt.Errorf("%d line(s) cannot be read, and setting them aside failed: %w", bad, err)
	}
	return out, fmt.Errorf("%d line(s) cannot be read; the file as it was is %s", bad, backup)
}

func (f *chatFile) decode(line []byte) (e pb.ChatEntry, current bool, err error) {
	if len(line) == 0 || line[0] != '{' {
		if line, err = base64.StdEncoding.AppendDecode(nil, line); err != nil {
			return e, false, err
		}
	}
	if line, current, err = f.vault.Open(vault.Chat, line); err != nil {
		return e, false, err
	}
	return e, current, json.Unmarshal(line, &e)
}

func (f *chatFile) encode(entries []pb.ChatEntry) ([]byte, error) {
	var out []byte
	for _, e := range entries {
		line, err := json.Marshal(e)
		if err != nil {
			return nil, err
		}
		if f.vault.Seals() {
			line = base64.StdEncoding.AppendEncode(nil, f.vault.Seal(vault.Chat, line))
		}
		out = append(append(out, line...), '\n')
	}
	return out, nil
}

// saveChat brings the history file up to date. The persister calls it, one call
// at a time, as part of every save.
func (bn *Model) saveChat() error {
	f := bn.chatFile
	bn.chatMu.Lock()
	taken := len(f.pending)
	lines := f.lines + taken
	entries := slices.Clone(f.pending)
	// A quarter more than is kept may pile up, so that not every line costs a
	// new file.
	rewrite := f.rewrite || lines > bn.chatKeep+bn.chatKeep/4
	if rewrite {
		entries = slices.Clone(bn.chatLog)
		lines = len(entries)
	}
	bn.chatMu.Unlock()
	if taken == 0 && !rewrite {
		return nil
	}
	data, err := f.encode(entries)
	if err != nil {
		return err
	}
	if rewrite {
		err = replaceFile(f.path, data, bn.persister.syncs())
	} else {
		err = appendFile(f.path, data, bn.persister.syncs())
	}
	if err != nil {
		return fmt.Errorf("chat history: %w", err)
	}
	bn.chatMu.Lock()
	defer bn.chatMu.Unlock()
	f.pending = f.pending[taken:]
	f.lines, f.rewrite = lines, false
	return nil
}

func replaceFile(path string, data []byte, sync bool) error {
	f, err := os.OpenFile(path+".tmp", os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	if err == nil && sync {
		err = f.Sync()
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err == nil {
		err = os.Rename(path+".tmp", path)
	}
	if err == nil && sync {
		err = syncDirectory(filepath.Dir(path))
	}
	return err
}

func appendFile(path string, data []byte, sync bool) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	info, err := f.Stat()
	if err == nil {
		if _, err = f.Write(data); err == nil && sync {
			err = f.Sync()
		}
		if err != nil {
			f.Truncate(info.Size()) // a retry must not follow half a line
		}
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	return err
}

// noteChatLocked has a line saved to the history.
func (bn *Model) noteChatLocked(entries ...pb.ChatEntry) {
	if bn.chatFile != nil {
		bn.chatFile.pending = append(bn.chatFile.pending, entries...)
	}
}

func (bn *Model) trimChatLocked() {
	if keep := max(chatRing, bn.chatKeep); len(bn.chatLog) > keep {
		bn.chatLog = bn.chatLog[len(bn.chatLog)-keep:]
	}
}

// placeChatLocked puts a line where it belongs by time. Timestamps are whole
// seconds, so lines of one author in the same second go by their sequence.
func (bn *Model) placeChatLocked(entry pb.ChatEntry) {
	i := len(bn.chatLog)
	for i > 0 {
		prev := bn.chatLog[i-1]
		if prev.TS < entry.TS || prev.TS == entry.TS && !(prev.Sender == entry.Sender && prev.Seq > entry.Seq) {
			break
		}
		i--
	}
	bn.chatLog = slices.Insert(bn.chatLog, i, entry)
}

// ChatPage returns up to limit lines older than a cursor, oldest first, whose
// text or nickname contains a text in any case, and the cursor for the lines
// before those. No cursor starts at the newest; an empty one returned means that
// there is nothing older.
//
// The cursor names the last line that was looked at, so lines that arrive or are
// recovered between two pages move nothing.
func (bn *Model) ChatPage(before, query string, limit int) (lines []pb.ChatEntry, next string, err error) {
	query = strings.ToLower(query)
	bn.chatMu.Lock()
	defer bn.chatMu.Unlock()
	i := len(bn.chatLog)
	if before != "" {
		if i, err = bn.chatAtLocked(before); err != nil {
			return nil, "", err
		}
	}
	lines = []pb.ChatEntry{}
	for i--; i >= 0; i-- {
		if len(lines) == limit {
			next = bn.chatCursorLocked(i + 1)
			break
		}
		e := bn.chatLog[i]
		if query == "" || strings.Contains(strings.ToLower(e.Text), query) || strings.Contains(strings.ToLower(e.Nick), query) {
			lines = append(lines, e)
		}
	}
	slices.Reverse(lines)
	return lines, next, nil
}

func chatSum(e pb.ChatEntry) string {
	data, _ := json.Marshal(e.Bare())
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:8])
}

// chatCursorLocked names a line by its time, its hash, and how many like it come
// after it: the same thing can be said twice in one second.
func (bn *Model) chatCursorLocked(at int) string {
	e, same := bn.chatLog[at], 0
	for _, o := range bn.chatLog[at+1:] {
		if o.Bare() == e.Bare() {
			same++
		}
	}
	return fmt.Sprintf("%d.%s.%d", e.TS, chatSum(e), same)
}

// chatAtLocked finds the line of a cursor. One that is no longer kept was the
// oldest, so nothing is left before it.
func (bn *Model) chatAtLocked(cursor string) (int, error) {
	parts := strings.Split(cursor, ".")
	if len(parts) != 3 {
		return 0, fmt.Errorf("malformed chat cursor %q", cursor)
	}
	ts, err := strconv.ParseInt(parts[0], 10, 64)
	same, err2 := strconv.Atoi(parts[2])
	if err != nil || err2 != nil {
		return 0, fmt.Errorf("malformed chat cursor %q", cursor)
	}
	for i := len(bn.chatLog) - 1; i >= 0; i-- {
		if e := bn.chatLog[i]; e.TS == ts && chatSum(e) == parts[1] {
			if same == 0 {
				return i, nil
			}
			same--
		}
	}
	return 0, nil
}

// SharedChat is the history a joiner may have: no direct messages, which are
// nobody else's business, and no notices, which each node makes for itself.
func (bn *Model) SharedChat(since int64, limit int) []pb.ChatEntry {
	bn.chatMu.Lock()
	defer bn.chatMu.Unlock()
	var out []pb.ChatEntry
	for i := len(bn.chatLog) - 1; i >= 0 && len(out) < limit; i-- {
		e := bn.chatLog[i]
		if e.TS >= since && (e.Kind == pb.ChatMsg || e.Kind == pb.ChatAction) {
			out = append(out, e)
		}
	}
	slices.Reverse(out)
	return out
}

// WantedChat is how many lines of history this node keeps, and from when on it
// may lack some. A first history is asked for whole.
func (bn *Model) WantedChat() (lines int, since int64) {
	bn.chatMu.Lock()
	defer bn.chatMu.Unlock()
	if bn.chatFull {
		for i := len(bn.chatLog) - 1; i >= 0; i-- {
			e := bn.chatLog[i]
			if e.Kind == pb.ChatMsg || e.Kind == pb.ChatAction {
				since = e.TS - 3600
				break
			}
		}
	}
	return max(chatRing, bn.chatKeep), max(0, since)
}

// GotChatHistory notes that a peer has given all of the history it had.
func (bn *Model) GotChatHistory() {
	bn.chatMu.Lock()
	bn.chatFull = true
	bn.chatMu.Unlock()
}

// ChatOf returns signed lines of another author, by node id and sequence.
func (bn *Model) ChatOf(node string, seqs []uint64) (found []pb.ChatEntry) {
	bn.chatMu.Lock()
	defer bn.chatMu.Unlock()
	for _, e := range bn.chatLog {
		if e.Node == node && e.Sig != "" && slices.Contains(seqs, e.Seq) {
			found = append(found, e)
		}
	}
	return found
}

// ChatMember is the member whose signature is on the newest line of an author
// here, or "" if there is none.
func (bn *Model) ChatMember(node string) string {
	lines := bn.chatSnapshot()
	for i := len(lines) - 1; i >= 0; i-- {
		e := lines[i]
		if e.Node == node && e.Sig != "" {
			if member := e.Message().Author(); member != "" {
				return member
			}
		}
	}
	return ""
}

func (bn *Model) chatSnapshot() []pb.ChatEntry {
	bn.chatMu.Lock()
	defer bn.chatMu.Unlock()
	return slices.Clone(bn.chatLog)
}
