'use strict';

// Typed values: state-based CRDTs carried in KVUpdate.value, the twin of Go's
// pkg/proto/typed.go and the Kotlin Typed.kt.
//
// The state is a string in one canonical form — what JSON.stringify writes for
// nested arrays, every list sorted by code point — because replicas compare
// hashes of it.
//
//   counter  [["node",added,removed],…]
//   set      [[["node",seen],…],[["element",[["node",dot],…]],…]]
//   map      [["field",count,"node","value"|null],…], null for a removed field

const { compareWireStrings } = require('./wire');

const TYPE_COUNTER = 'counter';
const TYPE_SET = 'set';
const TYPE_MAP = 'map';

/** Bounds every number in a typed state. Go's MaxTypedCount. */
const MAX_TYPED_COUNT = Number.MAX_SAFE_INTEGER;

class BadTypedState extends Error {
  constructor() {
    super('not a valid state for its type');
    this.name = 'BadTypedState';
  }
}

class CountOverflow extends Error {
  constructor() {
    super('counter is at the largest value the protocol can carry');
    this.name = 'CountOverflow';
  }
}

/** Orders types, so replicas creating one key as different types agree. */
function typeRank(type) {
  return ['', TYPE_COUNTER, TYPE_SET, TYPE_MAP].indexOf(type || '');
}

const bad = () => { throw new BadTypedState(); };

/**
 * Whether only plain digits stand where numbers do. JSON.parse reads 1.0 and
 * 1e0 as the integer 1; Go and Kotlin do not, and a state one port accepts and
 * another refuses never converges.
 */
function plainNumbers(json) {
  let quoted = false;
  for (let i = 0; i < json.length; i++) {
    const c = json[i];
    if (quoted) {
      if (c === '\\') i++;
      else if (c === '"') quoted = false;
    } else if (c === '"') quoted = true;
    else if (c === '.' || c === '-' || c === '+' || c === 'e' || c === 'E') return false;
  }
  return true;
}

function parseArray(state) {
  if (typeof state !== 'string' || !plainNumbers(state)) bad();
  let v;
  try {
    v = JSON.parse(state);
  } catch {
    bad();
  }
  return Array.isArray(v) ? v : bad();
}

const LONE_SURROGATE = /[\ud800-\udbff](?![\udc00-\udfff])|(?<![\ud800-\udbff])[\udc00-\udfff]/;

const text = (v) => (typeof v === 'string' && !LONE_SURROGATE.test(v) ? v : bad());
const count = (v) => (Number.isSafeInteger(v) && v >= 0 ? v : bad());
const row = (v, n) => (Array.isArray(v) && v.length === n ? v : bad());

const sorted = (map) => [...map.keys()].sort(compareWireStrings);

// ---- counter: Map node → [added, removed] ------------------------------------

function parseCounter(state) {
  const c = new Map();
  if (state === '') return c;
  for (const r of parseArray(state)) {
    row(r, 3);
    const node = text(r[0]);
    if (c.has(node)) bad();
    c.set(node, [count(r[1]), count(r[2])]);
  }
  return c;
}

const encodeCounter = (c) => JSON.stringify(sorted(c).map((node) => [node, ...c.get(node)]));

// ---- set: { seen: Map node → n, items: Map element → Map node → dot } ---------

function parseDots(rows) {
  if (!Array.isArray(rows)) bad();
  const d = new Map();
  for (const r of rows) {
    row(r, 2);
    const node = text(r[0]);
    const n = count(r[1]);
    if (n === 0 || d.has(node)) bad();
    d.set(node, n);
  }
  return d;
}

function parseSet(state) {
  if (state === '') return { seen: new Map(), items: new Map() };
  const top = row(parseArray(state), 2);
  const seen = parseDots(top[0]);
  const items = new Map();
  if (!Array.isArray(top[1])) bad();
  for (const it of top[1]) {
    row(it, 2);
    const elem = text(it[0]);
    const dots = parseDots(it[1]);
    if (items.has(elem) || dots.size === 0) bad();
    for (const [node, n] of dots) if (n > (seen.get(node) || 0)) bad();
    items.set(elem, dots);
  }
  return { seen, items };
}

const encodeDots = (d) => sorted(d).map((node) => [node, d.get(node)]);

const encodeSet = (s) => JSON.stringify([
  encodeDots(s.seen), sorted(s.items).map((elem) => [elem, encodeDots(s.items.get(elem))]),
]);

function mergeSets(a, b) {
  const seen = new Map(a.seen);
  for (const [node, n] of b.seen) seen.set(node, Math.max(seen.get(node) || 0, n));
  const items = new Map();
  // A dot survives when both sides hold it, or when the side without it has
  // never seen it.
  const keep = (from, other) => {
    for (const [elem, dots] of from.items) {
      const theirs = other.items.get(elem);
      for (const [node, n] of dots) {
        if ((theirs && theirs.get(node)) !== n && n <= (other.seen.get(node) || 0)) continue;
        if (!items.has(elem)) items.set(elem, new Map());
        const out = items.get(elem);
        out.set(node, Math.max(out.get(node) || 0, n));
      }
    }
  };
  keep(a, b);
  keep(b, a);
  return { seen, items };
}

// ---- map: Map field → { count, node, value } ----------------------------------

function parseMap(state) {
  const m = new Map();
  if (state === '') return m;
  for (const r of parseArray(state)) {
    row(r, 4);
    const name = text(r[0]);
    const f = { count: count(r[1]), node: text(r[2]), value: r[3] === null ? null : text(r[3]) };
    if (f.count === 0 || m.has(name)) bad();
    m.set(name, f);
  }
  return m;
}

const encodeMap = (m) => JSON.stringify(sorted(m).map((name) => {
  const f = m.get(name);
  return [name, f.count, f.node, f.value];
}));

/** Whether one write of a field beats another: later, then by node, then a value over none. */
function over(f, held) {
  if (f.count !== held.count) return f.count > held.count;
  const byNode = compareWireStrings(f.node, held.node);
  if (byNode !== 0) return byNode > 0;
  if (f.value === null || held.value === null) return f.value !== null && held.value === null;
  return compareWireStrings(f.value, held.value) > 0;
}

/** The count of the next write: over every field, so that a map only moves forward. */
function nextCount(m) {
  let top = 0;
  for (const f of m.values()) top = Math.max(top, f.count);
  if (top >= MAX_TYPED_COUNT) throw new CountOverflow();
  return top + 1;
}

/** The fields that are there, as [name, value] in order. */
function mapFields(state) {
  const m = parseMap(state);
  return sorted(m).filter((name) => m.get(name).value !== null).map((name) => [name, m.get(name).value]);
}

// ---- operations --------------------------------------------------------------

/** Validates a state and returns its canonical form. Throws BadTypedState. */
function normalizeTyped(type, state) {
  if (type === TYPE_COUNTER) return encodeCounter(parseCounter(state));
  if (type === TYPE_SET) return encodeSet(parseSet(state));
  if (type === TYPE_MAP) return encodeMap(parseMap(state));
  return bad();
}

/** Joins two states: commutative, associative and idempotent. */
function mergeTyped(type, a, b) {
  if (type === TYPE_COUNTER) {
    const out = parseCounter(a);
    for (const [node, [add, sub]] of parseCounter(b)) {
      const mine = out.get(node) || [0, 0];
      out.set(node, [Math.max(mine[0], add), Math.max(mine[1], sub)]);
    }
    return encodeCounter(out);
  }
  if (type === TYPE_SET) return encodeSet(mergeSets(parseSet(a), parseSet(b)));
  if (type === TYPE_MAP) {
    const out = parseMap(a);
    for (const [name, f] of parseMap(b)) if (!out.has(name) || over(f, out.get(name))) out.set(name, f);
    return encodeMap(out);
  }
  return bad();
}

/** What a reader sees: a counter's total, a set's elements as a JSON array, or a map's fields as an object. */
function renderTyped(type, state) {
  if (!type) return state;
  try {
    if (type === TYPE_SET) return JSON.stringify(sorted(parseSet(state).items));
    // By hand: an object would put names that look like numbers first.
    if (type === TYPE_MAP) return `{${mapFields(state).map(([n, v]) => `${JSON.stringify(n)}:${JSON.stringify(v)}`).join(',')}}`;
    // The total of several nodes can pass 2^53, where numbers stop being exact.
    let total = 0n;
    for (const [add, sub] of parseCounter(state).values()) total += BigInt(add) - BigInt(sub);
    return total.toString();
  } catch {
    return '';
  }
}

/** Adds delta as node. An empty state is a counter at zero. */
function incrementCounter(state, node, delta) {
  if (!Number.isInteger(delta)) throw new RangeError(`amount must be a whole number, got ${delta}`);
  const c = parseCounter(state);
  const n = [...(c.get(node) || [0, 0])];
  const side = delta < 0 ? 1 : 0;
  // Compared as room left, because the sum itself may not be exact.
  if (Math.abs(delta) > MAX_TYPED_COUNT - n[side]) throw new CountOverflow();
  n[side] += Math.abs(delta);
  c.set(node, n);
  return encodeCounter(c);
}

function addToSet(state, node, elem) {
  const s = parseSet(state);
  const next = (s.seen.get(node) || 0) + 1;
  if (next > MAX_TYPED_COUNT) throw new CountOverflow();
  s.seen.set(node, next);
  // The new dot replaces every one this replica has seen for the element; an
  // add it has not seen survives the merge on its own dot.
  s.items.set(elem, new Map([[node, next]]));
  return encodeSet(s);
}

/** Removes the adds this replica has seen; null when the element is absent. */
function removeFromSet(state, elem) {
  const s = parseSet(state);
  return s.items.delete(elem) ? encodeSet(s) : null;
}

/** Gives one field of a map a value. An empty state is a map without fields. */
function setField(state, node, name, value) {
  const m = parseMap(state);
  m.set(name, { count: nextCount(m), node, value });
  return encodeMap(m);
}

/** Removes a field; null when it is absent. */
function removeField(state, node, name) {
  const m = parseMap(state);
  const held = m.get(name);
  if (!held || held.value === null) return null;
  m.set(name, { count: nextCount(m), node, value: null });
  return encodeMap(m);
}

/**
 * Whether state counts further for one writer than mine does. A writer that
 * sees this of itself has lost operations it already published.
 */
function typedAhead(type, state, mine, writer) {
  try {
    if (type === TYPE_SET) return (parseSet(state).seen.get(writer) || 0) > (parseSet(mine).seen.get(writer) || 0);
    if (type === TYPE_MAP) {
      const held = parseMap(mine);
      return [...parseMap(state)].some(([name, f]) => f.node === writer && (!held.has(name) || over(f, held.get(name))));
    }
    const theirs = parseCounter(state).get(writer) || [0, 0];
    const ours = parseCounter(mine).get(writer) || [0, 0];
    return theirs[0] > ours[0] || theirs[1] > ours[1];
  } catch {
    return false; // a broken state is the merge's to refuse
  }
}

module.exports = {
  TYPE_COUNTER, TYPE_SET, TYPE_MAP, MAX_TYPED_COUNT, BadTypedState, CountOverflow,
  typeRank, normalizeTyped, mergeTyped, renderTyped, incrementCounter, addToSet, removeFromSet, setField, removeField, mapFields, typedAhead,
};
