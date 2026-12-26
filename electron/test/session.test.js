'use strict';

const test = require('node:test');
const assert = require('node:assert/strict');
const fs = require('node:fs');
const path = require('node:path');

const { Codec, DecodeError, SEALED_MAGIC, SESSION_MAGIC } = require('../src/proto/codec');
const { TemporaryKey, SESSION_LIFE_MS, SESSION_GRACE_MS, SESSION_MEMORY_MS } = require('../src/proto/session');
const { Identity } = require('../src/proto/identity');
const W = require('../src/proto/wire');
const { settle } = require('./settle');
const { cluster, greet } = require('./member-cluster');

const { Kind } = W;
const vector = JSON.parse(fs.readFileSync(path.join(__dirname, '../../testdata/session.json'), 'utf8'));
const hex = (s) => Buffer.from(s, 'hex');

test('frames under temporary keys match the ones Go makes', () => {
  const now = () => vector.ts * 1000;
  const from = new Codec(vector.psk, vector.cluster, { now });
  const to = new Codec('other', vector.cluster, { accept: [vector.psk], now });
  from.sessions.current = new TemporaryKey(Infinity, hex(vector.sender));
  to.sessions.current = new TemporaryKey(Infinity, hex(vector.receiver));
  const made = from.sealSession(from.keys[0], to.sessions.current.public, 0, hex(vector.nonce), [from.header(vector.kind), Buffer.from(vector.body)]);
  assert.equal(made.toString('hex'), vector.frame);
  for (const [frame, member] of [[vector.frame, ''], [vector.signed, vector.member]]) {
    const f = to.decode(hex(frame));
    assert.deepEqual([f.kind, f.body.toString(), f.member, f.encrypted], [vector.kind, vector.body, member, true]);
  }
});

/** Two codecs that have met, and the clock they share. */
function pair(opts = {}) {
  const clock = { now: 1767225600_000 };
  const make = (psk) => new Codec(psk, 'c', { now: () => clock.now, ...opts });
  const [a, b] = [make('k'), make('k')];
  meet(a, b);
  return { a, b, clock, make };
}

function meet(a, b) {
  a.learnSession('b', b.sessionKey());
  b.learnSession('a', a.sessionKey());
}

const frame = (c, to, kind = Kind.KV, v = { key: 'k' }) => {
  const frames = c.message(kind, v).frames(to);
  assert.equal(frames.length, 1);
  return frames[0];
};

test('recorded packets stay closed once the keys are gone, even to whoever has the pre-shared key', () => {
  const { a, b, clock, make } = pair();
  const recorded = frame(a, 'b');
  assert.equal(recorded[0], SESSION_MAGIC);
  assert.throws(() => make('k').decode(recorded), { reason: DecodeError.OLD_SESSION });

  // A key change loses nothing on the way.
  clock.now += SESSION_LIFE_MS - 1000;
  meet(a, b);
  clock.now += 2000;
  const { public: old } = b.sessions.last || b.sessions.current;
  assert.ok(!b.sessions.own().public.equals(old));
  assert.equal(b.decode(frame(a, 'b')).kind, Kind.KV);
  meet(a, b);
  assert.equal(b.decode(frame(a, 'b')).kind, Kind.KV);

  clock.now += SESSION_GRACE_MS;
  assert.throws(() => b.decode(recorded), { reason: DecodeError.OLD_SESSION });
  assert.equal(b.sessions.last, null);
  assert.ok(SESSION_MEMORY_MS + 30_000 <= SESSION_GRACE_MS, 'a key is used for longer than it is opened');
});

test('what goes under temporary keys, and to whom', () => {
  const { a, b, clock } = pair();
  for (const kind of [Kind.HELLO, Kind.GOODBYE, Kind.MEMBERS, Kind.STATE_REQUEST, Kind.BOOTSTRAP_REGISTER]) {
    assert.equal(frame(a, 'b', kind)[0], SEALED_MAGIC, W.kindName(kind));
  }
  for (const kind of [Kind.KV, Kind.CHAT, Kind.STATE_RESPONSE, Kind.TREE, Kind.CONFIRM, Kind.PEER_GOSSIP, Kind.DIRECT_MESSAGE]) {
    assert.equal(frame(a, 'b', kind)[0], SESSION_MAGIC, W.kindName(kind));
  }
  assert.equal(frame(a, 'stranger')[0], SEALED_MAGIC);
  a.heard('b', { encrypted: true });
  assert.deepEqual(a.linkStates().map((l) => l.temporary), [true]);
  clock.now += SESSION_MEMORY_MS;
  assert.equal(frame(a, 'b')[0], SEALED_MAGIC, 'an old key was used');
  meet(a, b);
  assert.equal(a.learnSession('b', b.sessionKey()), false);
  a.learnSession('b', ''); // it went back to an older version
  assert.equal(frame(a, 'b')[0], SEALED_MAGIC);
  // A key that is no point of the curve is no reason to send nothing.
  a.learnSession('b', Buffer.alloc(64, 1).toString('base64'));
  assert.equal(frame(a, 'b')[0], SEALED_MAGIC);
});

test('an answer uses the key of the request', () => {
  const { a, b, make } = pair();
  const f = b.decode(frame(a, 'b', Kind.FINGERPRINT));
  b.learnSession('a', '');
  const answer = b.message(Kind.FINGERPRINT_REPLY, {}).reply(f);
  assert.equal(answer[0], SESSION_MAGIC);
  assert.equal(a.decode(answer).kind, Kind.FINGERPRINT_REPLY);

  const stranger = make('k');
  const req = b.decode(frame(stranger, 'b', Kind.STATE_REQUEST, { session: stranger.sessionKey() }));
  b.answerTo(req, stranger.sessionKey());
  const state = b.message(Kind.STATE_RESPONSE, {}).reply(req);
  assert.equal(state[0], SESSION_MAGIC);
  assert.equal(stranger.decode(state).kind, Kind.STATE_RESPONSE);
  const plain = b.decode(frame(stranger, 'b', Kind.STATE_REQUEST));
  for (const bad of ['', 'nonsense', Buffer.alloc(64, 1).toString('base64')]) b.answerTo(plain, bad);
  assert.equal(b.message(Kind.STATE_RESPONSE, {}).reply(plain)[0], SEALED_MAGIC);
});

test('frames under temporary keys that are not genuine are refused', () => {
  const { a, b, make } = pair({ identity: new Identity(), alwaysSign: true });
  const good = frame(a, 'b');
  for (let i = 0; i < good.length; i++) {
    const bad = Buffer.from(good);
    bad[i] ^= 1;
    assert.throws(() => b.decode(bad), `byte ${i} can be changed`);
    assert.throws(() => b.decode(good.subarray(0, i)), `${i} bytes of it were opened`);
  }
  assert.equal(b.sessions.current.opens.size, 0, 'a key nobody proved to have was remembered');
  assert.ok(b.decode(good).member);
  assert.throws(() => b.decode(good), { reason: DecodeError.REPLAY });
  const outsider = make('guess'); // the public keys are in the open
  outsider.learnSession('b', b.sessionKey());
  assert.throws(() => b.decode(frame(outsider, 'b')), { reason: DecodeError.BAD_MAC });
  // A frame that says it is signed has to be, and there are two forms.
  for (const form of [1, 2]) {
    const pkt = a.sealSession(a.keys[0], b.sessions.own().public, form, Buffer.alloc(24), [a.header(Kind.KV), Buffer.alloc(200)]);
    assert.throws(() => b.decode(pkt), `form ${form}`);
  }
});

test('nodes use temporary keys once they met, and find each other again after a restart', async (t) => {
  const make = cluster(t);
  const a = await make('a');
  const b = await make('b');
  await greet(a, b);
  assert.deepEqual([a, b].map((n) => n.codec.linkStates()[0].temporary), [true, true]);
  assert.equal(a.codec.message(Kind.KV, {}).frames(b.addr)[0][0], SESSION_MAGIC);
  await a.set('k', 'v');
  await settle();
  assert.equal(b.store.get('k'), 'v');

  const { sessions } = b.codec;
  [sessions.current, sessions.last] = [null, null]; // as a restart does
  sessions.peers.clear();
  await a.set('k', 'lost on the way');
  await settle();
  assert.equal(b.metrics.oldSessionDrops, 1);
  assert.equal(b.metrics.authFailures, 0, 'an old temporary key was taken for a wrong pre-shared one');
  await b.helloAllPeers();
  await settle();
  assert.equal(b.codec.message(Kind.KV, {}).frames(a.addr)[0][0], SESSION_MAGIC, 'a new key was not answered with its own');
  await a.set('k', 'w');
  await settle();
  assert.equal(b.store.get('k'), 'w');

  // One that says goodbye may be back before its next greeting is read.
  await b.send(a.addr, Kind.GOODBYE, W.encodeGoodbye({ from: b.addr }));
  await settle();
  assert.notEqual(a.codec.message(Kind.KV, {}).frames(b.addr)[0][0], SESSION_MAGIC);
});
