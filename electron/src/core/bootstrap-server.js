'use strict';

const { EventEmitter } = require('node:events');

const W = require('../proto/wire');
const { Kind } = W;
const { Codec, prepareKey } = require('../proto/codec');
const { UdpTransport } = require('../net/udp');
const { joinHostPort, normalizeAddr } = require('../net/addr');
const { writeFrame, readFrame } = require('../net/framing');
const { Kind: FileKind, LockedError } = require('./vault');
const { Persister } = require('./persistence');
const { MemberList } = require('./members');
const { Role } = require('../proto/identity');


/**
 * The rendezvous service: it knows the set of node addresses, with administrators
 * also who belongs, and nothing else — no KV data, no chat. Running it here makes this machine the meeting point a
 * LAN cluster forms around.
 *
 * A port of the Go bootstrap server and model, including their two rules that
 * are easy to get wrong: a DISCOVER is itself proof of life (so a joiner whose
 * REGISTER was lost still ends up known), and a datagram answer goes to the
 * address the node *advertises*, not the ephemeral port its packet came from.
 */
class BootstrapServer extends EventEmitter {
  constructor(config, dataFile, opts = {}) {
    super();
    this.config = {
      port: 9999,
      nodeTimeoutMs: 30_000,
      psk: '',
      cluster: 'rezoagwe',
      /** Member ids whose decisions count. With membersOnly set, only members they approved get the list of nodes. */
      admins: [],
      membersOnly: false,
      /** Keys that psk replaced, for a rendezvous that is not told about changes itself. */
      older: [],
      ...config,
    };
    this.dataFile = dataFile || null;
    this.vault = opts.vault;
    this.listen = opts.listen || ((port, o) => UdpTransport.listen(port, o));
    this.now = opts.now || Date.now;

    this.nodes = new Map();
    this.codec = this.newCodec();
    this.transport = null;
    this.timers = [];
    this.startedAtMs = 0;
    this.persister = this.dataFile ? new Persister(this.dataFile, { vault: opts.vault, kind: FileKind.ROSTER }) : null;
    this.load();
  }

  newCodec() {
    const { psk, cluster, acceptPsks: accept, allowUnencrypted, admins, membersOnly, older } = this.config;
    /** Who belongs. It checks nobody without administrators, and then needs no identity. */
    this.members = null;
    this.membersError = '';
    if (membersOnly && !admins.length) this.membersError = 'The rendezvous is only for members, and no administrator is set';
    else if (membersOnly && !this.locked) {
      try {
        if (allowUnencrypted) throw new Error('a rendezvous only for members cannot allow nodes that do not encrypt yet');
        this.members = new MemberList({ cluster, admins, psk, nick: 'rendezvous', vault: this.vault, now: this.now,
          path: this.dataFile ? `${this.dataFile}.members` : '' });
      } catch (e) {
        if (e instanceof LockedError) this.locked = e.message;
        else this.membersError = e.message;
      }
    }
    const codec = new Codec(psk, cluster, {
      accept, allowUnencrypted, now: this.now, ...(this.members ? { identity: this.members.self, alwaysSign: true } : {}),
    });
    const keys = this.members ? this.members.keys : { current: psk, older };
    if (keys.older.length || keys.current !== psk) codec.setKeys(keys.current, keys.older, accept);
    return codec;
  }

  /** Goes by a key that was changed, when it does not check members and so is not handed it. */
  async adoptKeys({ current, older }) {
    this.config = { ...this.config, psk: current, older };
    if (this.members) return;
    await prepareKey(current, this.config.cluster);
    this.codec.setKeys(current, older, this.config.acceptPsks);
  }

  get isRunning() {
    return this.transport !== null;
  }

  async start() {
    if (this.transport) return;
    if (this.locked) throw new LockedError(this.locked);
    this.codec = this.newCodec();
    if (this.locked) throw new LockedError(this.locked);
    if (this.membersError) throw new Error(this.membersError);
    const transport = await this.listen(this.config.port, {
      onError: (what, e) => this.emit('warning', `${what}: ${e.message}`),
    });
    this.transport = transport;
    this.startedAtMs = this.now();
    transport.on('packet', (pkt) => this.handlePacket(pkt));
    transport.on('stream', (conn) => {
      this.serveStream(conn).catch(() => {});
    });
    // An 'error' event nobody listens for is thrown, and this process is the
    // whole app: one failed accept took the window and the node down with it.
    transport.on('error', ({ what, error }) => this.emit('warning', `${what}: ${error.message}`));
    const interval = Math.max(1000, Math.floor(this.config.nodeTimeoutMs / 2));
    const t = setInterval(() => this.removeStale(), interval);
    if (t.unref) t.unref();
    this.timers.push(t);
    this.publish();
  }

  async stop() {
    const transport = this.transport;
    if (!transport) return;
    for (const t of this.timers) clearInterval(t);
    this.timers = [];
    this.transport = null;
    await transport.close();
    if (this.persister) await this.persister.flush();
    this.publish();
  }

  /** Records (or refreshes) a node, reporting whether this was a new arrival. */
  register(addr, nick) {
    if (!addr) return false;
    const previous = this.nodes.get(addr);
    const isNew = !previous;
    const entry = {
      addr,
      nick: nick || (previous ? previous.nick : ''),
      lastSeen: Math.floor(this.now() / 1000),
    };
    this.nodes.set(addr, entry);
    // Only a new arrival or a rename is worth a disk write; a heartbeat is not.
    if (isNew || (previous && previous.nick !== entry.nick)) this.save();
    this.publish();
    return isNew;
  }

  removeStale() {
    const cutoff = Math.floor(this.now() / 1000) - Math.floor(this.config.nodeTimeoutMs / 1000);
    const removed = [];
    for (const [addr, entry] of [...this.nodes]) {
      if (entry.lastSeen < cutoff) {
        this.nodes.delete(addr);
        removed.push(entry);
      }
    }
    if (removed.length) {
      this.save();
      this.publish();
    }
    return removed;
  }

  /**
   * The roster as sent on the wire, minus the requester: a node has no use for
   * its own address.
   *
   * seenAt is the address this service observed the request arriving from. It
   * is the one fact about a joiner that only a rendezvous service holds, so
   * reporting it is not optional decoration: a node bound to a wildcard cannot
   * tell which of its addresses its packets leave by, and without this its only
   * clue that it advertises something unreachable is a loopback guess.
   */
  rosterFor(exclude, seenAt = '') {
    return {
      peers: [...this.nodes.values()]
        .filter((n) => n.addr !== exclude)
        .sort((a, b) => (a.addr < b.addr ? -1 : a.addr > b.addr ? 1 : 0))
        .map((n) => ({ addr: n.addr, nick: n.nick, lastSeen: n.lastSeen })),
      seenAt,
    };
  }

  roster() {
    return [...this.nodes.values()].sort((a, b) => (a.addr < b.addr ? -1 : a.addr > b.addr ? 1 : 0));
  }

  handlePacket(packet) {
    let frame;
    try {
      frame = this.codec.decode(packet.data);
    } catch {
      // Unauthenticated traffic on an open port is background noise, not a
      // protocol event worth reporting.
      return;
    }
    let body;
    try {
      body = JSON.parse(frame.body.toString('utf8'));
    } catch {
      return;
    }
    this.handle(frame, body, packet.from, (reply) => {
      const transport = this.transport;
      if (transport) transport.send(this.replyAddr(packet.from, frame.kind, body), reply).catch(() => {});
    });
  }

  async serveStream(conn) {
    try {
      const raw = await readFrame(conn);
      const frame = this.codec.decode(raw);
      const body = JSON.parse(frame.body.toString('utf8'));
      // A stream is dialled from an ephemeral source port, so only the host of
      // this address means anything — which is why the rule that consumes it
      // compares hosts.
      const from = conn.remoteAddress ? joinHostPort(conn.remoteAddress, conn.remotePort) : '';
      this.handle(frame, body, from, (reply) => writeFrame(conn, reply));
    } catch {
      // a malformed or unauthenticated stream is dropped in silence
    } finally {
      // Wait for the flush: a fixed grace period is a throughput assumption,
      // and a roster that outgrows it arrives truncated.
      await new Promise((resolve) => {
        conn.once('error', resolve);
        conn.end(() => resolve());
      });
      if (conn.destroy) conn.destroy();
    }
  }

  handle(frame, body, from, reply) {
    const { kind } = frame;
    try {
      if (kind === Kind.BOOTSTRAP_REGISTER) {
        const reg = W.decodeBootstrapRegister(body);
        if (reg.from && this.members) this.introduce(frame, reg, reply);
        if (reg.from && !this.refuses(frame, reg.from)) this.register(reg.from, reg.nick);
      } else if (kind === Kind.BOOTSTRAP_DISCOVER) {
        const req = W.decodeBootstrapDiscover(body);
        // Asking for the roster is itself proof of life, so a joiner whose
        // REGISTER was lost still ends up known.
        const refused = this.refuses(frame, req.from);
        if (req.from && !refused) this.register(req.from, '');
        const roster = this.rosterFor(req.from, from);
        if (refused) Object.assign(roster, { refused, peers: this.administrators(roster.peers, refused, frame) });
        reply(this.codec.message(Kind.BOOTSTRAP_ROSTER, W.encodeBootstrapRoster(roster)).reply(frame));
      } else if (kind === Kind.MEMBERS && this.members) {
        this.takeMembers(W.decodeMembers(body).records);
      } else if (kind === Kind.KEYS && this.members && this.members.belongs(frame.member)) {
        this.takeKeys(W.decodeKeys(body).records);
      }
    } catch {
      // malformed body: drop it
    }
  }

  /** Why somebody does not get the list of nodes, or ''. */
  refuses({ member }, claimed) {
    if (!this.members) return '';
    if (!member) return 'unsigned';
    if (this.members.role(member) === Role.REMOVED) return 'removed';
    if (!this.members.belongs(member)) return 'waiting';
    return claimed && !this.members.at(normalizeAddr(claimed), member) ? 'waiting' : ''; // another member is at that address
  }

  /**
   * The nodes somebody who waits may know about, so that they can ask to be let in. A
   * key that was changed is no introduction any more.
   */
  administrators(peers, why, { key }) {
    if (why !== 'waiting' || this.codec.replaced(key)) return [];
    return peers.filter((p) => this.members.role(this.members.memberAt(normalizeAddr(p.addr))) === Role.ADMIN);
  }

  keyState() {
    const { seq } = this.members.keys;
    return seq ? { seq, id: this.codec.fingerprint } : null;
  }

  /**
   * Tells a node what this rendezvous does not know yet, when the node goes by another
   * list or key. Once the key was changed it answers every time: that is how the nodes
   * know that this rendezvous has it.
   */
  introduce(frame, reg, reply) {
    if (!frame.member) return;
    const key = this.keyState();
    if (this.members.selfRole === Role.RENDEZVOUS && reg.members === this.members.hash && !key && !(reg.key && reg.key.seq)) return;
    reply(this.codec.message(Kind.RENDEZVOUS, W.encodeRendezvous({
      seed: reg.seed, members: this.members.hash, key, session: this.codec.sessionKey(),
    })).reply(frame));
  }

  takeMembers(records) {
    let changed = true;
    try {
      changed = this.members.merge(records);
    } catch (e) {
      this.emit('warning', `the member list of the rendezvous could not be saved: ${e.message}`);
    }
    if (!changed) return;
    // Whoever was removed must not be handed out until they time out.
    for (const addr of [...this.nodes.keys()]) {
      if (this.members.role(this.members.memberAt(normalizeAddr(addr))) === Role.REMOVED) this.nodes.delete(addr);
    }
    this.save();
    this.publish();
  }

  takeKeys(records) {
    let changed = true;
    try {
      changed = this.members.mergeKeys(records);
    } catch (e) {
      this.emit('warning', `the new pre-shared key could not be saved: ${e.message}`);
    }
    if (!changed) return;
    this.keyWork = (this.keyWork || Promise.resolve()).then(async () => {
      const { current, older } = this.members.keys;
      await prepareKey(current, this.config.cluster);
      this.codec.setKeys(current, older, this.config.acceptPsks);
      this.publish();
    });
  }

  /**
   * Where a datagram answer goes. The address a node advertises wins: a node
   * bound to a wildcard address is reachable there, while the source port of its
   * datagram may be ephemeral.
   */
  replyAddr(from, kind, body) {
    if (kind === Kind.BOOTSTRAP_DISCOVER) {
      const advertised = W.decodeBootstrapDiscover(body).from;
      if (advertised) return advertised;
    }
    return from;
  }

  load() {
    if (!this.persister) return;
    let saved;
    try {
      saved = this.persister.load();
    } catch (e) {
      if (e instanceof LockedError) this.locked = `${this.dataFile}: ${e.message}`;
      return; // a corrupt roster is not worth failing to start over
    }
    if (!saved || !Array.isArray(saved.nodes)) return;
    // Every restored node's last-seen time is reset: the service was down, so
    // nobody could have checked in, and expiring the whole roster the instant it
    // loads would make persistence pointless. A node genuinely gone is dropped
    // after one timeout anyway.
    const now = Math.floor(this.now() / 1000);
    for (const n of saved.nodes) {
      if (n && n.addr) this.nodes.set(n.addr, { addr: n.addr, nick: n.nick || '', lastSeen: now });
    }
    if (this.persister.rewrite) this.save();
    this.publish();
  }

  save() {
    if (!this.persister) return;
    this.persistGen = (this.persistGen || 0) + 1;
    this.persister.save(this.persistGen, { nodes: this.roster() });
  }

  status() {
    return {
      running: this.isRunning,
      port: this.config.port,
      boundPort: this.transport ? this.transport.port : 0,
      nodes: this.nodes.size,
      cluster: this.config.cluster,
      member: this.members ? this.members.self.member : '',
      role: this.members ? this.members.selfRole : '',
      uptimeSec: this.startedAtMs === 0 ? 0 : Math.floor((this.now() - this.startedAtMs) / 1000),
    };
  }

  publish() {
    this.emit('roster', this.roster());
    this.emit('status', this.status());
  }
}

module.exports = { BootstrapServer };
