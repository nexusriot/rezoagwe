package proto

import (
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"sort"
	"strings"
	"unicode/utf8"
)

// Typed values: state-based CRDTs carried in KVUpdate.Value.
//
// The state is a string in one canonical form, byte for byte the same in all
// three implementations, because replicas compare hashes of it. The form is
// what JavaScript's JSON.stringify produces for nested arrays, with every list
// sorted by code point.
//
//	counter  [["node",added,removed],…]
//	set      [[["node",seen],…],[["element",[["node",dot],…]],…]]
const (
	TypeCounter = "counter"
	TypeSet     = "set"
)

// MaxTypedCount bounds every number in a typed state: 2^53-1, the largest
// integer all three implementations hold exactly.
const MaxTypedCount = 1<<53 - 1

var (
	ErrBadTypedState = errors.New("not a valid state for its type")
	ErrCountOverflow = errors.New("counter is at the largest value the protocol can carry")
)

// TypeRank orders types, so that two replicas creating one key as different
// types at the same moment settle on the same one.
func TypeRank(t string) int {
	switch t {
	case "":
		return 0
	case TypeCounter:
		return 1
	case TypeSet:
		return 2
	}
	return -1
}

// NormalizeTyped validates a state and returns its canonical form.
func NormalizeTyped(typ, state string) (string, error) {
	switch typ {
	case TypeCounter:
		c, err := parseCounter(state)
		if err != nil {
			return "", err
		}
		return c.encode(), nil
	case TypeSet:
		s, err := parseSet(state)
		if err != nil {
			return "", err
		}
		return s.encode(), nil
	}
	return "", fmt.Errorf("%w: unknown type %q", ErrBadTypedState, typ)
}

// MergeTyped joins two states of one type. It is commutative, associative and
// idempotent, which is all that convergence needs.
func MergeTyped(typ, a, b string) (string, error) {
	switch typ {
	case TypeCounter:
		x, err := parseCounter(a)
		if err != nil {
			return "", err
		}
		y, err := parseCounter(b)
		if err != nil {
			return "", err
		}
		for node, n := range y {
			m := x[node]
			x[node] = [2]uint64{max(m[0], n[0]), max(m[1], n[1])}
		}
		return x.encode(), nil
	case TypeSet:
		x, err := parseSet(a)
		if err != nil {
			return "", err
		}
		y, err := parseSet(b)
		if err != nil {
			return "", err
		}
		return mergeSets(x, y).encode(), nil
	}
	return "", fmt.Errorf("%w: unknown type %q", ErrBadTypedState, typ)
}

// RenderTyped is what a reader sees: a counter's total in decimal, or a set's
// elements as a JSON array sorted by code point. An ordinary value is itself.
func RenderTyped(typ, state string) string {
	switch typ {
	case TypeCounter:
		c, err := parseCounter(state)
		if err != nil {
			return ""
		}
		total := new(big.Int)
		for _, n := range c {
			total.Add(total, new(big.Int).SetUint64(n[0]))
			total.Sub(total, new(big.Int).SetUint64(n[1]))
		}
		return total.String()
	case TypeSet:
		s, err := parseSet(state)
		if err != nil {
			return ""
		}
		var b strings.Builder
		b.WriteByte('[')
		for i, elem := range sortedKeys(s.items) {
			if i > 0 {
				b.WriteByte(',')
			}
			quote(&b, elem)
		}
		b.WriteByte(']')
		return b.String()
	}
	return state
}

// IncrementCounter adds delta as node. An empty state is a counter at zero.
func IncrementCounter(state, node string, delta int64) (string, error) {
	c, err := parseCounter(state)
	if err != nil {
		return "", err
	}
	n := c[node]
	side, by := 0, uint64(delta)
	if delta < 0 {
		side, by = 1, -uint64(delta)
	}
	if by > MaxTypedCount || n[side]+by > MaxTypedCount {
		return "", ErrCountOverflow
	}
	n[side] += by
	c[node] = n
	return c.encode(), nil
}

// AddToSet adds an element as node.
func AddToSet(state, node, elem string) (string, error) {
	s, err := parseSet(state)
	if err != nil {
		return "", err
	}
	if s.seen[node] >= MaxTypedCount {
		return "", ErrCountOverflow
	}
	s.seen[node]++
	// The new dot replaces every one this replica has seen for the element; an
	// add that it has not seen survives the merge on its own dot.
	s.items[elem] = dots{node: s.seen[node]}
	return s.encode(), nil
}

// RemoveFromSet removes an element, reporting whether it was present. Only the
// adds this replica has seen are removed: a concurrent add survives.
func RemoveFromSet(state, elem string) (string, bool, error) {
	s, err := parseSet(state)
	if err != nil {
		return "", false, err
	}
	if _, ok := s.items[elem]; !ok {
		return state, false, nil
	}
	delete(s.items, elem)
	return s.encode(), true, nil
}

// counter is node → [added, removed]. Only that node ever raises its own pair.
type counter map[string][2]uint64

func parseCounter(state string) (counter, error) {
	c := counter{}
	if state == "" {
		return c, nil
	}
	var rows [][]json.RawMessage
	if err := json.Unmarshal([]byte(state), &rows); err != nil || rows == nil {
		return nil, ErrBadTypedState
	}
	for _, r := range rows {
		if len(r) != 3 {
			return nil, ErrBadTypedState
		}
		node, err := parseString(r[0])
		if err != nil {
			return nil, err
		}
		add, err := parseCount(r[1])
		if err != nil {
			return nil, err
		}
		sub, err := parseCount(r[2])
		if err != nil {
			return nil, err
		}
		if _, dup := c[node]; dup {
			return nil, ErrBadTypedState
		}
		c[node] = [2]uint64{add, sub}
	}
	return c, nil
}

func (c counter) encode() string {
	var b strings.Builder
	b.WriteByte('[')
	for i, node := range sortedKeys(c) {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteByte('[')
		quote(&b, node)
		fmt.Fprintf(&b, ",%d,%d]", c[node][0], c[node][1])
	}
	b.WriteByte(']')
	return b.String()
}

// dots maps a node to the number of its add that is still in force.
type dots map[string]uint64

// orSet is an observed-remove set without tombstones: seen records the latest
// add known from each node, so a dot that is covered by it and absent from the
// items was removed rather than never heard of.
type orSet struct {
	seen  dots
	items map[string]dots
}

func parseSet(state string) (orSet, error) {
	s := orSet{seen: dots{}, items: map[string]dots{}}
	if state == "" {
		return s, nil
	}
	var top []json.RawMessage
	if err := json.Unmarshal([]byte(state), &top); err != nil || len(top) != 2 {
		return s, ErrBadTypedState
	}
	seen, err := parseDots(top[0])
	if err != nil {
		return s, err
	}
	s.seen = seen
	var items [][]json.RawMessage
	if err := json.Unmarshal(top[1], &items); err != nil || items == nil {
		return s, ErrBadTypedState
	}
	for _, it := range items {
		if len(it) != 2 {
			return s, ErrBadTypedState
		}
		elem, err := parseString(it[0])
		if err != nil {
			return s, err
		}
		d, err := parseDots(it[1])
		if err != nil {
			return s, err
		}
		if _, dup := s.items[elem]; dup || len(d) == 0 {
			return s, ErrBadTypedState
		}
		for node, n := range d {
			if n > seen[node] {
				return s, ErrBadTypedState
			}
		}
		s.items[elem] = d
	}
	return s, nil
}

func parseDots(raw json.RawMessage) (dots, error) {
	var rows [][]json.RawMessage
	if err := json.Unmarshal(raw, &rows); err != nil || rows == nil {
		return nil, ErrBadTypedState
	}
	d := dots{}
	for _, r := range rows {
		if len(r) != 2 {
			return nil, ErrBadTypedState
		}
		node, err := parseString(r[0])
		if err != nil {
			return nil, err
		}
		n, err := parseCount(r[1])
		if err != nil {
			return nil, err
		}
		if _, dup := d[node]; dup || n == 0 {
			return nil, ErrBadTypedState
		}
		d[node] = n
	}
	return d, nil
}

func mergeSets(a, b orSet) orSet {
	out := orSet{seen: dots{}, items: map[string]dots{}}
	for _, s := range []dots{a.seen, b.seen} {
		for node, n := range s {
			out.seen[node] = max(out.seen[node], n)
		}
	}
	// A dot survives when both sides hold it, or when the side without it has
	// never seen it.
	keep := func(from, other orSet) {
		for elem, d := range from.items {
			for node, n := range d {
				if other.items[elem][node] != n && n <= other.seen[node] {
					continue
				}
				if out.items[elem] == nil {
					out.items[elem] = dots{}
				}
				out.items[elem][node] = max(out.items[elem][node], n)
			}
		}
	}
	keep(a, b)
	keep(b, a)
	return out
}

func (d dots) encode(b *strings.Builder) {
	b.WriteByte('[')
	for i, node := range sortedKeys(d) {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteByte('[')
		quote(b, node)
		fmt.Fprintf(b, ",%d]", d[node])
	}
	b.WriteByte(']')
}

func (s orSet) encode() string {
	var b strings.Builder
	b.WriteByte('[')
	s.seen.encode(&b)
	b.WriteString(",[")
	for i, elem := range sortedKeys(s.items) {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteByte('[')
		quote(&b, elem)
		b.WriteByte(',')
		s.items[elem].encode(&b)
		b.WriteByte(']')
	}
	b.WriteString("]]")
	return b.String()
}

func parseString(raw json.RawMessage) (string, error) {
	var s *string
	if err := json.Unmarshal(raw, &s); err != nil || s == nil {
		return "", ErrBadTypedState
	}
	return *s, nil
}

// parseCount accepts only plain digits: 1.0 and 1e3 are integers to some JSON
// readers and not to others.
func parseCount(raw json.RawMessage) (uint64, error) {
	if len(raw) == 0 || len(raw) > 16 {
		return 0, ErrBadTypedState
	}
	var n uint64
	for _, c := range raw {
		if c < '0' || c > '9' {
			return 0, ErrBadTypedState
		}
		n = n*10 + uint64(c-'0')
	}
	if n > MaxTypedCount {
		return 0, ErrBadTypedState
	}
	return n, nil
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys) // byte order of UTF-8 is code point order
	return keys
}

// quote writes s as JSON.stringify would. encoding/json escapes more (<, >, &,
// U+2028), and the canonical form has to match the other two ports.
func quote(b *strings.Builder, s string) {
	b.WriteByte('"')
	for _, r := range s {
		switch r {
		case '"', '\\':
			b.WriteByte('\\')
			b.WriteRune(r)
		case '\b':
			b.WriteString(`\b`)
		case '\f':
			b.WriteString(`\f`)
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		case '\t':
			b.WriteString(`\t`)
		default:
			if r < 0x20 {
				fmt.Fprintf(b, `\u%04x`, r)
			} else {
				b.WriteRune(r)
			}
		}
	}
	b.WriteByte('"')
}

// ValidElement reports whether a set element can cross the wire unchanged.
func ValidElement(s string) bool { return utf8.ValidString(s) }
