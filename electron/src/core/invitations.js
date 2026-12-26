'use strict';

const crypto = require('node:crypto');
const W = require('../proto/wire');
const { Kind } = W;
const { Role, parseMember, recordAdmin, keyAdmin, newerRecord, ruleFault, ruleAdmin } = require('../proto/identity');
const { privateFault, privateAdmin } = require('../proto/private');
const { inviteKey, INVITE_SECRET_LEN } = require('../proto/invite');
const { Codec, frameKey } = require('../proto/codec');
const { writeFrame, readFrame } = require('../net/framing');

/*
 * How members come in with an invitation, and how the pre-shared key changes for
 * those who stay: the parts of the member list that Go has in pkg/members/invites.go,
 * join.go and keyring.go.
 */

const DAY_SEC = 24 * 3600;
/** How long an invitation is good for unless told otherwise, and at most. */
const DEFAULT_INVITE_SEC = DAY_SEC;
const MAX_INVITE_SEC = 30 * DAY_SEC;
/** How long one that was used or expired stays listed. */
const INVITE_MEMORY_SEC = 7 * DAY_SEC;
const MAX_INVITES = 256;
/** How many replaced keys a node goes on opening frames of. */
const MAX_OLDER_KEYS = 4;
const MAX_CONTACTS = 8;

const NOT_ADMIN = 'this node is not an administrator of the cluster';

/** What an invitation is listed as: the fingerprint of the key its frames are sealed with. */
const idOf = (key) => crypto.createHash('sha256').update(key).digest('hex').slice(0, 8);

const newRing = () => ({ first: '', bare: false, changes: [], given: '' });
const isSet = (ring) => ring.first !== '' || ring.bare || ring.changes.length > 0;
const ringKeys = (ring) => [...ring.changes.map((c) => c.key), ...(ring.first !== '' || ring.bare ? [ring.first] : [])];

class Invitations {
  constructor() {
    /** The key from before any change (bare if there was none), the changes, newest first, and the key this node was started with then. */
    this.ring = newRing();
    /** How an invitation set this node up: { admins, seeds, contacts }, or null. */
    this.joined = null;
    this.invites = [];
  }

  /** Reads what the file has of this. */
  loadJoining(f) {
    if (f.ring) this.ring = { ...newRing(), ...f.ring, changes: (f.ring.changes || []).map(W.decodeKeyRecord) };
    if (f.joined) this.joined = { seeds: [], contacts: [], ...f.joined };
    this.invites = f.invites || [];
  }

  storedJoining() {
    return {
      ...(isSet(this.ring) ? { ring: this.ring } : {}),
      ...(this.joined ? { joined: this.joined } : {}),
      ...(this.invites.length ? { invites: this.invites } : {}),
    };
  }

  nowSec() {
    return Math.floor(this.now() / 1000);
  }

  // ---- the pre-shared key ------------------------------------------------

  /**
   * Compares the stored keys with the one the node is started with; true if the file
   * has to be written. One that is neither the same as before nor known here was
   * changed by hand, and holds.
   */
  settle(given) {
    if (!isSet(this.ring) || !given || given === this.ring.given) return false;
    this.ring = ringKeys(this.ring).includes(given) ? { ...this.ring, given } : newRing();
    return true;
  }

  /** The pre-shared keys to use: { current, older, seq, at }, older being the ones it replaced, newest first. */
  get keys() {
    const [current, ...older] = isSet(this.ring) ? ringKeys(this.ring) : [this.cfg.psk];
    const [last] = this.ring.changes;
    return { current, older, seq: last ? last.seq : 0, at: last ? last.at : 0 };
  }

  setChanges(all) {
    let changes = [...all].sort((a, b) => (newerRecord(a, b) ? -1 : 1));
    let ring = isSet(this.ring) ? this.ring : { first: this.cfg.psk, bare: this.cfg.psk === '', given: this.cfg.psk };
    if (changes.length > MAX_OLDER_KEYS) {
      changes = changes.slice(0, MAX_OLDER_KEYS + 1);
      ring = { ...ring, first: '', bare: false };
    }
    const sigs = (l) => l.map((c) => c.sig).join();
    if (sigs(changes) === sigs(this.ring.changes)) return false;
    this.ring = { ...ring, changes };
    return true;
  }

  takeKeys(records) {
    const changes = [...this.ring.changes];
    for (const r of records) {
      if (!r.key || !this.admins.has(keyAdmin(this.cfg.cluster, r)) || changes.some((c) => c.sig === r.sig)) continue;
      if (changes.length >= MAX_OLDER_KEYS && !newerRecord(r, changes[changes.length - 1])) continue;
      changes.push(r);
    }
    return this.setChanges(changes);
  }

  /** Takes in what a member handed over; true if anything changed. Throws if that could not be saved, and uses it all the same. */
  mergeKeys(records) {
    if (!this.takeKeys(records)) return false;
    this.save();
    return true;
  }

  /** Makes a new pre-shared key, as this node's administrator. */
  changeKey() {
    if (!this.isAdmin) throw new Error(NOT_ADMIN);
    const { ring, saveError } = this;
    this.setChanges([...ring.changes, this.self.signKey(this.cfg.cluster, {
      seq: this.keys.seq + 1, key: crypto.randomBytes(32).toString('base64'), at: this.nowSec(),
    })]);
    try {
      this.save();
    } catch (e) {
      [this.ring, this.saveError] = [ring, saveError]; // nobody was told yet
      throw e;
    }
    return this.keys;
  }

  /** Where to look for the cluster when no rendezvous knows. */
  get contacts() {
    return this.joined ? this.joined.contacts : [];
  }

  /** Remembers them, for a node that joined with an invitation. */
  keepContacts(addrs) {
    const contacts = addrs.slice(0, MAX_CONTACTS);
    if (!this.joined || !contacts.length || contacts.join() === this.contacts.join()) return;
    this.joined = { ...this.joined, contacts };
    this.flush(true);
  }

  // ---- invitations -------------------------------------------------------
  //
  // One is kept by the administrator's node that made it and by no other. So that
  // node has to be there when it is used, and sees to it that this happens once.

  listInvites() {
    const cutoff = this.nowSec() - INVITE_MEMORY_SEC;
    this.invites = this.invites.filter((i) => (i.used || i.expires) >= cutoff);
    return this.invites.map(({ key, ...i }) => i).reverse();
  }

  keepInvites(now) {
    const { invites, saveError } = this;
    this.invites = now;
    try {
      this.save();
    } catch (e) {
      [this.invites, this.saveError] = [invites, saveError];
      throw e;
    }
  }

  /** Makes an invitation for one device, as this node's administrator: { id, role, made, expires, secret }, the secret being for its code. */
  invite(role = Role.WRITER, lifeSec = DEFAULT_INVITE_SEC) {
    if (!this.isAdmin) throw new Error(NOT_ADMIN);
    if (![Role.WRITER, Role.READER, Role.RENDEZVOUS].includes(role)) throw new Error('an invitation is for a writer, a reader or a rendezvous');
    if (!(lifeSec >= 1 && lifeSec <= MAX_INVITE_SEC)) throw new Error('an invitation is good for at most 30 days');
    this.listInvites();
    if (this.invites.length >= MAX_INVITES) throw new Error(`there are ${MAX_INVITES} invitations already; cancel some`);
    const secret = crypto.randomBytes(INVITE_SECRET_LEN);
    const key = inviteKey(secret, this.cfg.cluster);
    const id = idOf(key);
    if (this.invites.some((i) => i.id === id)) throw new Error('try again'); // 32 bits, by chance
    const made = this.nowSec();
    const i = { id, role, made, expires: made + Math.floor(lifeSec) };
    this.keepInvites([...this.invites, { ...i, key: key.toString('base64') }]);
    return { ...i, secret };
  }

  /** Takes an invitation back. */
  cancelInvite(id) {
    const rest = this.invites.filter((i) => i.id !== id);
    if (rest.length === this.invites.length) throw new Error(`there is no invitation ${id}`);
    this.keepInvites(rest);
  }

  /**
   * Lets in the member who proved that it has an invitation. Asking again, as after an
   * answer that got lost, gives the same; anybody else is refused.
   */
  redeem(id, member, join) {
    const i = this.invites.find((x) => x.id === id);
    if (!i || !this.isAdmin || !member) throw new Error('the invitation was cancelled');
    const old = this.record(member);
    if (i.used && i.member !== member) throw new Error('the invitation was used already, by another device');
    if (this.nowSec() >= i.expires) throw new Error('the invitation has expired');
    if (i.used) {
      if (old && old.role !== Role.REMOVED) return old;
      throw new Error('the invitation was used already');
    }
    // One they still had must not undo that.
    if (old && old.role === Role.REMOVED && old.at > i.made) throw new Error('this device was removed after the invitation was made');
    if ((i.role === Role.RENDEZVOUS) !== join.rendezvous) throw new Error(`the invitation is for a ${i.role}`);
    if (this.admins.has(member)) throw new Error('this device is an administrator');
    const owner = join.node && this.owner(join.node);
    if (owner && owner !== member) throw new Error("another member uses this device's node id");
    const before = this.records.get(member);
    const r = this.put(member, i.role, join.nick, join.node);
    try {
      this.keepInvites(this.invites.map((x) => (x.id === id ? { ...x, used: this.nowSec(), member, nick: join.nick } : x)));
    } catch (e) {
      if (before) this.records.set(member, before);
      else this.records.delete(member);
      this.index();
      throw e;
    }
    this.waiting.delete(member);
    return r;
  }

  /**
   * Answers a frame sealed for an invitation: null when it is no such thing, or
   * { answer, joined }, joined being the record of somebody who did not belong before.
   */
  answerInvitation(frame, { seeds, peers }) {
    const i = this.invites.find((x) => x.id === frameKey(frame));
    if (!i) return null;
    const codec = new Codec('', this.cfg.cluster, { key: Buffer.from(i.key, 'base64'), identity: this.self, alwaysSign: true, now: this.now });
    const f = codec.decodeJSON(frame);
    const ask = W.decodeJoin(f.body);
    codec.answerTo(f, ask.session);
    // Without it the answer could be read by whoever finds the code later.
    if (f.kind !== Kind.JOIN || !f.session) throw new Error('not a request to join');
    const before = this.role(f.member);
    let out;
    let joined = null;
    try {
      const r = this.redeem(i.id, f.member, ask);
      const first = isSet(this.ring) ? this.ring : { first: this.cfg.psk, bare: this.cfg.psk === '' };
      out = {
        role: r.role, admins: [...this.admins].sort(), seeds, peers, records: this.sorted(), rules: this.sortedRules(), private: this.sortedPrivate(),
        keys: this.ring.changes, first: first.first, bare: first.bare,
      };
      if (!before || before === Role.REMOVED) joined = r;
    } catch (e) {
      out = { refused: e.message };
    }
    return { answer: codec.message(Kind.JOINED, W.encodeJoined(out)).reply(f), joined };
  }

  /**
   * Asks the administrator's node that an invitation names to let this one in, and
   * keeps what it answers. Does nothing if this node has joined with it already.
   */
  async useInvitation(v, ask, dial) {
    const id = idOf(inviteKey(v.secret, v.cluster));
    if (this.joined && this.joined.invite === id) return;
    if (v.cluster !== this.cfg.cluster) throw new Error(`the invitation is for the cluster "${v.cluster}"`);
    if (this.nowSec() >= v.expires) throw new Error('the invitation has expired');
    const failed = [];
    for (const addr of v.addrs) {
      let answer;
      try {
        answer = await this.askToJoin(v, addr, ask, dial);
      } catch (e) {
        failed.push(`${addr}: ${e.message}`);
        continue;
      }
      if (answer.refused) throw new Error(answer.refused);
      this.join(v.admin, id, { ...answer, peers: [addr, ...answer.peers] });
      return;
    }
    throw new Error(failed.join('; '));
  }

  async askToJoin(v, addr, ask, dial) {
    const codec = new Codec('', v.cluster, { key: inviteKey(v.secret, v.cluster), identity: this.self, alwaysSign: true, now: this.now });
    let conn;
    try {
      conn = await dial(addr);
    } catch (e) {
      throw new Error(`the administrator's node cannot be reached: ${e.message}`);
    }
    try {
      conn.on('error', () => {});
      writeFrame(conn, codec.message(Kind.JOIN, W.encodeJoin({ ...ask, session: codec.sessionKey() })).proven());
      let raw;
      try {
        raw = await readFrame(conn);
      } catch {
        throw new Error("the administrator's node gave no answer: it does not know this invitation any more, or the "
          + 'clocks of the two devices differ by more than half a minute');
      }
      const f = codec.decodeJSON(raw);
      if (f.kind !== Kind.JOINED || f.member !== v.admin) {
        throw new Error('the answer is not from the administrator who made the invitation');
      }
      return W.decodeJoined(f.body);
    } finally {
      if (conn.destroy) conn.destroy();
    }
  }

  /** Takes over what an administrator answered. */
  join(admin, invite, j) {
    const admins = [...new Set([admin, ...j.admins.map(parseMember).filter(Boolean)])];
    this.joined = { admins, invite, seeds: j.seeds, contacts: [...new Set(j.peers)].slice(0, MAX_CONTACTS) };
    for (const a of admins) this.admins.add(a);
    this.ring = { ...newRing(), first: j.first, bare: j.bare, given: this.cfg.psk };
    this.takeKeys(j.keys);
    for (const r of j.records) {
      const by = recordAdmin(this.cfg.cluster, r);
      if (this.admins.has(by) && Object.values(Role).includes(r.role)) this.records.set(r.member, { ...r, admin: by });
    }
    for (const r of j.rules) {
      const by = ruleFault(r) ? '' : ruleAdmin(this.cfg.cluster, r);
      if (this.admins.has(by)) this.rules.set(r.prefix, { ...r, admin: by });
    }
    for (const r of j.private) {
      const by = privateFault(r) ? '' : privateAdmin(this.cfg.cluster, r);
      if (this.admins.has(by)) this.privates.set(r.prefix, { ...r, admin: by });
    }
    this.index();
    this.indexRules();
    this.indexPrivate();
    this.save();
  }
}

module.exports = { Invitations, DEFAULT_INVITE_SEC, MAX_INVITE_SEC };
