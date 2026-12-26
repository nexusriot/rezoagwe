'use strict';

const test = require('node:test');
const assert = require('node:assert/strict');

const { Codec, DecodeError, deriveKey, keyFingerprint, SEALED_OVERHEAD, SEALED_MAGIC, frameWith } = require('../src/proto/codec');
const { Kind } = require('../src/proto/wire');

const rejects = (t, expected, fn) => {
  try {
    fn();
    assert.fail(`expected ${expected}`);
  } catch (e) {
    assert.equal(e.reason, expected);
  }
};

test('an empty cluster name falls back to the default, as Go does', () => {
  assert.deepEqual(deriveKey('k', ''), deriveKey('k', 'rezoagwe'));
});

test('what this app encodes is what Go expects to read', () => {
  const { encodeKVUpdate, version } = require('../src/proto/wire');
  const body = JSON.stringify(encodeKVUpdate({
    action: 'set', key: 'colour', value: 'blue', version: version(7, 'go-node'),
  }));
  assert.equal(body, '{"action":"set","key":"colour","value":"blue","version":{"counter":7,"node":"go-node"}}');
  const frame = new Codec('s3cret', 'prod').encode(Kind.KV, JSON.parse(body));
  assert.equal(frame.length, SEALED_OVERHEAD + Buffer.byteLength(body));
  assert.equal(frame.includes('colour'), false, 'the packet can be read on the network');
});

test('a frame round-trips through a second codec with the same key', () => {
  const frame = new Codec('secret', 'prod').encode(Kind.HELLO, { from: ':3137', nick: 'desktop' });
  const decoded = new Codec('secret', 'prod').decodeJSON(frame);
  assert.equal(decoded.kind, Kind.HELLO);
  assert.equal(decoded.body.nick, 'desktop');
});

test('a different pre-shared key is rejected', () => {
  const frame = new Codec('secret', 'prod').encode(Kind.HELLO, { from: ':1' });
  rejects(assert, DecodeError.BAD_MAC, () => new Codec('other', 'prod').decode(frame));
});

test('two clusters on one network stay apart even with no key', () => {
  const frame = new Codec('', 'alpha').encode(Kind.HELLO, { from: ':1' });
  rejects(assert, DecodeError.BAD_MAC, () => new Codec('', 'beta').decode(frame));
  new Codec('', 'alpha').decode(frame); // the same cluster still works
});

test('tampering with a byte is detected', () => {
  const frame = new Codec('secret', 'prod').encode(Kind.HELLO, { from: ':1' });
  frame[frame.length - 1] ^= 0xff;
  rejects(assert, DecodeError.BAD_MAC, () => new Codec('secret', 'prod').decode(frame));
});

test('a replayed nonce is refused the second time', () => {
  const receiver = new Codec('secret', 'prod');
  const frame = new Codec('secret', 'prod').encode(Kind.HELLO, { from: ':1' });
  receiver.decode(frame);
  rejects(assert, DecodeError.REPLAY, () => receiver.decode(frame));
});

test('a stale timestamp is refused', () => {
  const past = Date.now() - 10 * 60 * 1000;
  const frame = new Codec('secret', 'prod', { now: () => past }).encode(Kind.HELLO, { from: ':1' });
  rejects(assert, DecodeError.CLOCK_SKEW, () => new Codec('secret', 'prod').decode(frame));
});

test('a frame from the future is refused too', () => {
  const future = Date.now() + 10 * 60 * 1000;
  const frame = new Codec('secret', 'prod', { now: () => future }).encode(Kind.HELLO, { from: ':1' });
  rejects(assert, DecodeError.CLOCK_SKEW, () => new Codec('secret', 'prod').decode(frame));
});

test('a frame shorter than the header is refused', () => {
  rejects(assert, DecodeError.SHORT_FRAME, () => new Codec('', '').decode(Buffer.from([1, 2, 3])));
});

test('the replay cache is pruned rather than grown forever', () => {
  let now = 1_000_000;
  const codec = new Codec('k', 'c', { now: () => now });
  for (let i = 0; i < 5; i++) {
    codec.decode(new Codec('k', 'c', { now: () => now }).encode(Kind.HELLO, { from: `:${i}` }));
  }
  assert.equal(codec.seen.size, 5);
  // Past twice the skew a nonce can never be accepted again on timestamp
  // grounds, so keeping it would only cost memory.
  now += 5 * 60 * 1000;
  codec.decode(new Codec('k', 'c', { now: () => now }).encode(Kind.HELLO, { from: ':late' }));
  assert.equal(codec.seen.size, 1);
});

// The fingerprint is the one thing two machines that cannot talk are told to
// compare, and the Go node, this client and the Android app all print it, so it
// has to be the same function in all three. It was not: this port and the
// Android one printed the first four bytes of the framing key while Go printed
// a digest of it, and a desktop and a Go node holding the *same* key reported a
// mismatch. The vector this test used to pin — '557630ce' — was that key
// prefix, so the test asserted the bug, under a name that described the fix.
test('the key fingerprint matches the Go node', () => {
  assert.equal(keyFingerprint('', 'rezoagwe'), '4501509b');
  assert.equal(keyFingerprint('s3cret', 'prod'), '0439919f');
  assert.equal(keyFingerprint('demo', 'hwtest'), 'ac4dfc2e');
  assert.notEqual(keyFingerprint('a', 'c'), keyFingerprint('b', 'c'));
  assert.equal(keyFingerprint('a', 'c').length, 8);
});

// And it must not be a prefix of the key: it goes on screen and onto the
// clipboard with *Copy report*.
test('the key fingerprint is not key material', () => {
  assert.notEqual(
    keyFingerprint('demo', 'hwtest'),
    deriveKey('demo', 'hwtest').subarray(0, 4).toString('hex'),
  );
});

test('decodeJSON reports a malformed body rather than throwing a parse error', () => {
  const codec = new Codec('k', 'c');
  const frame = frameWith(codec.keys[0], SEALED_MAGIC, Buffer.alloc(24, 1), [codec.header(Kind.KV), Buffer.from('not json')]);
  rejects(assert, DecodeError.MALFORMED, () => new Codec('k', 'c').decodeJSON(frame));
});

// ---- while a cluster changes to encryption, or to another key ----------------

const at = (t) => ({ now: () => t.now });

test('a node that requires encryption sends one packet, and only that', () => {
  const c = new Codec('k', 'c');
  assert.equal(c.message(Kind.HELLO, {}).frames('a:1').length, 1);
  assert.equal(c.message(Kind.HELLO, {}).frames('a:1')[0][0], 0xe3);
});

test('a peer gets the form it was last heard in, and both when it was not heard', () => {
  const t = { now: 1_000_000_000 };
  const old = new Codec('k', 'c', { allowUnencrypted: true, ...at(t) });
  const c = new Codec('k', 'c', { allowUnencrypted: true, ...at(t) });
  const forms = (addr) => c.message(Kind.HELLO, {}).frames(addr).map((f) => f[0] === 0xe3);
  assert.deepEqual(forms('a:1'), [true, false]);
  c.heard('a:1', c.decode(old.message(Kind.HELLO, {}).signed()));
  assert.deepEqual(forms('a:1'), [false]);
  c.understands('a:1');
  assert.deepEqual(forms('a:1'), [true]);
  assert.deepEqual(c.linkStates().map((l) => l.encrypted), [true]);
  t.now += 31_000;
  assert.deepEqual(forms('a:1'), [true, false], 'the memory outlived its half minute');
  assert.deepEqual(c.linkStates(), []);
});

test('a message sent both ways is taken once, whichever arrives first', () => {
  for (const order of [[0, 1], [1, 0]]) {
    const frames = new Codec('k', 'c', { allowUnencrypted: true }).message(Kind.HELLO, {}).frames('x:1');
    const to = new Codec('k', 'c', { allowUnencrypted: true });
    to.decode(frames[order[0]]);
    rejects(assert, DecodeError.TWIN, () => to.decode(frames[order[1]]));
    rejects(assert, DecodeError.REPLAY, () => to.decode(frames[order[0]]));
  }
});

test('a refused unencrypted packet does not use up its encrypted twin', () => {
  const [sealed, signed] = new Codec('k', 'c', { allowUnencrypted: true }).message(Kind.HELLO, { from: 'x:1' }).frames('x:1');
  const strict = new Codec('k', 'c');
  assert.throws(() => strict.decode(signed), (e) => e.reason === DecodeError.UNENCRYPTED && JSON.parse(e.frame.body).from === 'x:1');
  strict.decode(sealed);
});

test('an unencrypted packet leaves out binary values, and is not sent for one alone', () => {
  const c = new Codec('k', 'c', { allowUnencrypted: true });
  const bin = { key: 'b', value: '/w==', enc: 'b64' };
  const text = { key: 't', value: 'x' };
  assert.equal(c.message(Kind.KV, bin).signed(), null);
  assert.equal(c.message(Kind.KV, bin).frames('a:1').length, 1);
  assert.equal(c.message(Kind.KV_BATCH, { updates: [bin] }).signed(), null);
  const body = (kind, v) => JSON.parse(new Codec('k', 'c', { allowUnencrypted: true }).decode(c.message(kind, v).signed()).body);
  assert.deepEqual(body(Kind.KV_BATCH, { updates: [bin, text] }), { updates: [text] });
  assert.deepEqual(body(Kind.STATE_RESPONSE, { kv: [bin, text], chat: [] }), { kv: [text], chat: [] });
});

test('a further key is opened, never used to send', () => {
  const next = new Codec('new', 'c', { accept: ['old'] });
  const old = new Codec('old', 'c');
  assert.equal(next.decode(old.encode(Kind.HELLO, {})).key, keyFingerprint('old', 'c'));
  assert.deepEqual(next.acceptedKeys(), [keyFingerprint('old', 'c')]);
  rejects(assert, DecodeError.BAD_MAC, () => old.decode(next.encode(Kind.HELLO, {})));
});
