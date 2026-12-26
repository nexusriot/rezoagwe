package model

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"

	pb "github.com/nexusriot/rezoagwe/pkg/proto"
)

// treeHash is the fold kept at each tree node: an XOR of entry hashes, so it
// does not depend on the order entries were learned in and can be updated in
// place when one of them changes.
type treeHash [16]byte

func (h *treeHash) xor(o treeHash) {
	for i := range h {
		h[i] ^= o[i]
	}
}

const (
	treeNodes  = 1 + 16 + 256 + 4096
	treeLeaves = 4096
)

// keyTree is a fixed three-level tree over the hash of the key name. It is
// maintained on every mutation, which is what makes comparing two stores cost
// what differs between them instead of what they hold.
type keyTree struct {
	hash [treeNodes]treeHash
	keys [treeNodes]int
	leaf [treeLeaves]map[string]struct{}
}

// levelStart is the index of a level's first node.
func levelStart(level int) int { return [...]int{0, 1, 17, 273}[level] }

// leafOf is the leaf a key hangs from: the first three hex digits of the hash
// of its name.
func leafOf(key string) int {
	sum := sha256.Sum256([]byte(key))
	return int(sum[0])<<4 | int(sum[1])>>4
}

func (t *keyTree) fold(leaf int, h treeHash, delta int) {
	for level := 0; level <= pb.TreeDepth; level++ {
		i := levelStart(level) + leaf>>(4*(pb.TreeDepth-level))
		t.hash[i].xor(h)
		t.keys[i] += delta
	}
}

func (t *keyTree) add(key string, h treeHash) {
	leaf := leafOf(key)
	if t.leaf[leaf] == nil {
		t.leaf[leaf] = make(map[string]struct{})
	}
	t.leaf[leaf][key] = struct{}{}
	t.fold(leaf, h, 1)
}

func (t *keyTree) remove(key string, h treeHash) {
	leaf := leafOf(key)
	delete(t.leaf[leaf], key)
	t.fold(leaf, h, -1)
}

// treeIndex resolves a hex prefix to its level and position within it.
func treeIndex(prefix string) (level, pos int, ok bool) {
	if len(prefix) > pb.TreeDepth {
		return 0, 0, false
	}
	for _, c := range []byte(prefix) {
		switch {
		case c >= '0' && c <= '9':
			pos = pos<<4 | int(c-'0')
		case c >= 'a' && c <= 'f':
			pos = pos<<4 | int(c-'a'+10)
		default:
			return 0, 0, false
		}
	}
	return len(prefix), pos, true
}

func (t *keyTree) node(prefix string) (pb.TreeNode, bool) {
	level, pos, ok := treeIndex(prefix)
	if !ok {
		return pb.TreeNode{}, false
	}
	i := levelStart(level) + pos
	return pb.TreeNode{Prefix: prefix, Hash: hex.EncodeToString(t.hash[i][:]), Keys: t.keys[i]}, true
}

// each visits every key under a prefix.
func (t *keyTree) each(prefix string, f func(key string)) {
	level, pos, ok := treeIndex(prefix)
	if !ok {
		return
	}
	shift := 4 * (pb.TreeDepth - level)
	for leaf := pos << shift; leaf < (pos+1)<<shift; leaf++ {
		for k := range t.leaf[leaf] {
			f(k)
		}
	}
}

// TreeNode summarises the keys under a hex prefix of their hash; false if the
// prefix is not one this tree has.
func (kv *KVStore) TreeNode(prefix string) (pb.TreeNode, bool) {
	kv.mu.RLock()
	defer kv.mu.RUnlock()
	return kv.tree.node(prefix)
}

// TreeSummary is one level of the tree, for a StateRequest: the hashes of its
// nodes in order, in base64. It takes the shallowest level with a node per key,
// and is empty when there is nothing to summarise.
func (kv *KVStore) TreeSummary(maxDepth int) string {
	kv.mu.RLock()
	defer kv.mu.RUnlock()
	keys := kv.tree.keys[0]
	if keys == 0 {
		return ""
	}
	depth := 1
	for depth < maxDepth && 1<<(4*depth) < keys {
		depth++
	}
	var raw []byte
	for _, h := range kv.tree.hash[levelStart(depth):][:1<<(4*depth)] {
		raw = append(raw, h[:]...)
	}
	return base64.StdEncoding.EncodeToString(raw)
}

func parseTreeSummary(s string) (hashes []treeHash, depth int, ok bool) {
	raw, err := base64.StdEncoding.DecodeString(s)
	if err != nil {
		return nil, 0, false
	}
	for depth = 1; depth <= pb.TreeDepth; depth++ {
		if len(raw) == len(treeHash{})<<(4*depth) {
			hashes = make([]treeHash, 1<<(4*depth))
			for i := range hashes {
				copy(hashes[i][:], raw[i*len(treeHash{}):])
			}
			return hashes, depth, true
		}
	}
	return nil, 0, false
}

// CompareTree answers a peer's tree nodes: for each that differs from this
// store's, the nodes beneath it, or the entries themselves once there are few
// enough or nothing is beneath it.
//
// maxNodes and maxEntries bound the answer. The caller shuffles what it asks
// about, so differences past the budget are reached on a later round even when
// some that never go away — a key one side refuses to hold — always come first.
func (kv *KVStore) CompareTree(nodes []pb.TreeNode, maxNodes, maxEntries int) ([]pb.TreeNode, []pb.TreeLeaf) {
	kv.mu.RLock()
	defer kv.mu.RUnlock()
	var below []pb.TreeNode
	var leaves []pb.TreeLeaf
	listed := 0
	for _, theirs := range nodes {
		ours, ok := kv.tree.node(theirs.Prefix)
		if !ok || ours.Hash == theirs.Hash {
			continue
		}
		if len(theirs.Prefix) == pb.TreeDepth || (theirs.Keys >= 0 && ours.Keys+theirs.Keys <= pb.TreeLeafKeys) {
			if listed > 0 && listed+ours.Keys > maxEntries {
				continue
			}
			leaf := pb.TreeLeaf{Prefix: theirs.Prefix}
			kv.tree.each(theirs.Prefix, func(k string) {
				leaf.Entries = append(leaf.Entries, kv.store[k].keyVersion(k))
			})
			sortKeyVersions(leaf.Entries)
			leaves = append(leaves, leaf)
			listed += len(leaf.Entries) + 1
			continue
		}
		if len(below)+16 > maxNodes {
			continue
		}
		for _, d := range "0123456789abcdef" {
			child, _ := kv.tree.node(theirs.Prefix + string(d))
			below = append(below, child)
		}
	}
	return below, leaves
}

// ReconcileLeaf compares everything a peer holds under a prefix with what is
// here, and returns what to send it and what to ask for.
func (kv *KVStore) ReconcileLeaf(leaf pb.TreeLeaf) (push []pb.KVUpdate, pull []string) {
	kv.mu.RLock()
	defer kv.mu.RUnlock()
	seen := make(map[string]struct{}, len(leaf.Entries))
	send := func(k string, e kvEntry) {
		if u, ok := kv.updateOf(k, e); ok {
			push = append(push, u)
		}
	}
	for _, adv := range leaf.Entries {
		seen[adv.Key] = struct{}{}
		local, ok := kv.store[adv.Key]
		if !ok || kv.isBarred(adv.Key) {
			pull = append(pull, adv.Key)
			continue
		}
		give, take := local.compare(adv)
		if give {
			send(adv.Key, local)
		}
		if take {
			pull = append(pull, adv.Key)
		}
	}
	kv.tree.each(leaf.Prefix, func(k string) {
		if _, ok := seen[k]; !ok {
			send(k, kv.store[k])
		}
	})
	return push, pull
}
