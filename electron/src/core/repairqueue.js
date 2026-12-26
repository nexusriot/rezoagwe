'use strict';

const { performance } = require('node:perf_hooks');
const { Kind, KVAction } = require('../proto/wire');
const W = require('../proto/wire');
const { PacketTooLargeError, MAX_DATAGRAM_PAYLOAD } = require('../net/udp');
const { normalizeAddr } = require('../net/addr');
const { byteSize } = require('../proto/value');

/** Soft byte budget and entry cap for one frame. */
const BATCH_BYTES = 48 * 1024;
const BATCH_ENTRIES = 64;

/** The most keys that wait for one peer. What does not fit is found again by a later anti-entropy round. */
const MAX_QUEUED = 1024;

/**
 * How long large entries are skipped for a peer that would not take a
 * connection. Each attempt can cost the whole dial timeout, and what fits a
 * datagram must not wait for that. A later round finds the skipped ones again.
 */
const NO_STREAMS_MS = 30_000;

/**
 * Sends repairs, each peer's from a queue of its own, so that one peer taking
 * its time costs the others nothing.
 *
 * Keys are queued rather than entries: a queue holds no values, a key asked for
 * twice is sent once, and what is sent is the entry as it is by then. The same
 * rules as Go's pkg/discovery/node/repairqueue.go.
 */
class RepairQueues {
  constructor(engine, rate = 0) {
    this.engine = engine;
    this.peers = new Map();
    /** The most bytes a second all queues together may send, 0 for no limit. */
    this.rate = rate;
    // One frame may overdraw this, and the next waits until that is paid off,
    // so frames larger than a second's worth still go.
    this.tokens = 0;
    this.filled = performance.now();
    // The share of the queue sent from last. One that starts sending starts
    // there, not at zero, or it would be owed all it never asked for.
    this.turn = 0;
  }

  /** Puts keys in line for a peer. */
  add(addr, keys) {
    const { engine } = this;
    if (!engine.transport || !addr || !keys.length) return;
    let q = this.peers.get(addr);
    if (!q) {
      q = {
        addr, keys: [], held: new Set(), share: 0, waiting: false, running: false, cancelled: false,
        conn: null, wake: null, since: 0, oldest: 0, runBytes: 0, bps: 0, bytes: 0, deferred: 0, failed: 0,
      };
      this.peers.set(addr, q);
    }
    const now = performance.now();
    let left = 0;
    for (const key of keys) {
      if (q.held.has(key)) continue;
      if (q.held.size >= MAX_QUEUED) {
        left++;
        continue;
      }
      q.held.add(key);
      q.keys.push({ key, at: now });
    }
    if (left) {
      q.deferred += left;
      engine.metrics.aeDeferred += left;
      engine.logActivity(`repair queue for ${engine.peerName(addr)} is full; ${left} left for a later round`);
    }
    if (!q.running && q.keys.length) {
      q.running = true;
      q.since = now;
      q.runBytes = 0;
      q.share = Math.max(q.share, this.turn);
      this.run(q).catch((e) => {
        engine.logActivity(`repairs to ${addr}: ${e.message}`);
        this.cancel(addr, q);
      });
    }
  }

  /** Drops what is queued for a peer, and cuts off what is being sent. */
  cancel(addr, only = null) {
    const q = this.peers.get(addr);
    if (!q || (only && q !== only)) return;
    this.peers.delete(addr);
    q.cancelled = true;
    if (q.conn) q.conn.destroy();
    if (q.wake) q.wake();
  }

  cancelAll() {
    for (const addr of [...this.peers.keys()]) this.cancel(addr);
  }

  setRate(rate) {
    this.rate = rate;
    this.tokens = 0;
    for (const q of this.peers.values()) if (q.wake) q.wake();
  }

  /** Sends one peer's queue until it is empty. */
  async run(q) {
    const { engine } = this;
    let noStreams = -Infinity; // until when the peer takes no connection
    for (;;) {
      // Yields to whatever else the process has to do between two frames.
      await new Promise((resolve) => { setImmediate(resolve); });
      if (q.cancelled) return;
      const { batch, keys } = this.next(q);
      for (const kind of [Kind.KV_BATCH, Kind.TYPED]) {
        // Typed values travel under a kind of their own; see Kind.TYPED.
        const updates = batch.filter((u) => !!u.type === (kind === Kind.TYPED));
        if (!updates.length) continue;
        const pkt = engine.framesFor(q.addr, engine.codec.message(kind, W.encodeKVBatch({ updates })))[0];
        if (!pkt) continue; // all of it binary, to a peer from before encryption; or not a member's address
        let ok = false;
        if (pkt.length <= MAX_DATAGRAM_PAYLOAD || performance.now() > noStreams) {
          if (!await this.take(q, pkt.length)) return;
          const sent = await this.send(q, kind, pkt);
          if (q.cancelled) return;
          if (sent === 'refused') noStreams = performance.now() + NO_STREAMS_MS;
          ok = sent === true;
        }
        if (ok) {
          q.bytes += pkt.length;
          q.runBytes += pkt.length;
          engine.metrics.repairBytes += pkt.length;
        } else q.failed += updates.length;
      }
      for (const key of keys) q.held.delete(key);
      q.bps = this.speed(q);
      if (!q.keys.length) {
        q.running = false;
        if (!engine.peers.has(q.addr)) this.cancel(q.addr, q); // no departure will
        return;
      }
    }
  }

  speed(q) {
    const took = (performance.now() - q.since) / 1000;
    return took > 0 ? Math.round(q.runBytes / took) : 0;
  }

  /** Takes one frame's worth of keys off a queue and reads what the store holds for them now. */
  next(q) {
    const max = this.engine.peerLimits.get(q.addr)?.max_value_bytes || 0;
    const batch = [];
    const keys = [];
    let size = 0;
    while (keys.length < BATCH_ENTRIES && q.keys.length) {
      const { key, at } = q.keys[0];
      if (!keys.length) q.oldest = at;
      const [u] = this.engine.provable(this.engine.store.updatesFor([key]));
      // One over the peer's own limit would only be refused there.
      if (u && !(u.action === KVAction.SET && max > 0 && byteSize(u.value || '') > max)) {
        const bytes = Buffer.byteLength(JSON.stringify(W.encodeKVUpdate(u))) + 1;
        if (batch.length && size + bytes > BATCH_BYTES) break;
        size += bytes;
        batch.push(u);
      }
      q.keys.shift();
      keys.push(key);
    }
    return { batch, keys };
  }

  /**
   * Waits until a queue may send size bytes, or gives false when it was
   * cancelled first. Of the queues waiting, the one that has been granted the
   * fewest bytes goes first, so a peer that needs large values gets no more
   * than one that does not.
   */
  async take(q, size) {
    for (;;) {
      if (q.cancelled) return false;
      const wait = this.grant(q, size, performance.now());
      if (wait === 0) return true;
      await new Promise((resolve) => {
        const timer = setTimeout(resolve, Math.min(wait, 2 ** 30));
        q.wake = () => { clearTimeout(timer); resolve(); };
      });
      q.wake = null;
    }
  }

  /** Gives a queue its turn, or says in how many milliseconds to ask again. */
  grant(q, size, now) {
    if (this.rate <= 0) return 0;
    // A tenth of a second is the most that builds up while nothing is sent.
    this.tokens = Math.min(this.rate / 10, this.tokens + this.rate * (now - this.filled) / 1000);
    this.filled = now;
    q.waiting = true;
    if (this.tokens <= 0) return Math.max(1, Math.ceil(-this.tokens / this.rate * 1000));
    for (const other of this.peers.values()) {
      if (other !== q && other.waiting && other.share < q.share) return 2; // it is about to take its turn
    }
    q.waiting = false;
    this.turn = q.share;
    q.share += size;
    this.tokens -= size;
    return 0;
  }

  /** Sends one frame: true when it left, 'refused' when the peer takes no connection. */
  async send(q, kind, pkt) {
    const { engine } = this;
    const { transport } = engine;
    if (!transport) return false;
    const addr = normalizeAddr(q.addr);
    let refused = false;
    try {
      await transport.send(q.addr, pkt);
      engine.metrics.sent(kind, pkt.length);
      engine.metrics.sentTo(addr, pkt.length);
      return true;
    } catch (e) {
      if (e instanceof PacketTooLargeError) {
        refused = transport.streamsAvailable;
        const sent = await engine.sendStream(q.addr, kind, pkt, (conn) => {
          refused = false;
          q.conn = conn;
          if (q.cancelled) conn.destroy();
        });
        q.conn = null;
        if (sent) return true;
      }
      if (!q.cancelled) engine.metrics.sendFailed(addr, e);
      return refused ? 'refused' : false;
    }
  }

  /** The queues, by address. */
  stats() {
    const now = performance.now();
    return [...this.peers.values()].map((q) => ({
      addr: q.addr,
      queued: q.held.size,
      oldestSec: q.running && q.oldest ? Math.floor((now - q.oldest) / 1000) : 0,
      bytes: q.bytes,
      bytesPerSec: q.running ? this.speed(q) : q.bps,
      deferred: q.deferred,
      failed: q.failed,
    })).sort((a, b) => (a.addr < b.addr ? -1 : 1));
  }

  /** How many entries wait for all peers together. */
  get queued() {
    let n = 0;
    for (const q of this.peers.values()) n += q.held.size;
    return n;
  }
}

module.exports = { RepairQueues, MAX_QUEUED, BATCH_BYTES };
