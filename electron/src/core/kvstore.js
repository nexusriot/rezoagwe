'use strict';

const { createHash } = require('crypto');

const {
  compareWireStrings, KVAction, version, versionNewer, versionEqual, versionZero, FINGERPRINT_BUCKETS,
  MAX_REPLICABLE_VALUE_BYTES, escapedLen,
} = require('../proto/wire');

/**
 * Why a write was refused. A bare null says only that it did not land, which
 * reads the same for a lost compare-and-swap and a value no peer could ever
 * receive — and those need opposite answers.
 */
const REFUSAL = Object.freeze({
  NOT_REPRESENTABLE: 'not-representable',
  UNSHIPPABLE: 'unshippable',
  TOO_LARGE: 'too-large',
  TOO_MANY_KEYS: 'too-many-keys',
  VERSION_MISMATCH: 'version-mismatch',
  IMPLAUSIBLE_VERSION: 'implausible-version',
  CLOCK_EXHAUSTED: 'clock-exhausted',
});

/**
 * The largest Lamport counter any replica accepts or issues, in all three
 * ports: 2^53-1, the largest integer a JavaScript number holds exactly.
 *
 * The clock advances past every counter it sees. A counter of 1e21 used to
 * stick here — `clock++` no longer changed it, so every later local write got
 * the same version and lost LWW, and it was encoded as "1e+21", which a Go
 * peer refuses to parse — and it was persisted. Go's MaxVersionCounter.
 */
const MAX_VERSION_COUNTER = Number.MAX_SAFE_INTEGER;

/** Whether a wire integer is one this store can hold exactly (0..2^53-1). */
const wireInt = (n) => Number.isSafeInteger(n) && n >= 0;

/**
 * Whether a string survives a round trip through the wire unchanged.
 *
 * Bodies are JSON, and a JavaScript string is UTF-16: it may hold an unpaired
 * surrogate, which no JSON encoder can represent. Every implementation
 * substitutes something different for it — Go writes U+FFFD, the Kotlin port
 * writes "?", and this one keeps the original — so one write lands as three
 * different values at the *same version*, which anti-entropy compares and is
 * right to call agreement. Nothing can then repair it.
 *
 * Measured on a three-node cluster: a value written here reached the Go node as
 * U+FFFD and the Android node as "?", and the split was permanent.
 */
function representable(s) {
  for (let i = 0; i < s.length; i++) {
    const c = s.charCodeAt(i);
    if (c >= 0xd800 && c <= 0xdbff) {
      // A high surrogate must be followed by a low one.
      const next = s.charCodeAt(i + 1);
      if (!(next >= 0xdc00 && next <= 0xdfff)) return false;
      i++;
    } else if (c >= 0xdc00 && c <= 0xdfff) {
      return false; // a low surrogate with nothing before it
    }
  }
  return true;
}

/**
 * The bytes a string really occupies, as WTF-8.
 *
 * Identical to UTF-8 for every well-formed string, which is what keeps this
 * hash byte-for-byte equal to the Go and Kotlin ones. It differs only for an
 * unpaired surrogate, which Buffer.from(s, 'utf8') silently replaces with
 * U+FFFD — so a node holding one used to report the hash of a value it does
 * not hold, and the consistency check called it agreement with a peer holding
 * something else.
 */
function wtf8(s) {
  const out = [];
  for (let i = 0; i < s.length; i++) {
    const c = s.charCodeAt(i);
    if (c >= 0xd800 && c <= 0xdbff) {
      const next = s.charCodeAt(i + 1);
      if (next >= 0xdc00 && next <= 0xdfff) {
        out.push(Buffer.from(s.slice(i, i + 2), 'utf8'));
        i++;
        continue;
      }
    }
    if (c >= 0xd800 && c <= 0xdfff) {
      // Encode the surrogate itself, as the three bytes it occupies.
      out.push(Buffer.from([0xe0 | (c >> 12), 0x80 | ((c >> 6) & 0x3f), 0x80 | (c & 0x3f)]));
      continue;
    }
    out.push(Buffer.from(s[i], 'utf8'));
  }
  return Buffer.concat(out);
}

/**
 * Which bucket a key name folds into. The one definition, so a digest and a
 * listing can never disagree about where a key lives.
 */
function bucketOf(key, buckets) {
  return createHash('sha256').update(key, 'utf8').digest().readUInt32BE(0) % buckets;
}

/** How many versions of a key are remembered. History is a debugging aid: neither persisted nor synced. */
const HISTORY_PER_KEY = 20;

/**
 * Version-aware KV store with last-write-wins merge — the JavaScript twin of the
 * Go model.KVStore and the Kotlin KvStore. All three have to agree on every rule
 * here, or two replicas of the same cluster silently disagree about a key.
 *
 * Entries are { value, version, deleted, expiresAt, deletedAt }; a delete is a
 * tombstone carrying the version of the delete, so a stale set cannot resurrect
 * a concurrently deleted key.
 */
class KvStore {
  constructor(nodeId, opts = {}) {
    this.nodeId = nodeId;
    this.nowSec = opts.nowSec || (() => Math.floor(Date.now() / 1000));
    // Bounds on what the store will hold, from a local writer or a peer. Off by
    // default: a limit is a choice to stay up rather than to converge, since an
    // update refused for size is a deliberate divergence nothing on the wire
    // reports. Set the same values on every replica or the cluster splits along
    // whichever node was configured tightest.
    this.limits = { maxValueBytes: 0, maxKeys: 0, ...(opts.limits || {}) };
    this.clock = 0;
    this.store = new Map();
    this.history = new Map();
    this.onChange = null;
  }

  setOnChange(f) {
    this.onChange = f;
  }

  /** Installs a persisted state without firing onChange (startup, before the persister is wired). */
  loadState(clock, entries) {
    this.clock = Number(clock) || 0;
    this.store.clear();
    for (const [k, e] of Object.entries(entries || {})) {
      if (!e || typeof e !== 'object') continue;
      this.store.set(k, {
        value: typeof e.value === 'string' ? e.value : '',
        version: version(e.version && e.version.counter, e.version && e.version.node),
        deleted: e.deleted === true,
        expiresAt: Number(e.expires_at) || 0,
        deletedAt: Number(e.deleted_at) || 0,
      });
    }
  }

  /** The persistable snapshot: the clock and every entry, in the Go file layout. */
  snapshotState() {
    // Keys are user data: __proto__ must be an own property, not a setter.
    const entries = Object.create(null);
    for (const [k, e] of this.store) {
      const out = { value: e.value, version: { counter: e.version.counter, node: e.version.node } };
      if (e.deleted) out.deleted = true;
      if (e.expiresAt) out.expires_at = e.expiresAt;
      if (e.deletedAt) out.deleted_at = e.deletedAt;
      entries[k] = out;
    }
    return { clock: this.clock, entries };
  }

  setLimits(limits) {
    this.limits = { maxValueBytes: 0, maxKeys: 0, ...(limits || {}) };
  }

  /**
   * Why a value may not be stored under this key, or null when it may.
   *
   * The reason matters: "refused" reads the same for a lost race and a value
   * that will never fit, and the caller owes the user different answers — and
   * for a while owed them none at all, since a refusal came back as success.
   */
  admit(key, value, nowSec = this.nowSec()) {
    // Before anything about size: a key or value that cannot cross the wire
    // unchanged is refused outright, whatever its length. The key matters more
    // than the value — a mangled key becomes a *different* key, so the entry
    // exists under one name here and another everywhere else.
    if (!representable(key) || !representable(value)) return REFUSAL.NOT_REPRESENTABLE;
    // Measured as the value will be written on the wire, not as it sits in
    // memory: an unpaired surrogate is escaped to six characters, and a raw
    // length check would wave it through to strand itself.
    //
    // The cheap test first, because the exact one walks the value and almost
    // every value is nowhere near: nothing shorter than a sixth of the ceiling
    // can exceed it however badly it escapes. escapedLen counts the quotes,
    // which the reserve covers, so they come back off here.
    if (value.length > MAX_REPLICABLE_VALUE_BYTES / 6
      && escapedLen(value) - 2 > MAX_REPLICABLE_VALUE_BYTES) {
      return REFUSAL.UNSHIPPABLE;
    }
    const { maxValueBytes, maxKeys } = this.limits;
    if (maxValueBytes > 0 && Buffer.byteLength(value, 'utf8') > maxValueBytes) return REFUSAL.TOO_LARGE;
    if (maxKeys <= 0) return null;
    const existing = this.store.get(key);
    if (existing && KvStore.visible(existing, nowSec)) return null; // an update never grows the keyspace
    let live = 0;
    for (const e of this.store.values()) if (KvStore.visible(e, nowSec)) live++;
    return live < maxKeys ? null : REFUSAL.TOO_MANY_KEYS;
  }

  /** Whether a value of this size may be stored under this key. */
  admits(key, value, nowSec) {
    return this.admit(key, value, nowSec) === null;
  }

  /**
   * The (key, version) pairs held in the named buckets, sorted by key,
   * tombstones included.
   *
   * This is the second half of a consistency check: the digests say which
   * sixteenth of the keyspace two replicas disagree about, and this says which
   * keys. Bounded by the buckets asked for, so naming the divergence costs a
   * slice of the store rather than all of it.
   */
  bucketEntries(buckets = FINGERPRINT_BUCKETS, want = []) {
    if (!want.length) return [];
    const wanted = new Set(want);
    const out = [];
    for (const [k, e] of this.store) {
      if (!wanted.has(bucketOf(k, buckets))) continue;
      out.push({ key: k, version: e.version, deleted: e.deleted, vhash: KvStore.valueHash(e), ...(e.expiresAt ? { expiresAt: e.expiresAt } : {}) });
    }
    out.sort((a, b) => compareWireStrings(a.key, b.key));
    return out;
  }

  static expired(e, nowSec) {
    return e.expiresAt !== 0 && nowSec >= e.expiresAt;
  }

  /**
   * Summarises an entry's value for the consistency check, which compares
   * replicas without shipping what they hold.
   *
   * A tombstone always hashes as empty. Applying a remote update stores
   * whatever value rides along with a delete, and nothing on the wire
   * guarantees that field is cleared, so folding it in would let a harmless
   * difference in an unused field read as divergence. What a tombstone means
   * is carried by `deleted`.
   */
  static valueHash(e) {
    if (e.deleted || !e.value) return '';
    // wtf8, not update(value, 'utf8'): the latter substitutes U+FFFD for an
    // unpaired surrogate, so a node holding one reported the hash of a value it
    // did not hold and the consistency check called that agreement.
    return createHash('sha256').update(wtf8(e.value)).digest('hex');
  }

  static visible(e, nowSec) {
    return !e.deleted && !KvStore.expired(e, nowSec);
  }

  record(key, e, local) {
    let list = this.history.get(key);
    if (!list) {
      list = [];
      this.history.set(key, list);
    }
    list.push({ version: e.version, value: e.value, deleted: e.deleted, local, at: this.nowSec() });
    while (list.length > HISTORY_PER_KEY) list.shift();
  }

  changed() {
    if (this.onChange) this.onChange();
  }

  /** Records a local set and returns the update to replicate. Null means a CAS precondition failed. */
  write(key, value, opt = {}) {
    return this.mutate(key, value, false, opt);
  }

  /** Records a local tombstone. Null means a CAS precondition failed. */
  remove(key, opt = {}) {
    return this.mutate(key, '', true, opt);
  }

  mutate(key, value, remove, opt) {
    const now = this.nowSec();
    // A delete carries a key and no value, so it skips admit entirely — and a
    // key that cannot survive the wire tombstones a different key on every
    // other replica.
    if (!representable(key)) return null;
    if (!remove && !this.admits(key, value, now)) return null;
    if (opt.expect) {
      const current = this.store.get(key);
      if (!current || !KvStore.visible(current, now)) {
        // Missing, tombstoned and expired all read as absent, which is what makes
        // "claim this lock" work with a zero expected version.
        if (!versionZero(opt.expect)) return null;
      } else if (!versionEqual(current.version, opt.expect)) {
        return null;
      }
    }
    if (this.clock >= MAX_VERSION_COUNTER) return null;
    this.clock++;
    const ver = version(this.clock, this.nodeId);
    const e = remove
      ? { value: '', version: ver, deleted: true, expiresAt: 0, deletedAt: now }
      : { value, version: ver, deleted: false, expiresAt: opt.expiresAt || 0, deletedAt: 0 };
    this.store.set(key, e);
    this.record(key, e, true);
    this.changed();
    return KvStore.entryUpdate(key, e);
  }

  /**
   * Merges a remote update under last-write-wins, reporting whether local state
   * changed. The Lamport clock advances past any counter seen, so this node's
   * later writes sort after it.
   */
  apply(u) {
    return this.applyWithReason(u).applied;
  }

  /**
   * apply, and additionally why an update did not land.
   *
   * A bare boolean collapses two outcomes that deserve opposite responses.
   * "Not newer" is last-write-wins working; a refusal from admit means this
   * node will not hold the entry at all, so it can never converge with the
   * peer that sent it and someone has to raise a limit or free a key. Callers
   * that read both as "stale" counted a store at its limit as healthy — the
   * one state where the counters most need to say otherwise.
   *
   * Returns {applied, refusal}; a null refusal with applied false is the
   * ordinary stale case.
   */
  applyWithReason(u) {
    // Checked before the clock moves: a refused update must not advance it.
    // expires_at / deleted_at are held to the same rule, because a fraction
    // there is re-sent to Go and Kotlin peers, which refuse the whole batch.
    if (!wireInt(u.version.counter) || u.version.counter > MAX_VERSION_COUNTER
      || !wireInt(u.expiresAt || 0) || !wireInt(u.deletedAt || 0)) {
      return { applied: false, refusal: REFUSAL.IMPLAUSIBLE_VERSION };
    }
    if (u.version.counter > this.clock) this.clock = u.version.counter;
    // Staleness first: an update that lost the race would not have been stored
    // whatever its size, so calling it refused reports a divergence that does
    // not exist.
    const current = this.store.get(u.key);
    if (current && !versionNewer(u.version, current.version)) return { applied: false, refusal: null };
    // Enforced against a peer as well as a local writer: a limit that the node
    // it protects is the only one unable to fill is not a limit.
    if (u.action !== KVAction.DELETE) {
      const refusal = this.admit(u.key, u.value, this.nowSec());
      if (refusal !== null) return { applied: false, refusal };
    }
    const deleted = u.action === KVAction.DELETE;
    const e = {
      value: u.value || '',
      version: u.version,
      deleted,
      expiresAt: u.expiresAt || 0,
      deletedAt: deleted && !u.deletedAt ? this.nowSec() : u.deletedAt || 0,
    };
    this.store.set(u.key, e);
    this.record(u.key, e, false);
    this.changed();
    return { applied: true, refusal: null };
  }

  get(key) {
    const e = this.entry(key);
    return e ? e.value : undefined;
  }

  /** The full live entry for a key, which a compare-and-swap precondition is built from. */
  entry(key) {
    const e = this.store.get(key);
    if (!e || !KvStore.visible(e, this.nowSec())) return null;
    return { key, value: e.value, version: e.version, expiresAt: e.expiresAt };
  }

  /** Every live key with its version and expiry, sorted by key. */
  entries() {
    const now = this.nowSec();
    const out = [];
    for (const [k, e] of this.store) {
      if (KvStore.visible(e, now)) out.push({ key: k, value: e.value, version: e.version, expiresAt: e.expiresAt });
    }
    out.sort((a, b) => compareWireStrings(a.key, b.key));
    return out;
  }

  page({ query = '', offset = 0, limit = 200 } = {}) {
    limit = Math.max(1, Math.min(200, Math.floor(Number(limit) || 200)));
    offset = Math.max(0, Math.floor(Number(offset) || 0));
    const needle = String(query).toLowerCase(), now = this.nowSec();
    const keys = [];
    for (const [k,e] of this.store) if (KvStore.visible(e,now) && k.toLowerCase().includes(needle)) keys.push(k);
    keys.sort(compareWireStrings);
    if(offset>=keys.length)offset=keys.length ? Math.floor((keys.length-1)/limit)*limit : 0;
    return { total: keys.length, offset, limit, entries: keys.slice(offset,offset+limit).map(k => {
      const e=this.store.get(k);
      return {key:k,value:e.value.slice(0,512),truncated:e.value.length>512,valueLength:e.value.length,version:e.version,expiresAt:e.expiresAt};
    }) };
  }

  size() {
    const now = this.nowSec();
    let n = 0;
    for (const e of this.store.values()) if (KvStore.visible(e, now)) n++;
    return n;
  }

  tombstones() {
    let n = 0;
    for (const e of this.store.values()) if (e.deleted) n++;
    return n;
  }

  /** The shape of the store, for the diagnostics view. */
  stats() {
    const now = this.nowSec();
    let valueBytes = 0;
    let largestKey = '';
    let largestValueBytes = 0;
    let keys = 0;
    let tombstones = 0;
    for (const [k, e] of this.store) {
      const size = Buffer.byteLength(e.value, 'utf8');
      valueBytes += size;
      if (size > largestValueBytes) {
        largestValueBytes = size;
        largestKey = k;
      }
      if (KvStore.visible(e, now)) keys++;
      if (e.deleted) tombstones++;
    }
    return {
      keys,
      tombstones,
      valueBytes,
      clock: this.clock,
      historyKeys: this.history.size,
      largestKey,
      largestValueBytes,
    };
  }

  /** Every entry, tombstones included — the snapshot a joining peer merges. */
  updates() {
    const out = [];
    for (const [k, e] of this.store) out.push(KvStore.entryUpdate(k, e));
    out.sort((a, b) => compareWireStrings(a.key, b.key));
    return out;
  }

  /** Updates for the named keys this node actually holds — how a pull request is answered. */
  updatesFor(keys) {
    const out = [];
    for (const k of keys) {
      const e = this.store.get(k);
      if (e) out.push(KvStore.entryUpdate(k, e));
    }
    return out;
  }

  historyOf(key) {
    return (this.history.get(key) || []).slice();
  }

  /**
   * Advertises up to limit keys after the cursor, reporting the range (lo, hi) it
   * covers with both bounds exclusive. An empty hi means the digest reached the
   * end of the keyspace and the caller should restart its cursor.
   *
   * The range is the point of the whole exchange: without it the receiver could
   * not tell "the sender has nothing for this key" from "the key was outside
   * this batch", and keys the sender is missing entirely would never be repaired.
   */
  digest(after, limit) {
    const keys = [];
    for (const k of this.store.keys()) if (after === '' || compareWireStrings(k, after) > 0) keys.push(k);
    keys.sort(compareWireStrings);
    const batch = keys.length > limit ? keys.slice(0, limit) : keys;
    // hi is exclusive and has to be the last key's exact successor, so the next
    // batch starts where this one stopped. Go and Kotlin append the same NUL.
    const hi = keys.length > limit ? batch[batch.length - 1] + '\u0000' : '';
    return {
      from: '',
      lo: after,
      hi,
      entries: batch.map((k) => {
        const e = this.store.get(k);
        return { key: k, version: e.version, deleted: e.deleted };
      }),
    };
  }

  /**
   * Summarises the whole store as a fixed set of bucket digests, so two
   * replicas can be compared without shipping either of them.
   *
   * A key's bucket comes from the hash of its **name alone**, and what is
   * folded in is the hash of the whole entry. Bucketing on the name keeps a key
   * in one place however its value changes, so a differing bucket names a
   * stable region of the keyspace; folding with XOR keeps a bucket independent
   * of the order entries were learned in. Tombstones count: two replicas that
   * disagree about whether a key is deleted have diverged just as much as two
   * that disagree about its value.
   *
   * Byte-for-byte identical to Go's KVStore.Fingerprint, and pinned there.
   */
  fingerprint(buckets = FINGERPRINT_BUCKETS, digestVersion = 0) {
    const n = buckets > 0 ? buckets : FINGERPRINT_BUCKETS;
    const folds = Array.from({ length: n }, () => Buffer.alloc(32));
    let keys = 0;
    let tombstones = 0;
    const now = this.nowSec();

    for (const [k, e] of this.store) {
      if (e.deleted) tombstones++;
      else if (KvStore.visible(e, now)) keys++;

      const idx = bucketOf(k, n);

      const sum = createHash('sha256')
        .update(k, 'utf8')
        .update(Buffer.from([0]))
        .update(`${e.version.counter}/${e.version.node}/${e.deleted ? 'true' : 'false'}`, 'utf8')
        .update(Buffer.from([0]))
        .update(KvStore.valueHash(e), 'utf8')
        .update(digestVersion === 2 ? `\u0000${e.expiresAt || 0}` : '', 'utf8')
        .digest();
      const fold = folds[idx];
      for (let i = 0; i < 32; i++) fold[i] ^= sum[i];
    }

    return {
      from: '',
      nick: '',
      keys,
      tombstones,
      clock: this.clock,
      buckets: folds.map((f) => f.toString('hex')),
    };
  }

  /** Lo is exclusive: it is the sender's cursor, the last key it already advertised. */
  static inDigestRange(key, lo, hi) {
    if (lo !== '' && compareWireStrings(key, lo) <= 0) return false;
    return hi === '' || compareWireStrings(key, hi) < 0;
  }

  /**
   * Compares a peer's digest against local state: what to push back (this node is
   * newer, or the peer is missing it entirely) and what to pull (the peer is
   * newer, or this node has never seen it).
   */
  reconcile(d, maxPush, maxPull) {
    const push = [];
    const pull = [];
    const advertised = new Set();
    for (const adv of d.entries) {
      advertised.add(adv.key);
      const local = this.store.get(adv.key);
      if (!local) pull.push(adv.key);
      else if (versionNewer(local.version, adv.version)) push.push(KvStore.entryUpdate(adv.key, local));
      else if (versionNewer(adv.version, local.version)) pull.push(adv.key);
    }
    for (const [k, e] of this.store) {
      if (advertised.has(k)) continue;
      if (KvStore.inDigestRange(k, d.lo, d.hi)) push.push(KvStore.entryUpdate(k, e));
    }
    push.sort((a, b) => compareWireStrings(a.key, b.key));
    pull.sort(compareWireStrings);
    return { push: push.slice(0, maxPush), pull: pull.slice(0, maxPull) };
  }

  /**
   * Turns entries whose TTL has passed into tombstones, keeping each entry's
   * existing version.
   *
   * Keeping the version is what makes expiry safe: bumping the Lamport clock here
   * would let a sweep outrank a concurrent legitimate write to the same key, and
   * every replica sweeps independently. Expiry being deterministic, replicas
   * reach the same state without exchanging a message.
   */
  sweepExpired() {
    const now = this.nowSec();
    let swept = 0;
    for (const [k, e] of this.store) {
      if (e.deleted || !KvStore.expired(e, now)) continue;
      this.store.set(k, { ...e, value: '', deleted: true, deletedAt: now });
      swept++;
    }
    if (swept > 0) this.changed();
    return swept;
  }

  /**
   * Drops tombstones older than olderThanSec.
   *
   * This is the one operation that can resurrect a key: a peer that never saw the
   * delete and still holds the value will push it back once the tombstone is
   * gone. The age has to exceed the longest partition expected to heal.
   */
  gcTombstones(olderThanSec) {
    if (!olderThanSec || olderThanSec <= 0) return 0;
    const cutoff = this.nowSec() - olderThanSec;
    let removed = 0;
    for (const [k, e] of [...this.store]) {
      if (e.deleted && e.deletedAt !== 0 && e.deletedAt < cutoff) {
        this.store.delete(k);
        this.history.delete(k);
        removed++;
      }
    }
    if (removed > 0) this.changed();
    return removed;
  }

  static entryUpdate(key, e) {
    return {
      action: e.deleted ? KVAction.DELETE : KVAction.SET,
      key,
      value: e.value,
      version: e.version,
      expiresAt: e.expiresAt,
      deletedAt: e.deletedAt,
    };
  }
}

module.exports = { KvStore, HISTORY_PER_KEY, REFUSAL, MAX_VERSION_COUNTER, bucketOf, representable, wtf8 };
