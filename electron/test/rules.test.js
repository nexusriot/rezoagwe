'use strict';

const test = require('node:test');
const assert = require('node:assert/strict');
const fs = require('node:fs');
const os = require('node:os');
const path = require('node:path');

const { MemberList, SELF, parseWriters } = require('../src/core/members');
const { KvStore } = require('../src/core/kvstore');
const { healthChecks } = require('../src/core/diagnostics');
const { Identity, Role, ruleFault, ruleAdmin } = require('../src/proto/identity');
const W = require('../src/proto/wire');
const S = require('../renderer/shared');
const { settle } = require('./settle');
const { greet, id, managed } = require('./member-cluster');

const { Kind } = W;
const vectors = JSON.parse(fs.readFileSync(path.join(__dirname, '../../testdata/rules.json'), 'utf8'));
const ALICE = 'a'.repeat(32);

test('write rules are judged the way Go judges them', () => {
  const list = new MemberList({ cluster: vectors.cluster, admins: [vectors.admin] });
  assert.ok(vectors.good.length && vectors.bad.length && vectors.holds.length);
  for (const { why, rule } of vectors.bad) assert.equal(list.mergeRules([W.decodeRule(rule)]), false, why);
  for (const raw of [...vectors.good].reverse()) {
    const r = W.decodeRule(raw);
    assert.equal(ruleFault(r), '');
    assert.equal(ruleAdmin('other', r), '');
    assert.deepEqual(W.encodeRule(r), raw);
    assert.equal(list.mergeRules([r]), true, r.prefix);
  }
  assert.equal(list.ruleHash, vectors.hash);
  for (const { key, prefix, may } of vectors.holds) {
    assert.equal(list.ruleFor(key)?.prefix ?? null, prefix, key);
    assert.deepEqual(vectors.writers.map((m) => list.mayChange(key, m)), may, key);
  }
  assert.deepEqual(['config/a', 'config/open/a', 'free'].map((k) => list.mayChange(k, '')), [false, true, true]);
});

test('rules are made, kept and replaced', (t) => {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), 'rezoagwe-rules-'));
  t.after(() => fs.rmSync(dir, { recursive: true, force: true }));
  const cfg = { cluster: 'c', admins: [SELF], path: path.join(dir, 'm') };
  const a = new MemberList(cfg);
  a.decide(ALICE, Role.WRITER);
  const b = new MemberList({ cluster: 'c', admins: [a.self.member] });
  assert.throws(() => b.setRule('x', []), /not an administrator/);
  for (const bad of [['x', ['ffffff']], ['x', ['*', ALICE]], ['x', [], true], ['é'.repeat(257), []], ['\ud800', []]]) {
    assert.throws(() => a.setRule(...bad), JSON.stringify(bad));
  }
  assert.deepEqual([a.ruleHash, a.inForce.size], ['', 0]);
  const first = a.setRule('x/', [ALICE.slice(0, 8), ALICE]);
  assert.deepEqual(first.writers, [ALICE]);
  const second = a.setRule('x/', []);
  b.mergeRules([second]);
  assert.equal(b.mergeRules([first]), false);
  assert.equal(b.ruleHash, a.ruleHash);
  assert.equal(new MemberList(cfg).ruleHash, a.ruleHash, 'the rules were not kept');
  const off = a.setRule('x/', [], true);
  assert.deepEqual([a.inForce.size, a.overview().rules], [0, []]);
  b.mergeRules([off]);
  assert.equal(b.mergeRules([first, second]), false, 'an old rule came back');
  const stranger = new MemberList({ cluster: 'c', admins: [SELF] });
  for (let i = 0; i < 9; i++) { // as new as it likes
    assert.equal(b.mergeRules([stranger.setRule('x/', []), stranger.setRule('y/', [])]), false, 'anybody can make a rule');
  }
  assert.equal(new MemberList({ cluster: 'c' }).mergeRules([second]), false, 'a rule without administrators');

  // One that cannot be saved was not made.
  const { ruleHash } = a;
  a.save = () => { throw new Error('disk full'); };
  assert.throws(() => a.setRule('y', []), /disk full/);
  assert.throws(() => a.setRule('x/', []), /disk full/);
  assert.equal(a.ruleHash, ruleHash);
});

test('the list is offered to whoever has other rules, but not for ever to a version without them', () => {
  const a = new MemberList({ cluster: 'c', admins: [SELF] });
  const same = { members: a.hash, rules: '', caps: [W.CAP_RULES] };
  assert.equal(a.offer('x', same), null);
  a.setRule('x', []);
  assert.equal(a.offer('old', { members: a.hash, rules: '', caps: [] }), null);
  assert.equal(a.offer('x', same).rules.length, 1);
  assert.equal(a.offer('x', same), null, 'offered again at once');
});

test('a barred entry counts as absent between nodes', () => {
  const clock = { now: 1000 };
  const kv = new KvStore('a', { nowSec: () => clock.now });
  const other = new KvStore('b');
  for (let i = 0; i < 5; i++) kv.write('k', 'mine');
  kv.write('ttl', 'x', { expiresAt: 1010 });
  other.write('k', 'theirs'); // an older version
  kv.treeNode('');
  kv.setBar((u) => u.version.node === 'a');
  assert.deepEqual([...kv.barred].sort(), ['k', 'ttl']);
  assert.deepEqual(kv.treeNode(''), new KvStore('e').treeNode(''));
  assert.equal(kv.digest('', 10).entries.length, 0);
  assert.equal(kv.get('k'), 'mine');
  assert.deepEqual(kv.reconcile(other.digest('', 10), 9, 9), { push: [], pull: ['k'] });
  assert.deepEqual(kv.reconcileLeaf({ prefix: '', entries: [KvStore.keyVersion('k', other.store.get('k'))] }), { push: [], pull: ['k'] });
  const [theirs] = other.updatesFor(['k']);
  assert.equal(kv.wants(theirs), true);
  assert.equal(kv.apply(theirs), true);
  assert.equal(kv.get('k'), 'theirs');
  clock.now = 1020;
  assert.equal(kv.sweepExpired(), 1);
  assert.deepEqual([...kv.barred], ['ttl'], 'expiring made it no better');
  assert.deepEqual(kv.treeNode(''), other.treeNode(''));
  clock.now = 9000;
  kv.gcTombstones(1);
  assert.equal(kv.barred.size, 0);
  kv.write('z', 'v');
  kv.setBar(null);
  const fresh = new KvStore('f');
  const { clock: at, entries } = kv.snapshotState();
  fresh.loadState(at, entries);
  assert.deepEqual(kv.treeNode(''), fresh.treeNode(''));
});

const sameTree = (...nodes) => new Set(nodes.map((n) => n.store.treeNode('').hash)).size === 1;

/** Has every node repair with every other, a few times over. */
async function repair(...nodes) {
  for (let i = 0; i < 6; i++) {
    await greet(...nodes);
    for (const n of nodes) for (const p of nodes) if (p !== n) await n.antiEntropyRound(p.addr);
    await settle(30);
  }
}

test('only whom a rule names changes a key', async (t) => {
  const { admin, b, c } = await managed(t);
  await assert.rejects(b.setRule('x', []), /not an administrator/);
  await admin.setRule('config/', [id(b)]);
  await settle();
  assert.equal(c.members.ruleHash, admin.members.ruleHash);
  for (const op of [() => c.set('config/a', 'v'), () => c.delete('config/a'), () => c.increment('config/n')]) {
    await assert.rejects(async () => op(), /only "bob" \([0-9a-f]{8}\) and administrators may change keys that start with "?config\//);
  }
  const file = JSON.stringify({ cluster: 'test', entries: [{ action: 'delete', key: 'config/b', version: {} },
    ...['config/a', 'free'].map((key) => ({ action: 'set', key, value: 'x', version: {} }))] });
  const { applied, refused } = await c.importEntries(file, true);
  assert.deepEqual([applied, refused], [1, 2]);
  await b.set('config/a', 'by b');
  await settle();
  await admin.set('config/a', 'by admin');
  await settle();
  assert.equal(c.store.get('config/a'), 'by admin');

  // A changed program does not get past the others, and comes back to what they have.
  const { clock } = admin.store;
  for (let i = 0; i < 9; i++) c.store.write('config/a', 'forced');
  const [u] = c.store.updatesFor(['config/a']);
  for (const kind of [Kind.KV_BATCH, Kind.STATE_RESPONSE]) {
    const body = kind === Kind.KV_BATCH ? W.encodeKVBatch({ updates: [u] }) : W.encodeStateResponse({ kv: [u], typed: [], chat: [] });
    await c.send(admin.addr, kind, body);
  }
  await settle();
  assert.equal(admin.metrics.kvBarred, 2);
  assert.deepEqual([admin.store.get('config/a'), admin.store.clock], ['by admin', clock]);
  await repair(admin, b, c);
  assert.equal(c.store.get('config/a'), 'by admin');
  assert.ok(sameTree(admin, b, c));
});

test('a rule keeps what is there, and what nobody else has stays readable', async (t) => {
  const { make, admin, b, c } = await managed(t);
  await b.set('config/a', 'by b');
  await c.increment('config/n', 3);
  await c.set('free', 'by c');
  await settle();
  c.store.write('config/only', "c's own"); // nobody else heard of it
  const { adopted } = await admin.setRule('config/', []);
  assert.equal(adopted, 2);
  await repair(admin, b, c);
  assert.ok(sameTree(admin, b, c));
  assert.equal(admin.signature('free').member, id(c), 'a key without a rule was signed anew');

  assert.equal(c.store.get('config/only'), "c's own");
  assert.equal(admin.store.get('config/only'), undefined);
  const d = c.diagnostics();
  assert.deepEqual([d.barred, d.unproven], [['config/only'], []]);
  assert.match(healthChecks(d, Date.now()).map((x) => x.title).join(), /not by anybody who may write them/);
  assert.match(S.describeSignature(c.signature('config/only')), /may not change this key.*Only administrators may change/);
  assert.deepEqual(c.provable(c.store.updatesFor(['config/only'])), [], 'offered to those who will refuse it');
  assert.deepEqual(await c.vouch(), { signed: 0, refused: 0 });
  assert.deepEqual(await c.vouch(['config/only']), { signed: 0, refused: 1 });

  const late = await make('dave', [id(admin)]);
  await greet(admin, late);
  await admin.setMember(id(late), Role.WRITER);
  await repair(admin, late);
  assert.deepEqual(['config/a', 'config/n', 'free'].map((k) => late.store.get(k)), ['by b', '3', 'by c']);

  await admin.setRule('config/', [], true);
  await repair(admin, b, c);
  assert.equal(admin.store.get('config/only'), "c's own", 'without the rule it counts again');
});

test('what a node makes of two permitted parts counts, although it may not write', async (t) => {
  const { admin, b, c } = await managed(t);
  await admin.setRule('n', [id(b)]);
  await settle();
  // Two that write at once, and c is the first to have both.
  for (const { update } of [admin, b].map((n) => n.store.increment('n', 1))) c.store.apply(update);
  assert.equal(c.store.get('n'), '2');
  assert.deepEqual([...c.store.barred], []);
});

test('counters under a rule come to the same everywhere', async (t) => {
  const { admin, b, c } = await managed(t);
  await admin.setRule('n', [id(b)]);
  await settle();
  const ops = [];
  for (let i = 0; i < 5; i++) for (const n of [admin, b]) ops.push([n, n.store.increment('n', 1).update]);
  await Promise.all(ops.map(([n, u]) => n.replicate(u)));
  await repair(admin, b, c);
  assert.deepEqual([admin, b, c].map((n) => n.store.get('n')), ['10', '10', '10']);
  assert.ok(sameTree(admin, b, c));
  assert.equal(c.store.barred.size, 0);
});

test('rules by chat command, and a peer that does not know them', async (t) => {
  const { admin, b } = await managed(t);
  const say = async (line) => {
    const from = admin.chat().length;
    await admin.submit(line);
    return admin.chat().slice(from).map((e) => e.text).join('\n');
  };
  assert.match(await say('/rules'), /no write rules/);
  assert.deepEqual(admin.diagnostics().unruled, []);
  assert.match(await say(`/rule config/ ${id(b).slice(0, 8)}`), /config\/.*"bob"/);
  assert.match(await say('/rule * anyone'), /every writer/);
  assert.equal(admin.members.ruleFor('anything').prefix, '');
  assert.match(await say('/rule config/'), /usage/);
  assert.match(await say('/rule other/ off'), /nothing was changed/);
  admin.peerCaps.set(b.addr, new Set([W.CAP_TREE]));
  assert.deepEqual(admin.diagnostics().unruled, [b.addr]);
  assert.match(healthChecks(admin.diagnostics(), Date.now()).map((x) => x.title).join(), /do not know write rules/);
});

test('who a rule is for, as a person says it', () => {
  assert.deepEqual(parseWriters(['Anyone']), { writers: ['*'], off: false });
  assert.deepEqual(parseWriters(['admins']), { writers: [], off: false });
  assert.deepEqual(parseWriters(['off']), { writers: [], off: true });
  assert.deepEqual(parseWriters(['ab', 'off']), { writers: ['ab', 'off'], off: false });
  assert.equal(parseWriters([]), null);
  assert.deepEqual([S.ruleOf('anyone', []), S.ruleOf('admins', ['x']), S.ruleOf('some', ['x'])].map((r) => r.writers), [['*'], [], ['x']]);
  assert.ok(S.ruleOf('some', []).error, 'nobody chosen must not come to mean administrators only');
  assert.ok(new Identity().signRule('c', { prefix: '', writers: [], seq: 1, at: 1 }).sig);
});
