'use strict';

// Confirmed writes, chat from others, transfers in parts, pages and history: what
// Go's pkg/discovery/node/suite_test.go and model/history_test.go test there.

const test = require('node:test');
const assert = require('node:assert/strict');
const fs = require('node:fs');
const os = require('node:os');
const path = require('node:path');

const W = require('../src/proto/wire');
const { NodeEngine } = require('../src/core/node-engine');
const { KeyIndex } = require('../src/core/keyindex');
const { KvStore } = require('../src/core/kvstore');
const { ChatHistory } = require('../src/core/chathistory');
const { opensFile } = require('../src/core/persistence');
const { Vault } = require('../src/core/vault');
const { SELF } = require('../src/core/members');
const { MemNetwork } = require('../src/net/mem');
const { UdpTransport } = require('../src/net/udp');
const { Role } = require('../src/proto/identity');
const { confirm, confirmFor } = require('../src/core/confirm');
const { cluster, greet, id, managed } = require('./member-cluster');
const { settle } = require('./settle');

const HOUR = 3_600_000;

function scratch(t) {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), 'rezo-suite-'));
  t.after(() => fs.rmSync(dir, { recursive: true, force: true }));
  return dir;
}

function nodesOn(t, net) {
  let port = 3100;
  return async (config = {}, file = null) => {
    const at = port++;
    const n = new NodeEngine({
      advertiseHost: '127.0.0.1', port: at, nick: `n${at - 3099}`, psk: 'k', cluster: 'suite',
      gossipIntervalMs: HOUR, heartbeatIntervalMs: HOUR, evictThresholdMs: HOUR, sweepIntervalMs: HOUR, ...config,
    }, file, { listen: async () => net.attach(`127.0.0.1:${at}`) });
    t.after(() => n.stop());
    await n.start();
    return n;
  };
}

const line = (i, extra = {}) => ({ ts: 100_000 + i, sender: '10.0.0.9:1', nick: 'nine', text: `said ${i}`, kind: '', to: '', seq: 0, node: '', ...extra });
const texts = (lines) => lines.map((e) => e.text);

test('a broken sync keeps what arrived, and the next one goes on from there', async (t) => {
  const net = new MemNetwork();
  const make = nodesOn(t, net);
  const a = await make({ chatHistory: 5000 });
  const b = await make({ chatHistory: 5000 });
  for (let i = 0; i < 3500; i++) a.store.write(`k/${String(i).padStart(5, '0')}`, 'value');
  a.chatLog = Array.from({ length: 2300 }, (_, i) => line(i));
  a.system('a notice');

  b.talk.add(line(2299)); // heard live
  let parts = 0;
  const dial = b.transport.dial.bind(b.transport);
  b.transport.dial = async (addr) => {
    const conn = await dial(addr);
    const emit = conn.emit.bind(conn);
    conn.emit = (what, ...rest) => {
      if (what === 'data' && ++parts > 2) conn.destroy();
      else emit(what, ...rest);
      return true;
    };
    return conn;
  };
  await b.requestStateFrom(a.addr);
  assert.equal(b.store.size(), 2000, 'the two parts before the break');
  assert.equal(b.talk.wanted().chatSince, 0, 'a broken sync counts as having all of the history');
  assert.match(b.activity().join('\n'), /broke off after 2000 entries/);

  b.transport.dial = dial;
  const stale = b.metrics.kvRejectedStale;
  await b.requestStateFrom(a.addr);
  assert.equal(b.store.size(), 3500);
  assert.ok(b.metrics.kvRejectedStale - stale < 1000, `${b.metrics.kvRejectedStale - stale} entries were sent again`);
  const { lines } = b.chatPage({ limit: 5000 });
  assert.equal(lines.length, 2300, 'and not the notice');
  assert.equal(lines[0].text, 'said 0');
  assert.ok(b.talk.wanted().chatSince > 0, 'the whole history would be asked for again');
});

test('an empty part ends a sync, whatever it promises', async (t) => {
  const make = nodesOn(t, new MemNetwork());
  const [a, b] = [await make(), await make()];
  let sent = 0;
  a.serveState = async (_req, reply) => {
    for (; sent < 50; sent++) if (await reply({ kv: [], typed: [], chat: [], more: true }) === false) return;
  };
  let read = 0;
  await b.requestStateFrom(a.addr, () => { read++; });
  assert.equal(read, 1);
});

test('parts are bounded by bytes, and only signed lines are given for an author', () => {
  const kv = new KvStore('self');
  const keys = ['a', 'b', 'c'];
  for (const k of keys) kv.write(k, 'x'.repeat(600));
  for (const [bytes, want] of [[1500, 2], [100, 1], [1 << 20, 3]]) {
    const { updates, next } = kv.updatesFrom(keys, 0, 10, bytes);
    assert.deepEqual([updates.length, next], [want, want], `within ${bytes} bytes`);
  }
  const h = new ChatHistory({ keep: 500 });
  h.add(line(0, { node: 'n', seq: 1 }));
  h.add(line(1, { node: 'n', seq: 2, key: 'k', sig: 's' }));
  assert.deepEqual(h.of('n', [1, 2, 3]).map((e) => e.seq), [2]);
});

test('a state request without parts gets one frame', async (t) => {
  const make = nodesOn(t, new MemNetwork());
  const a = await make();
  const b = await make();
  for (let i = 0; i < 2500; i++) a.store.write(`k${i}`, 'v');
  assert.equal(await b.exchangeStream(a.addr, W.Kind.STATE_REQUEST, W.encodeStateRequest({ from: b.addr })), true);
  assert.equal(b.store.size(), 2500);
});

test('a store larger than a frame arrives over real sockets', async (t) => {
  const make = (nick) => new NodeEngine({
    advertiseHost: '127.0.0.1', port: 0, nick, psk: 'k', cluster: 'suite', gossipIntervalMs: HOUR, heartbeatIntervalMs: HOUR,
  }, null, { listen: async (_port, o) => UdpTransport.listen(0, o) });
  const a = make('a');
  const b = make('b');
  t.after(() => Promise.all([a.stop(), b.stop()]));
  for (const n of [a, b]) {
    await n.start();
    n.config.port = n.transport.port;
  }
  for (let i = 0; i < 5; i++) a.store.write(`big/${i}`, String.fromCharCode(97 + i).repeat(15 << 20));
  await b.requestStateFrom(a.addr);
  assert.equal(b.store.size(), 5);
  assert.equal(b.store.get('big/4'), a.store.get('big/4'));
});

for (const how of ['author gone', 'author lost it']) {
  test(`a line is recovered from somebody else: ${how}`, async (t) => {
    const net = new MemNetwork();
    const make = nodesOn(t, net);
    const [a, b, c] = [await make(), await make(), await make()];
    await greet(a, b, c);
    await a.sendChat('first');
    await settle(10);
    net.partition(a.addr, c.addr);
    await a.sendChat('missed by c');
    await settle(10);
    net.heal(a.addr, c.addr);
    if (how === 'author gone') {
      c.chatGaps.announce(a.nodeId, a.addr, 2);
      net.partition(a.addr, c.addr);
      c.removePeer(a.addr);
    } else {
      for (let i = 0; i < 600; i++) a.talk.add(line(i, { kind: 'system' })); // more than it keeps
      c.chatGaps.announce(a.nodeId, a.addr, 2);
    }
    for (let i = 0; i < 3 && !c.metrics.chatRecovered; i++) {
      await c.pullChatGaps();
      await settle(10);
    }
    assert.equal(c.metrics.chatRecovered, 1);
    assert.deepEqual(texts(c.chatLog.filter((e) => e.kind === '')), ['first', 'missed by c']);
    assert.equal(c.metrics.chatLost, 0);
  });
}

test('a line nobody has is given up on, and counted', async (t) => {
  const make = nodesOn(t, new MemNetwork());
  const [a, b] = [await make(), await make()];
  await greet(a, b);
  b.chatGaps.announce(a.nodeId, a.addr, 2);
  for (let i = 0; i < 3; i++) {
    await b.pullChatGaps();
    await settle(10);
  }
  assert.equal(b.metrics.chatLost, 2);
  assert.equal(b.chatGaps.outstanding(), 0);
});

test('a forged line is not taken from somebody else', async (t) => {
  const make = nodesOn(t, new MemNetwork());
  const [a, b, c] = [await make(), await make(), await make()];
  await greet(a, b, c);
  await a.sendChat('first');
  await settle(10);
  c.chatGaps.announce(a.nodeId, a.addr, 4);
  const says = (node, text, seq) => node.members.self.signChat({ sender: a.addr, nick: 'n1', text, ts: 5, seq, node: a.nodeId });
  const { key, sig, ...bare } = says(a, 'bare', 3);
  c.takeForAuthor({ author: a.nodeId, from: b.addr, unavailable: [], messages: [says(b, 'forged', 2), bare, says(a, 'unasked', 9), says(a, 'genuine', 4)] });
  assert.deepEqual(texts(c.chatLog.filter((e) => e.kind === '')), ['genuine', 'first']);
  assert.equal(c.metrics.chatUnsolicited, 3);
});

test('a confirmed write says who saved it, and what does not count', async (t) => {
  const dir = scratch(t);
  const net = new MemNetwork();
  const make = nodesOn(t, net);
  const file = (n) => path.join(dir, `${n}.json`);
  const a = await make({}, file('a'));
  const b = await make({ durability: 'journal-sync' }, file('b'));
  const c = await make({}, file('c'));
  const d = await make();
  await greet(a, b, c, d);
  const u = await a.set('k', 'v');

  const two = await confirm(a, u, { copies: 2 });
  assert.equal(two.ok, true);
  assert.equal(two.confirmed, 2);
  assert.equal(JSON.parse(fs.readFileSync(file('c'))).entries.k.value, 'v', 'c said that it saved the value and did not');

  const all = await confirm(a, u);
  assert.deepEqual([all.ok, all.confirmed, all.peers.map((p) => p.state)], [false, 2, ['synced', 'saved', 'memory']]);
  assert.match(all.peers[2].reason, /nothing on disk/);
  const synced = await confirm(a, u, { copies: 2, synced: true });
  assert.deepEqual([synced.ok, synced.confirmed], [false, 1], 'a copy that is not synced counted');
  assert.equal((await confirm(a, u, { copies: 1, synced: true })).ok, true);

  net.partition(a.addr, b.addr);
  await b.set('k', 'newer');
  await b.set('k', 'newest');
  net.heal(a.addr, b.addr);
  const lost = await confirm(a, u, { copies: 3, timeoutMs: 2000 });
  assert.deepEqual([lost.ok, lost.superseded], [false, true]);

  // A counter that others added to meanwhile still holds this one's part.
  for (const n of [a, b, c]) await n.increment('n', 2);
  assert.equal((await a.confirmKey('n', { copies: 2 })).ok, true);
  assert.equal((await confirm(a, await a.delete('k'), { copies: 2 })).ok, true, 'a delete');

  for (const n of [b, c, d]) net.partition(a.addr, n.addr);
  const alone = await a.set('alone', 'v');
  const started = Date.now();
  const none = await confirm(a, alone, { copies: 1, timeoutMs: 300 });
  assert.deepEqual([none.ok, none.confirmed], [false, 0]);
  assert.ok(Date.now() - started < 2000, 'and not later than the time it was given');
  assert.equal(await a.confirmKey('no such key'), null);
  assert.deepEqual([a.metrics.confirmOk, a.metrics.confirmFailed], [4, 4]);
});

test('only what is really there counts, and only once', async (t) => {
  const dir = scratch(t);
  const make = nodesOn(t, new MemNetwork());
  const a = await make();
  const b = await make({}, path.join(dir, 'b.json'));
  const u = await a.set('k', 'v');
  assert.equal((await confirm(a, u)).ok, false, 'confirmed by all of nobody');
  await b.saveNow();
  fs.copyFileSync(path.join(dir, 'b.json'), path.join(dir, 'twin.json'));
  const twin = await make({}, path.join(dir, 'twin.json'));
  assert.equal(twin.nodeId, b.nodeId);
  await greet(a, b, twin);
  const r = await confirm(a, u, { copies: 2, timeoutMs: 2000 });
  assert.deepEqual([r.ok, r.confirmed], [false, 1], 'one node counted twice');
  assert.match(r.peers.map((p) => p.reason).join(), /the same node under another address/);

  const version = W.version(7, 'shared');
  a.store.apply({ action: 'set', key: 'colour', value: 'blue', version });
  for (const n of [b, twin]) n.store.apply({ action: 'set', key: 'colour', value: 'green', version });
  const other = await a.confirmKey('colour', { copies: 1, timeoutMs: 1000 });
  assert.equal(other.confirmed, 0, 'another value was confirmed');
  assert.match(other.peers[0].reason, /another value under the same version/);
});

test('among members a node is who signed the answer, not who it says it is', async (t) => {
  const { admin, b, c } = await managed(t);
  const u = await admin.set('k', 'v');
  await settle(20);
  c.members.self = b.members.self;
  c.codec.identity = b.members.self;
  assert.notEqual(c.nodeId, b.nodeId);
  await greet(admin, b, c);
  for (const n of [b, c]) {
    n.persister = { syncs: false }; // as if each had a file
    n.saveNow = async () => {};
  }
  const r = await confirm(admin, u, { copies: 2, timeoutMs: 1000 });
  for (const n of [b, c]) n.persister = null;
  assert.deepEqual([r.ok, r.confirmed], [false, 1], JSON.stringify(r.peers));
});

test('a write is confirmed again after the disk was full, and refused while it is', async (t) => {
  const dir = scratch(t);
  const make = nodesOn(t, new MemNetwork());
  const a = await make();
  const b = await make({}, path.join(dir, 'b.json'));
  await greet(a, b);
  await b.persister.flush();
  const { writeAtomic } = b.persister;
  b.persister.writeAtomic = async () => { throw new Error('disk full'); };
  const u = await a.set('k', 'v');
  const refused = await confirm(a, u, { copies: 1 });
  assert.equal(refused.ok, false);
  assert.match(refused.peers[0].reason, /could not save it: disk full/);
  b.persister.writeAtomic = writeAtomic;
  assert.equal((await confirm(a, u, { copies: 1 })).ok, true);
});

test('only members that may write confirm, and a forged value is not taken that way', async (t) => {
  const { admin, b, c } = await managed(t);
  const u = await admin.set('k', 'v');
  await admin.setMember(id(c), Role.READER);
  await greet(admin, b, c);
  const r = await confirm(admin, u, { copies: 2, timeoutMs: 1000 });
  assert.match(r.peers.find((p) => p.addr === c.addr).reason, /read-only/);
  assert.equal(r.peers.find((p) => p.addr === b.addr).state, 'memory');

  // A reader passes on no value that b does not have, even a signed one.
  const { by, sig, ...unseen } = { ...u, key: 'unseen', version: W.version(u.version.counter + 1, u.version.node) };
  const fresh = { ...unseen, ...admin.members.self.signValue('test', unseen) };
  const viaReader = await confirmFor(b, { from: c.addr, update: fresh }, id(c));
  assert.match(viaReader.reason, /sender is read-only/);

  const forged = { ...u, value: 'forged', version: W.version(u.version.counter + 5, u.version.node) };
  const frame = await admin.roundTrip(b.addr, W.Kind.CONFIRM, W.encodeConfirm({ from: admin.addr, update: forged }));
  const answer = W.decodeConfirmed(frame.body);
  assert.equal(answer.state, 'refused');
  assert.match(answer.reason, /no member signed it/);
  assert.equal(b.store.get('k'), 'v');
});

test('a map keeps edits of different fields, and waits for peers that have none', async (t) => {
  const net = new MemNetwork();
  const make = nodesOn(t, net);
  const [a, b] = [await make(), await make()];
  await greet(a, b);
  await a.setField('m', 'colour', 'red');
  await settle(10);
  net.partition(a.addr, b.addr);
  await a.setField('m', 'colour', 'blue');
  await b.setField('m', '10', 'ten');
  await b.setField('m', '9', 'nine');
  await b.removeField('m', '9');
  net.heal(a.addr, b.addr);
  await a.gossipTo(b.addr);
  await settle(30);
  for (const n of [a, b]) assert.equal(n.store.get('m'), '{"10":"ten","colour":"blue"}');
  await a.submit('/hset m note two words');
  await a.submit('/hdel m colour');
  assert.equal(a.store.get('m'), '{"10":"ten","note":"two words"}');

  a.peerCaps.set(b.addr, new Set([W.CAP_TREE]));
  await assert.rejects(a.setField('m', 'x', '1'), /has no maps yet/);
});

test('a typed value is held only with every part of it', () => {
  const [a, b] = [new KvStore('a'), new KvStore('b')];
  a.increment('n', 1);
  b.increment('n', 1);
  const [held] = b.updatesFor(['n']);
  assert.equal(b.holds(held), 'it');
  const other = { ...held, value: '[["a",5,0]]' };
  assert.equal(b.holds(other), 'not', 'claims an increment that it does not have');
  b.apply(other);
  assert.equal(b.holds(other), 'it');
});

test('the index forgets what is dropped, and takes it back', () => {
  const x = new KeyIndex(['c', 'a', 'b']);
  assert.deepEqual([...x.keys()], ['a', 'b', 'c']);
  x.drop('b');
  x.put('d');
  assert.deepEqual([...x.keys()], ['a', 'c', 'd']);
  x.drop('a');
  x.put('a');
  x.put('e');
  x.drop('e');
  assert.deepEqual([...x.keys()], ['a', 'c', 'd']);
});

test('pages neither skip nor repeat a key while others come and go', () => {
  const kv = new KvStore('self');
  for (let i = 0; i < 1000; i++) kv.write(`k${String(i).padStart(4, '0')}`, 'v');
  const seen = [];
  let after = '';
  for (let round = 0; ; round++) {
    const page = kv.pageAfter({ after, limit: 90 });
    seen.push(...page.entries.map((e) => e.key).filter((k) => /^k\d{4}$/.test(k)));
    if (!page.next) break;
    after = page.next;
    kv.write(`a${round}`, 'before everything');
    kv.write(`${after}x`, 'right behind');
    kv.remove(`a${round - 1}`);
  }
  assert.deepEqual(seen, Array.from({ length: 1000 }, (_, i) => `k${String(i).padStart(4, '0')}`));
  assert.deepEqual(kv.pageAfter({ query: 'K0999' }).entries.map((e) => e.key), ['k0999', ...(after === 'k0999' ? ['k0999x'] : [])]);
  assert.deepEqual([...kv.keys()], [...kv.store.keys()].sort(W.compareWireStrings), 'the index lost track');
});

test('chat history outlives the recent lines, in the clear and encrypted', async (t) => {
  for (const key of ['', 'storage key']) {
    const file = path.join(scratch(t), 'node.json.chat');
    const open = (extra = {}, state = []) => {
      const h = new ChatHistory({ file, keep: 1000, vault: new Vault(key), ...extra });
      h.open(state);
      return h;
    };
    let h = open();
    for (let i = 0; i < 1100; i++) {
      h.add(line(i));
      if (i % 300 === 0) await h.save();
    }
    h.insert(line(1050, { text: 'found again' }));
    await h.save();
    assert.equal(fs.readFileSync(file, 'utf8').includes('said 5'), key === '');
    assert.equal(fs.statSync(file).mode & 0o777, 0o600);

    h = open({}, [line(1099), line(1100)]); // the state is ahead by a line
    assert.equal(h.lines.length, 1000);
    assert.deepEqual(texts(h.lines.slice(-3)), ['said 1098', 'said 1099', 'said 1100']);
    assert.equal(h.lines.filter((e) => e.text === 'found again').length, 1);
    assert.equal(h.owed, true);
    for (let i = 1101; i < 1400; i++) h.add(line(i));
    await h.save();
    assert.equal(fs.readFileSync(file, 'utf8').trim().split('\n').length, 1000, 'the file was not cut back');
    if (key) {
      assert.equal(opensFile(file.replace('.chat', ''), new Vault('', [key])), true);
      assert.equal(opensFile(file.replace('.chat', ''), new Vault('', ['another'])), false);
      assert.equal(open({ vault: new Vault('', [key]) }).owed, true, 'left encrypted after that was turned off');
    }
    open({ keep: 100 });
    assert.equal(fs.existsSync(file), false, 'kept although it should not be');
  }
});

test('a damaged history is kept, and the rest of it read', async (t) => {
  const file = path.join(scratch(t), 'node.json.chat');
  const first = new ChatHistory({ file, keep: 1000 });
  first.open([]);
  for (let i = 0; i < 5; i++) first.add(line(i));
  await first.save();
  const data = fs.readFileSync(file, 'utf8').split('\n');
  data[2] = '{"ts": oops';
  fs.writeFileSync(file, `${data.join('\n')}{"cut off`);
  const h = new ChatHistory({ file, keep: 1000 });
  assert.throws(() => h.open([]), /1 line\(s\) cannot be read; the file as it was is/);
  assert.deepEqual(texts(h.lines), ['said 0', 'said 1', 'said 3', 'said 4']);
  const [backup] = fs.readdirSync(path.dirname(file)).filter((n) => n.includes('.corrupt-'));
  assert.match(fs.readFileSync(path.join(path.dirname(file), backup), 'utf8'), /oops/);
  await h.save();
  assert.equal(fs.readFileSync(file, 'utf8').trim().split('\n').length, 4);
});

test('chat pages hold still while lines arrive, also when the same was said twice', () => {
  const h = new ChatHistory({ keep: 1000 });
  for (let i = 0; i < 20; i++) h.add(line(i));
  h.lines.splice(10, 0, line(10), line(10));
  const all = [];
  for (let before = '', n = 0; ; n++) {
    const { lines, next } = h.page({ before, limit: 3 });
    all.unshift(...texts(lines));
    if (!next) break;
    before = next;
    h.add(line(100 + n));
    h.insert(line(19, { text: 'late' }));
  }
  assert.deepEqual(all, [...Array(11).keys(), 10, 10, 11, 12, 13, 14, 15, 16, 17, 18, 19].map((i) => `said ${i}`));
  assert.deepEqual(texts(h.page({ query: 'SAID 10', limit: 50 }).lines).slice(0, 3), ['said 10', 'said 10', 'said 10']);
  assert.throws(() => h.page({ before: 'nonsense' }), /malformed/);
});

test('a node keeps its history over a restart, and answers /search from it', async (t) => {
  const file = path.join(scratch(t), 'node.json');
  const net = new MemNetwork();
  const make = nodesOn(t, net);
  const a = await make({ chatHistory: 2000 }, file);
  for (let i = 0; i < 700; i++) await a.sendChat(`line ${i}`);
  assert.equal(a.chat().length, 500, 'the window is only given the recent ones');
  await a.stop();
  assert.equal(JSON.parse(fs.readFileSync(file)).chat.length, 500);

  const again = await make({ chatHistory: 2000 }, file);
  assert.equal(again.chatPage({ query: 'line', limit: 1000 }).lines.length, 700);
  await again.submit('/search line 7');
  assert.deepEqual(texts(again.chat()).slice(-12).map((s) => s.replace(/^.*> /, '')),
    ['lines with "line 7":', ...[7, 70, 71, 72, 73, 74, 75, 76, 77, 78, 79].map((i) => `line ${i}`)]);
  await again.submit('/confirm nothing');
  await settle(5);
  assert.equal(again.chat().at(-1).text, 'nothing is not set');
});

test('an old administrator setting still works with a peer that says nothing about itself', async (t) => {
  const make = cluster(t);
  const admin = await make('admin', [SELF]);
  const b = await make('bob', [id(admin)]);
  await greet(admin, b);
  const r = await confirm(admin, await admin.set('k', 'v'), { copies: 1, timeoutMs: 200 });
  assert.match(r.peers[0].reason, /no approved member/);
});

test('a file becomes a value and comes back the same, and a large one has to be meant', () => {
  const files = require('../src/core/files');
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), 'rezoagwe-files-'));
  try {
    const at = (n) => path.join(dir, n);
    for (const [name, bytes] of [['text', Buffer.from('a\r\nb\u00e9')], ['binary', Buffer.from([0, 255, 1, 128])], ['empty', Buffer.alloc(0)]]) {
      fs.writeFileSync(at(name), bytes);
      files.writeValue(at('back'), files.readValue(at(name)));
      assert.deepEqual(fs.readFileSync(at('back')), bytes, name);
    }
    fs.rmSync(at('back'));
    files.writeValue(at('back'), 'x');
    if (process.platform !== 'win32') assert.equal(fs.statSync(at('back')).mode & 0o777, 0o600);
    fs.writeFileSync(at('large'), Buffer.alloc(W.LARGE_FILE_BYTES));
    assert.equal(files.describeFile(at('large')).large, true);
    assert.throws(() => files.readValue(at('large')), /every node would keep a copy/);
    assert.equal(files.readValue(at('large'), { large: true }).length > 0, true);
    fs.truncateSync(at('large'), W.MAX_REPLICABLE_VALUE_BYTES + 1);
    assert.throws(() => files.readValue(at('large'), { large: true }), { name: 'StoreRefusal' });
    for (const [key, name] of [['a/b.txt', 'b.txt'], ['..', 'value'], ['a/', 'value'], ['x:y\u0000', 'x_y_'], ['.ssh', 'ssh']]) {
      assert.equal(files.fileNameFor(key), name);
    }
  } finally {
    fs.rmSync(dir, { recursive: true, force: true });
  }
});

test('the window says who saved a value, and never more than they did', () => {
  const S = require('../renderer/shared');
  const peers = [{ nick: 'a', state: 'saved' }, { addr: 'h:1', state: '', reason: 'no answer in time' }];
  assert.deepEqual(S.describeConfirmation({ wanted: 2, confirmed: 1, ok: false, peers }),
    ['Only 1 of 2 other node(s) saved it', 'a: saved it', 'h:1: no answer in time']);
  assert.match(S.describeConfirmation({ wanted: 0, confirmed: 0, peers: [] })[0], /only this one/);
  assert.match(S.describeConfirmation(null)[0], /no such key/);
});

test('how much chat to keep is a whole number within bounds', () => {
  const { sanitize, toNodeConfig, DEFAULTS } = require('../src/core/settings');
  assert.equal(toNodeConfig(DEFAULTS).chatHistory, 5000);
  assert.equal(sanitize({ ...DEFAULTS, chatHistory: 0 }).chatHistory, 0);
  for (const bad of [-1, 1.5, '', 'x', W.MAX_CHAT_HISTORY + 1]) assert.equal(sanitize({ ...DEFAULTS, chatHistory: bad }).chatHistory, 5000, String(bad));
});
