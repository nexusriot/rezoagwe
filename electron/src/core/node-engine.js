'use strict';

const crypto = require('node:crypto');
const { EventEmitter } = require('node:events');

const W = require('../proto/wire');
const { Kind, KVAction, ChatKind, versionEqual } = W;
const { Codec, DecodeError, DecodeException, keyFingerprint } = require('../proto/codec');
const { UdpTransport, PacketTooLargeError } = require('../net/udp');
const { StoreRefusal } = require('./refusal');
const { renderTyped } = require('../proto/typed');
const { writeFrame, readFrame, frameWithLength } = require('../net/framing');
const { normalizeAddr, validPeerAddr, joinHostPort, localIpv4, splitHostPort, sameHost, stickyHost } = require('../net/addr');
const { KvStore, REFUSAL, MAX_VERSION_COUNTER } = require('./kvstore');
const { ChatTracker, ChatOutcome } = require('./chatseq');
const { Metrics } = require('./metrics');
const { Persister } = require('./persistence');
const { buildTopology, placeGraph } = require('./topology');

const CHAT_RING = 500;
const ACTIVITY_RING = 300;
const STATE_SYNC_CHAT_LINES = 200;

/** Entries in a state response that has to fit one datagram. The stream path has no such limit. */
const DATAGRAM_SYNC_LIMIT = 200;

/**
 * How long an address stays on the unknown-source list after its last packet.
 *
 * The list answers "who is talking to us wrongly *now*", and a misconfigured
 * node talks continuously, so it stays. One packet from an address that then
 * goes quiet is the other case entirely, and keeping those forever turned
 * every departure into a permanent anomaly.
 */
const STRANGER_QUIET_WINDOW_MS = 300_000;

/** How many peers a joining node pulls state from. Go's stateSyncPeers. */
const STATE_SYNC_PEERS = 3;

/** One answer in a tree exchange carries at most this many nodes, and lists at most this many entries beyond its first leaf. */
const TREE_MAX_NODES = 512;
const TREE_MAX_ENTRIES = 1024;

/** Soft byte budget and entry cap for one anti-entropy batch. */
const BATCH_BYTES = 48 * 1024;
const BATCH_ENTRIES = 64;

/**
 * How many diverging keys a consistency report names per peer.
 *
 * A report is something a person reads: two replicas that share nothing would
 * otherwise print the whole keyspace, and the first fifty names say as much as
 * the first fifty thousand. Must match Go's MaxReportedDifferences.
 */
const MAX_REPORTED_DIFFERENCES = 50;

/** A version as the gateway's ETags render it, so a name in a report can be pasted into an If-Match. */
function formatVersion(v) {
  return `${v.counter}.${v.node}`;
}

const DEFAULTS = {
  advertiseHost: '',
  port: 3137,
  nick: 'desktop',
  seeds: [],
  psk: '',
  cluster: 'rezoagwe',
  gossipIntervalMs: 10_000,
  heartbeatIntervalMs: 5_000,
  evictThresholdMs: 15_000,
  sweepIntervalMs: 5_000,
  tombstoneTtlSec: 0,
  // digestBatch must not exceed either budget: the sender's cursor advances by
  // the whole digest, so a range that identified more repairs than one round can
  // carry has its tail stranded until the cursor wraps the entire keyspace.
  // effectiveDigestBatch() clamps it rather than letting that happen quietly.
  digestBatch: 128,
  maxPush: 128,
  maxPull: 128,
};

/**
 * A rezoagwe peer: membership, replication, chat and anti-entropy.
 *
 * This is a port of the Go node.Node and the Kotlin NodeEngine, and the three
 * have to stay in step — every rule here (last-write-wins merge, digest ranges,
 * version-preserving expiry) is protocol, not implementation detail.
 *
 * It emits 'entries', 'peers', 'chat', 'activity', 'status', 'metrics' and
 * 'topology' so a front end can follow it without polling; it knows nothing
 * about Electron.
 */
class NodeEngine extends EventEmitter {
  constructor(config, dataFile, opts = {}) {
    super();
    this.config = { ...DEFAULTS, ...config };
    this.dataFile = dataFile || null;
 this.peerLimits=new Map(); this.repairsActive=0;
    /** Peers that said they understand Kind.TREE. */
    this.peerTrees = new Set();
    // Injectable so the multi-node tests can run a whole cluster in memory over
    // a lossy network instead of on real sockets.
    this.listen = opts.listen || ((port, o) => UdpTransport.listen(port, o));
    this.now = opts.now || Date.now;

    // The source address a rendezvous service last observed this node arriving
    // from, or '' while none has answered. Only a rendezvous can supply it.
    this.seenAt = '';

    this.persister = this.dataFile
      ? new Persister(this.dataFile, { durability: this.config.durability, onError: (e) => this.logActivity(`persist failed: ${e.message}`) })
      : null;

    let saved = null;
    if (this.persister) {
      try {
        saved = this.persister.load();
      } catch (e) {
        // A corrupt state file must not stop the node: losing the store is bad,
        // refusing to start is worse.
        saved = null;
        this.loadError = e.message;
      }
    }

    // Identity is persisted, not derived from the listen address: a node that
    // moves to another port is still the same writer, and its version tiebreak
    // has to stay stable or its old and new writes sort oddly against each other.
    this.nodeId = (saved && saved.node_id) || crypto.randomUUID();
    this.store = new KvStore(this.nodeId, { nowSec: () => Math.floor(this.now() / 1000), limits: this.config.limits });
    this.metrics = new Metrics();
    this.codec = new Codec(this.config.psk, this.config.cluster, { now: this.now });

    this.transport = null;
    this.timers = [];
    this.peers = new Map();
    this.idToAddr = new Map();
    /** node id -> {addr, other, flips, at}, for spotting two nodes sharing one identity. */
    this.idBindings = new Map();
    /** Peer addresses seen announcing this node's own id. */
    this.impostors = new Set();
    /**
     * Source addresses that have answered with a roster: the rendezvous service.
     *
     * It is a configured counterparty that by design never becomes a peer, so
     * keying "sent packets without being a peer" on the peer table alone made a
     * correctly configured node report its own seed as an anomaly, in the words
     * of a NAT misconfiguration. Recording where the roster actually came from
     * rather than matching the seed string also covers a seed written as a
     * hostname, whose packets arrive from a resolved IP that never equals what
     * was typed.
     */
    this.rendezvous = new Set();
    // What each peer last told us its own peer list was. This is the only source
    // of links between two nodes that are not us, and so the only way the app can
    // draw the cluster rather than just our corner of it.
    this.gossipViews = new Map();
    this.chatLog = [];
    this.activityLog = [];
    this.persistGen = 0;
    // One cursor per peer. A shared cursor divided the keyspace among whichever
    // peers the random target happened to pick, so covering the whole store
    // against any single peer took as many wraps as there were peers.
    this.aeCursors = new Map();
    // When a packet carrying each address as its sender last arrived.
    // lastSeenMs cannot answer that: adopting a peer from gossip stamps it too.
    this.heardAtMs = new Map();
    // This node's own broadcast counter; chatGaps follows everyone else's.
    this.chatSeq = 0;
    this.chatGaps = new ChatTracker();
    this.startedAtMs = 0;
    this.nick = this.config.nick;

    if (saved) {
      this.store.loadState(saved.clock, saved.entries);
      for (const entry of saved.chat || []) {
        try {
          this.chatLog.push(W.decodeChatEntry(entry));
        } catch {
          // one unreadable line is not worth discarding the conversation
        }
      }
      // Persisted for the same reason the node id is: a restart that began
      // counting again at 1 would make every peer read the whole conversation
      // as a gap.
      this.chatSeq = Number(saved.chat_seq) || 0;
      // The log on disk knows how far each author had got. Without this the
      // tracker starts blank and anything said while this node was down is
      // lost in silence.
      this.chatGaps.seed(this.chatLog);
    }
    this.store.setOnChange(() => this.persist());
    // A freshly generated identity has to reach disk even before the first
    // write, or a restart before any write would mint another one.
    if (this.persister && (!saved || saved.node_id !== this.nodeId)) this.persist();
  }

  /** The address peers are told to reach this node at. */
  get addr() {
    if (!this.autoHost) this.autoHost = stickyHost(localIpv4);
    return joinHostPort(this.config.advertiseHost || this.autoHost(), this.config.port);
  }

  /**
   * The observed address when it names a different host from the one this node
   * advertises, and '' when they agree or when no rendezvous has answered.
   *
   * Recorded, never adopted: the advertised address is this node's identity in
   * its own peer table and is read from every loop, so rewriting it under a
   * running node would leave isSelf answering about an address the node had
   * stopped using.
   *
   * Hosts only. A datagram arrives from the node's own bound socket so its port
   * is right, but a stream is dialled with an ephemeral source port and its port
   * means nothing — warning about a port the node never claimed would be worse
   * than saying nothing at all.
   */
  advertiseMismatch() {
    if (!this.seenAt) return '';
    const observed = splitHostPort(this.seenAt);
    if (!observed) return '';
    const advertised = splitHostPort(this.addr);
    if (!advertised) return '';
    return sameHost(advertised.host, observed.host) ? '' : this.seenAt;
  }

  get isRunning() {
    return this.transport !== null;
  }

  // ---- lifecycle -------------------------------------------------------

  /**
   * Binds the sockets and starts the loops, then joins on its own promise.
   *
   * Serving and joining are deliberately separate: it is what lets a test wire a
   * cluster by hand, and it means an unreachable bootstrap can never stall
   * startup.
   */
  async start() {
    if (this.transport) return;
    const transport = await this.listen(this.config.port, {
      onError: (what, e) => this.logActivity(`${what}: ${e.message}`),
    });
    this.transport = transport;
    this.startedAtMs = this.now();
    transport.on('packet', (pkt) => this.handlePacket(pkt));
    transport.on('stream', (conn) => {
      this.serveStream(conn).catch(() => {
        this.metrics.streamErrors++;
      });
    });
    transport.on('error', ({ what, error }) => this.logActivity(`${what}: ${error.message}`));

    this.every(this.config.gossipIntervalMs, () => this.gossipTick());
    this.every(this.config.heartbeatIntervalMs, () => this.heartbeatTick());
    this.every(this.config.heartbeatIntervalMs, () => this.evictTick());
    this.every(this.config.sweepIntervalMs, () => this.sweepTick());

    this.publishStatus();
    this.joining = this.join().catch((e) => this.logActivity(`join: ${e.message}`));
  }

  /**
   * Announces departure, closes the transport and stops the loops.
   *
   * The goodbye goes first: peers drop this node at once instead of waiting out
   * the eviction timeout. Membership is what the socket learned, so it dies with
   * the socket — keeping it would leave the peer list and the graph claiming a
   * live cluster, frozen at "seen 0s ago", for a node that stopped listening.
   */
  async stop() {
    const transport = this.transport;
    if (!transport) { if (this.persister) await this.persister.flush(); return; }
    await this.broadcast(Kind.GOODBYE, W.encodeGoodbye({ from: this.addr, nick: this.nick }));
    for (const t of this.timers) clearInterval(t);
    this.timers = [];
    this.transport = null;
    await transport.close();
    this.peers.clear();
    this.heardAtMs.clear();
    this.idToAddr.clear();
    this.idBindings.clear();
    this.impostors.clear();
    this.rendezvous.clear();
    this.gossipViews.clear();
    if (this.persister) await this.persister.flush();
    this.publishPeers();
    this.publishStatus();
  }

  every(ms, fn) {
    const t = setInterval(() => {
      Promise.resolve()
        .then(fn)
        .catch((e) => this.logActivity(`loop: ${e.message}`));
    }, ms);
    if (t.unref) t.unref();
    this.timers.push(t);
  }

  // ---- outbound --------------------------------------------------------

  async sendFrame(addr, kind, body) {
    const transport = this.transport;
    if (!transport) return;
    const pkt = this.codec.encodeBody(kind, body);
    try {
      await transport.send(addr, pkt);
      this.metrics.sent(kind, pkt.length);
      this.metrics.sentTo(normalizeAddr(addr), pkt.length);
    } catch (e) {
      // Too big for a datagram is not a network failure: the stream path
      // carries the identical authenticated frame, and the peer dispatches it
      // exactly as it would a datagram. Without this an entry larger than a
      // packet is counted as a send error and dropped on every gossip tick,
      // so the cluster stays divergent for as long as the key lives — and
      // anti-entropy, whose whole job is to repair that, is the very thing
      // retrying the send that cannot work.
      if (e instanceof PacketTooLargeError && await this.sendStream(addr, kind, pkt)) return;
      this.metrics.sendFailed(normalizeAddr(addr), e);
    }
  }

  /**
   * Delivers one already-encoded frame over a stream, reporting whether the
   * peer took it.
   *
   * One-way: unlike exchangeStream there is no reply to wait for, so the
   * connection closes as soon as the frame is written.
   */
  async sendStream(addr, kind, pkt) {
    const transport = this.transport;
    if (!transport || !transport.streamsAvailable) return false;
    let conn;
    try {
      conn = await transport.dial(addr);
    } catch {
      return false;
    }
    try {
      // end(frame, cb) rather than write(frame): it flushes and then sends the
      // FIN, and the callback is the only signal that the bytes actually left.
      // Writing and closing instead discards whatever is still queued — for a
      // small frame that is nothing, for a large one it is most of it, and the
      // receiver then reads a length prefix promising more than ever arrives.
      // This path exists for exactly the frames big enough to hit that.
      await new Promise((resolve, reject) => {
        conn.once('error', reject);
        conn.end(frameWithLength(pkt), () => resolve());
      });
      this.metrics.sent(kind, pkt.length);
      this.metrics.sentTo(normalizeAddr(addr), pkt.length);
      return true;
    } catch {
      this.metrics.streamErrors++;
      return false;
    } finally {
      try {
        if (conn.destroy) conn.destroy();
      } catch {
        // already gone
      }
    }
  }

  send(addr, kind, value) {
    return this.sendFrame(addr, kind, JSON.stringify(value));
  }

  /**
   * Sends one serialised body to every known peer.
   *
   * The body is serialised once but framed per peer, so each gets its own nonce:
   * a shared nonce is harmless (the replay cache is per receiver) but a fresh one
   * costs nothing and keeps the frames independent.
   */
  async broadcast(kind, value) {
    const body = typeof value === 'string' ? value : JSON.stringify(value);
    await Promise.all([...this.peers.keys()].map((addr) => this.sendFrame(addr, kind, body)));
  }

  peerAddrs() {
    return [...this.peers.keys()];
  }

  helloMessage() {
    return W.encodeHello({ from: this.addr, nick: this.nick, id: this.nodeId, chatSeq: this.chatSeq, limits:{max_value_bytes:this.store.limits.maxValueBytes,max_keys:this.store.limits.maxKeys}, caps: [W.CAP_TREE] });
  }

  /** Changes the storage limits of a running node, and tells the peers, who warn when limits differ. */
  async setLimits(limits) {
    this.config = { ...this.config, limits };
    this.store.setLimits(limits);
    await this.helloAllPeers();
  }

  helloAllPeers() {
    return this.broadcast(Kind.HELLO, this.helloMessage());
  }

  // ---- membership ------------------------------------------------------

  /** Adds a peer, returning true when it was newly learned. Malformed addresses are refused at the door. */
  addPeer(addr) {
    if (!addr || this.isSelf(addr) || !validPeerAddr(addr)) return false;
    const now = this.now();
    const existing = this.peers.get(addr);
    const added = !existing;
    this.peers.set(addr, {
      addr,
      nick: existing ? existing.nick : '',
      firstSeenMs: existing ? existing.firstSeenMs : now,
      lastSeenMs: now,
    });
    if (added) this.publishPeers();
    return added;
  }

  touchPeer(addr) {
    if (!addr || this.isSelf(addr)) return;
    this.heardAtMs.set(addr, this.now());
    const existing = this.peers.get(addr);
    if (existing) this.peers.set(addr, { ...existing, lastSeenMs: this.now() });
  }

  /**
   * The peer list worth passing on: peers this node has heard from itself
   * within the eviction window. Repeating hearsay is how a dead address
   * outlived its owner — each node evicted it but taught it to the others
   * first, so it circulated for as long as the cluster ran (found when a
   * tablet moved from IPv6 to IPv4 and its old address stayed on every graph).
   */
  gossipPeers() {
    const cutoff = this.now() - this.config.evictThresholdMs;
    return this.peerAddrs().filter((a) => (this.heardAtMs.get(a) || 0) > cutoff);
  }

  setPeerNick(addr, nick) {
    if (!addr || !nick) return;
    const existing = this.peers.get(addr);
    if (existing && existing.nick !== nick) {
      this.peers.set(addr, { ...existing, nick });
      this.publishPeers();
    }
  }

  removePeer(addr) {
    this.peers.delete(addr);
    this.peerLimits.delete(addr);
    this.peerTrees.delete(addr);
    this.heardAtMs.delete(addr);
    for (const [id, mapped] of [...this.idToAddr]) if (mapped === addr) this.idToAddr.delete(id);
    for (const [id, b] of [...this.idBindings]) if (b.addr === addr) this.idBindings.delete(id);
    this.publishPeers();
    // A departed peer's cursor goes with it, or a long-running node accumulates
    // one per address it has ever spoken to, and a peer that returns resumes a
    // walk from before it left.
    this.aeCursors.delete(addr);
  }

  /**
   * Drops a peer now instead of waiting out the eviction window.
   *
   * Gossip will usually teach it back, which is the point: it is how a link can
   * be cut on purpose to see whether the cluster heals.
   */
  forgetPeer(addr) {
    if (!this.peers.has(addr)) return false;
    const nick = this.nickOf(addr);
    this.removePeer(addr);
    // Forgetting a peer is a deliberate "drop this node", so its chat
    // bookkeeping goes too. Eviction deliberately does *not* do this: a peer
    // that falls quiet for fifteen seconds and comes back is exactly the one
    // whose outstanding gaps are still worth asking for.
    this.chatGaps.forget(addr);
    this.announceLeave(addr, nick);
    return true;
  }

  nickOf(addr) {
    const p = this.peers.get(addr);
    return p ? p.nick : '';
  }

  isSelf(candidate) {
    return candidate === this.addr || normalizeAddr(candidate) === normalizeAddr(this.addr);
  }

  /**
   * Maps a peer's stable id to its address, and notices when one id is claimed
   * by more than one address.
   *
   * A node id is what every version is stamped with, so two nodes sharing one
   * — a copied state file, a cloned image, a restored backup — write versions
   * that compare equal while holding different values. Neither side is newer,
   * so neither ever accepts the other and the two stay split permanently: the
   * one divergence anti-entropy cannot repair.
   */
  setNodeId(id, addr) {
    if (!id || !addr) return;
    this.idToAddr.set(id, addr);
    // A peer announcing this node's own id is the unambiguous case: no address
    // change explains it.
    if (id === this.nodeId && !this.isSelf(addr)) this.impostors.add(addr);

    const prev = this.idBindings.get(id);
    const at = Math.floor(Date.now() / 1000);
    if (!prev) {
      this.idBindings.set(id, { addr, other: '', flips: 0, at });
      return;
    }
    if (prev.addr === addr) return;
    // A node that genuinely moved address rebinds once and then stays put; two
    // nodes sharing an id rebind on every heartbeat either one sends, so the
    // count is what tells the two apart.
    this.idBindings.set(id, { addr, other: prev.addr, flips: prev.flips + 1, at });
  }

  /** Every node id seen claimed by more than one address, worst first. */
  idConflicts() {
    const out = [];
    for (const [id, b] of this.idBindings) {
      if (!b.flips || !b.other) continue;
      out.push({ id, addrs: [b.other, b.addr], flips: b.flips, at: b.at });
    }
    return out.sort((a, b) => b.flips - a.flips || (a.id < b.id ? -1 : a.id > b.id ? 1 : 0));
  }

  /** Renders a version's origin as something a human can read. */
  writerName(id) {
    if (!id) return '?';
    if (id === this.nodeId) return 'you';
    const addr = this.idToAddr.get(id);
    if (!addr) return id.slice(0, 8);
    return this.nickOf(addr) || addr;
  }

  peerName(addr) {
    return this.nickOf(addr) || addr;
  }

  // ---- local operations ------------------------------------------------

  /** Writes a key and replicates it. A non-zero ttl expires it on every replica at the same instant. */
  async set(key, value, ttlSeconds = 0) {
    return this.write(key, value, ttlSeconds, null);
  }

  /**
   * Writes only if the key still holds expect; a zero version requires the key to
   * be absent. This protects local optimistic updates; it is not a distributed lock or leader election.
   */
  async compareAndSet(key, value, ttlSeconds, expect) {
    return this.write(key, value, ttlSeconds, expect);
  }

  async write(key, value, ttlSeconds, expect) {
    // Asked before the write rather than inferred after it: a null return says
    // only that nothing landed, and the caller owes the user the difference
    // between "someone got there first" and "no peer could ever receive this".
    // Safe to ask separately because nothing else runs in between — this is
    // one synchronous stretch up to the store call.
    const refusal = this.store.admit(key, value);
    if (refusal) throw new StoreRefusal(refusal, key);

    // Whole seconds only. A TTL of 1.5 used to produce expires_at 1762300000.5,
    // which Go and Kotlin cannot parse as an integer — so they refused the
    // entire KV batch or state sync that carried it, not just this key.
    const ttl = Number(ttlSeconds);
    if (ttlSeconds != null && ttlSeconds !== '' && (!Number.isFinite(ttl) || ttl < 0)) {
      throw new RangeError(`TTL must be a non-negative number of seconds, got ${ttlSeconds}`);
    }
    const expiresAt = ttl > 0 ? Math.floor(this.now() / 1000) + Math.ceil(ttl) : 0;
    if (this.store.wrongType(key)) throw new StoreRefusal(REFUSAL.WRONG_TYPE, key);
    if (this.store.clock >= MAX_VERSION_COUNTER) throw new StoreRefusal(REFUSAL.CLOCK_EXHAUSTED, key);
    const update = this.store.write(key, value, { expiresAt, expect });
    if (!update) {
      this.metrics.kvCasFailures++;
      return null;
    }
    return this.published(update);
  }

  /** Counts, replicates and shows a local write that has landed. */
  async published(update) {
    this.metrics.kvLocalWrites++;
    await this.replicate(update);
    this.publishEntries();
    return update;
  }

  /** Sends one update to every peer, a typed one under a kind of its own. */
  replicate(u) {
    if (u.type) return this.broadcast(Kind.TYPED, W.encodeKVBatch({ updates: [u] }));
    return this.broadcast(Kind.KV, W.encodeKVUpdate(u));
  }

  /** Adds delta to a counter, creating it at zero. Concurrent increments on other nodes all count. */
  increment(key, delta = 1) {
    return this.operated(key, this.store.increment(key, delta));
  }

  /** Adds an element to a set, creating it empty. */
  addElement(key, elem) {
    return this.operated(key, this.store.addElement(key, elem));
  }

  /** Removes an element from a set; an add on another node that this one has not seen survives. */
  removeElement(key, elem) {
    return this.operated(key, this.store.removeElement(key, elem));
  }

  /** Returns the entry as it now reads, or null when there is none. */
  async operated(key, { update, refusal }) {
    if (refusal) throw new StoreRefusal(refusal, key);
    const entry = this.store.entry(key);
    if (update) await this.published(update);
    return entry;
  }

  async remove(key, expect) {
    const update = this.store.remove(key, { expect });
    if (!update) {
      this.metrics.kvCasFailures++;
      return null;
    }
    return this.published(update);
  }

  delete(key) {
    return this.remove(key, null);
  }

  compareAndDelete(key, expect) {
    return this.remove(key, expect);
  }

  history(key) {
    return this.store.historyOf(key);
  }

  /** Serialises the whole store, tombstones included, in the Go interchange format. */
  export() {
    return JSON.stringify({
      node: this.addr,
      cluster: this.config.cluster,
      exported_at: Math.floor(this.now() / 1000),
      entries: this.store.updates().map(W.encodeKVUpdate),
    }, null, 2);
  }

  /**
   * Loads an export.
   *
   * Preserving the exported versions merges under the usual last-write-wins rule,
   * so an entry older than what the cluster holds is correctly ignored — a
   * restore. Re-stamping every entry as a fresh local write forces it to win — a
   * seed.
   */
  async import(data, asLocalWrites) {
    return (await this.importEntries(data, asLocalWrites)).applied;
  }

  /**
   * import, and additionally what this node refused to store: { applied,
   * refused, refusal }, the last explaining the first refusal.
   *
   * One refused entry used to abandon the rest of a seed halfway through, and
   * a merge passed over it in silence.
   */
  async importEntries(data, asLocalWrites) {
    const file = JSON.parse(data);
    const entries = Array.isArray(file.entries) ? file.entries : [];
    let applied = 0;
    let refused = 0;
    let refusal = '';
    const refuse = (why) => {
      refused++;
      if (!refusal) refusal = why;
    };
    for (const raw of entries) {
      let u;
      try {
        u = W.decodeKVUpdate(raw);
      } catch {
        continue;
      }
      if (asLocalWrites) {
        if (u.action === KVAction.DELETE) {
          if (!(await this.delete(u.key))) {
            refuse(`${preview(u.key)}: the delete was refused`);
            continue;
          }
        } else {
          let ttl = 0;
          if (u.expiresAt > 0) {
            ttl = u.expiresAt - Math.floor(this.now() / 1000);
            if (ttl <= 0) continue; // already expired; nothing to seed
          }
          try {
            if (u.type) await this.seedTyped(u);
            else await this.seedPlain(u, ttl);
          } catch (e) {
            if (!(e instanceof StoreRefusal)) throw e;
            refuse(e.message);
            continue;
          }
        }
        applied++;
      } else {
        const outcome = this.store.applyWithReason(u);
        if (outcome.applied) {
          applied++;
          await this.replicate(u);
        } else if (outcome.refusal !== null) {
          refuse(`${preview(u.key)}: ${StoreRefusal.explain(outcome.refusal)}`);
        }
      }
    }
    if (refused > 0) this.logActivity(`import refused ${refused} ${plural(refused)}, first ${refusal}`);
    if (applied > 0) {
      this.logActivity(`imported ${applied} ${applied === 1 ? 'entry' : 'entries'}`);
      this.publishEntries();
    }
    return { applied, refused, refusal };
  }

  /** Installs a counter or a set from a file as a local write, replacing what is there. */
  async seedTyped(u) {
    const update = this.store.write(u.key, u.value, { type: u.type, replace: true });
    if (!update) throw new StoreRefusal(this.store.admit(u.key, u.value) || REFUSAL.BAD_TYPED_STATE, u.key);
    await this.published(update);
  }

  /** set, but over a counter or a set as well: seeding means the file wins. */
  async seedPlain(u, ttl) {
    if (!this.store.wrongType(u.key)) {
      await this.set(u.key, u.value, ttl);
      return;
    }
    const refusal = this.store.admit(u.key, u.value);
    if (refusal) throw new StoreRefusal(refusal, u.key);
    const update = this.store.write(u.key, u.value, { replace: true, expiresAt: u.expiresAt });
    if (!update) throw new StoreRefusal(REFUSAL.CLOCK_EXHAUSTED, u.key);
    await this.published(update);
  }

  // ---- chat ------------------------------------------------------------

  sendChat(text) {
    return this.sendChatMessage(text, false);
  }

  sendAction(text) {
    return this.sendChatMessage(text, true);
  }

  async sendChatMessage(text, action) {
    const ts = Math.floor(this.now() / 1000);
    const seq = ++this.chatSeq;
    // The sequence goes into the log as well as onto the wire: this node is
    // the only one that can answer a pull for its own seq 7, and it answers it
    // out of here.
    this.appendChat({
      ts,
      sender: this.addr,
      nick: this.nick,
      text,
      kind: action ? ChatKind.ACTION : ChatKind.MESSAGE,
      to: '',
      seq,
      node: this.nodeId,
    });
    await this.broadcast(Kind.CHAT, W.encodeChatMessage({
      sender: this.addr, nick: this.nick, text, ts, action, seq, node: this.nodeId,
    }));
  }

  /**
   * Asks each author for the lines of its own that never arrived.
   *
   * Rides the gossip tick rather than firing on the gap itself: a missing
   * sequence is most often a reordering that resolves within milliseconds, and
   * asking immediately would turn every reorder into a round trip.
   */
  async pullChatGaps() {
    for (const plan of this.chatGaps.pullPlans()) {
      this.metrics.chatPullsSent++;
      await this.send(plan.addr, Kind.CHAT_PULL,
        W.encodeChatPull({ from: this.addr, seqs: plan.seqs }));
    }
  }

  /** What each author's stream looks like from here, for the diagnostics. */
  chatGapStats() {
    return this.chatGaps.stats().map((g) => ({ ...g, nick: this.nickOf(g.addr) }));
  }

  /**
   * Runs one broadcast past the sequence tracker and appends it if it is new,
   * reporting whether it was.
   *
   * A duplicate is dropped rather than appended. That matters more than it
   * used to: re-delivering a line is exactly what the repair path does, so
   * without this the cure would put a second copy of every recovered line on
   * screen.
   */
  acceptChat(m) {
    // Nothing legitimate delivers this node its own broadcast: it appends its
    // own lines on send, and no peer echoes them back. Taking one is how a
    // single bad line spreads — it lands in *our* log, is handed out in every
    // state snapshot afterwards, and every node that syncs seeds its
    // high-water mark for us from it. One forged sequence then silences this
    // node across the whole cluster.
    const selfAuthored = (m.node && m.node === this.nodeId)
      || (!m.node && m.sender && m.sender === this.addr);
    if (selfAuthored) {
      this.metrics.chatSelfAttributed++;
      return false;
    }
    const before = this.chatGaps.outstanding();
    let recovered = false;
    const outcome = this.chatGaps.observe(m);
    if (outcome === ChatOutcome.DUPLICATE) {
      this.metrics.chatDuplicates++;
      return false;
    }
    if (outcome === ChatOutcome.FILLED_GAP) {
      this.metrics.chatRecovered++;
      recovered = true;
    } else {
      const grew = this.chatGaps.outstanding() - before;
      if (grew > 0) this.metrics.chatGapsFound += grew;
    }
    const entry = {
      ts: m.ts,
      sender: m.sender,
      nick: m.nick,
      text: m.text,
      kind: m.action ? ChatKind.ACTION : ChatKind.MESSAGE,
      to: '',
      seq: m.seq,
      node: m.node,
    };
    // A repaired line is older than everything that followed it, so it goes
    // back where it was said rather than at the bottom.
    if (recovered) this.insertChat(entry);
    else this.appendChat(entry);
    return true;
  }

  /**
   * Answers a peer asking for lines of ours it never received.
   *
   * Only our own broadcasts are served. A third party's copy of someone else's
   * seq 7 is hearsay — it would propagate whatever that node happened to hold,
   * including nothing.
   */
  async handleChatPull(req) {
    if (!req.from || req.seqs.length === 0) return;
    const wanted = req.seqs.slice(0, W.MAX_CHAT_PULL);
    // Ownership is decided by node id, not address: the id is what the
    // sequence numbering belongs to and it outlives a restart or a change of
    // address, while the address does not. Matching on the address meant a node
    // whose address had moved answered a pull for its own seq 7 with "gone for
    // good" while that line was still in its log, and the asker counted it
    // lost. Address stays as a fallback for entries written before a chat entry
    // carried the id.
    const mine = new Map();
    for (const e of this.chatLog) {
      if (!e.seq) continue;
      if (e.node === this.nodeId || (!e.node && e.sender === this.addr)) mine.set(e.seq, e);
    }
    const messages = [];
    const unavailable = [];
    for (const s of wanted) {
      const e = mine.get(s);
      if (!e) unavailable.push(s);
      else {
        messages.push({
          sender: e.sender, nick: e.nick, text: e.text, ts: e.ts,
          action: e.kind === ChatKind.ACTION, seq: e.seq, node: this.nodeId,
        });
      }
    }
    this.metrics.chatPullsServed++;
    await this.send(req.from, Kind.CHAT_BACKLOG,
      W.encodeChatBacklog({ from: this.addr, messages, unavailable }));
  }

  /** Folds a backlog into the log, and records what the author cannot supply. */
  handleChatBacklog(reply) {
    for (const m of reply.messages) {
      // A repair repairs; it never introduces. See ChatTracker.expecting for
      // what accepting an unasked-for line costs.
      if (!this.chatGaps.expecting(m.node || m.sender, reply.from, m.seq)) {
        this.metrics.chatUnsolicited++;
        this.logActivity(
          `ignored an unasked-for chat line in a backlog from ${this.nickOf(reply.from)}`,
        );
        continue;
      }
      this.acceptChat(m);
    }
    if (reply.unavailable.length) {
      this.chatGaps.markUnavailable(reply.from, reply.unavailable);
      this.metrics.chatLost += reply.unavailable.length;
      this.logActivity(
        `${this.nickOf(reply.from)} can no longer supply ${reply.unavailable.length} chat line(s) this node missed`,
      );
    }
  }

  /**
   * Places a line that arrived out of order where it belongs, rather than at
   * the bottom.
   *
   * A recovered line is by definition older than what is already on screen —
   * appending it would answer "which line did I miss?" by putting the answer
   * after the lines that followed it, which reads as a new message rather than
   * a repair. Timestamps are per second, so two lines in the same second from
   * one author are separated by their sequence.
   */
  insertChat(entry) {
    let i = this.chatLog.length;
    while (i > 0) {
      const prev = this.chatLog[i - 1];
      const older = prev.ts < entry.ts
        || (prev.ts === entry.ts && !(prev.sender === entry.sender && (prev.seq || 0) > (entry.seq || 0)));
      if (older) break;
      i--;
    }
    this.chatLog.splice(i, 0, entry);
    while (this.chatLog.length > CHAT_RING) this.chatLog.shift();
    this.persist();
    this.publishChat();
  }

  /** Delivers a message to one peer only, addressed by nickname or address. */
  async sendDirect(target, text) {
    const addr = this.resolvePeer(target);
    if (!addr) return false;
    const ts = Math.floor(this.now() / 1000);
    await this.send(addr, Kind.DIRECT_MESSAGE, W.encodeChatMessage({
      sender: this.addr, nick: this.nick, text, ts, to: addr,
    }));
    this.appendChat({ ts, sender: this.addr, nick: this.nick, text, kind: ChatKind.DIRECT, to: addr });
    return true;
  }

  resolvePeer(target) {
    if (this.peers.has(target)) return target;
    for (const p of this.peers.values()) {
      if (p.nick && p.nick.toLowerCase() === String(target).toLowerCase()) return p.addr;
    }
    return '';
  }

  async renameSelf(nick) {
    const previous = this.nick;
    this.nick = nick;
    this.config = { ...this.config, nick };
    this.system(`${previous} is now known as ${nick}`);
    await this.helloAllPeers();
    this.publishStatus();
    this.publishTopology();
  }

  /**
   * Handles one line of input, slash commands included.
   *
   * Commands live in the engine rather than a front end so the TUI, the HTTP
   * gateway, the Android app and this client all understand the same vocabulary.
   */
  async submit(input) {
    const text = String(input || '').trim();
    if (!text) return;
    if (!text.startsWith('/')) {
      await this.sendChat(text);
      return;
    }
    const [cmd, rest] = split2(text.slice(1));
    switch (cmd.toLowerCase()) {
      case 'help':
      case '?':
        this.system('commands: /nick <name>  /me <text>  /msg <peer> <text>  /peers  '
          + '/keys  /get <key>  /set <key> <value>  /setttl <key> <seconds> <value>  /del <key>  '
          + '/incr <key> [amount]  /sadd <key> <element>  /srem <key> <element>');
        break;
      case 'nick':
        if (!rest) this.system('usage: /nick <name>');
        else await this.renameSelf(rest);
        break;
      case 'me':
        if (!rest) this.system('usage: /me <text>');
        else await this.sendAction(rest);
        break;
      case 'msg':
      case 'dm': {
        const [target, body] = split2(rest);
        if (!target || !body) this.system('usage: /msg <peer> <text>');
        else if (!(await this.sendDirect(target, body))) this.system(`no such peer: ${target}`);
        break;
      }
      case 'peers': {
        const known = this.peerAddrs().sort();
        if (!known.length) this.system('no peers known');
        else this.system('peers: ' + known.map((p) => this.peerName(p)).join(', '));
        break;
      }
      case 'keys': {
        const keys = this.store.entries().map((e) => e.key);
        if (!keys.length) this.system('store is empty');
        else this.system('keys: ' + keys.join(', '));
        break;
      }
      case 'get': {
        if (!rest) {
          this.system('usage: /get <key>');
          break;
        }
        const value = this.store.get(rest);
        this.system(value === undefined ? `${rest} is not set` : `${rest} = ${value}`);
        break;
      }
      case 'set': {
        const [key, value] = split2(rest);
        if (!key) this.system('usage: /set <key> <value>');
        else await this.setFromChat(key, value, 0, `set ${key}`);
        break;
      }
      case 'setttl': {
        const [key, remainder] = split2(rest);
        const [secs, value] = split2(remainder);
        const ttl = Number(secs);
        if (!key || !Number.isFinite(ttl) || ttl <= 0) this.system('usage: /setttl <key> <seconds> <value>');
        else await this.setFromChat(key, value, ttl, `set ${key} (expires in ${ttl}s)`);
        break;
      }
      case 'incr': {
        const [key, by] = split2(rest);
        const delta = by === '' ? 1 : /^[+-]?\d+$/.test(by) ? Number(by) : NaN;
        if (!key || !Number.isFinite(delta)) this.system('usage: /incr <key> [amount]');
        else await this.typedFromChat(key, () => this.increment(key, delta));
        break;
      }
      case 'sadd': {
        const [key, elem] = split2(rest);
        if (!key || !elem) this.system('usage: /sadd <key> <element>');
        else await this.typedFromChat(key, () => this.addElement(key, elem));
        break;
      }
      case 'srem': {
        const [key, elem] = split2(rest);
        if (!key || !elem) this.system('usage: /srem <key> <element>');
        else await this.typedFromChat(key, () => this.removeElement(key, elem));
        break;
      }
      case 'del':
      case 'delete':
        if (!rest) this.system('usage: /del <key>');
        else {
          const done = await this.delete(rest);
          this.system(done ? `deleted ${rest}` : `${preview(rest)} was not deleted: the store refused it`);
        }
        break;
      default:
        this.system(`unknown command: /${cmd} (try /help)`);
    }
  }

  /** Performs a /set, answering on the line the command was typed at. */
  async setFromChat(key, value, ttl, done) {
    try {
      await this.set(key, value, ttl);
    } catch (e) {
      if (!(e instanceof StoreRefusal)) throw e;
      this.system(`${preview(key)} was not set: ${StoreRefusal.explain(e.reason)}`);
      return;
    }
    this.system(done);
  }

  /** Performs an operation on a counter or a set and answers with the result. */
  async typedFromChat(key, operation) {
    try {
      const entry = await operation();
      this.system(entry ? `${key} = ${entry.value}` : `${key} is not set`);
    } catch (e) {
      if (!(e instanceof StoreRefusal)) throw e;
      this.system(`${preview(key)} was not changed: ${StoreRefusal.explain(e.reason)}`);
    }
  }

  /** Records a local-only notice. System lines carry no sender; they are what makes the pane readable. */
  system(text) {
    this.appendChat({ ts: Math.floor(this.now() / 1000), sender: '', nick: '', text, kind: ChatKind.SYSTEM, to: '' });
  }

  appendChat(entry) {
    this.chatLog.push(entry);
    while (this.chatLog.length > CHAT_RING) this.chatLog.shift();
    this.persist();
    this.publishChat();
  }

  announceJoin(addr, nick) {
    this.system(nick ? `${nick} (${addr}) joined` : `${addr} joined`);
  }

  announceLeave(addr, nick) {
    this.system(nick ? `${nick} (${addr}) left` : `${addr} left`);
  }

  logActivity(text) {
    const stamp = new Date(this.now()).toTimeString().slice(0, 8);
    this.activityLog.push(`${stamp} ${text}`);
    while (this.activityLog.length > ACTIVITY_RING) this.activityLog.shift();
    this.emit('activity', this.activityLog.slice());
  }

  // ---- inbound ---------------------------------------------------------

  handlePacket(packet) {
    const source = normalizeAddr(packet.from);
    let frame;
    try {
      frame = this.codec.decode(packet.data);
    } catch (e) {
      const reason = e instanceof DecodeException ? e.reason : DecodeError.MALFORMED;
      if (reason === DecodeError.BAD_MAC) this.metrics.authFailures++;
      else if (reason === DecodeError.REPLAY) this.metrics.replayDrops++;
      else if (reason === DecodeError.CLOCK_SKEW) this.metrics.skewDrops++;
      else this.metrics.malformedDrops++;
      // Attributed to the socket source: a rejected frame is exactly the case
      // where the sender's claim about who it is cannot be trusted.
      this.metrics.rejectedFrom(source);
      return;
    }
    this.metrics.received(frame.kind, packet.data.length);
    this.metrics.receivedFrom(source, packet.data.length);
    // A roster only ever comes from a rendezvous service, which is not a peer and
    // never will be. Remember where it came from so the diagnostics stop
    // reporting the configured seed as an unknown source.
    if (frame.kind === Kind.BOOTSTRAP_ROSTER) this.rendezvous.add(source);
    this.dispatch(frame.kind, frame.body).catch((e) => this.logActivity(`dispatch: ${e.message}`));
  }

  async dispatch(kind, bodyBuf) {
    let body;
    try {
      body = JSON.parse(bodyBuf.toString('utf8'));
    } catch {
      this.metrics.malformedDrops++;
      return;
    }
    try {
      switch (kind) {
        case Kind.KV:
          if (this.applyRemote(W.decodeKVUpdate(body))) this.publishEntries();
          break;
        case Kind.TYPED:
        case Kind.KV_BATCH: {
          let changed = false;
          for (const u of W.decodeKVBatch(body).updates) if (this.applyRemote(u)) changed = true;
          if (changed) this.publishEntries();
          break;
        }
        case Kind.CHAT:
          await this.handleChat(W.decodeChatMessage(body));
          break;
        case Kind.DIRECT_MESSAGE:
          this.handleDirect(W.decodeChatMessage(body));
          break;
        case Kind.STATE_REQUEST:
          await this.handleStateRequest(W.decodeStateRequest(body));
          break;
        case Kind.STATE_RESPONSE:
          this.mergeState(W.decodeStateResponse(body));
          break;
        case Kind.PEER_GOSSIP:
          await this.handleGossip(W.decodePeerGossip(body));
          break;
        case Kind.HELLO:
          this.handleHello(W.decodeHello(body));
          break;
        case Kind.GOODBYE:
          this.handleGoodbye(W.decodeGoodbye(body));
          break;
        case Kind.DIGEST:
          await this.handleDigest(W.decodeDigest(body));
          break;
        case Kind.TREE:
          await this.handleTree(W.decodeTreeDigest(body));
          break;
        case Kind.PULL_REQUEST:
          await this.handlePull(W.decodePullRequest(body));
          break;
        case Kind.BOOTSTRAP_ROSTER:
          await this.applyRoster(W.decodeBootstrapRoster(body));
          break;
        case Kind.FINGERPRINT:
          await this.handleFingerprint(W.decodeFingerprint(body));
          break;
        case Kind.CHAT_PULL:
          await this.handleChatPull(W.decodeChatPull(body));
          break;
        case Kind.CHAT_BACKLOG:
          this.handleChatBacklog(W.decodeChatBacklog(body));
          break;
        case Kind.FINGERPRINT_REPLY:
          // The checker reads its answers off the stream it asked over, so a
          // datagram reply needs accepting but not correlating.
          this.touchPeer(W.decodeFingerprintReply(body).from);
          break;
        default:
          this.metrics.malformedDrops++;
      }
    } catch (e) {
      this.metrics.malformedDrops++;
    }
  }

  /**
   * How far the anti-entropy sweep has walked, as one line.
   *
   * There is a cursor per peer now, so a single value would name whichever one
   * happened to be read. What matters is how many peers are part-way through a
   * sweep and where the furthest has reached.
   */
  sweepSummary() {
    const known = this.peers.size;
    if (this.aeCursors.size === 0) return `all ${known} peer(s) at the start of the keyspace`;
    const furthest = [...this.aeCursors.values()].sort().pop();
    return `${this.aeCursors.size} of ${known} peer(s) mid-sweep, furthest past "${furthest}"`;
  }

  /**
   * Asks every peer to summarise its store and compares the answers with this
   * node's.
   *
   * Over streams, not datagrams: a dropped answer would read as a peer that
   * disagrees, which is exactly the wrong conclusion to draw from packet loss.
   */
  async checkConsistency() {
    const local = this.store.fingerprint(W.FINGERPRINT_BUCKETS, 2);
    const peers = [...this.peers.keys()];
    const results = await Promise.all(peers.map((addr) => this.fingerprintPeer(addr, local)));
    results.sort((a, b) => (a.addr < b.addr ? -1 : a.addr > b.addr ? 1 : 0));

    return {
      addr: this.addr,
      keys: local.keys,
      tombstones: local.tombstones,
      clock: local.clock,
      checkedAtMs: Date.now(),
      peers: results,
      converged: !results.some((p) => p.reachable && !p.agrees),
      unreachable: results.filter((p) => !p.reachable).length,
      unsupported: results.filter((p) => p.reachable && !p.comparable).length,
      complete: results.every((p) => p.reachable && p.comparable),
    };
  }

  async fingerprintPeer(addr, local) {
    const base = {
      addr, nick: this.nickOf(addr), reachable: false, error: '',
      keys: 0, tombstones: 0, clock: 0, agrees: false, comparable: false, digestVersion: 0, capabilities: [], differingBuckets: [],
      differences: [], moreDifferences: 0,
    };
    const reply = await this.requestFingerprint(addr);
    if (!reply) return { ...base, error: 'no answer' };
    if (reply.digestVersion !== 2) return { ...base, reachable: true, digestVersion: reply.digestVersion || 0, capabilities: reply.capabilities || [], error: 'unsupported consistency digest: peer needs digest v2' };
    if (reply.buckets.length !== local.buckets.length) {
      // A peer summarising at a different granularity cannot be compared bucket
      // by bucket; say so rather than reporting a false divergence.
      return { ...base, error: `peer reported ${reply.buckets.length} buckets, this node uses ${local.buckets.length}` };
    }
    const differingBuckets = local.buckets
      .map((v, i) => (v === reply.buckets[i] ? -1 : i))
      .filter((i) => i >= 0);
    // A second round, now that the digests have said where to look. The first
    // is the cheap one every peer answers; this ships a key list for a few
    // sixteenths of the keyspace, and only to peers that actually disagree.
    const named = differingBuckets.length
      ? await this.namedDifferences(addr, differingBuckets)
      : { differences: [], moreDifferences: 0 };

    return {
      ...base,
      nick: reply.nick || base.nick,
      reachable: true, comparable: true, digestVersion: reply.digestVersion, capabilities: reply.capabilities || [],
      keys: reply.keys,
      tombstones: reply.tombstones,
      clock: reply.clock,
      agrees: differingBuckets.length === 0,
      differingBuckets,
      ...named,
    };
  }

  /**
   * Asks a peer what it holds in the buckets that disagreed, and diffs it
   * against what this node holds there.
   *
   * "They differ somewhere in bucket 7" is where a report used to stop, which
   * on a store of a few hundred keys is a sixteenth of the keyspace to go and
   * read by hand. A peer too old to understand the request answers with no
   * entries and the report falls back to the bucket indices, which is worse
   * than a key name but much better than an error.
   */
  async namedDifferences(addr, buckets) {
    const reply = await this.requestFingerprint(addr, buckets);
    if (!reply) return { differences: [], moreDifferences: 0 };

    const remote = new Map(reply.entries.map((e) => [e.key, e]));
    const local = this.store.bucketEntries(W.FINGERPRINT_BUCKETS, buckets);
    const seen = new Set();
    const diffs = [];

    for (const l of local) {
      seen.add(l.key);
      const r = remote.get(l.key);
      const agreed = !!r && versionEqual(r.version, l.version) && !!r.deleted === !!l.deleted;
      // Equal versions holding different values is divergence, not agreement:
      // neither side is newer, so replication will never resolve it. A peer too
      // old to send a hash sends an empty one, which cannot be compared and so
      // is not treated as a difference.
      // Two states of one typed value merge, so for those it is only a repair
      // that has not happened yet.
      const merges = !!r && !!l.type && l.type === r.type;
      const sameVersion = agreed && !merges && reply.digestVersion === 2 && (r.vhash !== l.vhash || (r.expiresAt || 0) !== (l.expiresAt || 0));
      if (agreed && !sameVersion && !(merges && r.vhash !== l.vhash)) continue;
      diffs.push({
        key: l.key,
        local: formatVersion(l.version),
        localDeleted: !!l.deleted,
        remote: r ? formatVersion(r.version) : '',
        remoteDeleted: r ? !!r.deleted : false,
        sameVersion,
      });
    }
    // Keys the peer holds and this node has never seen: the direction a
    // local-only walk cannot find, and the one that means a write never
    // arrived here.
    for (const r of reply.entries) {
      if (seen.has(r.key)) continue;
      diffs.push({
        key: r.key, local: '', localDeleted: false,
        remote: formatVersion(r.version), remoteDeleted: !!r.deleted,
        sameVersion: false,
      });
    }
    diffs.sort((a, b) => (a.key < b.key ? -1 : a.key > b.key ? 1 : 0));

    if (diffs.length > MAX_REPORTED_DIFFERENCES) {
      return {
        differences: diffs.slice(0, MAX_REPORTED_DIFFERENCES),
        moreDifferences: diffs.length - MAX_REPORTED_DIFFERENCES,
      };
    }
    return { differences: diffs, moreDifferences: 0 };
  }

  /**
   * One framed round trip that hands the answer back, rather than dispatching it
   * like exchangeStream does. A consistency check needs the reply, not a side
   * effect.
   */
  async requestFingerprint(peer, buckets = []) {
    let conn;
    try {
      conn = await this.transport.dial(peer);
      const pkt = this.codec.encode(Kind.FINGERPRINT, W.encodeFingerprint({ from: this.addr, buckets, digestVersion: 2 }));
      writeFrame(conn, pkt);
      this.metrics.sent(Kind.FINGERPRINT, pkt.length);

      const raw = await readFrame(conn);
      const frame = this.codec.decode(raw);
      this.metrics.received(frame.kind, raw.length);
      if (frame.kind !== Kind.FINGERPRINT_REPLY) return null;
      return W.decodeFingerprintReply(JSON.parse(frame.body.toString('utf8')));
    } catch (e) {
      this.metrics.streamErrors++;
      return null;
    } finally {
      if (conn) {
        try {
          conn.end();
        } catch (e) { /* already gone */ }
      }
    }
  }

  /**
   * This node's store summary, labelled so a report can name who produced it.
   * A request naming buckets also gets the keys held in them, which is what
   * lets the checker turn a bucket index into a name.
   */
  fingerprintReply(buckets = [], digestVersion = 0) {
    const r = this.store.fingerprint(W.FINGERPRINT_BUCKETS, digestVersion);
    r.capabilities = ['digest-v2', 'empty-value-hash', 'expiry-metadata'];
    if (digestVersion === 2) r.digestVersion = 2;
    r.from = this.addr;
    r.nick = this.nick;
    if (buckets.length) r.entries = this.store.bucketEntries(W.FINGERPRINT_BUCKETS, buckets);
    return r;
  }

  /** Answers a summary request that arrived as a datagram. */
  async handleFingerprint(req) {
    if (!req.from) return;
    this.touchPeer(req.from);
    // Digests only on this path: a key listing has no bound that fits a
    // packet, and the checker uses the stream path anyway.
    await this.send(req.from, Kind.FINGERPRINT_REPLY, W.encodeFingerprintReply(this.fingerprintReply()));
  }

  /**
   * Merges one remote update, counting and narrating the outcome.
   *
   * A rejected update is not an error — it is a conflict that last-write-wins
   * resolved — but it is invisible without the activity feed, which is exactly
   * when replication bugs hide.
   */
  applyRemote(u) {
    const { applied, refusal } = this.store.applyWithReason(u);
    if (applied) {
      this.metrics.kvApplied++;
      const who = this.writerName(u.version.node);
      if (u.action === KVAction.DELETE) this.logActivity(`${who} deleted ${preview(u.key)} (v${u.version.counter})`);
      else this.logActivity(`${who} set ${preview(u.key)} = ${preview(renderTyped(u.type, u.value))} (v${u.version.counter})`);
      return true;
    }
    // "Stale" and "refused" are not the same event and must not share a
    // counter. A node at its key limit used to narrate every entry it would
    // never hold as "ignored stale", for keys it had never seen, while its
    // diagnostics reported it healthy — the one node in the cluster that could
    // not converge was the one claiming nothing was wrong.
    if (refusal !== null) {
      this.metrics.kvRefused++;
      this.logActivity(
        `refused ${u.action} for ${u.key} (v${u.version.counter} from ` +
          `${this.writerName(u.version.node)}): ${StoreRefusal.explain(refusal)}`,
      );
      return false;
    }
    this.metrics.kvRejectedStale++;
    this.logActivity(
      `ignored stale ${u.action} for ${u.key} (v${u.version.counter} from ${this.writerName(u.version.node)})`,
    );
    return false;
  }

  async handleChat(m) {
    this.touchPeer(m.sender);
    if (m.nick) this.setPeerNick(m.sender, m.nick);
    if (!this.acceptChat(m)) return;
    // Learn about a chat sender we did not know as a peer.
    if (this.addPeer(m.sender)) {
      this.setPeerNick(m.sender, m.nick);
      this.announceJoin(m.sender, m.nick);
      await this.send(m.sender, Kind.HELLO, this.helloMessage());
    }
  }

  handleDirect(m) {
    this.touchPeer(m.sender);
    if (m.nick) this.setPeerNick(m.sender, m.nick);
    this.appendChat({
      ts: m.ts, sender: m.sender, nick: m.nick, text: m.text, kind: ChatKind.DIRECT, to: this.addr,
    });
  }

  async handleStateRequest(req) {
    this.touchPeer(req.from);
    this.metrics.stateSyncOut++;
    // The datagram path has to stay inside one packet, so it ships a bounded
    // slice of the store. A peer that used the stream path gets everything.
    await this.send(req.from, Kind.STATE_RESPONSE, W.encodeStateResponse(this.stateResponse(DATAGRAM_SYNC_LIMIT)));
  }

  /**
   * Merges a peer snapshot under last-write-wins rather than overwriting, so a
   * local edit made before the sync arrived is not clobbered by a stale value.
   */
  mergeState(resp) {
    this.metrics.stateSyncIn++;
    let changed = false;
    const typed = resp.typed || [];
    for (const u of [...resp.kv, ...typed]) {
      const { applied, refusal } = this.store.applyWithReason(u);
      if (applied) {
        this.metrics.kvApplied++;
        changed = true;
      } else if (refusal !== null) {
        this.metrics.kvRefused++;
      } else {
        this.metrics.kvRejectedStale++;
      }
    }
    if (resp.chat.length) {
      this.mergeChat(resp.chat);
      // A snapshot delivers history in bulk rather than line by line, so the
      // tracker has to be told what it holds — otherwise this node keeps
      // asking the author for lines it now has.
      this.chatGaps.seed(resp.chat);
    }
    if (changed) {
      this.logActivity(`state sync merged ${resp.kv.length + typed.length} entries`);
      this.publishEntries();
    }
  }

  /**
   * Folds synced history into the log.
   *
   * A snapshot repeats history this node may already hold — a joiner that syncs
   * from two peers is handed the same conversation twice — so entries are merged
   * on identity and put back in time order rather than appended wholesale.
   */
  mergeChat(history) {
    const key = (e) => `${e.ts}\u0001${e.sender}\u0001${e.nick}\u0001${e.text}\u0001${e.kind}\u0001${e.to}`;
    // Counted, not a set. Two identical lines are two things that were said:
    // nothing in a chat entry distinguishes them, so a set keeps one, and a
    // snapshot of a conversation where someone said "ok" twice in the same
    // second arrived here as one "ok".
    const held = new Map();
    for (const e of this.chatLog) {
      const k = key(e);
      held.set(k, (held.get(k) || 0) + 1);
    }
    const offered = new Map();
    for (const e of history) {
      const k = key(e);
      offered.set(k, (offered.get(k) || 0) + 1);
    }
    let grew = false;
    for (const entry of history) {
      const k = key(entry);
      const have = held.get(k) || 0;
      if (offered.get(k) <= have) continue; // we already hold as many as the snapshot has
      held.set(k, have + 1);
      this.chatLog.push(entry);
      grew = true;
    }
    if (!grew) return;
    this.chatLog.sort((a, b) => a.ts - b.ts);
    while (this.chatLog.length > CHAT_RING) this.chatLog.shift();
    this.persist();
    this.publishChat();
  }

  async handleGossip(g) {
    this.touchPeer(g.from);
    if (g.nick) this.setPeerNick(g.from, g.nick);
    if (g.id) this.setNodeId(g.id, g.from);
    this.recordView(g.from, g.peers);
    if (this.addPeer(g.from)) {
      // Again, now that there is a peer to name: the call above did nothing,
      // and the new peer sat on screen as a bare address until it spoke again.
      this.setPeerNick(g.from, g.nick);
      this.announceJoin(g.from, g.nick);
      await this.send(g.from, Kind.HELLO, this.helloMessage());
    }
    for (const p of g.peers) {
      if (this.addPeer(p)) {
        this.announceJoin(p, this.nickOf(p));
        await this.send(p, Kind.HELLO, this.helloMessage());
      }
    }
  }

  handleHello(h) {
 if(h.limits)this.peerLimits.set(h.from,h.limits);else this.peerLimits.delete(h.from);
    if (h.caps.includes(W.CAP_TREE)) this.peerTrees.add(h.from);
    else this.peerTrees.delete(h.from);
    this.touchPeer(h.from);
    if (h.nick) this.setPeerNick(h.from, h.nick);
    if (h.id) this.setNodeId(h.id, h.from);
    // The heartbeat says how far this author's own numbering has got, which
    // is how a quiet peer's lines become recoverable at all.
    const before = this.chatGaps.outstanding();
    this.chatGaps.announce(h.id || h.from, h.from, h.chatSeq);
    const grew = this.chatGaps.outstanding() - before;
    if (grew > 0) this.metrics.chatGapsFound += grew;
    if (this.addPeer(h.from)) {
      this.setPeerNick(h.from, h.nick);
      this.announceJoin(h.from, h.nick);
    }
  }

  /** Keeps the sender's advertised peer list, which is what makes a cluster-wide graph possible. */
  recordView(from, advertised) {
    if (!from) return;
    const owner = normalizeAddr(from);
    if (owner === normalizeAddr(this.addr)) return;
    this.gossipViews.set(owner, {
      peers: [...new Set(advertised.map(normalizeAddr).filter(Boolean))],
      atMs: this.now(),
    });
    this.publishTopology();
  }

  /**
   * Drops a peer that announced a clean shutdown. The nick is resolved before
   * removal (which forgets it) so the "left" line reads the same as an eviction.
   */
  handleGoodbye(g) {
    if (!this.peers.has(g.from)) return;
    const nick = g.nick || this.nickOf(g.from);
    this.removePeer(g.from);
    this.announceLeave(g.from, nick);
  }

  // ---- anti-entropy ----------------------------------------------------

  /**
   * Advertises a slice of the local keyspace to one peer.
   *
   * This closes the last correctness gap in the replication model: a dropped KV
   * datagram is never re-sent by the write path, so two stores stay divergent
   * until the next overlapping write. The digest carries versions, not values,
   * so a round is cheap; the peer answers with exactly the repairs needed in
   * either direction.
   *
   * The cursor walks the sorted keyspace so a store larger than one digest is
   * covered completely, batch by batch, instead of re-comparing the first N keys
   * forever.
   */
  /** The digest width actually used: never wider than one round can repair. */
  effectiveDigestBatch() {
    return Math.min(this.config.digestBatch, this.config.maxPush, this.config.maxPull);
  }

  async antiEntropyRound(target) {
    if (!target) return;
    if (this.peerTrees.has(target)) {
      this.metrics.aeRounds++;
      await this.send(target, Kind.TREE, W.encodeTreeDigest({ from: this.addr, nodes: [this.store.treeNode('')] }));
      return;
    }
    // A peer that has not said it understands the tree gets the flat digest.
    const digest = this.store.digest(this.aeCursors.get(target) || '', this.effectiveDigestBatch());
    if (digest.hi === '') this.aeCursors.delete(target); // covered the tail; start over
    else if (digest.entries.length) {
      this.aeCursors.set(target, digest.entries[digest.entries.length - 1].key);
    }
    this.metrics.aeRounds++;
    await this.send(target, Kind.DIGEST, W.encodeDigest({ ...digest, from: this.addr }));
  }

  /** Answers a peer's digest: push what this node holds and the peer does not, pull the reverse. */
  async handleDigest(d) {
    this.touchPeer(d.from);
    const { push, pull } = this.store.reconcile(d, this.config.maxPush, this.config.maxPull);
    await this.exchange(d.from, push, pull);
  }

  /**
   * Takes one step of a tree comparison: go one level down wherever the peer's
   * nodes differ from this store's, and repair whatever leaves it listed. Only
   * the receiver of a leaf acts on it, so nothing is repaired twice.
   */
  async handleTree(d) {
    if (!d.from) return;
    this.touchPeer(d.from);
    const { below, leaves } = this.store.compareTree(shuffled(d.nodes), TREE_MAX_NODES, TREE_MAX_ENTRIES);
    if (below.length || leaves.length) {
      await this.send(d.from, Kind.TREE, W.encodeTreeDigest({ from: this.addr, nodes: below, leaves }));
    }
    const push = [];
    const pull = [];
    for (const leaf of d.leaves) {
      const found = this.store.reconcileLeaf(leaf);
      push.push(...found.push);
      pull.push(...found.pull);
    }
    await this.exchange(d.from, push, pull);
  }

  /** Sends a peer what it lacks and asks for what this node does. */
  async exchange(peer, push, pull) {
    if (push.length) {
      this.metrics.aePushed += push.length;
      this.logActivity(`anti-entropy: pushing ${push.length} ${plural(push.length)} to ${this.peerName(peer)}`);
      await this.sendUpdates(peer, push);
    }
    if (pull.length) {
      this.metrics.aePulled += pull.length;
      this.logActivity(`anti-entropy: pulling ${pull.length} ${plural(pull.length)} from ${this.peerName(peer)}`);
      await this.send(peer, Kind.PULL_REQUEST, W.encodePullRequest({ from: this.addr, keys: pull }));
    }
  }

  async handlePull(req) {
    this.touchPeer(req.from);
    const updates = this.store.updatesFor(req.keys);
    if (updates.length) await this.sendUpdates(req.from, updates);
  }

  /** Ships updates as batches, split on a byte budget so a repair of large values still fits a datagram. */
  async sendUpdates(addr, updates) {
    if(this.repairsActive>=2){this.logActivity('Repair capacity busy; retry on next anti-entropy round');return;}
    this.repairsActive++;
    try { await this.sendRepair(addr,updates); } finally {this.repairsActive--;}
  }
  /** Typed values travel under a kind of their own; see Kind.TYPED. */
  async sendRepair(addr, updates) {
    await this.sendBatches(addr, Kind.KV_BATCH, updates.filter((u) => !u.type));
    await this.sendBatches(addr, Kind.TYPED, updates.filter((u) => u.type));
  }
  async sendBatches(addr, kind, updates) {
    const limits=this.peerLimits.get(addr);
    let batch = [];
    let size = 0;
    const flush = async () => {
      if (!batch.length) return;
      const payload = W.encodeKVBatch({ updates: batch });
      batch = [];
      size = 0;
      await this.send(addr, kind, payload);
      await new Promise(resolve=>setImmediate(resolve));
    };
    for (const u of updates) {
      // Rough per-entry overhead for the JSON keys and the version object.
      if(u.action===KVAction.SET && limits?.max_value_bytes>0 && Buffer.byteLength(u.value||'')>limits.max_value_bytes)continue;
      const entrySize = Buffer.byteLength(JSON.stringify(W.encodeKVUpdate(u)))+1;
      if (batch.length && (size + entrySize > BATCH_BYTES || batch.length >= BATCH_ENTRIES)) await flush();
      batch.push(u);
      size += entrySize;
    }
    await flush();
  }

  // ---- state sync & bootstrap ------------------------------------------

  /** Builds a snapshot for a joining peer. A limit of 0 means the whole store, safe only on a stream. */
  stateResponse(limit) {
    const updates = this.store.updates();
    // Direct messages are stripped: handing a joining node someone else's private
    // conversation because it asked for history would be a quiet privacy leak.
    const chat = this.chatLog.filter((e) => e.kind !== ChatKind.DIRECT).slice(-STATE_SYNC_CHAT_LINES);
    const sent = limit > 0 ? updates.slice(0, limit) : updates;
    return { kv: sent.filter((u) => !u.type), typed: sent.filter((u) => u.type), chat };
  }

  /**
   * Serves one inbound stream. A stream carries exactly one request frame and one
   * response frame, which is all state sync needs and keeps the connection
   * short-lived.
   */
  async serveStream(conn) {
    try {
      const raw = await readFrame(conn);
      const frame = this.codec.decode(raw);
      this.metrics.received(frame.kind, raw.length);
      if (frame.kind === Kind.STATE_REQUEST) {
        const req = W.decodeStateRequest(JSON.parse(frame.body.toString('utf8')));
        this.touchPeer(req.from);
        this.metrics.stateSyncOut++;
        // A stream has no datagram ceiling: send the whole store.
        const pkt = this.codec.encode(Kind.STATE_RESPONSE, W.encodeStateResponse(this.stateResponse(0)));
        writeFrame(conn, pkt);
        this.metrics.sent(Kind.STATE_RESPONSE, pkt.length);
      } else if (frame.kind === Kind.FINGERPRINT) {
        const req = W.decodeFingerprint(JSON.parse(frame.body.toString('utf8')));
        this.touchPeer(req.from);
        // A stream has no datagram ceiling, so this is where a request that
        // named buckets gets the keys in them answered.
        const pkt = this.codec.encode(Kind.FINGERPRINT_REPLY,
          W.encodeFingerprintReply(this.fingerprintReply(req.buckets, req.digestVersion)));
        writeFrame(conn, pkt);
        this.metrics.sent(Kind.FINGERPRINT_REPLY, pkt.length);
      } else {
        await this.dispatch(frame.kind, frame.body);
      }
    } catch (e) {
      this.metrics.streamErrors++;
    } finally {
      // Wait for the flush rather than guessing at it: a state response is a
      // whole store, and a fixed grace period before destroy is a throughput
      // assumption that a large one outgrows — truncating the reply into
      // something the peer reads as a broken stream.
      try {
        await new Promise((resolve) => {
          conn.once('error', resolve);
          conn.end(() => resolve());
        });
      } catch {
        // already gone
      }
      if (conn.destroy) conn.destroy();
    }
  }

  /** One framed request/response round trip. Resolves false when the stream path is unavailable. */
  async exchangeStream(peer, kind, value) {
    const transport = this.transport;
    if (!transport) return false;
    let conn;
    try {
      conn = await transport.dial(peer);
    } catch {
      return false;
    }
    try {
      const pkt = this.codec.encode(kind, value);
      writeFrame(conn, pkt);
      this.metrics.sent(kind, pkt.length);
      const raw = await readFrame(conn);
      const frame = this.codec.decode(raw);
      this.metrics.received(frame.kind, raw.length);
      await this.dispatch(frame.kind, frame.body);
      return true;
    } catch (e) {
      this.metrics.streamErrors++;
      return false;
    } finally {
      try {
        conn.end();
        if (conn.destroy) conn.destroy();
      } catch {
        // already gone
      }
    }
  }

  /**
   * Pulls a peer's snapshot, preferring the stream path so the response is not
   * capped by the datagram size. A store or chat history larger than a datagram
   * used to sync as nothing at all: the send simply failed.
   */
  async requestStateFrom(peer) {
    const req = W.encodeStateRequest({ from: this.addr });
    if (await this.exchangeStream(peer, Kind.STATE_REQUEST, req)) return;
    await this.send(peer, Kind.STATE_REQUEST, req);
  }

  /**
   * Pulls the snapshots of a few random peers and merges them. One peer's
   * snapshot carries that peer's gaps; what several hold between them carries
   * far fewer, and merging is safe in any order. The pulls run at once, so a
   * peer that does not answer costs only itself.
   */
  async requestStateFromPeers() {
    const peers = shuffled(this.peerAddrs()).slice(0, STATE_SYNC_PEERS);
    await Promise.all(peers.map((p) => this.requestStateFrom(p)));
  }

  /** Contacts bootstrap, greets everyone learned, and pulls a few peers' stores. */
  async join() {
    await this.registerWithBootstrap();
    await this.discoverFromBootstrap();
    await this.helloAllPeers();
    await this.requestStateFromPeers();
  }

  async registerWithBootstrap() {
    const reg = W.encodeBootstrapRegister({ from: this.addr, nick: this.nick });
    for (const seed of this.config.seeds) {
      if (seed) await this.send(seed, Kind.BOOTSTRAP_REGISTER, reg);
    }
  }

  /**
   * Asks the seeds for the roster: the stream path first (an unbounded roster),
   * then datagrams, whose reply arrives asynchronously through the packet loop —
   * so an unreachable rendezvous service can never stall startup.
   */
  async discoverFromBootstrap() {
    const req = W.encodeBootstrapDiscover({ from: this.addr });
    for (const seed of this.config.seeds) {
      if (!seed) continue;
      if (await this.exchangeStream(seed, Kind.BOOTSTRAP_DISCOVER, req)) return;
    }
    for (const seed of this.config.seeds) {
      if (seed) await this.send(seed, Kind.BOOTSTRAP_DISCOVER, req);
    }
  }

  /** Adopts the peers a bootstrap reported. */
  /**
   * Adopts the peers a bootstrap reported.
   *
   * Learning a peer here is announced like learning one any other way. Eviction
   * always announces a departure, so a roster entry adopted in silence and
   * never heard from produced a "left" for a node that had never been seen to
   * join — which reads as a node leaving twice.
   */
  async applyRoster(roster) {
    if (roster.seenAt) this.seenAt = roster.seenAt;
    let learned = false;
    for (const p of roster.peers) {
      const isNew = this.addPeer(p.addr);
      if (p.nick) this.setPeerNick(p.addr, p.nick);
      if (isNew) {
        learned = true;
        this.announceJoin(p.addr, this.nickOf(p.addr));
      }
    }
    if (!learned) return;
    await this.helloAllPeers();
    await this.requestStateFromPeers();
  }

  // ---- loops -----------------------------------------------------------

  async gossipTick() {
    const known = this.peerAddrs();
    if (!known.length) return;
    await this.gossipTo(known[Math.floor(Math.random() * known.length)]);
  }

  /**
   * One gossip round to a single peer: our membership view, then a digest.
   *
   * Reconciliation is piggybacked on the same tick — gossip already picked a
   * random peer, and the digest is what makes convergence a mechanism rather
   * than a hope.
   */
  async gossipTo(target) {
    if (!target) return;
    await this.send(target, Kind.PEER_GOSSIP, W.encodePeerGossip({
      from: this.addr, nick: this.nick, id: this.nodeId, peers: this.gossipPeers(),
    }));
    await this.antiEntropyRound(target);
    // And the same for chat, which has no digest of its own.
    await this.pullChatGaps();
  }

  async heartbeatTick() {
    await this.registerWithBootstrap();
    // Alone? The initial join may have raced bootstrap's startup or lost its
    // packet — re-ask bootstrap.
    if (!this.peerAddrs().length) await this.discoverFromBootstrap();
    await this.helloAllPeers();
    this.publishStatus();
  }

  evictTick() {
    const now = this.now();
    // Strangers are heard too; their stamps go once they are no use.
    for (const [a, t] of this.heardAtMs) if (!this.peers.has(a) && now - t > this.config.evictThresholdMs) this.heardAtMs.delete(a);
    const stale = [...this.peers.values()].filter((p) => now - p.lastSeenMs > this.config.evictThresholdMs);
    for (const peer of stale) {
      this.removePeer(peer.addr);
      this.announceLeave(peer.addr, peer.nick);
    }
    this.pruneViews(now);
  }

  pruneViews(nowMs) {
    const ttl = Math.max(60_000, this.config.gossipIntervalMs * 6);
    let dropped = false;
    for (const [addr, view] of [...this.gossipViews]) {
      if (nowMs - view.atMs > ttl) {
        this.gossipViews.delete(addr);
        dropped = true;
      }
    }
    if (dropped) this.publishTopology();
  }

  sweepTick() {
    const expired = this.store.sweepExpired();
    if (expired > 0) {
      this.metrics.kvExpired += expired;
      this.logActivity(`${expired} key(s) expired`);
      this.publishEntries();
    }
    if (this.config.tombstoneTtlSec > 0) {
      const gced = this.store.gcTombstones(this.config.tombstoneTtlSec);
      if (gced > 0) {
        this.metrics.kvGced += gced;
        this.logActivity(`${gced} tombstone(s) reclaimed`);
      }
    }
    this.metrics.sample(this.now());
    this.publishMetrics();
  }

  // ---- persistence & publishing ----------------------------------------

  persist() {
    if (!this.persister) return;
    this.persistGen++;
    this.persister.save(this.persistGen, () => {
      const { clock, entries } = this.store.snapshotState();
      return {
        node_id: this.nodeId,
        clock,
        entries,
        chat: this.chatLog.map(W.encodeChatEntry),
        chat_seq: this.chatSeq,
      };
    });
  }

  publishEntries() {
    this.emit('entries', this.store.page().entries);
    this.publishStatus();
  }

  publishPeers() {
    this.emit('peers', [...this.peers.values()].sort((a, b) => (a.addr < b.addr ? -1 : 1)));
    this.publishStatus();
    this.publishTopology();
  }

  publishChat() {
    this.emit('chat', this.chatLog.slice());
  }

  publishMetrics() {
    this.emit('metrics', this.metrics.snapshot());
  }

  publishTopology() {
    this.emit('topology', this.topology());
  }

  /**
   * The cluster graph, with each node's place on the canvas already worked out.
   *
   * The layout is computed here rather than in the renderer so there is one
   * implementation of it to keep correct, and so a report and a drawing always
   * agree about where a node sits.
   */
  topology() {
    const topology = buildTopology({
      selfAddr: this.addr,
      selfNick: this.nick,
      peers: [...this.peers.values()],
      views: Object.fromEntries(this.gossipViews),
      nowMs: this.now(),
    });
    const places = placeGraph(topology);
    return {
      ...topology,
      nodes: topology.nodes.map((n) => ({ ...n, ...(places.get(n.addr) || { x: 0, y: 0 }) })),
    };
  }

  status() {
    return {

      addr: this.addr,
      nick: this.nick,
      nodeId: this.nodeId,
      cluster: this.config.cluster,
      peers: this.peers.size,
      keys: this.store.size(),
      tombstones: this.store.tombstones(),
      uptimeSec: this.startedAtMs === 0 ? 0 : Math.floor((this.now() - this.startedAtMs) / 1000),
      running: this.isRunning,
      connected: this.peers.size > 0,
    };
  }

  publishStatus() {
    this.emit('status', this.status());
  }

  chat() {
    return this.chatLog.slice();
  }

  activity() {
    return this.activityLog.slice();
  }

  entries() {
    return this.store.entries();
  }

  peerList() {
    return [...this.peers.values()].sort((a, b) => (a.addr < b.addr ? -1 : 1));
  }

  /**
   * Everything this node knows about itself, in one snapshot.
   *
   * Collected here rather than read field by field from the UI so a report is
   * internally consistent: peers, counters and topology all describe the same
   * instant.
   */
  diagnostics() {
    const snapshot = this.metrics.snapshot();
    const traffic = new Map(this.metrics.addrs().map((t) => [t.addr, t]));
    const selfAddr = normalizeAddr(this.addr);
    const known = new Set([...this.peers.keys()].map(normalizeAddr));

    const peers = this.peerList().map((peer) => {
      const key = normalizeAddr(peer.addr);
      const t = traffic.get(key);
      const view = this.gossipViews.get(key);
      return {
        addr: peer.addr,
        nick: peer.nick,
        known: true,
        firstSeenMs: peer.firstSeenMs,
        lastSeenMs: peer.lastSeenMs,
        packetsOut: t ? t.packetsOut : 0,
        packetsIn: t ? t.packetsIn : 0,
        bytesOut: t ? t.bytesOut : 0,
        bytesIn: t ? t.bytesIn : 0,
        rejected: t ? t.rejected : 0,
        sendErrors: t ? t.sendErrors : 0,
        advertisedPeers: view ? view.peers.length : -1,
        lastGossipMs: view ? view.atMs : 0,
      };
    });

    // An address that sends packets while being no peer of ours is worth showing:
    // it is what a NAT, a stale peer or a wrong advertise host looks like from
    // here. A rendezvous service is none of those — it answers with a roster and
    // is never a peer — so it is excluded rather than reported as an anomaly on
    // every healthy node that uses one.
    // One packet from an address that then went quiet — a peer evicted a
    // moment before its last gossip landed, or a node that simply left — is
    // not a misconfiguration. A misconfigured node talks continuously, so it
    // stays on the list; a departure ages off it instead of becoming a
    // permanent anomaly.
    const strangerCutoff = this.now() - STRANGER_QUIET_WINDOW_MS;
    const strangers = [...traffic.values()]
      .filter((t) => t.addr !== selfAddr && !known.has(t.addr) && !this.rendezvous.has(t.addr)
        && (t.packetsIn > 0 || t.rejected > 0)
        && (t.lastInMs || 0) >= strangerCutoff)
      .map((t) => ({
        addr: t.addr,
        nick: '',
        known: false,
        packetsIn: t.packetsIn,
        packetsOut: t.packetsOut,
        bytesIn: t.bytesIn,
        bytesOut: t.bytesOut,
        rejected: t.rejected,
        sendErrors: t.sendErrors,
        advertisedPeers: -1,
        firstSeenMs: 0,
        lastSeenMs: 0,
        lastGossipMs: 0,
      }))
      .sort((a, b) => (a.addr < b.addr ? -1 : 1));

    return {
      // Store limits each peer advertised on its heartbeat that differ from
      // ours: a key one side holds and the other refuses can never converge.
      replicationWarnings: [...this.peerLimits]
        .filter(([addr, l]) => this.peers.has(addr)
          && (l.max_keys !== this.store.limits.maxKeys || l.max_value_bytes !== this.store.limits.maxValueBytes))
        .sort(([a], [b]) => (a < b ? -1 : 1))
        .map(([addr, l]) => `${addr}: max_value_bytes=${l.max_value_bytes}, max_keys=${l.max_keys}; unequal limits can prevent convergence`),
      addr: this.addr,
      nick: this.nick,
      nodeId: this.nodeId,
      cluster: this.config.cluster,
      keyFingerprint: keyFingerprint(this.config.psk, this.config.cluster),
      pskSet: this.config.psk.length > 0,
      configuredPort: this.config.port,
      boundPort: this.transport ? this.transport.port : 0,
      streamListener: this.transport ? this.transport.streamsAvailable : false,
      advertiseHost: this.config.advertiseHost,
      localIpv4: localIpv4(),
      advertiseMismatch: this.advertiseMismatch(),
      running: this.isRunning,
      startedAtMs: this.startedAtMs,
      uptimeSec: this.startedAtMs === 0 ? 0 : Math.floor((this.now() - this.startedAtMs) / 1000),
      gossipIntervalMs: this.config.gossipIntervalMs,
      heartbeatIntervalMs: this.config.heartbeatIntervalMs,
      evictThresholdMs: this.config.evictThresholdMs,
      sweepIntervalMs: this.config.sweepIntervalMs,
      tombstoneTtlSec: this.config.tombstoneTtlSec,
      seeds: this.config.seeds,
      peers,
      strangers,
      idConflicts: this.idConflicts(),
      impostors: [...this.impostors].sort(),
      chatGaps: this.chatGapStats(),
      store: { ...this.store.stats(), digestCursor: this.sweepSummary() },
      metrics: snapshot,
      topology: this.topology(),
      chatLines: this.chatLog.length,
      activityLines: this.activityLog.length,
      dataFile: this.dataFile || '',
      loadError: this.loadError || '',
      persistence: this.persister ? { ...this.persister.health } : { enabled: false },
    };
  }
}

/** A copy in random order. */
function shuffled(items) {
  const out = [...items];
  for (let i = out.length - 1; i > 0; i--) {
    const j = Math.floor(Math.random() * (i + 1));
    [out[i], out[j]] = [out[j], out[i]];
  }
  return out;
}

function split2(s) {
  const trimmed = String(s || '').trim();
  const i = trimmed.search(/[ \t]/);
  if (i < 0) return [trimmed, ''];
  return [trimmed.slice(0, i), trimmed.slice(i + 1).trim()];
}

/**
 * Renders a key or a value for a one-line activity entry.
 *
 * A key and a value are both arbitrary UTF-8, and a newline in either one
 * breaks the line in two in every pane that shows it, so one entry reads as
 * two. This was only ever applied to the value, and only the length half of it.
 */
function preview(value) {
  const v = String(value || '').replace(/\n/g, ' ⏎ ').replace(/\r/g, '').replace(/\t/g, ' ');
  return v.length > 40 ? `${v.slice(0, 37)}...` : v;
}

function plural(n) {
  return n === 1 ? 'entry' : 'entries';
}

module.exports = {
  NodeEngine,
  DEFAULTS,
  split2,
  preview,
  CHAT_RING,
  ACTIVITY_RING,
  DATAGRAM_SYNC_LIMIT,
  STRANGER_QUIET_WINDOW_MS,
  BATCH_BYTES,
  BATCH_ENTRIES,
};
