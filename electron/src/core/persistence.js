'use strict';

const fs = require('node:fs');
const path = require('node:path');
const {Journal,syncDir}=require('./journal');
const { Vault, Kind, LockedError, isSealed, HEADER_LEN } = require('./vault');

/** A failed save is tried again after this long, doubling up to the limit. */
const RETRY_FIRST_MS = 1000;
const RETRY_LIMIT_MS = 60_000;

/**
 * Writes a JSON state file atomically (temp file + rename), gated on a
 * generation number so a slow, out-of-order save can never overwrite the file
 * with a stale snapshot.
 *
 * Errors are reported through onError rather than thrown: every call site is a
 * mutation that has already succeeded in memory, and failing a write should not
 * unwind it. A failed save is retried until one lands: waiting for the next
 * mutation meant that a disk full for a minute could cost the last edit of a
 * node that then sat idle.
 */
class Persister {
  constructor(filePath, opts = {}) {
    this.path = filePath;
    this.vault = opts.vault || new Vault();
    this.kind = opts.kind || Kind.STATE;
    this.journal=new Journal(filePath,opts.durability||'snapshot',this.vault);
    /** Saved before the state, as part of every save: what the state does not hold. */
    this.also = null;
    this.lastGen = 0;
    this.savedGen = 0;
    this.waiters = [];
    this.health = { mode: this.journal.mode, encrypted: this.vault.seals, durable: false, lastDurableMs: 0, enabled: true, pending: false, lastSuccessMs: 0, error: '', recoveryFile: '' };
    this.blocked = false;
    this.onError = opts.onError || (() => {});
    this.pending = null;
    this.queued = null;
    this.retryFirstMs = opts.retryFirstMs || RETRY_FIRST_MS;
    this.retryMs = this.retryFirstMs;
    this.retryTimer = null;
    /** What the last save failed to write, until something lands. */
    this.failed = null;
  }

  /** Whether part of what was loaded is not encrypted the way it would be now. */
  get rewrite() { return this.journal.rewrite; }

  /**
   * Reads the persisted state; null when the file does not exist yet. Throws on a
   * corrupt file, which is set aside, and on a locked one, which is left alone.
   */
  load() {
    let raw;
    try {
      raw = fs.readFileSync(this.path);
    } catch (e) {
      if (e.code === 'ENOENT') return this.replay(null);
      this.protect(e);
      throw e;
    }
    let parsed;
    try {
      const { plain, current } = this.vault.open(this.kind, raw);
      parsed = JSON.parse(plain.toString('utf8'));
      if (!current) this.journal.rewrite = true;
    } catch (e) {
      if (e instanceof LockedError) this.block(e);
      else this.protect(e);
      throw e;
    }
    return this.replay(parsed);
  }

  /**
   * Persists state if gen is newer than the last write. Writes are serialised;
   * while one is in flight only the newest request is kept, since a snapshot
   * that has already been superseded is never worth the disk it would cost.
   */
  replay(state) {try{return this.journal.load(state);}catch(e){this.block(e);throw e;}}

  block(e) { this.blocked = true; this.health.error = e.message; }

  /** state may be a function, called when the write starts: see drain. */
  save(gen, state) {
    if (gen !== 0 && (gen < this.lastGen || (gen === this.lastGen && !this.health.error))) return;
    this.lastGen = gen;
    this.health.pending = true;
    this.health.durable = false;
    if (this.blocked) return;
    this.queued = state;
    clearTimeout(this.retryTimer);
    if (!this.pending) this.pending = this.drain();
  }

  async drain() {
    while (this.queued) {
      const queued = this.queued;
      this.queued = null;
      try {
        // Built here, not at the call: a snapshot is the whole store, and one
        // per mutation made merging N entries cost N times the store — on the
        // main process, with the window frozen while it ran.
        const gen = this.lastGen;
        const state = typeof queued === 'function' ? queued() : queued;
        if (this.also) await this.also();
        await this.journal.save(state,s=>this.writeAtomic(s));
        this.health.lastSuccessMs = Date.now();
        this.savedGen = Math.max(this.savedGen, gen);
        this.settle(null);
        this.health.error = '';
        this.retryMs = this.retryFirstMs;
        this.failed = null;
        this.health.pending = !!this.queued;
        this.health.durable=this.journal.mode==='journal-sync'&&!this.queued;
        if(this.health.durable)this.health.lastDurableMs=this.health.lastSuccessMs;
      } catch (e) {
        this.health.error = e.message;
        this.onError(e);
        this.failed = queued;
        this.settle(e);
        if (!this.queued) this.retryLater();
      }
    }
    this.pending = null;
  }

  /** Whether what is saved would survive a power cut. */
  get syncs() { return this.journal.mode === 'journal-sync'; }

  settle(error) {
    const waiting = this.waiters;
    this.waiters = [];
    for (const w of waiting) {
      if (error) w.reject(error);
      else if (w.gen <= this.savedGen) w.resolve();
      else this.waiters.push(w);
    }
  }

  /** Resolves once everything up to a generation is in the file, and rejects if saving it fails. */
  async saved(gen) {
    if (this.blocked) throw new Error(this.health.error);
    if (gen <= this.savedGen) return;
    const done = new Promise((resolve, reject) => { this.waiters.push({ gen, resolve, reject }); });
    this.retryNow();
    await done;
  }

  retryNow() {
    clearTimeout(this.retryTimer);
    if (this.pending || !this.failed) return;
    this.queued = this.failed;
    this.pending = this.drain();
  }

  retryLater() {
    clearTimeout(this.retryTimer);
    this.retryTimer = setTimeout(() => this.retryNow(), this.retryMs);
    this.retryTimer.unref();
    this.retryMs = Math.min(this.retryMs * 2, RETRY_LIMIT_MS);
  }

  protect(error) {
    this.health.error = error.message;
    const backup = `${this.path}.corrupt-${Date.now()}-${require('crypto').randomUUID()}`;
    try {
      if (!fs.statSync(this.path).isFile()) throw new Error('state is not a regular file');
      fs.renameSync(this.path, backup);
      this.health.recoveryFile = backup;
      if(fs.existsSync(this.path+'.wal'))fs.renameSync(this.path+'.wal',backup+'.wal');
    } catch (e) { this.blocked = true; this.health.error += `; recovery blocked: ${e.message}`; }
  }

  async writeAtomic(state) {
    const dir = path.dirname(this.path);
    if (dir) await fs.promises.mkdir(dir, { recursive: true });
    const tmp = `${this.path}.tmp`;
    await fs.promises.writeFile(tmp, this.vault.seal(this.kind, Buffer.from(JSON.stringify(state, null, 2))), { mode: 0o600 });
    // Rename is atomic on the same filesystem: a reader sees either the old file
    // or the fully written new one, never a truncated write.
    if(this.journal.mode==='journal-sync'){const f=await fs.promises.open(tmp,'r+');try{await f.sync();}finally{await f.close();}}
    await fs.promises.rename(tmp, this.path);
    if(this.journal.mode==='journal-sync')syncDir(path.dirname(this.path));
  }

  /** Resolves once every queued write has landed, giving a failed one another try. Shutdown and the tests wait on it. */
  flush() {
    this.retryNow();
    return this.pending || Promise.resolve();
  }
}

/** Whether a vault has the key of a state file and its journal. Reads only. */
function opensFile(file, vault) {
  const has = (data) => {
    try {
      if (isSealed(data)) vault.key(data.subarray(0, HEADER_LEN));
      return true;
    } catch {
      return false;
    }
  };
  const read = (name) => { try { return fs.readFileSync(name); } catch { return Buffer.alloc(0); } };
  const lines = (name) => read(name).toString('latin1').split('\n').every((line) => has(Buffer.from(line, 'base64')));
  return has(read(file)) && has(read(`${file}.members`)) && lines(`${file}.wal`) && lines(`${file}.chat`);
}

module.exports = { Persister, opensFile };
