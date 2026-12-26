'use strict';

const test = require('node:test');
const assert = require('node:assert/strict');
const net = require('node:net');

const { NodeEngine } = require('../src/core/node-engine');
const { RepairQueues, MAX_QUEUED } = require('../src/core/repairqueue');
const { healthChecks, asReport } = require('../src/core/diagnostics');
const { Runtime } = require('../src/core/runtime');
const { MemNetwork } = require('../src/net/mem');
const { settle } = require('./settle');

const HOUR = 3_600_000;
const LARGE = 'x'.repeat(200_000);

async function until(what, check, ms = 5000) {
  for (const end = Date.now() + ms; !check();) {
    if (Date.now() > end) assert.fail(`timed out waiting for ${what}`);
    await settle(5);
  }
}

function config(port, extra = {}) {
  return {
    advertiseHost: '127.0.0.1', port, nick: `n${port}`, psk: 'k', cluster: 'repairs',
    gossipIntervalMs: HOUR, heartbeatIntervalMs: HOUR, evictThresholdMs: HOUR, sweepIntervalMs: HOUR, ...extra,
  };
}

/** Two nodes in memory; what the first sends can be intercepted. */
async function pair(t, extra) {
  const network = new MemNetwork();
  const nodes = [];
  for (const port of [3101, 3102]) {
    const e = new NodeEngine(config(port, port === 3101 ? extra : {}), null, { listen: async () => network.attach(`127.0.0.1:${port}`) });
    await e.start();
    nodes.push(e);
  }
  t.after(async () => { for (const n of nodes) await n.stop(); });
  nodes[0].addPeer(nodes[1].addr);
  return nodes;
}

test('a peer that stops reading does not hold up the others', async (t) => {
  const sockets = [];
  const silent = net.createServer((s) => { s.pause(); s.on('error', () => {}); sockets.push(s); });
  const servers = [silent, net.createServer((s) => { s.pause(); s.on('error', () => {}); sockets.push(s); }),
    net.createServer((s) => { s.pause(); s.on('error', () => {}); sockets.push(s); })];
  for (const s of servers) await new Promise((r) => { s.listen(0, '127.0.0.1', r); });
  const a = new NodeEngine(config(0));
  const b = new NodeEngine(config(0));
  await a.start();
  await b.start();
  t.after(async () => {
    await a.stop();
    await b.stop();
    for (const s of sockets) s.destroy();
    for (const s of servers) s.close();
  });
  a.store.write('huge', 'x'.repeat(16 << 20)); // more than the socket buffers take
  a.store.write('large', LARGE);
  a.store.write('small', 'v');
  const slow = servers.map((s) => `127.0.0.1:${s.address().port}`);
  for (const addr of slow) {
    a.addPeer(addr);
    a.repairs.add(addr, ['huge']);
  }
  await until('the stalled transfers', () => [...a.repairs.peers.values()].filter((q) => q.conn).length === 3);
  const addr = `127.0.0.1:${b.transport.port}`;
  a.addPeer(addr);
  a.repairs.add(addr, ['large', 'small']);
  await until('the healthy peer', () => b.store.get('large') === LARGE && b.store.get('small') === 'v', 3000);

  const errors = a.metrics.streamErrors;
  const q = a.repairs.peers.get(slow[0]);
  const { conn } = q;
  a.removePeer(slow[0]);
  await until('the departed peer to be cut off', () => conn.destroyed && !a.repairs.peers.has(slow[0]), 1000);
  await until('the failure to be noticed', () => a.metrics.streamErrors > errors, 1000);
  assert.equal(q.bytes, 0, 'a transfer that was cut off counts as sent');
});

test('a peer without streams still gets what fits a datagram', async (t) => {
  const [a, b] = await pair(t);
  let dials = 0;
  a.transport.dial = () => { dials++; return Promise.reject(new Error('refused')); };
  const keys = [];
  for (let i = 0; i < 6; i++) {
    a.store.write(`k${i}`, LARGE);
    a.store.write(`s${i}`, 'v');
    keys.push(`k${i}`, `s${i}`);
  }
  a.store.increment('hits', 3);
  a.repairs.add(b.addr, [...keys, 'hits']);
  await until('the small ones', () => b.store.get('s5') === 'v' && b.store.get('hits') === '3');
  await until('an empty queue', () => a.repairs.queued === 0);
  assert.equal(a.repairs.stats()[0].failed, 6);
  assert.equal(dials, 1, 'each attempt can cost the whole timeout');
});

test('a key waits once, and a queue has a limit', async (t) => {
  const [a, b] = await pair(t);
  a.repairs.add(b.addr, ['one', 'one']);
  a.repairs.add(b.addr, ['one']);
  assert.equal(a.repairs.queued, 1);
  a.repairs.add(b.addr, Array.from({ length: 2 * MAX_QUEUED }, (_, i) => `k${i}`));
  const [r] = a.repairs.stats();
  assert.deepEqual([r.queued, r.deferred, a.metrics.aeDeferred], [MAX_QUEUED, MAX_QUEUED + 1, MAX_QUEUED + 1]);
  a.repairs.add('127.0.0.1:9', ['none']);
  await until('the queue of an address that is no peer to go', () => a.repairs.peers.size === 1);
  await a.stop();
  assert.equal(a.repairs.peers.size, 0);
});

test('the rate is kept, and shared by bytes', () => {
  const rate = 100_000;
  const r = new RepairQueues({}, rate);
  let now = r.filled;
  const small = { addr: 's', share: 0, size: 5_000, sent: 0 };
  const big = { addr: 'b', share: 0, size: 200_000, sent: 0 };
  r.peers.set('s', small).set('b', big);
  const run = (ms, ...active) => {
    for (const end = now + ms; now < end; now++) {
      for (const q of active.reverse()) if (r.grant(q, q.size, now) === 0) q.sent += q.size;
    }
  };
  run(100_000, small, big);
  const total = small.sent + big.sent;
  assert.ok(total > 95 * rate && total < 105 * rate, `${total} bytes in 100 s`);
  assert.ok(Math.abs(big.sent / small.sent - 1) < 0.1, `${big.sent} against ${small.sent}`);
});

test('a limit slows repairs, can be lifted while they wait, and nothing else is slowed', async (t) => {
  const [a, b] = await pair(t, { repairRate: 1000 });
  for (let i = 0; i < 20; i++) a.store.write(`k${i}`, 'x'.repeat(40_000));
  a.repairs.add(b.addr, Array.from({ length: 20 }, (_, i) => `k${i}`));
  await until('the first frame', () => b.store.size() === 1);
  await a.set('now', 'v');
  await until('a write made meanwhile', () => b.store.get('now') === 'v', 1000);
  assert.equal(b.store.size(), 2);
  a.setRepairRate(0);
  await until('the rest', () => b.store.size() === 21, 2000);
});

test('queues that back up are reported, with the limit when there is one', async (t) => {
  const [a] = await pair(t);
  const slow = { addr: '10.0.0.9:3137', queued: 12, oldestSec: 61, bytes: 9, bytesPerSec: 700, deferred: 0, failed: 0 };
  const warned = (repairs, repairRate = 0) => healthChecks({ ...a.diagnostics(), repairs, repairRate }, Date.now())
    .filter((c) => c.title.includes('backing up')).map((c) => c.title + c.detail).join('');
  assert.equal(warned([{ ...slow, oldestSec: 59 }]), '');
  assert.match(warned([slow]), /10\.0\.0\.9:3137.*Other peers are not held up/);
  assert.match(warned([slow], 5000), /limited to 5000 bytes a second/);
  assert.match(asReport({ ...a.diagnostics(), repairs: [slow] }, Date.now()), /10\.0\.0\.9:3137: 12 queued/);
});

test('the limit in Settings reaches the running node', async (t) => {
  const dir = require('node:fs').mkdtempSync(require('node:path').join(require('node:os').tmpdir(), 'rezo-rate-'));
  const rt = new Runtime(dir);
  t.after(() => require('node:fs').rmSync(dir, { recursive: true, force: true }));
  const { engine } = rt;
  await rt.applySettings({ ...rt.settings, repairRate: 5000 });
  assert.equal(rt.engine, engine, 'the node was replaced');
  assert.equal(engine.repairs.rate, 5000);
  await rt.applySettings({ ...rt.settings, repairRate: -1 });
  assert.equal(rt.settings.repairRate, 5000);
  assert.equal(new Runtime(dir).engine.repairs.rate, 5000);
});
