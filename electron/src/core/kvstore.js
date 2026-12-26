'use strict';

const { createHash } = require('crypto');

const {
  compareWireStrings, KVAction, version, versionNewer, versionEqual, versionZero, FINGERPRINT_BUCKETS,
  MAX_REPLICABLE_VALUE_BYTES, escapedLen,
  TREE_DEPTH, TREE_LEAF_KEYS,
} = require('../proto/wire');
const T = require('../proto/typed');
const V = require('../proto/value');
const { KeyTree, HASH_BYTES } = require('./keytree');
const { KeyIndex, firstAfter } = require('./keyindex');
const { newWriterId, freshStart } = require('./writer');

/**
 * Why a write was refused. A bare null says only that it did not land, which
 * reads the same for a lost compare-and-swap and a value no peer could ever
 * receive — and those need opposite answers.
 */
const REFUSAL = Object.freeze({
  NOT_REPRESENTABLE: 'not-representable',
  /** A binary value, while nodes from before encryption are allowed: they would never be sent it. */
  BINARY_NOT_YET: 'binary-not-yet',
  UNSHIPPABLE: 'unshippable',
  TOO_LARGE: 'too-large',
  TOO_MANY_KEYS: 'too-many-keys',
  VERSION_MISMATCH: 'version-mismatch',
  IMPLAUSIBLE_VERSION: 'implausible-version',
  CLOCK_EXHAUSTED: 'clock-exhausted',
  /**
   * An operation on a live key that holds another type. A plain write over a
   * counter or a set is refused too: it would discard what every other replica
   * has added. Deleting the key first says that is meant.
   */
  WRONG_TYPE: 'wrong-type',
  BAD_TYPED_STATE: 'bad-typed-state',
  COUNT_OVERFLOW: 'count-overflow',
  TYPED_TTL: 'typed-ttl',
  /** A map, while a peer is known whose version would refuse it. */
  NO_MAPS: 'no-maps',
  /** Writes every other node would refuse, since an administrator did not allow this one any. */
  NOT_APPROVED: 'not-approved',
  READ_ONLY_MEMBER: 'read-only-member',
  REMOVED_MEMBER: 'removed-member',
  /** Passed on by somebody, but no member can be shown to have written it. */
  UNPROVEN: 'unproven',
  /** A write rule does not let this node, or whoever signed the value, change the key. */
  BARRED: 'barred',
  /** A counter, a set or a map where values are private: nodes that cannot read them could not merge them. */
  PRIVATE_TYPED: 'private-typed',
  /** The rule that makes a value private has no key to encrypt with. */
  NO_PRIVATE_KEY: 'no-private-key',
  /** Encrypted with a key this node does not have, so that it cannot be encrypted for others. */
  LOCKED: 'locked',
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

/** Whether a value can: text that does, or the exact form of some bytes that are not text (see value.js). */
function representableValue(v) {
  return V.isBinary(v) ? V.fromBytes(V.toBytes(v)) === v : representable(v);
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

/** The refusal an error from typed.js stands for. */
function typedRefusal(e) {
  if (e instanceof T.BadTypedState) return REFUSAL.BAD_TYPED_STATE;
  if (e instanceof T.CountOverflow) return REFUSAL.COUNT_OVERFLOW;
  throw e;
}

/** What entries are first ordered by: the version it was created over for a typed value. */
const epochOf = (e) => (e.type ? version(e.baseCounter, e.baseNode) : e.version);

/**
 * Compares two entries for one key: positive when a supersedes b, negative when
 * b supersedes a, zero when neither does — the same ordinary write, or two
 * states of one typed value that have to be merged.
 *
 * Epoch first, then type, then the merge: a lexicographic product of two total
 * orders and a join, so the result does not depend on the order in which
 * replicas learn of the entries.
 */
function orderOf(a, b) {
  const x = epochOf(a), y = epochOf(b);
  if (versionNewer(x, y)) return 1;
  if (versionNewer(y, x)) return -1;
  return T.typeRank(a.type) - T.typeRank(b.type);
}

/** The fields only a typed entry carries. */
const typedFields = (e) => (e.type
  ? { type: e.type, baseCounter: e.baseCounter || 0, baseNode: e.baseNode || '' } : {});

/** What proves who an entry is from. See signed values in proto/identity.js. */
const proofFields = (e) => (e.sig || e.was ? { by: e.by || '', sig: e.sig || '', ...(e.was ? { was: e.was } : {}) } : {});

/** How many versions of a key are remembered. History is a debugging aid: neither persisted nor synced. */
const HISTORY_PER_KEY = 20;

/**
 * Version-aware KV store with last-write-wins merge — the JavaScript twin of the
 * Go model.KVStore and the Kotlin KvStore. All three have to agree on every rule
 * here, or two replicas of the same cluster silently disagree about a key.
 *
 * Entries are { value, version, deleted, expiresAt, deletedAt }; a delete is a
 * tombstone carrying the version of the delete, so a stale set cannot resurrect
 * a concurrently deleted key. A counter or a set also has { type, baseCounter,
 * baseNode }, and its value is then its replicated state (see typed.js).
 */
class KvStore {
  constructor(nodeId, opts = {}) {
    this.nodeId = nodeId;
    /**
     * What this store's own counts are recorded under in counters and sets.
     * behind means this node may have published versions it no longer knows of,
     * so the next one it issues has to skip past them; skipped, that it has
     * done so. See writer.js.
     */
    this.writer = nodeId;
    this.behind = false;
    this.skipped = false;
    this.nowMs = opts.nowMs || Date.now;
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
    /** Gives { by, sig } for an update this node writes or merges, when it signs. */
    this.sign = null;
    /** Each public key once: most entries share a few. */
    this.signers = new Map();
    /** Built the first time a peer asks for it, and kept up to date from then on. */
    this.keyTree = null;
    /** Every key in order, likewise. */
    this.keyIndex = null;
    /**
     * Encrypts and decrypts the values under private prefixes; core/private.js is
     * one. The store holds them encrypted, like every other node: they are encrypted
     * where a local write comes in and decrypted where a value is shown, so that
     * whatever passes them on, hashes or saves them needs to know nothing of it.
     */
    this.privacy = null;
    /** Decides which entries are barred; see setBar. */
    this.bar = null;
    this.barred = new Set();
  }

  /**
   * Has f decide which entries are barred, now and whenever one is stored: those a
   * write rule did not let their signer write. They stay readable, but between
   * nodes they count as absent, so that a peer sends what it has for the key and
   * that replaces them whatever its version. Null bars nothing. Go's
   * pkg/discovery/model/barred.go.
   */
  setBar(f) {
    this.bar = f;
    for (const [k, e] of this.store) this.place(k, e);
  }

  /** Whether an entry counts between nodes. */
  place(key, e, barred = !!this.bar && this.bar(KvStore.entryUpdate(key, e))) {
    if (barred) this.barred.add(key);
    else this.barred.delete(key);
    if (!this.keyTree) return;
    if (barred) this.keyTree.drop(key);
    else this.keyTree.put(key, KvStore.treeHash(key, e));
  }

  /** The entry for a key as other nodes see it: a barred one is not there. */
  counted(key) {
    return this.barred.has(key) ? undefined : this.store.get(key);
  }

  /** Every change to the map goes through put or drop, so the tree and the index cannot miss one. */
  put(key, e) {
    if (e.by) {
      if (!this.signers.has(e.by)) {
        if (this.signers.size >= 1024) this.signers.clear(); // only costs memory
        this.signers.set(e.by, e.by);
      }
      e.by = this.signers.get(e.by);
    }
    if (this.keyIndex && !this.store.has(key)) this.keyIndex.put(key);
    this.store.set(key, e);
    this.place(key, e);
  }

  drop(key) {
    if (this.store.delete(key) && this.keyIndex) this.keyIndex.drop(key);
    this.history.delete(key);
    this.barred.delete(key);
    if (this.keyTree) this.keyTree.drop(key);
  }

  tree() {
    if (!this.keyTree) {
      this.keyTree = new KeyTree();
      for (const [k, e] of this.store) if (!this.barred.has(k)) this.keyTree.put(k, KvStore.treeHash(k, e));
    }
    return this.keyTree;
  }

  /** Every key in order, tombstones included. Not to be changed. */
  keys() {
    if (!this.keyIndex) this.keyIndex = new KeyIndex(this.store.keys());
    return this.keyIndex.keys();
  }

  /** Issues the next version, or null when the counter is exhausted. */
  tick() {
    if (this.behind) {
      this.clock = freshStart(this.clock, this.nowMs());
      this.behind = false;
      this.skipped = true;
    }
    if (this.clock >= MAX_VERSION_COUNTER) return null;
    this.clock++;
    return version(this.clock, this.nodeId);
  }

  setOnChange(f) {
    this.onChange = f;
  }

  /** Throws when a persisted value is in an encoding this version does not know. */
  static checkState(entries) {
    for (const e of Object.values(entries || {})) if (e && e.enc) V.decodeValue(String(e.value), e.enc);
  }

  /** Installs a persisted state without firing onChange (startup, before the persister is wired). */
  loadState(clock, entries) {
    this.clock = Number(clock) || 0;
    this.store.clear();
    this.barred.clear();
    this.keyTree = null;
    this.keyIndex = null;
    for (const [k, e] of Object.entries(entries || {})) {
      if (!e || typeof e !== 'object') continue;
      this.store.set(k, {
        value: typeof e.value === 'string' ? V.decodeValue(e.value, e.enc) : '',
        version: version(e.version && e.version.counter, e.version && e.version.node),
        deleted: e.deleted === true,
        expiresAt: Number(e.expires_at) || 0,
        deletedAt: Number(e.deleted_at) || 0,
        ...(e.type ? { type: String(e.type), baseCounter: Number(e.base_counter) || 0, baseNode: String(e.base_node || '') } : {}),
        ...proofFields(e),
      });
    }
  }

  /** The persistable snapshot: the clock and every entry, in the Go file layout. */
  snapshotState() {
    // Keys are user data: __proto__ must be an own property, not a setter.
    const entries = Object.create(null);
    for (const [k, e] of this.store) {
      const out = { ...V.encodeValue(e.value), version: { counter: e.version.counter, node: e.version.node } };
      if (e.deleted) out.deleted = true;
      if (e.expiresAt) out.expires_at = e.expiresAt;
      if (e.deletedAt) out.deleted_at = e.deletedAt;
      if (e.type) {
        out.type = e.type;
        if (e.baseCounter) out.base_counter = e.baseCounter;
        if (e.baseNode) out.base_node = e.baseNode;
      }
      if (e.by) out.by = e.by;
      if (e.sig) out.sig = e.sig;
      if (e.was) out.was = e.was;
      entries[k] = out;
    }
    return { clock: this.clock, entries };
  }

  setLimits(limits) {
    this.limits = { maxValueBytes: 0, maxKeys: 0, ...(limits || {}) };
  }

  /**
   * What this store already holds that the given limits would refuse today.
   * Such entries stay: a limit is applied to writes, never to what is there.
   */
  exceeding({ maxValueBytes = 0 } = {}, sampleSize = 5) {
    const oversized = [];
    let liveKeys = 0;
    const now = this.nowSec();
    for (const [key, e] of this.store) {
      if (!KvStore.visible(e, now)) continue;
      liveKeys++;
      const bytes = V.byteSize(e.value);
      if (maxValueBytes > 0 && bytes > maxValueBytes) oversized.push({ key, bytes });
    }
    oversized.sort((a, b) => b.bytes - a.bytes || compareWireStrings(a.key, b.key));
    return { liveKeys, oversizedCount: oversized.length, oversized: oversized.slice(0, sampleSize) };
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
    if (!representable(key) || !representableValue(value)) return REFUSAL.NOT_REPRESENTABLE;
    // Measured as the value will be written on the wire, not as it sits in
    // memory: an unpaired surrogate is escaped to six characters, and a raw
    // length check would wave it through to strand itself.
    //
    // The cheap test first, because the exact one walks the value and almost
    // every value is nowhere near: nothing shorter than a sixth of the ceiling
    // can exceed it however badly it escapes. escapedLen counts the quotes,
    // which the reserve covers, so they come back off here.
    if (value.length > MAX_REPLICABLE_VALUE_BYTES / 6
      && (V.isBinary(value) ? value.length - 1 : escapedLen(value) - 2) > MAX_REPLICABLE_VALUE_BYTES) {
      return REFUSAL.UNSHIPPABLE;
    }
    const { maxValueBytes, maxKeys } = this.limits;
    if (maxValueBytes > 0 && V.byteSize(value) > maxValueBytes) return REFUSAL.TOO_LARGE;
    if (maxKeys <= 0) return null;
    const existing = this.store.get(key);
    if (existing && KvStore.visible(existing, nowSec)) return null; // an update never grows the keyspace
    let live = 0;
    for (const e of this.store.values()) if (KvStore.visible(e, nowSec)) live++;
    return live < maxKeys ? null : REFUSAL.TOO_MANY_KEYS;
  }

  /** The same for a write made on this node. */
  admitWrite(key, value, nowSec, type = '') {
    return this.prepare(key, value, nowSec, type).refusal;
  }

  /** A value of this node as it will be stored: { value, refusal }. */
  prepare(key, value, nowSec, type) {
    const refused = (refusal) => ({ value, refusal });
    if (this.textOnly && V.isBinary(value)) return refused(REFUSAL.BINARY_NOT_YET);
    if (this.privacy && representable(key) && representableValue(value)) {
      if (type) {
        if (this.privacy.privateFor(key)) return refused(REFUSAL.PRIVATE_TYPED);
      } else {
        try {
          value = this.privacy.sealValue(key, value);
        } catch {
          return refused(REFUSAL.NO_PRIVATE_KEY);
        }
      }
    }
    return refused(this.admit(key, value, nowSec));
  }

  /** A stored value as a reader sees it: { value, private }, private being '', 'open', or 'locked' when this node cannot read it. */
  reveal(key, type, stored) {
    if (type) return { value: T.renderTyped(type, stored), private: '' };
    if (!this.privacy || !V.privateKeyOf(stored)) return { value: stored, private: '' };
    const value = this.privacy.openValue(key, stored);
    return value === null ? { value: '', private: 'locked' } : { value, private: 'open' };
  }

  /**
   * Writes a value again that is not stored the way it should be, encrypted or not.
   * It does not change and neither does its expiry. Gives { update, refusal }.
   */
  reseal(key) {
    const e = this.store.get(key);
    const { value, private: state } = this.reveal(key, '', e.value);
    if (state === 'locked') return { update: null, refusal: REFUSAL.LOCKED };
    const { refusal } = this.prepare(key, value);
    const update = refusal ? null : this.write(key, value, { expiresAt: e.expiresAt });
    return { update, refusal: refusal || (update ? null : REFUSAL.CLOCK_EXHAUSTED) };
  }

  /** The keys that should be private, going by their name, and hold a value in plain. */
  exposed() {
    const now = this.nowSec();
    return this.keys().filter((k) => {
      const e = this.store.get(k);
      return !e.type && KvStore.visible(e, now) && !V.privateKeyOf(e.value) && this.privacy.privateFor(k);
    });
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
      out.push(KvStore.keyVersion(k, e));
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
    if (V.isBinary(e.value)) return createHash('sha256').update(V.toBytes(e.value)).digest('hex');
    // One pass for the usual case; the tree hashes a value whenever it changes.
    if (representable(e.value)) return createHash('sha256').update(e.value, 'utf8').digest('hex');
    // wtf8, not update(value, 'utf8'): the latter substitutes U+FFFD for an
    // unpaired surrogate, so a node holding one reported the hash of a value it
    // did not hold and the consistency check called that agreement.
    return createHash('sha256').update(wtf8(e.value)).digest('hex');
  }

  static keyVersion(key, e) {
    return {
      key, version: e.version, deleted: e.deleted, vhash: KvStore.valueHash(e),
      ...(e.expiresAt ? { expiresAt: e.expiresAt } : {}), ...typedFields(e),
    };
  }

  /**
   * The hash of everything two replicas must agree on for a key. Digest version
   * 2 adds the expiry; a typed value adds its type and base to either.
   */
  static entryHash(key, e, digestVersion) {
    let s = `\u0000${e.version.counter}/${e.version.node}/${e.deleted ? 'true' : 'false'}\u0000${KvStore.valueHash(e)}`;
    if (digestVersion === 2) s += `\u0000${e.expiresAt || 0}`;
    if (e.type) s += `\u0000${e.type}\u0000${e.baseCounter}/${e.baseNode}`;
    return createHash('sha256').update(key, 'utf8').update(s, 'utf8').digest();
  }

  static treeHash(key, e) {
    return KvStore.entryHash(key, e, 2).subarray(0, HASH_BYTES);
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
    list.push({ version: e.version, value: e.value, deleted: e.deleted, local, at: this.nowSec(), ...(e.type ? { type: e.type } : {}) });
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
    if (!remove && opt.type) {
      if (opt.expiresAt) return null;
      try {
        value = T.normalizeTyped(opt.type, value);
      } catch (e) {
        typedRefusal(e);
        return null;
      }
    }
    if (!remove) {
      const ready = this.prepare(key, value, now, opt.type);
      if (ready.refusal !== null || (!opt.replace && this.wrongType(key, opt.type, now))) return null;
      value = ready.value;
    }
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
    const ver = this.tick();
    if (!ver) return null;
    const e = remove
      ? { value: '', version: ver, deleted: true, expiresAt: 0, deletedAt: now }
      : { value, version: ver, deleted: false, expiresAt: opt.expiresAt || 0, deletedAt: 0 };
    // Based on this very version, which nothing else has: it outranks every
    // state that exists, and later operations merge with it.
    if (!remove && opt.type) Object.assign(e, { type: opt.type, baseCounter: ver.counter, baseNode: ver.node });
    return this.commitLocal(key, e);
  }

  signed(key, e) {
    const { by, sig, was, ...bare } = e;
    return this.sign ? { ...bare, ...this.sign(KvStore.entryUpdate(key, bare)) } : bare;
  }

  commitLocal(key, entry) {
    const e = this.signed(key, entry);
    this.put(key, e);
    this.record(key, e, true);
    this.changed();
    return KvStore.entryUpdate(key, e);
  }

  /** Whether a live key holds a counter or a set that a write of this type would discard. */
  wrongType(key, type = '', now = this.nowSec()) {
    const e = this.store.get(key);
    return !!e && !!e.type && e.type !== (type || '') && KvStore.visible(e, now);
  }

  /** Adds delta to a counter, creating it at zero. Returns as operate does. */
  increment(key, delta) {
    return this.operate(key, T.TYPE_COUNTER, (state) => T.incrementCounter(state, this.writer, delta));
  }

  /** Adds an element to a set, creating it empty. */
  addElement(key, elem) {
    if (!representable(elem)) return { update: null, refusal: REFUSAL.NOT_REPRESENTABLE };
    return this.operate(key, T.TYPE_SET, (state) => T.addToSet(state, this.writer, elem));
  }

  /** Removes an element from a set. */
  removeElement(key, elem) {
    return this.operate(key, T.TYPE_SET, (state) => T.removeFromSet(state, elem));
  }

  /** Gives one field of a map a value, creating the map empty. */
  setField(key, name, value) {
    if (!representable(name) || !representable(value)) return { update: null, refusal: REFUSAL.NOT_REPRESENTABLE };
    return this.operate(key, T.TYPE_MAP, (state) => T.setField(state, this.writer, name, value));
  }

  /** Removes one field of a map. */
  removeField(key, name) {
    return this.operate(key, T.TYPE_MAP, (state) => T.removeField(state, this.writer, name));
  }

  /**
   * Applies one operation to a typed value. Returns { update, refusal }; both
   * null means the operation had nothing to change.
   */
  operate(key, type, op) {
    const refused = (refusal) => ({ update: null, refusal });
    if (!representable(key)) return refused(REFUSAL.NOT_REPRESENTABLE);
    if (this.privacy && this.privacy.privateFor(key)) return refused(REFUSAL.PRIVATE_TYPED);
    const now = this.nowSec();
    const cur = this.store.get(key);
    const live = !!cur && KvStore.visible(cur, now);
    if (live && cur.type !== type) return refused(REFUSAL.WRONG_TYPE);
    // Over a tombstone: based on it, so that replicas which have both seen the
    // delete start the same new value.
    const base = cur ? epochOf(cur) : version(0, '');
    let next;
    try {
      next = op(live ? cur.value : '');
    } catch (e) {
      return refused(typedRefusal(e));
    }
    if (next === null) return refused(null);
    const refusal = this.admit(key, next, now);
    if (refusal) return refused(refusal);
    const ver = this.tick();
    if (!ver) return refused(REFUSAL.CLOCK_EXHAUSTED);
    return {
      update: this.commitLocal(key, {
        value: next, version: ver, deleted: false, expiresAt: 0, deletedAt: 0,
        type, baseCounter: base.counter, baseNode: base.node,
      }),
      refusal: null,
    };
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
      || !wireInt(u.expiresAt || 0) || !wireInt(u.deletedAt || 0) || !wireInt(u.baseCounter || 0)) {
      return { applied: false, refusal: REFUSAL.IMPLAUSIBLE_VERSION };
    }
    const deleted = u.action === KVAction.DELETE;
    let e = {
      value: u.value || '',
      version: u.version,
      deleted,
      expiresAt: u.expiresAt || 0,
      deletedAt: deleted && !u.deletedAt ? this.nowSec() : u.deletedAt || 0,
    };
    Object.assign(e, proofFields(u));
    if (u.type && !deleted) { // a tombstone has no type
      try {
        e = { ...e, value: T.normalizeTyped(u.type, e.value), expiresAt: 0, deletedAt: 0, ...typedFields(u) };
      } catch (err) {
        return { applied: false, refusal: typedRefusal(err) };
      }
    }
    if (u.version.counter > this.clock) {
      // Its own write, and one it does not know of. Once is enough: the skip
      // clears whatever else is still to come back, and two nodes sharing an
      // identity would set each other off without end.
      if (u.version.node === this.nodeId && !this.skipped) this.behind = true;
      this.clock = u.version.counter;
    }
    // Staleness first: an update that lost the race would not have been stored
    // whatever its size, so calling it refused reports a divergence that does
    // not exist.
    const current = this.counted(u.key);
    let joined = false;
    if (current) {
      let order = orderOf(e, current);
      if (order >= 0) this.checkWriter(e, current);
      if (order === 0 && e.type) {
        // Two states of one value: join them, under the newer of the versions.
        const given = e.value;
        try {
          e.value = T.mergeTyped(e.type, current.value, e.value);
        } catch (err) {
          return { applied: false, refusal: typedRefusal(err) };
        }
        if (versionNewer(current.version, e.version)) e.version = current.version;
        if (e.value !== current.value || !versionEqual(e.version, current.version)) {
          order = 1;
          if (e.value !== given || !versionEqual(e.version, u.version)) {
            // Nobody has signed this. If both parts were, this node does.
            const both = !!e.sig && !!current.sig;
            const { by, sig, ...bare } = e;
            e = both ? this.signed(u.key, bare) : bare;
            joined = both;
          }
        }
      }
      if (order <= 0) return { applied: false, refusal: null };
    } else {
      this.checkWriter(e, null);
    }
    // Enforced against a peer as well as a local writer: a limit that the node
    // it protects is the only one unable to fill is not a limit.
    if (!deleted) {
      const refusal = this.admit(u.key, e.value, this.nowSec());
      if (refusal !== null) return { applied: false, refusal };
    }
    this.put(u.key, e);
    // Every node that may write the key makes the same of the same two parts, and
    // signs that, so this one agrees with them although it may not.
    if (joined) this.place(u.key, e, false);
    this.record(u.key, e, false);
    this.changed();
    return { applied: true, refusal: null };
  }

  /**
   * Whether an update would change anything here, so that one that would not need
   * not be checked. A counter past the clock is a change as well.
   */
  wants(u) {
    if (u.version.counter > this.clock) return true;
    const current = this.counted(u.key);
    if (!current) return true;
    const e = { version: u.version, ...(u.action === KVAction.DELETE ? {} : typedFields(u)) };
    const order = orderOf(e, current);
    return order > 0 || (order === 0 && !!e.type
      && (!versionEqual(u.version, current.version) || (u.value || '') !== current.value));
  }

  /** The keys whose entry fails a check, sorted, tombstones included. */
  unlike(check) {
    const out = [];
    for (const [k, e] of this.store) if (!check(KvStore.entryUpdate(k, e))) out.push(k);
    return out.sort(compareWireStrings);
  }

  /**
   * Signs an entry as this node's, under a new version. Unlike a rewrite it keeps
   * the base of a counter or a set, so that operations made elsewhere at the same
   * time are not lost. Returns the update, or null if there is no such key or no
   * version left.
   */
  vouch(key) {
    const held = this.store.get(key);
    const ver = held ? this.tick() : null;
    if (!ver) return null;
    const e = { ...held, version: ver };
    if (e.deleted) Object.assign(e, { value: '', expiresAt: 0, deletedAt: e.deletedAt || this.nowSec() });
    return this.commitLocal(key, e);
  }

  /**
   * Retires the writer id if a replica holds counts under it that this one does
   * not: they were lost here, and counting on from the older number would
   * repeat them.
   */
  checkWriter(e, current) {
    if (!e.type || !e.value.includes(this.writer)) return;
    const mine = current && current.type === e.type ? current.value : '';
    if (!T.typedAhead(e.type, e.value, mine, this.writer)) return;
    this.writer = newWriterId();
  }

  get(key) {
    const e = this.entry(key);
    return e ? e.value : undefined;
  }

  /** The full live entry for a key, which a compare-and-swap precondition is built from. */
  entry(key) {
    const e = this.store.get(key);
    if (!e || !KvStore.visible(e, this.nowSec())) return null;
    return this.reading(key, e);
  }

  reading(key, e) {
    const { value, private: state } = this.reveal(key, e.type, e.value);
    return { key, value, version: e.version, expiresAt: e.expiresAt, ...(e.type ? { type: e.type } : {}), ...(state ? { private: state } : {}) };
  }

  /** Every live key with its version and expiry, sorted by key. */
  entries() {
    const now = this.nowSec();
    const out = [];
    for (const k of this.keys()) {
      const e = this.store.get(k);
      if (KvStore.visible(e, now)) out.push(this.reading(k, e));
    }
    return out;
  }

  /** An entry as a listing shows it: only the beginning of a long value. */
  brief(key, e) {
    const r = this.reading(key, e);
    if (V.isBinary(r.value)) return { ...r, value: V.describeValue(r.value), truncated: false, valueLength: V.byteSize(r.value), binary: true };
    return { ...r, value: r.value.slice(0, 512), truncated: r.value.length > 512, valueLength: r.value.length };
  }

  /**
   * Up to limit live keys that sort after a key and contain a text: { total,
   * offset, entries, next }, next being '' at the end. Because the place is a key and not
   * a number, writes between two pages cannot make a key that was there all along
   * appear twice or not at all.
   */
  pageAfter({ query = '', after = '', limit = 200 } = {}) {
    limit = Math.max(1, Math.min(200, Math.floor(Number(limit) || 200)));
    const needle = String(query).toLowerCase();
    const now = this.nowSec();
    const keys = this.keys();
    const found = [];
    let total = 0;
    let offset = 0;
    let more = false;
    const from = after ? firstAfter(keys, after) : 0;
    for (let i = 0; i < keys.length; i++) {
      const e = this.store.get(keys[i]);
      if (!KvStore.visible(e, now) || (needle && !keys[i].toLowerCase().includes(needle))) continue;
      total++;
      if (i < from) {
        offset++;
        continue;
      }
      if (found.length < limit) found.push(this.brief(keys[i], e));
      else more = true;
    }
    return { total, offset, entries: found, next: more ? found.at(-1).key : '' };
  }

  page({ query = '', offset = 0, limit = 200 } = {}) {
    limit = Math.max(1, Math.min(200, Math.floor(Number(limit) || 200)));
    offset = Math.max(0, Math.floor(Number(offset) || 0));
    const needle = String(query).toLowerCase(), now = this.nowSec();
    const keys = [];
    for (const k of this.keys()) if (KvStore.visible(this.store.get(k),now) && (!needle || k.toLowerCase().includes(needle))) keys.push(k);
    if(offset>=keys.length)offset=keys.length ? Math.floor((keys.length-1)/limit)*limit : 0;
    return { total: keys.length, offset, limit, entries: keys.slice(offset,offset+limit).map(k => this.brief(k,this.store.get(k))) };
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
      const size = V.byteSize(e.value);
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

  /**
   * Every entry, tombstones included — the snapshot a joining peer merges —
   * without what the peer's tree summary shows it already holds.
   */
  updates(have = '') {
    return this.updatesFor(this.keysBeyond(have));
  }

  /** Names what updates would return. */
  keysBeyond(have = '') {
    const beyond = have ? this.tree().keysBeyond(have) : null;
    return beyond ? beyond.sort(compareWireStrings) : this.keys();
  }

  /**
   * Updates for the keys from a position on, stopping before they take more than
   * maxBytes or there are more than maxCount: { updates, next }, next being the
   * position to go on from. One entry is returned whatever its size.
   */
  updatesFrom(keys, from, maxCount, maxBytes) {
    const updates = [];
    let size = 0;
    for (let i = from; i < keys.length; i++) {
      const e = this.store.get(keys[i]);
      if (!e) continue; // reclaimed meanwhile
      if (updates.length === maxCount || (updates.length && size + e.value.length > maxBytes)) return { updates, next: i };
      updates.push(KvStore.entryUpdate(keys[i], e));
      size += keys[i].length + Buffer.byteLength(e.value);
    }
    return { updates, next: keys.length };
  }

  /** Whether this store has an update: 'it', 'other' for something newer, or 'not'. */
  holds(u) {
    const cur = this.store.get(u.key);
    if (!cur) return 'not';
    const deleted = u.action === KVAction.DELETE;
    const e = { version: u.version, ...(deleted ? {} : typedFields(u)) };
    const order = orderOf(e, cur);
    if (order !== 0) return order < 0 ? 'other' : 'not';
    if (e.type) {
      try {
        return T.mergeTyped(e.type, cur.value, u.value) === cur.value ? 'it' : 'not';
      } catch {
        return 'not';
      }
    }
    return cur.deleted === deleted && (deleted || cur.value === u.value) ? 'it' : 'not';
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
    return (this.history.get(key) || []).map((h) => {
      const { value, private: state } = this.reveal(key, h.type, h.value);
      return { ...h, value, ...(state ? { private: state } : {}) };
    });
  }

  /**
   * The exchange for peers older than the tree, which are also the peers that
   * cannot hold a typed value, so typed keys are left out of it.
   *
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
    for (const [k, e] of this.store) if (!e.type && !this.barred.has(k) && (after === '' || compareWireStrings(k, after) > 0)) keys.push(k);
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

      const sum = KvStore.entryHash(k, e, digestVersion);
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
      const local = this.counted(adv.key);
      if (!local) {
        pull.push(adv.key);
        continue;
      }
      const { give, take } = KvStore.compare(local, adv);
      if (give && !local.type) push.push(KvStore.entryUpdate(adv.key, local));
      if (take) pull.push(adv.key);
    }
    for (const [k, e] of this.store) {
      if (advertised.has(k) || this.barred.has(k)) continue;
      if (!e.type && KvStore.inDigestRange(k, d.lo, d.hi)) push.push(KvStore.entryUpdate(k, e));
    }
    push.sort((a, b) => compareWireStrings(a.key, b.key));
    pull.sort(compareWireStrings);
    return { push: push.slice(0, maxPush), pull: pull.slice(0, maxPull) };
  }

  /** What a repair has to do about one advertised entry. */
  static compare(local, adv) {
    const order = orderOf(local, adv);
    if (order !== 0) return { give: order > 0, take: order < 0 };
    // Two states of one typed value: each side may hold what the other lacks.
    const differ = !!local.type
      && (!versionEqual(local.version, adv.version) || KvStore.valueHash(local) !== adv.vhash);
    return { give: differ, take: differ };
  }

  /** Summarises the keys under a hex prefix of their hash; null for no such prefix. */
  treeNode(prefix) {
    return this.tree().node(prefix);
  }

  /**
   * Answers a peer's tree nodes: for each that differs from this store's, the
   * nodes beneath it, or the entries themselves once there are few enough or
   * nothing is beneath it. Both budgets bound the answer; the caller shuffles
   * what it asks about, so what falls past them is reached on a later round.
   */
  compareTree(nodes, maxNodes, maxEntries) {
    const tree = this.tree();
    const below = [];
    const leaves = [];
    let listed = 0;
    for (const theirs of nodes) {
      const ours = tree.node(theirs.prefix);
      if (!ours || ours.hash === theirs.hash) continue;
      if (theirs.prefix.length === TREE_DEPTH || (theirs.keys >= 0 && ours.keys + theirs.keys <= TREE_LEAF_KEYS)) {
        if (listed > 0 && listed + ours.keys > maxEntries) continue;
        const entries = tree.keysUnder(theirs.prefix).sort(compareWireStrings)
          .map((k) => KvStore.keyVersion(k, this.store.get(k)));
        leaves.push({ prefix: theirs.prefix, entries });
        listed += entries.length + 1;
        continue;
      }
      if (below.length + 16 > maxNodes) continue;
      for (const d of '0123456789abcdef') below.push(tree.node(theirs.prefix + d));
    }
    return { below, leaves };
  }

  /** Compares everything a peer holds under a prefix with what is here: what to send it, and what to ask for. */
  reconcileLeaf(leaf) {
    const push = [];
    const pull = [];
    const seen = new Set();
    for (const adv of leaf.entries) {
      seen.add(adv.key);
      const local = this.counted(adv.key);
      const { give, take } = local ? KvStore.compare(local, adv) : { give: false, take: true };
      if (give) push.push(KvStore.entryUpdate(adv.key, local));
      if (take) pull.push(adv.key);
    }
    for (const k of this.tree().keysUnder(leaf.prefix)) {
      if (!seen.has(k)) push.push(KvStore.entryUpdate(k, this.store.get(k)));
    }
    return { push, pull };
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
      const was = e.sig ? KvStore.valueHash(e) : '';
      this.put(k, { ...e, value: '', deleted: true, deletedAt: now, ...(was ? { was } : {}) });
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
        this.drop(k);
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
      ...typedFields(e),
      ...proofFields(e),
    };
  }
}

module.exports = { KvStore, HISTORY_PER_KEY, REFUSAL, MAX_VERSION_COUNTER, bucketOf, representable, wtf8 };
