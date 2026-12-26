'use strict';

const crypto = require('node:crypto');

const { toBytes } = require('./value');

/*
 * A node's own key pair, the twin of Go's pkg/proto/identity.go. Everybody in a
 * cluster has the pre-shared key, so it cannot say which of them sent something;
 * a signature can. The curve is P-256, which every platform here can do.
 */
const PUBLIC_KEY_LEN = 64;
const SIGNATURE_LEN = 64;

const FRAME_DOMAIN = 'rezoagwe/frame/v1';
const CHAT_DOMAIN = 'rezoagwe/chat/v1';
const MEMBER_DOMAIN = 'rezoagwe/member/v1';
const VALUE_DOMAIN = 'rezoagwe/value/v1';
const KEY_DOMAIN = 'rezoagwe/key/v1';
const RULE_DOMAIN = 'rezoagwe/rule/v1';

const Role = Object.freeze({ ADMIN: 'admin', WRITER: 'writer', READER: 'reader', REMOVED: 'removed', RENDEZVOUS: 'rendezvous' });

/** The id of a public key: short enough to compare by eye. */
const memberOf = (pub) => crypto.createHash('sha256').update(pub).digest('hex').slice(0, 32);

/** Reads a member id as a person may have copied it; null if it is none. */
function parseMember(s) {
  const id = String(s || '').replace(/[- ]/g, '').toLowerCase();
  return /^[0-9a-f]{32}$/.test(id) ? id : null;
}

/** What a signature covers. Each part goes with its length, so that no two messages read the same. */
function signed(domain, parts) {
  const out = [Buffer.from(`${domain}\0`)];
  for (const p of parts) {
    const data = Buffer.isBuffer(p) ? p : Buffer.from(String(p), 'utf8');
    const len = Buffer.alloc(4);
    len.writeUInt32BE(data.length);
    out.push(len, data);
  }
  return Buffer.concat(out);
}

const jwk = (pub, d) => ({
  kty: 'EC',
  crv: 'P-256',
  x: pub.subarray(0, 32).toString('base64url'),
  y: pub.subarray(32).toString('base64url'),
  ...(d ? { d: d.toString('base64url') } : {}),
});

/** Key objects by the bytes they came from: making one takes about as long as a check. */
const keyObjects = new Map();

function keyObject(pub) {
  const id = pub.toString('latin1');
  let key = keyObjects.get(id);
  if (!key) {
    key = crypto.createPublicKey({ key: jwk(pub), format: 'jwk' });
    if (keyObjects.size >= 1024) keyObjects.clear();
    keyObjects.set(id, key);
  }
  return key;
}

function verify(pub, sig, domain, parts) {
  if (pub.length !== PUBLIC_KEY_LEN || sig.length !== SIGNATURE_LEN) return false;
  try {
    const key = keyObject(pub);
    return crypto.verify('sha256', signed(domain, parts), { key, dsaEncoding: 'ieee-p1363' }, sig);
  } catch {
    return false; // not a point of the curve
  }
}

/** The member who signed, or '' if nobody verifiably did. */
function signer(key, sig, domain, parts) {
  const pub = base64(key);
  return verify(pub, base64(sig), domain, parts) ? memberOf(pub) : '';
}

/** Only the one way to write it: every port has to accept the same. */
function base64(s) {
  const data = Buffer.from(String(s || ''), 'base64');
  return data.toString('base64') === s ? data : Buffer.alloc(0);
}

const chatParts = (m) => [m.node || '', m.seq || 0, m.ts || 0, m.sender || '', m.nick || '', m.text || '', !!m.action];

/**
 * What a value's signature covers, or null when it has a form no writer gives it.
 * Go's pkg/proto/signed.go says why values are signed, and by whom.
 */
function valueParts(cluster, u) {
  let action = u.action;
  let hash = u.value ? crypto.createHash('sha256').update(toBytes(u.value)).digest('hex') : '';
  let deletedAt = u.deletedAt || 0;
  const expiresAt = u.expiresAt || 0;
  const type = u.type || '';
  if (action === 'set') {
    if (u.was || deletedAt || (type && expiresAt)) return null;
  } else if (action !== 'delete' || u.value || type) {
    return null;
  } else if (expiresAt) {
    // Expired. Every node does that by itself, so nobody signs it.
    [action, hash, deletedAt] = ['set', u.was || '', 0];
  } else if (u.was || !deletedAt) {
    return null; // the time would be filled in by whoever stores it
  }
  return [cluster, u.key, action, hash, u.version.counter, u.version.node, expiresAt, deletedAt,
    type, (type && u.baseCounter) || 0, (type && u.baseNode) || ''];
}

const recordParts = (cluster, r) => [cluster, r.member, r.role, r.nick || '', r.node || '', r.seq, r.at];

const keyParts = (cluster, r) => [cluster, r.seq, r.key, r.at];

/** In a write rule's writers it stands for every member that may write at all. */
const ANY_WRITER = '*';
const MAX_RULES = 1024;
const MAX_RULE_WRITERS = 256;
const MAX_RULE_PREFIX = 512; // bytes

const ruleParts = (cluster, r) => [cluster, r.prefix, !!r.off, r.writers.join(','), r.seq, r.at];

/** What is wrong with the form of a write rule, or ''. There is one way to write each; Go's pkg/proto/rule.go. */
function ruleFault(r) {
  const prefix = Buffer.from(r.prefix, 'utf8');
  if (prefix.length > MAX_RULE_PREFIX || prefix.toString('utf8') !== r.prefix) return 'a prefix is text of at most 512 bytes';
  if (r.writers.length > MAX_RULE_WRITERS) return 'a rule names at most 256 members';
  if (r.off && r.writers.length) return 'a rule that is off names nobody';
  if (r.writers.length === 1 && r.writers[0] === ANY_WRITER) return '';
  if (r.writers.some((w) => parseMember(w) !== w)) return 'a rule names members by their ids';
  if (r.writers.some((w, i) => i > 0 && r.writers[i - 1] >= w)) return 'the members of a rule are in order, each once';
  return '';
}

class Identity {
  /** Restores the identity `secret` came from, or makes a new one. */
  constructor(secret) {
    const ecdh = crypto.createECDH('prime256v1');
    if (secret === undefined) {
      ecdh.generateKeys();
    } else {
      if (typeof secret !== 'string' || !/^[0-9a-f]{64}$/i.test(secret)) throw new Error('not a member key');
      try {
        ecdh.setPrivateKey(Buffer.from(secret, 'hex'));
      } catch {
        throw new Error('not a member key');
      }
    }
    const d = Buffer.from(ecdh.getPrivateKey('hex').padStart(64, '0'), 'hex');
    this.public = ecdh.getPublicKey().subarray(1);
    this.member = memberOf(this.public);
    /** The private key, to be stored. */
    this.secret = d.toString('hex');
    this.key = crypto.createPrivateKey({ key: jwk(this.public, d), format: 'jwk' });
  }

  sign(domain, parts) {
    return crypto.sign('sha256', signed(domain, parts), { key: this.key, dsaEncoding: 'ieee-p1363' });
  }

  /** A chat line signed as its author, for the peers it reaches through others. */
  signChat(m) {
    return { ...m, key: this.public.toString('base64'), sig: this.sign(CHAT_DOMAIN, chatParts(m)).toString('base64') };
  }

  /** What a store's update needs to prove that it is from this member. */
  signValue(cluster, u) {
    const parts = valueParts(cluster, u);
    return parts ? { by: this.public.toString('base64'), sig: this.sign(VALUE_DOMAIN, parts).toString('base64') } : {};
  }

  /** A write rule, signed. */
  signRule(cluster, r) {
    return { ...r, by: this.public.toString('base64'), sig: this.sign(RULE_DOMAIN, ruleParts(cluster, r)).toString('base64') };
  }

  /** A pre-shared key this administrator made, signed. */
  signKey(cluster, r) {
    return { ...r, by: this.public.toString('base64'), sig: this.sign(KEY_DOMAIN, keyParts(cluster, r)).toString('base64') };
  }

  /** A decision about a member, signed. */
  signMember(cluster, r) {
    return { ...r, by: this.public.toString('base64'), sig: this.sign(MEMBER_DOMAIN, recordParts(cluster, r)).toString('base64') };
  }
}

/** The member who signed a chat line, or ''. */
const chatAuthor = (m) => signer(m.key, m.sig, CHAT_DOMAIN, chatParts(m));

/** The member who signed an update, or ''. */
function valueSigner(cluster, u) {
  const parts = u.sig ? valueParts(cluster, u) : null;
  return parts ? signer(u.by, u.sig, VALUE_DOMAIN, parts) : '';
}

/** The member an update names, without checking the signature. */
function namedSigner(u) {
  const pub = u.sig ? base64(u.by) : '';
  return pub.length === PUBLIC_KEY_LEN ? memberOf(pub) : '';
}

/** The member who signed a record, or ''. */
const recordAdmin = (cluster, r) => signer(r.by, r.sig, MEMBER_DOMAIN, recordParts(cluster, r));

/** The member who signed a key record, or ''. */
const keyAdmin = (cluster, r) => signer(r.by, r.sig, KEY_DOMAIN, keyParts(cluster, r));

/** The member who signed a write rule, or ''. */
const ruleAdmin = (cluster, r) => signer(r.by, r.sig, RULE_DOMAIN, ruleParts(cluster, r));

/** Whether one record, or write rule, replaces another. Administrators deciding at once settle it by signature. */
const newerRecord = (r, o) => (r.seq !== o.seq ? r.seq > o.seq : r.sig > o.sig);

module.exports = {
  Identity, Role, PUBLIC_KEY_LEN, SIGNATURE_LEN, FRAME_DOMAIN,
  signed, signer, MAX_RULE_PREFIX, ANY_WRITER, MAX_RULES, ruleFault, ruleAdmin, base64,
  memberOf, parseMember, verify, chatAuthor, valueSigner, namedSigner, recordAdmin, keyAdmin, newerRecord,
};
