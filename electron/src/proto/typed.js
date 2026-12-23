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

const { compareWireStrings } = require('./wire');

const TYPE_COUNTER = 'counter';
const TYPE_SET = 'set';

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
  return ['', TYPE_COUNTER, TYPE_SET].indexOf(type || '');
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

// ---- operations --------------------------------------------------------------

/** Validates a state and returns its canonical form. Throws BadTypedState. */
function normalizeTyped(type, state) {
  if (type === TYPE_COUNTER) return encodeCounter(parseCounter(state));
  if (type === TYPE_SET) return encodeSet(parseSet(state));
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
  return bad();
}

/** What a reader sees: a counter's total, or a set's elements as a JSON array. */
function renderTyped(type, state) {
  if (!type) return state;
  try {
    if (type === TYPE_SET) return JSON.stringify(sorted(parseSet(state).items));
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

module.exports = {
  TYPE_COUNTER, TYPE_SET, MAX_TYPED_COUNT, BadTypedState, CountOverflow,
  typeRank, normalizeTyped, mergeTyped, renderTyped, incrementCounter, addToSet, removeFromSet,
};
