'use strict';

const test = require('node:test');
const assert = require('node:assert/strict');
const fs = require('node:fs');
const os = require('node:os');
const path = require('node:path');

const { KvStore, REFUSAL, MAX_VERSION_COUNTER } = require('../src/core/kvstore');
const { SELF } = require('../src/core/members');
const { healthChecks } = require('../src/core/diagnostics');
const { Identity, Role, valueSigner, namedSigner } = require('../src/proto/identity');
const W = require('../src/proto/wire');
const S = require('../renderer/shared');
const { settle } = require('./settle');
const { cluster, greet, id, managed } = require('./member-cluster');

const { Kind } = W;
const vectors = JSON.parse(fs.readFileSync(path.join(__dirname, '..', '..', 'testdata', 'values.json'), 'utf8'));

test('value signatures are judged the way Go judges them', () => {
  assert.ok(vectors.good.length && vectors.bad.length);
  for (const raw of vectors.good) {
    const u = W.decodeKVUpdate(raw);
    assert.equal(valueSigner(vectors.cluster, u), vectors.member, u.key);
    assert.equal(valueSigner('other', u), '');
    assert.equal(namedSigner(u), vectors.member);
    assert.deepEqual(W.encodeKVUpdate(u), raw, 'nothing is lost on the way through');
  }
  for (const { why, update } of vectors.bad) assert.equal(valueSigner(vectors.cluster, W.decodeKVUpdate(update)), '', why);
});

const held = (n, key) => n.store.updatesFor([key])[0];
const lie = (from, to, ...updates) => from.sendFrame(to.addr, Kind.KV_BATCH,
  from.codec.message(Kind.KV_BATCH, W.encodeKVBatch({ updates })).proven());

test('a member cannot pass on what nobody wrote', async (t) => {
  const { admin, b, c } = await managed(t);
  await c.set('k', 'true', 3600);
  await c.increment('n');
  await settle();
  const genuine = held(c, 'k');
  const count = held(c, 'n');
  assert.equal(admin.store.get('n'), '1');
  const { clock } = admin.store;
  const as = (who, u) => ({ ...u, ...who.signValue('test', u) });
  const made = (node) => ({ action: 'set', key: 'k', value: 'false', version: W.version(90, node), expiresAt: 0, deletedAt: 0 });
  const forgeries = {
    altered: { ...genuine, value: 'false', version: W.version(90, c.nodeId) },
    unsigned: made(c.nodeId),
    "another's name": as(b.members.self, made(c.nodeId)),
    "a stranger's": as(new Identity(), made('nobody')),
    'a delete': { ...made(c.nodeId), action: 'delete', value: '', deletedAt: 1 },
    'an altered counter': { ...count, value: count.value.replace(',1,', ',1000,') },
    'a state written oddly': as(c.members.self, { ...count, value: ` ${count.value}`, version: W.version(count.version.counter + 1, c.nodeId) }),
    'a counter far ahead': { ...genuine, version: W.version(MAX_VERSION_COUNTER - 1, c.nodeId) },
    'an early expiry': { ...genuine, action: 'delete', value: '', deletedAt: 1, was: KvStore.valueHash(genuine), version: W.version(91, c.nodeId) },
  };
  for (const [what, u] of Object.entries(forgeries)) {
    const before = admin.metrics.kvUnproven;
    await lie(b, admin, u);
    await settle();
    assert.equal(admin.metrics.kvUnproven, before + 1, what);
  }
  // Signed by its author, but it says too early that it has expired.
  assert.equal(admin.proven({ ...genuine, action: 'delete', value: '', deletedAt: 1, was: KvStore.valueHash(genuine) }), '');

  const before = admin.metrics.kvUnproven;
  const state = { kv: [forgeries["another's name"]], typed: [forgeries['an altered counter']], chat: [] };
  await b.sendFrame(admin.addr, Kind.STATE_RESPONSE, b.codec.message(Kind.STATE_RESPONSE, W.encodeStateResponse(state)).proven());
  await settle();
  assert.equal(admin.metrics.kvUnproven, before + 2);
  assert.deepEqual([admin.store.get('k'), admin.store.get('n'), admin.store.clock], ['true', '1', clock]);
  assert.match(healthChecks(admin.diagnostics(), Date.now()).map((x) => x.title).join(), /refused because no member signed/);
});

test("a new member gets everybody's values from one, whoever they are by now", async (t) => {
  const { make, admin, b, c } = await managed(t);
  await c.set('by-c', '1');
  await c.set('gone', 'x');
  await c.delete('gone');
  await c.set('short', 'x', 1);
  await c.sendChat('hello from c');
  await settle();
  // Operations made at the same time, so that nobody but those who merge them has the sum.
  const [u, v] = [b.store.increment('n', 2).update, c.store.increment('n', 3).update];
  await Promise.all([b.replicate(u), c.replicate(v)]);
  await settle(1100);
  for (const n of [admin, b, c]) {
    n.store.sweepExpired();
    assert.equal(n.store.get('n'), '5');
  }
  assert.equal(held(b, 'short').action, 'delete');
  await admin.setMember(id(c), Role.REMOVED);
  await settle();
  await c.stop();

  const d = await make('dave', [id(admin)]);
  await greet(admin, d);
  await admin.setMember(id(d), Role.WRITER);
  await greet(admin, b, d);
  d.store.loadState(0, {});
  d.chatLog = [];
  await d.requestStateFrom(b.addr);
  await settle();
  assert.equal(d.metrics.kvUnproven, 0);
  assert.deepEqual(['by-c', 'n', 'gone', 'short'].map((k) => d.store.get(k)), ['1', '5', undefined, undefined]);
  for (const key of ['by-c', 'gone', 'short']) {
    assert.deepEqual(d.signature(key), { member: id(c), nick: 'carol', proven: true, barred: false, writers: '', readers: '' }, key);
  }
  assert.ok(d.signature('n').proven);
  assert.equal(d.signature('none'), null);
  assert.match(S.describeSignature(d.signature('by-c')), /signed by carol/);
  assert.ok(d.chat().some((e) => e.text === 'hello from c'));
});

test('a member cannot make up a conversation', async (t) => {
  const { admin, b, c } = await managed(t);
  await c.sendChat('said');
  await settle();
  const said = b.chat().find((e) => e.text === 'said');
  const { key, sig, ...bare } = said;
  const chat = [{ ...said, text: 'never said' }, { ...bare, text: 'never signed' }, { ts: 1, text: 'never announced', kind: 'system' }, said];
  await admin.mergeState({ kv: [], typed: [], chat });
  assert.equal(admin.chat().filter((e) => e.text === 'said').length, 1);
  assert.ok(!admin.chat().some((e) => e.text.startsWith('never')));
});

test('vouching for what nobody signed', async (t) => {
  const make = cluster(t);
  const admin = await make('admin', [SELF]);
  await admin.set('signed', '1');
  const now = Math.floor(Date.now() / 1000);
  const old = (key, counter, rest) => admin.store.apply({ action: 'set', key, value: 'p', version: W.version(counter, 'before'), ...rest });
  old('plain', 1, { expiresAt: now + 3600 });
  old('count', 2, { value: '[["w",7,0]]', type: 'counter', baseCounter: 0, baseNode: '' });
  old('gone', 3, { action: 'delete', value: '', deletedAt: now });
  assert.deepEqual(admin.unproven(), ['count', 'gone', 'plain']);
  assert.equal(admin.membersOverview().unproven, 3);
  assert.match(healthChecks(admin.diagnostics(), Date.now()).map((x) => x.title).join(), /3 key\(s\) are not signed/);

  const b = await make('bob', [id(admin)]);
  await greet(admin, b);
  await admin.setMember(id(b), Role.WRITER);
  await greet(admin, b);
  await b.requestStateFromPeers();
  assert.deepEqual([b.store.get('signed'), b.store.get('plain'), b.metrics.kvUnproven], ['1', undefined, 0]);
  assert.match(S.describeSignature(admin.signature('plain')), /not signed/);

  assert.deepEqual(await admin.vouch(['plain', 'nothing', 'plain']), { signed: 1, refused: 0 });
  await admin.submit('/vouch');
  assert.match(admin.chat().at(-1).text, /signed 2 key/);
  await settle(200);
  assert.deepEqual([b.store.get('plain'), b.store.get('count'), held(b, 'gone').action], ['p', '7', 'delete']);
  assert.equal(held(b, 'plain').expiresAt, now + 3600);
  assert.equal(held(b, 'count').baseCounter, 0, 'the counter was started over');
  assert.equal(b.store.treeNode('').hash, admin.store.treeNode('').hash);
  assert.deepEqual(await admin.vouch(), { signed: 0, refused: 0 });
  await admin.setMember(id(b), Role.READER);
  await settle();
  await assert.rejects(b.vouch(), /read-only/);
});

test('an import has to prove itself, unless it is written anew', async (t) => {
  const { admin, b } = await managed(t);
  await b.set('k', 'v');
  await settle();
  const file = JSON.parse(admin.export());
  file.entries[0].value = 'w';
  file.entries[0].version.counter += 90;
  const merged = await admin.importEntries(JSON.stringify(file), false);
  assert.deepEqual([merged.applied, merged.refused], [0, 1]);
  assert.match(merged.refusal, /no member signed it/);
  assert.equal((await admin.importEntries(JSON.stringify(file), true)).applied, 1);
  await settle();
  assert.equal(b.store.get('k'), 'w');
});

test('signatures survive a restart, and one from another cluster is not kept', async (t) => {
  const make = cluster(t);
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), 'rezoagwe-signed-'));
  t.after(() => fs.rmSync(dir, { recursive: true, force: true }));
  const a = await make('a');
  await a.set('k', 'v', 3600);
  await a.addElement('s', 'e');
  assert.equal(a.signature('k').member, id(a));
  assert.equal(a.signature('k').proven, false, 'without administrators nobody is known');
  const { clock, entries } = JSON.parse(JSON.stringify(a.store.snapshotState()));
  const again = new KvStore('x');
  again.loadState(clock, entries);
  for (const key of ['k', 's']) assert.equal(valueSigner('test', again.updatesFor([key])[0]), id(a), key);

  const other = await make('b', [], { cluster: 'other' });
  await other.importEntries(a.export(), false);
  assert.equal(other.store.get('k'), 'v');
  assert.equal(held(other, 'k').sig, undefined);
  assert.equal(REFUSAL.UNPROVEN, 'unproven');
});

test('two unsigned parts stay unsigned when they are merged', () => {
  const key = new Identity();
  const kv = new KvStore('n');
  kv.sign = (u) => key.signValue('c', u);
  const part = (writer, counter) => ({
    action: 'set', key: 'n', value: `[["${writer}",1,0]]`, version: W.version(counter, writer), type: 'counter', baseCounter: 0, baseNode: '',
  });
  const sign = (u) => ({ ...u, ...key.signValue('c', u) });
  kv.apply(part('a', 1));
  kv.apply(sign(part('b', 2)));
  assert.equal(kv.get('n'), '2');
  assert.equal(kv.updatesFor(['n'])[0].sig, undefined, 'it vouched for what nobody signed');
  const signed = new KvStore('n');
  signed.sign = kv.sign;
  signed.apply(sign(part('a', 1)));
  signed.apply(sign(part('b', 2)));
  assert.equal(valueSigner('c', signed.updatesFor(['n'])[0]), key.member);
});
