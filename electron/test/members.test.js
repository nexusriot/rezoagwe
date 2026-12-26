'use strict';

const test = require('node:test');
const assert = require('node:assert/strict');
const fs = require('node:fs');
const os = require('node:os');
const path = require('node:path');

const { NodeEngine } = require('../src/core/node-engine');
const { MemberList, SELF, ADDR_MEMORY_MS } = require('../src/core/members');
const { healthChecks, asReport, Severity } = require('../src/core/diagnostics');
const { StoreRefusal } = require('../src/core/refusal');
const { Vault, isSealed } = require('../src/core/vault');
const { SettingsStore, DEFAULTS, sanitize, refusals, toNodeConfig, nodeNeedsRestart } = require('../src/core/settings');
const { setAsideLocked, plainLeftovers } = require('../src/core/profiles');
const { opensFile } = require('../src/core/persistence');
const { Codec, DecodeError, SEALED_MAGIC } = require('../src/proto/codec');
const { Identity, Role, chatAuthor, recordAdmin, parseMember } = require('../src/proto/identity');
const W = require('../src/proto/wire');
const S = require('../renderer/shared');
const { settle } = require('./settle');
const { cluster, greet, id, managed } = require('./member-cluster');

const { Kind } = W;
const vectors = JSON.parse(fs.readFileSync(path.join(__dirname, '..', '..', 'testdata', 'members.json'), 'utf8'));
const MEMBER_MAGIC = 0xe4;

const ALICE = 'a'.repeat(32);
const BOB = 'b'.repeat(32);

test('keys, signatures and records read the way Go writes them', () => {
  const id = new Identity(vectors.secret);
  assert.equal(id.public.toString('hex'), vectors.public);
  assert.equal(id.member, vectors.member);
  assert.equal(id.secret, vectors.secret);

  const codec = new Codec(vectors.psk, vectors.cluster, { now: () => vectors.frame.ts * 1000 });
  const f = codec.decode(Buffer.from(vectors.frame.frame, 'hex'));
  assert.deepEqual([f.member, f.kind, f.body.toString('utf8')], [vectors.member, vectors.frame.kind, vectors.frame.body]);
  assert.throws(() => codec.decode(Buffer.from(vectors.frame.forged, 'hex')), { reason: DecodeError.BAD_MAC });

  assert.equal(chatAuthor(W.decodeChatMessage(vectors.chat)), vectors.member);
  assert.equal(chatAuthor(W.decodeChatMessage({ ...vectors.chat, text: 'other' })), '');
  const [record] = W.decodeMembers({ from: 'x', records: [vectors.record] }).records;
  assert.equal(recordAdmin(vectors.cluster, record), vectors.member);
  assert.equal(recordAdmin('other', record), '');
  assert.deepEqual(W.encodeMembers({ from: 'x', records: [record] }).records[0], vectors.record);
});

test('a member id is read as somebody may have copied it', () => {
  assert.equal(parseMember('AAAA-aaaa aaaaaaaa-aaaaaaaaaaaaaaaa'), ALICE);
  for (const bad of ['', 'self', 'a'.repeat(31), 'g'.repeat(32), undefined]) assert.equal(parseMember(bad), null);
  for (const bad of ['', 'zz', '0'.repeat(64), 5, null]) assert.throws(() => new Identity(bad), /not a member key/);
});

test('peers get signed frames once they read them, and a rendezvous when there are administrators', () => {
  const identity = new Identity();
  const first = (codec, kind = Kind.HELLO) => codec.message(kind, {}).frames('p:1')[0][0];
  const open = new Codec('k', '', { identity });
  assert.equal(first(open), SEALED_MAGIC);
  open.understandsSigned('p:1');
  assert.equal(first(open), MEMBER_MAGIC);
  const strict = new Codec('k', '', { identity, alwaysSign: true });
  assert.equal(first(strict), MEMBER_MAGIC);
  assert.equal(first(open, Kind.BOOTSTRAP_REGISTER), SEALED_MAGIC, 'it may be older');
  assert.equal(first(strict, Kind.BOOTSTRAP_REGISTER), MEMBER_MAGIC);
  const m = open.message(Kind.HELLO, {});
  assert.notEqual(m.sealed().toString('hex', 5, 29), m.proven().toString('hex', 5, 29), 'one nonce for two plaintexts');
});

const list = (cfg = {}) => new MemberList({ cluster: 'c', ...cfg });

test('decisions converge in any order, and an old one does not come back', () => {
  const key = new Identity();
  const a = list({ admins: [SELF] });
  const b = list({ admins: [SELF] });
  const admins = [a.self.member, b.self.member];
  const ra = a.decide(ALICE, Role.WRITER);
  const rb = b.decide(ALICE, Role.REMOVED);
  const x = list({ admins });
  const y = list({ admins });
  x.merge([ra]); x.merge([rb]);
  y.merge([rb]); y.merge([ra]);
  assert.equal(x.role(ALICE), y.role(ALICE));
  assert.equal(x.hash, y.hash);
  const later = a.decide(ALICE, Role.READER);
  x.merge([later]);
  assert.equal(x.merge([ra, rb, later]), false);
  assert.equal(x.role(ALICE), Role.READER);

  // Only administrators are believed, and only for this cluster.
  x.merge([key.signMember('c', { ...later, role: Role.WRITER, seq: 9 }), { ...later, role: Role.WRITER, seq: 9 },
    a.self.signMember('other', { ...later, role: Role.WRITER, seq: 9 })]);
  assert.equal(x.role(ALICE), Role.READER);
  x.merge([a.self.signMember('c', { member: BOB, role: Role.ADMIN, seq: 1, at: 1 })]);
  assert.equal(x.role(BOB), '', 'a record made somebody an administrator');
  assert.throws(() => x.decide(ALICE, Role.WRITER), /not an administrator/);
  assert.throws(() => a.decide(a.self.member, Role.REMOVED), /settings/);
  assert.throws(() => a.decide(ALICE, 'owner'), /a role is/);
});

test('the file keeps the key and the list, encrypted if anything is', () => {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), 'rzg-members-'));
  const file = path.join(dir, 'node.json.members');
  const l = list({ path: file, admins: [SELF], node: 'n' });
  l.decide(ALICE, Role.WRITER);
  assert.equal(fs.statSync(file).mode & 0o777, 0o600);
  const again = (vault) => {
    const r = list({ path: file, admins: [SELF], node: 'n', vault });
    assert.deepEqual([r.self.member, r.role(ALICE), r.loadError], [l.self.member, Role.WRITER, '']);
  };
  again();
  again(new Vault('k'));
  assert.ok(isSealed(fs.readFileSync(file)));
  assert.throws(() => list({ path: file }), /encrypted/);
  assert.equal(opensFile(path.join(dir, 'node.json'), new Vault('', ['wrong'])), false);
  assert.equal(opensFile(path.join(dir, 'node.json'), new Vault('', ['k'])), true);
  again(new Vault('k'));

  // Setting locked data aside takes it along.
  assert.equal(setAsideLocked(dir, 1).length, 1);
  assert.ok(fs.existsSync(`${file}.locked-1`));

  fs.writeFileSync(file, '{');
  const fresh = list({ path: file });
  assert.ok(fresh.loadError);
  assert.notEqual(fresh.self.member, l.self.member);
  assert.equal(plainLeftovers(path.join(dir, 'node.json')).length, 1);
  fs.rmSync(dir, { recursive: true, force: true });
});

test('a failed save is made up for', () => {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), 'rzg-members-'));
  const cfg = { path: path.join(dir, 'n.members'), admins: [SELF] };
  const blocker = `${cfg.path}.tmp`; // where the file is written first
  fs.mkdirSync(blocker);
  const l = list(cfg);
  assert.ok(l.overview().saveError);
  assert.equal(l.flush(), false);
  assert.throws(() => l.decide(ALICE, Role.WRITER));
  assert.equal(l.role(ALICE), '');
  fs.rmdirSync(blocker);
  assert.equal(l.flush(), true);
  assert.equal(l.overview().saveError, '');
  assert.equal(list(cfg).self.member, l.self.member);
  fs.rmSync(dir, { recursive: true, force: true });
});

test('node ids and addresses have one owner each', () => {
  let now = 1e12;
  const l = list({ admins: [SELF], node: 'mine', now: () => now });
  assert.equal(l.claim('mine', ALICE), false);
  assert.ok(l.claim('n1', ALICE) && l.claim('n1', ALICE) && !l.claim('n1', BOB));
  l.wait({ member: BOB, node: 'n2', addr: 'h:2' });
  l.decide(BOB.slice(0, 6), Role.WRITER);
  assert.equal(l.claim('n2', ALICE), false);
  assert.ok(l.at('h:1', ALICE) && !l.at('h:1', BOB));
  now += ADDR_MEMORY_MS;
  assert.equal(l.memberAt('h:1'), '');
  assert.ok(l.at('h:1', BOB));
  assert.throws(() => l.decide('bbb', Role.READER), /at least/);
  assert.throws(() => l.decide('123456', Role.READER), /no such member/);
  for (let i = 0; i < 300; i++) l.wait({ member: String(i).padStart(32, '0'), addr: 'x' });
  assert.ok(l.waiting.size <= 128);
});

test('only approved nodes get anything', async (t) => {
  const make = cluster(t);
  const admin = await make('admin', [SELF]);
  await admin.set('secret', 's');
  const joiner = await make('joiner', [id(admin)]);
  await assert.rejects(joiner.set('k', 'v'), StoreRefusal);
  await greet(admin, joiner);
  await joiner.requestStateFromPeers();
  await admin.sendChat('private');
  await admin.set('later', 's');
  await settle();
  assert.deepEqual(admin.members.overview().waiting.map((w) => [w.member, w.nick]), [[id(joiner), 'joiner']]);
  assert.equal(joiner.store.get('secret'), undefined);
  assert.equal(joiner.store.get('later'), undefined);
  assert.ok(!joiner.chat().some((e) => e.text === 'private'));

  await admin.submit(`/approve ${id(joiner).slice(0, 8)}`);
  await settle(80);
  assert.equal(joiner.members.selfRole, Role.WRITER);
  assert.equal(joiner.store.get('secret'), 's', 'the approval brings the store');
  await joiner.set('k', 'v');
  await settle();
  assert.equal(admin.store.get('k'), 'v');
});

test('a removed node is shut out, and can come back', async (t) => {
  const { admin, b, c } = await managed(t);
  await assert.rejects(b.setMember(id(c), Role.REMOVED), /not an administrator/);
  await admin.setMember(id(c), Role.REMOVED);
  await settle();
  assert.deepEqual([admin, b].map((n) => n.peers.has(c.addr)), [false, false]);
  assert.equal(c.members.selfRole, Role.REMOVED);
  await assert.rejects(c.set('k', 'late'), /an administrator removed it/);
  await b.set('after', 'x');
  await c.requestStateFromPeers();
  await settle();
  assert.equal(admin.store.get('after'), 'x');
  assert.equal(c.store.get('after'), undefined);

  await admin.setMember(id(c), Role.WRITER);
  await greet(admin, b, c);
  await c.requestStateFromPeers();
  assert.equal(c.store.get('after'), 'x');
});

test('a read-only member reads and chats, and changes nothing', async (t) => {
  const { admin, b, c } = await managed(t);
  await admin.setMember(id(c), Role.READER);
  await settle();
  assert.equal(c.members.selfRole, Role.READER);
  for (const write of [() => c.set('k', 'v'), () => c.delete('k'), () => c.increment('n'), () => c.addElement('s', 'e'),
    () => c.compareAndDelete('k', null), () => c.importEntries('{"entries":[]}', false)]) {
    await assert.rejects(async () => write(), /read-only member/);
  }
  await c.submit('/del k');
  assert.match(c.chat().at(-1).text, /read-only member/);

  // One that writes all the same is not listened to.
  const u = c.store.write('k', 'forced');
  for (const [kind, body] of [[Kind.KV, W.encodeKVUpdate(u)], [Kind.KV_BATCH, W.encodeKVBatch({ updates: [u] })],
    [Kind.STATE_RESPONSE, W.encodeStateResponse({ kv: [u], typed: [], chat: [] })]]) {
    await c.sendFrame(b.addr, kind, c.codec.message(kind, body).proven());
  }
  // Nor is it a source for repairs.
  const answers = c.metrics.sentByKind.get(Kind.STATE_RESPONSE);
  await b.antiEntropyRound(c.addr);
  await b.requestStateFrom(c.addr);
  assert.equal(c.metrics.sentByKind.get(Kind.STATE_RESPONSE), answers);
  await b.set('still', 'read');
  await c.sendChat('hello from the reader');
  await settle(60);
  assert.equal(b.store.get('k'), undefined);
  assert.equal(c.store.get('still'), 'read');
  assert.ok(b.chat().some((e) => e.text === 'hello from the reader'));
});

test('no member passes for another', async (t) => {
  const { admin, b, c } = await managed(t);
  const send = (kind, value) => c.sendFrame(admin.addr, kind, c.codec.message(kind, value).proven());
  const line = { sender: b.addr, nick: 'bob', text: 'I resign', ts: Math.floor(Date.now() / 1000), seq: 2 ** 40, node: b.nodeId };
  await send(Kind.CHAT, W.encodeChatMessage(line));
  const signed = c.members.self.signChat(line);
  await send(Kind.CHAT, W.encodeChatMessage(signed));
  await send(Kind.DIRECT_MESSAGE, W.encodeChatMessage(signed));
  await send(Kind.KV, { action: 'set', key: 'k', value: 'forged', version: { counter: 9999, node: b.nodeId } });
  await send(Kind.HELLO, W.encodeHello({ from: c.addr, id: b.nodeId, nick: 'bob' }));
  await send(Kind.GOODBYE, W.encodeGoodbye({ from: b.addr }));
  await send(Kind.GOODBYE, { from: b.addr, sender: 5 });
  await settle();
  assert.ok(!admin.chat().some((e) => e.text === 'I resign'));
  assert.equal(admin.store.get('k'), undefined);
  assert.ok(admin.peers.has(b.addr));
  assert.equal(admin.metrics.memberImpostors, 5);

  // The real one, through somebody else.
  const real = b.members.self.signChat(line);
  await send(Kind.CHAT, W.encodeChatMessage({ ...real, text: 'changed on the way' }));
  await send(Kind.CHAT, W.encodeChatMessage(real));
  await settle();
  assert.deepEqual(admin.chat().filter((e) => e.sender === b.addr).map((e) => e.text), ['I resign']);
});

test('the pre-shared key alone gets nobody in', async (t) => {
  const { make, admin } = await managed(t);
  const stranger = await make('stranger');
  stranger.addPeer(admin.addr);
  await stranger.set('k', 'v');
  await stranger.helloAllPeers();
  await settle();
  await stranger.helloAllPeers();
  await settle();
  assert.ok(admin.members.waiting.has(id(stranger)));
  assert.equal(stranger.members.overview().invited, id(admin));
  assert.equal(admin.store.get('k'), undefined);
  assert.ok(!admin.peers.has(stranger.addr));
  const own = stranger.members.self.signMember('test', { member: id(stranger), role: Role.WRITER, seq: 9, at: 1 });
  await stranger.send(admin.addr, Kind.MEMBERS, W.encodeMembers({ from: stranger.addr, records: [own] }));
  await settle();
  assert.ok(!admin.members.belongs(id(stranger)));
});

test('a cluster without administrators goes on as it was', async (t) => {
  const make = cluster(t);
  const a = await make('a');
  const b = await make('b');
  await greet(a, b);
  await a.set('k', 'v');
  await settle();
  assert.equal(b.store.get('k'), 'v');
  assert.equal(b.members.memberAt(a.addr), id(a));
});

test('a node that cannot tell its administrators does not start', async (t) => {
  const make = cluster(t);
  await assert.rejects(make('x', ['nonsense']), /32 hexadecimal digits/);
  await assert.rejects(make('x', [SELF], { allowUnencrypted: true }), /exclude each other/);
});

test('administrators in the settings', () => {
  const s = sanitize({ ...DEFAULTS, admins: ` Self , ${ALICE.toUpperCase()}` });
  assert.equal(s.admins, `self, ${ALICE}`);
  assert.deepEqual(toNodeConfig(s).admins, ['self', ALICE]);
  assert.ok(nodeNeedsRestart(sanitize(DEFAULTS), s));
  const typo = { ...s, admins: 'abc' };
  assert.equal(sanitize(typo, s).admins, s.admins, 'a typo must not turn the checks off');
  assert.match(refusals(typo, s).join(), /administrators/);
  assert.equal(sanitize({ ...s, admins: '' }, s).admins, '');
  assert.ok(SettingsStore);
});

test('the health checks explain membership', async (t) => {
  const { admin, b } = await managed(t);
  const titles = (d) => healthChecks(d, Date.now()).filter((c) => c.severity !== Severity.OK).map((c) => c.title).join('\n');
  const d = b.diagnostics();
  assert.doesNotMatch(titles(d), /approve|join|member/);
  assert.match(asReport(d, Date.now()), new RegExp(`members +3 member\\(s\\), 0 waiting; this node: writer, ${id(b)}`));
  const having = (members, rest = {}) => titles({ ...d, ...rest, members: { ...d.members, ...members } });
  assert.match(having({ role: '' }), /waiting to be approved/);
  assert.match(having({ role: Role.REMOVED }), /removed this node/);
  assert.match(having({ role: Role.READER }), /read-only/);
  assert.match(having({ managed: false, invited: ALICE }), /does not know them/);
  assert.match(having({ loadError: 'damaged' }), /could not be read/);
  assert.match(having({ saveError: 'full' }), /not saved/);
  assert.match(having({ waiting: [{ member: ALICE, nick: 'n', addr: 'a:1' }] }), /1 node\(s\) ask to join/);
  assert.match(having({}, { unchecking: ['a:1'] }), /check nobody/);
  admin.peerLists.set(b.addr, '');
  assert.deepEqual(admin.unchecking(), [b.addr]);
  for (const role of ['', 'admin', 'writer', 'reader', 'removed']) assert.ok(S.describeMembers({ managed: true, role })[0]);
  assert.match(S.describeMembers({ managed: false })[0], /everybody/);
});
