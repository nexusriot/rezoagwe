'use strict';

const test = require('node:test');
const assert = require('node:assert/strict');
const crypto = require('node:crypto');
const fs = require('node:fs');
const os = require('node:os');
const path = require('node:path');

const { NodeEngine } = require('../src/core/node-engine');
const { BootstrapServer } = require('../src/core/bootstrap-server');
const { MemberList, SELF } = require('../src/core/members');
const { Runtime } = require('../src/core/runtime');
const { healthChecks } = require('../src/core/diagnostics');
const { MemNetwork } = require('../src/net/mem');
const { Codec, frameKey } = require('../src/proto/codec');
const { invitationCode, parseInvitation, inviteKey } = require('../src/proto/invite');
const { qrRows } = require('../src/proto/qr');
const { Identity, Role, keyAdmin } = require('../src/proto/identity');
const W = require('../src/proto/wire');
const { cluster, greet, id, managed } = require('./member-cluster');
const { settle } = require('./settle');

const V = JSON.parse(fs.readFileSync(path.join(__dirname, '..', '..', 'testdata', 'joining.json'), 'utf8'));

test('invitation codes, key records and QR codes are those of Go', () => {
  for (const c of V.codes) {
    const want = { cluster: c.cluster, admin: c.admin, addrs: c.addrs, secret: Buffer.from(c.secret, 'hex'), expires: c.expires };
    assert.equal(invitationCode(want), c.code);
    assert.deepEqual(parseInvitation(`\n REZOAGWE://${c.code.slice(9, 40)}\n  ${c.code.slice(40)} `), want);
    assert.equal(inviteKey(want.secret, c.cluster).toString('hex'), c.key);
  }
  for (const b of V.broken) assert.throws(() => parseInvitation(b), /invitation/, b);

  const c = V.codes[V.frame.code];
  const codec = new Codec('', c.cluster, { key: Buffer.from(c.key, 'hex'), now: () => V.frame.ts * 1000 });
  const raw = Buffer.from(V.frame.frame, 'hex');
  const f = codec.decode(raw);
  assert.deepEqual([f.kind, f.member, f.body.toString()], [W.Kind.JOIN, V.frame.member, V.frame.body]);
  assert.equal(frameKey(raw), c.key_id);

  const { record, cluster: name, admin } = V.record;
  assert.equal(keyAdmin(name, record), admin);
  for (const change of [{ seq: 4 }, { key: 'x' }, { at: 1 }]) assert.equal(keyAdmin(name, { ...record, ...change }), '');
  assert.equal(keyAdmin('another', record), '');

  for (const q of V.qr) {
    const rows = qrRows(q.text);
    assert.equal(rows.length, q.size);
    assert.equal(crypto.createHash('sha256').update(rows.join('\n')).digest('hex'), q.sha256);
  }
  assert.equal(qrRows('x'.repeat(667)), null);
});

const temp = (t) => {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), 'rezoagwe-join-'));
  t.after(() => fs.rmSync(dir, { recursive: true, force: true }));
  return dir;
};

const QUIET = { gossipIntervalMs: 3_600_000, heartbeatIntervalMs: 3_600_000, evictThresholdMs: 3_600_000, sweepIntervalMs: 3_600_000 };

function world(t) {
  const net = new MemNetwork();
  const dir = temp(t);
  const running = [];
  t.after(async () => { for (const n of running) await n.stop(); });
  const node = (port, config = {}) => new NodeEngine(
    { advertiseHost: '127.0.0.1', port, nick: `n${port}`, cluster: 'home', ...QUIET, ...config },
    path.join(dir, `${port}.json`), { listen: async () => net.attach(`127.0.0.1:${port}`) },
  );
  const start = async (n) => { running.push(n); await n.start(); await n.joining; return n; };
  return { net, dir, node, start };
}

const until = async (what, check) => {
  for (let i = 0; i < 300; i++) {
    if (check()) return;
    await settle(10);
  }
  assert.fail(`timed out waiting for ${what}`);
};

test('an invitation is all a device needs, and it works once', async (t) => {
  const { node, start } = world(t);
  const admin = await start(node(1, { psk: 'k', admins: [SELF] }));
  await admin.set('a', '1');
  const made = admin.invite({ role: Role.READER });
  assert.equal(made.qr.length, qrRows(made.code).length);
  assert.ok(!JSON.stringify(admin.membersOverview()).includes(made.code), 'its code is shown again');
  const v = parseInvitation(made.code);

  let b = node(2);
  await b.useInvitation(v);
  await start(b);
  await until('the store', () => b.store.get('a') === '1');
  assert.equal(b.members.selfRole, Role.READER);
  assert.equal(b.codec.fingerprint, admin.codec.fingerprint);
  assert.deepEqual([made.id, id(b)], [admin.members.overview().invites[0].id, admin.members.overview().invites[0].member]);
  await b.stop();

  // Started again it needs neither the code nor a key, and the code does no harm.
  b = node(2);
  await b.useInvitation({ ...v, expires: 1 });
  await start(b);
  assert.equal(b.members.selfRole, Role.READER);
  assert.ok(b.peers.has(admin.addr), 'without a rendezvous it does not find the cluster again');

  const other = node(3);
  await assert.rejects(other.useInvitation(v), /used already, by another device/);
  assert.equal(other.members.joined, null);
  const cancelled = admin.invite();
  admin.cancelInvite(cancelled.id);
  await assert.rejects(other.useInvitation(parseInvitation(cancelled.code)), /gave no answer/);
  await assert.rejects(other.useInvitation({ ...parseInvitation(admin.invite().code), admin: '0'.repeat(32) }), /not from the administrator/);
  await assert.rejects(other.useInvitation(parseInvitation(admin.invite({ role: Role.RENDEZVOUS }).code)), /for a rendezvous/);
  const now = admin.now;
  const late = parseInvitation(admin.invite({ seconds: 1 }).code);
  admin.members.now = () => now() + 5000;
  await assert.rejects(other.useInvitation({ ...late, expires: late.expires + 1000 }), /expired/);
  admin.members.now = now;
  assert.throws(() => b.invite(), /not an administrator/);
  await assert.rejects(b.changeKey(), /not an administrator/);

  // A removed device needs a new code, and that one counts although it had one before.
  await admin.removeMember(id(b), true);
  await until('it to hear that', () => b.members.selfRole === Role.REMOVED);
  await b.stop();
  b = node(2);
  await b.useInvitation(v);
  assert.equal(b.members.selfRole, Role.REMOVED);
  await b.useInvitation(parseInvitation(admin.invite().code));
  await start(b);
  assert.equal(b.members.selfRole, Role.WRITER);
  assert.equal(b.codec.fingerprint, admin.codec.fingerprint);
});

test('a removal outlasts an older invitation', () => {
  let now = 1e9;
  const l = new MemberList({ cluster: 'c', psk: 'k', admins: [SELF], now: () => now });
  const device = 'a'.repeat(32);
  const first = l.invite();
  now += 1000;
  l.decide(device, Role.REMOVED);
  assert.throws(() => l.redeem(first.id, device, W.decodeJoin('{}')), /was removed after/);
  now += 1000;
  assert.equal(l.redeem(l.invite().id, device, W.decodeJoin('{}')).role, Role.WRITER);
});

test('a greeting reaches whoever missed a change of the key', () => {
  const c = new Codec('k', 'c');
  const behind = new Codec('k', 'c');
  c.setKeys('new', ['k'], ['accepted']);
  const frames = (kind) => c.message(kind, {}).frames('p:1');
  assert.equal(frames(W.Kind.HELLO).length, 2);
  behind.decode(frames(W.Kind.HELLO)[1]);
  assert.equal(frames(W.Kind.KV).length, 1);
  c.heard('p:1', c.decode(behind.message(W.Kind.HELLO, {}).frames('c:1')[0]));
  for (const kind of [W.Kind.HELLO, W.Kind.KV]) {
    assert.equal(frames(kind).length, 1);
    behind.decode(frames(kind)[0]);
  }
});

test('whoever finds the code later cannot read a recorded answer', () => {
  const admin = new MemberList({ cluster: 'c', psk: 'k', admins: [SELF] });
  const { secret } = admin.invite();
  const key = inviteKey(secret, 'c');
  const guest = new Codec('', 'c', { key, identity: new Identity(), alwaysSign: true });
  const ask = (session) => guest.message(W.Kind.JOIN, W.encodeJoin({ session })).proven();
  assert.throws(() => admin.answerInvitation(ask(''), { seeds: [], peers: [] }), /not a request/);
  const { answer } = admin.answerInvitation(ask(guest.sessionKey()), { seeds: [], peers: [] });
  assert.throws(() => new Codec('', 'c', { key }).decode(answer));
  assert.equal(W.decodeJoined(guest.decodeJSON(answer).body).first, 'k');
});

test('changing the key interrupts nothing, and a removed member does not get it', async (t) => {
  const { make, admin, b, c } = await managed(t);
  const drops = () => [admin, b, c].map((n) => [n.metrics.authFailures, n.metrics.memberDrops]);
  const before = drops();
  let writes = 0;
  let going = true;
  const writer = (async () => {
    while (going) {
      await b.set('k', String(++writes));
      await b.sendChat(`line ${writes}`);
      await settle(5);
    }
  })();
  const old = admin.codec.fingerprint;
  await admin.changeKey();
  await until('the key everywhere', () => [b, c].every((n) => n.codec.fingerprint === admin.codec.fingerprint));
  assert.notEqual(admin.codec.fingerprint, old);
  await greet(admin, b, c);
  going = false;
  await writer;
  await settle(30);
  assert.equal(c.store.get('k'), String(writes));
  assert.equal(c.chat().filter((e) => e.text.startsWith('line ')).length, writes);
  assert.deepEqual(drops(), before);
  assert.deepEqual(admin.keyStatus().behind, []);

  const known = c.codec.fingerprint;
  await admin.removeMember(id(c), true);
  await until('b to have the next key', () => b.codec.fingerprint === admin.codec.fingerprint);
  c.addPeer(admin.addr);
  c.addPeer(b.addr);
  await c.helloAllPeers();
  await settle(50);
  assert.equal(c.codec.fingerprint, known, 'a removed member was given the new key');
  assert.equal(c.members.selfRole, Role.REMOVED);

  // Nor is the key it knows an introduction for somebody else.
  const thief = await make('thief', [id(admin)], { psk: 'k' });
  await greet(thief, admin);
  assert.deepEqual(admin.members.overview().waiting, []);
  // A key somebody else signed is none.
  assert.equal(b.members.mergeKeys([b.members.self.signKey('test', { seq: 99, key: 'mine', at: 1 })]), false);
});

test('a member that was away for several changes is given the key when it returns', async (t) => {
  const { node, start } = world(t);
  const admin = await start(node(1, { psk: 'k', admins: [SELF] }));
  let b = node(2);
  await b.useInvitation(parseInvitation(admin.invite().code));
  await start(b);
  await until('a peer', () => admin.peers.has(b.addr));
  await b.stop();
  for (let i = 0; i < 4; i++) await admin.changeKey();
  assert.deepEqual(admin.keyStatus().away, ['n2']);
  await admin.set('since', 'v');
  b = await start(node(2));
  await until('the key', () => b.codec.fingerprint === admin.codec.fingerprint);
  await until('what it missed', () => b.store.get('since') === 'v');

  const want = admin.codec.fingerprint;
  await admin.stop();
  assert.equal(node(1, { psk: 'k', admins: [SELF] }).codec.fingerprint, want, 'after a restart it uses the first key');
  const byHand = node(1, { psk: 'by hand', admins: [SELF] });
  assert.deepEqual([byHand.members.keys.current, byHand.members.keys.seq], ['by hand', 0]);
});

test('a rendezvous only for members', async (t) => {
  const { net, dir, node, start } = world(t);
  const seeds = ['127.0.0.1:9'];
  const admin = await start(node(1, { psk: 'k', admins: [SELF], seeds }));
  const server = new BootstrapServer({ port: 9, psk: 'k', cluster: 'home', membersOnly: true, admins: [id(admin)] },
    path.join(dir, 'roster.json'), { listen: async () => net.attach(seeds[0]) });
  await server.start();
  t.after(() => server.stop());
  await admin.join();
  await until('it to ask', () => admin.members.overview().waiting.some((w) => w.rendezvous));
  const r = await admin.setMember(server.members.self.member, Role.WRITER);
  assert.equal(r.role, Role.RENDEZVOUS, 'it became a member that is sent data');
  await until('it to know', () => server.members.selfRole === Role.RENDEZVOUS);

  const stranger = await start(node(2, { psk: 'k', admins: [id(admin)], seeds }));
  assert.equal(stranger.rosterRefused, 'waiting');
  await until('the request', () => admin.members.overview().waiting.some((w) => w.member === id(stranger)));
  assert.deepEqual(server.roster().map((n) => n.addr), [admin.addr]);
  const outsider = await start(node(3, { psk: 'k', seeds }));
  assert.equal(outsider.rosterRefused, 'unsigned');
  assert.equal(outsider.peers.size, 0);
  assert.ok(healthChecks(outsider.diagnostics(), Date.now()).some((c) => c.title.includes('only serves members')));

  await admin.changeKey();
  await until('the key', () => server.codec.fingerprint === admin.codec.fingerprint);
  await admin.registerWithBootstrap();
  await until('the word of it', () => !admin.keyStatus().behind.some((x) => x.rendezvous));
  await stranger.discoverFromBootstrap();
  assert.equal(stranger.rosterRefused, 'waiting');

  // It can be removed as well, and does not get what comes after.
  await admin.removeMember(server.members.self.member, true);
  await until('it to know', () => server.members.selfRole === Role.REMOVED);
  await admin.registerWithBootstrap();
  await settle(50);
  assert.notEqual(server.codec.fingerprint, admin.codec.fingerprint, 'a removed rendezvous was given the new key');

  const open = new BootstrapServer({ membersOnly: true, admins: [] }, null, { listen: async () => net.attach('127.0.0.1:8') });
  await assert.rejects(open.start(), /no administrator/);
});

test('a replaced key introduces no rendezvous', async (t) => {
  const { net, dir, node, start } = world(t);
  const admin = await start(node(1, { psk: 'k', admins: [SELF], seeds: ['127.0.0.1:9'] }));
  await admin.changeKey();
  const server = new BootstrapServer({ port: 9, psk: 'k', cluster: 'home', membersOnly: true, admins: [id(admin)] },
    path.join(dir, 'roster.json'), { listen: async () => net.attach('127.0.0.1:9') });
  await server.start();
  t.after(() => server.stop());
  await admin.registerWithBootstrap();
  await until('the two to be in touch', () => admin.members.memberAt('127.0.0.1:9') === server.members.self.member);
  await settle(20);
  assert.deepEqual(admin.members.overview().waiting, []);
});

test('the code of an invitation stays out of the chat, which other members are given', async (t) => {
  const make = cluster(t);
  const admin = await make('admin', [SELF]);
  await admin.submit('/Invite reader');
  const code = admin.activity().map((a) => /rezoagwe:\S+/.exec(typeof a === 'string' ? a : a.text)).find(Boolean);
  assert.equal(parseInvitation(code[0]).admin, id(admin));
  assert.ok(!JSON.stringify(admin.chat()).includes('rezoagwe:'));
  const said = async (line) => {
    const n = admin.chat().length;
    await admin.submit(line);
    return admin.chat().slice(n).map((e) => e.text).join('\n');
  };
  assert.match(await said('/invites'), /open until/);
  assert.match(await said('/invite nobody'), /nothing was changed/);
  assert.match(await said('/uninvite x'), /nothing was changed/);
  assert.match(await said('/key'), /never changed/);
  assert.match(await said('/changekey'), /change 1[\s\S]*every member has it/);
  assert.match(await said('/remove abcdef writer'), /usage/);
});

test('the app joins with a code, and keeps its settings when that fails', async (t) => {
  const { net, node, start } = world(t);
  const admin = await start(node(1, { psk: 'k', admins: [SELF], seeds: [':9999'] }));
  const root = temp(t);
  const secrets = { encrypt: (s) => Buffer.from(s).toString('base64'), decrypt: (s) => Buffer.from(s, 'base64').toString() };
  const app = new Runtime(root, { secrets, listen: async (port) => net.attach(`127.0.0.1:${port}`) });
  t.after(() => app.shutdown());
  await app.applySettings({ port: 5, advertiseHost: '127.0.0.1', psk: 'mine', cluster: 'before' });
  app.engine.store.write('own', '1');
  const before = app.settings;
  await app.startNode();

  assert.throws(() => app.useInvitation('nonsense'), /not a complete invitation/);
  const bad = admin.invite();
  admin.cancelInvite(bad.id);
  await assert.rejects(app.useInvitation(bad.code), /gave no answer/);
  assert.deepEqual(app.settings, before);
  assert.ok(app.engine.isRunning, 'the node stays stopped after a code that did not work');

  const { code } = admin.invite();
  assert.equal(app.previewInvitation(code).cluster, 'home');
  await app.useInvitation(code);
  assert.deepEqual([app.settings.cluster, app.settings.psk, app.settings.admins, app.settings.seeds], ['home', 'k', id(admin), '127.0.0.1:9999']);
  assert.ok(app.engine.isRunning);
  assert.equal(app.engine.members.selfRole, Role.WRITER);
  assert.equal(app.engine.store.get('own'), undefined);
  await until('a peer', () => app.engine.peers.has(admin.addr));

  let told = null;
  app.on('settings', (s) => { told = s; });
  await admin.changeKey();
  await until('the settings to have the key', () => app.settings.psk === admin.members.keys.current);
  assert.equal(told.psk, app.settings.psk);
  await app.applySettings({ tombstoneTtlSec: 60 }); // restarts the node
  assert.equal(app.engine.codec.fingerprint, admin.codec.fingerprint);
  assert.equal(app.engine.members.keys.seq, 1, 'the change was forgotten');
  await app.applySettings({ cluster: 'before' });
  assert.equal(app.engine.store.get('own'), '1');
});
