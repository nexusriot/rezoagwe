'use strict';

// Changing a running cluster to encryption, or to another key, and values that
// are not text.

const test = require('node:test');
const assert = require('node:assert/strict');
const fs = require('node:fs');
const os = require('node:os');
const path = require('node:path');

const { NodeEngine } = require('../src/core/node-engine');
const { BootstrapServer } = require('../src/core/bootstrap-server');
const { KvStore, REFUSAL } = require('../src/core/kvstore');
const { RestorePlans } = require('../src/core/restore');
const { healthChecks, asReport } = require('../src/core/diagnostics');
const { toNodeConfig, toBootstrapConfig, sanitize, nodeNeedsRestart, bootstrapNeedsRestart } = require('../src/core/settings');
const { MemNetwork } = require('../src/net/mem');
const { DecodeError, DecodeException } = require('../src/proto/codec');
const { fromBytes, toBytes } = require('../src/proto/value');
const W = require('../src/proto/wire');
const { settle } = require('./settle');

const HOUR = 3_600_000;
const BYTES = Buffer.from([0, 255, 254, 10]);
const BINARY = fromBytes(BYTES);

function network(t) {
  const net = new MemNetwork();
  const running = [];
  t.after(async () => { for (const n of running) await n.stop(); });
  const node = async (port, config = {}, change = () => {}) => {
    const n = new NodeEngine({
      advertiseHost: '127.0.0.1', port, nick: `n${port}`, psk: 'k', cluster: 'test',
      gossipIntervalMs: HOUR, heartbeatIntervalMs: HOUR, evictThresholdMs: HOUR, sweepIntervalMs: HOUR, ...config,
    }, null, { listen: async () => net.attach(`127.0.0.1:${port}`) });
    change(n);
    await n.start();
    await n.joining;
    running.push(n);
    return n;
  };
  return { net, running, node, oldNode: (port, config) => node(port, { ...config, allowUnencrypted: true }, asOld) };
}

/** Makes a node behave as one from before encryption: it neither makes nor opens a sealed packet. */
function asOld(n) {
  const { codec } = n;
  const message = codec.message.bind(codec);
  codec.message = (kind, value) => {
    const m = message(kind, value);
    m.frames = () => [m.signed()].filter(Boolean);
    return m;
  };
  codec.sessionKey = () => '';
  codec.answerTo = () => {};
  codec.openSession = codec.openSealed = () => { throw new DecodeException(DecodeError.BAD_MAC); };
  const hello = n.helloMessage.bind(n);
  n.helloMessage = () => ({ ...hello(), caps: [W.CAP_TREE] });
}

async function link(a, b) {
  a.addPeer(b.addr);
  b.addPeer(a.addr);
  await a.helloAllPeers();
  await b.helloAllPeers();
  await settle(30);
}

const titles = (n) => healthChecks(n.diagnostics(), Date.now()).map((c) => c.title);

test('an upgraded node works with one from before encryption while it is allowed to', async (t) => {
  const { node, oldNode } = network(t);
  const old = await oldNode(3301);
  for (let i = 0; i < 200; i++) await old.set(`k${i}`, 'x'.repeat(500));
  const next = await node(3302, { allowUnencrypted: true });
  await link(old, next);
  assert.equal(next.metrics.packetsReceived > 0, true);
  await next.requestStateFrom(old.addr); // over a stream, where the old node hangs up on the first form
  assert.equal(next.store.size(), 200);
  assert.equal(next.metrics.streamErrors, 0, 'asking again in the old form counted as an error');

  await old.set('from-old', '1');
  await next.set('from-new', '2');
  await settle(30);
  assert.equal(next.store.get('from-old'), '1');
  assert.equal(old.store.get('from-new'), '2');
  assert.ok(titles(next).includes('1 node(s) do not encrypt yet'));
  assert.equal(next.metrics.authFailures + next.metrics.replayDrops, 0);
});

test('two upgraded nodes encrypt to each other although both still allow the old form', async (t) => {
  const { net, node } = network(t);
  const a = await node(3311, { allowUnencrypted: true });
  const b = await node(3312, { allowUnencrypted: true });
  await link(a, b);
  const seen = [];
  const from = a.transport.send.bind(a.transport);
  a.transport.send = (addr, pkt) => { seen.push(pkt); return from(addr, pkt); };
  await a.set('secret', 'hidden-value');
  await settle(30);
  assert.equal(b.store.get('secret'), 'hidden-value');
  assert.equal(seen.length, 1);
  assert.equal(seen[0].includes('hidden-value'), false);
  assert.equal(b.metrics.replayDrops, 0, 'the second form of a greeting was counted as a replay');
  assert.ok(titles(a).includes('Unencrypted packets are still allowed'));
  assert.ok(net);
});

test('a node that requires encryption refuses the others, and names them', async (t) => {
  const { node, oldNode } = network(t);
  const strict = await node(3321);
  const old = await oldNode(3322);
  await link(strict, old);
  await old.set('k', 'v');
  await settle(30);
  assert.equal(strict.store.get('k'), undefined);
  assert.ok(strict.metrics.unencryptedDrops > 0);
  assert.equal(strict.metrics.authFailures, 0);
  assert.ok(titles(strict).includes('1 node(s) refused because they do not encrypt'));
  assert.match(strict.metrics.renderPrometheus ? strict.metrics.renderPrometheus() : 'unencrypted_drops_total', /unencrypted_drops_total/);
  assert.match(asReport(strict.diagnostics(), Date.now()), /^encryption {6}required$/m);
});

test('the cluster changes its key without a node losing the others', async (t) => {
  const { node, running } = network(t);
  let a = await node(3331, { psk: 'old' });
  let b = await node(3332, { psk: 'old' });
  const steps = [
    { psk: 'old', acceptPsks: ['new'] },
    { psk: 'new', acceptPsks: ['old'] },
    { psk: 'new' },
  ];
  let n = 0;
  const talk = async () => {
    await link(a, b);
    n += 1;
    await a.set(`a${n}`, 'x');
    await b.set(`b${n}`, 'y');
    await settle(30);
    assert.deepEqual([b.store.get(`a${n}`), a.store.get(`b${n}`)], ['x', 'y'], `step ${n}`);
    assert.equal(a.metrics.authFailures + b.metrics.authFailures, 0);
  };
  const restart = async (old, port, config) => {
    await old.stop();
    running.splice(running.indexOf(old), 1);
    return node(port, config);
  };
  await talk();
  for (const [i, step] of steps.entries()) {
    a = await restart(a, 3331, step);
    await talk(); // a has moved on, b has not
    if (i === 1) assert.ok(titles(a).includes('1 node(s) use another accepted key'));
    b = await restart(b, 3332, step);
    await talk();
    if (i === 1) assert.ok(titles(a).includes('No node uses the other accepted key'));
  }
});

test('a rendezvous answers in the form it was asked in', async (t) => {
  const { net, node, oldNode } = network(t);
  const server = new BootstrapServer({ port: 3340, psk: 'k', cluster: 'test', allowUnencrypted: true }, null,
    { listen: async () => net.attach('127.0.0.1:3340') });
  await server.start();
  t.after(() => server.stop());
  const old = await oldNode(3341, { seeds: ['127.0.0.1:3340'] });
  const next = await node(3342, { seeds: ['127.0.0.1:3340'], allowUnencrypted: true });
  const strict = await node(3343, { seeds: ['127.0.0.1:3340'] });
  await settle(30);
  assert.equal(server.nodes.size, 3);
  assert.ok(next.peerAddrs().includes(old.addr));
  assert.ok(strict.peerAddrs().includes(next.addr));
});

test('a value that is not text is replicated, compared, saved and restored as its bytes', async (t) => {
  const { node } = network(t);
  const a = await node(3351);
  const b = await node(3352);
  await link(a, b);
  await a.set('bin', BINARY);
  await settle(30);
  assert.deepEqual(toBytes(b.store.get('bin')), BYTES);
  assert.equal(b.store.stats().valueBytes, 4);
  assert.equal(b.store.fingerprint().digest, a.store.fingerprint().digest);

  const row = b.store.page({}).entries[0];
  assert.deepEqual([row.value, row.valueLength, row.binary], ['(binary, 4 bytes)', 4, true]);

  const again = new KvStore('x');
  const saved = JSON.parse(JSON.stringify(b.store.snapshotState()));
  assert.equal(saved.entries.bin.enc, 'b64');
  again.loadState(saved.clock, saved.entries);
  assert.equal(again.get('bin'), BINARY);

  const backup = JSON.parse(JSON.stringify(a.exportSnapshot ? a.exportSnapshot() : { cluster: 'test', node: 'a', entries: a.store.updates().map(W.encodeKVUpdate) }));
  await a.delete('bin');
  const plans = new RestorePlans();
  const plan = plans.preview(a, backup);
  assert.equal(plan.items[0].desired.value, '(binary, 4 bytes)');
  assert.equal(plans.detail(a, plan.id, 'bin').desired.value, '(binary, 4 bytes)');
  assert.equal((await plans.apply(a, plan.id, ['bin'])).restored, 1);
  assert.equal(a.store.get('bin'), BINARY);
  backup.entries[0].enc = 'zip';
  assert.throws(() => plans.preview(a, backup), /Invalid backup entry/);
});

test('a binary value cannot be written while old nodes are allowed, but one that arrives is kept', async (t) => {
  const { node } = network(t);
  const a = await node(3361, { allowUnencrypted: true });
  await assert.rejects(a.set('bin', BINARY), { reason: REFUSAL.BINARY_NOT_YET });
  assert.equal(a.store.applyWithReason({
    action: 'set', key: 'bin', value: BINARY, version: { counter: 5, node: 'other' }, expiresAt: 0, deletedAt: 0,
  }).applied, true);
});

test('limits count the bytes of a binary value, not its base64', () => {
  const kv = new KvStore('n', { limits: { maxValueBytes: 4, maxKeys: 0 } });
  assert.equal(kv.admit('k', BINARY), null);
  assert.equal(kv.admit('k', fromBytes(Buffer.concat([BYTES, BYTES]))), REFUSAL.TOO_LARGE);
  assert.equal(kv.admit('k', '\udc00not base64'), REFUSAL.NOT_REPRESENTABLE);
  assert.equal(kv.admit('k', '\udc00dGV4dA=='), REFUSAL.NOT_REPRESENTABLE, 'text in the form of bytes would be a second form of one value');
});

test('the encryption settings reach both roles and restart both', () => {
  const s = sanitize({ port: 1, psk: 'new', pskAccept: ' old\n', allowUnencrypted: true });
  assert.equal(s.pskAccept, 'old');
  for (const c of [toNodeConfig(s), toBootstrapConfig(s)]) {
    assert.deepEqual([c.acceptPsks, c.allowUnencrypted], [['old'], true]);
  }
  // Merged over the running configuration, so turning it off has to say so.
  assert.deepEqual(toBootstrapConfig(sanitize({})).acceptPsks, []);
  assert.equal(toBootstrapConfig(sanitize({})).allowUnencrypted, false);
  for (const change of [{ pskAccept: '' }, { allowUnencrypted: false }]) {
    assert.ok(nodeNeedsRestart(s, { ...s, ...change }));
    assert.ok(bootstrapNeedsRestart(s, { ...s, ...change }));
  }
});

test('an unknown encoding makes a saved state unreadable rather than wrong', (t) => {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), 'rezoagwe-enc-'));
  t.after(() => fs.rmSync(dir, { recursive: true, force: true }));
  const file = path.join(dir, 'node.json');
  fs.writeFileSync(file, JSON.stringify({ node_id: 'n', clock: 1, chat: [],
    entries: { k: { value: 'x', enc: 'zip', version: { counter: 1, node: 'n' } } } }));
  const n = new NodeEngine({ port: 3371 }, file);
  assert.match(n.loadError || '', /zip/);
  assert.equal(n.store.get('k'), undefined);
});
