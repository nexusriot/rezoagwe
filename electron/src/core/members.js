'use strict';

const fs = require('node:fs');
const path = require('node:path');
const crypto = require('node:crypto');
const {
  Identity, Role, parseMember, recordAdmin, newerRecord, ANY_WRITER, MAX_RULES, ruleFault, ruleAdmin,
} = require('../proto/identity');
const { CAP_RULES, CAP_PRIVATE, encodeRule, decodeRule } = require('../proto/wire');
const { Vault, Kind, LockedError } = require('./vault');
const { PrivateValues, parseReaders } = require('./private');

/*
 * Who belongs to a cluster, the twin of Go's pkg/members: this node's own key,
 * what the administrators decided about the others, and which node ids and
 * addresses go with which member.
 *
 * Without administrators it checks nobody, and everybody who has the pre-shared
 * key belongs.
 */

/** Stands for this node's own id among the administrators. */
const SELF = 'self';
const ADDR_MEMORY_MS = 30_000;
const WAITING_MEMORY_SEC = 600;
const MAX_WAITING = 128;
const MAX_ADDRS = 4096;
const OFFER_EVERY_MS = 30_000;
const MIN_PREFIX = 6;

const ROLES = Object.values(Role);
const belongs = (role) => role !== '' && role !== Role.REMOVED && role !== Role.RENDEZVOUS;
const writes = (role) => role === Role.ADMIN || role === Role.WRITER;
const byMember = (a, b) => (a.member < b.member ? -1 : 1);

class MemberList extends PrivateValues {
  /** cfg: path ('' keeps it in memory), vault, cluster, admins, node, nick, now, and psk, the key this node is started with. */
  constructor(cfg) {
    super();
    this.cfg = { path: '', cluster: '', admins: [], node: '', nick: '', psk: '', now: Date.now, ...cfg, vault: cfg.vault || new Vault() };
    this.now = this.cfg.now;
    /** Why an earlier file could not be used. This node then has a new key, and has to be approved again. */
    this.loadError = '';
    /** Why the file is not up to date, or ''. flush tries again. */
    this.saveError = '';
    /** An administrator other nodes go by while this one names none. */
    this.invited = '';
    this.records = new Map(); // member -> record, with the admin who made it
    this.rules = new Map(); // prefix -> write rule, with the admin who made it
    this.nodes = new Map(); // node id -> the member heard using it
    this.addrs = new Map(); // address -> { member, at }
    this.waiting = new Map();
    this.offered = new Map();
    this.admins = new Set();

    let save = this.load();
    save = this.settle(this.cfg.psk) || save;
    for (const a of this.cfg.admins.length || !this.joined ? this.cfg.admins : this.joined.admins) {
      const id = a === SELF ? this.self.member : parseMember(a);
      if (!id) throw new Error(`administrator "${a}": a member id is 32 hexadecimal digits`);
      this.admins.add(id);
    }
    this.index();
    this.indexRules();
    this.indexPrivate();
    if (this.isAdmin) {
      // Their own record is how administrators' node ids become known as theirs.
      const own = this.record(this.self.member);
      if (!own || own.node !== this.cfg.node) {
        this.put(this.self.member, Role.ADMIN, this.cfg.nick, this.cfg.node);
        save = true;
      }
    }
    if (save) this.flush(true); // a full disk is no reason not to run
  }

  /** Whether the file has to be written: there was none, or it is stored another way now. */
  load() {
    let data = null;
    if (this.cfg.path) {
      try {
        data = fs.readFileSync(this.cfg.path);
      } catch (e) {
        if (e.code !== 'ENOENT') throw e;
      }
    }
    if (data) {
      try {
        const { plain, current } = this.cfg.vault.open(Kind.MEMBERS, data);
        const f = JSON.parse(plain.toString('utf8'));
        this.self = new Identity(f.key);
        for (const r of f.members || []) {
          const admin = recordAdmin(this.cfg.cluster, r);
          if (admin) this.records.set(r.member, { ...r, admin });
        }
        for (const raw of f.rules || []) {
          const r = decodeRule(raw);
          const admin = ruleFault(r) ? '' : ruleAdmin(this.cfg.cluster, r);
          if (admin) this.rules.set(r.prefix, { ...r, admin });
        }
        this.loadPrivate(f);
        this.loadJoining(f);
        return !current;
      } catch (e) {
        if (e instanceof LockedError) throw new LockedError(`${this.cfg.path}: ${e.message}`);
        this.loadError = e.message;
        this.records.clear();
        this.rules.clear();
        this.privates.clear();
        fs.renameSync(this.cfg.path, `${this.cfg.path}.corrupt-${Date.now()}`);
      }
    }
    this.self = new Identity();
    return true;
  }

  /** Replaces the file, synced: losing the key means having to be approved again. */
  save() {
    if (!this.cfg.path) return;
    try {
      this.write();
      this.saveError = '';
    } catch (e) {
      this.saveError = e.message;
      throw e;
    }
  }

  /** Tries a save that failed again; true if that settled it. */
  flush(owed = this.saveError !== '') {
    if (!owed) return false;
    try {
      this.save();
      return true;
    } catch {
      return false;
    }
  }

  write() {
    const file = { key: this.self.secret, members: this.sorted(true), ...(this.rules.size ? { rules: this.sortedRules(true).map(encodeRule) } : {}), ...this.storedPrivate(), ...this.storedJoining() };
    const data = this.cfg.vault.seal(Kind.MEMBERS, Buffer.from(JSON.stringify(file)));
    fs.mkdirSync(path.dirname(this.cfg.path), { recursive: true });
    const tmp = `${this.cfg.path}.tmp`;
    const fd = fs.openSync(tmp, 'w', 0o600);
    try {
      fs.writeFileSync(fd, data);
      fs.fsyncSync(fd);
    } finally {
      fs.closeSync(fd);
    }
    fs.renameSync(tmp, this.cfg.path);
  }

  /** The records that count, or all that are kept, as they are passed on. */
  sorted(all = false) {
    return [...this.records.values()].filter((r) => all || this.admins.has(r.admin))
      .map(({ admin, ...r }) => r).sort(byMember);
  }

  /**
   * The decision that holds about a member. One by somebody who is no
   * administrator any more is kept, in case they are again, but does not hold.
   */
  record(member) {
    const r = this.records.get(member);
    return r && this.admins.has(r.admin) ? r : null;
  }

  /** Works out what is asked for on every packet, after every change of the records. */
  index() {
    const h = crypto.createHash('sha256');
    this.listed = new Map();
    for (const r of this.sorted()) {
      h.update(`${r.sig}\n`);
      // A node that lost its key keeps its node id and is approved a second time.
      const other = this.listed.get(r.node);
      if (r.node && (!other || r.at > other.at)) this.listed.set(r.node, r);
    }
    this.hashed = h.digest('hex').slice(0, 32);
  }

  /** Whether there are administrators, and so whether anybody is checked. */
  get managed() { return this.admins.size > 0; }

  get isAdmin() { return this.admins.has(this.self.member); }

  /** A member's role, or '' while nobody decided. */
  role(member) {
    if (this.admins.has(member)) return Role.ADMIN;
    const r = this.record(member);
    return !r || r.role === Role.ADMIN ? '' : r.role; // a role only the settings give
  }

  get selfRole() { return this.role(this.self.member); }

  /** Whether a member is talked to. */
  belongs(member) { return belongs(this.role(member)); }

  /** Whether what a member sends into the store is taken. */
  mayWrite(member) { return writes(this.role(member)); }

  /** Whether this node may write. */
  get writable() { return !this.managed || writes(this.selfRole); }

  /** The member a node id belongs to, if that is known. */
  owner(node) {
    const listed = this.listed.get(node);
    if (listed) return listed.member;
    return node === this.cfg.node ? this.self.member : this.nodes.get(node);
  }

  /** Whether a member may use a node id, which is then theirs. */
  claim(node, member) {
    if (!node) return true;
    const owner = this.owner(node);
    if (owner) return owner === member;
    if (this.nodes.size >= MAX_ADDRS) this.nodes.clear();
    this.nodes.set(node, member);
    return true;
  }

  /**
   * Whether a member can have signed a value with this node id in its version, or
   * '' for one that names no author. Values outlive memberships, so those of
   * somebody who was removed since still count.
   */
  wrote(node, member) {
    if (!member || (!this.role(member) && member !== this.self.member)) return false;
    const r = this.record(member);
    if (!node || (r && r.node === node)) return true; // approved a second time, with another key, the id is on both records
    const owner = this.owner(node);
    return !owner || owner === member;
  }

  /** The name a member was approved or asked to join under, or ''. */
  nickOf(member) {
    return (this.record(member) || this.waiting.get(member) || {}).nick || '';
  }

  /** Records that a member was heard at an address; false when another one was only just heard there. */
  at(addr, member) {
    const now = this.now();
    const held = this.memberAt(addr);
    if (held && held !== member) return false;
    if (this.addrs.size >= MAX_ADDRS && !this.addrs.has(addr)) {
      for (const [a, c] of this.addrs) if (now - c.at >= ADDR_MEMORY_MS) this.addrs.delete(a);
      if (this.addrs.size >= MAX_ADDRS) this.addrs.clear();
    }
    this.addrs.set(addr, { member, at: now });
    return true;
  }

  /** The member lately heard at an address, or ''. */
  memberAt(addr) {
    const c = this.addrs.get(addr);
    return c && this.now() - c.at < ADDR_MEMORY_MS ? c.member : '';
  }

  /** Whether what the cluster holds may be sent to an address. */
  trusted(addr) { return !this.managed || this.belongs(this.memberAt(addr)); }

  /** Lists somebody nobody decided about; true if they are new. */
  wait(w) {
    const known = this.waiting.has(w.member);
    if (!known && this.waiting.size >= MAX_WAITING) {
      this.waiting.delete([...this.waiting.values()].reduce((a, b) => (b.seen < a.seen ? b : a)).member);
    }
    this.waiting.set(w.member, { ...w, seen: Math.floor(this.now() / 1000) });
    return !known;
  }

  /** Names the list as it stands, so that two nodes can tell whether theirs is the same. */
  get hash() { return this.managed ? this.hashed : ''; }

  /**
   * The list and both kinds of rules for a peer that has others, going by the hashes in its
   * hello, or null if it has the same or was sent these a moment ago.
   */
  offer(addr, h) {
    // One that does not know rules would never have the same.
    if (!this.managed || (h.members === this.hashed && (h.rules === this.ruleHash || !h.caps.includes(CAP_RULES))
      && (h.private === this.privateHash || !h.caps.includes(CAP_PRIVATE)))) return null;
    const ours = this.hashed + this.ruleHash + this.privateHash;
    const o = this.offered.get(addr);
    if (o && o.hash === ours && this.now() - o.at < OFFER_EVERY_MS) return null;
    if (this.offered.size >= MAX_ADDRS) this.offered.clear();
    this.offered.set(addr, { hash: ours, at: this.now() });
    const member = this.memberAt(addr);
    if (member && this.role(member) === Role.REMOVED) return { records: this.only(member), rules: [], private: [] };
    return { records: this.sorted(), rules: this.sortedRules(), private: this.sortedPrivate() };
  }

  /** What somebody who was removed is told: that, and nothing about others. */
  only(member) {
    return this.sorted().filter((r) => r.member === member);
  }

  /** Takes in what a peer passed on; true if anything changed. Throws if that could not be saved. */
  merge(records) {
    let changed = false;
    for (const r of records) {
      const old = this.record(r.member);
      if (old && !newerRecord(r, old)) continue;
      if (parseMember(r.member) !== r.member || !ROLES.includes(r.role)) continue;
      if (!this.managed) {
        // Worth knowing, but not worth believing: anybody can sign a list.
        if (!this.invited) this.invited = recordAdmin(this.cfg.cluster, r);
        continue;
      }
      const admin = recordAdmin(this.cfg.cluster, r);
      if (!this.admins.has(admin)) continue;
      this.records.set(r.member, { ...r, admin });
      this.waiting.delete(r.member);
      changed = true;
    }
    if (changed) {
      this.index();
      this.save();
    }
    return changed;
  }

  // ---- write rules -------------------------------------------------------
  //
  // They say who may change which keys, and are kept, passed on and believed like
  // the decisions about members. Go's pkg/members/rules.go.

  /** The rules that count, or all that are kept, those that are off included. */
  sortedRules(all = false) {
    return [...this.rules.values()].filter((r) => all || this.admins.has(r.admin))
      .map(({ admin, ...r }) => r).sort((a, b) => (a.prefix < b.prefix ? -1 : 1));
  }

  /** Works out what is asked for on every write. */
  indexRules() {
    const all = this.sortedRules();
    this.inForce = new Map(all.filter((r) => !r.off).map((r) => [r.prefix, r]));
    this.ruleLens = [...new Set([...this.inForce.keys()].map((p) => p.length))].sort((a, b) => b - a);
    /** Names the rules as they stand; '' when there never was one. */
    this.ruleHash = all.length
      ? crypto.createHash('sha256').update(all.map((r) => r.sig).sort().join('\n')).digest('hex').slice(0, 32) : '';
  }

  /** The rule that holds for a key, the one with the longest prefix, or null. */
  ruleFor(key) {
    for (const n of this.ruleLens) {
      const r = n <= key.length && this.inForce.get(key.slice(0, n));
      if (r) return r;
    }
    return null;
  }

  /** Whether the rules let a member write a key. Whether they may write at all is a question of their role. */
  mayChange(key, member) {
    const r = this.ruleFor(key);
    return !r || r.writers.includes(ANY_WRITER) || (!!member && (this.admins.has(member) || r.writers.includes(member)));
  }

  /** A member as people are told of them. */
  named(member) {
    const nick = this.nickOf(member);
    return nick ? `"${nick}" (${member.slice(0, 8)})` : member.slice(0, 8);
  }

  /** Those a rule lets write, in words. */
  writersOf(r) {
    if (r.writers.includes(ANY_WRITER)) return 'every writer';
    const most = 4;
    const who = r.writers.slice(0, most).map((m) => this.named(m));
    if (r.writers.length > most) who.push(`${r.writers.length - most} more`);
    return who.length ? `${who.join(', ')} and administrators` : 'administrators';
  }

  /** Takes in the rules a peer passed on; true if anything changed. Throws if that could not be saved. */
  mergeRules(rules) {
    if (!this.managed) return false;
    let changed = false;
    for (const r of rules) {
      const old = this.rules.get(r.prefix);
      if (old ? this.admins.has(old.admin) && !newerRecord(r, old) : this.rules.size >= MAX_RULES) continue;
      const admin = ruleFault(r) ? '' : ruleAdmin(this.cfg.cluster, r);
      if (!this.admins.has(admin)) continue;
      this.rules.set(r.prefix, { ...r, admin });
      changed = true;
    }
    if (changed) {
      this.indexRules();
      this.save();
    }
    return changed;
  }

  /**
   * Decides who may change the keys that start with a prefix, as this node's
   * administrator. Writers are member ids or the starts of known ones, or
   * ANY_WRITER alone; with none only administrators may. off takes the rule away.
   */
  setRule(prefix, writers, off = false) {
    if (!this.isAdmin) throw new Error('this node is not an administrator of the cluster');
    const ids = [...new Set(writers.map((w) => (w === ANY_WRITER ? w : this.find(w))))].sort();
    const before = this.rules.get(prefix);
    const bare = { prefix, writers: ids, off, seq: (before ? before.seq : 0) + 1, at: Math.floor(this.now() / 1000) };
    const fault = ruleFault(bare);
    if (fault) throw new Error(fault);
    if (off && (!before || before.off || !this.admins.has(before.admin))) throw new Error(`there is no rule for "${prefix}"`);
    if (!before && this.rules.size >= MAX_RULES) throw new Error(`a cluster can have rules for ${MAX_RULES} prefixes`);
    const unsaved = this.saveError;
    const r = this.self.signRule(this.cfg.cluster, bare);
    this.rules.set(prefix, { ...r, admin: this.self.member });
    this.indexRules();
    try {
      this.save();
    } catch (e) {
      // Nobody was told yet, so nothing was decided.
      if (before) this.rules.set(prefix, before);
      else this.rules.delete(prefix);
      this.indexRules();
      this.saveError = unsaved;
      throw e;
    }
    return r;
  }

  /** Gives a member a role, as this node's administrator. `member` may be the start of a known id. */
  decide(member, role) {
    if (!this.isAdmin) throw new Error('this node is not an administrator of the cluster');
    if (role === Role.ADMIN || !ROLES.includes(role)) throw new Error('a role is writer, reader, rendezvous or removed');
    const id = this.find(member);
    if (this.admins.has(id)) throw new Error("an administrator's role is set in the settings of the nodes");
    const { nick = '', node = '', rendezvous = false } = this.waiting.get(id) || this.record(id) || {};
    const before = this.records.get(id);
    const unsaved = this.saveError;
    const r = this.put(id, rendezvous && writes(role) ? Role.RENDEZVOUS : role, nick, node); // that is what was approved
    try {
      this.save();
    } catch (e) {
      // Nobody was told yet, so nothing was decided.
      if (before) this.records.set(id, before);
      else this.records.delete(id);
      this.index();
      this.saveError = unsaved; // the file has what there was
      throw e;
    }
    this.waiting.delete(id);
    return r;
  }

  put(member, role, nick, node) {
    const before = this.records.get(member);
    const r = this.self.signMember(this.cfg.cluster, {
      member, role, nick, node, seq: (before ? before.seq : 0) + 1, at: Math.floor(this.now() / 1000),
    });
    this.records.set(member, { ...r, admin: this.self.member });
    this.index();
    return r;
  }

  find(s) {
    const id = parseMember(s);
    if (id) return id;
    const prefix = String(s || '').replace(/-/g, '').toLowerCase();
    if (prefix.length < MIN_PREFIX) throw new Error(`give at least the first ${MIN_PREFIX} digits of a member id`);
    const found = [...new Set([...this.records.keys(), ...this.waiting.keys()])].filter((m) => m.startsWith(prefix));
    if (found.length > 1) throw new Error(`more than one member id starts with ${prefix}`);
    if (!found.length) throw new Error(`no such member: ${prefix}`);
    return found[0];
  }

  /** Everything a person needs to see. */
  overview() {
    const at = new Map();
    for (const addr of this.addrs.keys()) at.set(this.memberAt(addr), addr);
    const cutoff = Math.floor(this.now() / 1000) - WAITING_MEMORY_SEC;
    for (const [m, w] of this.waiting) if (w.seen < cutoff) this.waiting.delete(m);
    const members = this.sorted().filter((r) => this.role(r.member))
      .map((r) => ({ member: r.member, role: this.role(r.member), nick: r.nick, node: r.node, since: r.at }));
    for (const a of this.admins) if (!this.record(a)) members.push({ member: a, role: Role.ADMIN, nick: '', node: '', since: 0 });
    return {
      managed: this.managed,
      self: this.self.member,
      role: this.selfRole,
      admin: this.isAdmin,
      admins: [...this.admins].sort(),
      members: members.map((m) => ({ ...m, addr: at.get(m.member) || '' })).sort(byMember),
      waiting: [...this.waiting.values()].sort(byMember),
      rules: this.sortedRules().filter((r) => !r.off).map((r) => ({ prefix: r.prefix, writers: r.writers, who: this.writersOf(r) })),
      private: this.listPrivate(),
      invites: this.listInvites(),
      invited: this.invited,
      loadError: this.loadError,
      saveError: this.saveError,
    };
  }
}

/**
 * Reads whom a rule lets write as a person says it: member ids, or one word:
 * anyone that may write at all, admins alone, or off for no rule. Null if nobody
 * is named.
 */
function parseWriters(words) {
  if (words.length === 1) {
    const one = { anyone: [[ANY_WRITER], false], [ANY_WRITER]: [[ANY_WRITER], false], admins: [[], false], off: [[], true] }[words[0].toLowerCase()];
    if (one) return { writers: one[0], off: one[1] };
  }
  return words.length ? { writers: words, off: false } : null;
}

module.exports = { parseWriters, parseReaders, MemberList, SELF, ADDR_MEMORY_MS };
