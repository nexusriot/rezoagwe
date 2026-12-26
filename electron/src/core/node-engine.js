'use strict';

const crypto = require('node:crypto');
const { EventEmitter } = require('node:events');

const W = require('../proto/wire');
const { Kind, KVAction, ChatKind, versionEqual } = W;
const { Codec, DecodeError, DecodeException, prepareKey } = require('../proto/codec');
const { invitationCode } = require('../proto/invite');
const { qrRows } = require('../proto/qr');
const { Role, chatAuthor, valueSigner, namedSigner } = require('../proto/identity');
const { UdpTransport, PacketTooLargeError } = require('../net/udp');
const { StoreRefusal } = require('./refusal');
const { renderTyped, normalizeTyped } = require('../proto/typed');
const { describeValue } = require('../proto/value');
const { writeFrame, writeFrameWait, readFrame, frameWithLength, FrameStream } = require('../net/framing');
const { normalizeAddr, validPeerAddr, joinHostPort, localIpv4, splitHostPort, sameHost, stickyHost } = require('../net/addr');
const { KvStore, REFUSAL, MAX_VERSION_COUNTER } = require('./kvstore');
const { ChatTracker, ChatOutcome } = require('./chatseq');
const { ChatHistory, chatPath, messageOf } = require('./chathistory');
const { confirm, confirmFor, describe } = require('./confirm');
const { Metrics } = require('./metrics');
const { Persister } = require('./persistence');
const { RepairQueues } = require('./repairqueue');
const { MemberList, parseWriters, parseReaders } = require('./members');
const { LockedError } = require('./vault');
const { plainLeftovers } = require('./profiles');
const Writer = require('./writer');
const { buildTopology, placeGraph } = require('./topology');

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
/** How long a joiner waits for anything more from one peer before it also asks the next. */
const STATE_SYNC_STAGGER_MS = 2000;

/** One answer in a tree exchange carries at most this many nodes, and lists at most this many entries beyond its first leaf. */
const TREE_MAX_NODES = 512;
const TREE_MAX_ENTRIES = 1024;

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
  /** Other keys whose packets are accepted, while the cluster changes to a new one. */
  acceptPsks: [],
  /** Also talks to nodes from before encryption. */
  allowUnencrypted: false,
  /** Member ids whose decisions about members count, or 'self'. Without any, whoever has the psk belongs. */
  admins: [],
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
  /** Lines of chat to keep. Up to 500 are in the state file; more go into a file of their own. */
  chatHistory: 0,
  // The most bytes a second anti-entropy may send, all peers together, 0 for no limit.
  repairRate: 0,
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
    this.peerLimits = new Map();
    this.repairs = new RepairQueues(this, this.config.repairRate);
    /** Peers that said they understand Kind.TREE. */
    this.peerTrees = new Set();
    /** Everything a peer said it can do; none for one that has said nothing yet. */
    this.peerCaps = new Map();
    /** The hashes of the member lists peers go by, '' for one that checks nobody. */
    this.peerLists = new Map();
    // Injectable so the multi-node tests can run a whole cluster in memory over
    // a lossy network instead of on real sockets.
    this.listen = opts.listen || ((port, o) => UdpTransport.listen(port, o));
    this.now = opts.now || Date.now;

    // The source address a rendezvous service last observed this node arriving
    // from, or '' while none has answered. Only a rendezvous can supply it.
    this.seenAt = '';

    this.persister = this.dataFile
      ? new Persister(this.dataFile, { durability: this.config.durability, vault: opts.vault, onError: (e) => this.logActivity(`persist failed: ${e.message}`) })
      : null;

    let saved = null;
    if (this.persister) {
      try {
        saved = this.persister.load();
        try {
          KvStore.checkState(saved && saved.entries);
        } catch (e) {
          this.persister.protect(e);
          throw e;
        }
      } catch (e) {
        // A corrupt state file must not stop the node: losing the store is bad,
        // refusing to start is worse.
        saved = null;
        if (e instanceof LockedError) this.locked = `${this.dataFile}: ${e.message}`;
        else this.loadError = e.message;
      }
    }

    // Identity is persisted, not derived from the listen address: a node that
    // moves to another port is still the same writer, and its version tiebreak
    // has to stay stable or its old and new writes sort oddly against each other.
    this.nodeId = (saved && saved.node_id) || crypto.randomUUID();
    this.store = new KvStore(this.nodeId, { nowMs: () => this.now(), nowSec: () => Math.floor(this.now() / 1000), limits: this.config.limits });
    const writer = this.persister && !this.locked ? Writer.take(this.dataFile, saved) : '';
    this.store.writer = writer || Writer.newWriterId();
    // With no state there is a new identity, and nothing published under it.
    this.store.behind = !!(saved && saved.node_id) && !writer;
    this.metrics = new Metrics();
    this.openMembers(opts.vault);
    this.store.privacy = this.members;
    this.store.sign = (u) => this.members.self.signValue(this.config.cluster, u);
    this.codec = new Codec(this.config.psk, this.config.cluster, {
      accept: this.config.acceptPsks, allowUnencrypted: this.config.allowUnencrypted, now: this.now,
      identity: this.members.self, alwaysSign: this.members.managed,
    });
    /** Why the rendezvous that answered last gave no list of nodes, or ''. */
    this.rosterRefused = '';
    this.useKeys();
    this.store.textOnly = this.config.allowUnencrypted;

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
    this.talk = new ChatHistory({
      file: this.dataFile && !this.locked ? chatPath(this.dataFile) : '', keep: this.config.chatHistory,
      vault: opts.vault, syncs: !!this.persister && this.persister.syncs,
    });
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
    /** Whether chatSeq has had its fresh start. See writer.js. */
    this.chatSkipped = false;
    this.chatGaps = new ChatTracker();
    this.startedAtMs = 0;
    /** Whether everything is new here, so that none of it is news. */
    this.newcomer = !saved;
    this.nick = this.config.nick;

    if (saved) {
      this.store.loadState(saved.clock, saved.entries);
      this.rulesChanged();
      // Persisted for the same reason the node id is: a restart that began
      // counting again at 1 would make every peer read the whole conversation
      // as a gap.
      this.chatSeq = Number(saved.chat_seq) || 0;
      if (this.store.behind) {
        // At once rather than with the next line, so that heartbeats give the
        // peers the new run's start and its first line can be missed.
        this.chatSeq = Writer.freshStart(this.chatSeq, this.now());
        this.chatSkipped = true;
      }
    }
    this.openChat((saved && saved.chat) || []);
    // The log on disk knows how far each author had got. Without this the
    // tracker starts blank and anything said while this node was down is
    // lost in silence.
    this.chatGaps.seed(this.chatLog);
    this.store.setOnChange(() => this.persist());
    // A freshly generated identity has to reach disk even before the first
    // write, or a restart before any write would mint another one.
    if (this.persister && (!saved || saved.node_id !== this.nodeId || this.persister.rewrite || this.talk.owed)) this.persist();
  }

  /** Every line this node keeps, oldest first. */
  get chatLog() { return this.talk.lines; }

  set chatLog(lines) { this.talk.lines = lines; }

  openChat(saved) {
    const lines = [];
    for (const entry of saved) {
      try {
        lines.push(W.decodeChatEntry(entry));
      } catch {
        // one unreadable line is not worth discarding the conversation
      }
    }
    if (this.persister) this.persister.also = () => this.talk.save();
    try {
      this.talk.open(lines);
    } catch (e) {
      this.chatError = e.message;
    }
  }

  /**
   * Loads this node's key and the member list. Without them it does not start:
   * a mistyped administrator must not mean that nobody is checked.
   */
  openMembers(vault) {
    const { admins, cluster, nick, psk, allowUnencrypted } = this.config;
    const cfg = { cluster, nick, psk, node: this.nodeId, now: this.now };
    try {
      if (!this.locked) {
        this.members = new MemberList({ ...cfg, admins, vault, path: this.dataFile ? `${this.dataFile}.members` : '' });
        if (this.members.managed && allowUnencrypted) {
          throw new Error('Administrators and "Allow nodes that do not encrypt yet" exclude each other: such nodes '
            + 'cannot prove who they are');
        }
        return;
      }
    } catch (e) {
      if (e instanceof LockedError) this.locked = e.message;
      else this.membersError = e.message;
    }
    this.members = new MemberList(cfg);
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
    // Starting empty would throw away a state that is perfectly good, for want of a key.
    if (this.locked) throw new LockedError(this.locked);
    if (this.membersError) throw new Error(this.membersError);
    // Left by a stop in this same process; from here on it could go stale.
    if (this.persister) Writer.take(this.dataFile, null);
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
    if (!transport) { await this.saveLast(); return; }
    await this.broadcast(Kind.GOODBYE, W.encodeGoodbye({ from: this.addr, nick: this.nick }));
    this.members.keepContacts(this.gossipPeers());
    for (const t of this.timers) clearInterval(t);
    this.timers = [];
    this.transport = null;
    this.repairs.cancelAll();
    await transport.close();
    this.peers.clear();
    this.heardAtMs.clear();
    this.idToAddr.clear();
    this.idBindings.clear();
    this.impostors.clear();
    this.rendezvous.clear();
    this.gossipViews.clear();
    await this.saveLast();
    this.publishPeers();
    this.publishStatus();
  }

  /** The save a shutdown waits for, and with it the word to the next start that nothing is missing. */
  async saveLast() {
    if (!this.persister) return;
    this.members.flush();
    // The clock also moves on updates that change nothing, which save nothing.
    this.persist();
    await this.persister.flush();
    const { error, pending } = this.persister.health;
    // Still behind, having written nothing since it started: the next start is too.
    if (error || pending || this.store.behind) return;
    try {
      Writer.leave(this.dataFile, { writer: this.store.writer, node_id: this.nodeId, clock: this.store.clock, chat_seq: this.chatSeq });
    } catch (e) {
      this.logActivity(`writer id not kept: ${e.message}`);
    }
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

  /** Sends a message in the form, or forms, the peer understands. */
  async sendMessage(addr, msg) {
    for (const pkt of this.framesFor(addr, msg)) await this.sendFrame(addr, msg.kind, pkt);
  }

  /** What to send one peer: nothing if it may not have it. */
  framesFor(addr, msg) {
    return this.maySend(addr, msg.kind) ? msg.frames(normalizeAddr(addr)) : [];
  }

  async sendFrame(addr, kind, pkt) {
    const transport = this.transport;
    if (!transport) return;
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
   * One-way: unlike roundTrip there is no reply to wait for, so the
   * connection closes as soon as the frame is written.
   */
  async sendStream(addr, kind, pkt, connected = () => {}) {
    const transport = this.transport;
    if (!transport || !transport.streamsAvailable) return false;
    let conn;
    try {
      conn = await transport.dial(addr);
    } catch {
      return false;
    }
    connected(conn);
    try {
      // end(frame, cb) rather than write(frame): it flushes and then sends the
      // FIN, and the callback is the only signal that the bytes actually left.
      // Writing and closing instead discards whatever is still queued — for a
      // small frame that is nothing, for a large one it is most of it, and the
      // receiver then reads a length prefix promising more than ever arrives.
      // This path exists for exactly the frames big enough to hit that.
      await new Promise((resolve, reject) => {
        conn.once('error', reject);
        // The callback also runs, with the reason, when a stalled peer gets the
        // connection destroyed.
        conn.end(frameWithLength(pkt), (e) => (e ? reject(e) : resolve()));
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
    return this.sendMessage(addr, this.codec.message(kind, value));
  }

  /** Sends one message to every known peer. It is serialised and encrypted once: replay caches are per receiver. */
  async broadcast(kind, value) {
    const msg = this.codec.message(kind, value);
    await Promise.all([...this.peers.keys()].map((addr) => this.sendMessage(addr, msg)));
  }

  peerAddrs() {
    return [...this.peers.keys()];
  }

  helloMessage() {
    return W.encodeHello({ from: this.addr, nick: this.nick, id: this.nodeId, chatSeq: this.chatSeq, limits:{max_value_bytes:this.store.limits.maxValueBytes,max_keys:this.store.limits.maxKeys}, caps: [W.CAP_TREE, W.CAP_SEALED, W.CAP_SIGNED, W.CAP_HISTORY, W.CAP_CONFIRM, W.CAP_MAPS, W.CAP_RULES, W.CAP_KEYS, W.CAP_PRIVATE], members: this.members.hash, rules: this.members.ruleHash, private: this.members.privateHash, session: this.codec.sessionKey(), key: this.keyState() });
  }

  /** Changes the storage limits of a running node, and tells the peers, who warn when limits differ. */
  async setLimits(limits) {
    this.config = { ...this.config, limits };
    this.store.setLimits(limits);
    await this.helloAllPeers();
  }

  setRepairRate(rate) {
    this.config = { ...this.config, repairRate: rate };
    this.repairs.setRate(rate);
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
    this.repairs.cancel(addr);
    this.peerLimits.delete(addr);
    this.peerTrees.delete(addr);
    this.peerCaps.delete(addr);
    this.peerLists.delete(addr);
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

  /** Refuses a local write that every other node would refuse. */
  requireWriter(key = '') {
    if (this.membersError) throw new Error(this.membersError);
    if (this.members.writable) {
      if (!key || this.members.mayChange(key, this.members.self.member)) return;
      const r = this.members.ruleFor(key);
      throw new StoreRefusal(REFUSAL.BARRED, key,
        `this node may not write here: only ${this.members.writersOf(r)} may change keys that start with ${preview(r.prefix)}`);
    }
    throw new StoreRefusal({
      [Role.READER]: REFUSAL.READ_ONLY_MEMBER, [Role.REMOVED]: REFUSAL.REMOVED_MEMBER,
    }[this.members.selfRole] || REFUSAL.NOT_APPROVED, key);
  }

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
    this.requireWriter(key);
    // Asked before the write rather than inferred after it: a null return says
    // only that nothing landed, and the caller owes the user the difference
    // between "someone got there first" and "no peer could ever receive this".
    // Safe to ask separately because nothing else runs in between — this is
    // one synchronous stretch up to the store call.
    const refusal = this.store.admitWrite(key, value);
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
    if (this.members.managed && u.version.node !== this.nodeId) {
      // Out of an import: passed on, not written here.
      return this.broadcast(u.type ? Kind.TYPED : Kind.KV_BATCH, W.encodeKVBatch({ updates: [u] }));
    }
    if (u.type) return this.broadcast(Kind.TYPED, W.encodeKVBatch({ updates: [u] }));
    return this.broadcast(Kind.KV, W.encodeKVUpdate(u));
  }

  /** Adds delta to a counter, creating it at zero. Concurrent increments on other nodes all count. */
  increment(key, delta = 1) {
    return this.operated(key, () => this.store.increment(key, delta));
  }

  /** Adds an element to a set, creating it empty. */
  addElement(key, elem) {
    return this.operated(key, () => this.store.addElement(key, elem));
  }

  /** Removes an element from a set; an add on another node that this one has not seen survives. */
  removeElement(key, elem) {
    return this.operated(key, () => this.store.removeElement(key, elem));
  }

  /**
   * Gives one field of a map a value, creating the map empty. Fields set elsewhere
   * at the same time stay; of two values for the same field one wins.
   */
  setField(key, name, value) {
    for (const addr of this.peerAddrs()) {
      const caps = this.peerCaps.get(addr);
      if (caps && !caps.has(W.CAP_MAPS)) return Promise.reject(new StoreRefusal(REFUSAL.NO_MAPS, key));
    }
    return this.operated(key, () => this.store.setField(key, name, value));
  }

  /** Removes one field of a map. Removing one that is not there is not an error. */
  removeField(key, name) {
    return this.operated(key, () => this.store.removeField(key, name));
  }

  /** Has peers save what this node holds for a key; see confirm.js. Null means that there is nothing. */
  async confirmKey(key, opts) {
    const [u] = this.store.updatesFor([key]);
    return u ? confirm(this, u, opts) : null;
  }

  /** Resolves once everything changed so far is in the state file. */
  async saveNow() {
    if (!this.persister) throw new Error('this node keeps nothing on disk');
    await this.persister.saved(this.persistGen);
  }

  /** Returns the entry as it now reads, or null when there is none. */
  async operated(key, operation) {
    this.requireWriter(key);
    const { update, refusal } = operation();
    if (refusal) throw new StoreRefusal(refusal, key);
    const entry = this.store.entry(key);
    if (update) await this.published(update);
    return entry;
  }

  async remove(key, expect) {
    this.requireWriter(key);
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
    this.requireWriter();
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
          try {
            if (!(await this.delete(u.key))) throw new StoreRefusal(REFUSAL.CLOCK_EXHAUSTED, u.key);
          } catch (e) {
            if (!(e instanceof StoreRefusal)) throw e;
            refuse(e.message);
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
        if ((file.cluster || '') !== this.config.cluster) { // signed for the other one
          delete u.by;
          delete u.sig;
          delete u.was;
        }
        const outcome = this.merge(u);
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
    this.requireWriter(u.key);
    const update = this.store.write(u.key, u.value, { type: u.type, replace: true });
    if (!update) throw new StoreRefusal(this.store.admitWrite(u.key, u.value) || REFUSAL.BAD_TYPED_STATE, u.key);
    await this.published(update);
  }

  /** set, but over a counter or a set as well: seeding means the file wins. */
  async seedPlain(u, ttl) {
    this.requireWriter(u.key);
    if (!this.store.wrongType(u.key)) {
      await this.set(u.key, u.value, ttl);
      return;
    }
    const refusal = this.store.admitWrite(u.key, u.value);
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

  /**
   * Looks through lines a peer holds for one of this node's own that it does not
   * know it said, and starts a new run of numbers if there is one. Once is
   * enough, and two nodes sharing an identity would never stop.
   */
  checkChatSeq(entries) {
    for (const e of entries) {
      if (e.node !== this.nodeId || !(e.seq > this.chatSeq) || this.chatSkipped) continue;
      this.chatSeq = Writer.freshStart(Math.min(e.seq, Number.MAX_SAFE_INTEGER), this.now());
      this.chatSkipped = true;
    }
  }

  async sendChatMessage(text, action) {
    const ts = Math.floor(this.now() / 1000);
    const seq = ++this.chatSeq;
    // The sequence goes into the log as well as onto the wire: this node is
    // the only one that can answer a pull for its own seq 7, and it answers it
    // out of here.
    const line = this.members.self.signChat({
      sender: this.addr, nick: this.nick, text, ts, action, seq, node: this.nodeId,
    });
    this.appendChat({
      ts,
      sender: this.addr,
      nick: this.nick,
      text,
      kind: action ? ChatKind.ACTION : ChatKind.MESSAGE,
      to: '',
      seq,
      node: this.nodeId,
      key: line.key,
      sig: line.sig,
    });
    await this.broadcast(Kind.CHAT, W.encodeChatMessage(line));
  }

  /**
   * Asks each author for the lines of its own that never arrived.
   *
   * Rides the gossip tick rather than firing on the gap itself: a missing
   * sequence is most often a reordering that resolves within milliseconds, and
   * asking immediately would turn every reorder into a round trip.
   */
  async pullChatGaps() {
    const { plans, lost } = this.chatGaps.pullPlans((addr) => this.peers.has(addr), (author, addr) => this.historian(author, addr) !== '');
    if (lost) {
      this.metrics.chatLost += lost;
      this.logActivity(`gave up on ${lost} chat line(s) this node missed: nobody here has them`);
    }
    for (const { author, addr, seqs, others } of plans) {
      if (seqs.length) {
        this.metrics.chatPullsSent++;
        await this.send(addr, Kind.CHAT_PULL, W.encodeChatPull({ from: this.addr, seqs }));
      }
      if (others.length) {
        this.metrics.chatPullsSent++;
        await this.send(this.historian(author, addr), Kind.CHAT_PULL, W.encodeChatPull({ from: this.addr, seqs: others, author }));
      }
    }
  }

  /** A peer, any one, that can be asked for the lines of an author. An author known only by address has none to ask. */
  historian(author, addr) {
    if (author === addr) return '';
    const can = this.peerAddrs().filter((p) => p !== addr && this.peerCaps.get(p)?.has(W.CAP_HISTORY));
    return can.length ? can[Math.floor(Math.random() * can.length)] : '';
  }

  /** Passes on lines of another author, as they were signed. */
  async answerForAuthor(req) {
    const messages = this.talk.of(req.author, req.seqs.slice(0, W.MAX_CHAT_PULL)).map(messageOf);
    if (!messages.length) return;
    this.metrics.chatPullsServed++;
    await this.send(req.from, Kind.CHAT_BACKLOG, W.encodeChatBacklog({ from: this.addr, author: req.author, messages }));
  }

  /**
   * Takes lines of an author from somebody else, if they are missing here and
   * prove themselves: by a member who writes under that node id or, with nobody to
   * say who belongs, by the key that author was known by before.
   */
  takeForAuthor(reply) {
    let known = '';
    for (const m of reply.messages) {
      if (!m.node || m.node !== reply.author || !this.chatGaps.waiting(m.node, m.seq)) {
        this.metrics.chatUnsolicited++;
        continue;
      }
      const author = chatAuthor(m);
      if (this.members.managed) {
        if (!this.members.wrote(m.node, author)) {
          this.metrics.memberDrops++;
          continue;
        }
      } else {
        known ||= this.talk.member(m.node) || this.members.memberAt(normalizeAddr(this.idToAddr.get(m.node) || ''));
        if (!author || author !== known) {
          this.metrics.chatUnsolicited++;
          this.logActivity(`ignored a chat line that ${this.peerName(reply.from)} says is by ${this.writerName(m.node)}: it does not prove it`);
          continue;
        }
      }
      this.acceptChat(m);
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
      ...(m.sig ? { key: m.key, sig: m.sig } : {}),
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
   * Or, when the request names another author, for lines of theirs that carry
   * their signature. Without one a copy is hearsay.
   */
  async handleChatPull(req) {
    if (!req.from || req.seqs.length === 0) return;
    if (req.author && req.author !== this.nodeId) {
      await this.answerForAuthor(req);
      return;
    }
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
        messages.push(this.members.self.signChat({
          sender: e.sender, nick: e.nick, text: e.text, ts: e.ts,
          action: e.kind === ChatKind.ACTION, seq: e.seq, node: this.nodeId,
        }));
      }
    }
    this.metrics.chatPullsServed++;
    await this.send(req.from, Kind.CHAT_BACKLOG,
      W.encodeChatBacklog({ from: this.addr, messages, unavailable }));
  }

  /** Folds a backlog into the log, and records what the author cannot supply. */
  handleChatBacklog(reply) {
    if (reply.author) {
      this.takeForAuthor(reply);
      return;
    }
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
      if (this.authentic(m)) this.acceptChat(m);
    }
    if (reply.unavailable.length) {
      this.chatGaps.markUnavailable(reply.from, reply.unavailable);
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
    this.talk.insert(entry.ts ? entry : { ...entry, ts: Math.floor(this.now() / 1000) });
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
          + '/incr <key> [amount]  /sadd <key> <element>  /srem <key> <element>  /hset <key> <field> <value>  /hdel <key> <field>  '
          + '/confirm <key>  /search <text>  /members  /approve <member> [reader]  /remove <member> [key]  /invite [reader|rendezvous]  /invites  /uninvite <id>  /key  /changekey  /rules  /rule <prefix> <member…|anyone|admins|off>  /private [<prefix> <member…|admins|off>]  /vouch');
        break;
      case 'members':
        this.describeMembers();
        break;
      case 'invite':
      case 'invites':
      case 'uninvite':
      case 'key':
      case 'changekey':
        await this.joiningFromChat(cmd.toLowerCase(), rest);
        break;
      case 'rules':
        this.describeRules();
        break;
      case 'rule':
        await this.ruleFromChat(rest.split(/\s+/).filter(Boolean));
        break;
      case 'private':
        await this.privateFromChat(rest.split(/\s+/).filter(Boolean));
        break;
      case 'vouch':
        try {
          this.system(vouchText(await this.vouch()));
        } catch (e) {
          this.system(`nothing was signed: ${e.message}`);
        }
        break;
      case 'approve':
      case 'remove':
        await this.decideFromChat(cmd.toLowerCase(), ...split2(rest));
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
        const e = this.store.entry(rest);
        this.system(!e ? `${rest} is not set` : `${rest} = ${e.private === 'locked' ? '(private: this node is not one of its readers)' : e.value}`);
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
      case 'hset': {
        const [key, more] = split2(rest);
        const [name, value] = split2(more);
        if (!key || !name) this.system('usage: /hset <key> <field> <value>');
        else await this.typedFromChat(key, () => this.setField(key, name, value));
        break;
      }
      case 'hdel': {
        const [key, name] = split2(rest);
        if (!key || !name) this.system('usage: /hdel <key> <field>');
        else await this.typedFromChat(key, () => this.removeField(key, name));
        break;
      }
      case 'confirm':
        if (!rest) this.system('usage: /confirm <key>');
        else { // not awaited: it waits for peers
          this.confirmKey(rest)
            .then((c) => this.system(c ? `${preview(rest)}: ${describe(c)}` : `${preview(rest)} is not set`))
            .catch((e) => this.logActivity(`confirm: ${e.message}`));
        }
        break;
      case 'search':
        if (!rest) this.system('usage: /search <text>');
        else this.searchChat(rest);
        break;
      case 'del':
      case 'delete':
        if (!rest) this.system('usage: /del <key>');
        else {
          try {
            const done = await this.delete(rest);
            this.system(done ? `deleted ${rest}` : `${preview(rest)} was not deleted: the store refused it`);
          } catch (e) {
            if (!(e instanceof StoreRefusal)) throw e;
            this.system(`${preview(rest)} was not deleted: ${StoreRefusal.explain(e.reason)}`);
          }
        }
        break;
      default:
        this.system(`unknown command: /${cmd} (try /help)`);
    }
  }

  searchChat(text) {
    const most = 20;
    const found = [];
    for (let before = ''; found.length <= most;) {
      const { lines, next } = this.talk.page({ before, query: text, limit: 200 });
      for (const e of lines.reverse()) if (e.kind !== ChatKind.SYSTEM) found.push(e);
      if (!next) break;
      before = next;
    }
    if (!found.length) {
      this.system(`nothing here holds "${preview(text)}"`);
      return;
    }
    this.system(`lines with "${preview(text)}"${found.length > most ? `, the newest ${most}` : ''}:`);
    for (const e of found.slice(0, most).reverse()) {
      const when = new Date(e.ts * 1000);
      const two = (n) => String(n).padStart(2, '0');
      const stamp = `${when.getFullYear()}-${two(when.getMonth() + 1)}-${two(when.getDate())} ${two(when.getHours())}:${two(when.getMinutes())}`;
      this.system(`${stamp} <${e.nick || e.sender}> ${e.text}`);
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
      this.system(entry ? `${key} = ${describeValue(entry.value)}` : `${key} is not set`);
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
    this.talk.add(entry);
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
      this.reject(e, source);
      return;
    }
    const body = parseBody(frame.body);
    // A chat line names its author, who may not be the peer that sent it.
    this.codec.heard((frame.kind !== Kind.CHAT && senderOf(body)) || source, frame);
    this.metrics.received(frame.kind, packet.data.length);
    this.metrics.receivedFrom(source, packet.data.length);
    // A roster only ever comes from a rendezvous service, which is not a peer and
    // never will be. Remember where it came from so the diagnostics stop
    // reporting the configured seed as an unknown source.
    if (frame.kind === Kind.BOOTSTRAP_ROSTER) this.rendezvous.add(source);
    if (frame.kind === Kind.RENDEZVOUS) {
      this.rendezvous.add(source);
      if (body) this.handleRendezvous(source, frame, W.decodeRendezvous(body)).catch(() => {});
      return;
    }
    if (!this.admit(frame, body)) return;
    this.dispatch(frame.kind, body).catch((e) => this.logActivity(`dispatch: ${e.message}`));
  }

  /** Counts a packet that could not be opened. source is '' for a stream. */
  reject(e, source = '') {
    const reason = e instanceof DecodeException ? e.reason : DecodeError.MALFORMED;
    if (reason === DecodeError.OLD_SESSION) { // the next hello tells its sender this node's new key
      this.metrics.oldSessionDrops++;
      return;
    }
    if (reason === DecodeError.TWIN) return; // the message arrived; this is its other form
    if (reason === DecodeError.UNENCRYPTED) {
      // Genuine, so the body can say who needs upgrading.
      this.metrics.unencryptedDrops++;
      this.codec.heard(senderOf(parseBody(e.frame.body)) || source, e.frame);
      return;
    }
    if (reason === DecodeError.BAD_MAC) this.metrics.authFailures++;
    else if (reason === DecodeError.REPLAY) this.metrics.replayDrops++;
    else if (reason === DecodeError.CLOCK_SKEW) this.metrics.skewDrops++;
    else this.metrics.malformedDrops++;
    // Attributed to the socket source: a rejected frame is exactly the case
    // where the sender's claim about who it is cannot be trusted.
    if (source) this.metrics.rejectedFrom(source);
  }

  /** body is a parsed message, or undefined when it did not parse. */
  async dispatch(kind, body) {
    if (body === undefined) {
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
          await this.mergeState(W.decodeStateResponse(body));
          break;
        case Kind.PEER_GOSSIP:
          await this.handleGossip(W.decodePeerGossip(body));
          break;
        case Kind.HELLO:
          await this.handleHello(W.decodeHello(body));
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
        case Kind.MEMBERS:
          await this.handleMembers(W.decodeMembers(body));
          break;
        case Kind.KEYS:
          await this.handleKeys(W.decodeKeys(body));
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

  /** Asks a peer for its summary. A consistency check needs the reply itself, not a side effect. */
  async requestFingerprint(peer, buckets = []) {
    try {
      const frame = await this.roundTrip(peer, Kind.FINGERPRINT,
        W.encodeFingerprint({ from: this.addr, buckets, digestVersion: 2 }));
      if (!frame || frame.kind !== Kind.FINGERPRINT_REPLY) return null;
      return W.decodeFingerprintReply(frame.body);
    } catch (e) {
      this.metrics.streamErrors++;
      return null;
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

  /** Reports a change somebody else made, for notices.js. */
  noticeKey(u) {
    if (u.version.node === this.nodeId) return; // from before a restart
    this.emit('notice', { kind: 'key', key: u.key, deleted: u.action === KVAction.DELETE, by: this.writerName(u.version.node) });
  }

  /**
   * Merges one remote update, counting and narrating the outcome.
   *
   * A rejected update is not an error — it is a conflict that last-write-wins
   * resolved — but it is invisible without the activity feed, which is exactly
   * when replication bugs hide.
   */
  applyRemote(u) {
    const { applied, refusal } = this.merge(u);
    if (applied) {
      this.noticeKey(u);
      this.metrics.kvApplied++;
      const who = this.writerName(u.version.node);
      if (u.action === KVAction.DELETE) this.logActivity(`${who} deleted ${preview(u.key)} (v${u.version.counter})`);
      else this.logActivity(`${who} set ${preview(u.key)} = ${preview(describeValue(renderTyped(u.type, u.value)))} (v${u.version.counter})`);
      return true;
    }
    // "Stale" and "refused" are not the same event and must not share a
    // counter. A node at its key limit used to narrate every entry it would
    // never hold as "ignored stale", for keys it had never seen, while its
    // diagnostics reported it healthy — the one node in the cluster that could
    // not converge was the one claiming nothing was wrong.
    if (refusal !== null) {
      if (refusal !== REFUSAL.UNPROVEN && refusal !== REFUSAL.BARRED) this.metrics.kvRefused++;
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
    if (!this.authentic(m)) return;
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
    this.emit('notice', { kind: 'message', sender: m.sender, nick: m.nick || this.nickOf(m.sender), text: m.text });
  }

  async handleStateRequest(req) {
    this.touchPeer(req.from);
    if (!this.maySend(req.from, Kind.STATE_RESPONSE)) return;
    this.metrics.stateSyncOut++;
    if (req.session) this.codec.learnSession(normalizeAddr(req.from), req.session);
    // The datagram path has to stay inside one packet, so it ships a bounded
    // slice of the store. A peer that used the stream path gets everything.
    await this.send(req.from, Kind.STATE_RESPONSE, W.encodeStateResponse(this.stateResponse(req.have, DATAGRAM_SYNC_LIMIT)));
  }

  /**
   * Merges a peer snapshot under last-write-wins rather than overwriting, so a
   * local edit made before the sync arrived is not clobbered by a stale value.
   */
  async mergeState(resp) {
    const got = newTally();
    await this.takeState(resp, got);
    this.finishState(got);
  }

  /** Merges one part of an answer, adding to the tally of the whole. */
  async takeState(resp, got) {
    let changed = false;
    let checked = 0;
    got.parts++;
    got.entries += resp.kv.length + resp.typed.length;
    for (const u of [...resp.kv, ...resp.typed]) {
      // Checking signatures takes a while, and the window has to stay alive.
      if (this.members.managed && ++checked % 500 === 0) await new Promise(setImmediate);
      const { applied, refusal } = this.merge(u);
      if (applied) {
        if (!this.newcomer) this.noticeKey(u); // it happened while this node was away
        this.metrics.kvApplied++;
        changed = true;
      } else if (refusal === REFUSAL.UNPROVEN || refusal === REFUSAL.BARRED) {
        got.unproven++;
      } else if (refusal !== null) {
        this.metrics.kvRefused++;
      } else {
        this.metrics.kvRejectedStale++;
      }
    }
    const chat = this.members.managed ? resp.chat.filter((e) => this.provenLine(e)) : resp.chat;
    if (chat.length) {
      this.mergeChat(chat);
      // A snapshot delivers history in bulk rather than line by line, so the
      // tracker has to be told what it holds — otherwise this node keeps
      // asking the author for lines it now has.
      this.chatGaps.seed(chat);
      this.checkChatSeq(chat);
    }
    if (changed) {
      got.changed = true;
      this.publishEntries();
    }
  }

  finishState({ parts, entries, unproven, changed }) {
    if (parts) this.metrics.stateSyncIn++;
    if (unproven) this.logActivity(`state sync: refused ${unproven} ${plural(unproven)} that no member who may write there signed`);
    if (changed) this.logActivity(`state sync merged ${entries} entries`);
  }

  /**
   * Folds synced history into the log.
   *
   * A snapshot repeats history this node may already hold — a joiner that syncs
   * from two peers is handed the same conversation twice — so entries are merged
   * on identity and put back in time order rather than appended wholesale.
   */
  mergeChat(history) {
    if (!this.talk.merge(history)) return;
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

  async handleHello(h) {
    this.peerLists.set(h.from, h.members);
    if (h.caps.includes(W.CAP_SIGNED)) this.codec.understandsSigned(normalizeAddr(h.from));
 if(h.limits)this.peerLimits.set(h.from,h.limits);else this.peerLimits.delete(h.from);
    this.peerCaps.set(h.from, new Set(h.caps));
    if (h.caps.includes(W.CAP_TREE)) this.peerTrees.add(h.from);
    else this.peerTrees.delete(h.from);
    if (h.caps.includes(W.CAP_SEALED)) this.codec.understands(normalizeAddr(h.from));
    if (this.members.managed) await this.greetedWithKey(h);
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
    await this.offerMembers(h);
    // Until it has this node's, what it sends is only as safe as the shared key.
    if (this.codec.learnSession(normalizeAddr(h.from), h.session)) await this.send(h.from, Kind.HELLO, this.helloMessage());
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
    this.codec.learnSession(normalizeAddr(g.from), ''); // its key is gone with it
    if (!this.peers.has(g.from)) return;
    const nick = g.nick || this.nickOf(g.from);
    this.removePeer(g.from);
    this.announceLeave(g.from, nick);
  }

  // ---- members ---------------------------------------------------------

  /**
   * Decides whether an opened frame is acted on. What a member passes on for
   * others (repairs, state, chat history) is taken on that member's word; what
   * they send as their own has to be their own.
   */
  admit(frame, body, claimed = senderOf(body)) {
    const { kind, member } = frame;
    const { members, metrics } = this;
    members.learn(member, frame.public);
    if (kind === Kind.MEMBERS || (kind >= Kind.BOOTSTRAP_REGISTER && kind <= Kind.BOOTSTRAP_ROSTER)) return true; // proves itself, or is from a rendezvous
    if (!members.managed) {
      if (member && kind !== Kind.CHAT && claimed) members.at(claimed, member); // only to show who is where
      return true;
    }
    const impostor = (why) => {
      metrics.memberDrops++;
      metrics.memberImpostors++;
      this.logActivity(`refused a ${W.kindName(kind)} from ${preview(claimed)}: member ${member} ${why}`);
      return false;
    };
    if (!member || !members.belongs(member)) {
      if (kind === Kind.HELLO && body) this.meet(frame, W.decodeHello(body)).catch(() => {});
      metrics.memberDrops++;
      return false;
    }
    // Who sent it is known. What it says about that has to agree.
    if (kind !== Kind.CHAT && claimed && !members.at(claimed, member)) return impostor('claims the address of another');
    const claims = (id) => typeof id !== 'string' || members.claim(id, member);
    if ((kind === Kind.HELLO || kind === Kind.PEER_GOSSIP) && !claims(body && body.id)) {
      return impostor('claims the node id of another');
    }
    if (kind === Kind.KV && !claims(body && body.version && body.version.node)) return impostor('writes as another');
    if ([Kind.KV, Kind.KV_BATCH, Kind.TYPED, Kind.STATE_RESPONSE].includes(kind) && !members.mayWrite(member)) {
      metrics.memberDrops++;
      return false;
    }
    return true;
  }

  /**
   * Whether a chat line is by the member whose node id it bears. It may have come
   * through others.
   */
  authentic(m) {
    if (!this.members.managed) return true;
    const author = chatAuthor(m);
    if (author && this.members.belongs(author) && m.node && this.members.claim(m.node, author)) return true;
    this.metrics.memberDrops++;
    return false;
  }

  // ---- signed values ---------------------------------------------------
  //
  // With administrators, a value has to prove who it is from, whoever passes it
  // on. Without them nothing is checked, but values are signed all the same, so
  // that they can prove themselves once there are. Go's pkg/discovery/node/proof.go.

  /** Applies an update that came from elsewhere, if it proves itself. */
  merge(u) {
    if (this.members.managed && this.store.wants(u)) {
      const signer = this.provenSigner(u);
      if (!signer) {
        this.metrics.kvUnproven++;
        return { applied: false, refusal: REFUSAL.UNPROVEN };
      }
      if (!this.members.mayChange(u.key, signer)) {
        this.metrics.kvBarred++;
        return { applied: false, refusal: REFUSAL.BARRED };
      }
    }
    return this.store.applyWithReason(u);
  }

  /** The member an update is shown to be from, if they may write the key, or ''. */
  proven(u) {
    const signer = this.provenSigner(u);
    return this.members.mayChange(u.key, signer) ? signer : '';
  }

  provenSigner(u) {
    // It says that it has expired, and has not.
    if (u.action === KVAction.DELETE && u.expiresAt > this.now() / 1000 + EXPIRY_SLACK_SEC) return '';
    if (u.type) {
      try {
        if (normalizeTyped(u.type, u.value) !== u.value) return ''; // what is stored is the canonical form
      } catch {
        return '';
      }
    }
    const member = valueSigner(this.config.cluster, u);
    if (!this.members.wrote(writtenAs(u), member)) return '';
    this.members.claim(writtenAs(u), member);
    return member;
  }

  /** proven without the arithmetic, for what this node holds: that was checked when it came, or is from before. */
  likelyProven(u) {
    const signer = namedSigner(u);
    return this.members.wrote(writtenAs(u), signer) && this.members.mayChange(u.key, signer);
  }

  /** Leaves out what every other node would refuse. */
  provable(updates) {
    return this.members.managed ? updates.filter((u) => this.likelyProven(u)) : updates;
  }

  /** The keys that provable leaves out, except because of a write rule. */
  unproven() {
    return this.members.managed
      ? this.store.unlike((u) => this.likelyProven(u) || !this.members.mayChange(u.key, namedSigner(u))) : [];
  }

  /** Whether a line of somebody's history is by its author. */
  provenLine(e) {
    if (!e.node || (e.kind !== ChatKind.MESSAGE && e.kind !== ChatKind.ACTION)) return false;
    return this.members.wrote(e.node, chatAuthor({ ...e, action: e.kind === ChatKind.ACTION }));
  }

  /**
   * Who a stored key is from: { member, nick, proven, barred, writers, readers }, or
   * null when there is no such key. writers says who may change it, if a write rule
   * does, and readers who can read its values, if they are private.
   */
  signature(key) {
    const [u] = this.store.updatesFor([key]);
    if (!u) return null;
    const member = valueSigner(this.config.cluster, u);
    return {
      member, nick: member ? this.members.nickOf(member) : '',
      proven: !!member && this.members.managed && !!this.proven(u),
      barred: !!member && this.members.managed && !this.members.mayChange(key, member),
      readers: this.members.privateFor(key) ? this.members.readersOf(this.members.privateFor(key)) : '',
      writers: this.members.ruleFor(key) ? this.members.writersOf(this.members.ruleFor(key)) : '',
    };
  }

  /**
   * Signs what this node holds and no member is shown to have written, under new
   * versions, so that other nodes take it. That says this node's owner believes
   * the values, and nothing about where they came from.
   */
  async vouch(keys = null) {
    this.requireWriter();
    const mine = (key) => !this.members.managed || this.members.mayChange(key, this.members.self.member);
    keys ??= this.store.unlike((u) => !mine(u.key));
    const good = (u) => (this.members.managed ? this.proven(u) : valueSigner(this.config.cluster, u)) !== '';
    const signed = [];
    let refused = 0;
    let checked = 0;
    for (const key of new Set(keys)) {
      if (++checked % 500 === 0) await new Promise(setImmediate);
      const [u] = this.store.updatesFor([key]);
      if (!u || good(u)) continue;
      if (mine(key) && this.store.vouch(key)) signed.push(key);
      else refused++;
    }
    if (signed.length) {
      this.metrics.kvLocalWrites += signed.length;
      this.logActivity(vouchText({ signed: signed.length, refused }));
      for (const peer of this.peerAddrs()) this.repairs.add(peer, signed);
      this.publishEntries();
      this.publishMembers();
    }
    return { signed: signed.length, refused };
  }

  membersOverview() {
    return { ...this.members.overview(), unproven: this.unproven().length, key: this.keyStatus() };
  }

  /** Answers a greeting from somebody who does not belong, or not yet. */
  async meet({ member, key }, h) {
    if (!h.from) return;
    if (!member) {
      // It does not sign because it does not know that this node reads that.
      if (h.caps.includes(W.CAP_SIGNED)) await this.send(h.from, Kind.HELLO, this.helloMessage());
      return;
    }
    if (!this.members.role(member) && this.codec.replaced(key)) return; // that key was changed to keep somebody out: it is no introduction
    if (!this.members.role(member) && this.members.wait({ member, nick: h.nick, node: h.id, addr: h.from })) {
      this.logActivity(`${preview(h.nick)} (${h.from}) asks to join: member ${member}`);
      this.publishMembers();
      if (this.members.isAdmin) this.emit('notice', { kind: 'join', nick: h.nick, member });
    }
    await this.offerMembers(h);
  }

  /** Sends the list to a peer that has another. */
  async offerMembers(h) {
    const list = this.members.offer(normalizeAddr(h.from), h);
    if (list) await this.send(h.from, Kind.MEMBERS, W.encodeMembers({ from: this.addr, ...list }));
  }

  async handleMembers(m) {
    const { selfRole, hash } = this.members;
    try {
      this.members.merge(m.records);
    } catch (e) {
      this.logActivity(`the member list could not be saved: ${e.message}`);
    }
    let ruled = false;
    try {
      ruled = this.members.mergeRules(m.rules);
    } catch (e) {
      ruled = true;
      this.logActivity(`the write rules could not be saved: ${e.message}`);
    }
    if (ruled) {
      this.rulesChanged();
      this.logActivity('the write rules changed');
    }
    let secret = false;
    try {
      secret = this.members.mergePrivate(m.private);
    } catch (e) {
      secret = true;
      this.logActivity(`who can read private values could not be saved: ${e.message}`);
    }
    if (secret) {
      this.logActivity('who can read private values changed');
      this.publishEntries(); // some can be read now, or no longer
    }
    if (this.members.hash === hash) {
      if (ruled || secret) await this.shareRules();
      return;
    }
    await this.membersChanged(selfRole);
    if (m.from) await this.send(m.from, Kind.HELLO, this.helloMessage()); // it may be nobody's peer yet
  }

  /** The member list and the rules as they are passed on. */
  memberList() {
    return W.encodeMembers({ from: this.addr, records: this.members.sorted(), rules: this.members.sortedRules(), private: this.members.sortedPrivate() });
  }

  /** Has the store go by the write rules as they are now. */
  rulesChanged() {
    this.store.setBar(this.members.inForce.size ? (u) => !this.members.mayChange(u.key, namedSigner(u)) : null);
  }

  async shareRules() {
    await this.broadcast(Kind.MEMBERS, this.memberList());
    await this.helloAllPeers();
    this.publishMembers();
  }

  /**
   * Decides who may change the keys under a prefix; see MemberList.setRule. Values
   * that others wrote there before would stop counting, so this node signs those it
   * holds as its own. Returns the rule and how many those were.
   */
  async setRule(prefix, writers, off = false) {
    const rule = this.members.setRule(prefix, writers, off);
    this.logActivity(off ? `no write rule for ${preview(prefix)} any more`
      : `only ${this.members.writersOf(rule)} may change keys that start with ${preview(prefix)}`);
    this.rulesChanged();
    await this.shareRules();
    const keys = [...this.store.barred].filter((k) => k.startsWith(prefix));
    const adopted = keys.length ? (await this.vouch(keys)).signed : 0;
    return { rule, adopted };
  }

  /** Peers whose version does not know write rules, while there are any. They take and pass on what others refuse. */
  unruled() {
    if (!this.members.inForce.size) return [];
    return this.peerAddrs().filter((a) => this.peerCaps.has(a) && !this.peerCaps.get(a).has(W.CAP_RULES)).sort();
  }

  describeRules() {
    const { rules } = this.members.overview();
    if (!rules.length) this.system('no write rules: every writer may change every key');
    for (const r of rules) this.system(`keys that start with ${preview(r.prefix)}: ${r.who}`);
  }

  async ruleFromChat([prefix, ...who]) {
    const to = parseWriters(who);
    if (!to) {
      this.system('usage: /rule <prefix> <member…|anyone|admins|off>; the prefix * is every key');
      return;
    }
    try {
      const { adopted } = await this.setRule(prefix === '*' ? '' : prefix, to.writers, to.off);
      if (adopted) this.system(`${adopted} value(s) that others wrote there were signed as this node's, so that they still count`);
    } catch (e) {
      this.system(`nothing was changed: ${e.message}`);
      return;
    }
    this.describeRules();
  }

  // ---- private values --------------------------------------------------
  //
  // Go's pkg/discovery/node/private.go.

  /**
   * Decides who can read the values under a prefix (MemberList.setReaders) and
   * rewrites those that are there, so that the decision holds for them too. What
   * somebody read or kept before, nobody can take back. Returns { rule, rewritten,
   * typed, failed, failure }.
   */
  async setReaders(prefix, readers, off = false) {
    const rule = this.members.setReaders(prefix, readers, off);
    this.logActivity(off ? `values under ${preview(prefix)} are not private any more`
      : `only ${this.members.readersOf(rule)} can read values under ${preview(prefix)}`);
    return { rule, ...(await this.privateChanged(prefix)) };
  }

  /** Tells the others of a rule made here and rewrites the values. */
  async privateChanged(prefix) {
    await this.shareRules(); // first: a reader could not read the values without it
    const out = { rewritten: 0, typed: 0, failed: 0, failure: '' };
    const done = [];
    let checked = 0;
    for (const key of this.store.keys().filter((k) => k.startsWith(prefix))) {
      if (++checked % 500 === 0) await new Promise(setImmediate);
      const e = this.store.store.get(key);
      if (!e || e.deleted) continue;
      if (e.type) {
        if (this.members.privateFor(key)) out.typed++;
        continue;
      }
      if (this.members.sealedRight(key, e.value)) continue;
      const { update, refusal } = this.store.reseal(key);
      if (update) done.push(key);
      else if (!out.failed++) out.failure = `${preview(key)}: ${StoreRefusal.explain(refusal)}`;
    }
    out.rewritten = done.length;
    if (done.length) {
      this.metrics.kvLocalWrites += done.length;
      for (const peer of this.peerAddrs()) this.repairs.add(peer, done);
    }
    this.publishEntries();
    this.publishMembers();
    return out;
  }

  /** Takes a removed member out of the readers. */
  async dropReader(member) {
    const { prefixes, error } = this.members.readersWithout(member);
    if (error) this.logActivity(`${member} can still read some private values: ${error}`);
    for (const p of prefixes) {
      const { failed, failure } = await this.privateChanged(p);
      if (failed) this.logActivity(`${failed} value(s) under ${preview(p)} could not be encrypted anew, first ${failure}`);
    }
  }

  /** Peers whose version encrypts nothing, while something is private. */
  unprivate() {
    if (!this.members.privateInForce.size) return [];
    return this.peerAddrs().filter((a) => this.peerCaps.has(a) && !this.peerCaps.get(a).has(W.CAP_PRIVATE)).sort();
  }

  async privateFromChat([prefix, ...who]) {
    if (prefix !== undefined) {
      const to = parseReaders(who);
      if (!to) {
        this.system('usage: /private <prefix> <member…|admins|off>');
        return;
      }
      try {
        this.system(readersText(prefix, to.off, await this.setReaders(prefix, to.readers, to.off)));
      } catch (e) {
        this.system(`nothing was changed: ${e.message}`);
      }
      return;
    }
    const rules = this.members.listPrivate();
    if (!rules.length) this.system('nothing is private: every member can read every value');
    for (const r of rules) this.system(`values under ${preview(r.prefix)}: only ${r.who} can read them`);
  }

  /** Acts on a new list and passes it on. */
  async membersChanged(before) {
    const list = this.memberList();
    for (const addr of this.peerAddrs()) {
      const member = this.members.memberAt(normalizeAddr(addr));
      if (!member || this.members.role(member) !== Role.REMOVED) continue;
      const nick = this.nickOf(addr);
      await this.send(addr, Kind.MEMBERS, W.encodeMembers({ from: this.addr, records: this.members.only(member) }));
      this.removePeer(addr);
      this.announceLeave(addr, nick);
    }
    await this.broadcast(Kind.MEMBERS, list);
    const role = this.members.selfRole;
    if (role !== before) {
      const now = {
        [Role.REMOVED]: 'an administrator removed this node from the cluster',
        [Role.READER]: 'this node is a read-only member of the cluster',
        [Role.WRITER]: 'this node is a member of the cluster',
      }[role];
      if (now) this.system(now);
    }
    this.publishMembers();
    await this.helloAllPeers();
    if (!before || before === Role.REMOVED) this.requestStateFromPeers().catch((e) => this.logActivity(`state sync: ${e.message}`));
  }

  // ---- invitations and the pre-shared key ------------------------------
  //
  // Go's pkg/discovery/node/joining.go.

  /** Lets this node into the cluster of an invitation, before it is started. */
  async useInvitation(v) {
    if (this.locked) throw new LockedError(this.locked);
    if (this.membersError) throw new Error(this.membersError);
    if (this.transport) throw new Error('stop the node first');
    const transport = await this.listen(this.config.port, { onError: () => {} });
    try {
      await this.members.useInvitation(v, { nick: this.nick, node: this.nodeId }, (addr) => transport.dial(addr));
    } finally {
      await transport.close();
    }
    this.useKeys();
    this.codec.alwaysSign = this.members.managed;
    if (!this.config.seeds.length) this.config = { ...this.config, seeds: this.members.joined.seeds };
    // It is in the member list as what it is now, so that has to stay.
    this.persist();
    if (this.persister) await this.persister.flush();
  }

  /** Finds the cluster again without a rendezvous. */
  lookUpContacts() {
    if (this.peerAddrs().length) return;
    for (const c of this.members.contacts) this.addPeer(c);
  }

  /** Makes an invitation for one device. addrs are where it can reach this node, if not at the address it advertises. */
  invite({ role, seconds, addrs } = {}) {
    const at = addrs && addrs.length ? addrs : [this.addr];
    for (const a of at) {
      const { host, port } = splitHostPort(a) || {};
      if (!host || !port || ['0.0.0.0', '::'].includes(host)) throw new Error(`"${a}" is not an address like 192.168.1.5:3137`);
    }
    if (this.transport && !this.transport.streamsAvailable) throw new Error('this node cannot be asked, as it has no TCP port');
    const v = { cluster: this.config.cluster, admin: this.members.self.member, addrs: at };
    invitationCode({ ...v, secret: Buffer.alloc(16), expires: 0 }); // before anything is kept
    const { secret, ...i } = this.members.invite(role || undefined, seconds || undefined);
    const code = invitationCode({ ...v, secret, expires: i.expires });
    this.logActivity(`made invitation ${i.id} for a ${i.role}, good until ${new Date(i.expires * 1000).toLocaleString()}`);
    this.publishMembers();
    return { ...i, code, qr: qrRows(code), addrs: at };
  }

  cancelInvite(id) {
    this.members.cancelInvite(id);
    this.logActivity(`cancelled invitation ${id}`);
    this.publishMembers();
  }

  /** Answers a frame that is sealed for an invitation; false when it is none. */
  async serveInvitation(conn, raw) {
    const before = this.members.selfRole;
    let done;
    try {
      done = this.members.answerInvitation(raw, { seeds: this.sharedSeeds(), peers: [...this.gossipPeers(), this.addr] });
    } catch (e) {
      this.reject(e instanceof DecodeException ? e : new DecodeException(DecodeError.MALFORMED));
      return true;
    }
    if (!done) return false;
    await writeFrameWait(conn, done.answer);
    if (done.joined) {
      const { nick, member, role } = done.joined;
      this.logActivity(`${preview(nick || 'a device')} joined with an invitation: member ${member}, ${role}`);
      await this.membersChanged(before);
    }
    return true;
  }

  /** This node's seeds as another device can use them. */
  sharedSeeds() {
    const own = (splitHostPort(this.addr) || {}).host;
    return this.config.seeds.map(splitHostPort).filter((s) => s && s.port)
      .map(({ host, port }) => joinHostPort(!host || host === 'localhost' || host === '0.0.0.0' || host.startsWith('127.') ? own : host, port));
  }

  /** Has the codec go by the keys as they stand. */
  useKeys() {
    const { current, older, seq } = this.members.keys;
    // Without proof of who sent it, a replaced key says nothing.
    const before = this.members.managed ? older : [];
    if (seq || before.length || current !== this.config.psk) this.codec.setKeys(current, before, this.config.acceptPsks);
    this.keySeq = seq;
  }

  /** Names this node's key for the others, once it was changed. */
  keyState() {
    return this.keySeq ? { seq: this.keySeq, id: this.codec.fingerprint } : null;
  }

  /** Makes a new pre-shared key, which the members get by themselves. Only an administrator's node can. */
  async changeKey() {
    this.members.changeKey();
    this.logActivity('changed the pre-shared key; members get the new one by themselves');
    await this.keyChanged();
    return this.keyStatus();
  }

  /** Goes by a key that was changed. Until it is worked out the old one goes on. */
  keyChanged() {
    this.keyWork = (this.keyWork || Promise.resolve()).catch(() => {}).then(async () => {
      await prepareKey(this.members.keys.current, this.config.cluster);
      this.useKeys();
      this.emit('keys', this.members.keys);
      await this.helloAllPeers();
      await this.registerWithBootstrap();
      this.publishMembers();
    });
    return this.keyWork;
  }

  /** Compares keys with a member that greeted, and asks for a newer one. */
  async greetedWithKey(h) {
    const at = normalizeAddr(h.from);
    // One that does not know them would not know what to do with a key.
    await this.compareKeys(h.from, this.members.memberAt(at), h.key, h.caps.includes(W.CAP_KEYS) ? h.session : '');
    if (h.key && h.key.seq > (this.keySeq || 0)) await this.send(h.from, Kind.HELLO, this.helloMessage());
  }

  /**
   * Looks at which key a peer says it has, and gives it the newer ones. session is the
   * temporary key from the same greeting: a member that was only just heard at an
   * address must not be answered with one from before.
   */
  async compareKeys(addr, member, theirs, session) {
    const at = normalizeAddr(addr);
    const t = theirs || { seq: 0, id: '' };
    const o = this.keyState() || { seq: 0, id: '' };
    const had = this.codec.keyOf(at);
    this.codec.saysKey(at, t.id);
    if (this.keySeq && this.codec.keyOf(at) !== had) this.publishMembers();
    const role = this.members.role(member);
    if ((t.seq === o.seq && t.id === o.id) || t.seq > o.seq || !role || role === Role.REMOVED) return;
    const pkt = this.codec.message(Kind.KEYS, W.encodeKeys({ from: this.addr, records: this.members.ring.changes })).toSession(at, session);
    if (pkt) await this.sendFrame(addr, Kind.KEYS, pkt);
  }

  async handleKeys(k) {
    let changed = true;
    try {
      changed = this.members.mergeKeys(k.records);
    } catch (e) {
      this.logActivity(`the new pre-shared key could not be saved: ${e.message}`);
    }
    if (!changed) return;
    this.logActivity('an administrator changed the pre-shared key; this node has the new one');
    await this.keyChanged();
  }

  /** What a rendezvous that checks members says about itself. */
  async handleRendezvous(src, frame, r) {
    if (!this.members.managed || !frame.member) return;
    const addr = this.config.seeds.includes(r.seed) ? r.seed : src;
    const at = normalizeAddr(addr);
    this.codec.heard(at, frame);
    this.members.at(at, frame.member);
    if (!this.members.role(frame.member) && !this.codec.replaced(frame.key)
      && this.members.wait({ member: frame.member, nick: 'rendezvous', node: '', addr, rendezvous: true })) {
      this.logActivity(`the rendezvous ${addr} asks to join: member ${frame.member}`);
      this.publishMembers();
      if (this.members.isAdmin) this.emit('notice', { kind: 'join', nick: 'rendezvous', member: frame.member });
    }
    const list = this.members.offer(at, { members: r.members, rules: this.members.ruleHash, caps: [] });
    if (list) await this.send(addr, Kind.MEMBERS, W.encodeMembers({ from: this.addr, records: list.records }));
    await this.compareKeys(addr, frame.member, r.key, r.session);
  }

  /** How far a change of the key has come: { id, seq, at, behind: [{ addr, nick, old, rendezvous }], away: [names] }. */
  keyStatus() {
    const { seq, at } = this.members.keys;
    const out = { id: this.codec.fingerprint, seq, at, behind: [], away: [] };
    if (!seq) return out;
    const here = new Set([this.members.self.member]);
    for (const addr of this.peerAddrs()) {
      const a = normalizeAddr(addr);
      here.add(this.members.memberAt(a));
      const has = this.codec.keyOf(a);
      if (!has || has === out.id) continue;
      const caps = this.peerCaps.get(addr);
      out.behind.push({ addr, nick: this.nickOf(addr), old: !!caps && !caps.has(W.CAP_KEYS), rendezvous: false });
    }
    let unnamed = false; // a rendezvous that has not said which member it is
    for (const seed of this.config.seeds) {
      const a = normalizeAddr(seed);
      const who = this.members.memberAt(a);
      here.add(who);
      unnamed ||= !who;
      if (this.codec.keyOf(a) !== out.id) out.behind.push({ addr: seed, nick: '', old: false, rendezvous: true });
    }
    out.behind.sort((a, b) => (a.addr < b.addr ? -1 : 1));
    out.away = this.members.overview().members
      .filter((m) => m.role !== Role.REMOVED && !here.has(m.member) && !(unnamed && m.role === Role.RENDEZVOUS))
      .map((m) => m.nick || m.member);
    return out;
  }

  /** Shuts a member out, and with changeKey changes the key it knows. */
  async removeMember(member, changeKey = false) {
    const r = await this.setMember(member, Role.REMOVED);
    if (changeKey) await this.changeKey();
    return r;
  }

  describeInvites() {
    const { invites } = this.members.overview();
    if (!invites.length) this.system('no invitations');
    for (const i of invites) {
      this.system(`${i.id}  ${i.role}  ${i.used ? `used by ${preview(i.nick || i.member)}`
        : i.expires * 1000 > this.now() ? `open until ${new Date(i.expires * 1000).toLocaleString()}` : 'expired'}`);
    }
  }

  describeKey(k = this.keyStatus()) {
    this.system(k.seq ? `key ${k.id}: change ${k.seq}, made ${new Date(k.at * 1000).toLocaleString()}` : `key ${k.id}: it was never changed here`);
    for (const b of k.behind) this.system(`${b.nick || b.addr}: ${keyBehind(b)}`);
    if (k.away.length) this.system(`not here, and given the key when they return: ${k.away.join(', ')}`);
    if (k.seq && !k.behind.length && !k.away.length) this.system('every member has it');
  }

  /** The chat commands about invitations and the key. */
  async joiningFromChat(cmd, rest) {
    try {
      if (cmd === 'invite') {
        const i = this.invite({ role: rest.toLowerCase() });
        // Not here: other members are given these lines with the chat history.
        this.logActivity(`the code of invitation ${i.id}: ${i.code}`);
        this.system(`invitation ${i.id} lets in one ${i.role}, once, until ${new Date(i.expires * 1000).toLocaleString()}; its code is in the activity feed`);
      } else if (cmd === 'invites') this.describeInvites();
      else if (cmd === 'uninvite') {
        this.cancelInvite(rest);
        this.system(`invitation ${rest} cannot be used any more`);
      } else if (cmd === 'changekey') this.describeKey(await this.changeKey());
      else this.describeKey();
    } catch (e) {
      this.system(`nothing was changed: ${e.message}`);
    }
  }

  /** Gives a member a role. Only an administrator's node can, and other nodes follow within seconds. */
  async setMember(member, role) {
    const { waiting } = this.members.overview();
    const before = this.members.selfRole;
    const r = this.members.decide(member, role);
    this.logActivity(`${preview(r.nick || 'member')} ${r.member} is now: ${r.role}`);
    await this.membersChanged(before);
    if (r.role === Role.REMOVED) await this.dropReader(r.member); // now that it is nobody's peer any more
    const asked = waiting.find((w) => w.member === r.member);
    if (asked) {
      // It is nobody's peer yet, and hears of this now instead of at its next hello.
      await this.send(asked.addr, Kind.MEMBERS, this.memberList());
      await this.send(asked.addr, Kind.HELLO, this.helloMessage());
    }
    return r;
  }

  /**
   * Keeps what the cluster holds from addresses no member was heard at. Requests
   * may go out: the answer says who gave it.
   */
  maySend(addr, kind) {
    if (!this.members.managed) return true;
    switch (kind) {
      case Kind.HELLO:
      case Kind.GOODBYE:
      case Kind.MEMBERS:
      case Kind.STATE_REQUEST:
      case Kind.FINGERPRINT:
      case Kind.BOOTSTRAP_REGISTER:
      case Kind.BOOTSTRAP_DISCOVER:
        return true;
      case Kind.KV:
      case Kind.KV_BATCH:
      case Kind.TYPED:
      case Kind.STATE_RESPONSE:
        if (!this.members.writable) return false; // everybody would refuse it
        break;
      default:
    }
    return this.members.trusted(normalizeAddr(addr));
  }

  /** Members that have no administrators set. They take part, and let in whoever has the pre-shared key. */
  unchecking() {
    if (!this.members.managed) return [];
    return this.peerAddrs().filter((a) => this.peerLists.get(a) === '').sort();
  }

  describeMembers() {
    const o = this.members.overview();
    this.system(`this node is member ${o.self}`);
    if (!o.managed) this.system('no administrator is set, so everybody with the pre-shared key belongs');
    for (const m of o.members) this.system(`${m.member}  ${m.role}  ${preview(m.nick)}`);
    for (const w of o.waiting) this.system(`${w.member}  waiting  ${preview(w.nick)} (${w.addr})`);
  }

  async decideFromChat(cmd, member, given) {
    const role = cmd === 'remove' ? Role.REMOVED : given || Role.WRITER;
    if (!member || (cmd === 'approve' && role === Role.REMOVED) || (cmd === 'remove' && given && given !== 'key')) {
      this.system('usage: /approve <member> [reader], or /remove <member> [key] (key also changes the pre-shared key)');
      return;
    }
    try {
      const r = role === Role.REMOVED ? await this.removeMember(member, given === 'key') : await this.setMember(member, role);
      this.system(`${preview(r.nick)} ${r.member} is now: ${r.role}`);
    } catch (e) {
      this.system(`nothing was changed: ${e.message}`);
    }
  }

  publishMembers() {
    this.emit('members', this.membersOverview());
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
    push = this.provable(push);
    if (push.length) {
      this.metrics.aePushed += push.length;
      this.logActivity(`anti-entropy: pushing ${push.length} ${plural(push.length)} to ${this.peerName(peer)}`);
      this.repairs.add(peer, push.map((u) => u.key));
    }
    if (pull.length) {
      this.metrics.aePulled += pull.length;
      this.logActivity(`anti-entropy: pulling ${pull.length} ${plural(pull.length)} from ${this.peerName(peer)}`);
      await this.send(peer, Kind.PULL_REQUEST, W.encodePullRequest({ from: this.addr, keys: pull }));
    }
  }

  async handlePull(req) {
    this.touchPeer(req.from);
    this.repairs.add(req.from, req.keys);
  }

  // ---- state sync & bootstrap ------------------------------------------

  /**
   * Builds a snapshot for a joining peer, without what its summary shows it
   * has. A limit of 0 means all of it, safe only on a stream.
   */
  stateResponse(have, limit) {
    const updates = this.provable(this.store.updates(have));
    // Direct messages are stripped: handing a joining node someone else's private
    // conversation because it asked for history would be a quiet privacy leak.
    const chat = this.chatLog.filter((e) => e.kind !== ChatKind.DIRECT).slice(-STATE_SYNC_CHAT_LINES);
    const sent = limit > 0 ? updates.slice(0, limit) : updates;
    return { kv: sent.filter((u) => !u.type), typed: sent.filter((u) => u.type), chat };
  }

  /**
   * Serves one inbound stream. A stream carries exactly one request and its
   * answer, one frame or, of a store, several.
   */
  async serveStream(conn) {
    try {
      const raw = await readFrame(conn);
      if (await this.serveInvitation(conn, raw)) return;
      let frame;
      try {
        frame = this.codec.decode(raw);
      } catch (e) {
        this.reject(e);
        return;
      }
      const body = parseBody(frame.body);
      if (frame.kind !== Kind.CHAT) this.codec.heard(senderOf(body), frame);
      this.metrics.received(frame.kind, raw.length);
      if (!this.admit(frame, body)) return;
      if (frame.kind === Kind.STATE_REQUEST) {
        const req = W.decodeStateRequest(body);
        this.touchPeer(req.from);
        this.codec.answerTo(frame, req.session);
        if (!this.maySend(req.from, Kind.STATE_RESPONSE)) return; // a read-only node's copy is nobody's source
        this.metrics.stateSyncOut++;
        await this.serveState(req, async (resp) => {
          const pkt = this.codec.message(Kind.STATE_RESPONSE, W.encodeStateResponse(resp)).reply(frame);
          await writeFrameWait(conn, pkt);
          this.metrics.sent(Kind.STATE_RESPONSE, pkt.length);
        });
      } else if (frame.kind === Kind.CONFIRM) {
        const answer = await confirmFor(this, W.decodeConfirm(body), frame.member);
        const pkt = this.codec.message(Kind.CONFIRMED, W.encodeConfirmed(answer)).reply(frame);
        writeFrame(conn, pkt);
        this.metrics.sent(Kind.CONFIRMED, pkt.length);
      } else if (frame.kind === Kind.FINGERPRINT) {
        const req = W.decodeFingerprint(body);
        this.touchPeer(req.from);
        // A stream has no datagram ceiling, so this is where a request that
        // named buckets gets the keys in them answered.
        const pkt = this.codec.message(Kind.FINGERPRINT_REPLY,
          W.encodeFingerprintReply(this.fingerprintReply(req.buckets, req.digestVersion))).reply(frame);
        writeFrame(conn, pkt);
        this.metrics.sent(Kind.FINGERPRINT_REPLY, pkt.length);
      } else {
        await this.dispatch(frame.kind, body);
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

  /**
   * Answers a state request on a stream. A joiner that reads parts gets parts; to
   * any other the whole store has to go in one frame. The app gets a turn between
   * two parts.
   */
  async serveState(req, reply) {
    if (!req.chunks) {
      await reply(this.stateResponse(req.have, 0));
      return;
    }
    const keys = this.store.keysBeyond(req.have);
    const chat = this.talk.shared(req.chatSince, Math.min(req.chatLines, W.MAX_CHAT_HISTORY));
    let at = 0;
    let said = 0;
    for (;;) {
      const { updates, next } = this.store.updatesFrom(keys, at, W.STATE_CHUNK_ENTRIES, W.STATE_CHUNK_BYTES);
      at = next;
      const sent = this.provable(updates);
      const resp = { kv: sent.filter((u) => !u.type), typed: sent.filter((u) => u.type), chat: [] };
      if (at === keys.length) {
        for (let size = 0; said < chat.length && resp.chat.length < W.STATE_CHUNK_ENTRIES && size < W.STATE_CHUNK_BYTES; said++) {
          size += Buffer.byteLength(chat[said].text) + 300;
          resp.chat.push(chat[said]);
        }
      }
      resp.more = at < keys.length || said < chat.length;
      if (!resp.more || sent.length || resp.chat.length) await reply(resp); // else none of these can be passed on
      if (!resp.more) return;
      await new Promise(setImmediate);
    }
  }

  /** One framed request/response round trip. Resolves false when the stream path is unavailable. */
  async exchangeStream(peer, kind, value) {
    const frame = await this.roundTrip(peer, kind, value);
    if (!frame) return false;
    await this.dispatch(frame.kind, frame.body);
    return true;
  }

  /**
   * Sends a request over a stream and resolves the answer, or null. A peer that
   * may be from before encryption hangs up on an encrypted request, and is then
   * asked again in the form it knows.
   *
   * An answer in several frames is read with next, which is given each of them
   * and says whether there is another. failed is told of whatever went wrong.
   */
  async roundTrip(peer, kind, value, { timeoutMs, next, failed = () => {} } = {}) {
    const addr = normalizeAddr(peer);
    const problem = (e) => {
      this.metrics.streamErrors++;
      failed(e);
    };
    let last = null;
    for (const pkt of this.framesFor(addr, this.codec.message(kind, value))) {
      if (!this.transport) return null;
      let conn;
      try {
        conn = await this.transport.dial(peer);
      } catch (e) {
        failed(e);
        return null;
      }
      const frames = new FrameStream(conn);
      conn.on('error', () => {}); // one that comes after the last frame was read
      try {
        let raw;
        try {
          writeFrame(conn, pkt);
          this.metrics.sent(kind, pkt.length);
          raw = await frames.next(timeoutMs);
          last = null;
        } catch (e) {
          last = e;
          continue;
        }
        for (;;) {
          let frame;
          try {
            frame = this.codec.decode(raw);
          } catch (e) {
            this.reject(e);
            failed(e);
            break;
          }
          this.codec.heard(addr, frame);
          this.metrics.received(frame.kind, raw.length);
          const body = parseBody(frame.body);
          if (!this.admit(frame, body, '')) {
            failed(new Error('the answer is not from a member'));
            return null;
          }
          const answer = { ...frame, body };
          if (!next || !(await next(answer))) return answer;
          try {
            raw = await frames.next(timeoutMs);
          } catch (e) {
            problem(e);
            return answer;
          }
        }
      } finally {
        frames.close();
        try {
          conn.end();
          if (conn.destroy) conn.destroy();
        } catch {
          // already gone
        }
      }
    }
    if (last) problem(last);
    return null;
  }

  /**
   * Pulls a peer's snapshot, preferring the stream path so the response is not
   * capped by the datagram size. A store or chat history larger than a datagram
   * used to sync as nothing at all: the send simply failed. progress is told of
   * every part that arrives.
   */
  async requestStateFrom(peer, progress = () => {}) {
    const request = {
      from: this.addr, have: this.store.tree().summary(), chunks: true, session: this.codec.sessionKey(), ...this.talk.wanted(),
    };
    const got = newTally();
    let broken = null;
    let more = false;
    await this.roundTrip(peer, Kind.STATE_REQUEST, W.encodeStateRequest(request), {
      failed: (e) => { broken = e; },
      next: async (frame) => {
        more = false;
        broken = null;
        if (frame.kind !== Kind.STATE_RESPONSE || !frame.body) {
          await this.dispatch(frame.kind, frame.body);
          return false;
        }
        const resp = W.decodeStateResponse(frame.body);
        await this.takeState(resp, got);
        progress();
        // An empty part that is not the last would let a peer keep this up.
        more = resp.more && resp.kv.length + resp.typed.length + resp.chat.length > 0;
        return more;
      },
    }).catch((e) => { broken = e; });
    this.finishState(got);
    if (got.parts) {
      // What a broken transfer brought is kept, and the next request, to this
      // peer or another, says so.
      if (broken || more) this.logActivity(`state sync from ${this.peerName(peer)} broke off after ${got.entries} entries: ${broken ? broken.message : 'stopped'}`);
      else this.talk.full = true;
      return;
    }
    // Deeper than two levels would not fit a datagram.
    if (broken) await this.send(peer, Kind.STATE_REQUEST, W.encodeStateRequest({ from: this.addr, have: this.store.tree().summary(2), session: this.codec.sessionKey() }));
  }

  /**
   * Pulls the snapshots of a few random peers and merges them. One peer's
   * snapshot carries that peer's gaps; what several hold between them carries
   * far fewer, and merging is safe in any order.
   *
   * They are asked in turn, because each request says what the joiner holds by
   * then: the first peer sends the store and the others only what it lacked. One
   * from which nothing has come for STATE_SYNC_STAGGER_MS holds up the next no
   * longer.
   */
  async requestStateFromPeers() {
    const pulls = [];
    for (const p of shuffled(this.peerAddrs()).slice(0, STATE_SYNC_PEERS)) {
      await new Promise((resolve) => {
        let quiet = setTimeout(resolve, STATE_SYNC_STAGGER_MS);
        const pull = this.requestStateFrom(p, () => {
          clearTimeout(quiet);
          quiet = setTimeout(resolve, STATE_SYNC_STAGGER_MS);
        }).finally(() => {
          clearTimeout(quiet);
          resolve();
        });
        pulls.push(pull);
      });
    }
    await Promise.all(pulls);
  }

  /** Contacts bootstrap, greets everyone learned, and pulls a few peers' stores. */
  async join() {
    await this.registerWithBootstrap();
    await this.discoverFromBootstrap();
    this.lookUpContacts();
    await this.helloAllPeers();
    await this.requestStateFromPeers();
  }

  async registerWithBootstrap() {
    const { managed, hash: members } = this.members;
    for (const seed of this.config.seeds) {
      if (!seed) continue;
      await this.send(seed, Kind.BOOTSTRAP_REGISTER, W.encodeBootstrapRegister({
        from: this.addr, nick: this.nick, ...(managed ? { members, key: this.keyState(), seed } : {}),
      }));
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
    this.rosterRefused = roster.refused;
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
    if (!this.peerAddrs().length) {
      await this.discoverFromBootstrap();
      this.lookUpContacts();
    }
    await this.helloAllPeers();
    this.members.flush();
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
        chat: this.talk.recent().map(W.encodeChatEntry),
        chat_seq: this.chatSeq,
      };
    });
  }

  publishEntries() {
    this.emit('entries', this.store.page().entries);
    this.publishStatus();
  }

  publishPeers() {
    this.publishMembers();
    this.emit('peers', [...this.peers.values()].sort((a, b) => (a.addr < b.addr ? -1 : 1)));
    this.publishStatus();
    this.publishTopology();
  }

  publishChat() {
    this.emit('chat', this.talk.recent());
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

  /** The recent conversation, oldest first; chatPage has the rest. */
  chat() {
    return this.talk.recent();
  }

  chatPage(req) {
    return this.talk.page(req);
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
      keyFingerprint: this.codec.fingerprint,
      pskSet: this.members.keys.current.length > 0,
      key: this.keyStatus(),
      rosterRefused: this.rosterRefused,
      allowUnencrypted: this.codec.allowUnencrypted,
      acceptedKeys: this.codec.acceptedKeys(),
      links: this.codec.linkStates(),
      configuredPort: this.config.port,
      boundPort: this.transport ? this.transport.port : 0,
      streamListener: this.transport ? this.transport.streamsAvailable : false,
      advertiseHost: this.config.advertiseHost,
      localIpv4: localIpv4(),
      advertiseMismatch: this.advertiseMismatch(),
      repairs: this.repairs.stats(),
      repairRate: this.config.repairRate,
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
      chatError: this.chatError || '',
      locked: this.locked || '',
      members: this.membersOverview(),
      unchecking: this.unchecking(),
      unproven: this.unproven(),
      barred: [...this.store.barred].sort(),
      unruled: this.unruled(),
      exposed: this.members.privateInForce.size ? this.store.exposed() : [],
      unprivate: this.unprivate(),
      plainFiles: this.persister && this.persister.vault.seals ? plainLeftovers(this.dataFile) : [],
      persistence: this.persister ? { ...this.persister.health } : { enabled: false },
    };
  }
}

/** What choosing readers did, in a sentence or two. */
function readersText(prefix, off, r) {
  let s = off ? `"${prefix}" is not private any more: ${r.rewritten} value(s) decrypted` : `"${prefix}" is private: ${r.rewritten} value(s) encrypted`;
  if (r.typed) s += `; ${r.typed} counter(s), sets or maps there stay readable for everybody`;
  if (r.failed) s += `; ${r.failed} value(s) stay as they were, first ${r.failure}`;
  return s;
}

/** How far another node's clock may be ahead when it says that a value has expired. */
const EXPIRY_SLACK_SEC = 60;

/**
 * The node id a value's signer has to own. The version of a counter or a set is
 * that of its latest operation, which need not be the signer's.
 */
const writtenAs = (u) => (u.type ? '' : u.version.node);

/** Why a node that is here does not have the new key. */
function keyBehind({ old, rendezvous }) {
  if (rendezvous) return 'it has not said that it has this key. It only gets it if it checks members and was approved';
  if (old) return 'its version cannot take a new key, so it is talked to with the old one. Upgrade it';
  return 'it does not have this key yet';
}

const vouchText = (r) => `signed ${r.signed} key(s) as this node's`
  + (r.refused ? `; ${r.refused} refused, by a write rule or because the version counter is exhausted` : '');

/** A copy in random order. */
/** What the parts of one state answer came to. */
const newTally = () => ({ parts: 0, entries: 0, unproven: 0, changed: false });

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

/** A message body, or undefined when it is not JSON. */
function parseBody(buf) {
  try {
    return JSON.parse(buf.toString('utf8'));
  } catch {
    return undefined;
  }
}

/** The address a body says it comes from, which is the one the cluster knows the peer by. */
function senderOf(body) {
  const addr = body && (body.from || body.sender);
  return typeof addr === 'string' && addr ? normalizeAddr(addr) : '';
}

module.exports = {
  NodeEngine,
  DEFAULTS,
  split2,
  preview,
  ACTIVITY_RING,
  DATAGRAM_SYNC_LIMIT,
  STRANGER_QUIET_WINDOW_MS,
};
