package model

import (
	"sort"
	"strings"
	"sync"

	pb "github.com/nexusriot/rezoagwe/pkg/proto"
)

// keyIndex is every key of the store in order, tombstones included. Changes are
// noted as they come and folded in when somebody next reads it, so a burst of
// writes costs one pass over the keys and a page of a listing no sort at all.
type keyIndex struct {
	mu     sync.Mutex
	sorted []string // never changed in place: readers keep it
	added  map[string]struct{}
	gone   map[string]struct{}
}

func (x *keyIndex) put(key string) {
	x.mu.Lock()
	defer x.mu.Unlock()
	if _, ok := x.gone[key]; ok {
		delete(x.gone, key) // it is still in sorted
		return
	}
	if x.added == nil {
		x.added = make(map[string]struct{})
	}
	x.added[key] = struct{}{}
}

func (x *keyIndex) drop(key string) {
	x.mu.Lock()
	defer x.mu.Unlock()
	if _, ok := x.added[key]; ok {
		delete(x.added, key)
		return
	}
	if x.gone == nil {
		x.gone = make(map[string]struct{})
	}
	x.gone[key] = struct{}{}
}

func (x *keyIndex) keys() []string {
	x.mu.Lock()
	defer x.mu.Unlock()
	if len(x.added) == 0 && len(x.gone) == 0 {
		return x.sorted
	}
	added := sortedNames(x.added)
	out := make([]string, 0, len(x.sorted)+len(added)-len(x.gone))
	i := 0
	for _, k := range x.sorted {
		for i < len(added) && added[i] < k {
			out = append(out, added[i])
			i++
		}
		if _, ok := x.gone[k]; !ok {
			out = append(out, k)
		}
	}
	x.sorted, x.added, x.gone = append(out, added[i:]...), nil, nil
	return x.sorted
}

func sortedNames(m map[string]struct{}) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// within narrows sorted keys to the ones with a prefix.
func within(keys []string, prefix string) []string {
	if prefix == "" {
		return keys
	}
	keys = keys[sort.SearchStrings(keys, prefix):]
	return keys[:sort.Search(len(keys), func(i int) bool { return !strings.HasPrefix(keys[i], prefix) })]
}

// pageScan bounds how many keys one page looks at, so that a search which
// matches little does not hold up writers.
const pageScan = 100_000

// Page is a stretch of the store in key order.
type Page struct {
	Entries []Entry
	// Next continues after this page. Empty means that there is no more.
	Next string
}

// PageAfter lists up to limit live keys that sort after a key, have a prefix and
// contain a text. Because the place is a key and not a number, writes between
// two pages cannot make a key that was there all along appear twice or not at
// all. A page may be short, or empty, and still have a Next.
func (kv *KVStore) PageAfter(prefix, contains, after string, limit int) Page {
	kv.mu.RLock()
	defer kv.mu.RUnlock()
	keys := within(kv.index.keys(), prefix)
	if after != "" {
		keys = keys[sort.Search(len(keys), func(i int) bool { return keys[i] > after }):]
	}
	now := kv.now().Unix()
	p := Page{Entries: []Entry{}}
	for i, k := range keys {
		if len(p.Entries) == limit || i == pageScan {
			p.Next = keys[i-1]
			break
		}
		if e := kv.store[k]; e.visible(now) && strings.Contains(k, contains) {
			if view, ok := kv.entryOf(k, e); ok {
				p.Entries = append(p.Entries, view)
			}
		}
	}
	return p
}

// PageAt lists live keys by position, and says how many there are. Writes between
// two pages move what is where; PageAfter does not have that problem.
func (kv *KVStore) PageAt(prefix string, offset, limit int) (entries []Entry, total int) {
	kv.mu.RLock()
	defer kv.mu.RUnlock()
	now := kv.now().Unix()
	entries = []Entry{}
	for _, k := range within(kv.index.keys(), prefix) {
		e := kv.store[k]
		if !e.visible(now) {
			continue
		}
		if total >= offset && len(entries) < limit {
			if view, ok := kv.entryOf(k, e); ok {
				entries = append(entries, view)
			}
		}
		total++
	}
	return entries, total
}

// KeysBeyond names what UpdatesBeyond would return.
func (kv *KVStore) KeysBeyond(summary string) []string {
	kv.mu.RLock()
	defer kv.mu.RUnlock()
	theirs, depth, ok := parseTreeSummary(summary)
	if !ok {
		return kv.index.keys()
	}
	var out []string
	kv.beyondLocked(theirs, depth, func(k string) { out = append(out, k) })
	sort.Strings(out)
	return out
}

// UpdatesUpTo returns updates for the first of the keys, stopping before they
// take more than maxBytes or there are more than maxCount, and how many of the
// keys that covers. One entry is returned whatever its size.
func (kv *KVStore) UpdatesUpTo(keys []string, maxCount, maxBytes int) (out []pb.KVUpdate, covered int) {
	kv.mu.RLock()
	defer kv.mu.RUnlock()
	size := 0
	for i, k := range keys {
		e, ok := kv.store[k]
		if !ok {
			continue // reclaimed meanwhile
		}
		if len(out) == maxCount || len(out) > 0 && size+e.size() > maxBytes {
			return out, i
		}
		if u, ok := kv.updateOf(k, e); ok {
			out = append(out, u)
			size += len(k) + pb.EncodedLen(u.Value)
		}
	}
	return out, len(keys)
}

// Keys lists the live keys in order.
func (kv *KVStore) Keys() []string {
	kv.mu.RLock()
	defer kv.mu.RUnlock()
	now := kv.now().Unix()
	var out []string
	for _, k := range kv.index.keys() {
		if kv.store[k].visible(now) {
			out = append(out, k)
		}
	}
	return out
}
