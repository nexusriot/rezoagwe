'use strict';

const test = require('node:test');
const assert = require('node:assert/strict');

const { KvStore, REFUSAL } = require('../src/core/kvstore');
const { NodeEngine, DEFAULTS } = require('../src/core/node-engine');
const { MemNetwork } = require('../src/net/mem');
const { KVAction } = require('../src/proto/wire');
const W = require('../src/proto/wire');
const { settle: turns } = require('./settle');

/**
 * The three implementations are one protocol, so a correctness fix in the Go
 * node is a bug still open here until it lands here too. These are the ones
 * that were: an anti-entropy round that repaired half of what it identified,
 * a single keyspace cursor shared across every peer, and a store with no
 * bound on what a peer could push into it.
 */

/** Long intervals: these tests drive gossip themselves. */
const QUIET = {
  gossipIntervalMs: 3_600_000,
  heartbeatIntervalMs: 3_600_000,
  evictThresholdMs: 3_600_000,
  sweepIntervalMs: 3_600_000,
};

function cluster() {
  const net = new MemNetwork();
  const nodes = [];
  const make = async (name, port) => {
    const addr = `127.0.0.1:${port}`;
    const engine = new NodeEngine(
      { advertiseHost: '127.0.0.1', port, nick: name, psk: 'k', cluster: 'test', ...QUIET },
      null,
      { listen: async () => net.attach(addr) },
    );
    await engine.start();
    await engine.joining;
    nodes.push(engine);
    return engine;
  };
  const stopAll = async () => {
    for (const n of nodes) await n.stop();
  };
  return { make, stopAll };
}

const settle = (ms = 60) => turns(ms);

test('the digest is never wider than one round can repair', () => {
  const widths = (cfg) => {
    const e = Object.create(NodeEngine.prototype);
    e.config = { ...DEFAULTS, ...cfg };
    return e.effectiveDigestBatch();
  };
  assert.equal(widths({ digestBatch: 4096, maxPush: 128, maxPull: 64 }), 64,
    'a wide digest was not clamped to the smaller budget');
  assert.equal(widths({ digestBatch: 32, maxPush: 128, maxPull: 128 }), 32,
    'a digest inside the budget was changed');

  // The shipped default has to already satisfy it, or every cluster runs with
  // the bug until someone tunes it.
  assert.ok(DEFAULTS.digestBatch <= Math.min(DEFAULTS.maxPush, DEFAULTS.maxPull));
});

test('one round repairs everything the digest identified', async () => {
  const c = cluster();
  const a = await c.make('alice', 3210);
  const b = await c.make('bob', 3211);
  a.addPeer(b.addr);
  b.addPeer(a.addr);

  for (let i = 0; i < 300; i++) b.store.write(`k${String(i).padStart(4, '0')}`, 'v', {});

  await a.antiEntropyRound(b.addr);
  await settle(300);

  assert.ok(a.store.size() >= a.effectiveDigestBatch(),
    `one round repaired ${a.store.size()} keys of the ${a.effectiveDigestBatch()} it advertised for`);

  await c.stopAll();
});

test('each peer gets its own keyspace cursor', async () => {
  const cl = cluster();
  const a = await cl.make('alice', 3220);
  const b = await cl.make('bob', 3221);
  const c = await cl.make('carol', 3222);
  a.addPeer(b.addr);
  a.addPeer(c.addr);

  for (let i = 0; i < a.effectiveDigestBatch() * 3; i++) a.store.write(`k${String(i).padStart(5, '0')}`, 'v', {});

  await a.antiEntropyRound(b.addr);
  await a.antiEntropyRound(c.addr);
  const firstB = a.aeCursors.get(b.addr);
  const firstC = a.aeCursors.get(c.addr);
  assert.ok(firstB && firstC, 'cursors were not advanced');
  assert.equal(firstB, firstC, 'the first round against each peer covered different ranges');

  // A second round with b alone must not move c's cursor.
  await a.antiEntropyRound(b.addr);
  assert.notEqual(a.aeCursors.get(b.addr), firstB, "b's cursor did not advance");
  assert.equal(a.aeCursors.get(c.addr), firstC, "c's cursor moved because of a round with b");

  // And a departing peer takes its cursor with it.
  a.removePeer(b.addr);
  assert.equal(a.aeCursors.has(b.addr), false, 'the cursor survived the peer');

  await cl.stopAll();
});

test('a store limit refuses an oversize write from a peer as well as a local one', () => {
  const kv = new KvStore('n1', { limits: { maxValueBytes: 8 } });

  assert.ok(kv.write('k', '12345678', {}), 'a value exactly at the limit was refused');
  assert.equal(kv.write('k', '123456789', {}), null, 'a value over the limit was accepted');

  const applied = kv.apply({
    action: KVAction.SET, key: 'big', value: 'x'.repeat(64),
    version: { counter: 9, node: 'peer' }, expiresAt: 0, deletedAt: 0,
  });
  assert.equal(applied, false, 'an oversize remote update was applied');
  assert.equal(kv.get('big'), undefined);
  // The clock still advances: refusing the value is not a reason to let this
  // node's later writes sort before the one it refused.
  assert.equal(kv.clock, 9);
});

test('a key limit counts live keys and always allows an update', () => {
  const kv = new KvStore('n1', { limits: { maxKeys: 2 } });
  kv.write('a', '1', {});
  kv.write('b', '1', {});
  assert.equal(kv.write('c', '1', {}), null, 'a third key was accepted past maxKeys=2');
  assert.ok(kv.write('a', '2', {}), 'an update to a key already held was refused');

  kv.remove('a', {});
  assert.ok(kv.write('c', '1', {}), 'a deleted key did not free its slot');
});

test('an unlimited store is the default', () => {
  const kv = new KvStore('n1');
  assert.ok(kv.write('k', 'x'.repeat(100000), {}), 'the default store refused a large value');
});

test('a consistency check finds a divergent replica and localises it', async () => {
  const cl = cluster();
  const a = await cl.make('alice', 3230);
  const b = await cl.make('bob', 3231);
  a.addPeer(b.addr);
  b.addPeer(a.addr);

  for (let i = 0; i < 10; i++) {
    const u = a.store.write(`k${i}`, 'v', {});
    b.store.apply(u);
  }

  let report = await a.checkConsistency();
  assert.equal(report.converged, true, `identical replicas reported divergent: ${JSON.stringify(report.peers)}`);
  assert.equal(report.peers.length, 1);
  assert.equal(report.peers[0].reachable, true);
  assert.equal(report.peers[0].keys, 10);

  // One write b never sees.
  a.store.write('lost', 'value', {});
  report = await a.checkConsistency();
  assert.equal(report.converged, false, 'a missing key was reported as converged');
  assert.equal(report.peers[0].differingBuckets.length, 1, 'one differing key should light one bucket');
  assert.equal(report.peers[0].keys, 10);

  await cl.stopAll();
});

// A peer that does not answer says nothing about whether it agrees.
test('an unreachable peer is reported separately, not as a disagreement', async () => {
  const cl = cluster();
  const a = await cl.make('alice', 3240);
  a.addPeer('127.0.0.1:3999'); // never started

  const report = await a.checkConsistency();
  assert.equal(report.unreachable, 1);
  assert.equal(report.converged, true, 'an unreachable peer was counted as a disagreement');
  assert.equal(report.peers[0].reachable, false);
  assert.ok(report.peers[0].error, 'no reason given for the unreachable peer');

  await cl.stopAll();
});

test('the sweep summary describes the per-peer cursors', async () => {
  const cl = cluster();
  const a = await cl.make('alice', 3250);
  const b = await cl.make('bob', 3251);
  a.addPeer(b.addr);

  assert.match(a.sweepSummary(), /at the start of the keyspace/);

  for (let i = 0; i < a.effectiveDigestBatch() * 2; i++) a.store.write(`k${String(i).padStart(5, '0')}`, 'v', {});
  await a.antiEntropyRound(b.addr);
  assert.match(a.sweepSummary(), /1 of 1 peer\(s\) mid-sweep/);

  await cl.stopAll();
});

/**
 * A value no peer could ever receive is refused where it is written, not
 * stored and reported as written.
 *
 * Found by end-to-end testing the Go node: the datagram path refuses it on
 * size, the stream path refuses the frame, and a state sync builds that same
 * frame — so it was accepted locally and sat on one replica forever with
 * nothing able to repair it. Unlike maxValueBytes this is not configurable,
 * because it is not a policy: no setting makes such a value replicate.
 */
test('a value too large to replicate is refused with no limit configured', () => {
  const kv = new KvStore('n1');
  const atTheLine = 'x'.repeat(W.MAX_REPLICABLE_VALUE_BYTES);
  assert.equal(kv.admit('fits', atTheLine), null, 'a value exactly at the ceiling was refused');
  assert.equal(kv.admit('over', `${atTheLine}x`), REFUSAL.UNSHIPPABLE);
  assert.equal(kv.write('over', `${atTheLine}x`, {}), null, 'a refused value was written anyway');
});

// The ceiling is measured as the value will be written, not as it sits in
// memory. A lone surrogate is escaped to six characters, so a string a sixth
// of the ceiling is already at it, and a raw length check would wave it
// through to strand itself.
// A control character is one character held and six written — "\u0000" — so a
// run of them a quarter of the ceiling is already over it.
//
// This used to be written with unpaired surrogates, which escape the same way.
// Those are refused outright now (NOT_REPRESENTABLE), and the expansion they
// caused was never the interesting half: a control character is perfectly
// representable, round-trips exactly, and still sextuples.
test('the replication ceiling counts escaped length, not raw length', () => {
  const kv = new KvStore('n1');
  const escaping = '\u0000'.repeat(Math.floor(W.MAX_REPLICABLE_VALUE_BYTES / 4));
  assert.ok(escaping.length < W.MAX_REPLICABLE_VALUE_BYTES, 'the test value is not under the ceiling raw');
  assert.equal(kv.admit('blob', escaping), REFUSAL.UNSHIPPABLE,
    'a string that sextuples on the wire slipped past the ceiling');
});

// Why a write was refused has to be answerable: "null" reads the same for a
// lost race and a value that will never fit, and the caller owes the user
// different answers.
test('a refused write says which rule refused it', () => {
  const kv = new KvStore('n1');
  kv.setLimits({ maxValueBytes: 4, maxKeys: 1 });
  assert.equal(kv.admit('a', 'toolong'), REFUSAL.TOO_LARGE);
  assert.equal(kv.admit('a', 'ok'), null);
  kv.write('a', 'ok', {});
  assert.equal(kv.admit('b', 'ok'), REFUSAL.TOO_MANY_KEYS);
});

// The same ceiling in both implementations, or a value one accepts is one the
// other refuses and the cluster splits along whichever wrote it.
test('the replication ceiling is the one Go uses', () => {
  assert.equal(W.MAX_FRAME_BYTES, 64 << 20);
  assert.equal(W.MAX_REPLICABLE_VALUE_BYTES, (64 << 20) - (64 << 10));
});

/**
 * The chat sequence is protocol, so the three ports have to encode it the same
 * way or a gap in one is a duplicate in another. These are the bytes Go emits.
 */
test('a sequenced chat message is on the wire exactly as Go writes it', () => {
  const encoded = W.encodeChatMessage({
    sender: '10.0.0.1:3137', nick: 'alice', text: 'hello', ts: 1700000000,
    action: false, to: '', seq: 7, node: 'node-a',
  });
  assert.deepEqual(encoded, {
    sender: '10.0.0.1:3137', nick: 'alice', text: 'hello', ts: 1700000000, seq: 7, node: 'node-a',
  }, 'omitempty must drop action and to, and keep seq and node');

  // A peer older than the field sends neither, and must decode as unsequenced
  // rather than failing — that is what keeps a rolling upgrade talking.
  const legacy = W.decodeChatMessage({ sender: '10.0.0.9:3137', text: 'hi', ts: 1 });
  assert.equal(legacy.seq, 0);
  assert.equal(legacy.node, '');

  // And an unsequenced message is omitted from the encoding entirely, so a
  // node that never numbers a line does not start claiming seq 0 on the wire.
  const unsequenced = W.encodeChatMessage({ sender: 'a', text: 'hi', ts: 1 });
  assert.ok(!('seq' in unsequenced), 'seq 0 must be omitted');
  assert.ok(!('node' in unsequenced), 'an empty node id must be omitted');
});

test('a chat backlog round-trips, including what the author cannot supply', () => {
  const body = W.encodeChatBacklog({
    from: '10.0.0.1:3137',
    messages: [{ sender: '10.0.0.1:3137', nick: 'a', text: 'x', ts: 5, seq: 2, node: 'n' }],
    unavailable: [3, 4],
  });
  const back = W.decodeChatBacklog(JSON.parse(JSON.stringify(body)));
  assert.equal(back.from, '10.0.0.1:3137');
  assert.equal(back.messages.length, 1);
  assert.equal(back.messages[0].seq, 2);
  assert.deepEqual(back.unavailable, [3, 4]);

  // Go marshals an empty slice as null for a field without omitempty; an empty
  // backlog has to decode rather than throw, or a "nothing to send" answer
  // would count as malformed and the gap would never close.
  const empty = W.decodeChatBacklog({ from: 'a', messages: null, unavailable: null });
  assert.deepEqual(empty.messages, []);
  assert.deepEqual(empty.unavailable, []);
});

/**
 * The value hash is what lets a consistency check tell apart two replicas that
 * agree on the version but hold different data. A codec that drops it turns
 * that divergence back into apparent agreement — which is what this port did
 * until a cluster test caught the key going unnamed while the bucket digests
 * disagreed.
 *
 * It must also stay *off* the anti-entropy digests, which share this shape and
 * never set one: 64 characters per entry there would shrink what fits in a
 * datagram for no gain.
 */
test('a key version carries its value hash, and omits it when empty', () => {
  const hash = 'a'.repeat(64);
  const encoded = W.encodeKeyVersion({
    key: 'k', version: { counter: 3, node: 'node-a' }, deleted: false, vhash: hash,
  });
  assert.deepEqual(encoded, {
    key: 'k', version: { counter: 3, node: 'node-a' }, vhash: hash,
  }, 'omitempty must drop deleted and keep vhash');

  // A digest entry sets no hash, and must not start sending an empty one.
  const digestEntry = W.encodeKeyVersion({ key: 'k', version: { counter: 3, node: 'node-a' } });
  assert.ok(!('vhash' in digestEntry), 'an empty value hash must be omitted');

  // A peer older than the field sends none, which has to decode as "cannot
  // compare" rather than failing — that is what keeps a rolling upgrade from
  // reporting every peer as divergent.
  const legacy = W.decodeKeyVersion({ key: 'k', version: { counter: 3, node: 'node-a' } });
  assert.equal(legacy.vhash, '');
  assert.equal(W.decodeKeyVersion({ key: 'k', version: { counter: 3, node: 'n' }, vhash: hash }).vhash, hash);
});
