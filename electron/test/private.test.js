'use strict';

const test = require('node:test');
const assert = require('node:assert/strict');
const fs = require('node:fs');
const os = require('node:os');
const path = require('node:path');

const P = require('../src/proto/private');
const V = require('../src/proto/value');
const W = require('../src/proto/wire');
const { Identity, Role } = require('../src/proto/identity');
const { MemberList, SELF, parseReaders } = require('../src/core/members');
const { REFUSAL } = require('../src/core/kvstore');
const { StoreRefusal } = require('../src/core/refusal');
const { RestorePlans } = require('../src/core/restore');
const { healthChecks } = require('../src/core/diagnostics');
const S = require('../renderer/shared');
const { settle } = require('./settle');
const { cluster, greet, id, managed } = require('./member-cluster');

const vectors = JSON.parse(fs.readFileSync(path.join(__dirname, '../../testdata/private.json'), 'utf8'));
const bytes = (hex) => V.fromBytes(Buffer.from(hex, 'hex'));
const stored = (n, key) => n.store.store.get(key).value;
const shown = (n, key) => { const e = n.store.entry(key); return e && [e.value, e.private || '']; };
const LOCKED = ['', 'locked'];

test('private values are encrypted and read the way Go does it', () => {
  const self = new P.BoxKey(Buffer.from(vectors.reader, 'hex'));
  for (const raw of [vectors.rule, vectors.off]) {
    const r = W.decodePrivate(raw);
    assert.deepEqual([P.privateFault(r), P.privateAdmin(vectors.cluster, r), P.privateAdmin('other', r)], ['', vectors.admin, '']);
    assert.deepEqual(W.encodePrivate(r), raw);
    const keys = P.privateKeys(vectors.cluster, r, self);
    assert.deepEqual(keys.map((k) => k.id), vectors.key_ids);
    const reader = new P.PrivateReader();
    for (const k of keys) reader.add(k);
    for (const v of vectors.values) assert.equal(reader.open(vectors.cluster, v.key, v.stored), bytes(v.hex));
    assert.ok(vectors.unreadable.length);
    for (const v of vectors.unreadable) assert.equal(reader.open(vectors.cluster, v.key, v.stored), null, v.stored);
    assert.equal(reader.open('other', vectors.values[0].key, vectors.values[0].stored), null);
  }
  const rule = W.decodePrivate(vectors.rule);
  assert.deepEqual(P.privateKeys(vectors.cluster, rule, new P.BoxKey()), []);
  assert.ok(vectors.bad.length);
  for (const [i, raw] of vectors.bad.entries()) {
    const r = W.decodePrivate(raw);
    assert.ok(P.privateFault(r) || !P.privateAdmin(vectors.cluster, r), `bad rule ${i} is taken`);
  }
  const sender = new P.PrivateSender(rule.public, new P.BoxKey(Buffer.from(vectors.sender, 'hex')));
  const v = vectors.values[0];
  assert.equal(sender.seal(vectors.cluster, v.key, bytes(v.hex), Buffer.from(vectors.nonce, 'hex')), v.stored);
});

test('only readers read a private value', async (t) => {
  const { admin, b, c } = await managed(t);
  await c.set('secret/old', 'written before', 3600);
  await c.increment('secret/n', 1);
  await settle();
  const before = admin.store.entry('secret/old');
  const report = await admin.setReaders('secret/', [id(b)]);
  assert.deepEqual([report.rewritten, report.typed, report.failed], [1, 1, 0]);
  await settle(100);
  assert.deepEqual([admin, b, c].map((n) => n.members.privateHash), Array(3).fill(admin.members.privateHash));
  assert.deepEqual([shown(b, 'secret/old'), shown(c, 'secret/old')], [['written before', 'open'], LOCKED]);
  assert.equal(admin.store.entry('secret/old').expiresAt, before.expiresAt);

  // Somebody who cannot read may still write.
  for (const v of ['from c', '', bytes('ff00')]) {
    const u = await c.set('secret/new', v, 0);
    assert.ok(V.privateKeyOf(u.value));
    await settle();
    assert.deepEqual([shown(b, 'secret/new'), shown(c, 'secret/new')], [[v, 'open'], LOCKED]);
  }
  await c.set('open', 'x');
  assert.deepEqual(shown(c, 'open'), ['x', '']);
  await settle();
  // Nothing shows it by another way.
  for (const h of c.history('secret/new')) assert.deepEqual([h.value, h.private], LOCKED);
  const [row] = c.store.pageAfter({ query: 'secret/old' }).entries;
  assert.deepEqual([row.value, row.private, S.entryValue(row)], ['', 'locked', '(private: this node is not one of its readers)']);
  assert.ok(!/written before|from c/.test(c.export()));
  for (const line of [...b.activityLog, ...c.activityLog]) assert.ok(!/rezoagwe:private|from c/.test(line.text || String(line)), JSON.stringify(line));
  await c.submit('/get secret/new');
  assert.match(c.chat().at(-1).text, /not one of its readers/);
  for (const change of [() => b.increment('secret/n', 1), () => b.addElement('secret/s', 'x'), () => b.setField('secret/m', 'f', 'v')]) {
    await assert.rejects(change, (e) => e instanceof StoreRefusal && e.reason === REFUSAL.PRIVATE_TYPED);
  }
  await assert.rejects(b.setReaders('x', []), /not an administrator/);
  assert.match(S.describeSignature(c.signature('secret/new')), /Only "bob" \(\w+\) and administrators can read its values/);
  const trees = [admin, b, c].map((n) => n.store.treeNode('').hash ?? JSON.stringify(n.store.treeNode('')));
  assert.deepEqual(trees, Array(3).fill(trees[0]));
  // A value that is text to look at but no text at all is still refused.
  await assert.rejects(c.set('secret/x', '\ud800'), (e) => e.reason === REFUSAL.NOT_REPRESENTABLE);
});

test('changing who reads', async (t) => {
  const { admin, b, c } = await managed(t);
  await admin.setReaders('secret/', [id(b)]);
  await settle();
  await b.set('secret/a', 'one');
  await settle();
  const first = admin.members.privateFor('secret/a').public;
  assert.equal((await admin.setReaders('secret/', [id(b), id(c)])).rewritten, 0);
  await settle();
  assert.deepEqual(shown(c, 'secret/a'), ['one', 'open']);
  assert.equal(admin.members.privateFor('secret/a').public, first, 'a new reader needs no new key');

  // One that is a reader no more has the old key, so there is a new one.
  assert.equal((await admin.setReaders('secret/', [id(c)])).rewritten, 1);
  await settle(100);
  assert.notEqual(admin.members.privateFor('secret/a').public, first);
  assert.deepEqual([shown(b, 'secret/a'), shown(c, 'secret/a')], [LOCKED, ['one', 'open']]);

  await admin.setMember(id(c), Role.REMOVED);
  await settle();
  assert.deepEqual(admin.members.privateFor('secret/a').readers, []);
  assert.ok(!admin.members.privateFor('secret/a').boxes.some((x) => x.member === id(c)));

  await admin.submit('/private secret/ off');
  assert.match(admin.chat().at(-1).text, /not private any more: 1 value\(s\) decrypted/);
  await settle(100);
  assert.deepEqual([shown(b, 'secret/a'), stored(b, 'secret/a')], [['one', ''], 'one']);
  assert.equal((await admin.setReaders('secret/', [], true)).rewritten, 0);
  await assert.rejects(admin.setReaders('other/', [], true), /no rule/);
});

test('the longest private prefix holds, alone', async (t) => {
  const { admin, b, c } = await managed(t);
  await admin.set('s/in/x', 'v');
  await admin.setReaders('s/', [id(b)]);
  assert.equal((await admin.setReaders('s/in/', [id(c)])).rewritten, 1);
  await settle(100);
  assert.deepEqual([shown(b, 's/in/x'), shown(c, 's/in/x')], [LOCKED, ['v', 'open']]);
  assert.equal((await admin.setReaders('s/in/', [], true)).rewritten, 1);
  await settle(100);
  assert.deepEqual([shown(b, 's/in/x'), shown(c, 's/in/x')], [['v', 'open'], LOCKED]);
});

test('two administrators at once lose no value', () => {
  const [ka, kb] = [new Identity(), new Identity()];
  const lists = [ka, kb].map((k, i) => {
    const dir = fs.mkdtempSync(path.join(os.tmpdir(), 'rezoagwe-private-'));
    fs.writeFileSync(path.join(dir, 'm'), JSON.stringify({ key: k.secret, members: [] }));
    const l = new MemberList({ cluster: 'c', admins: [SELF, [kb, ka][i].member], path: path.join(dir, 'm') });
    fs.rmSync(dir, { recursive: true });
    l.cfg.path = '';
    l.learn([kb, ka][i].member, [kb, ka][i].public.toString('base64'));
    return l;
  });
  const [a, b] = lists;
  a.setReaders('s/', []);
  b.setReaders('s/', []);
  const [va, vb] = lists.map((l) => l.sealValue('s/x', 'v'));
  const [ra, rb] = lists.map((l) => l.sortedPrivate());
  a.mergePrivate(rb);
  b.mergePrivate(ra);
  // Whichever lost put its key into the rule that won.
  a.mergePrivate(b.sortedPrivate());
  b.mergePrivate(a.sortedPrivate());
  assert.equal(a.privateHash, b.privateHash);
  assert.equal(a.sortedPrivate()[0].seq, 2);
  for (const l of lists) assert.deepEqual([l.openValue('s/x', va), l.openValue('s/x', vb)], ['v', 'v']);
});

test('private rules and the keys of members are kept', (t) => {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), 'rezoagwe-private-'));
  t.after(() => fs.rmSync(dir, { recursive: true, force: true }));
  const cfg = { cluster: 'c', admins: [SELF], path: path.join(dir, 'm') };
  const a = new MemberList(cfg);
  const reader = new Identity();
  a.decide(reader.member, Role.READER);
  assert.throws(() => a.setReaders('s/', [reader.member]), /not heard/);
  assert.throws(() => a.setReaders('s/', ['f'.repeat(32)]), /no member that could read/);
  assert.throws(() => a.setReaders('é'.repeat(257), []), /512 bytes/);
  assert.equal(a.privateHash, '');
  a.learn(reader.member, reader.public.toString('base64'));
  a.setReaders('s/', [reader.member.slice(0, 8), a.self.member]);
  const value = a.sealValue('s/x', 'v');
  const again = new MemberList(cfg);
  assert.equal(again.privateHash, a.privateHash);
  assert.equal(again.openValue('s/x', value), 'v');
  assert.deepEqual(again.setReaders('t/', [reader.member]).readers, [reader.member], 'its key was forgotten');
  // A rule that could not be saved was never made.
  const hash = again.privateHash;
  again.write = () => { throw new Error('disk full'); };
  assert.throws(() => again.setReaders('s/', []), /disk full/);
  assert.deepEqual([again.privateHash, again.openValue('s/x', value)], [hash, 'v']);
  // What this node cannot read is left as it is.
  const other = new MemberList({ cluster: 'c', admins: [a.self.member] });
  other.mergePrivate(a.sortedPrivate());
  assert.deepEqual([other.openValue('s/x', value), other.sealValue('s/x', value), other.sealValue('open', value)], [null, value, value]);
  // Nobody else makes a rule, not even one that looks newer.
  const stranger = new MemberList({ cluster: 'c', admins: [SELF] });
  for (let i = 0; i < 9; i++) stranger.setReaders('s/', []);
  const known = other.privateHash;
  assert.deepEqual([other.mergePrivate(stranger.sortedPrivate()), other.privateHash], [false, known]);
  // Encrypted with a key that was replaced, a value is encrypted anew when it is written.
  a.setReaders('s/', []);
  assert.ok(!a.sealedRight('s/x', value) && a.sealedRight('s/x', a.sealValue('s/x', value)));
  assert.deepEqual([parseReaders([]), parseReaders(['off']), parseReaders(['Admins']), parseReaders(['ab', 'cd'])],
    [null, { readers: [], off: true }, { readers: [], off: false }, { readers: ['ab', 'cd'], off: false }]);
});

test('a plain value under a private prefix is reported and put right', async (t) => {
  const { admin, b, c } = await managed(t);
  await admin.setReaders('secret/', [id(b)]);
  await settle();
  c.store.privacy = null; // as a version that does not know this
  await c.set('secret/a', 'plain');
  await settle();
  const d = admin.diagnostics();
  assert.deepEqual([d.exposed, d.unprivate], [['secret/a'], []]);
  assert.ok(healthChecks(d, Date.now()).some((x) => /1 value\(s\) should be private/.test(x.title)));
  admin.peerCaps.get(c.addr).delete(W.CAP_PRIVATE);
  assert.ok(healthChecks(admin.diagnostics(), Date.now()).some((x) => /1 member\(s\) do not encrypt/.test(x.title)));
  assert.equal((await admin.setReaders('secret/', [id(b)])).rewritten, 1);
  assert.deepEqual(admin.diagnostics().exposed, []);
  assert.deepEqual(healthChecks((await cluster(t)('alone')).diagnostics(), Date.now()).filter((x) => /private/.test(x.title)), []);
});

test('restoring private values', async (t) => {
  const { admin, b } = await managed(t);
  await admin.set('secret/a', 'plain once');
  const old = JSON.parse(admin.export());
  await admin.setReaders('secret/', [id(b)]);
  const plans = new RestorePlans();
  assert.equal(plans.preview(admin, old).total, 0, 'the same value differs');
  const backup = JSON.parse(admin.export());
  for (const data of [old, backup]) {
    await admin.set('secret/a', 'changed');
    const p = plans.preview(admin, data);
    assert.deepEqual([p.total, p.items[0].current.value, p.items[0].desired.value], [1, 'changed', 'plain once']);
    assert.equal((await plans.apply(admin, p.id, ['secret/a'])).restored, 1);
    assert.ok(V.privateKeyOf(stored(admin, 'secret/a')), 'restored in plain');
    await settle();
    assert.deepEqual(shown(b, 'secret/a'), ['plain once', 'open']);
  }
  await b.members.mergePrivate([]);
  await greet(admin, b);
});
