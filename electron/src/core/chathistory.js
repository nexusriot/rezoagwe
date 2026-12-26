'use strict';

const fs = require('node:fs');
const path = require('node:path');
const { createHash } = require('node:crypto');
const W = require('../proto/wire');
const { ChatKind } = W;
const { chatAuthor } = require('../proto/identity');
const { Vault, Kind } = require('./vault');
const { syncDir } = require('./journal');

/** The newest lines, which are also in the state file and on the screen. */
const CHAT_RING = 500;

const chatPath = (stateFile) => `${stateFile}.chat`;

const said = (e) => e.kind === ChatKind.MESSAGE || e.kind === ChatKind.ACTION;

/** A line without its signature, of which one line can have several. */
const bare = (e) => JSON.stringify(W.encodeChatEntry({ ...e, key: '', sig: '' }));

const byTime = (a, b) => a.ts - b.ts;

/** The broadcast a line was made from. */
const messageOf = (e) => ({
  sender: e.sender, nick: e.nick, text: e.text, ts: e.ts, action: e.kind === ChatKind.ACTION,
  seq: e.seq, node: e.node, key: e.key || '', sig: e.sig || '',
});

/**
 * The conversation: Go's model/chathistory.go, with the same file.
 *
 * The state holds the last CHAT_RING lines and is rewritten as a whole. What is
 * older is only in memory and in a file of its own, one line each, that is
 * appended to: <state file>.chat.
 */
class ChatHistory {
  /** file is '' for a node that keeps nothing on disk. */
  constructor({ file = '', keep = 0, vault = new Vault(), syncs = false } = {}) {
    this.file = file;
    this.keep = Math.min(Number(keep) || 0, W.MAX_CHAT_HISTORY);
    this.vault = vault;
    this.syncs = syncs;
    this.lines = [];
    /** Lines in the file, and the ones that are not yet, in the order they came. */
    this.stored = 0;
    this.pending = [];
    /** The file has to be written anew. */
    this.rewrite = false;
    /** Whether some peer has given all it had, so that only what is new is asked for. */
    this.full = false;
  }

  get filed() { return this.file !== '' && this.keep > CHAT_RING; }

  /** Whether the file is behind, or not encrypted the way it would be now. */
  get owed() { return this.filed && (this.rewrite || this.pending.length > 0); }

  /** Reads the file, and adds what only the state has. Throws if some of it could not be read, having read the rest. */
  open(state) {
    let failed = null;
    if (this.filed) {
      try {
        this.load();
      } catch (e) {
        failed = e;
      }
      this.full = this.lines.length > 0;
      this.merge(state);
    } else {
      if (this.file) fs.rmSync(this.file, { force: true }); // kept no longer
      this.lines = [...state];
    }
    this.trim();
    if (failed) throw failed;
  }

  load() {
    let data;
    try {
      data = fs.readFileSync(this.file);
    } catch (e) {
      if (e.code === 'ENOENT') return;
      throw e;
    }
    let bad = 0;
    let start = 0;
    for (let end = data.indexOf(10); end >= 0; end = data.indexOf(10, start)) {
      this.stored++;
      try {
        const { entry, current } = this.decode(data.subarray(start, end));
        if (!current) this.rewrite = true;
        this.lines.push(entry);
      } catch {
        bad++;
      }
      start = end + 1;
    }
    if (start < data.length) this.rewrite = true; // cut off while it was written
    // Recovered lines are appended late. The sort keeps the order within a second.
    this.lines.sort((a, b) => byTime(a, b) || (a.sender === b.sender && a.seq && b.seq ? a.seq - b.seq : 0));
    if (!bad) return;
    this.rewrite = true;
    const backup = `${this.file}.corrupt-${Date.now()}`;
    try {
      fs.writeFileSync(backup, data, { mode: 0o600 });
    } catch (e) {
      throw new Error(`chat history: ${bad} line(s) cannot be read, and setting them aside failed: ${e.message}`);
    }
    throw new Error(`chat history: ${bad} line(s) cannot be read; the file as it was is ${backup}`);
  }

  decode(line) {
    const raw = line[0] === 0x7b ? line : Buffer.from(line.toString('latin1'), 'base64');
    const { plain, current } = this.vault.open(Kind.CHAT, raw);
    return { entry: W.decodeChatEntry(JSON.parse(plain.toString('utf8'))), current };
  }

  encode(entries) {
    return entries.map((e) => {
      const line = JSON.stringify(W.encodeChatEntry(e));
      return `${this.vault.seals ? this.vault.seal(Kind.CHAT, Buffer.from(line)).toString('base64') : line}\n`;
    }).join('');
  }

  /** Brings the file up to date. The persister calls it as part of every save, one at a time. */
  async save() {
    if (!this.owed) return;
    const taken = this.pending.length;
    let lines = this.stored + taken;
    // A quarter more than is kept may pile up, so that not every line costs a new file.
    const rewrite = this.rewrite || lines > this.keep + this.keep / 4;
    if (rewrite) lines = this.lines.length;
    const data = this.encode(rewrite ? this.lines : this.pending);
    try {
      if (rewrite) await this.replace(data);
      else await this.append(data);
    } catch (e) {
      throw new Error(`chat history: ${e.message}`);
    }
    this.pending.splice(0, taken);
    this.stored = lines;
    this.rewrite = false;
  }

  async replace(data) {
    const f = await fs.promises.open(`${this.file}.tmp`, 'w', 0o600);
    try {
      await f.writeFile(data);
      if (this.syncs) await f.sync();
    } finally {
      await f.close();
    }
    await fs.promises.rename(`${this.file}.tmp`, this.file);
    if (this.syncs) syncDir(path.dirname(this.file));
  }

  async append(data) {
    await fs.promises.mkdir(path.dirname(this.file), { recursive: true });
    const f = await fs.promises.open(this.file, 'a', 0o600);
    try {
      const before = (await f.stat()).size;
      try {
        await f.writeFile(data);
        if (this.syncs) await f.sync();
      } catch (e) {
        await f.truncate(before); // a retry must not follow half a line
        throw e;
      }
    } finally {
      await f.close();
    }
  }

  note(e) {
    if (this.filed) this.pending.push(e);
  }

  trim() {
    const keep = Math.max(CHAT_RING, this.keep);
    if (this.lines.length > keep) this.lines.splice(0, this.lines.length - keep);
  }

  add(e) {
    this.lines.push(e);
    this.note(e);
    this.trim();
  }

  /**
   * Puts a line where it belongs by time. Timestamps are whole seconds, so lines
   * of one author in the same second go by their sequence.
   */
  insert(e) {
    let i = this.lines.length;
    while (i > 0) {
      const prev = this.lines[i - 1];
      if (prev.ts < e.ts || (prev.ts === e.ts && !(prev.sender === e.sender && (prev.seq || 0) > (e.seq || 0)))) break;
      i--;
    }
    this.lines.splice(i, 0, e);
    this.note(e);
    this.trim();
  }

  /**
   * Adds what a history has over the log, in time order, and says if it did.
   *
   * Counted, not a set. Two identical lines are two things that were said:
   * nothing in a chat entry distinguishes them, so a set keeps one, and a
   * conversation where someone said "ok" twice in the same second arrived here
   * as one "ok".
   */
  merge(history) {
    const tally = (lines) => {
      const m = new Map();
      for (const e of lines) m.set(bare(e), (m.get(bare(e)) || 0) + 1);
      return m;
    };
    // Lines that are alike have the same time, so the rest need not be looked at.
    const times = new Set(history.map((e) => e.ts));
    const held = tally(this.lines.filter((e) => times.has(e.ts)));
    const offered = tally(history);
    const before = this.lines.length;
    for (const e of history) {
      const k = bare(e);
      const have = held.get(k) || 0;
      if (offered.get(k) <= have) continue;
      held.set(k, have + 1);
      this.lines.push(e);
      this.note(e);
    }
    if (this.lines.length === before) return false;
    this.lines.sort(byTime);
    this.trim();
    return true;
  }

  recent() {
    return this.lines.slice(-CHAT_RING);
  }

  /**
   * Up to limit lines older than a cursor, oldest first, whose text or nickname
   * contains a text in any case: { lines, next }. No cursor starts at the newest;
   * an empty next means that there is nothing older.
   *
   * The cursor names the last line that was looked at, so lines that arrive or
   * are recovered between two pages move nothing.
   */
  page({ before = '', query = '', limit = 100 } = {}) {
    const needle = String(query).toLowerCase();
    const lines = [];
    let i = before ? this.at(before) : this.lines.length;
    for (i--; i >= 0; i--) {
      if (lines.length === limit) return { lines: lines.reverse(), next: this.cursor(i + 1) };
      const e = this.lines[i];
      if (!needle || e.text.toLowerCase().includes(needle) || (e.nick || '').toLowerCase().includes(needle)) lines.push(e);
    }
    return { lines: lines.reverse(), next: '' };
  }

  /** A line by its time, its hash, and how many like it come after it: the same thing can be said twice in one second. */
  cursor(at) {
    const e = this.lines[at];
    const like = bare(e);
    let same = 0;
    for (let i = at + 1; i < this.lines.length; i++) if (this.lines[i].ts === e.ts && bare(this.lines[i]) === like) same++;
    return `${e.ts}.${sum(like)}.${same}`;
  }

  /** The line of a cursor. One that is no longer kept was the oldest, so nothing is left before it. */
  at(cursor) {
    const m = /^(-?\d+)\.([0-9a-f]+)\.(\d+)$/.exec(cursor);
    if (!m) throw new RangeError(`malformed chat cursor ${JSON.stringify(cursor)}`);
    let same = Number(m[3]);
    for (let i = this.lines.length - 1; i >= 0; i--) {
      if (this.lines[i].ts === Number(m[1]) && sum(bare(this.lines[i])) === m[2] && same-- === 0) return i;
    }
    return 0;
  }

  /**
   * The history a joiner may have: no direct messages, which are nobody else's
   * business, and no notices, which each node makes for itself.
   */
  shared(since, limit) {
    const out = [];
    for (let i = this.lines.length - 1; i >= 0 && out.length < limit; i--) {
      if (this.lines[i].ts >= since && said(this.lines[i])) out.push(this.lines[i]);
    }
    return out.reverse();
  }

  /** How many lines this node keeps, and from when on it may lack some. A first history is asked for whole. */
  wanted() {
    const last = this.full ? this.lines.findLast(said) : null;
    return { chatLines: Math.max(CHAT_RING, this.keep), chatSince: last ? Math.max(0, last.ts - 3600) : 0 };
  }

  /** Signed lines of another author, by node id and sequence. */
  of(node, seqs) {
    return this.lines.filter((e) => e.node === node && e.sig && seqs.includes(e.seq));
  }

  /** The member whose signature is on the newest line of an author here, or ''. */
  member(node) {
    for (let i = this.lines.length - 1; i >= 0; i--) {
      const e = this.lines[i];
      const member = e.node === node && e.sig ? chatAuthor(messageOf(e)) : '';
      if (member) return member;
    }
    return '';
  }
}

const sum = (text) => createHash('sha256').update(text, 'utf8').digest('hex').slice(0, 16);

module.exports = { ChatHistory, chatPath, messageOf, CHAT_RING };
