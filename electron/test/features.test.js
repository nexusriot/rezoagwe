'use strict';

const test = require('node:test');
const assert = require('node:assert/strict');
const fs = require('node:fs');
const os = require('node:os');
const path = require('node:path');

const S = require('../renderer/shared');
const W = require('../src/proto/wire');
const T = require('../src/proto/typed');
const { KvStore, REFUSAL } = require('../src/core/kvstore');
const { NodeEngine } = require('../src/core/node-engine');
const { Persister } = require('../src/core/persistence');
const { Runtime } = require('../src/core/runtime');
const { TrayMode, iconPixels, ICON_SIZE } = require('../src/tray');
const { MemNetwork } = require('../src/net/mem');
const { settle: turns } = require('./settle');

const HOUR = 3_600_000;

function cluster(t) {
  const net = new MemNetwork();
  const nodes = [];
  t.after(async () => { for (const n of nodes) await n.stop(); });
  return async (config = {}) => {
    const port = 3100 + nodes.length;
    const addr = `127.0.0.1:${port}`;
    const e = new NodeEngine({
      advertiseHost: '127.0.0.1', port, nick: `n${port}`, psk: 'k', cluster: 'test',
      gossipIntervalMs: HOUR, heartbeatIntervalMs: HOUR, evictThresholdMs: HOUR, sweepIntervalMs: HOUR, ...config,
    }, null, { listen: async () => net.attach(addr) });
    await e.start();
    await e.joining;
    nodes.push(e);
    return e;
  };
}

const settle = (ms = 40) => turns(ms);

async function until(what, check) {
  for (let i = 0; i < 150; i++) {
    if (check()) return;
    await settle(20);
  }
  assert.fail(`timed out waiting for ${what}`);
}

async function link(a, b) {
  a.addPeer(b.addr);
  b.addPeer(a.addr);
  await a.helloAllPeers();
  await b.helloAllPeers();
  // The greeting is what announces the tree: a round sent before it is read
  // takes the older exchange, which leaves counters and sets out.
  await until('the greetings', () => a.peerTrees.has(b.addr) && b.peerTrees.has(a.addr));
}

const root = (e) => e.store.treeNode('').hash;
const sameRoot = (a, b) => root(a) === root(b);
const temp = (t) => {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), 'rezoagwe-features-'));
  t.after(() => fs.rmSync(dir, { recursive: true, force: true }));
  return dir;
};

// ---- typed values ------------------------------------------------------------

test('counters and sets changed on several replicas converge whatever the delivery order', () => {
  // A fixed generator: a failure has to be reproducible.
  let seed = 7;
  const rnd = (n) => { seed = (seed * 1103515245 + 12345) % 2147483648; return seed % n; };
  for (let round = 0; round < 60; round++) {
    const stores = ['a', 'b', 'c'].map((id) => new KvStore(id, { nowSec: () => 1000 }));
    const log = [];
    for (let step = 0; step < 25; step++) {
      const kv = stores[rnd(3)];
      const op = rnd(6);
      const key = ['x', 'y'][rnd(2)];
      if (op === 0) log.push(kv.remove(key));
      else if (op === 1) log.push(kv.write(key, `v${rnd(3)}`));
      else if (op === 2) log.push(kv.increment(key, rnd(9) - 4).update);
      else if (op === 3) log.push(kv.removeElement(key, `e${rnd(3)}`).update);
      else log.push(kv.addElement(key, `e${rnd(3)}`).update);
      const u = log[rnd(log.length)];
      if (u) stores[rnd(3)].apply(u);
    }
    const all = log.filter(Boolean);
    for (const kv of stores) {
      for (const u of [...all, ...all].sort(() => rnd(3) - 1)) kv.apply(u);
    }
    const want = stores[0].updates().map((u) => ({ ...u, deletedAt: 0 }));
    for (const kv of stores.slice(1)) {
      assert.deepEqual(kv.updates().map((u) => ({ ...u, deletedAt: 0 })), want, `round ${round}`);
      assert.equal(kv.treeNode('').hash, stores[0].treeNode('').hash, `round ${round}`);
    }
  }
});

test('increments made on two nodes at once both count', async (t) => {
  const make = cluster(t);
  const a = await make();
  const b = await make();
  await link(a, b);
  a.store.increment('hits', 2);
  b.store.increment('hits', 5);
  await a.antiEntropyRound(b.addr);
  await until('the counters to merge', () => sameRoot(a, b));
  assert.equal(a.store.get('hits'), '7');
  assert.equal(b.store.get('hits'), '7');
});

test('a plain write over a counter is refused, and a delete makes way for one', async (t) => {
  const a = await cluster(t)();
  await a.increment('k', 1);
  await assert.rejects(a.set('k', 'v'), (e) => e.reason === REFUSAL.WRONG_TYPE);
  await assert.rejects(a.addElement('k', 'x'), (e) => e.reason === REFUSAL.WRONG_TYPE);
  assert.equal(a.store.get('k'), '1');
  await a.delete('k');
  await a.set('k', 'v');
  assert.equal(a.store.get('k'), 'v');
});

test('the chat commands for counters and sets answer as the Go node does', async (t) => {
  const a = await cluster(t)();
  for (const line of ['/incr hits', '/incr hits -3', '/incr hits x', '/sadd tags one two', '/srem tags one two',
    '/srem none x', '/incr tags']) await a.submit(line);
  assert.deepEqual(a.chat().map((e) => e.text).slice(-7), [
    'hits = 1', 'hits = -2', 'usage: /incr <key> [amount]', 'tags = ["one two"]', 'tags = []',
    'none is not set', 'tags was not changed: it holds a value of another type; delete it first',
  ]);
});

test('export, seed and restore keep a typed value typed', async (t) => {
  const make = cluster(t);
  const a = await make();
  await a.increment('hits', 2);
  const dump = a.export();
  await a.increment('hits', 5);
  assert.equal(await a.import(dump, true), 1);
  assert.equal(a.store.get('hits'), '2', 'seeding means the file wins');
  await a.increment('hits', 1);
  assert.equal(a.store.get('hits'), '3');

  const b = await make();
  assert.equal(await b.import(dump, false), 1);
  assert.equal(b.store.entry('hits').type, T.TYPE_COUNTER);
});

test('a state that is not in the canonical form is normalised, and a broken one is refused', () => {
  const kv = new KvStore('n');
  const u = (value, counter) => ({ action: 'set', key: 'c', type: 'counter', value, version: W.version(counter, 'x'), baseCounter: 0, baseNode: '' });
  assert.equal(kv.applyWithReason(u('[[ "b",1,0 ],["a",1,0]]', 1)).applied, true);
  assert.equal(kv.updates()[0].value, '[["a",1,0],["b",1,0]]');
  for (const broken of ['[["a",1.0,0]]', '[["a",-1,0]]', '{}', 'null', '[["\\ud800",1,0]]']) {
    assert.equal(kv.applyWithReason(u(broken, 9)).refusal, REFUSAL.BAD_TYPED_STATE, broken);
  }
  assert.equal(kv.clock, 1, 'a refused update moved the clock');
});

// ---- the tree ------------------------------------------------------------------

test('one tree round repairs a few differences in a large store', async (t) => {
  const make = cluster(t);
  const a = await make();
  const b = await make();
  await link(a, b);
  for (let i = 0; i < 3000; i++) b.store.apply(a.store.write(`k${i}`, 'v'));
  a.store.write('k7', 'newer here');
  b.store.write('k2999', 'newer there');
  a.store.remove('k1234');
  b.store.write('only there', 'x');
  await a.antiEntropyRound(b.addr);
  await until('one round to converge the stores', () => sameRoot(a, b));
  const pushed = a.metrics.aePushed + b.metrics.aePushed;
  assert.ok(pushed <= 8, `${pushed} entries pushed for four differences`);
  assert.deepEqual(b.store.compareTree([a.store.treeNode('')], 512, 1024), { below: [], leaves: [] });
});

test('tree rounds fill an empty store', async (t) => {
  const make = cluster(t);
  const a = await make();
  const b = await make();
  await link(a, b);
  for (let i = 0; i < 1500; i++) b.store.write(`k${i}`, 'v');
  for (let i = 0; i < 60 && !sameRoot(a, b); i++) {
    await a.antiEntropyRound(b.addr);
    await settle(50);
  }
  assert.equal(a.store.size(), 1500);
  assert.ok(sameRoot(a, b));
});

test('the maintained tree is the tree a fresh build gives', () => {
  let now = 1000;
  const kv = new KvStore('n', { nowSec: () => now });
  kv.tree();
  for (let i = 0; i < 300; i++) kv.write(`k${i % 90}`, `v${i}`, { expiresAt: i % 7 === 0 ? 1500 : 0 });
  for (let i = 0; i < 90; i += 4) kv.remove(`k${i}`);
  kv.increment('c', 3);
  now = 5000;
  assert.ok(kv.sweepExpired() > 0);
  now = 9000;
  assert.ok(kv.gcTombstones(1000) > 0);
  const { clock, entries } = kv.snapshotState();
  const fresh = new KvStore('n');
  fresh.loadState(clock, entries);
  for (const prefix of ['', '0', 'a', '3f', 'c01']) assert.deepEqual(kv.treeNode(prefix), fresh.treeNode(prefix));
  assert.equal(kv.treeNode('zz'), null);
});

test('a peer that never announced the tree gets the digest, without typed keys', async (t) => {
  const make = cluster(t);
  const a = await make();
  const b = await make();
  a.addPeer(b.addr);
  b.addPeer(a.addr);
  a.store.write('plain', 'v');
  a.store.increment('hits', 1);
  assert.deepEqual(a.store.digest('', 10).entries.map((e) => e.key), ['plain']);
  assert.deepEqual(a.store.reconcile({ lo: '', hi: '', entries: [] }, 10, 10).push.map((u) => u.key), ['plain']);
  assert.deepEqual(a.stateResponse(0).kv.map((u) => u.key), ['plain']);
  assert.deepEqual(a.stateResponse(0).typed.map((u) => u.key), ['hits']);
  const kinds = [];
  const send = a.send.bind(a);
  a.send = (addr, kind, body) => { kinds.push(kind); return send(addr, kind, body); };
  await a.antiEntropyRound(b.addr);
  assert.deepEqual(kinds, [W.Kind.DIGEST]);
  await until('the plain key', () => b.store.get('plain') === 'v');
});

// ---- state sync ----------------------------------------------------------------

test('a joiner merges the stores of several peers, and one that is gone costs nothing', async (t) => {
  const make = cluster(t);
  const peers = [await make(), await make()];
  const joiner = await make();
  peers.forEach((p, i) => p.store.write(`from${i}`, 'v'));
  for (const p of peers) joiner.addPeer(p.addr);
  joiner.addPeer('127.0.0.1:3999');
  await joiner.requestStateFromPeers();
  await until('both stores', () => joiner.store.size() === 2);
});

test('a joiner is sent only what it lacks', async (t) => {
  const make = cluster(t);
  const a = await make();
  const b = await make();
  const joiner = await make();
  for (let i = 0; i < 3000; i++) b.store.apply(a.store.write(`k${i}`, 'v'));
  joiner.addPeer(a.addr);
  joiner.addPeer(b.addr);
  await joiner.requestStateFromPeers();
  await until('the store', () => sameRoot(a, joiner));
  assert.equal(joiner.metrics.kvRejectedStale, 0, 'entries arrived twice');

  // Rejoining with a few differences costs the entries around them.
  b.store.write('k7', 'newer');
  b.store.remove('k8');
  b.store.increment('hits', 2);
  await joiner.requestStateFrom(b.addr);
  await until('the differences', () => sameRoot(b, joiner));
  assert.ok(joiner.metrics.kvRejectedStale <= 20, `${joiner.metrics.kvRejectedStale} entries it already held`);

  for (const have of ['', 'not base64!', 'AAAA']) assert.equal(b.store.updates(have).length, 3001);
  assert.equal(b.store.updates(joiner.store.tree().summary()).length, 0);
});

// ---- counting after lost state ---------------------------------------------------

const share = (from, to) => { for (const u of from.store.updates()) to.apply(u); };

async function engineOn(file) {
  const e = new NodeEngine({ advertiseHost: '127.0.0.1', port: 3100, nick: 'n', psk: 'k', cluster: 'test' }, file, {
    listen: async () => new MemNetwork().attach('127.0.0.1:3100'),
  });
  await e.start();
  await e.joining;
  return e;
}

test('increments made after a crash or an old state file still count', async (t) => {
  const file = path.join(temp(t), 'node.json');
  const peer = new KvStore('peer');
  let e = await engineOn(file);
  e.store.increment('hits', 3);
  await e.stop();
  const backup = fs.readFileSync(file);

  // Crash: more was published than was saved, and nothing ran on the way out.
  e = await engineOn(file);
  await e.persister.flush();
  e.persister.blocked = true;
  e.store.increment('hits', 4);
  share(e, peer);
  await e.stop();
  e = await engineOn(file);
  e.store.increment('hits', 2);
  share(e, peer);
  assert.equal(peer.get('hits'), '9');

  // An older file put back over a clean shutdown.
  await e.stop();
  fs.writeFileSync(file, backup);
  e = await engineOn(file);
  e.store.increment('hits', 1);
  share(e, peer);
  assert.equal(peer.get('hits'), '10');
  await e.stop();
});

test('a clean restart keeps the writer id, and a running node leaves none behind', async (t) => {
  const file = path.join(temp(t), 'node.json');
  let e = await engineOn(file);
  e.store.addElement('tags', 'x');
  const { writer } = e.store;
  for (let i = 0; i < 2; i++) {
    await e.stop();
    assert.equal(fs.existsSync(`${file}.writer`), true);
    e = await engineOn(file);
    assert.equal(fs.existsSync(`${file}.writer`), false);
    assert.equal(e.store.writer, writer);
  }
  // Stopped and started again without a new process.
  await e.stop();
  await e.start();
  assert.equal(fs.existsSync(`${file}.writer`), false);
  await e.stop();
});

test('a write made after lost state is newer than what was lost', async (t) => {
  const file = path.join(temp(t), 'node.json');
  const peer = new KvStore('peer');
  let e = await engineOn(file);
  e.store.write('k', 'saved');
  await e.persister.flush();
  e.persister.blocked = true;
  e.store.write('k', 'lost');
  e.store.write('other', 'lost too');
  share(e, peer);
  await e.stop();

  // A restart that writes nothing must not make the next one look clean.
  e = await engineOn(file);
  await e.stop();
  assert.equal(fs.existsSync(`${file}.writer`), false);

  e = await engineOn(file);
  e.store.write('k', 'after');
  const { counter } = e.store.write('n', '1').version;
  share(e, peer);
  for (const u of peer.updates()) e.store.apply(u);
  for (const s of [e.store, peer]) assert.deepEqual([s.get('k'), s.get('other')], ['after', 'lost too']);
  await e.stop();

  e = await engineOn(file);
  assert.equal(e.store.write('n', '2').version.counter, counter + 1, 'a clean restart skips nothing');
  await e.stop();
});

test('a node shown a write it lost skips past the rest, once', () => {
  const store = new KvStore('n');
  const first = store.write('a', '1');
  const peer = new KvStore('peer');
  for (const u of [first, store.write('b', 'lost')]) peer.apply(u);
  const back = new KvStore('n');
  back.apply(first);
  peer.apply(back.write('b', 'new'));
  assert.equal(peer.get('b'), 'new');
  const before = back.clock;
  back.apply({ ...first, version: { ...first.version, counter: before + 10 } });
  assert.equal(back.write('b', 'newer').version.counter, before + 11);
});

test('chat numbers and versions are not reused after lost state', async (t) => {
  const file = path.join(temp(t), 'node.json');
  let e = await engineOn(file);
  await e.sendChat('one');
  await e.stop();
  e = await engineOn(file);
  await e.sendChat('two');
  assert.equal(e.chatSeq, 2, 'a clean restart goes on');
  await e.persister.flush();
  fs.copyFileSync(file, `${file}.old`);
  await e.sendChat('three');
  await e.stop();

  // Only chat tells the copy from the current state: the clock is the same.
  const seen = [];
  for (let i = 0; i < 2; i++) {
    fs.copyFileSync(`${file}.old`, file);
    await settle(3); // no process restarts within one millisecond
    e = await engineOn(file);
    assert.equal(e.chatSeq % 1024, 0);
    await e.sendChat('again');
    seen.push([e.chatSeq, e.store.write('k', 'v').version.counter]);
    await e.stop();
  }
  assert.ok(seen[0][0] > 3 && seen[1][0] > seen[0][0] && seen[1][1] > seen[0][1], `repeated itself: ${seen}`);
  e = await engineOn(file);
  assert.equal(e.chatSeq, seen[1][0], 'a clean restart skips nothing');
  await e.stop();
});

test('a node shown a chat line it lost starts a fresh run, once', () => {
  const e = new NodeEngine({ advertiseHost: '127.0.0.1', port: 3999, psk: 'k', cluster: 'test' }, null, {});
  e.checkChatSeq([{ node: 'peer', seq: 9 }, { node: e.nodeId, seq: 0 }]);
  assert.equal(e.chatSeq, 0);
  e.checkChatSeq([{ node: e.nodeId, seq: 4 }]);
  const start = e.chatSeq;
  assert.ok(start > 4 && start % 1024 === 0);
  e.checkChatSeq([{ node: e.nodeId, seq: start + 9 }]);
  assert.equal(e.chatSeq, start);
});

test('a writer that finds its own numbers elsewhere starts again', () => {
  const store = new KvStore('n');
  store.writer = 'w';
  store.increment('hits', 3);
  const old = store.snapshotState();
  store.increment('hits', 4);
  const back = new KvStore('n');
  back.loadState(old.clock, old.entries);
  back.writer = 'w';
  for (const u of store.updates()) back.apply(u);
  assert.notEqual(back.writer, 'w');
  back.increment('hits', 2);
  for (const u of back.updates()) store.apply(u);
  assert.equal(store.get('hits'), '9');
  const { writer } = back;
  for (const u of store.updates()) back.apply(u);
  assert.equal(back.writer, writer, 'its own state coming back is not a loss');
});

// ---- saving ----------------------------------------------------------------------

test('a failed save is retried without another write', async (t) => {
  const file = path.join(temp(t), 'node.json');
  const p = new Persister(file, { retryFirstMs: 5 });
  const write = p.writeAtomic.bind(p);
  let failures = 3;
  p.writeAtomic = async (s) => {
    if (failures-- > 0) throw new Error('disk full');
    return write(s);
  };
  p.save(1, () => ({ entries: { k: { value: 'kept', version: { counter: 1, node: 'n' } } } }));
  await until('the retry to land', () => !p.health.pending);
  assert.equal(p.health.error, '');
  assert.equal(JSON.parse(fs.readFileSync(file, 'utf8')).entries.k.value, 'kept');
});

// ---- limits ------------------------------------------------------------------------

test('storage limits are previewed, applied to the running node and survive a restart', async (t) => {
  const dir = temp(t);
  const runtime = new Runtime(dir);
  t.after(() => runtime.shutdown());
  const { engine } = runtime;
  engine.store.write('large', 'x'.repeat(100));
  engine.store.write('small', 'x');
  engine.addPeer('127.0.0.1:4000');
  engine.addPeer('127.0.0.1:4001');
  engine.peerLimits.set('127.0.0.1:4000', { max_value_bytes: 0, max_keys: 0 });

  const preview = runtime.previewLimits({ maxValueBytes: 50, maxKeys: 2 });
  assert.deepEqual(preview.oversized, [{ key: 'large', bytes: 100 }]);
  assert.equal(preview.liveKeys, 2);
  assert.deepEqual(preview.peers, [{ name: '127.0.0.1:4000', maxValueBytes: 0, maxKeys: 0 }]);
  assert.deepEqual(preview.unknown, ['127.0.0.1:4001']);
  assert.deepEqual(engine.store.limits, { maxValueBytes: 0, maxKeys: 0 }, 'a preview must change nothing');
  const text = S.describeLimits(preview);
  for (const part of ['large (100B)', 'Nothing is deleted', '127.0.0.1:4000 (value no limit', '127.0.0.1:4001']) {
    assert.ok(text.includes(part), `${part} not in: ${text}`);
  }
  assert.equal(S.describeLimits({ ...preview, oversized: [], oversizedCount: 0, maxKeys: 9, peers: [], unknown: [] }), '');

  await runtime.applySettings({ maxValueBytes: 50, maxKeys: 2 });
  assert.equal(runtime.engine, engine, 'changing a limit must not restart the node');
  assert.equal(engine.store.get('large').length, 100, 'applying a limit dropped data');
  await assert.rejects(engine.set('small', 'x'.repeat(51)), (e) => e.reason === REFUSAL.TOO_LARGE);
  await assert.rejects(engine.set('third', 'x'), (e) => e.reason === REFUSAL.TOO_MANY_KEYS);

  const warnings = [];
  runtime.on('warning', (w) => warnings.push(w));
  const kept = await runtime.applySettings({ maxValueBytes: -1, maxKeys: 1.5 });
  assert.equal(kept.maxValueBytes, 50);
  assert.equal(kept.maxKeys, 2);
  assert.equal(warnings.filter((w) => w.includes('must be a whole number')).length, 2);

  await engine.persister.flush();
  assert.deepEqual(new Runtime(dir).engine.store.limits, { maxValueBytes: 50, maxKeys: 2 });
});

// ---- tray ----------------------------------------------------------------------------

function fakeElectron() {
  const made = [];
  class Tray {
    constructor(image) { this.image = image; this.menus = []; this.handlers = {}; made.push(this); }

    on(event, fn) { this.handlers[event] = fn; }

    setToolTip(text) { this.tip = text; }

    setContextMenu(menu) { this.menus.push(menu); }

    destroy() { this.destroyed = true; }
  }
  return {
    made, Tray, Menu: { buildFromTemplate: (items) => items }, nativeImage: { createFromBitmap: (b, size) => ({ b, size }) },
  };
}

test('closing hides the window only in tray mode, and never while quitting', () => {
  const electron = fakeElectron();
  const calls = [];
  const actions = Object.fromEntries(['show', 'startNode', 'stopNode', 'quit'].map((n) => [n, () => calls.push(n)]));
  const mode = new TrayMode(electron, actions);
  assert.equal(mode.hidesOnClose(false), false);
  mode.setEnabled(true);
  mode.setEnabled(true);
  assert.equal(electron.made.length, 1);
  const [tray] = electron.made;
  assert.equal(mode.hidesOnClose(false), true);
  assert.equal(mode.hidesOnClose(true), false);

  mode.update({ running: true, peers: 2 });
  mode.update({ running: true, peers: 2 });
  assert.equal(tray.menus.length, 2, 'an unchanged status must not replace an open menu');
  assert.equal(tray.tip, 'Rezoagwe — running, 2 peers');
  for (const item of tray.menus[1]) if (item.click) item.click();
  tray.handlers.click();
  assert.deepEqual(calls, ['show', 'stopNode', 'quit', 'show']);

  mode.setEnabled(false);
  assert.ok(tray.destroyed);
  assert.equal(mode.hidesOnClose(false), false);
  mode.update({ running: false, peers: 0 });
});

test('a desktop that refuses a tray icon leaves closing the window alone', () => {
  const electron = { ...fakeElectron(), Tray: class { constructor() { throw new Error('no tray'); } } };
  const mode = new TrayMode(electron, { show() {} });
  assert.throws(() => mode.setEnabled(true), /no tray/);
  assert.equal(mode.hidesOnClose(false), false);
});

test('the tray icon has the size it claims and something drawn on it', () => {
  const px = iconPixels(ICON_SIZE);
  assert.equal(px.length, ICON_SIZE * ICON_SIZE * 4);
  assert.equal(px[3], 0, 'the corner is transparent');
  assert.equal(px[((ICON_SIZE / 2) * ICON_SIZE + ICON_SIZE / 2) * 4 + 3], 255);
});
