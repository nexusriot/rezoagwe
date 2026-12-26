'use strict';

const crypto = require('node:crypto');
const { xaesSeal, xaesOpen } = require('./codec');
const { signed, signer, base64, parseMember, memberOf, MAX_RULE_PREFIX, PUBLIC_KEY_LEN } = require('./identity');
const { PRIVATE_MARK, privateKeyOf, toBytes, fromBytes } = require('./value');

/*
 * Values that only chosen members can read, the twin of Go's pkg/proto/private.go,
 * which says how it works. A prefix has a key pair; values are encrypted for its
 * public half, and the private half is in a signed rule, once for each reader.
 */
const PRIVATE_DOMAIN = 'rezoagwe/private/v1';
const BOX_DOMAIN = 'rezoagwe/box/v1';
const MAX_PRIVATE_RULES = 256;
const MAX_PRIVATE_READERS = 128; // administrators included
const MAX_PRIVATE_KEYS = 8;
const SCALAR_LEN = 32;
const NONCE_LEN = 24;
const BOX_HEAD_LEN = PUBLIC_KEY_LEN + NONCE_LEN;
const BOX_OVERHEAD = BOX_HEAD_LEN + 16;
const MAX_AGREED = 8192;

const keyId = (pub) => crypto.createHash('sha256').update(pub).digest('hex').slice(0, 8);

/** What a box is bound to besides its key: it only opens where it belongs. */
const context = (domain, ...parts) => crypto.createHash('sha256').update(signed(domain, parts)).digest();

/** A key pair that values or keys are encrypted for. */
class BoxKey {
  /** Without a scalar it makes one. Throws when the scalar is none. */
  constructor(scalar) {
    this.ecdh = crypto.createECDH('prime256v1');
    if (scalar) this.ecdh.setPrivateKey(scalar);
    else this.ecdh.generateKeys();
    this.public = this.ecdh.getPublicKey().subarray(1);
    this.id = keyId(this.public);
  }

  get scalar() {
    return Buffer.from(this.ecdh.getPrivateKey('hex').padStart(2 * SCALAR_LEN, '0'), 'hex');
  }

  /** The key of a box that sender made for receiver, one of which is this; null if other is no point of the curve. */
  agree(other, sender, receiver) {
    if (other.length !== PUBLIC_KEY_LEN) return null;
    try {
      const shared = this.ecdh.computeSecret(Buffer.concat([Buffer.from([4]), other]));
      return crypto.createHmac('sha256', shared).update(`${BOX_DOMAIN}\0`).update(sender).update(receiver).digest();
    } catch {
      return null;
    }
  }

  /** What is in a box for this key, or null. */
  open(text, about) {
    const box = base64(text);
    if (box.length < BOX_OVERHEAD) return null;
    const sender = box.subarray(0, PUBLIC_KEY_LEN);
    const key = this.agree(sender, sender, this.public);
    return key && openBox(key, box, about);
  }
}

const sealBox = (key, sender, nonce, about, plain) => Buffer.concat([sender, nonce, xaesSeal(key, nonce, about, [plain])]).toString('base64');
const openBox = (key, box, about) => xaesOpen(key, box.subarray(PUBLIC_KEY_LEN, BOX_HEAD_LEN), about, box.subarray(BOX_HEAD_LEN)) || null;

function boxFor(receiver, about, plain) {
  const own = new BoxKey();
  const key = own.agree(receiver, own.public, receiver);
  if (!key) throw new Error('not a public key');
  return sealBox(key, own.public, crypto.randomBytes(NONCE_LEN), about, plain);
}

/**
 * Encrypts values for one public key. Agreeing on a key is most of the work, so all
 * its values share one: the nonces are long enough to be random.
 */
class PrivateSender {
  constructor(pub, own = new BoxKey()) {
    const receiver = base64(pub);
    this.own = own;
    this.key = own.agree(receiver, own.public, receiver);
    if (!this.key) throw new Error('the value cannot be encrypted: the rule has no valid key');
    this.id = keyId(receiver);
  }

  /** Encrypts the value of a key, for that key only. */
  seal(cluster, key, value, nonce = crypto.randomBytes(NONCE_LEN)) {
    return `${PRIVATE_MARK}${this.id}:${sealBox(this.key, this.own.public, nonce, context(PRIVATE_DOMAIN, cluster, key), toBytes(value))}`;
  }
}

/** Opens values with the keys of the rules a node reads by. */
class PrivateReader {
  constructor() {
    this.keys = new Map();
    this.agreed = new Map(); // key id + sender -> key
  }

  add(key) { this.keys.set(key.id, key); }

  /** The value of a key as it was written, or null. */
  open(cluster, key, value) {
    const id = privateKeyOf(value);
    const k = this.keys.get(id);
    const box = k ? base64(value.slice(PRIVATE_MARK.length + id.length + 1)) : '';
    if (box.length < BOX_OVERHEAD) return null;
    const sender = box.subarray(0, PUBLIC_KEY_LEN);
    const at = id + sender.toString('latin1');
    const known = this.agreed.get(at);
    const agreed = known || k.agree(sender, sender, k.public);
    const plain = agreed && openBox(agreed, box, context(PRIVATE_DOMAIN, cluster, key));
    if (!plain) return null;
    if (!known) {
      if (this.agreed.size >= MAX_AGREED) this.agreed.clear();
      this.agreed.set(at, agreed);
    }
    return fromBytes(plain);
  }
}

const privateParts = (cluster, r) => [cluster, r.prefix, !!r.off, r.readers.join(','), r.public,
  r.boxes.map((b) => `${b.member}:${b.box}`).join(','), r.older || '', r.seq, r.at];

const signPrivate = (identity, cluster, r) => ({
  ...r, by: identity.public.toString('base64'), sig: identity.sign(PRIVATE_DOMAIN, privateParts(cluster, r)).toString('base64'),
});

/** The member who signed a private rule, or ''. */
const privateAdmin = (cluster, r) => signer(r.by, r.sig, PRIVATE_DOMAIN, privateParts(cluster, r));

const ordered = (ids) => ids.every((m, i) => parseMember(m) === m && (i === 0 || ids[i - 1] < m));

/** What is wrong with the form of a private rule, or ''. There is one way to write each. */
function privateFault(r) {
  const prefix = Buffer.from(r.prefix, 'utf8');
  const older = base64(r.older);
  if (r.boxes.some((b) => base64(b.box).length !== BOX_OVERHEAD + SCALAR_LEN)) return 'a private rule has a box of the wrong size';
  if (prefix.length > MAX_RULE_PREFIX || prefix.toString('utf8') !== r.prefix) return 'a prefix is text of at most 512 bytes';
  if (r.readers.length > MAX_PRIVATE_READERS || r.boxes.length > MAX_PRIVATE_READERS) return 'a private rule has at most 128 readers';
  if (r.off && r.readers.length) return 'a rule that is off names nobody';
  if (!ordered(r.readers) || !ordered(r.boxes.map((b) => b.member))) return 'a private rule names members by their ids, in order, each once';
  if (base64(r.public).length !== PUBLIC_KEY_LEN) return 'a private rule needs a public key';
  if (r.older && (older.length <= BOX_OVERHEAD || (older.length - BOX_OVERHEAD) % SCALAR_LEN !== 0
    || older.length > BOX_OVERHEAD + MAX_PRIVATE_KEYS * SCALAR_LEN)) return 'the older keys of a private rule have the wrong size';
  return '';
}

/**
 * A rule with the keys in it: the newest first, the private half of it for each
 * reader. publics maps member ids to public keys in base64.
 */
function fillPrivate(cluster, rule, keys, publics) {
  const [newest, ...replaced] = keys;
  const boxes = [...publics].map(([member, pub]) => {
    const p = base64(pub);
    if (p.length !== PUBLIC_KEY_LEN || memberOf(p) !== member) throw new Error(`not the public key of ${member}`);
    return { member, box: boxFor(p, context(BOX_DOMAIN, cluster, rule.prefix, member), newest.scalar) };
  }).sort((a, b) => (a.member < b.member ? -1 : 1));
  const older = replaced.slice(0, MAX_PRIVATE_KEYS).map((k) => k.scalar);
  return {
    ...rule, public: newest.public.toString('base64'), boxes,
    older: older.length ? boxFor(newest.public, context(BOX_DOMAIN, cluster, rule.prefix, ''), Buffer.concat(older)) : '',
  };
}

/** The keys of a rule, newest first, or none if self, a BoxKey, is not a reader. */
function privateKeys(cluster, r, self) {
  const member = memberOf(self.public);
  const mine = r.boxes.find((b) => b.member === member);
  const load = (scalar) => {
    try {
      return new BoxKey(scalar);
    } catch {
      return null;
    }
  };
  const scalar = mine && self.open(mine.box, context(BOX_DOMAIN, cluster, r.prefix, member));
  const newest = scalar && load(scalar);
  if (!newest || newest.public.toString('base64') !== r.public) return [];
  const older = (r.older && newest.open(r.older, context(BOX_DOMAIN, cluster, r.prefix, ''))) || Buffer.alloc(0);
  const keys = [newest];
  for (let i = 0; i + SCALAR_LEN <= older.length; i += SCALAR_LEN) keys.push(load(older.subarray(i, i + SCALAR_LEN)));
  return keys.filter(Boolean);
}

module.exports = {
  BoxKey, PrivateSender, PrivateReader, signPrivate, privateAdmin, privateFault, fillPrivate, privateKeys, keyId, MAX_PRIVATE_RULES,
};
