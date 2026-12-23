package com.nexusriot.rezoagwe.core

import com.nexusriot.rezoagwe.net.MAX_DATAGRAM_PAYLOAD
import com.nexusriot.rezoagwe.net.Packet
import com.nexusriot.rezoagwe.net.PacketTooLargeException
import com.nexusriot.rezoagwe.net.UdpTransport
import com.nexusriot.rezoagwe.net.readFrame
import com.nexusriot.rezoagwe.net.writeFrame
import com.nexusriot.rezoagwe.proto.BootstrapDiscover
import com.nexusriot.rezoagwe.proto.BootstrapRegister
import com.nexusriot.rezoagwe.proto.BootstrapRoster
import com.nexusriot.rezoagwe.proto.ChatBacklog
import com.nexusriot.rezoagwe.proto.ChatEntry
import com.nexusriot.rezoagwe.proto.ChatKind
import com.nexusriot.rezoagwe.proto.ChatMessage
import com.nexusriot.rezoagwe.proto.ChatPull
import com.nexusriot.rezoagwe.proto.Codec
import com.nexusriot.rezoagwe.proto.DecodeError
import com.nexusriot.rezoagwe.proto.DecodeException
import com.nexusriot.rezoagwe.proto.Digest
import com.nexusriot.rezoagwe.proto.Fingerprint
import com.nexusriot.rezoagwe.proto.FINGERPRINT_BUCKETS
import com.nexusriot.rezoagwe.proto.FingerprintReply
import com.nexusriot.rezoagwe.proto.Goodbye
import com.nexusriot.rezoagwe.proto.Hello
import com.nexusriot.rezoagwe.proto.KVAction
import com.nexusriot.rezoagwe.proto.KVBatch
import com.nexusriot.rezoagwe.proto.KVUpdate
import com.nexusriot.rezoagwe.proto.Kind
import com.nexusriot.rezoagwe.proto.MAX_CHAT_PULL
import com.nexusriot.rezoagwe.proto.PeerGossip
import com.nexusriot.rezoagwe.proto.PullRequest
import com.nexusriot.rezoagwe.proto.StateRequest
import com.nexusriot.rezoagwe.proto.StateResponse
import com.nexusriot.rezoagwe.proto.CAP_TREE
import com.nexusriot.rezoagwe.proto.TreeDigest
import com.nexusriot.rezoagwe.proto.Typed
import com.nexusriot.rezoagwe.proto.Version
import com.nexusriot.rezoagwe.proto.WireJson
import java.io.File
import java.net.Inet4Address
import java.net.InetAddress
import java.net.NetworkInterface
import java.net.Socket
import java.util.UUID
import kotlin.concurrent.thread
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.Job
import kotlinx.coroutines.delay
import kotlinx.coroutines.flow.MutableStateFlow
import kotlinx.coroutines.flow.StateFlow
import kotlinx.coroutines.flow.asStateFlow
import kotlinx.coroutines.isActive
import kotlinx.coroutines.launch
import kotlinx.serialization.Serializable
import kotlinx.serialization.encodeToString
import kotlinx.serialization.decodeFromString

private const val CHAT_RING = 500

/** How long a change waits for others to share its state-file write; Go's 250 ms flush. */
internal const val PERSIST_DEBOUNCE_MS = 250L
private const val ACTIVITY_RING = 300
/** How many peers a joining node pulls state from. Go's stateSyncPeers. */
private const val STATE_SYNC_PEERS = 3

/** One answer in a tree exchange carries at most this many nodes, and lists at most this many entries beyond its first leaf. */
private const val TREE_MAX_NODES = 512
private const val TREE_MAX_ENTRIES = 1024

/** A failed save is retried after this long, doubling up to the limit. */
private const val PERSIST_RETRY_FIRST_MS = 1_000L
private const val PERSIST_RETRY_LIMIT_MS = 60_000L

private const val STATE_SYNC_CHAT_LINES = 200

/** Entries in a state response that has to fit one datagram. The stream path has no such limit. */
private const val DATAGRAM_SYNC_LIMIT = 200

/** Soft byte budget and entry cap for one anti-entropy batch. */
/**
 * How many diverging keys a consistency report names per peer.
 *
 * A report is something a person reads: two replicas that share nothing would
 * otherwise print the whole keyspace, and the first fifty names say as much as
 * the first fifty thousand. Must match Go's MaxReportedDifferences.
 */
const val MAX_REPORTED_DIFFERENCES = 50

/** A version as the gateway's ETags render it, so a name in a report can be pasted into an If-Match. */
private fun formatVersion(v: Version): String = "${v.counter}.${v.node}"

private const val BATCH_BYTES = 48 * 1024
private const val BATCH_ENTRIES = 64

data class NodeConfig(
    val advertiseHost: String = "",
    val port: Int = 3137,
    val nick: String = "anon",
    val seeds: List<String> = emptyList(),
    val psk: String = "",
    val cluster: String = Codec.DEFAULT_CLUSTER,
    val gossipIntervalMs: Long = 10_000,
    val heartbeatIntervalMs: Long = 5_000,
    val evictThresholdMs: Long = 15_000,
    val sweepIntervalMs: Long = 5_000,
    val tombstoneTtlSec: Long = 0,
    /**
     * How many keys one anti-entropy digest advertises, and how much repair
     * traffic a single round may trigger.
     *
     * digestBatch must not exceed either budget: the sender's cursor advances by
     * the whole digest, so a range that identified more repairs than one round
     * can carry has its tail stranded until the cursor wraps the entire keyspace.
     * [effectiveDigestBatch] clamps it rather than letting that happen quietly.
     */
    val digestBatch: Int = 128,
    val maxPush: Int = 128,
    val maxPull: Int = 128,
    val limits: Limits = Limits(),
    val durability: String = "snapshot",
) {
    /** The digest width the engine actually uses: never wider than one round can repair. */
    val effectiveDigestBatch: Int get() = minOf(digestBatch, maxPush, maxPull)
}

data class Peer(
    val addr: String,
    val nick: String = "",
    val lastSeenMs: Long = 0,
    val firstSeenMs: Long = 0,
)

data class NodeStatus(
    val addr: String = "",
    val nick: String = "",
    val nodeId: String = "",
    val cluster: String = "",
    val peers: Int = 0,
    val keys: Int = 0,
    val tombstones: Int = 0,
    val uptimeSec: Long = 0,
    val running: Boolean = false,
) {
    val connected: Boolean get() = peers > 0
}

data class ImportOutcome(
    val applied: Int,
    val total: Int,
    val cluster: String,
    /** Entries this node would not store at all, and why the first was refused. */
    val refused: Int = 0,
    val refusal: String = "",
) {
    /**
     * What the Settings screen says once an import ran. It used to say nothing
     * — and leave the previous failure on screen beside it — so a merge from
     * another cluster, which can outrank every replica here, went unremarked.
     */
    fun message(currentCluster: String): String {
        val base = "Imported $applied of $total entr${if (total == 1) "y" else "ies"} (merge by version)" +
            if (refused > 0) ", refused $refused ($refusal)" else ""
        return if (cluster.isNotEmpty() && cluster != currentCluster) "$base, from cluster $cluster, not $currentCluster" else base
    }
}

@Serializable
data class ExportFile(
    val node: String = "",
    val cluster: String = "",
    val exported_at: Long = 0,
    val entries: List<KVUpdate> = emptyList(),
)

/** What new storage limits would mean for what this node and its peers hold. */
data class LimitsPreview(
    val limits: Limits,
    val exceeding: KvStore.Exceeding,
    /** Peers advertising other limits, by name. */
    val differing: List<Pair<String, Limits>>,
    val unknown: List<String>,
) {
    /** What to tell someone before the limits take effect, or "" when there is nothing they need to weigh. */
    fun describe(): String {
        fun limit(n: Int, unit: String = "") = if (n > 0) "$n$unit" else "no limit"
        val lines = ArrayList<String>()
        val over = exceeding.oversized
        if (over.isNotEmpty()) {
            val names = over.take(5).joinToString(", ") { (k, n) -> "${NodeEngine.preview(k)} ($n bytes)" }
            lines += "${over.size} stored value(s) are larger than ${limit(limits.maxValueBytes, " bytes")}: $names" +
                (if (over.size > 5) ", …" else "") +
                ". They stay, but updates to them will be refused unless they fit."
        }
        if (limits.maxKeys > 0 && exceeding.liveKeys >= limits.maxKeys) {
            lines += "This node holds ${exceeding.liveKeys} keys, so a limit of ${limits.maxKeys} refuses every " +
                "new key. Nothing is deleted."
        }
        if (differing.isNotEmpty()) {
            lines += "Peers with other limits: " + differing.joinToString(", ") { (name, l) ->
                "$name (value ${limit(l.maxValueBytes, " bytes")}, keys ${limit(l.maxKeys)})"
            } + ". What one node refuses and another holds never converges."
        }
        if (unknown.isNotEmpty() && limits != Limits()) lines += "Limits not known for: ${unknown.joinToString(", ")}."
        return lines.joinToString("\n\n")
    }
}

/**
 * A rezoagwe peer: membership, replication, chat and anti-entropy.
 *
 * This is a port of the Go `node.Node`, and the two have to stay in step — every
 * rule here (last-write-wins merge, digest ranges, deterministic expiry) is part
 * of the protocol, not an implementation detail.
 */
class NodeEngine(
    config: NodeConfig,
    private val dataFile: File?,
    private val scope: CoroutineScope,
) {
    var config: NodeConfig = config
        private set

    private val persister = dataFile?.let { Persister(it, config.durability) }
    private val persistDirty = java.util.concurrent.atomic.AtomicBoolean(false)
    private val flushLock = Any()
    private val retryScheduled = java.util.concurrent.atomic.AtomicBoolean(false)
    private var retryMs = PERSIST_RETRY_FIRST_MS
    private val repairSlots = java.util.concurrent.Semaphore(2)
    /** Peers that said they understand [Kind.TREE]. */
    private val peerTrees = java.util.concurrent.ConcurrentHashMap.newKeySet<String>()
    private val peerLimits = java.util.concurrent.ConcurrentHashMap<String, com.nexusriot.rezoagwe.proto.StoreLimits>()
    val nodeId: String
    val store: KvStore
    val metrics = Metrics()

    private val codec = Codec(config.psk, config.cluster)
    private var transport: UdpTransport? = null
    private val jobs = mutableListOf<Job>()
    @Volatile private var joinJob: Job? = null
    private val lock = Any()

    private val peers = LinkedHashMap<String, Peer>()
    private val idToAddr = HashMap<String, String>()
    /** node id -> what has claimed it, for spotting two nodes sharing one identity. */
    private val idBindings = HashMap<String, IdBinding>()
    /** Peer addresses seen announcing this node's own id. */
    private val impostorAddrs = LinkedHashSet<String>()
    /**
     * Source addresses that have answered with a roster: the rendezvous service.
     *
     * It is a configured counterparty that by design never becomes a peer, so
     * keying "sent packets without being a peer" on the peer table alone made
     * every correctly configured node report its own seed as an anomaly —
     * permanently, and in the words of a NAT misconfiguration. Recording the
     * address the roster actually came from rather than matching the seed string
     * also covers a seed written as a hostname, whose packets arrive from a
     * resolved IP that never equals what was typed.
     */
    private val rendezvousAddrs = LinkedHashSet<String>()
    // What each peer last told us its own peer list was. This is the only source
    // of links between two nodes that are not us, and so the only way the app can
    // draw the cluster rather than just our corner of it.
    private val gossipViews = LinkedHashMap<String, GossipView>()
    private val chatLog = mutableListOf<ChatEntry>()
    /** This node's own broadcast counter; [chatGaps] follows everyone else's. */
    private var chatSeq = 0L
    private val chatGaps = ChatTracker()
    private val activityLog = mutableListOf<String>()
    private var persistGen = 0L

    // One cursor per peer. A shared cursor divided the keyspace among whichever
    // peers the random target happened to pick, so covering the whole store
    // against any single peer took as many wraps as there were peers.
    private val aeCursors = HashMap<String, String>()
    // When a packet carrying each address as its sender last arrived. lastSeenMs
    // cannot answer that: adopting a peer from gossip stamps it too.
    private val heardAtMs = HashMap<String, Long>()
    private var startedAtMs = 0L
    private var nick: String = config.nick

    private val _entries = MutableStateFlow<List<Entry>>(emptyList())
    val entries: StateFlow<List<Entry>> = _entries.asStateFlow()

    private val _peerList = MutableStateFlow<List<Peer>>(emptyList())
    val peerList: StateFlow<List<Peer>> = _peerList.asStateFlow()

    private val _chat = MutableStateFlow<List<ChatEntry>>(emptyList())
    val chat: StateFlow<List<ChatEntry>> = _chat.asStateFlow()

    private val _activity = MutableStateFlow<List<String>>(emptyList())
    val activity: StateFlow<List<String>> = _activity.asStateFlow()

    private val _status = MutableStateFlow(NodeStatus())
    val status: StateFlow<NodeStatus> = _status.asStateFlow()

    private val _metricsFlow = MutableStateFlow(MetricsSnapshot())
    val metricsFlow: StateFlow<MetricsSnapshot> = _metricsFlow.asStateFlow()

    private val _topology = MutableStateFlow(Topology())
    val topology: StateFlow<Topology> = _topology.asStateFlow()

    val addr: String get() = joinHostPort(config.advertiseHost.ifEmpty { autoHost.current() }, config.port)

    /** The detected LAN address, kept through an outage; see [StickyHost]. */
    private val autoHost = StickyHost { localIpv4() }

    /**
     * The source address a rendezvous service last observed this node arriving
     * from, or "" while none has answered. Only a rendezvous can supply it, and
     * only [advertiseMismatch] reads it.
     *
     * Recorded, never adopted. The advertised address is this node's identity in
     * its own peer table and is read from every loop, so rewriting it under a
     * running node would leave `isSelf` answering about an address the node had
     * stopped using — which is how a node ends up adopting itself as a peer.
     */
    @Volatile
    private var seenAt: String = ""

    /**
     * The observed address when it names a different host from the one this node
     * advertises, and "" when they agree or when nothing has been observed.
     *
     * Hosts only. A datagram arrives from the node's own bound socket so its
     * port is right, but a stream is dialled with an ephemeral source port and
     * its port means nothing — warning about a port the node never claimed
     * would be worse than saying nothing at all.
     */
    fun advertiseMismatch(): String {
        val observed = seenAt
        if (observed.isEmpty()) return ""
        val observedHost = hostOf(observed)
        if (observedHost.isEmpty()) return ""
        if (sameHost(hostOf(addr), observedHost)) return ""
        return observed
    }

    init {
        val saved = persister?.load()
        // Identity is persisted, not derived from the address: a phone changes
        // networks constantly, and its writes have to keep sorting consistently.
        nodeId = saved?.nodeId?.takeIf { it.isNotEmpty() } ?: UUID.randomUUID().toString()
        store = KvStore(nodeId)
        store.setLimits(config.limits)
        if (saved != null) {
            store.loadState(saved.clock, saved.entries)
            chatLog.addAll(saved.chat)
            chatSeq = saved.chatSeq
            // The log on disk knows how far each author had got. Without this
            // the tracker starts blank and anything said while this node was
            // down is lost in silence.
            chatGaps.seed(saved.chat)
        }
        store.setOnChange(::persist)
        // A new identity is written at once rather than debounced: until it is
        // on disk, a crash would mint yet another one.
        if (saved == null || saved.nodeId != nodeId) {
            persistDirty.set(true)
            flushPersistence()
        }
        publishAll()
    }

    fun start() {
        synchronized(lock) {
            if (transport != null) return
            startedAtMs = System.currentTimeMillis()
            transport = UdpTransport(
                bindPort = config.port,
                onPacket = ::handlePacket,
                onStream = ::serveStream,
                onError = { what, e -> logActivity("$what: ${e.message}") },
            )
        }
        jobs += scope.launch { gossipLoop() }
        jobs += scope.launch { heartbeatLoop() }
        jobs += scope.launch { evictLoop() }
        jobs += scope.launch { sweepLoop() }
        joinJob = scope.launch { join() }
        publishStatus()
    }

    /**
     * Blocks until the join start() launched has run. A test that adds peers
     * by hand needs it: a join that lands afterwards state-syncs from one of
     * them, and quietly converges whatever divergence the test set up.
     */
    internal fun awaitJoined() = kotlinx.coroutines.runBlocking { joinJob?.join() }

    fun stop() {
        // Pending state is written even when the node is not running: a stopped
        // engine is what Runtime replaces on a profile switch, and it reads
        // persistenceHealth() straight after this to decide whether it may.
        val tr = synchronized(lock) { transport }
        if (tr == null) {
            flushPersistence()
            return
        }
        // Announce first: peers drop us at once instead of waiting out the
        // eviction timeout.
        broadcast(Kind.GOODBYE, Goodbye(from = addr, nick = nick))
        jobs.forEach { it.cancel() }
        jobs.clear()
        tr.close()
        flushPersistence()
        // Membership is what the socket learned, so it dies with the socket. Keeping
        // it left the peer list and the graph claiming a live cluster, frozen at
        // "seen 0s ago", for a node that had stopped listening.
        synchronized(lock) {
            transport = null
            peers.clear()
            idToAddr.clear()
            idBindings.clear()
            impostorAddrs.clear()
            rendezvousAddrs.clear()
            gossipViews.clear()
            heardAtMs.clear()
        }
        publishPeers()
        publishStatus()
    }

    val isRunning: Boolean get() = synchronized(lock) { transport != null }

    // ---- outbound -------------------------------------------------------

    private inline fun <reified T> send(addr: String, kind: Byte, value: T) {
        val pkt = try {
            codec.encode(kind, value)
        } catch (e: Exception) {
            metrics.sendFailed(normalizeAddr(addr), e)
            return
        }
        sendPacket(addr, kind, pkt)
    }

    /** The half of [send] that works on an already-encoded frame, so a broadcast can encode once. */
    fun sendPacket(addr: String, kind: Byte, pkt: ByteArray) {
        val tr = synchronized(lock) { transport } ?: return
        try {
            tr.send(addr, pkt)
            metrics.sent(kind, pkt.size)
            metrics.sentTo(normalizeAddr(addr), pkt.size)
        } catch (e: Exception) {
            // Too big for a datagram is not a network failure: the stream path
            // carries the identical authenticated frame, and the peer
            // dispatches it exactly as it would a datagram. Without this an
            // entry larger than a packet is counted as a send error and
            // dropped on every gossip tick, so the cluster stays divergent for
            // as long as the key lives — and anti-entropy, whose whole job is
            // to repair that, is the very thing retrying the send that cannot
            // work.
            if (e is PacketTooLargeException && sendStream(addr, kind, pkt)) return
            // The reason matters: "3 send errors" reads as a flaky network, but the
            // cause can equally be this process (a datagram sent from the UI thread
            // throws NetworkOnMainThreadException). Record the class and message so
            // the diagnostics can tell those apart.
            metrics.sendFailed(normalizeAddr(addr), e)
        }
    }

    /**
     * Delivers one already-encoded frame over a stream, reporting whether the
     * peer took it.
     *
     * One-way: unlike [exchangeStream] there is no reply to wait for, so the
     * connection closes as soon as the frame is written.
     */
    fun sendStream(addr: String, kind: Byte, pkt: ByteArray): Boolean {
        val tr = synchronized(lock) { transport } ?: return false
        if (!tr.streamsAvailable) return false
        val conn = tr.dial(addr) ?: return false
        return try {
            writeFrame(conn.getOutputStream(), pkt)
            metrics.sent(kind, pkt.size)
            metrics.sentTo(normalizeAddr(addr), pkt.size)
            true
        } catch (e: Exception) {
            metrics.streamErrors.incrementAndGet()
            false
        } finally {
            try {
                conn.close()
            } catch (_: Exception) {
            }
        }
    }

    private inline fun <reified T> broadcast(kind: Byte, value: T) {
        val peers = peerAddrs()
        // A packet that has to travel by stream costs a TCP dial per peer, and
        // an unreachable peer costs the whole dial timeout. Taken in turn, a
        // handful of dead peers would block the caller for as long as it takes
        // every one of them to time out, so an oversized packet fans out at
        // once and the wait is one timeout instead of N. Datagrams stay in
        // line: they never block, and a thread apiece would be churn for
        // nothing.
        val pkt = runCatching { codec.encode(kind, value) }.getOrNull()
        if (pkt != null && pkt.size > MAX_DATAGRAM_PAYLOAD) {
            peers.map { peer -> thread(isDaemon = true) { sendPacket(peer, kind, pkt) } }
                .forEach { it.join() }
            return
        }
        for (peer in peers) send(peer, kind, value)
    }

    private fun peerAddrs(): List<String> = synchronized(lock) { peers.keys.toList() }

    /**
     * The peer list worth passing on: peers this node has heard from itself
     * within the eviction window. Repeating hearsay is how a dead address
     * outlived its owner — each node evicted it, but taught it to the others
     * first, so it circulated for as long as the cluster ran (found when this
     * tablet moved from IPv6 to IPv4 and its old address stayed on every graph).
     */
    private fun gossipPeers(): List<String> = synchronized(lock) {
        val cutoff = System.currentTimeMillis() - config.evictThresholdMs
        peers.keys.filter { (heardAtMs[it] ?: 0L) > cutoff }
    }

    private fun helloMessage() = Hello(from = addr, nick = nick, id = nodeId, chatSeq = chatSeq, limits = com.nexusriot.rezoagwe.proto.StoreLimits(config.limits.maxValueBytes, config.limits.maxKeys), caps = listOf(CAP_TREE))

    /** Changes the storage limits of a running node, and tells the peers, who warn when limits differ. */
    fun setLimits(limits: Limits) {
        config = config.copy(limits = limits)
        store.setLimits(limits)
        helloAllPeers()
    }

    /**
     * What applying these limits would mean, before it is done: entries already
     * here that they would refuse, and peers that advertise other limits.
     */
    fun previewLimits(limits: Limits): LimitsPreview {
        val differ = ArrayList<Pair<String, Limits>>()
        val unknown = ArrayList<String>()
        for (p in peerAddrs().sorted()) {
            val name = nickOf(p).ifEmpty { p }
            val theirs = peerLimits[p]?.let { Limits(it.maxValueBytes, it.maxKeys) }
            if (theirs == null) unknown += name else if (theirs != limits) differ += name to theirs
        }
        return LimitsPreview(limits, store.exceeding(limits), differ, unknown)
    }

    private fun helloAllPeers() = broadcast(Kind.HELLO, helloMessage())

    // ---- membership -----------------------------------------------------

    /** Adds a peer, returning true when it was newly learned. Malformed addresses are refused at the door. */
    fun addPeer(peerAddr: String): Boolean {
        if (peerAddr.isEmpty() || isSelf(peerAddr) || !validPeerAddr(peerAddr)) return false
        val added: Boolean
        val now = System.currentTimeMillis()
        synchronized(lock) {
            val existing = peers[peerAddr]
            added = existing == null
            peers[peerAddr] = (existing ?: Peer(peerAddr, firstSeenMs = now)).copy(lastSeenMs = now)
        }
        if (added) publishPeers()
        return added
    }

    private fun touchPeer(peerAddr: String) {
        if (peerAddr.isEmpty() || isSelf(peerAddr)) return
        val now = System.currentTimeMillis()
        synchronized(lock) {
            heardAtMs[peerAddr] = now
            peers[peerAddr]?.let { peers[peerAddr] = it.copy(lastSeenMs = now) }
        }
    }

    private fun setNick(peerAddr: String, peerNick: String) {
        if (peerAddr.isEmpty() || peerNick.isEmpty()) return
        synchronized(lock) {
            peers[peerAddr]?.let { peers[peerAddr] = it.copy(nick = peerNick) }
        }
        publishPeers()
    }

    private fun removePeer(peerAddr: String) {
        synchronized(lock) {
            peers.remove(peerAddr)
            idToAddr.entries.removeAll { it.value == peerAddr }
            idBindings.entries.removeAll { it.value.addr == peerAddr }
            // A departed peer's cursor goes with it, or a long-running node
            // accumulates one per address it has ever spoken to, and a peer that
            // returns resumes a walk from before it left.
            aeCursors.remove(peerAddr)
            peerLimits.remove(peerAddr)
            peerTrees.remove(peerAddr)
            heardAtMs.remove(peerAddr)
        }
        publishPeers()
    }

    /**
     * Drops a peer now instead of waiting out the eviction window.
     *
     * Gossip will usually teach it back, which is the point: it is how a link can
     * be cut on purpose to see whether the cluster heals.
     */
    fun forgetPeer(peerAddr: String) {
        val known = synchronized(lock) { peers.containsKey(peerAddr) }
        if (!known) return
        val peerNick = nickOf(peerAddr)
        removePeer(peerAddr)
        // Forgetting a peer is a deliberate "drop this node", so its chat
        // bookkeeping goes too. Eviction deliberately does *not* do this: a
        // peer that falls quiet for fifteen seconds and comes back is exactly
        // the one whose outstanding gaps are still worth asking for.
        chatGaps.forget(peerAddr)
        announceLeave(peerAddr, peerNick)
    }

    fun nickOf(peerAddr: String): String = synchronized(lock) { peers[peerAddr]?.nick.orEmpty() }

    private fun isSelf(candidate: String): Boolean =
        candidate == addr || normalizeAddr(candidate) == normalizeAddr(addr)

    /**
     * Maps a peer's stable id to its address, and notices when one id is
     * claimed by more than one address.
     *
     * A node id is what every version is stamped with, so two nodes sharing
     * one — a copied state file, a cloned image, a restored backup — write
     * versions that compare equal while holding different values. Neither side
     * is newer, so neither ever accepts the other and the two stay split
     * permanently: the one divergence anti-entropy cannot repair.
     */
    fun setNodeId(id: String, peerAddr: String) {
        if (id.isEmpty() || peerAddr.isEmpty()) return
        val at = System.currentTimeMillis() / 1000
        synchronized(lock) {
            idToAddr[id] = peerAddr
            // A peer announcing this node's own id is the unambiguous case: no
            // address change explains it.
            if (id == nodeId && !isSelf(peerAddr)) impostorAddrs.add(peerAddr)

            val prev = idBindings[id]
            if (prev == null) {
                idBindings[id] = IdBinding(addr = peerAddr, at = at)
                return@synchronized
            }
            if (prev.addr == peerAddr) return@synchronized
            // A node that genuinely moved address rebinds once and then stays
            // put; two nodes sharing an id rebind on every heartbeat either one
            // sends, so the count is what tells the two apart.
            idBindings[id] = IdBinding(
                addr = peerAddr, other = prev.addr, flips = prev.flips + 1, at = at,
            )
        }
    }

    /** Every node id seen claimed by more than one address, worst first. */
    fun idConflicts(): List<IdConflict> = synchronized(lock) {
        idBindings.entries
            .filter { it.value.flips > 0 && it.value.other.isNotEmpty() }
            .map { (id, b) ->
                IdConflict(id = id, addrs = listOf(b.other, b.addr), flips = b.flips, at = b.at)
            }
            .sortedWith(compareByDescending<IdConflict> { it.flips }.thenBy { it.id })
    }

    /** Peer addresses seen announcing this node's own id, sorted. */
    fun impostors(): List<String> = synchronized(lock) { impostorAddrs.sorted() }

    /** Renders a version's origin as something readable. */
    fun writerName(id: String): String {
        if (id.isEmpty()) return "?"
        if (id == nodeId) return "you"
        val peerAddr = synchronized(lock) { idToAddr[id] } ?: return id.take(8)
        return nickOf(peerAddr).ifEmpty { peerAddr }
    }

    // ---- local operations ----------------------------------------------

    fun set(key: String, value: String, ttlSeconds: Long = 0): KVUpdate? =
        write(key, value, ttlSeconds, expect = null)

    /**
     * Writes only if the key still holds [expect]; a zero version requires the key
     * to be absent. This protects local optimistic updates; it is not a distributed lock or leader election.
     */
    fun compareAndSet(key: String, value: String, ttlSeconds: Long, expect: Version): KVUpdate? =
        write(key, value, ttlSeconds, expect)

    /**
     * Why the store would not take this value, or null when it would.
     *
     * Asked before writing rather than inferred after it: a null update says
     * only that nothing landed, and the caller owes the user the difference
     * between "someone got there first" and "no peer could ever receive this".
     */
    fun admit(key: String, value: String): Refusal? =
        store.admit(key, value) ?: if (store.wrongType(key)) Refusal.WRONG_TYPE else null

    private fun write(key: String, value: String, ttlSeconds: Long, expect: Version?): KVUpdate? {
        val expiresAt = if (ttlSeconds > 0) System.currentTimeMillis() / 1000 + ttlSeconds else 0
        val update = store.write(key, value, WriteOptions(expiresAt, expect))
        if (update == null) {
            metrics.kvCasFailures.incrementAndGet()
            return null
        }
        return published(update)
    }

    /** Counts, replicates and shows a local write that has landed. */
    private fun published(update: KVUpdate): KVUpdate {
        metrics.kvLocalWrites.incrementAndGet()
        replicate(update)
        publishEntries()
        return update
    }

    /** Sends one update to every peer, a typed one under a kind of its own. */
    private fun replicate(u: KVUpdate) {
        if (u.type.isEmpty()) broadcast(Kind.KV, u) else broadcast(Kind.TYPED, KVBatch(listOf(u)))
    }

    /** What an operation on a counter or a set left behind: the entry as it now reads, or why it was refused. */
    data class Operated(val entry: Entry?, val refusal: Refusal?)

    /** Adds [delta] to a counter, creating it at zero. Concurrent increments on other nodes all count. */
    fun increment(key: String, delta: Long = 1): Operated = operated(key, store.increment(key, delta))

    /** Adds an element to a set, creating it empty. */
    fun addElement(key: String, element: String): Operated = operated(key, store.addElement(key, element))

    /** Removes an element from a set; an add on another node that this one has not seen survives. */
    fun removeElement(key: String, element: String): Operated = operated(key, store.removeElement(key, element))

    private fun operated(key: String, op: KvStore.Operation): Operated {
        val entry = store.entry(key)
        op.update?.let { published(it) }
        return Operated(entry, op.refusal)
    }

    fun delete(key: String): KVUpdate? = remove(key, null)

    fun compareAndDelete(key: String, expect: Version): KVUpdate? = remove(key, expect)

    private fun remove(key: String, expect: Version?): KVUpdate? {
        val update = store.remove(key, WriteOptions(expect = expect))
        if (update == null) {
            metrics.kvCasFailures.incrementAndGet()
            return null
        }
        return published(update)
    }

    fun export(): String = WireJson.encodeToString(exportFile())

    fun exportFile(): ExportFile = ExportFile(
        node = addr,
        cluster = config.cluster,
        exported_at = System.currentTimeMillis() / 1000,
        entries = store.updates(),
    )

    /**
     * Loads an export. Preserving the exported versions merges under the usual
     * last-write-wins rule — a restore; re-stamping every entry as a fresh local
     * write forces it to win — a seed.
     */
    fun import(data: String, asLocalWrites: Boolean): Int = importFile(data, asLocalWrites).applied

    /** An import, with what the screen needs to say about it afterwards. */
    fun importFile(data: String, asLocalWrites: Boolean): ImportOutcome {
        val file = WireJson.decodeFromString<ExportFile>(data)
        var applied = 0
        var refused = 0
        var refusal = ""
        fun refuse(key: String, why: String) {
            refused++
            if (refusal.isEmpty()) refusal = "${preview(key)}: $why"
        }
        for (u in file.entries) {
            if (asLocalWrites) {
                val written = if (u.deleted) {
                    delete(u.key)
                } else {
                    val ttl = if (u.expiresAt > 0) u.expiresAt - System.currentTimeMillis() / 1000 else 0
                    if (u.expiresAt > 0 && ttl <= 0) continue
                    // Seeding means the file wins, over a counter or a set as well.
                    store.write(u.key, u.value, WriteOptions(expiresAt = u.expiresAt, type = u.type, replace = true))
                        ?.let { published(it) }
                }
                if (written != null) applied++ else refuse(u.key, whyRefused(u.key, u.value))
            } else {
                val outcome = store.applyWithReason(u)
                if (outcome.applied) {
                    applied++
                    replicate(u)
                } else if (outcome.refusal != null) {
                    refuse(u.key, outcome.refusal.explain())
                }
            }
        }
        if (refused > 0) logActivity("import refused $refused entries, first $refusal")
        if (applied > 0) {
            logActivity("imported $applied entries")
            publishEntries()
        }
        return ImportOutcome(
            applied = applied, total = file.entries.size, cluster = file.cluster,
            refused = refused, refusal = refusal,
        )
    }

    /** Why an unconditional write just returned null. */
    private fun whyRefused(key: String, value: String): String =
        admit(key, value)?.explain() ?: "the version counter is exhausted"

    // ---- chat -----------------------------------------------------------

    fun sendChat(text: String) = sendChatMessage(text, action = false)

    fun sendAction(text: String) = sendChatMessage(text, action = true)

    private fun sendChatMessage(text: String, action: Boolean) {
        val ts = System.currentTimeMillis() / 1000
        val seq = synchronized(lock) { ++chatSeq }
        // The sequence goes into the log as well as onto the wire: this node is
        // the only one that can answer a pull for its own seq 7, and it answers
        // it out of here.
        appendChat(
            ChatEntry(
                ts = ts,
                sender = addr,
                nick = nick,
                text = text,
                kind = if (action) ChatKind.ACTION else ChatKind.MESSAGE,
                seq = seq,
                node = nodeId,
            )
        )
        broadcast(
            Kind.CHAT,
            ChatMessage(
                sender = addr, nick = nick, text = text, ts = ts,
                action = action, seq = seq, node = nodeId,
            ),
        )
    }

    /**
     * Asks each author for the lines of its own that never arrived.
     *
     * Rides the gossip tick rather than firing on the gap itself: a missing
     * sequence is most often a reordering that resolves within milliseconds,
     * and asking immediately would turn every reorder into a round trip.
     */
    fun pullChatGaps() {
        for (plan in chatGaps.pullPlans()) {
            metrics.chatPullsSent.incrementAndGet()
            send(plan.addr, Kind.CHAT_PULL, ChatPull(from = addr, seqs = plan.seqs))
        }
    }

    /** What each author's stream looks like from here, for the diagnostics. */
    fun chatGapStats(): List<ChatGapStat> =
        chatGaps.stats().map { it.copy(nick = nickOf(it.addr)) }

    /**
     * Runs one broadcast past the sequence tracker and appends it if it is new,
     * reporting whether it was.
     *
     * A duplicate is dropped rather than appended. That matters more than it
     * used to: re-delivering a line is exactly what the repair path does, so
     * without this the cure would put a second copy of every recovered line on
     * screen.
     */
    private fun acceptChat(m: ChatMessage): Boolean {
        // Nothing legitimate delivers this node its own broadcast: it appends
        // its own lines on send, and no peer echoes them back. Taking one is
        // how a single bad line spreads — it lands in *our* log, is handed out
        // in every state snapshot afterwards, and every node that syncs seeds
        // its high-water mark for us from it. One forged sequence then
        // silences this node across the whole cluster.
        val selfAuthored = (m.node.isNotEmpty() && m.node == nodeId) ||
            (m.node.isEmpty() && m.sender.isNotEmpty() && m.sender == addr)
        if (selfAuthored) {
            metrics.chatSelfAttributed.incrementAndGet()
            return false
        }
        val before = chatGaps.outstanding()
        var recovered = false
        when (chatGaps.observe(m)) {
            ChatOutcome.DUPLICATE -> {
                metrics.chatDuplicates.incrementAndGet()
                return false
            }
            ChatOutcome.FILLED_GAP -> {
                metrics.chatRecovered.incrementAndGet()
                recovered = true
            }
            ChatOutcome.ACCEPT -> {
                val grew = chatGaps.outstanding() - before
                if (grew > 0) metrics.chatGapsFound.addAndGet(grew.toLong())
            }
        }
        val entry = ChatEntry(
            ts = m.ts,
            sender = m.sender,
            nick = m.nick,
            text = m.text,
            kind = if (m.action) ChatKind.ACTION else ChatKind.MESSAGE,
            seq = m.seq,
            node = m.node,
        )
        // A repaired line is older than everything that followed it, so it goes
        // back where it was said rather than at the bottom.
        if (recovered) insertChat(entry) else appendChat(entry)
        return true
    }

    /**
     * Answers a peer asking for lines of ours it never received.
     *
     * Only our own broadcasts are served. A third party's copy of someone
     * else's seq 7 is hearsay — it would propagate whatever that node happened
     * to hold, including nothing.
     */
    private fun handleChatPull(req: ChatPull) {
        if (req.from.isEmpty() || req.seqs.isEmpty()) return
        val wanted = req.seqs.take(MAX_CHAT_PULL)
        // See `ownsChatEntry`: by node id, not by this node's current address.
        val self = addr
        val mine = synchronized(lock) {
            chatLog
                .filter { it.seq != 0L && ownsChatEntry(it.node, it.sender, nodeId, self) }
                .associateBy { it.seq }
        }
        val messages = mutableListOf<ChatMessage>()
        val gone = mutableListOf<Long>()
        for (s in wanted) {
            val e = mine[s]
            if (e == null) {
                gone += s
            } else {
                messages += ChatMessage(
                    sender = e.sender, nick = e.nick, text = e.text, ts = e.ts,
                    action = e.kind == ChatKind.ACTION, seq = e.seq, node = nodeId,
                )
            }
        }
        metrics.chatPullsServed.incrementAndGet()
        send(req.from, Kind.CHAT_BACKLOG, ChatBacklog(from = addr, messages = messages, unavailable = gone))
    }

    /** Folds a backlog into the log, and records what the author cannot supply. */
    private fun handleChatBacklog(reply: ChatBacklog) {
        for (m in reply.messages) {
            // A repair repairs; it never introduces. See ChatTracker.expecting
            // for what accepting an unasked-for line costs.
            val author = m.node.ifEmpty { m.sender }
            if (!chatGaps.expecting(author, reply.from, m.seq)) {
                metrics.chatUnsolicited.incrementAndGet()
                logActivity("ignored an unasked-for chat line in a backlog from ${nickOf(reply.from)}")
                continue
            }
            acceptChat(m)
        }
        if (reply.unavailable.isNotEmpty()) {
            chatGaps.markUnavailable(reply.from, reply.unavailable)
            metrics.chatLost.addAndGet(reply.unavailable.size.toLong())
            logActivity(
                "${nickOf(reply.from)} can no longer supply ${reply.unavailable.size} chat line(s) this node missed"
            )
        }
    }

    fun sendDirect(target: String, text: String): Boolean {
        val peerAddr = resolvePeer(target) ?: return false
        val ts = System.currentTimeMillis() / 1000
        send(peerAddr, Kind.DIRECT_MESSAGE, ChatMessage(sender = addr, nick = nick, text = text, ts = ts, to = peerAddr))
        appendChat(ChatEntry(ts = ts, sender = addr, nick = nick, text = text, kind = ChatKind.DIRECT, to = peerAddr))
        return true
    }

    private fun resolvePeer(target: String): String? = synchronized(lock) {
        peers[target]?.addr ?: peers.values.firstOrNull { it.nick.equals(target, ignoreCase = true) }?.addr
    }

    fun renameSelf(newNick: String) {
        val previous = nick
        nick = newNick
        config = config.copy(nick = newNick)
        system("$previous is now known as $newNick")
        helloAllPeers()
        publishStatus()
        publishTopology()
    }

    /** Handles one line of input, slash commands included — the same vocabulary as the terminal client. */
    fun submit(input: String) {
        val text = input.trim()
        if (text.isEmpty()) return
        if (!text.startsWith("/")) {
            sendChat(text)
            return
        }
        val (cmd, rest) = split2(text.substring(1))
        when (cmd.lowercase()) {
            "help", "?" -> system(
                "commands: /nick <name>  /me <text>  /msg <peer> <text>  /peers  " +
                    "/keys  /get <key>  /set <key> <value>  /setttl <key> <seconds> <value>  /del <key>  " +
                    "/incr <key> [amount]  /sadd <key> <element>  /srem <key> <element>"
            )
            "nick" -> if (rest.isEmpty()) system("usage: /nick <name>") else renameSelf(rest)
            "me" -> if (rest.isEmpty()) system("usage: /me <text>") else sendAction(rest)
            "msg", "dm" -> {
                val (target, body) = split2(rest)
                when {
                    target.isEmpty() || body.isEmpty() -> system("usage: /msg <peer> <text>")
                    !sendDirect(target, body) -> system("no such peer: $target")
                }
            }
            "peers" -> {
                val known = peerAddrs().sorted()
                if (known.isEmpty()) system("no peers known")
                else system("peers: " + known.joinToString(", ") { nickOf(it).ifEmpty { it } })
            }
            "keys" -> {
                val keys = store.entries().map { it.key }
                if (keys.isEmpty()) system("store is empty") else system("keys: " + keys.joinToString(", "))
            }
            "get" -> {
                if (rest.isEmpty()) system("usage: /get <key>")
                else store[rest]?.let { system("$rest = $it") } ?: system("$rest is not set")
            }
            "set" -> {
                val (key, value) = split2(rest)
                if (key.isEmpty()) system("usage: /set <key> <value>") else {
                    if (set(key, value) != null) system("set $key")
                    else system("${preview(key)} was not set: ${whyRefused(key, value)}")
                }
            }
            "setttl" -> {
                val (key, remainder) = split2(rest)
                val (secs, value) = split2(remainder)
                val ttl = secs.toLongOrNull() ?: 0
                if (key.isEmpty() || ttl <= 0) system("usage: /setttl <key> <seconds> <value>") else {
                    if (set(key, value, ttl) != null) system("set $key (expires in ${ttl}s)")
                    else system("${preview(key)} was not set: ${whyRefused(key, value)}")
                }
            }
            "incr" -> {
                val (key, by) = split2(rest)
                val delta = if (by.isEmpty()) 1L else by.toLongOrNull()
                if (key.isEmpty() || delta == null) system("usage: /incr <key> [amount]")
                else reportOperated(key, increment(key, delta))
            }
            "sadd" -> {
                val (key, element) = split2(rest)
                if (key.isEmpty() || element.isEmpty()) system("usage: /sadd <key> <element>")
                else reportOperated(key, addElement(key, element))
            }
            "srem" -> {
                val (key, element) = split2(rest)
                if (key.isEmpty() || element.isEmpty()) system("usage: /srem <key> <element>")
                else reportOperated(key, removeElement(key, element))
            }
            "del", "delete" -> {
                if (rest.isEmpty()) system("usage: /del <key>") else {
                    if (delete(rest) != null) system("deleted $rest")
                    else system("${preview(rest)} was not deleted: ${whyRefused(rest, "")}")
                }
            }
            else -> system("unknown command: /$cmd (try /help)")
        }
    }

    /** Answers a command that operated on a counter or a set. */
    private fun reportOperated(key: String, result: Operated) = system(
        when {
            result.refusal != null -> "${preview(key)} was not changed: ${result.refusal.explain()}"
            result.entry == null -> "$key is not set"
            else -> "$key = ${result.entry.value}"
        },
    )

    fun system(text: String) =
        appendChat(ChatEntry(ts = System.currentTimeMillis() / 1000, text = text, kind = ChatKind.SYSTEM))

    /**
     * Places a line that arrived out of order where it belongs, rather than at
     * the bottom.
     *
     * A recovered line is by definition older than what is already on screen —
     * appending it would answer "which line did I miss?" by putting the answer
     * after the lines that followed it, which reads as a new message rather
     * than a repair. Timestamps are per second, so two lines in the same
     * second from one author are separated by their sequence.
     */
    private fun insertChat(entry: ChatEntry) {
        synchronized(lock) {
            var i = chatLog.size
            while (i > 0) {
                val prev = chatLog[i - 1]
                val older = prev.ts < entry.ts ||
                    (prev.ts == entry.ts && !(prev.sender == entry.sender && prev.seq > entry.seq))
                if (older) break
                i--
            }
            chatLog.add(i, entry)
            while (chatLog.size > CHAT_RING) chatLog.removeAt(0)
        }
        persist()
        publishChat()
    }

    private fun appendChat(entry: ChatEntry) {
        synchronized(lock) {
            chatLog.add(entry)
            while (chatLog.size > CHAT_RING) chatLog.removeAt(0)
        }
        persist()
        publishChat()
    }

    private fun logActivity(text: String) {
        val stamp = java.text.SimpleDateFormat("HH:mm:ss", java.util.Locale.US)
            .format(java.util.Date())
        synchronized(lock) {
            activityLog.add("$stamp $text")
            while (activityLog.size > ACTIVITY_RING) activityLog.removeAt(0)
        }
        _activity.value = synchronized(lock) { activityLog.toList() }
    }

    private fun announceJoin(peerAddr: String, peerNick: String) =
        system(if (peerNick.isEmpty()) "$peerAddr joined" else "$peerNick ($peerAddr) joined")

    private fun announceLeave(peerAddr: String, peerNick: String) =
        system(if (peerNick.isEmpty()) "$peerAddr left" else "$peerNick ($peerAddr) left")

    // ---- inbound --------------------------------------------------------

    private fun handlePacket(packet: Packet) {
        val source = normalizeAddr(packet.from)
        val frame = try {
            codec.decode(packet.data)
        } catch (e: DecodeException) {
            when (e.reason) {
                DecodeError.BAD_MAC -> metrics.authFailures
                DecodeError.REPLAY -> metrics.replayDrops
                DecodeError.CLOCK_SKEW -> metrics.skewDrops
                else -> metrics.malformedDrops
            }.incrementAndGet()
            // Attributed to the socket source: a rejected frame is exactly the case
            // where the sender's claim about who it is cannot be trusted.
            metrics.rejectedFrom(source)
            return
        }
        metrics.received(frame.kind, packet.data.size)
        metrics.receivedFrom(source, packet.data.size)
        // A roster only ever comes from a rendezvous service, which is not a peer
        // and never will be. Remember where it came from so the diagnostics stop
        // reporting the configured seed as an unknown source.
        if (frame.kind == Kind.BOOTSTRAP_ROSTER) synchronized(lock) { rendezvousAddrs.add(source) }
        dispatch(frame.kind, String(frame.body))
    }

    private fun dispatch(kind: Byte, body: String) {
        try {
            when (kind) {
                Kind.KV -> handleKv(WireJson.decodeFromString<KVUpdate>(body))
                Kind.KV_BATCH, Kind.TYPED -> {
                    val batch = WireJson.decodeFromString<KVBatch>(body)
                    var changed = false
                    for (u in batch.updates) if (applyRemote(u)) changed = true
                    if (changed) publishEntries()
                }
                Kind.CHAT -> handleChat(WireJson.decodeFromString<ChatMessage>(body))
                Kind.DIRECT_MESSAGE -> handleDirect(WireJson.decodeFromString<ChatMessage>(body))
                Kind.STATE_REQUEST -> handleStateRequest(WireJson.decodeFromString<StateRequest>(body))
                Kind.STATE_RESPONSE -> mergeState(WireJson.decodeFromString<StateResponse>(body))
                Kind.PEER_GOSSIP -> handleGossip(WireJson.decodeFromString<PeerGossip>(body))
                Kind.HELLO -> handleHello(WireJson.decodeFromString<Hello>(body))
                Kind.GOODBYE -> handleGoodbye(WireJson.decodeFromString<Goodbye>(body))
                Kind.DIGEST -> handleDigest(WireJson.decodeFromString<Digest>(body))
                Kind.TREE -> handleTree(WireJson.decodeFromString<TreeDigest>(body))
                Kind.PULL_REQUEST -> handlePull(WireJson.decodeFromString<PullRequest>(body))
                Kind.FINGERPRINT -> handleFingerprint(WireJson.decodeFromString<Fingerprint>(body))
                // The checker reads its answers off the stream it asked over, so a
                // datagram reply needs accepting but not correlating.
                Kind.FINGERPRINT_REPLY ->
                    touchPeer(WireJson.decodeFromString<FingerprintReply>(body).from)
                Kind.CHAT_PULL -> handleChatPull(WireJson.decodeFromString<ChatPull>(body))
                Kind.CHAT_BACKLOG -> handleChatBacklog(WireJson.decodeFromString<ChatBacklog>(body))
                Kind.BOOTSTRAP_ROSTER -> applyRoster(WireJson.decodeFromString<BootstrapRoster>(body))
                else -> metrics.malformedDrops.incrementAndGet()
            }
        } catch (e: Exception) {
            metrics.malformedDrops.incrementAndGet()
        }
    }

    /**
     * Merges one remote update, counting and narrating the outcome. A rejected
     * update is not an error — it is a conflict last-write-wins resolved — but it
     * is invisible without the activity feed, which is when replication bugs hide.
     */
    private fun applyRemote(u: KVUpdate): Boolean {
        val outcome = store.applyWithReason(u)
        if (outcome.applied) {
            metrics.kvApplied.incrementAndGet()
            val who = writerName(u.version.node)
            if (u.deleted) logActivity("$who deleted ${preview(u.key)} (v${u.version.counter})")
            else logActivity("$who set ${preview(u.key)} = ${preview(Typed.render(u.type, u.value))} (v${u.version.counter})")
            return true
        }
        // "Stale" and "refused" are not the same event and must not share a
        // counter. A node at its key limit used to narrate every entry it
        // would never hold as "ignored stale", for keys it had never seen,
        // while its diagnostics reported it healthy — the one node that could
        // not converge was the one claiming nothing was wrong.
        val refusal = outcome.refusal
        if (refusal != null) {
            metrics.kvRefused.incrementAndGet()
            logActivity(
                "refused ${u.action} for ${u.key} (v${u.version.counter} from " +
                    "${writerName(u.version.node)}): ${refusal.explain()}"
            )
            return false
        }
        metrics.kvRejectedStale.incrementAndGet()
        logActivity("ignored stale ${u.action} for ${u.key} (v${u.version.counter} from ${writerName(u.version.node)})")
        return false
    }

    private fun handleKv(u: KVUpdate) {
        if (applyRemote(u)) publishEntries()
    }

    private fun handleChat(m: ChatMessage) {
        touchPeer(m.sender)
        if (m.nick.isNotEmpty()) setNick(m.sender, m.nick)
        if (!acceptChat(m)) return
        if (addPeer(m.sender)) {
            setNick(m.sender, m.nick)
            announceJoin(m.sender, m.nick)
            send(m.sender, Kind.HELLO, helloMessage())
        }
    }

    private fun handleDirect(m: ChatMessage) {
        touchPeer(m.sender)
        if (m.nick.isNotEmpty()) setNick(m.sender, m.nick)
        appendChat(
            ChatEntry(ts = m.ts, sender = m.sender, nick = m.nick, text = m.text, kind = ChatKind.DIRECT, to = addr)
        )
    }

    private fun handleStateRequest(req: StateRequest) {
        touchPeer(req.from)
        metrics.stateSyncOut.incrementAndGet()
        send(req.from, Kind.STATE_RESPONSE, stateResponse(DATAGRAM_SYNC_LIMIT))
    }

    private fun mergeState(resp: StateResponse) {
        metrics.stateSyncIn.incrementAndGet()
        var changed = false
        for (u in resp.kv + resp.typed) {
            val outcome = store.applyWithReason(u)
            when {
                outcome.applied -> {
                    metrics.kvApplied.incrementAndGet()
                    changed = true
                }
                outcome.refusal != null -> metrics.kvRefused.incrementAndGet()
                else -> metrics.kvRejectedStale.incrementAndGet()
            }
        }
        if (resp.chat.isNotEmpty()) {
            // A snapshot carries history this node may already hold. Appending it
            // wholesale duplicated every line on the second sync, and a joiner that
            // syncs from two peers saw the same conversation two or three times.
            //
            // Counted, not a set. Two identical lines are two things that were
            // said: nothing in a chat entry distinguishes them, so a set keeps
            // one — and because this one rebuilt the log from that set, saying
            // "ok" twice in the same second deleted one of them on the next
            // state sync, from the screen and from the persisted log.
            val grew = synchronized(lock) {
                val held = HashMap<ChatEntry, Int>(chatLog.size)
                for (e in chatLog) held[e] = (held[e] ?: 0) + 1
                val offered = HashMap<ChatEntry, Int>(resp.chat.size)
                for (e in resp.chat) offered[e] = (offered[e] ?: 0) + 1

                val merged = ArrayList(chatLog)
                for (e in resp.chat) {
                    val have = held[e] ?: 0
                    if ((offered[e] ?: 0) <= have) continue // already hold as many as offered
                    held[e] = have + 1
                    merged.add(e)
                }
                if (merged.size == chatLog.size) return@synchronized false
                val ordered = merged.sortedBy { it.ts }
                chatLog.clear()
                chatLog.addAll(ordered.takeLast(CHAT_RING))
                true
            }
            // A snapshot delivers history in bulk rather than line by line, so
            // the tracker has to be told what it holds — otherwise this node
            // keeps asking the author for lines it now has.
            chatGaps.seed(resp.chat)
            if (grew) {
                persist()
                publishChat()
            }
        }
        if (changed) {
            logActivity("state sync merged ${resp.kv.size} entries")
            publishEntries()
        }
    }

    private fun handleGossip(g: PeerGossip) {
        touchPeer(g.from)
        if (g.nick.isNotEmpty()) setNick(g.from, g.nick)
        if (g.id.isNotEmpty()) setNodeId(g.id, g.from)
        recordView(g.from, g.peers)
        if (addPeer(g.from)) {
            // Again, now that there is a peer to name: the call above did
            // nothing, and the new peer showed as a bare address until it
            // spoke again.
            setNick(g.from, g.nick)
            announceJoin(g.from, g.nick)
            send(g.from, Kind.HELLO, helloMessage())
        }
        for (p in g.peers) {
            if (addPeer(p)) {
                announceJoin(p, nickOf(p))
                send(p, Kind.HELLO, helloMessage())
            }
        }
    }

    private fun handleHello(h: Hello) {
        if(h.limits != null) peerLimits[h.from] = h.limits else peerLimits.remove(h.from)
        if (CAP_TREE in h.caps) peerTrees.add(h.from) else peerTrees.remove(h.from)
        touchPeer(h.from)
        if (h.nick.isNotEmpty()) setNick(h.from, h.nick)
        if (h.id.isNotEmpty()) setNodeId(h.id, h.from)
        // The heartbeat says how far this author's own numbering has got,
        // which is how a quiet peer's lines become recoverable at all.
        val before = chatGaps.outstanding()
        chatGaps.announce(h.id.ifEmpty { h.from }, h.from, h.chatSeq)
        val grew = chatGaps.outstanding() - before
        if (grew > 0) metrics.chatGapsFound.addAndGet(grew.toLong())
        if (addPeer(h.from)) {
            setNick(h.from, h.nick)
            announceJoin(h.from, h.nick)
        }
    }

    /** Keeps the sender's advertised peer list, which is what makes a cluster-wide graph possible. */
    private fun recordView(from: String, advertised: List<String>) {
        if (from.isEmpty()) return
        val owner = normalizeAddr(from)
        if (owner == normalizeAddr(addr)) return
        synchronized(lock) {
            gossipViews[owner] = GossipView(
                peers = advertised.map { normalizeAddr(it) }.filter { it.isNotEmpty() }.distinct(),
                atMs = System.currentTimeMillis(),
            )
        }
        publishTopology()
    }

    private fun handleGoodbye(g: Goodbye) {
        val known = synchronized(lock) { peers.containsKey(g.from) }
        if (!known) return
        val peerNick = g.nick.ifEmpty { nickOf(g.from) }
        removePeer(g.from)
        announceLeave(g.from, peerNick)
    }

    // ---- anti-entropy ---------------------------------------------------

    /**
     * Advertises a slice of the local keyspace to one peer.
     *
     * This closes the last correctness gap in the replication model: a dropped KV
     * datagram is never re-sent by the write path, so two stores stay divergent
     * until the next overlapping write. The digest carries versions, not values,
     * so a round is cheap.
     */
    fun antiEntropyRound(target: String) {
        if (target.isEmpty()) return
        if (target in peerTrees) {
            metrics.aeRounds.incrementAndGet()
            send(target, Kind.TREE, TreeDigest(from = addr, nodes = listOfNotNull(store.treeNode(""))))
            return
        }
        // A peer that has not said it understands the tree gets the flat digest.
        val d = synchronized(lock) {
            val digest = store.digest(aeCursors[target] ?: "", config.effectiveDigestBatch)
            when {
                digest.hi.isEmpty() -> aeCursors.remove(target) // covered the tail; start over
                digest.entries.isNotEmpty() -> aeCursors[target] = digest.entries.last().key
            }
            digest
        }
        metrics.aeRounds.incrementAndGet()
        send(target, Kind.DIGEST, d.copy(from = addr))
    }

    private fun handleDigest(d: Digest) {
        touchPeer(d.from)
        val (push, pull) = store.reconcile(d, config.maxPush, config.maxPull)
        exchange(d.from, push, pull)
    }

    /**
     * Takes one step of a tree comparison: go one level down wherever the peer's
     * nodes differ from this store's, and repair whatever leaves it listed. Only
     * the receiver of a leaf acts on it, so nothing is repaired twice.
     */
    private fun handleTree(d: TreeDigest) {
        if (d.from.isEmpty()) return
        touchPeer(d.from)
        val (below, leaves) = store.compareTree(d.nodes.shuffled(), TREE_MAX_NODES, TREE_MAX_ENTRIES)
        if (below.isNotEmpty() || leaves.isNotEmpty()) {
            send(d.from, Kind.TREE, TreeDigest(from = addr, nodes = below, leaves = leaves))
        }
        val found = d.leaves.map { store.reconcileLeaf(it) }
        exchange(d.from, found.flatMap { it.push }, found.flatMap { it.pull })
    }

    /** Sends a peer what it lacks and asks for what this node does. */
    private fun exchange(peer: String, push: List<KVUpdate>, pull: List<String>) {
        if (push.isNotEmpty()) {
            metrics.aePushed.addAndGet(push.size.toLong())
            logActivity("anti-entropy: pushing ${push.size} entries to ${nickOf(peer).ifEmpty { peer }}")
            sendUpdates(peer, push)
        }
        if (pull.isNotEmpty()) {
            metrics.aePulled.addAndGet(pull.size.toLong())
            logActivity("anti-entropy: pulling ${pull.size} entries from ${nickOf(peer).ifEmpty { peer }}")
            send(peer, Kind.PULL_REQUEST, PullRequest(from = addr, keys = pull))
        }
    }

    private fun handlePull(req: PullRequest) {
        touchPeer(req.from)
        val updates = store.updatesFor(req.keys)
        if (updates.isNotEmpty()) sendUpdates(req.from, updates)
    }

    /** Ships updates as batches, split on a byte budget so a repair of large values still fits a datagram. */
    private fun sendUpdates(target: String, updates: List<KVUpdate>) {
        if (!repairSlots.tryAcquire()) { logActivity("Repair capacity busy; retry on next anti-entropy round"); return }
        scope.launch(kotlinx.coroutines.Dispatchers.IO) { try { sendRepair(target, updates) } finally { repairSlots.release() } }
    }

    /** Typed values travel under a kind of their own; see [Kind.TYPED]. */
    private fun sendRepair(target: String, updates: List<KVUpdate>) {
        val (plain, typed) = updates.partition { it.type.isEmpty() }
        sendBatches(target, Kind.KV_BATCH, plain)
        sendBatches(target, Kind.TYPED, typed)
    }

    private fun sendBatches(target: String, kind: Byte, updates: List<KVUpdate>) {
        val remote = peerLimits[target]
        var batch = mutableListOf<KVUpdate>()
        var size = 0
        fun flush() {
            if (batch.isEmpty()) return
            send(target, kind, KVBatch(batch))
            batch = mutableListOf()
            size = 0
        }
        for (u in updates) {
            if (u.action == KVAction.SET && (remote?.maxValueBytes ?: 0) > 0 && u.value.toByteArray(Charsets.UTF_8).size > remote!!.maxValueBytes) continue
            val entrySize = WireJson.encodeToString(u).toByteArray(Charsets.UTF_8).size + 1
            if (batch.isNotEmpty() && (size + entrySize > BATCH_BYTES || batch.size >= BATCH_ENTRIES)) flush()
            batch.add(u)
            size += entrySize
        }
        flush()
    }

    // ---- state sync & bootstrap ----------------------------------------

    private fun stateResponse(limit: Int): StateResponse {
        val updates = store.updates().let { if (limit > 0 && it.size > limit) it.take(limit) else it }
        // Direct messages are stripped: handing a joining node someone else's
        // private conversation because it asked for history would be a quiet leak.
        val history = synchronized(lock) {
            chatLog.filter { it.kind != ChatKind.DIRECT }.takeLast(STATE_SYNC_CHAT_LINES)
        }
        val (plain, typed) = updates.partition { it.type.isEmpty() }
        return StateResponse(kv = plain, chat = history, typed = typed)
    }

    private fun serveStream(conn: Socket) {
        val frame = try {
            codec.decode(readFrame(conn.getInputStream()))
        } catch (e: Exception) {
            metrics.streamErrors.incrementAndGet()
            return
        }
        metrics.received(frame.kind, frame.body.size)
        if (frame.kind == Kind.STATE_REQUEST) {
            val req = WireJson.decodeFromString<StateRequest>(String(frame.body))
            touchPeer(req.from)
            metrics.stateSyncOut.incrementAndGet()
            // A stream has no datagram ceiling: send the whole store.
            val pkt = codec.encode(Kind.STATE_RESPONSE, stateResponse(0))
            writeFrame(conn.getOutputStream(), pkt)
            metrics.sent(Kind.STATE_RESPONSE, pkt.size)
        } else if (frame.kind == Kind.FINGERPRINT) {
            val req = WireJson.decodeFromString<Fingerprint>(String(frame.body))
            touchPeer(req.from)
            // A stream has no datagram ceiling, so this is where a request
            // that named buckets gets the keys in them answered.
            val pkt = codec.encode(Kind.FINGERPRINT_REPLY, fingerprintReply(req.buckets, req.digestVersion))
            writeFrame(conn.getOutputStream(), pkt)
            metrics.sent(Kind.FINGERPRINT_REPLY, pkt.size)
        } else {
            dispatch(frame.kind, String(frame.body))
        }
    }

    /**
     * One peer's answer to "what do you hold?".
     *
     * [reachable] is false when the peer never answered; a silent peer says
     * nothing about whether it agrees, so it must not be counted as if it did.
     */
    data class PeerConsistency(
        val digestVersion: Int = 0,
        val capabilities: List<String> = emptyList(),
        val comparable: Boolean = false,
        val addr: String,
        val nick: String = "",
        val reachable: Boolean = false,
        val error: String = "",
        val keys: Int = 0,
        val tombstones: Int = 0,
        val clock: Long = 0,
        val agrees: Boolean = false,
        val differingBuckets: List<Int> = emptyList(),
        /**
         * The keys behind those buckets, sorted, at most
         * [MAX_REPORTED_DIFFERENCES] of them. Empty against a peer too old to
         * be asked, which is why the buckets above are still reported.
         */
        val differences: List<KeyDifference> = emptyList(),
        /** How many keys were left out of [differences]. */
        val moreDifferences: Int = 0,
    )

    /**
     * One key two replicas do not hold the same way.
     *
     * Either side may be empty, and that is the interesting case: a key
     * present here and absent there is a write that never arrived, which reads
     * very differently from the same key at two versions.
     */
    data class KeyDifference(
        val key: String,
        /** Versions formatted "counter.node", or empty where that replica does not hold the key. */
        val local: String = "",
        val remote: String = "",
        /** Whether that side holds a tombstone rather than a value: same key, different fix. */
        val localDeleted: Boolean = false,
        val remoteDeleted: Boolean = false,
        /**
         * The one difference replication cannot repair: both replicas hold this
         * key at the identical version but different values, so neither side is
         * newer. It always means two nodes are writing under one node id.
         */
        val sameVersion: Boolean = false,
    )

    /**
     * The answer to the question anti-entropy never asks out loud: are the
     * replicas actually the same right now?
     */
    data class ConsistencyReport(
        val unsupported: Int = 0,
        val complete: Boolean = false,
        val addr: String,
        val keys: Int,
        val tombstones: Int,
        val clock: Long,
        val checkedAtMs: Long,
        val peers: List<PeerConsistency>,
        val converged: Boolean,
        val unreachable: Int,
    )

    /**
     * Asks every peer to summarise its store and compares the answers with this
     * node's.
     *
     * Over streams, not datagrams: a dropped answer would read as a peer that
     * disagrees, which is exactly the wrong conclusion to draw from packet loss.
     * Blocking, and it dials every peer — callers must be off the main thread.
     */
    fun checkConsistency(): ConsistencyReport {
        val local = store.fingerprint(digestVersion = 2)
        val results = peerAddrs().map { peerAddr -> fingerprintPeer(peerAddr, local) }.sortedBy { it.addr }
        return ConsistencyReport(
            addr = addr,
            keys = local.keys,
            tombstones = local.tombstones,
            clock = local.clock,
            checkedAtMs = System.currentTimeMillis(),
            peers = results,
            converged = results.none { it.reachable && !it.agrees },
            unreachable = results.count { !it.reachable },
            unsupported = results.count { it.reachable && !it.comparable },
            complete = results.all { it.reachable && it.comparable },
        )
    }

    private fun fingerprintPeer(peerAddr: String, local: FingerprintReply): PeerConsistency {
        val reply = requestFingerprint(peerAddr)
            ?: return PeerConsistency(addr = peerAddr, nick = nickOf(peerAddr), error = "no answer")
        if (reply.digestVersion != 2) return PeerConsistency(addr = peerAddr, reachable = true, error = "unsupported consistency digest: peer needs digest v2")
        if (reply.buckets.size != local.buckets.size) {
            // A peer summarising at a different granularity cannot be compared
            // bucket by bucket; say so rather than reporting a false divergence.
            return PeerConsistency(
                addr = peerAddr,
                nick = nickOf(peerAddr),
                error = "peer reported ${reply.buckets.size} buckets, this node uses ${local.buckets.size}",
            )
        }
        val differing = local.buckets.indices.filter { local.buckets[it] != reply.buckets[it] }
        // A second round, now that the digests have said where to look. The
        // first is the cheap one every peer answers; this ships a key list for
        // a few sixteenths of the keyspace, and only to peers that disagree.
        val named = if (differing.isEmpty()) emptyList() else namedDifferences(peerAddr, differing)
        return PeerConsistency(
            addr = peerAddr,
            nick = reply.nick.ifEmpty { nickOf(peerAddr) },
            digestVersion = reply.digestVersion, capabilities = reply.capabilities, comparable = true,
            reachable = true,
            keys = reply.keys,
            tombstones = reply.tombstones,
            clock = reply.clock,
            agrees = differing.isEmpty(),
            differingBuckets = differing,
            differences = named.take(MAX_REPORTED_DIFFERENCES),
            moreDifferences = (named.size - MAX_REPORTED_DIFFERENCES).coerceAtLeast(0),
        )
    }

    /**
     * Asks a peer what it holds in the buckets that disagreed, and diffs it
     * against what this node holds there.
     *
     * "They differ somewhere in bucket 7" is where a report used to stop,
     * which on a store of a few hundred keys is a sixteenth of the keyspace to
     * read by hand. A peer too old to understand the request answers with no
     * entries and the report falls back to the bucket indices, which is worse
     * than a key name but much better than an error.
     */
    private fun namedDifferences(peerAddr: String, buckets: List<Int>): List<KeyDifference> {
        val reply = requestFingerprint(peerAddr, buckets) ?: return emptyList()
        val remote = reply.entries.associateBy { it.key }
        val local = store.bucketEntries(FINGERPRINT_BUCKETS, buckets)
        val seen = HashSet<String>(local.size)
        val diffs = ArrayList<KeyDifference>()

        for (l in local) {
            seen.add(l.key)
            val r = remote[l.key]
            val agreed = r != null && r.version == l.version && r.deleted == l.deleted
            // Equal versions holding different values is divergence, not
            // agreement: neither side is newer, so replication will never
            // resolve it. A peer too old to send a hash sends an empty one,
            // which cannot be compared and so is not treated as a difference.
            // Two states of one typed value merge, so for those it is only a
            // repair that has not happened yet.
            val merges = r != null && l.type.isNotEmpty() && l.type == r.type
            val sameVersion = agreed && r != null && !merges &&
                reply.digestVersion == 2 &&
                (r.valueHash != l.valueHash || r.expiresAt != l.expiresAt)
            if (agreed && !sameVersion && !(merges && r!!.valueHash != l.valueHash)) continue
            diffs.add(
                KeyDifference(
                    key = l.key,
                    local = formatVersion(l.version),
                    localDeleted = l.deleted,
                    remote = r?.let { formatVersion(it.version) } ?: "",
                    remoteDeleted = r?.deleted ?: false,
                    sameVersion = sameVersion,
                ),
            )
        }
        // Keys the peer holds and this node has never seen: the direction a
        // local-only walk cannot find, and the one that means a write never
        // arrived here.
        for (r in reply.entries) {
            if (seen.contains(r.key)) continue
            diffs.add(
                KeyDifference(
                    key = r.key,
                    remote = formatVersion(r.version),
                    remoteDeleted = r.deleted,
                ),
            )
        }
        return diffs.sortedBy { it.key }
    }

    /**
     * One framed round trip that hands the answer back, rather than dispatching
     * it like [exchangeStream] does. A consistency check needs the reply, not a
     * side effect.
     */
    private fun requestFingerprint(peer: String, buckets: List<Int> = emptyList()): FingerprintReply? {
        val tr = synchronized(lock) { transport } ?: return null
        val conn = tr.dial(peer) ?: return null
        return try {
            val pkt = codec.encode(Kind.FINGERPRINT, Fingerprint(from = addr, buckets = buckets, digestVersion = 2))
            writeFrame(conn.getOutputStream(), pkt)
            metrics.sent(Kind.FINGERPRINT, pkt.size)
            val frame = codec.decode(readFrame(conn.getInputStream()))
            metrics.received(frame.kind, frame.body.size)
            if (frame.kind != Kind.FINGERPRINT_REPLY) null
            else WireJson.decodeFromString<FingerprintReply>(String(frame.body))
        } catch (e: Exception) {
            metrics.streamErrors.incrementAndGet()
            null
        } finally {
            try {
                conn.close()
            } catch (_: Exception) {
            }
        }
    }

    /**
     * How far the anti-entropy sweep has walked, as one line.
     *
     * There is a cursor per peer now, so a single value would name whichever one
     * happened to be read. What matters to a reader is how many peers are
     * part-way through a sweep and where the furthest has reached.
     */
    private fun sweepSummary(): String = synchronized(lock) {
        val known = peers.size
        if (aeCursors.isEmpty()) return "all $known peer(s) at the start of the keyspace"
        val furthest = aeCursors.values.maxOrNull() ?: ""
        "${aeCursors.size} of $known peer(s) mid-sweep, furthest past \"$furthest\""
    }

    /** This node's store summary, labelled so a report can name who produced it. */
    /**
     * This node's store summary. A request naming buckets also gets the keys
     * held in them, which is what lets the checker turn a bucket index into a
     * name.
     */
    fun fingerprintReply(buckets: List<Int> = emptyList(), digestVersion: Int = 0): FingerprintReply =
        store.fingerprint(digestVersion = digestVersion).copy(
            digestVersion = if (digestVersion == 2) 2 else 0,
            capabilities = listOf("digest-v2", "empty-value-hash", "expiry-metadata"),
            from = addr,
            nick = nick,
            entries = if (buckets.isEmpty()) emptyList() else store.bucketEntries(FINGERPRINT_BUCKETS, buckets),
        )

    /** Answers a summary request that arrived as a datagram. */
    private fun handleFingerprint(req: Fingerprint) {
        if (req.from.isEmpty()) return
        touchPeer(req.from)
        send(req.from, Kind.FINGERPRINT_REPLY, fingerprintReply())
    }

    /** One framed request/response round trip. Returns false when the stream path is unavailable. */
    private inline fun <reified T> exchangeStream(peer: String, kind: Byte, value: T): Boolean {
        val tr = synchronized(lock) { transport } ?: return false
        val conn = tr.dial(peer) ?: return false
        return try {
            val pkt = codec.encode(kind, value)
            writeFrame(conn.getOutputStream(), pkt)
            metrics.sent(kind, pkt.size)
            val frame = codec.decode(readFrame(conn.getInputStream()))
            metrics.received(frame.kind, frame.body.size)
            dispatch(frame.kind, String(frame.body))
            true
        } catch (e: Exception) {
            metrics.streamErrors.incrementAndGet()
            false
        } finally {
            try {
                conn.close()
            } catch (_: Exception) {
            }
        }
    }

    fun requestStateFrom(peer: String) {
        val req = StateRequest(from = addr)
        if (!exchangeStream(peer, Kind.STATE_REQUEST, req)) send(peer, Kind.STATE_REQUEST, req)
    }

    /**
     * Pulls the snapshots of a few random peers and merges them. One peer's
     * snapshot carries that peer's gaps; what several hold between them carries
     * far fewer, and merging is safe in any order. The pulls run at once, so a
     * peer that does not answer costs only its own timeout.
     */
    internal fun requestStateFromPeers() = kotlinx.coroutines.runBlocking {
        for (peer in peerAddrs().shuffled().take(STATE_SYNC_PEERS)) launch(Dispatchers.IO) { requestStateFrom(peer) }
    }

    private fun join() {
        registerWithBootstrap()
        discoverFromBootstrap()
        helloAllPeers()
        requestStateFromPeers()
    }

    private fun registerWithBootstrap() {
        val reg = BootstrapRegister(from = addr, nick = nick)
        for (seed in config.seeds) if (seed.isNotEmpty()) send(seed, Kind.BOOTSTRAP_REGISTER, reg)
    }

    /**
     * Asks the seeds for the roster: the stream path first (an unbounded roster),
     * then datagrams, whose reply arrives asynchronously — so an unreachable
     * rendezvous service can never stall startup.
     */
    private fun discoverFromBootstrap() {
        val req = BootstrapDiscover(from = addr)
        for (seed in config.seeds) {
            if (seed.isEmpty()) continue
            if (exchangeStream(seed, Kind.BOOTSTRAP_DISCOVER, req)) return
        }
        for (seed in config.seeds) if (seed.isNotEmpty()) send(seed, Kind.BOOTSTRAP_DISCOVER, req)
    }

    /**
     * Adopts the peers a bootstrap reported.
     *
     * Learning a peer here is announced like learning one any other way.
     * Eviction always announces a departure, so a roster entry adopted in
     * silence and never heard from produced a "left" for a node that had never
     * been seen to join — which reads as a node leaving twice.
     */
    private fun applyRoster(roster: BootstrapRoster) {
        if (roster.seenAt.isNotEmpty()) seenAt = roster.seenAt
        var learned = false
        for (p in roster.peers) {
            val isNew = addPeer(p.addr)
            if (p.nick.isNotEmpty()) setNick(p.addr, p.nick)
            if (isNew) {
                learned = true
                announceJoin(p.addr, nickOf(p.addr))
            }
        }
        if (!learned) return
        helloAllPeers()
        requestStateFromPeers()
    }

    // ---- loops ----------------------------------------------------------

    private suspend fun gossipLoop() {
        while (scope.isActive) {
            delay(config.gossipIntervalMs)
            val known = peerAddrs()
            if (known.isEmpty()) continue
            gossipTo(known.random())
        }
    }

    /**
     * One gossip round to a single peer: our membership view, then a digest.
     *
     * Reconciliation is piggybacked on the same tick — gossip already picked a
     * random peer, and the digest is what makes convergence a mechanism rather
     * than a hope.
     */
    fun gossipTo(target: String) {
        if (target.isEmpty()) return
        send(target, Kind.PEER_GOSSIP, PeerGossip(from = addr, nick = nick, id = nodeId, peers = gossipPeers()))
        antiEntropyRound(target)
        // And the same for chat, which has no digest of its own.
        pullChatGaps()
    }

    private suspend fun heartbeatLoop() {
        while (scope.isActive) {
            delay(config.heartbeatIntervalMs)
            registerWithBootstrap()
            if (peerAddrs().isEmpty()) discoverFromBootstrap()
            helloAllPeers()
            publishStatus()
        }
    }

    private suspend fun evictLoop() {
        while (scope.isActive) {
            delay(config.heartbeatIntervalMs)
            val now = System.currentTimeMillis()
            val stale = synchronized(lock) {
                // Strangers are heard too; their stamps go once they are no use.
                heardAtMs.entries.removeAll { it.key !in peers && now - it.value > config.evictThresholdMs }
                peers.values.filter { now - it.lastSeenMs > config.evictThresholdMs }
            }
            for (peer in stale) {
                removePeer(peer.addr)
                announceLeave(peer.addr, peer.nick)
            }
            pruneViews(now)
        }
    }

    private fun pruneViews(nowMs: Long) {
        val ttl = maxOf(60_000L, config.gossipIntervalMs * 6)
        val dropped = synchronized(lock) {
            val old = gossipViews.filterValues { nowMs - it.atMs > ttl }.keys
            old.forEach { gossipViews.remove(it) }
            old.isNotEmpty()
        }
        if (dropped) publishTopology()
    }

    private suspend fun sweepLoop() {
        while (scope.isActive) {
            delay(config.sweepIntervalMs)
            val expired = store.sweepExpired()
            if (expired > 0) {
                metrics.kvExpired.addAndGet(expired.toLong())
                logActivity("$expired key(s) expired")
                publishEntries()
            }
            if (config.tombstoneTtlSec > 0) {
                val gced = store.gcTombstones(config.tombstoneTtlSec)
                if (gced > 0) {
                    metrics.kvGced.addAndGet(gced.toLong())
                    logActivity("$gced tombstone(s) reclaimed")
                }
            }
            metrics.sample(System.currentTimeMillis())
            publishMetrics()
        }
    }

    // ---- persistence & publishing --------------------------------------

    /** Successful state-file writes so far (0 without a data file). */
    internal fun persistWrites(): Long = persister?.saves ?: 0

    fun persistenceHealth(): PersistenceHealth = persister?.health ?: PersistenceHealth(enabled = false)

    /**
     * Marks the state dirty and schedules one write [PERSIST_DEBOUNCE_MS] from
     * now; everything else that changes before then rides along.
     *
     * Every change used to rewrite the whole store and chat synchronously, on
     * whatever thread made it — usually the UDP reader. A state sync applies
     * entries one at a time, so N entries cost N full rewrites (O(N²) bytes),
     * and a 64-entry KV batch was 64 rewrites while the socket buffer filled
     * and heartbeats were dropped: peers evicted the node and it flapped in and
     * out of the cluster. Go coalesces the same way (its flushLoop, 250 ms).
     *
     * The trade is the same as Go's: a process killed outright can lose up to
     * one debounce interval of work, which anti-entropy recovers from any peer
     * that received it. [stop] and [flushPersistence] write synchronously.
     */
    private fun persist() {
        if (persister == null) return
        if (persistDirty.compareAndSet(false, true)) {
            scope.launch(Dispatchers.IO) {
                delay(PERSIST_DEBOUNCE_MS)
                flushPersistence()
            }
        }
    }

    /**
     * Writes pending state now, if there is any. Safe from any thread; a
     * concurrent scheduled flush finds nothing left to do.
     */
    fun flushPersistence() {
        synchronized(flushLock) {
            // Cleared before the snapshot is taken: a change that lands while
            // this write is in progress marks the state dirty again and
            // schedules its own write rather than being lost.
            // A save that failed is still owed, whether or not anything changed since.
            val owed = persister?.retryable == true
            if (!persistDirty.getAndSet(false) && !owed) return
            writeState()
            if (persister?.retryable == true) retryLater() else retryMs = PERSIST_RETRY_FIRST_MS
        }
    }

    /** A failed save is tried again, at twice the interval each time, until one lands. */
    private fun retryLater() {
        val wait = retryMs
        retryMs = (retryMs * 2).coerceAtMost(PERSIST_RETRY_LIMIT_MS)
        if (!retryScheduled.compareAndSet(false, true)) return
        scope.launch(Dispatchers.IO) {
            delay(wait)
            retryScheduled.set(false)
            if (persister?.retryable == true) flushPersistence()
        }
    }

    private fun writeState() {
        val p = persister ?: return
        val gen: Long
        val state: PersistState
        synchronized(lock) {
            persistGen++
            gen = persistGen
            val (clock, entries) = store.snapshotState()
            state = PersistState(
                nodeId = nodeId,
                clock = clock,
                entries = entries,
                chat = chatLog.toList(),
                chatSeq = chatSeq,
            )
        }
        p.save(gen, state)
    }

    private fun publishAll() {
        publishEntries()
        publishPeers()
        publishChat()
        publishStatus()
        publishMetrics()
    }

    private fun publishEntries() {
        _entries.value = store.entries()
        publishStatus()
    }

    private fun publishPeers() {
        _peerList.value = synchronized(lock) { peers.values.sortedBy { it.addr } }
        publishStatus()
        publishTopology()
    }

    private fun publishTopology() {
        val (self, view) = synchronized(lock) { peers.values.toList() to HashMap(gossipViews) }
        _topology.value = TopologyBuilder.build(
            selfAddr = addr,
            selfNick = nick,
            peers = self,
            views = view,
            nowMs = System.currentTimeMillis(),
        )
    }

    private fun publishChat() {
        _chat.value = synchronized(lock) { chatLog.toList() }
    }

    private fun publishMetrics() {
        _metricsFlow.value = metrics.snapshot()
    }

    private fun publishStatus() {
        _status.value = NodeStatus(
            addr = addr,
            nick = nick,
            nodeId = nodeId,
            cluster = config.cluster,
            peers = synchronized(lock) { peers.size },
            keys = store.size(),
            tombstones = store.tombstones(),
            uptimeSec = if (startedAtMs == 0L) 0 else (System.currentTimeMillis() - startedAtMs) / 1000,
            running = isRunning,
        )
    }

    fun history(key: String): List<HistoryEntry> = store.history(key)

    /**
     * Everything this node knows about itself, in one snapshot.
     *
     * Collected here rather than read field by field from the UI so a report is
     * internally consistent — peers, counters and topology all describe the same
     * instant.
     */
    fun diagnostics(): NodeDiagnostics {
        val tr = synchronized(lock) { transport }
        val snapshot = metrics.snapshot()
        val traffic = metrics.addrs().associateBy { it.addr }
        val selfAddr = normalizeAddr(addr)
        val peerRows: List<PeerDiagnostics>
        val known: Set<String>
        val rendezvous: Set<String>
        synchronized(lock) {
            peerRows = peers.values.sortedBy { it.addr }.map { peer ->
                val key = normalizeAddr(peer.addr)
                val t = traffic[key]
                val view = gossipViews[key]
                PeerDiagnostics(
                    addr = peer.addr,
                    nick = peer.nick,
                    firstSeenMs = peer.firstSeenMs,
                    lastSeenMs = peer.lastSeenMs,
                    packetsOut = t?.packetsOut ?: 0,
                    packetsIn = t?.packetsIn ?: 0,
                    bytesOut = t?.bytesOut ?: 0,
                    bytesIn = t?.bytesIn ?: 0,
                    rejected = t?.rejected ?: 0,
                    sendErrors = t?.sendErrors ?: 0,
                    advertisedPeers = view?.peers?.size ?: -1,
                    lastGossipMs = view?.atMs ?: 0,
                )
            }
            known = peers.keys.map { normalizeAddr(it) }.toSet()
            rendezvous = rendezvousAddrs.toSet()
        }
        // An address that sends us packets while being no peer of ours is worth
        // showing: it is what a NAT, a stale peer or a wrong advertise host looks
        // like from this side. A rendezvous service is none of those — it answers
        // with a roster and is never a peer — so it is excluded rather than
        // reported as an anomaly on every healthy node that uses one.
        // One packet from an address that then went quiet — a peer evicted a
        // moment before its last gossip landed, or a node that simply left —
        // is not a misconfiguration. A misconfigured node talks continuously,
        // so it stays on the list; a departure ages off it instead of becoming
        // a permanent anomaly.
        val strangerCutoff = System.currentTimeMillis() - STRANGER_QUIET_WINDOW_MS
        val strangers = traffic.values
            .filter {
                it.addr != selfAddr && it.addr !in known && it.addr !in rendezvous &&
                    (it.packetsIn > 0 || it.rejected > 0) && it.lastInMs >= strangerCutoff
            }
            .map {
                PeerDiagnostics(
                    addr = it.addr,
                    known = false,
                    packetsIn = it.packetsIn,
                    packetsOut = it.packetsOut,
                    bytesIn = it.bytesIn,
                    bytesOut = it.bytesOut,
                    rejected = it.rejected,
                    sendErrors = it.sendErrors,
                )
            }
            .sortedBy { it.addr }

        val current = synchronized(lock) { peers.keys.toSet() }
        return NodeDiagnostics(
            replicationWarnings = peerLimits.toSortedMap().filter { (a, l) -> a in current && (l.maxValueBytes != config.limits.maxValueBytes || l.maxKeys != config.limits.maxKeys) }.map { (addr,l) -> "$addr: max_value_bytes=${l.maxValueBytes}, max_keys=${l.maxKeys}; unequal limits can prevent convergence" },
            addr = addr,
            nick = nick,
            nodeId = nodeId,
            cluster = config.cluster,
            keyFingerprint = Codec.keyFingerprint(config.psk, config.cluster),
            pskSet = config.psk.isNotEmpty(),
            configuredPort = config.port,
            boundPort = tr?.port ?: 0,
            streamListener = tr?.streamsAvailable ?: false,
            advertiseHost = config.advertiseHost,
            localIpv4 = localIpv4(),
            advertiseMismatch = advertiseMismatch(),
            dataFile = dataFile?.path ?: "",
            loadError = persister?.loadError ?: "",
            persistence = persister?.health ?: PersistenceHealth(enabled = false),
            running = tr != null,
            startedAtMs = startedAtMs,
            uptimeSec = if (startedAtMs == 0L) 0 else (System.currentTimeMillis() - startedAtMs) / 1000,
            gossipIntervalMs = config.gossipIntervalMs,
            heartbeatIntervalMs = config.heartbeatIntervalMs,
            evictThresholdMs = config.evictThresholdMs,
            sweepIntervalMs = config.sweepIntervalMs,
            tombstoneTtlSec = config.tombstoneTtlSec,
            seeds = config.seeds,
            peers = peerRows,
            strangers = strangers,
            chatGaps = chatGapStats(),
            idConflicts = idConflicts(),
            impostors = impostors(),
            store = store.stats().copy(digestCursor = sweepSummary()),
            metrics = snapshot,
            topology = _topology.value,
            chatLines = synchronized(lock) { chatLog.size },
            activityLines = synchronized(lock) { activityLog.size },
        )
    }

    companion object {
        fun validPeerAddr(addr: String): Boolean {
            val i = addr.lastIndexOf(':')
            if (i < 0) return false
            val host = addr.substring(0, i)
            val port = addr.substring(i + 1).toIntOrNull() ?: return false
            if (port !in 1..65535) return false
            // An IPv6 literal must be bracketed, as Go's net.SplitHostPort
            // insists: "2a00::1:3137" has no single reading, and a Go peer
            // refuses it, so a node advertising it is unreachable to them.
            if (host.contains(':') && !(host.startsWith("[") && host.endsWith("]"))) return false
            // An empty host is allowed: it is what a node bound to the wildcard
            // address advertises, and it resolves to the loopback interface.
            return host.none { it.isWhitespace() }
        }

        /** "host:port", bracketing an IPv6 literal the way every peer parses it. */
        fun joinHostPort(host: String, port: Int): String =
            if (host.contains(':') && !host.startsWith("[")) "[$host]:$port" else "$host:$port"

        /** Canonicalises an address so a node recognises the aliases of its own. */
        fun normalizeAddr(addr: String): String {
            val i = addr.lastIndexOf(':')
            if (i < 0) return addr
            val host = addr.substring(0, i)
            val port = addr.substring(i + 1)
            val canonical = when (host) {
                "", "0.0.0.0", "localhost", "::", "[::]" -> "127.0.0.1"
                else -> host
            }
            return "$canonical:$port"
        }

        /** The host half of an `addr:port`, or "" when there is no port to strip. */
        fun hostOf(addr: String): String {
            val i = addr.lastIndexOf(':')
            if (i < 0) return ""
            return addr.substring(0, i).removePrefix("[").removeSuffix("]")
        }

        /**
         * Whether an advertised host and an observed one name the same place.
         *
         * A wildcard advertises nothing in particular, which is exactly the case
         * this exists for: whatever the rendezvous saw, the node is not telling
         * peers to use it. A literal that simply differs is a mismatch. A name is
         * resolved rather than called wrong, because a node deliberately
         * advertising a hostname peers can resolve is doing the right thing and
         * flagging it would train people to ignore this.
         */
        fun sameHost(advertised: String, observed: String): Boolean {
            if (advertised.isEmpty() || advertised == "0.0.0.0" || advertised == "::") return false
            if (advertised.equals(observed, ignoreCase = true)) return true
            // A literal that is not equal is a genuine mismatch; only a name is
            // worth a lookup.
            if (advertised.all { it.isDigit() || it == '.' }) return false
            if (advertised.contains(':')) return false // an IPv6 literal
            return try {
                InetAddress.getAllByName(advertised).any {
                    it.hostAddress.equals(observed, ignoreCase = true)
                }
            } catch (e: Exception) {
                false
            }
        }

        /** The first non-loopback IPv4 address, which is what peers on the LAN can reach. */
        fun localIpv4(): String {
            return try {
                NetworkInterface.getNetworkInterfaces().toList()
                    .filter { it.isUp && !it.isLoopback }
                    .flatMap { it.inetAddresses.toList() }
                    .filterIsInstance<Inet4Address>()
                    .firstOrNull()
                    ?.hostAddress ?: "127.0.0.1"
            } catch (e: Exception) {
                "127.0.0.1"
            }
        }

        fun split2(s: String): Pair<String, String> {
            val trimmed = s.trim()
            val i = trimmed.indexOfFirst { it == ' ' || it == '\t' }
            return if (i < 0) trimmed to "" else trimmed.substring(0, i) to trimmed.substring(i + 1).trim()
        }

        /**
         * Renders a key or a value for a one-line activity entry.
         *
         * A key and a value are both arbitrary UTF-8, and a newline in either
         * one breaks the line in two in every pane that shows it, so one entry
         * reads as two. This was only ever applied to the value, and only the
         * length half of it.
         */
        fun preview(value: String): String {
            val v = value.replace("\n", " ⏎ ").replace("\r", "").replace("\t", " ")
            return if (v.length > 40) v.take(37) + "..." else v
        }
    }
}
