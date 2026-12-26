package model

import (
	"sort"

	pb "github.com/nexusriot/rezoagwe/pkg/proto"
)

// With write rules a store can hold entries that nobody else would take: written
// before the rule was made, or before this node heard of it. They stay readable,
// but are barred: between nodes they count as absent. So a peer sends what it has
// for the key, and that replaces them whatever its version. If their version still
// counted, a write that no other node accepted would keep this one from ever
// taking those that all others do.

// SetBar has f decide which entries are barred, now and whenever one is stored. It
// gets no value. Nil bars nothing. f must not use the store.
func (kv *KVStore) SetBar(f func(pb.KVUpdate) bool) {
	kv.mu.Lock()
	defer kv.mu.Unlock()
	kv.bar = f
	for k, e := range kv.store {
		if was, is := kv.isBarred(k), f != nil && f(entryUpdate(k, e)); was && !is {
			kv.unbarLocked(k)
		} else if is && !was {
			kv.tree.remove(k, e.treeHash(k))
			kv.barLocked(k)
		}
	}
}

func (kv *KVStore) isBarred(key string) bool {
	_, ok := kv.barred[key]
	return ok
}

func (kv *KVStore) barLocked(key string) {
	if kv.barred == nil {
		kv.barred = map[string]struct{}{}
	}
	kv.barred[key] = struct{}{}
}

// unbarLocked has a barred entry count like any other.
func (kv *KVStore) unbarLocked(key string) {
	if kv.isBarred(key) {
		delete(kv.barred, key)
		kv.tree.add(key, kv.store[key].treeHash(key))
	}
}

// Barred lists the keys whose entry is barred, sorted.
func (kv *KVStore) Barred() []string {
	kv.mu.RLock()
	defer kv.mu.RUnlock()
	out := make([]string, 0, len(kv.barred))
	for k := range kv.barred {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
