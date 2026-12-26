'use strict';

const crypto = require('node:crypto');
const { promisify } = require('node:util');
const { Sessions, sessionId } = require('./session');
const { Kind } = require('./wire');
const { base64, FRAME_DOMAIN, PUBLIC_KEY_LEN, SIGNATURE_LEN, memberOf, verify } = require('./identity');

// Framing, encryption and replay rejection — the twin of pkg/proto/codec.go.
//
// A sealed frame, which is what every packet is:
//
//   byte[0]     = SEALED_MAGIC
//   byte[1..4]  = key id
//   byte[5..28] = nonce
//   byte[29..]  = XAES-256-GCM of kind || unix timestamp (big endian) || body,
//                 authenticating the five bytes before the nonce too
//
// A sealed frame starting with MEMBER_MAGIC also says which member sent it: the
// public key and a signature stand between the timestamp and the body. The
// signature covers the nonce, so nobody can send the message on as new.
//
// A frame starting with SESSION_MAGIC goes under temporary keys; see session.js:
//
//   byte[0]      = SESSION_MAGIC
//   byte[1..4]   = id of the receiver's temporary key
//   byte[5..28]  = nonce
//   byte[29..92] = the sender's temporary public key
//   byte[93..]   = XAES-256-GCM of form || kind || unix timestamp || body
//
// where form is 1 if a public key and a signature stand before the body, else 0.
//
// A signed frame is what nodes sent before encryption existed: authenticated,
// but readable by anyone on the network. One is only made or accepted while
// allowUnencrypted is set:
//
//   byte[0]      = kind
//   byte[1..8]   = nonce
//   byte[9..16]  = unix timestamp
//   byte[17..48] = HMAC-SHA256 tag over the rest
//   byte[49..]   = body

/** No message kind, so a first byte tells the two apart. */
const SEALED_MAGIC = 0xe3;
const MEMBER_MAGIC = 0xe4;
const SESSION_MAGIC = 0xe5;
/** How nodes meet, or part. These have to be readable without a temporary key. */
const PLAIN_KINDS = new Set(['HELLO', 'GOODBYE', 'MEMBERS', 'STATE_REQUEST'].map((k) => Kind[k]));
/** How nodes meet, or meet again. */
const FIRST_CONTACT = new Set(['HELLO', 'BOOTSTRAP_REGISTER', 'BOOTSTRAP_DISCOVER'].map((k) => Kind[k]));
const PROOF_LEN = PUBLIC_KEY_LEN + SIGNATURE_LEN;
/** These are for a rendezvous, which may be older and only cares who asks when there are administrators. */
const forRendezvous = (kind) => kind >= Kind.BOOTSTRAP_REGISTER && kind <= Kind.BOOTSTRAP_ROSTER;
const KEY_ID_LEN = 4;
const SEAL_NONCE_LEN = 24;
const SEAL_TAG_LEN = 16;
const TS_LEN = 8;
const HEAD_LEN = 1 + KEY_ID_LEN;
const BOX_AT = HEAD_LEN + SEAL_NONCE_LEN;
/** What sealing adds to a body. */
const SEALED_OVERHEAD = BOX_AT + 1 + TS_LEN + SEAL_TAG_LEN;
const SESSION_BOX_AT = BOX_AT + PUBLIC_KEY_LEN;
const SESSION_OVERHEAD = SESSION_BOX_AT + 1 + 1 + TS_LEN + SEAL_TAG_LEN;

const SIGN_NONCE_LEN = 8;
const SIGN_HEADER_LEN = 1 + SIGN_NONCE_LEN + TS_LEN + 32;

const SEAL_DOMAIN = 'rezoagwe/wire/v3';
const SIGN_DOMAIN = 'rezoagwe/wire/v2';
const DEFAULT_CLUSTER = 'rezoagwe';
const DEFAULT_SKEW_MS = 30_000;
/** Makes each guess at a pre-shared key expensive; see the Go code. */
const STRETCH_ROUNDS = 600_000;
/** How long what a peer last sent decides what it is sent. */
const LINK_MEMORY_MS = 30_000;
const MAX_LINKS = 4096;

/** Why a frame was rejected. Each maps to a counter, so drops are never silent. */
const DecodeError = Object.freeze({
  SHORT_FRAME: 'short_frame',
  BAD_MAC: 'bad_mac',
  CLOCK_SKEW: 'clock_skew',
  REPLAY: 'replay',
  MALFORMED: 'malformed',
  /** A genuine frame of this cluster, from a version before encryption. */
  UNENCRYPTED: 'unencrypted',
  /** The second form of a message sent both ways, which is not a fault. */
  TWIN: 'twin',
  /** Sealed for a temporary key this node no longer has: the sender knows it from before it restarted. */
  OLD_SESSION: 'old_session',
});

class DecodeException extends Error {
  /** frame comes with UNENCRYPTED only: it is genuine, so its body can say who sent it. */
  constructor(reason, frame = null) {
    super(reason);
    this.name = 'DecodeException';
    this.reason = reason;
    this.frame = frame;
  }
}

/** One AES block. CBC with a zero IV is the plain cipher for a single block. */
function aesBlock(key, block) {
  const c = crypto.createCipheriv('aes-256-cbc', key, Buffer.alloc(16)).setAutoPadding(false);
  return Buffer.concat([c.update(block), c.final()]);
}

/** The AES-256-GCM key XAES-256-GCM (c2sp.org/XAES-256-GCM) derives from the first half of a nonce. */
function xaesKey(key, nonce) {
  const k1 = aesBlock(key, Buffer.alloc(16));
  let carry = 0;
  for (let i = 15; i >= 0; i--) {
    const b = k1[i];
    k1[i] = ((b << 1) | carry) & 0xff;
    carry = b >> 7;
  }
  if (carry) k1[15] ^= 0x87;
  return Buffer.concat([1, 2].map((i) => {
    const m = Buffer.alloc(16);
    m[1] = i;
    m[2] = 0x58;
    nonce.copy(m, 4, 0, 12);
    for (let j = 0; j < 16; j++) m[j] ^= k1[j];
    return aesBlock(key, m);
  }));
}

function xaesSeal(key, nonce, aad, parts) {
  const c = crypto.createCipheriv('aes-256-gcm', xaesKey(key, nonce), nonce.subarray(12));
  c.setAAD(aad);
  const out = parts.map((p) => c.update(p));
  out.push(c.final(), c.getAuthTag());
  return Buffer.concat(out);
}

/** The plaintext, or null when the box is not genuine. */
function xaesOpen(key, nonce, aad, box) {
  const d = crypto.createDecipheriv('aes-256-gcm', xaesKey(key, nonce), nonce.subarray(12), { authTagLength: SEAL_TAG_LEN });
  d.setAAD(aad);
  d.setAuthTag(box.subarray(box.length - SEAL_TAG_LEN));
  try {
    return Buffer.concat([d.update(box.subarray(0, box.length - SEAL_TAG_LEN)), d.final()]);
  } catch {
    return null;
  }
}

const stretched = new Map();

/**
 * Turns (psk, cluster) into the key frames are sealed with; matches Go's
 * proto.DeriveKey. With no key it only keeps clusters apart: the name is public.
 */
function deriveKey(psk, cluster) {
  const name = cluster || DEFAULT_CLUSTER;
  const salt = Buffer.from(`${SEAL_DOMAIN}\0${name}`, 'utf8');
  if (!psk) return crypto.createHmac('sha256', '').update(salt).digest();
  return stretchKey(psk, salt);
}

/** Turns a passphrase into a 32-byte key, expensively. */
function stretchKey(passphrase, salt) {
  const id = JSON.stringify([passphrase, salt.toString('hex')]);
  if (!stretched.has(id)) {
    const digest = crypto.createHash('sha256').update(passphrase, 'utf8').digest('hex');
    stretched.set(id, crypto.pbkdf2Sync(digest, salt, STRETCH_ROUNDS, 32, 'sha256'));
  }
  return stretched.get(id);
}

/**
 * Has deriveKey answer at once for a key that is about to be used. Working it out
 * takes a while on purpose, and everything else of the app waits for this thread.
 */
async function prepareKey(psk, cluster) {
  const salt = Buffer.from(`${SEAL_DOMAIN}\0${cluster || DEFAULT_CLUSTER}`, 'utf8');
  const id = JSON.stringify([psk, salt.toString('hex')]);
  if (!psk || stretched.has(id)) return;
  const digest = crypto.createHash('sha256').update(psk, 'utf8').digest('hex');
  stretched.set(id, await promisify(crypto.pbkdf2)(digest, salt, STRETCH_ROUNDS, 32, 'sha256'));
}

/** The key of the frames that came before encryption. */
function deriveSignKey(psk, cluster) {
  return crypto.createHmac('sha256', Buffer.from(psk || '', 'utf8'))
    .update(`${SIGN_DOMAIN}\0${cluster || DEFAULT_CLUSTER}`, 'utf8').digest();
}

const keyId = (key) => crypto.createHash('sha256').update(key).digest().subarray(0, KEY_ID_LEN);

/**
 * A short, shareable identity for the key, and the key id its frames carry. Two
 * nodes that cannot talk compare fingerprints to tell "the key differs" from
 * "the network drops packets". It is a hash of the key, never a prefix of it.
 */
function keyFingerprint(psk, cluster) {
  return keyId(deriveKey(psk, cluster)).toString('hex');
}

/** A wire body without the binary values, which an old node cannot tell from text; null when nothing is left. */
function withoutBinary(v) {
  const text = (list) => list.filter((u) => !u.enc);
  if (!v || typeof v !== 'object') return v;
  if (v.enc) return null;
  if (Array.isArray(v.updates) && v.updates.some((u) => u.enc)) {
    const updates = text(v.updates);
    return updates.length ? { ...v, updates } : null;
  }
  if (Array.isArray(v.kv) && v.kv.some((u) => u.enc)) return { ...v, kv: text(v.kv) };
  return v;
}

/**
 * One message in whichever forms its receivers need, each made once. Both begin
 * their nonce with the same bytes, which is what lets a receiver that
 * understands both take the message once.
 */
class Message {
  constructor(codec, kind, value) {
    this.codec = codec;
    this.kind = kind;
    this.value = value;
  }

  nonce() {
    this.nonceBytes ??= crypto.randomBytes(SEAL_NONCE_LEN);
    return this.nonceBytes;
  }

  /** The encrypted frame. Like the others it is made with the newest key unless told otherwise. */
  sealed(key = this.codec.keys[0]) {
    this.sealedFrames ??= new Map();
    if (!this.sealedFrames.has(key.name)) {
      this.sealedFrames.set(key.name, frameWith(key, SEALED_MAGIC, this.nonce(),
        [this.codec.header(this.kind), Buffer.from(JSON.stringify(this.value), 'utf8')]));
    }
    return this.sealedFrames.get(key.name);
  }

  /**
   * The encrypted frame that says which member sent it. Its nonce is its own:
   * this is another plaintext under the same key.
   */
  proven(key = this.codec.keys[0]) {
    const { identity } = this.codec;
    if (!identity || (forRendezvous(this.kind) && !this.codec.alwaysSign)) return this.sealed(key);
    this.provenFrames ??= new Map();
    if (!this.provenFrames.has(key.name)) {
      const nonce = crypto.randomBytes(SEAL_NONCE_LEN);
      const head = this.codec.header(this.kind);
      const body = Buffer.from(JSON.stringify(this.value), 'utf8');
      const sig = identity.sign(FRAME_DOMAIN, [nonce, head, body]);
      this.provenFrames.set(key.name, frameWith(key, MEMBER_MAGIC, nonce, [head, identity.public, sig, body]));
    }
    return this.provenFrames.get(key.name);
  }

  /**
   * The frame only the holder of a temporary key can open. All receivers get the
   * same nonce, each under another key.
   */
  forSession(receiver, signed, key = this.codec.keys[0]) {
    const { codec } = this;
    const form = signed && codec.identity ? 1 : 0;
    this.contents ??= [];
    if (!this.contents[form]) {
      const nonce = crypto.randomBytes(SEAL_NONCE_LEN);
      const head = codec.header(this.kind);
      const body = Buffer.from(JSON.stringify(this.value), 'utf8');
      this.contents[form] = { nonce, parts: form ? [head, codec.identity.public, codec.identity.sign(FRAME_DOMAIN, [nonce, head, body]), body] : [head, body] };
    }
    const { nonce, parts } = this.contents[form];
    return codec.sealSession(key, receiver, form, nonce, parts);
  }

  /** The unencrypted frame, or null when it could carry nothing. */
  signed() {
    if (this.signedFrame === undefined) {
      const v = withoutBinary(this.value);
      this.signedFrame = v === null ? null
        : this.codec.sign(this.kind, this.nonce().subarray(0, SIGN_NONCE_LEN), Buffer.from(JSON.stringify(v), 'utf8'));
    }
    return this.signedFrame;
  }

  /**
   * What to send a peer so that it understands the message: normally the sealed
   * frame alone. While unencrypted nodes are allowed, one last heard unencrypted
   * gets the signed frame, and one not heard at all gets both, sealed first.
   */
  frames(addr) {
    const { codec } = this;
    const session = codec.sessionWith(addr, this.kind);
    if (session) return [this.forSession(session, codec.proves(addr), codec.keyFor(addr).key)]; // whoever gives a key encrypts
    const { sealed, signed } = codec.speaks(addr);
    const encrypted = () => codec.keysFor(addr, this.kind).map((key) => (codec.proves(addr) ? this.proven(key) : this.sealed(key)));
    return [...(sealed ? encrypted() : []), signed ? this.signed() : null].filter(Boolean);
  }

  /** The frame to answer another with: whoever sent it understands its form, and has its key. */
  reply(frame) {
    const { codec } = this;
    const key = (codec.replaced(frame.key) && codec.find(frame.key)) || codec.keys[0];
    if (frame.session && sessionKind(this.kind)) return this.forSession(frame.session, !!frame.member || codec.alwaysSign, key);
    if (frame.member || codec.alwaysSign) return this.proven(key);
    return frame.encrypted ? this.sealed(key) : this.signed();
  }

  /** The frame for a peer that just gave its temporary key, whatever was known about its address before; null if that is no key. */
  toSession(addr, session) {
    const pub = base64(session);
    const { key } = this.codec.keyFor(addr);
    if (pub.length !== PUBLIC_KEY_LEN || !this.codec.sessions.sending(key, pub)) return null;
    return this.forSession(pub, true, key);
  }
}

const sessionKind = (kind) => (kind < Kind.BOOTSTRAP_REGISTER && !PLAIN_KINDS.has(kind)) || kind === Kind.KEYS || kind === Kind.JOINED;

function codecKey(seal, sign) {
  const id = keyId(seal);
  return { seal, sign, id, name: id.toString('hex') };
}

function frameWith(key, magic, nonce, parts) {
  const head = Buffer.concat([Buffer.from([magic]), key.id]);
  return Buffer.concat([head, nonce, xaesSeal(key.seal, nonce, head, parts)]);
}

/** The fingerprint of the key a frame says it is sealed with, if it names its member, or ''. */
const frameKey = (frame) => (frame.length >= HEAD_LEN && frame[0] === MEMBER_MAGIC ? frame.toString('hex', 1, HEAD_LEN) : '');

class Codec {
  /**
   * opts.accept are further keys whose frames are opened but never made.
   * opts.identity signs what is sent to nodes that understand it, and with
   * opts.alwaysSign to every node, which a cluster with administrators needs.
   * opts.key replaces the pre-shared key by one that is no passphrase, for the
   * packets of an invitation.
   */
  constructor(psk, cluster, opts = {}) {
    this.cluster = cluster;
    if (opts.key) [this.keys, this.older] = [[codecKey(opts.key, opts.key)], new Set()];
    else this.setKeys(psk, [], opts.accept);
    this.allowUnencrypted = !!opts.allowUnencrypted;
    this.identity = opts.identity || null;
    this.alwaysSign = !!(opts.identity && opts.alwaysSign);
    this.skewMs = opts.skewMs || DEFAULT_SKEW_MS;
    this.now = opts.now || Date.now;
    this.seen = new Map();
    this.lastPrune = 0;
    this.links = new Map();
    this.sessions = new Sessions(() => this.now());
  }

  /**
   * Replaces the pre-shared keys: the one to use, those it replaced, and further
   * ones to accept. A peer that does not have the new one yet is still talked to
   * with an older one (keyFor).
   */
  setKeys(psk, older = [], accept = []) {
    const all = [...new Set([psk || '', ...older, ...(accept || [])])];
    this.keys = all.map((k) => codecKey(deriveKey(k, this.cluster), deriveSignKey(k, this.cluster)));
    this.older = new Set(this.keys.filter((_, i) => i > 0 && older.includes(all[i])).map((k) => k.name));
  }

  find(name) {
    return this.keys.find((k) => k.name === name);
  }

  /** The fingerprint of the key in use. */
  get fingerprint() {
    return this.keys[0].name;
  }

  /** Whether a key change replaced a key. Whoever only has such a one may have been shut out since. */
  replaced(name) {
    return this.older.has(name);
  }

  /** Records which key a peer said is its newest, by its fingerprint. */
  saysKey(addr, name) {
    this.link(addr).says = name;
  }

  /** The newest key a peer heard lately is known to have, or ''. */
  keyOf(addr) {
    const l = this.links.get(addr);
    return l && l.sealedAt > this.now() - LINK_MEMORY_MS ? l.says || l.key : '';
  }

  /**
   * The key to talk to a peer with. Until the keys were changed that is the only
   * one frames are made with. After that it is the newest that both have: the
   * peer's own newest if it is known here, or else the one it was last heard with,
   * or for one not heard lately the newest.
   */
  keyFor(addr) {
    if (!this.older.size) return { key: this.keys[0], heard: true };
    const l = this.links.get(addr);
    const heard = !!l && l.sealedAt > this.now() - LINK_MEMORY_MS;
    const key = heard && (this.find(l.says) || this.find(l.key));
    return key ? { key, heard } : { key: this.keys[0], heard: false };
  }

  /** The keys to send a message with, each in its own frame. A greeting for somebody who may have been away goes out with all. */
  keysFor(addr, kind) {
    const { key, heard } = this.keyFor(addr);
    if (heard || !FIRST_CONTACT.has(kind)) return [key];
    return this.keys.filter((k, i) => i === 0 || this.older.has(k.name));
  }

  /** The public half of this node's temporary key, for its hello. */
  sessionKey() {
    return this.sessions.own().public.toString('base64');
  }

  /** Records the temporary key a peer gave; true if it is another than before. */
  learnSession(addr, key) {
    return this.sessions.learn(addr, key);
  }

  /** The temporary key to send a message to addr with, or null. */
  sessionWith(addr, kind) {
    const receiver = sessionKind(kind) ? this.sessions.of(addr) : null;
    return receiver && this.sessions.sending(this.keys[0], receiver) ? receiver : null;
  }

  sealSession(psk, receiver, form, nonce, parts) {
    const key = this.sessions.sending(psk, receiver);
    if (!key) throw new DecodeException(DecodeError.MALFORMED);
    const head = Buffer.concat([Buffer.from([SESSION_MAGIC]), sessionId(receiver)]);
    return Buffer.concat([head, nonce, this.sessions.own().public, xaesSeal(key, nonce, head, [Buffer.from([form]), ...parts])]);
  }

  /** The fingerprints of the other keys accepted, without those that a key change replaced. */
  acceptedKeys() {
    return this.keys.slice(1).map((k) => k.name).filter((n) => !this.older.has(n));
  }

  message(kind, value) {
    return new Message(this, kind, value);
  }

  /** Seals a message object, serialising it as JSON. */
  encode(kind, value) {
    return this.message(kind, value).sealed();
  }

  timestamp() {
    const ts = Buffer.alloc(TS_LEN);
    ts.writeBigUInt64BE(BigInt(Math.floor(this.now() / 1000)));
    return ts;
  }

  /** What precedes a body inside a sealed frame. */
  header(kind) {
    return Buffer.concat([Buffer.from([kind]), this.timestamp()]);
  }

  sign(kind, nonce, body) {
    const head = Buffer.concat([Buffer.from([kind]), nonce, this.timestamp()]);
    return Buffer.concat([head, Codec.signature(this.keys[0].sign, head, body), body]);
  }

  static signature(key, head, body) {
    return crypto.createHmac('sha256', key).update(head).update(body).digest();
  }

  /**
   * Authenticates a frame and returns { kind, body, encrypted, key, member },
   * the last being who signed it, or ''. Frames
   * that fail authentication, sit outside the accepted clock skew, reuse a nonce
   * or are not encrypted when they have to be throw a DecodeException — the
   * caller drops the packet and counts it.
   */
  decode(frame) {
    if (!Buffer.isBuffer(frame) || !frame.length) throw new DecodeException(DecodeError.SHORT_FRAME);
    if (frame[0] === SESSION_MAGIC) return this.openSession(frame);
    return frame[0] === SEALED_MAGIC || frame[0] === MEMBER_MAGIC ? this.openSealed(frame) : this.openSigned(frame);
  }

  openSealed(frame) {
    if (frame.length < SEALED_OVERHEAD) throw new DecodeException(DecodeError.SHORT_FRAME);
    const head = frame.subarray(0, HEAD_LEN);
    const nonce = frame.subarray(HEAD_LEN, BOX_AT);
    for (const k of this.keys) {
      if (!k.id.equals(head.subarray(1))) continue;
      const plain = xaesOpen(k.seal, nonce, head, frame.subarray(BOX_AT));
      if (!plain) continue;
      return this.unwrap(plain, nonce, frame[0] === MEMBER_MAGIC, k.name);
    }
    throw new DecodeException(DecodeError.BAD_MAC);
  }

  openSession(frame) {
    if (frame.length < SESSION_OVERHEAD) throw new DecodeException(DecodeError.SHORT_FRAME);
    const head = frame.subarray(0, HEAD_LEN);
    const nonce = frame.subarray(HEAD_LEN, BOX_AT);
    const sender = frame.subarray(BOX_AT, SESSION_BOX_AT);
    const own = this.sessions.byId(head.subarray(1));
    if (!own) throw new DecodeException(DecodeError.OLD_SESSION);
    for (const psk of this.keys) {
      const { key, keep } = this.sessions.opening(own, psk.seal, psk.name, sender);
      const plain = key && xaesOpen(key, nonce, head, frame.subarray(SESSION_BOX_AT));
      if (!plain) continue;
      keep();
      if (plain[0] > 1) throw new DecodeException(DecodeError.SHORT_FRAME);
      return this.unwrap(plain.subarray(1), nonce, plain[0] === 1, psk.name, Buffer.from(sender));
    }
    throw new DecodeException(DecodeError.BAD_MAC);
  }

  /** What an opened box holds. session is the temporary key an answer is sealed for. */
  unwrap(plain, nonce, signed, key, session = null) {
    const header = plain.subarray(0, 1 + TS_LEN);
    let body = plain.subarray(1 + TS_LEN);
    let member = '';
    let by = '';
    if (signed) {
      if (body.length < PROOF_LEN) throw new DecodeException(DecodeError.SHORT_FRAME);
      const pub = body.subarray(0, PUBLIC_KEY_LEN);
      const sig = body.subarray(PUBLIC_KEY_LEN, PROOF_LEN);
      body = body.subarray(PROOF_LEN);
      if (!verify(pub, sig, FRAME_DOMAIN, [nonce, header, body])) throw new DecodeException(DecodeError.BAD_MAC);
      member = memberOf(pub);
      by = pub.toString('base64');
    }
    return this.admit({ kind: plain[0], body, encrypted: true, key, member, public: by, session }, header.subarray(1), nonce);
  }

  /** Has the answer to a request sealed for the temporary key that came with it, if one did. */
  answerTo(frame, key) {
    const pub = base64(key);
    if (pub.length === PUBLIC_KEY_LEN && this.sessions.sending(this.keys[0], pub)) frame.session = pub;
  }

  openSigned(frame) {
    if (frame.length < SIGN_HEADER_LEN) throw new DecodeException(DecodeError.SHORT_FRAME);
    const tagAt = 1 + SIGN_NONCE_LEN + TS_LEN;
    const body = frame.subarray(SIGN_HEADER_LEN);
    for (const k of this.keys) {
      const want = Codec.signature(k.sign, frame.subarray(0, tagAt), body);
      if (!crypto.timingSafeEqual(want, frame.subarray(tagAt, SIGN_HEADER_LEN))) continue;
      return this.admit({ kind: frame[0], body, encrypted: false, key: k.name, member: '' },
        frame.subarray(1 + SIGN_NONCE_LEN, tagAt), frame.subarray(1));
    }
    throw new DecodeException(DecodeError.BAD_MAC);
  }

  /** The checks an authentic frame still has to pass. */
  admit(frame, tsBytes, nonce) {
    const now = this.now();
    const delta = now - Number(tsBytes.readBigUInt64BE(0)) * 1000;
    if (delta > this.skewMs || delta < -this.skewMs) throw new DecodeException(DecodeError.CLOCK_SKEW);

    // Entries older than twice the skew can never be accepted again on timestamp
    // grounds, so they are pruned rather than kept forever.
    if (now - this.lastPrune > this.skewMs) {
      const cutoff = now - 2 * this.skewMs;
      for (const [k, s] of this.seen) if (s.at < cutoff) this.seen.delete(k);
      this.lastPrune = now;
    }
    const id = nonce.toString('hex', 0, SIGN_NONCE_LEN);
    const seen = this.seen.get(id);
    if (seen) throw new DecodeException(seen.encrypted === frame.encrypted ? DecodeError.REPLAY : DecodeError.TWIN);
    // Not remembered: a sender that does not know this node yet sends the sealed
    // form as well, which has to get through.
    if (!frame.encrypted && !this.allowUnencrypted) throw new DecodeException(DecodeError.UNENCRYPTED, frame);
    this.seen.set(id, { at: now, encrypted: frame.encrypted });
    return frame;
  }

  /** Decodes a frame and parses its JSON body in one step. */
  decodeJSON(raw) {
    const frame = this.decode(raw);
    try {
      return { ...frame, body: JSON.parse(frame.body.toString('utf8')) };
    } catch (e) {
      throw new DecodeException(DecodeError.MALFORMED);
    }
  }

  /** Records how a peer was last heard. */
  heard(addr, frame) {
    if (!addr) return;
    const l = this.link(addr);
    if (frame.encrypted) l.sealedAt = this.now();
    else l.signedAt = this.now();
    l.key = frame.key;
  }

  /**
   * Records that a peer said it opens sealed frames, though it said so in the
   * other form. Without it, two nodes that each lost the other's sealed greeting
   * would go on talking in the clear.
   */
  understands(addr) {
    this.link(addr).sealedAt = this.now();
  }

  /**
   * Records that a peer said it opens frames that name their member. Until it
   * does it gets frames that every encrypting version reads.
   */
  understandsSigned(addr) {
    this.understands(addr);
    this.link(addr).provesAt = this.now();
  }

  proves(addr) {
    if (!this.identity || this.alwaysSign) return this.alwaysSign;
    const l = this.links.get(addr);
    return !!l && l.provesAt > this.now() - LINK_MEMORY_MS;
  }

  link(addr) {
    let l = this.links.get(addr);
    if (l) return l;
    if (this.links.size >= MAX_LINKS) {
      const cutoff = this.now() - LINK_MEMORY_MS;
      for (const [a, x] of this.links) if (x.sealedAt <= cutoff && x.signedAt <= cutoff) this.links.delete(a);
      if (this.links.size >= MAX_LINKS) this.links.clear(); // only costs sending both forms for a moment
    }
    l = { sealedAt: -Infinity, signedAt: -Infinity, provesAt: -Infinity, key: '', says: '' };
    this.links.set(addr, l);
    return l;
  }

  speaks(addr) {
    if (!this.allowUnencrypted) return { sealed: true, signed: false };
    const l = this.links.get(addr);
    const cutoff = this.now() - LINK_MEMORY_MS;
    if (l && l.sealedAt > cutoff) return { sealed: true, signed: false };
    if (l && l.signedAt > cutoff) return { sealed: false, signed: true };
    return { sealed: true, signed: true };
  }

  /** How each node heard within the last half minute was heard. */
  linkStates() {
    const cutoff = this.now() - LINK_MEMORY_MS;
    return [...this.links]
      .filter(([, l]) => l.sealedAt > cutoff || l.signedAt > cutoff)
      .map(([addr, l]) => ({ addr, encrypted: l.sealedAt > cutoff, key: l.key, temporary: !!this.sessions.of(addr) }))
      .sort((a, b) => (a.addr < b.addr ? -1 : 1));
  }
}

module.exports = {
  Codec,
  DecodeError,
  DecodeException,
  deriveKey,
  keyFingerprint,
  xaesSeal,
  xaesOpen,
  stretchKey,
  prepareKey,
  frameKey,
  frameWith,
  SEALED_MAGIC,
  SESSION_MAGIC,
  SEALED_OVERHEAD,
  DEFAULT_CLUSTER,
  DEFAULT_SKEW_MS,
};
