'use strict';

const fs = require('node:fs');
const path = require('node:path');
const crypto = require('node:crypto');
const { parseMember } = require('../proto/identity');
const { MAX_CHAT_HISTORY } = require('../proto/wire');
const { SELF } = require('./members');
const { seedList } = require('./lists');

const DEFAULTS = Object.freeze({
  nick: 'desktop',
  durability: 'snapshot',
  port: 3137,
  advertiseHost: '',
  seeds: ':9999',
  psk: '',
  pskAccept: '',
  allowUnencrypted: false,
  admins: '',
  encryptStorage: false,
  cluster: 'rezoagwe',
  bootstrapPort: 9999,
  bootstrapMembersOnly: false,
  tombstoneTtlSec: 0,
  maxValueBytes: 0,
  maxKeys: 0,
  repairRate: 0,
  chatHistory: 5000,
  autoStartNode: true,
  autoStartBootstrap: false,
  closeToTray: false,
  startAtLogin: false,
  notifyMessages: true,
  notifyJoins: true,
  notifyKeys: '',
  windowState: { width: 1280, height: 860, x: null, y: null, maximized: false },
});

/** The administrators as typed, or null if one of them is not a member id. */
function adminList(admins) {
  const ids = seedList(admins).map((a) => (a.toLowerCase() === SELF ? SELF : parseMember(a)));
  return ids.includes(null) ? null : ids;
}

const isHistory = (v) => isLimit(v) && Number(v) <= MAX_CHAT_HISTORY;

/** A storage limit: a whole number, 0 meaning none. */
const isLimit = (v) => Number.isSafeInteger(Number(v)) && Number(v) >= 0 && String(v).trim() !== '';

const ipv6Literal = (h) => String(h ?? '').includes(':');

/**
 * The values as they should be stored: surrounding whitespace off every text
 * field, and blanks replaced from the defaults.
 *
 * The cluster name and the key feed the framing key, so a stray space is not
 * cosmetic — it changes the key and the node stops talking to every peer, with
 * nothing on screen to show why. Paste is exactly the source of one: copying a
 * key out of a terminal picks up the trailing newline.
 */
function sanitize(s, fallback = DEFAULTS) {
  const port = Number(s.port);
  const bootstrapPort = Number(s.bootstrapPort);
  const ttl = Number(s.tombstoneTtlSec);
  return {
    durability: ['snapshot','journal','journal-sync'].includes(s.durability) ? s.durability : fallback.durability,
    nick: String(s.nick ?? '').trim() || fallback.nick,
    port: Number.isInteger(port) && port > 0 && port <= 65535 ? port : fallback.port,
    // The sockets are udp4: an IPv6 host would be advertised to a cluster
    // that then sends to an address this node never listens on.
    advertiseHost: ipv6Literal(s.advertiseHost) ? fallback.advertiseHost : String(s.advertiseHost ?? '').trim(),
    seeds: String(s.seeds ?? '').trim(),
    psk: String(s.psk ?? '').trim(),
    pskAccept: String(s.pskAccept ?? '').trim(),
    allowUnencrypted: s.allowUnencrypted === true,
    admins: adminList(s.admins) ? adminList(s.admins).join(', ') : fallback.admins,
    encryptStorage: s.encryptStorage === true,
    cluster: String(s.cluster ?? '').trim() || fallback.cluster,
    bootstrapPort: Number.isInteger(bootstrapPort) && bootstrapPort > 0 && bootstrapPort <= 65535
      ? bootstrapPort
      : fallback.bootstrapPort,
    tombstoneTtlSec: Number.isFinite(ttl) && ttl >= 0 ? Math.floor(ttl) : 0,
    maxValueBytes: isLimit(s.maxValueBytes) ? Number(s.maxValueBytes) : fallback.maxValueBytes,
    maxKeys: isLimit(s.maxKeys) ? Number(s.maxKeys) : fallback.maxKeys,
    repairRate: isLimit(s.repairRate) ? Number(s.repairRate) : fallback.repairRate,
    chatHistory: isHistory(s.chatHistory) ? Number(s.chatHistory) : fallback.chatHistory,
    bootstrapMembersOnly: s.bootstrapMembersOnly === true,
    autoStartNode: s.autoStartNode !== false,
    autoStartBootstrap: s.autoStartBootstrap === true,
    closeToTray: s.closeToTray === true,
    startAtLogin: s.startAtLogin === true,
    notifyMessages: s.notifyMessages !== false,
    notifyJoins: s.notifyJoins !== false,
    notifyKeys: String(s.notifyKeys ?? '').trim(),
    windowState: { ...DEFAULTS.windowState, ...(s.windowState || fallback.windowState) },
  };
}

/**
 * What sanitize would not keep, phrased for the person who typed it.
 *
 * Refusing a value is only half an answer: the form repaints from the stored
 * settings, so a refused port simply snaps back while the toast says "Settings
 * applied". Saying nothing teaches people that the field does not work.
 *
 * Trimming is deliberately not reported. It is documented on the screen, it is
 * what the user wanted, and naming it on every paste would bury the messages
 * that matter.
 */
function refusals(s, fallback = DEFAULTS) {
  const out = [];
  const port = Number(s.port);
  const bootstrapPort = Number(s.bootstrapPort);
  if (!(Number.isInteger(port) && port > 0 && port <= 65535)) {
    out.push(`node port ${s.port} is not a usable port, kept ${fallback.port}`);
  }
  if (!(Number.isInteger(bootstrapPort) && bootstrapPort > 0 && bootstrapPort <= 65535)) {
    out.push(`bootstrap port ${s.bootstrapPort} is not a usable port, kept ${fallback.bootstrapPort}`);
  }
  if (!String(s.nick ?? '').trim()) out.push(`nickname cannot be blank, kept ${fallback.nick}`);
  if (ipv6Literal(s.advertiseHost)) {
    out.push(`advertise host ${String(s.advertiseHost).trim()} is IPv6; the desktop client speaks IPv4 only, kept ${fallback.advertiseHost || 'the detected LAN address'}`);
  }
  for (const [name, label] of [['maxValueBytes', 'largest value'], ['maxKeys', 'most keys'], ['repairRate', 'repair rate']]) {
    if (s[name] !== undefined && !isLimit(s[name])) {
      out.push(`${label} must be a whole number, 0 for no limit, kept ${fallback[name]}`);
    }
  }
  if (s.chatHistory !== undefined && !isHistory(s.chatHistory)) {
    out.push(`lines of chat to keep must be a whole number up to ${MAX_CHAT_HISTORY}, kept ${fallback.chatHistory}`);
  }
  if (s.admins !== undefined && !adminList(s.admins)) {
    out.push(`administrators are member ids of 32 digits, or "self", kept ${fallback.admins || 'none'}`);
  }
  if (!String(s.cluster ?? '').trim()) out.push(`cluster name cannot be blank, kept ${fallback.cluster}`);
  return out;
}

function limitsOf(s) {
  return { maxValueBytes: s.maxValueBytes || 0, maxKeys: s.maxKeys || 0 };
}

/** The key, and what else is taken while the cluster changes to another one or to encryption. */
function codecConfig(s) {
  return {
    psk: s.psk,
    cluster: s.cluster,
    acceptPsks: s.pskAccept ? [s.pskAccept] : [],
    allowUnencrypted: !!s.allowUnencrypted,
  };
}

function toNodeConfig(s) {
  return {
    ...codecConfig(s),
    ...(s.durability && s.durability!=='snapshot' ? {durability:s.durability} : {}),
    ...(s.maxValueBytes || s.maxKeys ? { limits: limitsOf(s) } : {}),
    ...(s.repairRate ? { repairRate: s.repairRate } : {}),
    ...(s.chatHistory ? { chatHistory: s.chatHistory } : {}),
    advertiseHost: s.advertiseHost,
    port: s.port,
    nick: s.nick,
    seeds: seedList(s.seeds),
    admins: adminList(s.admins) || [],
    tombstoneTtlSec: s.tombstoneTtlSec,
  };
}

function toBootstrapConfig(s) {
  return { port: s.bootstrapPort, membersOnly: !!s.bootstrapMembersOnly, ...codecConfig(s) };
}

function codecChanged(previous, updated) {
  return ['psk', 'cluster', 'pskAccept', 'allowUnencrypted'].some((k) => (previous[k] || '') !== (updated[k] || ''));
}

/** Which settings are baked into a running socket or codec, and so need a restart to take effect. */
function nodeNeedsRestart(previous, updated) {
  if (previous.durability !== updated.durability || !previous.encryptStorage !== !updated.encryptStorage) return true;
  return previous.port !== updated.port
    || codecChanged(previous, updated)
    || previous.advertiseHost !== updated.advertiseHost
    || previous.seeds !== updated.seeds
    || (previous.admins || '') !== (updated.admins || '')
    || (previous.chatHistory || 0) !== (updated.chatHistory || 0)
    || previous.tombstoneTtlSec !== updated.tombstoneTtlSec;
}

function bootstrapNeedsRestart(previous, updated) {
  return previous.bootstrapPort !== updated.bootstrapPort || !previous.encryptStorage !== !updated.encryptStorage || codecChanged(previous, updated)
    || !previous.bootstrapMembersOnly !== !updated.bootstrapMembersOnly
    || (updated.bootstrapMembersOnly && (previous.admins || '') !== (updated.admins || ''));
}

/** Settings that go into the system's secret storage when there is one. */
const SECRET_SETTINGS = ['psk', 'pskAccept'];

/**
 * Settings on disk as one JSON file, written atomically so a crash cannot
 * truncate it.
 *
 * Keys are kept in it only as the system's secret storage encrypted them, under
 * `sealed`. One that cannot be decrypted right now stays there as it is and is
 * named in `unreadable`: it may well be readable once a keyring is unlocked.
 */
class SettingsStore {
  constructor(filePath, secrets = null) {
    this.path = filePath;
    this.secrets = secrets;
    this.sealed = {};
    this.unreadable = new Set();
    /** What stored data is, or was, encrypted with. Never part of get(). */
    this.storageKey = '';
    this.value = this.read();
  }

  read() {
    let text;
    try {
      text = fs.readFileSync(this.path, 'utf8');
    } catch {
      return { ...DEFAULTS };
    }
    let raw;
    try {
      raw = { ...DEFAULTS, ...JSON.parse(text) };
    } catch {
      // It may hold the only copy of the key to the stored data.
      try { fs.copyFileSync(this.path, `${this.path}.corrupt-${Date.now()}`); } catch { /* as before */ }
      return { ...DEFAULTS };
    }
    this.sealed = raw.sealed && typeof raw.sealed === 'object' ? { ...raw.sealed } : {};
    const plain = SECRET_SETTINGS.some((name) => raw[name]);
    this.value = sanitize({ ...raw, ...this.unseal(Object.keys(this.sealed)) });
    if (plain && this.secrets) this.write(); // from before keys were kept there
    return this.value;
  }

  unseal(names) {
    const out = {};
    for (const name of names) {
      try {
        if (!this.secrets) throw new Error('no secret storage');
        const text = this.secrets.decrypt(this.sealed[name]);
        this.unreadable.delete(name);
        if (name === 'storageKey') this.storageKey = text;
        else if (SECRET_SETTINGS.includes(name)) out[name] = text;
      } catch {
        this.unreadable.add(name);
      }
    }
    return out;
  }

  /** Tries again what could not be decrypted. True if anything can be now. */
  retry() {
    const before = this.unreadable.size;
    this.value = sanitize({ ...this.value, ...this.unseal([...this.unreadable]) }, this.value);
    return this.unreadable.size < before;
  }

  get() {
    return this.value;
  }

  save(partial) {
    this.value = sanitize({ ...this.value, ...partial }, this.value);
    for (const name of SECRET_SETTINGS) if (this.value[name]) this.unreadable.delete(name);
    try {
      this.write();
    } catch {
      // An unwritable settings file must not stop the app; the value still
      // applies for this session.
    }
    return this.value;
  }

  /** Throws if the key could not be stored: data encrypted with it would be lost. */
  setStorageKey(key) {
    if (!this.secrets) throw new Error('This system has no secret storage to keep the key in');
    const previous = [this.storageKey, this.sealed.storageKey, this.unreadable.has('storageKey')];
    this.storageKey = key;
    this.unreadable.delete('storageKey');
    try {
      this.write();
    } catch (e) {
      [this.storageKey, this.sealed.storageKey] = previous;
      if (previous[2]) this.unreadable.add('storageKey');
      throw new Error(`The storage key could not be saved: ${e.message}`);
    }
  }

  /** With no secret storage left there is nowhere to keep another one either. */
  forgetStorageKey() {
    this.storageKey = '';
    delete this.sealed.storageKey;
    this.unreadable.delete('storageKey');
    this.save({ encryptStorage: false });
  }

  write() {
    const stored = { ...this.value };
    if (this.secrets) {
      const secrets = { psk: this.value.psk, pskAccept: this.value.pskAccept, storageKey: this.storageKey };
      for (const [name, text] of Object.entries(secrets)) {
        if (this.unreadable.has(name)) continue;
        if (text) this.sealed[name] = this.secrets.encrypt(text);
        else delete this.sealed[name];
      }
      for (const name of SECRET_SETTINGS) delete stored[name];
    }
    if (Object.keys(this.sealed).length) stored.sealed = this.sealed;
    fs.mkdirSync(path.dirname(this.path), { recursive: true });
    const tmp = `${this.path}.tmp`;
    const fd = fs.openSync(tmp, 'w', 0o600);
    try {
      fs.writeFileSync(fd, JSON.stringify(stored, null, 2));
      fs.fsyncSync(fd); // it may hold the only copy of the storage key
    } finally {
      fs.closeSync(fd);
    }
    fs.renameSync(tmp, this.path);
  }
}

const newStorageKey = () => crypto.randomBytes(32).toString('hex');

/**
 * What an import says it did. A merge from another cluster can outrank every
 * replica here — export and import are the documented way to migrate between
 * clusters, so it is allowed, but it is named rather than passed over.
 */
function importMessage(applied, fromCluster, currentCluster, { refused = 0, refusal = '' } = {}) {
  let base = `Imported ${applied} entr${applied === 1 ? 'y' : 'ies'}`;
  if (refused > 0) base += `, refused ${refused} (${refusal})`;
  return fromCluster && fromCluster !== currentCluster ? `${base}, from cluster ${fromCluster}, not ${currentCluster}` : base;
}

module.exports = {
  isLimit,
  limitsOf,
  importMessage,
  refusals,
  DEFAULTS,
  SettingsStore,
  newStorageKey,
  sanitize,
  seedList,
  toNodeConfig,
  toBootstrapConfig,
  nodeNeedsRestart,
  bootstrapNeedsRestart,
};
