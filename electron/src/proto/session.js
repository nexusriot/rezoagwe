'use strict';

const crypto = require('node:crypto');
const { PUBLIC_KEY_LEN, base64 } = require('./identity');

/*
 * Temporary keys, the twin of Go's pkg/proto/session.go, which says what they
 * protect and how a frame under them looks. This holds the keys; codec.js makes
 * and opens the frames.
 */
const SESSION_DOMAIN = 'rezoagwe/session/v1';
const KEY_ID_LEN = 4;
const SESSION_LIFE_MS = 3_600_000;
const SESSION_GRACE_MS = 120_000;
/** How long a peer's key is used after it last said it. It has to be less than the grace. */
const SESSION_MEMORY_MS = 90_000;
const MAX_PAIR_KEYS = 8192;
const MAX_PEERS = 4096;

const sessionId = (pub) => crypto.createHash('sha256').update(pub).digest().subarray(0, KEY_ID_LEN);

class TemporaryKey {
  constructor(until, secret) {
    this.ecdh = crypto.createECDH('prime256v1');
    if (secret) this.ecdh.setPrivateKey(secret);
    else this.ecdh.generateKeys();
    this.public = this.ecdh.getPublicKey().subarray(1);
    this.id = sessionId(this.public);
    this.until = until;
    this.sends = new Map();
    this.opens = new Map();
  }

  /** The key for frames from sender to receiver, one of which is this; null if other is no point of the curve. */
  derive(psk, other, sender, receiver) {
    let shared;
    try {
      shared = this.ecdh.computeSecret(Buffer.concat([Buffer.from([4]), other]));
    } catch {
      return null;
    }
    return crypto.createHmac('sha256', psk).update(`${SESSION_DOMAIN}\0`).update(shared).update(sender).update(receiver).digest();
  }
}

function remember(map, id, key) {
  if (map.size >= MAX_PAIR_KEYS) map.clear();
  map.set(id, key);
}

class Sessions {
  constructor(now) {
    this.now = now;
    this.current = null;
    this.last = null;
    this.peers = new Map(); // address -> { public, at }
  }

  /** This node's key. A pair whose time is up is replaced, and the one before it forgotten. */
  own() {
    const now = this.now();
    if (!this.current || now >= this.current.until) {
      this.last = this.current;
      this.current = new TemporaryKey(now + SESSION_LIFE_MS);
    }
    if (this.last && now > this.last.until + SESSION_GRACE_MS) this.last = null;
    return this.current;
  }

  /** Records the key a peer gave; true if it is another than before. An empty one means its version has none. */
  learn(addr, key) {
    const pub = base64(key);
    if (pub.length !== PUBLIC_KEY_LEN) {
      this.peers.delete(addr);
      return false;
    }
    const old = this.peers.get(addr);
    if (!old && this.peers.size >= MAX_PEERS) this.peers.clear(); // each says its own again within seconds
    this.peers.set(addr, { public: pub, at: this.now() });
    return !old || !old.public.equals(pub);
  }

  /** The key a peer lately gave, or null. */
  of(addr) {
    const s = this.peers.get(addr);
    return s && this.now() - s.at < SESSION_MEMORY_MS ? s.public : null;
  }

  /** The key to seal a frame for a receiver with, or null when what it gave is no key. */
  sending(psk, receiver) {
    const own = this.own();
    const id = receiver.toString('latin1') + psk.name;
    let key = own.sends.get(id);
    if (!key) {
      key = own.derive(psk.seal, receiver, own.public, receiver);
      if (key) remember(own.sends, id, key);
    }
    return key;
  }

  /** Whichever of this node's keys has an id, or null. */
  byId(id) {
    this.own();
    return [this.current, this.last].find((k) => k && k.id.equals(id)) || null;
  }

  /**
   * The key to open a frame of a sender with, and keep to remember it by, which is
   * only right once it opened something: anybody can send a key.
   */
  opening(own, psk, pskName, sender) {
    const id = sender.toString('latin1') + pskName;
    const known = own.opens.get(id);
    const key = known || own.derive(psk, sender, sender, own.public);
    return { key, keep: () => { if (!known) remember(own.opens, id, key); } };
  }
}

module.exports = {
  Sessions, TemporaryKey, sessionId, KEY_ID_LEN, SESSION_LIFE_MS, SESSION_GRACE_MS, SESSION_MEMORY_MS,
};
