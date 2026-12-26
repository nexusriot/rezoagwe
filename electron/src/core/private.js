'use strict';

const crypto = require('node:crypto');
const { newerRecord, base64 } = require('../proto/identity');
const { privateKeyOf } = require('../proto/value');
const { decodePrivate, encodePrivate } = require('../proto/wire');
const {
  BoxKey, PrivateSender, PrivateReader, signPrivate, privateAdmin, privateFault, fillPrivate, privateKeys, keyId, MAX_PRIVATE_RULES,
} = require('../proto/private');
const { Invitations } = require('./invitations');

/*
 * Who can read the values under which prefixes: the part of the member list that Go
 * has in pkg/members/private.go. The rules are kept, passed on and believed like
 * write rules. A member that is no reader does not have the key, so unlike those
 * they need no honesty from other nodes.
 */

/** How long a node encrypts with the same temporary key pair. */
const SENDER_LIFE_MS = 3_600_000;
const MAX_PUBLICS = 4096;

const NOT_ADMIN = 'this node is not an administrator of the cluster';

class PrivateValues extends Invitations {
  constructor() {
    super();
    this.privates = new Map(); // prefix -> rule, with the admin who made it
    this.privateInForce = new Map();
    this.privateLens = [];
    this.reader = new PrivateReader();
    this.senders = new Map(); // public key -> { sender, until }
    /** Public keys of members that were heard, in base64: it takes one to encrypt for them. */
    this.publics = new Map();
    /** Names the rules as they stand; '' when there never was one. */
    this.privateHash = '';
  }

  loadPrivate(f) {
    this.privates.clear();
    for (const raw of f.private || []) {
      const r = decodePrivate(raw);
      const admin = privateFault(r) ? '' : privateAdmin(this.cfg.cluster, r);
      if (admin) this.privates.set(r.prefix, { ...r, admin });
    }
    this.publics = new Map(Object.entries(f.publics || {}));
  }

  storedPrivate() {
    const publics = [...this.publics].filter(([m]) => this.belongs(m));
    return {
      ...(this.privates.size ? { private: this.sortedPrivate(true).map(encodePrivate) } : {}),
      ...(publics.length ? { publics: Object.fromEntries(publics) } : {}),
    };
  }

  /** The rules that count, or all that are kept, those that are off included. */
  sortedPrivate(all = false) {
    return [...this.privates.values()].filter((r) => all || this.admins.has(r.admin))
      .map(({ admin, ...r }) => r).sort((a, b) => (a.prefix < b.prefix ? -1 : 1));
  }

  /** Works out what is asked for on every read and write. */
  indexPrivate() {
    const all = this.sortedPrivate();
    this.reader = new PrivateReader();
    const self = all.length ? this.boxKey() : null;
    for (const r of all) for (const k of privateKeys(this.cfg.cluster, r, self)) this.reader.add(k);
    this.privateInForce = new Map(all.filter((r) => !r.off).map((r) => [r.prefix, { ...r, id: keyId(base64(r.public)) }]));
    this.privateLens = [...new Set([...this.privateInForce.keys()].map((p) => p.length))].sort((a, b) => b - a);
    this.privateHash = all.length
      ? crypto.createHash('sha256').update(all.map((r) => r.sig).sort().join('\n')).digest('hex').slice(0, 32) : '';
  }

  boxKey() { return new BoxKey(Buffer.from(this.self.secret, 'hex')); }

  /** The rule that makes the values of a key private, or null. */
  privateFor(key) {
    for (const n of this.privateLens) {
      const r = n <= key.length && this.privateInForce.get(key.slice(0, n));
      if (r) return r;
    }
    return null;
  }

  /**
   * How a value of a key is stored: encrypted if a rule says so. What is encrypted
   * already, in a backup for instance, stays that way unless this node can do it the
   * way the rules want it now.
   */
  sealValue(key, value) {
    const r = this.privateFor(key);
    const id = privateKeyOf(value);
    if (id) {
      if (r && id === r.id) return value;
      const plain = this.reader.open(this.cfg.cluster, key, value);
      if (plain === null) return value;
      value = plain;
    }
    if (!r) return value;
    let s = this.senders.get(r.public);
    if (!s || this.now() >= s.until) {
      if (this.senders.size >= MAX_PRIVATE_RULES) this.senders.clear();
      s = { sender: new PrivateSender(r.public), until: this.now() + SENDER_LIFE_MS };
      this.senders.set(r.public, s);
    }
    return s.sender.seal(this.cfg.cluster, key, value);
  }

  /** Reads an encrypted value, or null when this node cannot. */
  openValue(key, stored) {
    return this.reader.open(this.cfg.cluster, key, stored);
  }

  /** Whether a stored value is encrypted the way the rules want it now, or not at all if they do not. */
  sealedRight(key, stored) {
    const r = this.privateFor(key);
    return privateKeyOf(stored) === (r ? r.id : '');
  }

  /** Keeps the public key of a member. */
  learn(member, pub) {
    if (!member || !pub || this.publics.get(member) === pub) return;
    if (this.publics.size >= MAX_PUBLICS) this.publics.clear();
    this.publics.set(member, pub);
    if (this.isAdmin && this.belongs(member)) this.flush(true); // it may be away when it is needed
  }

  publicOf(member) {
    return member === this.self.member ? this.self.public.toString('base64') : this.publics.get(member) || '';
  }

  /**
   * Takes in what a peer passed on; true if anything changed. Throws if that could
   * not be saved.
   *
   * Two administrators can change one prefix at the same time, and then the rule of
   * one of them loses. Values were encrypted with its key for a moment. So that node
   * puts the key into the rule that won.
   */
  mergePrivate(rules) {
    if (!this.managed) return false;
    const lost = [];
    let changed = false;
    for (const r of rules) {
      const old = this.privates.get(r.prefix);
      const counts = !!old && this.admins.has(old.admin);
      if (old ? counts && !newerRecord(r, old) : this.privates.size >= MAX_PRIVATE_RULES) continue;
      const admin = privateFault(r) ? '' : privateAdmin(this.cfg.cluster, r);
      if (!this.admins.has(admin)) continue;
      this.privates.set(r.prefix, { ...r, admin });
      changed = true;
      if (counts && old.admin === this.self.member) lost.push(old);
    }
    if (!changed) return false;
    for (const old of lost) this.keepLost(old);
    this.indexPrivate();
    this.save();
    return true;
  }

  keepLost(old) {
    const { admin, ...now } = this.privates.get(old.prefix);
    const self = this.boxKey();
    const have = privateKeys(this.cfg.cluster, now, self);
    const [mine] = privateKeys(this.cfg.cluster, old, self);
    if (!have.length || !mine || have.some((k) => k.id === mine.id)) return;
    const publics = new Map(now.boxes.map((b) => [b.member, this.publicOf(b.member)]));
    if ([...publics.values()].includes('')) return; // the next change of the rule will have to do
    try {
      const filled = fillPrivate(this.cfg.cluster, { ...now, seq: now.seq + 1, at: this.nowSec() }, [have[0], mine, ...have.slice(1)], publics);
      this.privates.set(old.prefix, { ...signPrivate(this.self, this.cfg.cluster, filled), admin: this.self.member });
    } catch { /* the rule that won holds as it is */ }
  }

  /**
   * Decides who can read the values under a prefix, as this node's administrator.
   * Readers are member ids or the starts of known ones; administrators read too. off
   * ends it. Somebody who is no reader any more keeps the key they have, so there is a
   * new one for what is written from then on.
   */
  setReaders(prefix, readers, off = false) {
    if (!this.isAdmin) throw new Error(NOT_ADMIN);
    const ids = [...new Set(readers.map((w) => this.find(w)))].filter((id) => !this.admins.has(id)).sort();
    for (const id of ids) if (!this.belongs(id)) throw new Error(`${id} is no member that could read`);
    return this.keepReaders({ prefix, readers: ids, off });
  }

  keepReaders(bare) {
    const { cluster } = this.cfg;
    const before = this.privates.get(bare.prefix);
    const counts = !!before && this.admins.has(before.admin);
    if (bare.off && !counts) throw new Error(`there is no rule for "${bare.prefix}"`);
    if (bare.off && before.off) return before; // the caller decrypts what came in since
    if (!before && this.privates.size >= MAX_PRIVATE_RULES) throw new Error(`a cluster can have ${MAX_PRIVATE_RULES} private prefixes`);
    const publics = new Map();
    for (const m of bare.readers) {
      const pub = this.publicOf(m);
      if (!pub) throw new Error(`${this.named(m)} was not heard by this node yet, so it has no key to encrypt for; try again when it is connected`);
      publics.set(m, pub);
    }
    const add = (m) => { if (this.publicOf(m)) publics.set(m, this.publicOf(m)); };
    for (const a of this.admins) add(a);
    let keys = counts ? privateKeys(cluster, before, this.boxKey()) : [];
    if (counts && !keys.length) {
      throw new Error(`this node is not one of the readers for "${bare.prefix}": another administrator, who is, has to change it`);
    }
    if (bare.off) for (const b of before.boxes) add(b.member); // whoever could read what is left still can
    if (!keys.length || before.boxes.some((b) => !publics.has(b.member))) keys = [new BoxKey(), ...keys];
    const filled = fillPrivate(cluster, { ...bare, seq: (before ? before.seq : 0) + 1, at: this.nowSec() }, keys, publics);
    const fault = privateFault(filled);
    if (fault) throw new Error(fault);
    const r = signPrivate(this.self, cluster, filled);
    const { saveError } = this;
    this.privates.set(r.prefix, { ...r, admin: this.self.member });
    this.indexPrivate();
    try {
      this.save();
    } catch (e) {
      // Nobody was told yet, so nothing was decided.
      if (before) this.privates.set(r.prefix, before);
      else this.privates.delete(r.prefix);
      this.indexPrivate();
      this.saveError = saveError;
      throw e;
    }
    return r;
  }

  /** Takes somebody who was removed out of every rule: { prefixes, error }, the prefixes being those that changed. */
  readersWithout(member) {
    const out = { prefixes: [], error: '' };
    for (const r of this.sortedPrivate()) {
      if (r.off || !r.readers.includes(member)) continue;
      try {
        this.keepReaders({ prefix: r.prefix, readers: r.readers.filter((m) => m !== member), off: false });
        out.prefixes.push(r.prefix);
      } catch (e) {
        out.error ||= e.message;
      }
    }
    return out;
  }

  /** Those a rule lets read, in words. */
  readersOf(r) {
    const most = 4;
    const who = r.readers.slice(0, most).map((m) => this.named(m));
    if (r.readers.length > most) who.push(`${r.readers.length - most} more`);
    return who.length ? `${who.join(', ')} and administrators` : 'administrators';
  }

  /** The prefixes whose values are private, for people. without are administrators that have not got the key. */
  listPrivate() {
    return this.sortedPrivate().filter((r) => !r.off).map((r) => {
      const has = new Set(r.boxes.map((b) => b.member));
      return {
        prefix: r.prefix, readers: r.readers, who: this.readersOf(r), readable: has.has(this.self.member),
        without: [...this.admins].filter((a) => !has.has(a)).sort(), at: r.at,
      };
    });
  }
}

/** Reads who can read a prefix as a person says it: member ids, or one word: admins, or off. Null if nobody is named. */
function parseReaders(words) {
  if (words.length === 1) {
    const one = { admins: false, off: true }[words[0].toLowerCase()];
    if (one !== undefined) return { readers: [], off: one };
  }
  return words.length ? { readers: words, off: false } : null;
}

module.exports = { PrivateValues, parseReaders };
