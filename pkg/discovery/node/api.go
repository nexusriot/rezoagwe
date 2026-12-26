package node

import (
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/nexusriot/rezoagwe/pkg/discovery/model"
	"github.com/nexusriot/rezoagwe/pkg/discovery/topology"
	pb "github.com/nexusriot/rezoagwe/pkg/proto"
	"github.com/nexusriot/rezoagwe/pkg/vault"
)

// Join runs the bootstrap handshake and the initial state pull. It dials
// bootstrap and a peer, either of which can block on an unreachable host, so a
// front end should call it on its own goroutine.
func (n *Node) Join() { n.join() }

// Set writes a key and replicates it. A non-zero ttl expires the key on every
// replica at the same instant.
//
// The error says why a write did not land — a size or key limit, or a value
// no peer could ever be sent. A caller that ignores it is telling someone a
// write succeeded when the store refused it, which is what the HTTP gateway
// used to do.
func (n *Node) Set(key, value string, ttl time.Duration) (pb.KVUpdate, error) {
	return n.write(key, value, ttl, nil)
}

// CompareAndSet writes only if the key currently holds expect. A zero expect
// requires the key to be absent on this replica. It is not a distributed lock:
// partitioned replicas can both accept a claim. A refused swap returns
// model.ErrVersionMismatch, which a caller must tell apart from a refusal for
// size: one means "someone got there first", the other "this will never work".
func (n *Node) CompareAndSet(key, value string, ttl time.Duration, expect pb.Version) (pb.KVUpdate, error) {
	return n.write(key, value, ttl, &expect)
}

func (n *Node) write(key, value string, ttl time.Duration, expect *pb.Version) (pb.KVUpdate, error) {
	opt := model.WriteOptions{Expect: expect}
	if ttl > 0 {
		opt.ExpiresAt = time.Now().Add(ttl).Unix()
	}
	u, err := n.Model.Store.Write(key, value, opt)
	if err != nil {
		if errors.Is(err, model.ErrVersionMismatch) {
			n.Metrics.KVCASFailures.Add(1)
		}
		return u, err
	}
	n.published(u)
	return u, nil
}

// published counts a local write and replicates it.
func (n *Node) published(u pb.KVUpdate) {
	n.Metrics.KVLocalWrites.Add(1)
	n.replicate(u)
	n.ev.KVChanged()
}

// replicate sends one update to every peer, under the kind its type needs.
func (n *Node) replicate(u pb.KVUpdate) {
	if u.Type != "" {
		n.broadcast(pb.KindTyped, pb.KVBatch{Updates: []pb.KVUpdate{u}})
		return
	}
	if u.Version.Node != n.Model.NodeID && n.Members.Managed() {
		// Out of an import: passed on, not written here.
		n.broadcast(pb.KindKVBatch, pb.KVBatch{Updates: []pb.KVUpdate{u}})
		return
	}
	n.broadcast(pb.KindKV, u)
}

// Increment adds delta to a counter, creating it at zero, and returns the new
// total. Concurrent increments on different nodes all count.
func (n *Node) Increment(key string, delta int64) (model.Entry, error) {
	return n.typed(n.Model.Store.Increment(key, delta))
}

// AddElement adds an element to a set, creating it empty.
func (n *Node) AddElement(key, elem string) (model.Entry, error) {
	return n.typed(n.Model.Store.AddElement(key, elem))
}

// RemoveElement removes an element from a set. Removing one that is not there
// is not an error. An add made elsewhere at the same time survives it.
func (n *Node) RemoveElement(key, elem string) (model.Entry, error) {
	u, err := n.Model.Store.RemoveElement(key, elem)
	if err == nil && u.Key == "" && u.Version.Zero() {
		e, _ := n.Model.Store.GetEntry(key)
		return e, nil
	}
	return n.typed(u, err)
}

func (n *Node) typed(u pb.KVUpdate, err error) (model.Entry, error) {
	if err != nil {
		return model.Entry{}, err
	}
	n.published(u)
	return model.Entry{Key: u.Key, Value: pb.RenderTyped(u.Type, u.Value), Version: u.Version, Type: u.Type}, nil
}

// Delete tombstones a key and replicates the tombstone.
func (n *Node) Delete(key string) (pb.KVUpdate, error) {
	return n.remove(key, nil)
}

// CompareAndDelete deletes only if the key currently holds expect.
func (n *Node) CompareAndDelete(key string, expect pb.Version) (pb.KVUpdate, error) {
	return n.remove(key, &expect)
}

func (n *Node) remove(key string, expect *pb.Version) (pb.KVUpdate, error) {
	u, err := n.Model.Store.Remove(key, model.WriteOptions{Expect: expect})
	if err != nil {
		if errors.Is(err, model.ErrVersionMismatch) {
			n.Metrics.KVCASFailures.Add(1)
		}
		return u, err
	}
	n.published(u)
	return u, nil
}

// Version is what the program reports.
func (n *Node) Version() string { return n.cfg.Version }

func (n *Node) Get(key string) (string, bool) { return n.Model.Store.Get(key) }

func (n *Node) Entry(key string) (model.Entry, bool) { return n.Model.Store.GetEntry(key) }

func (n *Node) Entries() []model.Entry { return n.Model.Store.Entries() }

func (n *Node) History(key string) []model.HistoryEntry { return n.Model.Store.History(key) }

// PeerInfo is a peer as this node currently sees it.
type PeerInfo struct {
	Addr     string `json:"addr"`
	Nick     string `json:"nick,omitempty"`
	LastSeen int64  `json:"last_seen,omitempty"`
	AgeSec   int64  `json:"age_sec"`
}

// Peers lists known peers, sorted by address.
func (n *Node) Peers() []PeerInfo {
	addrs := n.Model.GetNodes()
	out := make([]PeerInfo, 0, len(addrs))
	for _, a := range addrs {
		info := PeerInfo{Addr: a, Nick: n.Model.NickOf(a)}
		if ts, ok := n.Model.LastSeen(a); ok {
			info.LastSeen = ts.Unix()
			info.AgeSec = int64(time.Since(ts).Seconds())
		}
		out = append(out, info)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Addr < out[j].Addr })
	return out
}

// Topology assembles the cluster graph from this node's peer table and the
// peer lists its peers have gossiped.
func (n *Node) Topology() topology.Graph {
	peers := make([]topology.Peer, 0)
	for _, p := range n.Peers() {
		tp := topology.Peer{Addr: p.Addr, Nick: p.Nick}
		if p.LastSeen > 0 {
			tp.LastSeen = time.Unix(p.LastSeen, 0)
		}
		peers = append(peers, tp)
	}
	return topology.Build(topology.Input{
		SelfAddr: n.cfg.AdvertiseAddr,
		SelfNick: n.Model.Nick(),
		Peers:    peers,
		Views:    n.Model.PeerViews(),
		Now:      time.Now(),
	})
}

// Chat returns the chat log, oldest first.
func (n *Node) Chat() []pb.ChatEntry { return n.Model.ChatLog() }

// ExportFile is the on-disk interchange format. It carries versions, so an
// import can merge into a live cluster without pretending the data is new.
type ExportFile struct {
	Node       string        `json:"node"`
	Cluster    string        `json:"cluster"`
	ExportedAt int64         `json:"exported_at"`
	Entries    []pb.KVUpdate `json:"entries"`
}

// Export serialises the whole store, tombstones included.
func (n *Node) Export() ([]byte, error) {
	return json.MarshalIndent(ExportFile{
		Node:       n.cfg.AdvertiseAddr,
		Cluster:    n.cfg.Cluster,
		ExportedAt: time.Now().Unix(),
		Entries:    n.Model.Store.Updates(),
	}, "", "  ")
}

// readExport reads an export. One that is encrypted is opened if it is a snapshot
// of a node with this node's storage key; a password never gets here.
func (n *Node) readExport(data []byte) (f ExportFile, err error) {
	data, _, err = n.cfg.Vault.Open(vault.Export, data)
	if errors.Is(err, vault.ErrLocked) {
		return f, fmt.Errorf("this export is %w; rezoagwectl and the apps ask for its password", err)
	}
	if err == nil {
		err = json.Unmarshal(data, &f)
	}
	return f, err
}

// Import loads an export.
//
// asLocalWrites decides how the data joins the cluster: preserving the exported
// versions merges it under the usual last-write-wins rule (so an entry older
// than what the cluster holds is correctly ignored), while re-stamping every
// entry as a fresh local write forces it to win. The first is a restore, the
// second is a seed.
func (n *Node) Import(data []byte, asLocalWrites bool) (int, error) {
	res, err := n.ImportEntries(data, asLocalWrites)
	return res.Applied, err
}

// ImportResult is what an import did with the entries it was given.
type ImportResult struct {
	Applied int `json:"applied"`
	// Refused counts entries this node would not store at all, as opposed to
	// ones it already held something newer for.
	Refused int `json:"refused"`
	// Refusal explains the first refusal, naming its key.
	Refusal string `json:"refusal,omitempty"`
}

func (r *ImportResult) refuse(key string, err error) {
	r.Refused++
	if r.Refusal == "" {
		r.Refusal = fmt.Sprintf("%s: %s", preview(key), err)
	}
}

// ImportEntries is Import, and additionally says which entries were refused. An
// entry over a store limit used to be counted as applied in seed mode and
// passed over in silence in merge mode.
func (n *Node) ImportEntries(data []byte, asLocalWrites bool) (ImportResult, error) {
	var res ImportResult
	if err := n.Members.CheckWrite(); err != nil {
		return res, err
	}
	f, err := n.readExport(data)
	if err != nil {
		return res, err
	}
	for _, u := range f.Entries {
		if asLocalWrites {
			var err error
			if u.Action == pb.KVDelete {
				_, err = n.Delete(u.Key)
			} else {
				var ttl time.Duration
				if u.ExpiresAt > 0 {
					ttl = time.Until(time.Unix(u.ExpiresAt, 0))
					if ttl <= 0 {
						continue // already expired; nothing to seed
					}
				}
				opt := model.WriteOptions{Type: u.Type, Replace: true}
				if ttl > 0 {
					opt.ExpiresAt = u.ExpiresAt
				}
				var written pb.KVUpdate
				if written, err = n.Model.Store.Write(u.Key, u.Value, opt); err == nil {
					n.published(written)
				}
			}
			if err != nil {
				res.refuse(u.Key, err)
			} else {
				res.Applied++
			}
			continue
		}
		if f.Cluster != n.cfg.Cluster {
			u.By, u.Sig, u.Was = "", "", "" // signed for the other one
		}
		applied, err := n.merge(u)
		if err != nil {
			res.refuse(u.Key, err)
		} else if applied {
			res.Applied++
			n.replicate(u)
		}
	}
	if res.Refused > 0 {
		n.logActivity("import refused %d entr%s, first %s", res.Refused, plural(res.Refused), res.Refusal)
	}
	if res.Applied > 0 {
		n.logActivity("imported %d entr%s", res.Applied, plural(res.Applied))
		n.ev.KVChanged()
	}
	return res, nil
}

// Status is a snapshot of node health for status bars and /health.
type Status struct {
	Addr       string `json:"addr"`
	Nick       string `json:"nick"`
	NodeID     string `json:"node_id"`
	Cluster    string `json:"cluster"`
	Peers      int    `json:"peers"`
	Keys       int    `json:"keys"`
	Tombstones int    `json:"tombstones"`
	UptimeSec  int64  `json:"uptime_sec"`
	Connected  bool   `json:"connected"`
}

func (n *Node) Status() Status {
	peers := len(n.Model.GetNodes())
	return Status{
		Addr:       n.cfg.AdvertiseAddr,
		Nick:       n.Model.Nick(),
		NodeID:     n.Model.NodeID,
		Cluster:    n.cfg.Cluster,
		Peers:      peers,
		Keys:       n.Model.Store.Len(),
		Tombstones: n.Model.Store.Tombstones(),
		UptimeSec:  int64(n.Uptime().Seconds()),
		Connected:  peers > 0,
	}
}
