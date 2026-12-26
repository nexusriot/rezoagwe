'use strict';

// testdata/wire.json is written by the Go runner (pkg/proto/vectors_test.go) and
// checked by all three implementations.

const test = require('node:test');
const assert = require('node:assert/strict');
const crypto = require('node:crypto');
const fs = require('node:fs');
const path = require('node:path');

const { Codec, DecodeError, deriveKey, keyFingerprint, xaesSeal, SEALED_MAGIC, frameWith } = require('../src/proto/codec');
const V = require('../src/proto/value');
const W = require('../src/proto/wire');
const { KvStore } = require('../src/core/kvstore');

const vectors = JSON.parse(fs.readFileSync(path.join(__dirname, '../../testdata/wire.json'), 'utf8'));
const hex = (s) => Buffer.from(s, 'hex');

test('XAES-256-GCM matches its published vector', () => {
  const nonce = Buffer.from('ABCDEFGHIJKLMNOPQRSTUVWX');
  assert.equal(xaesSeal(Buffer.alloc(32, 3), nonce, Buffer.from('c2sp.org/XAES-256-GCM'), [Buffer.from('XAES-256-GCM')]).toString('hex'),
    '986ec1832593df5443a179437fd083bf3fdb41abd740a21f71eb769d');
});

test('keys and fingerprints match', () => {
  for (const v of vectors.keys) {
    assert.equal(deriveKey(v.psk, v.cluster).toString('hex'), v.key);
    assert.equal(keyFingerprint(v.psk, v.cluster), v.id);
  }
});

test('frames match byte for byte and open again', () => {
  for (const v of vectors.frames) {
    const make = (allow) => new Codec(v.psk, v.cluster, { now: () => v.ts * 1000, allowUnencrypted: allow });
    const c = make(true);
    assert.equal(frameWith(c.keys[0], SEALED_MAGIC, hex(v.nonce), [c.header(v.kind), Buffer.from(v.body)]).toString('hex'), v.sealed);
    assert.equal(c.sign(v.kind, hex(v.nonce).subarray(0, 8), Buffer.from(v.body)).toString('hex'), v.signed);
    const f = c.decode(hex(v.sealed));
    assert.deepEqual([f.kind, f.body.toString(), f.encrypted], [v.kind, v.body, true]);
    assert.throws(() => c.decode(hex(v.signed)), { reason: DecodeError.TWIN });
    assert.equal(make(true).decode(hex(v.signed)).body.toString(), v.body);
    assert.throws(() => make(false).decode(hex(v.signed)), { reason: DecodeError.UNENCRYPTED });
  }
});

test('values match, and hash as their bytes', () => {
  for (const v of vectors.values) {
    const value = V.fromBytes(hex(v.bytes));
    assert.deepEqual(V.encodeValue(value), v.enc ? { value: v.value, enc: v.enc } : { value: v.value });
    assert.equal(V.decodeValue(v.value, v.enc), value);
    assert.equal(V.toBytes(value).toString('hex'), v.bytes);
    assert.equal(V.byteSize(value), v.bytes.length / 2);
    assert.equal(KvStore.valueHash({ value }), v.bytes ? v.hash : '');
    assert.equal(crypto.createHash('sha256').update(hex(v.bytes)).digest('hex'), v.hash);
  }
  for (const v of vectors.refused) assert.throws(() => V.decodeValue(v.value, v.enc), TypeError, JSON.stringify(v));
});

test('messages are read and written the way the others do', () => {
  const shapes = {
    [W.Kind.HELLO]: [W.decodeHello, W.encodeHello],
    [W.Kind.MEMBERS]: [W.decodeMembers, W.encodeMembers],
    [W.Kind.CHAT_PULL]: [W.decodeChatPull, W.encodeChatPull],
    [W.Kind.CHAT_BACKLOG]: [W.decodeChatBacklog, W.encodeChatBacklog],
    [W.Kind.STATE_REQUEST]: [W.decodeStateRequest, W.encodeStateRequest],
    [W.Kind.STATE_RESPONSE]: [W.decodeStateResponse, W.encodeStateResponse],
    [W.Kind.CONFIRM]: [W.decodeConfirm, W.encodeConfirm],
    [W.Kind.CONFIRMED]: [W.decodeConfirmed, W.encodeConfirmed],
  };
  for (const { kind, body } of vectors.messages) {
    const [decode, encode] = shapes[kind];
    assert.deepEqual(JSON.parse(JSON.stringify(encode(decode(body)))), body);
  }
});

test('text sent as base64 becomes the text, and a stray surrogate never becomes a value', () => {
  assert.equal(V.decodeValue('dGV4dA==', 'b64'), 'text');
  assert.equal(V.isBinary(V.decodeValue('\udc00/w==', '')), false);
  assert.equal(new KvStore('n').admit('k', V.decodeValue('\udc00/w==', '')), 'not-representable');
});
