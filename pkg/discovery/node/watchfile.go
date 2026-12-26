package node

import (
	"encoding/json"
	"fmt"
	"os"

	log "github.com/sirupsen/logrus"

	"github.com/nexusriot/rezoagwe/pkg/discovery/model"
	"github.com/nexusriot/rezoagwe/pkg/hooks"
	pb "github.com/nexusriot/rezoagwe/pkg/proto"
	"github.com/nexusriot/rezoagwe/pkg/vault"
)

// The recent events go to a file when a node stops, so that watchers and hooks can
// carry on where they were once it runs again.
//
// That is only right if nothing happened in between that the events do not tell of.
// So the file names the exact contents of the store it goes with, and it is removed
// as soon as it is read: a node that crashes leaves none, and watchers are told to
// take a new snapshot, as they always were.
type watchFile struct {
	Epoch  string                    `json:"epoch"`
	Seq    uint64                    `json:"seq"`
	Store  string                    `json:"store"`
	Events []model.KVEvent           `json:"events"`
	Hooks  map[string][]hooks.Change `json:"hooks,omitempty"`
}

func watchPath(cfg Config) string {
	if cfg.DataPath == "" {
		return ""
	}
	return cfg.DataPath + ".events"
}

// storeState names what the store holds, tombstones included.
func (n *Node) storeState() string {
	return fmt.Sprintf("%d:%s", n.Model.Store.Clock(), n.Model.Store.TreeSummary(pb.TreeDepth))
}

// resumeWatches takes up what the last run left, and returns what its hooks had not
// handled: nil if that is not known.
func (n *Node) resumeWatches() map[string][]hooks.Change {
	path := watchPath(n.cfg)
	if path == "" {
		return nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	if err := os.Remove(path); err != nil {
		// It would be believed a second time, after this run's changes.
		log.Errorf("recent changes: %s", err)
		return nil
	}
	var f watchFile
	plain, _, err := n.cfg.Vault.Open(vault.Events, data)
	if err == nil {
		err = json.Unmarshal(plain, &f)
	}
	if err != nil {
		log.Errorf("recent changes: %s", err)
		return nil
	}
	if f.Epoch == "" || f.Store != n.storeState() || uint64(len(f.Events)) > f.Seq {
		return nil
	}
	for i, ev := range f.Events {
		if ev.ID != eventID(f.Epoch, f.Seq-uint64(len(f.Events)-1-i)) {
			return nil
		}
		n.watchBytes += eventSize(ev)
	}
	n.watchEpoch, n.eventSeq, n.watchHistory = f.Epoch, f.Seq, f.Events
	n.resumedAt = f.Seq
	return f.Hooks
}

// keepWatches writes the file. The store is closed by then.
func (n *Node) keepWatches() {
	path := watchPath(n.cfg)
	if h := n.Model.PersistenceHealth(); path == "" || h.Error != "" || h.Pending {
		return
	}
	n.watchMu.Lock()
	f := watchFile{Epoch: n.watchEpoch, Seq: n.eventSeq, Store: n.storeState(), Events: n.watchHistory}
	n.watchMu.Unlock()
	if n.hooks != nil {
		f.Hooks = n.hooks.Pending()
	} else if f.Seq == n.resumedAt {
		f.Hooks = n.hooksPending // a run without them in which they missed nothing
	}
	if f.Epoch == "" {
		if n.hooks == nil {
			return // nobody watched and nothing changed
		}
		f.Epoch = newEpoch()
	}
	data, err := json.Marshal(f)
	if err == nil {
		err = os.WriteFile(path+".tmp", n.cfg.Vault.Seal(vault.Events, data), 0o600)
	}
	if err == nil {
		err = os.Rename(path+".tmp", path)
	}
	if err != nil {
		os.Remove(path + ".tmp")
		log.Errorf("recent changes: %s", err)
	}
}

// startHooks runs the hooks from where the last run left them.
func (n *Node) startHooks() {
	if n.hooks == nil {
		return
	}
	n.hooks.Resume(n.hooksPending, n.Model.Store.Keys)
	n.hooks.Start()
}

// hookEvent describes a key for a hook as it is now.
func (n *Node) hookEvent(key string) hooks.Event {
	ev := hooks.Event{Key: key, Action: hooks.Delete, Node: n.Addr()}
	e, ok := n.Entry(key)
	if !ok {
		return ev
	}
	ev.Action, ev.Type, ev.Version, ev.ExpiresAt, ev.Private = hooks.Set, e.Type, formatVersion(e.Version), e.ExpiresAt, string(e.Private)
	text, enc := pb.EncodeValue(e.Value)
	return ev.WithValue(e.Value, text, enc)
}

// HookStatus is how the hooks are doing.
func (n *Node) HookStatus() []hooks.Status {
	if n.hooks == nil {
		return []hooks.Status{}
	}
	return n.hooks.Status()
}
