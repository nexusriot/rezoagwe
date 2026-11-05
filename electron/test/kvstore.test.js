'use strict';

const test = require('node:test');
const assert = require('node:assert/strict');

const { KvStore, REFUSAL } = require('../src/core/kvstore');
const { version, KVAction, FINGERPRINT_BUCKETS } = require('../src/proto/wire');

/**
 * The replication rules, asserted the way the Go and Kotlin stores assert them.
 * These are protocol, not implementation detail: if this store disagrees with
 * either of the others, two replicas of one cluster silently hold different
 * values and nothing reports it.
 */

const at = (t) => {
  let now = t;
  return { store: (id) => new KvStore(id, { nowSec: () => now }), set: (v) => { now = v; }, now: () => now };
};

test('persistence preserves prototype-named keys and tombstones', () => {
  for (const deleted of [false, true]) {
    const kv = new KvStore('n');
    for (const key of ['__proto__', 'constructor', 'toString']) {
      kv.write(key, 'saved');
      if (deleted) kv.remove(key);
    }
    const state = JSON.parse(JSON.stringify(kv.snapshotState()));
    const restored = new KvStore('n');
    restored.loadState(state.clock, state.entries);
    assert.deepEqual(restored.updates(), kv.updates());
  }
});

test('a local write stamps a version and reads back', () => {
  const kv = new KvStore('n1');
  const u = kv.write('colour', 'blue');
  assert.equal(u.version.counter, 1);
  assert.equal(u.version.node, 'n1');
  assert.equal(kv.get('colour'), 'blue');
});

test('last-write-wins: a newer version applies, an older one does not', () => {
  const kv = new KvStore('local');
  kv.write('k', 'mine'); // v1 local
  assert.ok(kv.apply({ action: KVAction.SET, key: 'k', value: 'theirs', version: version(5, 'remote') }));
  assert.equal(kv.get('k'), 'theirs');
  assert.ok(!kv.apply({ action: KVAction.SET, key: 'k', value: 'stale', version: version(2, 'remote') }));
  assert.equal(kv.get('k'), 'theirs');
});

test('re-delivering the same version is idempotent', () => {
  const kv = new KvStore('local');
  const u = { action: KVAction.SET, key: 'k', value: 'v', version: version(3, 'remote') };
  assert.ok(kv.apply(u));
  assert.ok(!kv.apply(u), 'equal is not newer');
});

test('applying a remote version advances the Lamport clock past it', () => {
  const kv = new KvStore('local');
  kv.apply({ action: KVAction.SET, key: 'k', value: 'v', version: version(9, 'remote') });
  const next = kv.write('other', 'x');
  assert.equal(next.version.counter, 10, "this node's later writes have to sort after what it has seen");
});

test('a delete is a tombstone a stale set cannot resurrect', () => {
  const kv = new KvStore('local');
  kv.apply({ action: KVAction.SET, key: 'k', value: 'v', version: version(4, 'remote') });
  kv.remove('k'); // local tombstone at v5
  assert.equal(kv.get('k'), undefined);
  assert.ok(!kv.apply({ action: KVAction.SET, key: 'k', value: 'back', version: version(4, 'remote') }));
  assert.equal(kv.get('k'), undefined);
  assert.equal(kv.tombstones(), 1);
});

test('compare-and-swap lands only against the expected version', () => {
  const kv = new KvStore('n');
  const first = kv.write('lock', 'a');
  assert.equal(kv.write('lock', 'b', { expect: version(99, 'nobody') }), null);
  assert.equal(kv.get('lock'), 'a');
  assert.ok(kv.write('lock', 'b', { expect: first.version }));
  assert.equal(kv.get('lock'), 'b');
});

test('a zero expected version means "only if absent", and absent covers a tombstone', () => {
  const kv = new KvStore('n');
  assert.ok(kv.write('lock', 'mine', { expect: version(0, '') }), 'claiming a free lock succeeds');
  assert.equal(kv.write('lock', 'yours', { expect: version(0, '') }), null, 'the lock is taken');
  kv.remove('lock');
  assert.ok(kv.write('lock', 'next', { expect: version(0, '') }), 'a tombstoned key reads as absent');
});

test('an expired key reads as absent and can be claimed again', () => {
  const clock = at(1000);
  const kv = clock.store('n');
  kv.write('session', 'v', { expiresAt: 1010 });
  assert.equal(kv.get('session'), 'v');
  clock.set(1010);
  assert.equal(kv.get('session'), undefined, 'expiry is exact at the second');
  assert.ok(kv.write('session', 'again', { expect: version(0, '') }));
});

test('expiry keeps the entry version instead of bumping the clock', () => {
  // Bumping it would let a sweep outrank a concurrent legitimate write, and
  // every replica sweeps independently.
  const clock = at(1000);
  const kv = clock.store('n');
  const written = kv.write('k', 'v', { expiresAt: 1005 });
  clock.set(1006);
  assert.equal(kv.sweepExpired(), 1);
  const tomb = kv.updates().find((u) => u.key === 'k');
  assert.equal(tomb.action, KVAction.DELETE);
  assert.deepEqual(tomb.version, written.version, 'the version must survive the sweep unchanged');
  assert.equal(kv.clock, written.version.counter);
});

test('two replicas sweeping independently reach the same state with no message', () => {
  const clock = at(1000);
  const a = clock.store('a');
  const b = clock.store('b');
  const u = a.write('k', 'v', { expiresAt: 1005 });
  b.apply(u);
  clock.set(1006);
  a.sweepExpired();
  b.sweepExpired();
  assert.deepEqual(a.updates(), b.updates());
});

test('a digest covers a bounded range and the cursor walks the keyspace', () => {
  const kv = new KvStore('n');
  for (const k of ['a', 'b', 'c', 'd', 'e']) kv.write(k, k);
  const first = kv.digest('', 2);
  assert.deepEqual(first.entries.map((e) => e.key), ['a', 'b']);
  assert.equal(first.lo, '');
  assert.equal(first.hi, 'b\u0000', 'hi is the last key’s exact successor, so the next batch starts there');
  const second = kv.digest(first.entries[first.entries.length - 1].key, 2);
  assert.deepEqual(second.entries.map((e) => e.key), ['c', 'd']);
  const third = kv.digest('d', 2);
  assert.deepEqual(third.entries.map((e) => e.key), ['e']);
  assert.equal(third.hi, '', 'reaching the tail is signalled by an empty hi, which restarts the cursor');
});

test('the digest range is what lets a receiver spot a key the sender never had', () => {
  const sender = new KvStore('s');
  const receiver = new KvStore('r');
  receiver.write('only-here', 'v');
  const digest = sender.digest('', 256); // empty store: entries [], hi ''
  const { push, pull } = receiver.reconcile(digest, 128, 128);
  assert.equal(pull.length, 0);
  assert.deepEqual(push.map((u) => u.key), ['only-here'],
    'without the range this key would look like "outside the batch" and never be repaired');
});

test('reconcile pushes what is newer here and pulls what is newer there', () => {
  const mine = new KvStore('mine');
  const theirs = new KvStore('theirs');
  mine.write('shared', 'old');
  const newer = theirs.apply({ action: KVAction.SET, key: 'shared', value: 'new', version: version(9, 'z') });
  assert.ok(newer);
  theirs.write('only-theirs', 'v');
  mine.write('only-mine', 'v');

  const digest = theirs.digest('', 256);
  const { push, pull } = mine.reconcile(digest, 128, 128);
  assert.deepEqual(pull, ['only-theirs', 'shared'],
    'their newer copy is pulled, and so is the key this node has never seen');
  assert.deepEqual(push.map((u) => u.key), ['only-mine'], 'what they lack inside the range is pushed');
});

test('a key outside the digest range is left alone', () => {
  const kv = new KvStore('n');
  kv.write('a', '1');
  kv.write('z', '26');
  const { push } = kv.reconcile({ from: 'p', lo: '', hi: 'b', entries: [] }, 128, 128);
  assert.deepEqual(push.map((u) => u.key), ['a'], 'z is outside (lo, hi) and must not be pushed');
});

test('repair traffic is bounded by maxPush and maxPull', () => {
  const kv = new KvStore('n');
  for (let i = 0; i < 50; i++) kv.write(`k${i}`, 'v');
  const { push } = kv.reconcile({ from: 'p', lo: '', hi: '', entries: [] }, 10, 10);
  assert.equal(push.length, 10);
});

test('tombstone GC is off by default and age-based when enabled', () => {
  const clock = at(1000);
  const kv = clock.store('n');
  kv.write('k', 'v');
  kv.remove('k');
  assert.equal(kv.gcTombstones(0), 0, 'GC off means nothing is ever reclaimed');
  clock.set(1000 + 30);
  assert.equal(kv.gcTombstones(60), 0, 'the tombstone is younger than the age');
  clock.set(1000 + 120);
  assert.equal(kv.gcTombstones(60), 1);
  assert.equal(kv.tombstones(), 0);
  assert.equal(kv.historyOf('k').length, 0, 'history goes with the key it described');
});

test('history records who wrote each version and whether it was local', () => {
  const kv = new KvStore('local');
  kv.write('k', 'first');
  kv.apply({ action: KVAction.SET, key: 'k', value: 'remote', version: version(7, 'other') });
  const history = kv.historyOf('k');
  assert.equal(history.length, 2);
  assert.equal(history[0].local, true);
  assert.equal(history[1].local, false);
  assert.equal(history[1].value, 'remote');
});

test('history is a bounded ring, not an ever-growing log', () => {
  const kv = new KvStore('n');
  for (let i = 0; i < 40; i++) kv.write('k', `v${i}`);
  assert.equal(kv.historyOf('k').length, 20);
});

test('entries hide tombstones and expired keys but updates carry them', () => {
  const clock = at(1000);
  const kv = clock.store('n');
  kv.write('live', 'v');
  kv.write('gone', 'v');
  kv.remove('gone');
  kv.write('soon', 'v', { expiresAt: 1001 });
  clock.set(1002);
  assert.deepEqual(kv.entries().map((e) => e.key), ['live']);
  assert.deepEqual(kv.updates().map((u) => u.key), ['gone', 'live', 'soon'], 'a joiner needs the tombstones too');
  assert.equal(kv.size(), 1);
});

test('a persisted store reloads with its clock, values and tombstones intact', () => {
  const kv = new KvStore('n');
  kv.write('a', 'v');
  kv.remove('b');
  const snapshot = kv.snapshotState();

  const restored = new KvStore('n');
  restored.loadState(snapshot.clock, snapshot.entries);
  assert.equal(restored.clock, kv.clock);
  assert.equal(restored.get('a'), 'v');
  assert.equal(restored.tombstones(), 1);
  const next = restored.write('c', 'v');
  assert.equal(next.version.counter, kv.clock + 1, 'the clock must not restart at 1 after a reload');
});

test('the change callback fires once per mutation and not on a refused write', () => {
  const kv = new KvStore('n');
  let changes = 0;
  kv.setOnChange(() => { changes++; });
  kv.write('k', 'v');
  assert.equal(changes, 1);
  kv.write('k', 'v2', { expect: version(99, 'nobody') });
  assert.equal(changes, 1, 'a refused compare-and-swap changed nothing to persist');
  kv.remove('k');
  assert.equal(changes, 2);
});

test('stats describe the shape of the store for the diagnostics screen', () => {
  const kv = new KvStore('n');
  kv.write('small', 'x');
  kv.write('big', 'y'.repeat(100));
  kv.remove('gone');
  const stats = kv.stats();
  assert.equal(stats.keys, 2);
  assert.equal(stats.tombstones, 1);
  assert.equal(stats.largestKey, 'big');
  assert.equal(stats.largestValueBytes, 100);
  assert.ok(stats.valueBytes >= 101);
});

// The store fingerprint is what a consistency check compares, so a JavaScript
// node and a Go node must produce byte-identical digests for the same entries.
// Anything else reports two converged replicas as divergent — the loudest
// possible false alarm, from the one feature whose whole job is to be trusted.
//
// These are the digests the Go KVStore.Fingerprint emits for the entries below.
const GO_FINGERPRINT = {
  7: '2b28e2ab4fe49de1ac3292835d3f89a2d896a3349a7cba255bfb32eefce76ffd',
  13: '80c5334e9dffd54e9791a5080260534d255246b82b94077e9537e2ef01c05fd3',
};
const ZERO = '0'.repeat(64);

function vectorStore() {
  const kv = new KvStore('node-a');
  kv.apply({ action: KVAction.SET, key: 'alpha', value: 'one', version: { counter: 3, node: 'node-a' }, expiresAt: 0, deletedAt: 0 });
  kv.apply({ action: KVAction.SET, key: 'beta', value: 'two', version: { counter: 7, node: 'node-b' }, expiresAt: 0, deletedAt: 0 });
  kv.apply({ action: KVAction.DELETE, key: 'gamma', value: '', version: { counter: 9, node: 'node-a' }, expiresAt: 0, deletedAt: 1700000000 });
  return kv;
}

test('the store fingerprint matches the Go vectors byte for byte', () => {
  const f = vectorStore().fingerprint();

  assert.equal(f.buckets.length, FINGERPRINT_BUCKETS);
  assert.equal(f.keys, 2, 'the tombstone must not be counted as a live key');
  assert.equal(f.tombstones, 1);
  assert.equal(f.clock, 9, 'the clock must have advanced past every version applied');

  for (let i = 0; i < FINGERPRINT_BUCKETS; i++) {
    assert.equal(f.buckets[i], GO_FINGERPRINT[i] ?? ZERO, `bucket ${i} differs from Go`);
  }
});

// The fold is an XOR so it cannot depend on insertion order: two replicas that
// learned the same writes in a different sequence have to agree, or the check
// is worse than not having one.
test('the fingerprint does not depend on the order entries were learned', () => {
  const forwards = vectorStore().fingerprint();

  const backwards = new KvStore('node-a');
  backwards.apply({ action: KVAction.DELETE, key: 'gamma', value: '', version: { counter: 9, node: 'node-a' }, expiresAt: 0, deletedAt: 1700000000 });
  backwards.apply({ action: KVAction.SET, key: 'beta', value: 'two', version: { counter: 7, node: 'node-b' }, expiresAt: 0, deletedAt: 0 });
  backwards.apply({ action: KVAction.SET, key: 'alpha', value: 'one', version: { counter: 3, node: 'node-a' }, expiresAt: 0, deletedAt: 0 });

  assert.deepEqual(backwards.fingerprint().buckets, forwards.buckets);
});

// A key stays in the bucket its *name* chose, whatever happens to its value.
// Bucketing on the whole entry instead relocates a key on every write, so one
// stale value lights up two buckets and neither names a region you could go and
// look at — which is the only reason to have buckets rather than one digest.
test('a differing version changes exactly one bucket, and does not relocate the key', () => {
  const a = vectorStore();
  const b = vectorStore();
  b.apply({ action: KVAction.SET, key: 'alpha', value: 'one', version: { counter: 4, node: 'node-a' }, expiresAt: 0, deletedAt: 0 });

  const fa = a.fingerprint();
  const fb = b.fingerprint();
  const differing = fa.buckets.filter((v, i) => v !== fb.buckets[i]).length;
  assert.equal(differing, 1, 'exactly one bucket should differ for one differing key');
});

// Two empty stores must agree, or every fresh cluster starts out "divergent".
test('two empty stores fingerprint identically', () => {
  const a = new KvStore('node-a').fingerprint();
  const b = new KvStore('node-b').fingerprint();
  assert.deepEqual(a.buckets, b.buckets);
  assert.ok(a.buckets.every((v) => v === ZERO), 'an empty store should fold to zeroes');
});

/**
 * apply collapsed "I have something newer" and "I will not hold this at all"
 * into one false, and every caller read the pair as staleness. They need
 * opposite responses — one is last-write-wins working, the other is a replica
 * that cannot converge — so the store has to say which it was.
 */
test('applyWithReason separates a refusal from staleness', () => {
  const kv = new KvStore('n1');
  kv.setLimits({ maxValueBytes: 8, maxKeys: 2 });

  assert.ok(kv.applyWithReason({ action: KVAction.SET, key: 'a', value: 'ok', version: version(1, 'p') }).applied);

  // Genuinely stale: the store already holds a newer version, no refusal.
  const stale = kv.applyWithReason({ action: KVAction.SET, key: 'a', value: 'old', version: version(0, 'p') });
  assert.equal(stale.applied, false);
  assert.equal(stale.refusal, null, 'a stale update is not a refusal');

  const tooBig = kv.applyWithReason({
    action: KVAction.SET, key: 'b', value: 'far too long to fit', version: version(9, 'p'),
  });
  assert.equal(tooBig.applied, false);
  assert.equal(tooBig.refusal, REFUSAL.TOO_LARGE);

  assert.ok(kv.applyWithReason({ action: KVAction.SET, key: 'b', value: 'fits', version: version(10, 'p') }).applied);
  const tooMany = kv.applyWithReason({ action: KVAction.SET, key: 'c', value: 'fits', version: version(11, 'p') });
  assert.equal(tooMany.applied, false);
  assert.equal(tooMany.refusal, REFUSAL.TOO_MANY_KEYS);

  // apply keeps its boolean contract for callers that only ask whether the
  // store changed.
  assert.equal(kv.apply({ action: KVAction.SET, key: 'd', value: 'fits', version: version(12, 'p') }), false);
});

/**
 * The case the fingerprint was blind to.
 *
 * Two nodes started from copies of one state file share a node id, so their
 * writes to a shared key carry the *same* version. Neither is newer, so
 * neither replica ever accepts the other and the values stay different for
 * good — and the fingerprint, which folded the version but not the value,
 * reported the two as identical. Measured on a live six-node cluster: 45
 * seconds of anti-entropy, both sides still split, `converged: true`.
 */
test('two values at one version do not fingerprint the same', () => {
  const ver = { counter: 100, node: '00000000-dead-beef' };
  const a = new KvStore('node-a');
  a.apply({ action: KVAction.SET, key: 'race', value: 'written-by-A', version: ver, expiresAt: 0, deletedAt: 0 });
  const b = new KvStore('node-b');
  b.apply({ action: KVAction.SET, key: 'race', value: 'written-by-B', version: ver, expiresAt: 0, deletedAt: 0 });

  assert.notDeepEqual(a.fingerprint().buckets, b.fingerprint().buckets,
    'two replicas holding different values at one version fingerprinted identically');

  // And the second round names the key rather than reporting a bucket it
  // cannot explain.
  const bucket = a.fingerprint().buckets.findIndex((d, i) => d !== b.fingerprint().buckets[i]);
  const [ea] = a.bucketEntries(FINGERPRINT_BUCKETS, [bucket]);
  const [eb] = b.bucketEntries(FINGERPRINT_BUCKETS, [bucket]);
  assert.equal(ea.key, 'race');
  assert.deepEqual(ea.version, eb.version, 'the test is not reproducing the equal-version case');
  assert.ok(ea.vhash && ea.vhash !== eb.vhash, 'the value hashes did not distinguish the two');
});

/**
 * Applying a remote update stores whatever value rides along with a delete,
 * and nothing on the wire guarantees that field is cleared. Folding it in
 * would make two replicas holding the same tombstone report as divergent.
 */
test('a value carried by a tombstone is not fingerprinted', () => {
  const ver = { counter: 4, node: 'node-a' };
  const clean = new KvStore('node-a');
  clean.apply({ action: KVAction.DELETE, key: 'gone', value: '', version: ver, expiresAt: 0, deletedAt: 1700000000 });
  const noisy = new KvStore('node-b');
  noisy.apply({ action: KVAction.DELETE, key: 'gone', value: 'left over', version: ver, expiresAt: 0, deletedAt: 1700000000 });

  assert.deepEqual(clean.fingerprint().buckets, noisy.fingerprint().buckets,
    'a value carried by a delete made two identical tombstones look divergent');
});

// Found on a three-node cluster of real hardware: a value written here holding
// an unpaired surrogate reached the Go node as U+FFFD and the Android node as
// "?" — three different values at one version, which anti-entropy compares and
// is right to call agreement. Nothing could then repair it.
const LONE = `blob-${String.fromCharCode(0xd800)}-end`;

test('a value that cannot survive the wire is refused', () => {
  const kv = new KvStore('n1');
  assert.equal(kv.admit('k', LONE), REFUSAL.NOT_REPRESENTABLE);
  assert.equal(kv.write('k', LONE, {}), null);
  assert.equal(kv.get('k'), undefined, 'a refused value was stored anyway');
});

test('a key that cannot survive the wire is refused', () => {
  const kv = new KvStore('n1');
  assert.equal(kv.write(LONE, 'fine', {}), null);
  assert.equal(kv.entries().length, 0);
});

// A delete carries a key and no value, so it skips admit entirely — and a
// mangled key tombstones a different key on every other replica.
test('a delete with an unrepresentable key is refused', () => {
  const kv = new KvStore('n1');
  assert.equal(kv.remove(LONE, {}), null);
  kv.write('ordinary', 'v', {});
  assert.notEqual(kv.remove('ordinary', {}), null, 'an ordinary delete must still work');
});

test('a remote update that cannot survive the wire is refused', () => {
  const kv = new KvStore('n1');
  const res = kv.applyWithReason({
    action: KVAction.SET, key: 'k', value: LONE, version: version(9, 'peer'),
  });
  assert.equal(res.applied, false);
  assert.equal(res.refusal, REFUSAL.NOT_REPRESENTABLE);
});

// The refusal is about bytes that cannot arrive as they left, not about bytes
// that look unusual.
test('awkward but valid values are still accepted', () => {
  const kv = new KvStore('n1');
  for (const value of ['', 'plain', 'héllo', '🙂', '日本語', '\u0000\u0001', '"q" \\b\\', 'a\nb', '�']) {
    assert.notEqual(kv.write(`k:${value}`, value, {}), null, `refused ${JSON.stringify(value)}`);
    assert.equal(kv.get(`k:${value}`), value);
  }
});

// The hash has to describe what this node holds. update(value, 'utf8')
// substitutes U+FFFD for an unpaired surrogate, so a node holding one reported
// the hash of a value it did not hold — and the check called that agreement
// with a peer holding something else.
test('the value hash describes what is stored, not a normalised copy', () => {
  const { createHash } = require('node:crypto');
  const normalised = createHash('sha256').update(LONE, 'utf8').digest('hex');
  const faithful = KvStore.valueHash({ value: LONE, deleted: false });
  assert.notEqual(faithful, normalised,
    'a node holding an unpaired surrogate still reports the hash of U+FFFD');
});

// And for every value that can actually be stored, the hash is unchanged — it
// is pinned byte for byte against the Go and Kotlin ports.
test('the value hash is unchanged for every representable value', () => {
  const { createHash } = require('node:crypto');
  for (const value of ['plain', 'héllo', '🙂', '日本語', '\u0000\u0001', 'a\nb', '�']) {
    assert.equal(
      KvStore.valueHash({ value, deleted: false }),
      createHash('sha256').update(value, 'utf8').digest('hex'),
      `hash drifted for ${JSON.stringify(value)}`,
    );
  }
});

test('key pages bound payloads and preserve full values for explicit reads',()=>{
 const s=new KvStore('id');for(let i=0;i<450;i++)s.write('k'+String(i).padStart(3,'0'),'x'.repeat(2000));
 const p=s.page({offset:200,limit:100});assert.equal(p.total,450);assert.equal(p.entries.length,100);assert.equal(p.entries[0].key,'k200');assert.equal(p.entries[0].value.length,512);assert.equal(p.entries[0].truncated,true);assert.equal(s.entry('k200').value.length,2000);
});

test('a page whose last key disappears falls back to the last available page',()=>{
 const s=new KvStore('id');for(let i=0;i<201;i++)s.write(String(i).padStart(3,'0'),'value');s.remove('200');
 const p=s.page({offset:200,limit:200});assert.equal(p.offset,0);assert.equal(p.entries.length,200);
});

// One update with a counter past 2^53 used to stick in the clock: clock++ no
// longer moved it, every later local write shared one version, and Go refused
// to parse the "1e+21" it was re-sent as. Mirrors Go's clockcap_test.go.
test('an update past the counter ceiling is refused and leaves the clock alone', () => {
  const { MAX_VERSION_COUNTER } = require('../src/core/kvstore');
  const kv = new KvStore('me');
  for (const counter of [1e21, MAX_VERSION_COUNTER + 2, -1, 2.5]) {
    const r = kv.applyWithReason({ action: KVAction.SET, key: 'k', value: 'v', version: version(counter, 'evil') });
    assert.equal(r.applied, false, `counter ${counter} applied`);
    assert.equal(r.refusal, REFUSAL.IMPLAUSIBLE_VERSION);
  }
  assert.equal(kv.clock, 0);
  assert.ok(kv.write('k', 'mine'), 'local write after a refused update');
});

test('a fractional expiry from a peer is refused, not stored and re-sent', () => {
  const kv = new KvStore('me');
  const r = kv.applyWithReason({ action: KVAction.SET, key: 'k', value: 'v', version: version(1, 'p'), expiresAt: 1762300000.5 });
  assert.equal(r.refusal, REFUSAL.IMPLAUSIBLE_VERSION);
});

test('the clock stops at the ceiling instead of issuing an unrepresentable counter', () => {
  const { MAX_VERSION_COUNTER } = require('../src/core/kvstore');
  const kv = new KvStore('me');
  assert.equal(kv.apply({ action: KVAction.SET, key: 'k', value: 'v', version: version(MAX_VERSION_COUNTER, 'p') }), true);
  assert.equal(kv.write('j', 'x'), null);
});
