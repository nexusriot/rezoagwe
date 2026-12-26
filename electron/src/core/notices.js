'use strict';

const { seedList } = require('./lists');

/*
 * What a person is told while they look at something else: messages to them, devices
 * that ask to join, and changes of keys they chose. This decides when and in what
 * words; main.js puts it on the screen. Values never appear: a notice can be seen by
 * whoever walks past, and stays in the system's history.
 */

/** How long to wait for more of the same before showing it. */
const GATHER_MS = 700;
/** The shortest time between two notices of one kind, so that a busy key is no alarm. */
const QUIET_MS = 15_000;
const MAX_TEXT = 200;

// eslint-disable-next-line no-control-regex
const plain = (s) => String(s || '').replace(/[\u0000-\u001f\u007f-\u009f\u200e\u200f\u202a-\u202e\u2066-\u2069]+/g, ' ').trim();
const cut = (s, most = MAX_TEXT) => ([...s].length > most ? `${[...s].slice(0, most - 1).join('')}…` : s);

class Notices {
  /**
   * show({ group, title, body, screen }) puts one up in place of the last of its
   * group. settings() gives notifyMessages, notifyJoins and notifyKeys, the last being
   * beginnings of keys, comma separated, or * for every key. watching() says whether
   * the person is looking at the app.
   */
  constructor({ show, settings, watching, now = Date.now, later = setTimeout, cancel = clearTimeout }) {
    Object.assign(this, { show, settings, watching, now, later, cancel });
    this.groups = new Map(); // group -> { items, timer, shownAt }
  }

  /** Takes what the engine reports: { kind: 'message' | 'join' | 'key', … }. */
  take(n) {
    if (!this.wanted(n) || this.watching()) return;
    const group = n.kind === 'message' ? `message ${n.sender}` : n.kind;
    if (this.groups.size >= 256) this.reset();
    const g = this.groups.get(group) || { items: [], timer: null, shownAt: -Infinity };
    this.groups.set(group, g);
    g.items.push(n);
    if (g.items.length > 1000) g.items.shift();
    if (g.timer === null) g.timer = this.later(() => this.flush(group, g), Math.max(GATHER_MS, g.shownAt + QUIET_MS - this.now()));
  }

  wanted(n) {
    const s = this.settings();
    if (n.kind === 'message') return s.notifyMessages;
    if (n.kind === 'join') return s.notifyJoins;
    return n.kind === 'key' && seedList(s.notifyKeys).some((p) => p === '*' || n.key.startsWith(p));
  }

  flush(group, g) {
    g.timer = null;
    const items = g.items.filter((n) => this.wanted(n));
    g.items = [];
    if (!items.length || this.watching()) return; // seen meanwhile
    g.shownAt = this.now();
    this.show({ group, ...describeNotice(items) });
  }

  /** Forgets what waits, as when another cluster is opened. */
  reset() {
    for (const g of this.groups.values()) if (g.timer !== null) this.cancel(g.timer);
    this.groups.clear();
  }
}

/** Notices of one group in words. */
function describeNotice(items) {
  const last = items.at(-1);
  if (last.kind === 'message') {
    const from = cut(plain(last.nick) || last.sender, 60);
    return { screen: 'chat', title: items.length > 1 ? `${items.length} messages from ${from}` : `Message from ${from}`, body: cut(plain(last.text)) };
  }
  if (last.kind === 'join') {
    const who = [...new Set(items.map((n) => `${cut(plain(n.nick) || 'unnamed', 40)} (${n.member.slice(0, 8)})`))];
    return {
      screen: 'peers', title: who.length > 1 ? `${who.length} devices ask to join` : 'A device asks to join',
      body: cut(`${who.join(', ')}. Compare the member id before you approve.`),
    };
  }
  // The last thing that happened to each key.
  const keys = [...new Map(items.map((n) => [n.key, n])).values()].reverse();
  const names = keys.slice(0, 3).map((n) => `${cut(plain(n.key) || '(empty key)', 60)}${n.deleted ? ' (deleted)' : ''}`);
  if (keys.length > 3) names.push(`${keys.length - 3} more`);
  const by = new Set(keys.map((n) => n.by));
  return {
    screen: 'keys', title: keys.length > 1 ? `${keys.length} keys changed` : `Key ${keys[0].deleted ? 'deleted' : 'changed'}`,
    body: `${names.join(', ')}${by.size === 1 ? `, by ${cut(plain(keys[0].by), 40)}` : ''}`,
  };
}

module.exports = { Notices, describeNotice, GATHER_MS, QUIET_MS };
