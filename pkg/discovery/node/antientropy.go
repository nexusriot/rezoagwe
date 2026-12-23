package node

import (
	"encoding/json"
	"fmt"
	pb "github.com/nexusriot/rezoagwe/pkg/proto"
)

// batchBytes is the soft byte budget for one KVBatch datagram, leaving room for
// the frame header under the practical UDP limit.
const batchBytes = 48 << 10

// batchEntries caps the entries in one batch regardless of size.
const batchEntries = 64

// antiEntropyRound advertises a slice of the local keyspace to one peer.
//
// This is what closes the last correctness gap in the replication model: a
// dropped KV datagram was previously never re-sent, so two stores stayed
// divergent until the next overlapping write. The digest carries versions, not
// values, so a round is cheap; the peer answers with exactly the repairs that
// are needed in either direction.
//
// The cursor walks the sorted keyspace so a store larger than one digest is
// still covered completely, batch by batch, instead of endlessly re-comparing
// the first N keys. There is one cursor per peer: a shared cursor split the
// keyspace among whichever peers the random target happened to pick, so
// covering the whole store against any one peer took as many wraps as there
// were peers.
func (n *Node) antiEntropyRound(target string) {
	if target == "" {
		return
	}
	n.limitsMu.Lock()
	tree := n.peerTrees[target]
	n.limitsMu.Unlock()
	if tree {
		root, _ := n.Model.Store.TreeNode("")
		n.Metrics.AERounds.Add(1)
		n.send(target, pb.KindTree, pb.TreeDigest{From: n.cfg.AdvertiseAddr, Nodes: []pb.TreeNode{root}})
		return
	}
	// A peer that has not said it understands the tree gets the flat digest.
	n.aeMu.Lock()
	if n.aeCursors == nil {
		n.aeCursors = make(map[string]string)
	}
	d := n.Model.Store.Digest(n.aeCursors[target], n.cfg.DigestBatch)
	if d.Hi == "" {
		delete(n.aeCursors, target) // covered the tail of the keyspace; start over
	} else if len(d.Entries) > 0 {
		n.aeCursors[target] = d.Entries[len(d.Entries)-1].Key
	}
	n.aeMu.Unlock()

	d.From = n.cfg.AdvertiseAddr
	n.Metrics.AERounds.Add(1)
	n.send(target, pb.KindDigest, d)
}

// forgetPeerCursor drops a departed peer's cursor, so its address does not
// accumulate in a long-running node and a peer that returns starts a clean
// sweep rather than resuming a walk from before it left.
func (n *Node) forgetPeerCursor(addr string) {
	n.aeMu.Lock()
	delete(n.aeCursors, addr)
	n.limitsMu.Lock()
	delete(n.peerLimits, addr)
	delete(n.peerTrees, addr)
	n.limitsMu.Unlock()
	n.aeMu.Unlock()
}

// handleDigest answers a peer's digest: push what this node holds and the peer
// does not (or holds staler), pull what the peer holds and this node does not.
func (n *Node) handleDigest(body []byte) {
	var d pb.Digest
	if !n.unmarshal(body, &d) {
		return
	}
	n.Model.TouchPeer(d.From)
	push, pull := n.Model.Store.Reconcile(d, n.cfg.MaxPush, n.cfg.MaxPull)
	n.exchange(d.From, push, pull)
}

// exchange sends a peer what it lacks and asks for what this node does.
func (n *Node) exchange(peer string, push []pb.KVUpdate, pull []string) {
	if len(push) > 0 {
		n.Metrics.AEPushed.Add(uint64(len(push)))
		n.logActivity("anti-entropy: pushing %d entr%s to %s",
			len(push), plural(len(push)), n.peerName(peer))
		n.sendUpdates(peer, push)
	}
	if len(pull) > 0 {
		n.Metrics.AEPulled.Add(uint64(len(pull)))
		n.logActivity("anti-entropy: pulling %d entr%s from %s",
			len(pull), plural(len(pull)), n.peerName(peer))
		n.send(peer, pb.KindPullRequest, pb.PullRequest{From: n.cfg.AdvertiseAddr, Keys: pull})
	}
}

// One answer in a tree exchange carries at most this many nodes, and lists at
// most this many entries beyond its first leaf.
const (
	treeMaxNodes   = 512
	treeMaxEntries = 1024
)

// handleTree takes one step of a tree comparison: go one level down wherever
// the peer's nodes differ from this store's, and repair whatever leaves it
// listed. Only the receiver of a leaf acts on it, so nothing is repaired twice.
func (n *Node) handleTree(body []byte) {
	var d pb.TreeDigest
	if !n.unmarshal(body, &d) || d.From == "" {
		return
	}
	n.Model.TouchPeer(d.From)
	n.rndMu.Lock()
	n.rnd.Shuffle(len(d.Nodes), func(i, j int) { d.Nodes[i], d.Nodes[j] = d.Nodes[j], d.Nodes[i] })
	n.rndMu.Unlock()
	below, leaves := n.Model.Store.CompareTree(d.Nodes, treeMaxNodes, treeMaxEntries)
	if len(below) > 0 || len(leaves) > 0 {
		n.send(d.From, pb.KindTree, pb.TreeDigest{From: n.cfg.AdvertiseAddr, Nodes: below, Leaves: leaves})
	}
	var push []pb.KVUpdate
	var pull []string
	for _, leaf := range d.Leaves {
		give, take := n.Model.Store.ReconcileLeaf(leaf)
		push, pull = append(push, give...), append(pull, take...)
	}
	n.exchange(d.From, push, pull)
}

func (n *Node) handlePullRequest(body []byte) {
	var req pb.PullRequest
	if !n.unmarshal(body, &req) {
		return
	}
	n.Model.TouchPeer(req.From)
	updates := n.Model.Store.UpdatesFor(req.Keys)
	if len(updates) == 0 {
		return
	}
	n.sendUpdates(req.From, updates)
}

// sendUpdates ships updates as one or more batches, splitting on a byte budget
// so a repair of large values does not build a datagram nothing can carry.
type repairJob struct {
	addr    string
	updates []pb.KVUpdate
}

func (n *Node) sendUpdates(addr string, updates []pb.KVUpdate) {
	select {
	case <-n.stop:
		return
	default:
	}
	select {
	case n.bulk <- repairJob{addr, updates}:
	default:
		n.logActivity("repair queue full; deferring updates to next anti-entropy round")
	}
}
func (n *Node) repairWorker() {
	for {
		select {
		case <-n.stop:
			return
		case job := <-n.bulk:
			n.sendRepair(job.addr, job.updates)
		}
	}
}
func (n *Node) ReplicationWarnings() []string {
	n.limitsMu.Lock()
	defer n.limitsMu.Unlock()
	out := []string{}
	for addr, l := range n.peerLimits {
		if l.MaxKeys != n.cfg.Limits.MaxKeys || l.MaxValueBytes != n.cfg.Limits.MaxValueBytes {
			out = append(out, fmt.Sprintf("%s advertises max_value_bytes=%d, max_keys=%d; unequal limits can prevent convergence", addr, l.MaxValueBytes, l.MaxKeys))
		}
	}
	return out
}
func (n *Node) sendRepair(addr string, updates []pb.KVUpdate) {
	n.limitsMu.Lock()
	limits := n.peerLimits[addr]
	n.limitsMu.Unlock()
	// Typed values travel under a kind of their own (pb.KindTyped).
	var typed []pb.KVUpdate
	plain := updates[:0:0]
	for _, u := range updates {
		if u.Type != "" {
			typed = append(typed, u)
		} else {
			plain = append(plain, u)
		}
	}
	n.sendBatches(addr, pb.KindKVBatch, plain, limits)
	n.sendBatches(addr, pb.KindTyped, typed, limits)
}

func (n *Node) sendBatches(addr string, kind pb.MessageKind, updates []pb.KVUpdate, limits pb.StoreLimits) {
	batch := make([]pb.KVUpdate, 0, batchEntries)
	size := 0
	flush := func() {
		if len(batch) == 0 {
			return
		}
		n.send(addr, kind, pb.KVBatch{Updates: batch})
		batch = make([]pb.KVUpdate, 0, batchEntries)
		size = 0
	}
	for _, u := range updates {
		// Rough per-entry overhead for the JSON keys and the version object.
		if u.Action == pb.KVSet && limits.MaxValueBytes > 0 && len(u.Value) > limits.MaxValueBytes {
			continue
		}
		encoded, _ := json.Marshal(u)
		entrySize := len(encoded) + 1
		if len(batch) > 0 && (size+entrySize > batchBytes || len(batch) >= batchEntries) {
			flush()
		}
		batch = append(batch, u)
		size += entrySize
	}
	flush()
}

func (n *Node) peerName(addr string) string {
	if nick := n.Model.NickOf(addr); nick != "" {
		return nick
	}
	return addr
}

func plural(n int) string {
	if n == 1 {
		return "y"
	}
	return "ies"
}
