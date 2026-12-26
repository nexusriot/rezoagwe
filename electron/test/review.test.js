'use strict';

// Regressions found reviewing the three ports side by side.

const test = require('node:test');
const assert = require('node:assert/strict');
const fs = require('node:fs');
const net = require('node:net');
const os = require('node:os');
const path = require('node:path');

const { NodeEngine } = require('../src/core/node-engine');
const { BootstrapServer } = require('../src/core/bootstrap-server');
const { KvStore } = require('../src/core/kvstore');
const { Persister } = require('../src/core/persistence');
const { importMessage } = require('../src/core/settings');
const { MemNetwork } = require('../src/net/mem');
const { readFrame, writeFrame } = require('../src/net/framing');
const { Codec } = require('../src/proto/codec');
const W = require('../src/proto/wire');

function limited(limits) {
  const e = new NodeEngine({}, null);
  e.store.setLimits(limits);
  return e;
}

const lastLine = (e) => e.chat().at(-1).text;

test('a stale update over the limit is stale, not refused', () => {
  const kv = new KvStore('a', {});
  kv.write('k', 'small');
  kv.write('k', 'newer');
  kv.setLimits({ maxValueBytes: 8 });
  const u = { action: 'set', key: 'k', value: 'far too large', version: W.version(1, '0') };
  assert.deepEqual(kv.applyWithReason(u), { applied: false, refusal: null });
  assert.notEqual(kv.applyWithReason({ ...u, version: W.version(9, '0') }).refusal, null);
});

test('a refused slash command says so instead of claiming success', async () => {
  const e = limited({ maxValueBytes: 4 });
  for (const line of ['/set k too-large', '/setttl k 60 too-large']) {
    await e.submit(line);
    assert.match(lastLine(e), /was not set/, line);
  }
  await e.submit('/del \ud800');
  assert.match(lastLine(e), /was not deleted/);
  await e.submit('/set k ok');
  assert.equal(lastLine(e), 'set k');
});

test('an import carries on past a refused entry and counts it', async () => {
  const file = JSON.stringify({
    entries: [
      { action: 'set', key: 'big', value: 'too-large', version: { counter: 1, node: 'x' } },
      { action: 'set', key: 'ok', value: 'fine', version: { counter: 2, node: 'x' } },
    ],
  });
  for (const seed of [false, true]) {
    const e = limited({ maxValueBytes: 4 });
    const r = await e.importEntries(file, seed);
    assert.equal(r.applied, 1, `seed=${seed}`);
    assert.equal(r.refused, 1, `seed=${seed}`);
    assert.match(r.refusal, /^big: /);
    assert.equal(e.store.get('ok'), 'fine');
    assert.match(importMessage(r.applied, 'c', 'c', r), /^Imported 1 entry, refused 1 \(big: /);
  }
});

test('a peer learned from its own message has its nickname at once', async () => {
  const e = new NodeEngine({}, null);
  e.handleHello(W.decodeHello({ from: '10.0.0.2:3137', nick: 'bob' }));
  await e.handleGossip(W.decodePeerGossip({ from: '10.0.0.3:3137', nick: 'eve', peers: [] }));
  await e.handleChat(W.decodeChatMessage({ sender: '10.0.0.4:3137', nick: 'dan', text: 'hi', ts: 1 }));
  assert.deepEqual(e.peerList().map((p) => p.nick), ['bob', 'eve', 'dan']);
});

// A snapshot of the whole store per merged entry made a state sync quadratic,
// all of it synchronous on the process that draws the window.
test('merging many entries does not snapshot the store once per entry', async (t) => {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), 'rezoagwe-review-'));
  t.after(() => fs.rmSync(dir, { recursive: true, force: true }));
  const file = path.join(dir, 'node.json');
  const e = new NodeEngine({}, file);
  let snapshots = 0;
  const real = e.store.snapshotState.bind(e.store);
  e.store.snapshotState = () => { snapshots++; return real(); };
  const kv = Array.from({ length: 500 }, (_, i) => ({
    action: 'set', key: `k${i}`, value: 'v', version: W.version(i + 1, 'x'),
  }));
  e.mergeState({ kv, typed: [], chat: [] });
  await e.persister.flush();
  assert.ok(snapshots <= 3, `${snapshots} snapshots for one merge`);
  assert.equal(Object.keys(new Persister(file).load().entries).length, 500, 'the last entry has to reach disk');
});

test('a transport error is a bootstrap warning, not an uncaught exception', async (t) => {
  const network = new MemNetwork();
  const transport = network.attach('127.0.0.1:9990');
  const server = new BootstrapServer({ port: 9990 }, null, { listen: async () => transport });
  await server.start();
  t.after(() => server.stop());
  const warnings = [];
  server.on('warning', (w) => warnings.push(w));
  transport.emit('error', { what: 'stream listener', error: new Error('EMFILE') });
  assert.deepEqual(warnings, ['stream listener: EMFILE']);
});

test('a roster too big for one flush still arrives whole at a slow reader', async (t) => {
  const server = new BootstrapServer({ psk: 'k', cluster: 'c' }, null);
  for (let i = 0; i < 120_000; i++) server.nodes.set(`n${i}`, { addr: `node-${i}.example.internal:3137`, nick: `nick-${i}`, lastSeen: 1 });
  const listener = net.createServer((conn) => { server.serveStream(conn); });
  await new Promise((r) => listener.listen(0, '127.0.0.1', r));
  t.after(() => listener.close());

  const conn = net.connect(listener.address().port, '127.0.0.1');
  t.after(() => conn.destroy());
  await new Promise((r) => conn.once('connect', r));
  const codec = new Codec('k', 'c');
  writeFrame(conn, codec.encode(W.Kind.BOOTSTRAP_DISCOVER, W.encodeBootstrapDiscover({ from: '' })));
  await new Promise((r) => setTimeout(r, 1000)); // not reading yet
  const frame = codec.decodeJSON(await readFrame(conn));
  assert.equal(W.decodeBootstrapRoster(frame.body).peers.length, 120_000);
});
