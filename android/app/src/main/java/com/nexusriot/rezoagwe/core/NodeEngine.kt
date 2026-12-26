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
import com.nexusriot.rezoagwe.proto.Confirm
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
import com.nexusriot.rezoagwe.proto.MAX_CHAT_HISTORY
import com.nexusriot.rezoagwe.proto.MAX_CHAT_PULL
import com.nexusriot.rezoagwe.proto.STATE_CHUNK_BYTES
import com.nexusriot.rezoagwe.proto.STATE_CHUNK_ENTRIES
import com.nexusriot.rezoagwe.proto.PeerGossip
import com.nexusriot.rezoagwe.proto.PullRequest
import com.nexusriot.rezoagwe.proto.StateRequest
import com.nexusriot.rezoagwe.proto.StateResponse
import com.nexusriot.rezoagwe.proto.CAP_CONFIRM
import com.nexusriot.rezoagwe.proto.CAP_HISTORY
import com.nexusriot.rezoagwe.proto.CAP_KEYS
import com.nexusriot.rezoagwe.proto.CAP_MAPS
import com.nexusriot.rezoagwe.proto.CAP_PRIVATE
import com.nexusriot.rezoagwe.proto.CAP_RULES
import com.nexusriot.rezoagwe.proto.CAP_SEALED
import com.nexusriot.rezoagwe.proto.CAP_SIGNED
import com.nexusriot.rezoagwe.proto.CAP_TREE
import com.nexusriot.rezoagwe.proto.Identity
import com.nexusriot.rezoagwe.proto.Invitation
import com.nexusriot.rezoagwe.proto.Join
import com.nexusriot.rezoagwe.proto.KeyState
import com.nexusriot.rezoagwe.proto.Keys
import com.nexusriot.rezoagwe.proto.MemberRecord
import com.nexusriot.rezoagwe.proto.Members
import com.nexusriot.rezoagwe.proto.Qr
import com.nexusriot.rezoagwe.proto.Rendezvous
import com.nexusriot.rezoagwe.proto.Role
import com.nexusriot.rezoagwe.proto.Frame
import com.nexusriot.rezoagwe.proto.describeValue
import com.nexusriot.rezoagwe.proto.TreeDigest
import com.nexusriot.rezoagwe.proto.Typed
import com.nexusriot.rezoagwe.proto.Version
import com.nexusriot.rezoagwe.proto.WireJson
import com.nexusriot.rezoagwe.proto.PrivateRule
import com.nexusriot.rezoagwe.proto.WriteRule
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
import kotlinx.coroutines.channels.BufferOverflow
import kotlinx.coroutines.flow.MutableSharedFlow
import kotlinx.coroutines.flow.MutableStateFlow
import kotlinx.coroutines.flow.SharedFlow
import kotlinx.coroutines.flow.StateFlow
import kotlinx.coroutines.flow.asSharedFlow
import kotlinx.coroutines.flow.asStateFlow
import kotlinx.coroutines.isActive
import kotlinx.coroutines.launch
import kotlinx.coroutines.withTimeoutOrNull
import kotlinx.serialization.Serializable
import kotlinx.serialization.encodeToString
import kotlinx.serialization.decodeFromString


/** How long a change waits for others to share its state-file write; Go's 250 ms flush. */
internal const val PERSIST_DEBOUNCE_MS = 250L
private const val ACTIVITY_RING = 300

/** The most lines the /search command shows. */
private const val SEARCH_LINES = 20
/** How many peers a joining node pulls state from. Go's stateSyncPeers. */
private const val STATE_SYNC_PEERS = 3

/** How long a joiner waits for one peer's answer before it also asks the next. */
private const val STATE_SYNC_STAGGER_MS = 2_000L

/** One answer in a tree exchange carries at most this many nodes, and lists at most this many entries beyond its first leaf. */
private const val TREE_MAX_NODES = 512
private const val TREE_MAX_ENTRIES = 1024

/** A failed save is retried after this long, doubling up to the limit. */
private const val PERSIST_RETRY_FIRST_MS = 1_000L
private const val PERSIST_RETRY_LIMIT_MS = 60_000L

/** How long a peer may take nothing of a frame before the connection is given up. */
private const val STREAM_STALL_MS = 10_000L

private const val STATE_SYNC_CHAT_LINES = 200

/** Entries in a state response that has to fit one datagram. The stream path has no such limit. */
private const val DATAGRAM_SYNC_LIMIT = 200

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

data class NodeConfig(
    val advertiseHost: String = "",
    val port: Int = 3137,
    val nick: String = "anon",
    val seeds: List<String> = emptyList(),
    val psk: String = "",
    val cluster: String = Codec.DEFAULT_CLUSTER,
    /** Other keys whose packets are accepted, while the cluster changes to a new one. */
    val acceptPsks: List<String> = emptyList(),
    /** Also talks to nodes from before encryption. */
    val allowUnencrypted: Boolean = false,
    /** Member ids whose decisions about members count, or [MemberList.SELF]. Without any, whoever has the psk belongs. */
    val admins: List<String> = emptyList(),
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
    /** The most bytes a second anti-entropy may send, all peers together, 0 for no limit. */
    val repairRate: Int = 0,
    /** Lines of chat to keep, 0 for only the recent ones. */
    val chatHistory: Int = 0,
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

/** How far another node's clock may be ahead when it says that a value has expired. */
private const val EXPIRY_SLACK_SEC = 60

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
    private val vault: Vault = Vault(),
) {
    var config: NodeConfig = config
        private set

    private val persister = dataFile?.let { Persister(it, config.durability, vault) }
    /** Why the stored state cannot be opened, or "". Until it is, this node does not start. */
    val locked: String get() = persister?.locked.orEmpty().ifEmpty { membersLocked }
    private var membersLocked = ""

    /** Why the administrators in the settings cannot be used, or "". */
    private var membersError = ""

    /** This node's own key, and who belongs to the cluster. */
    val members: MemberList
    private val persistDirty = java.util.concurrent.atomic.AtomicBoolean(false)
    private val flushLock = Any()
    // A list is taken and published under one lock. Published after it is released,
    // one taken earlier could be shown last, and stay until something else changed.
    private val entriesLock = Any()
    private val retryScheduled = java.util.concurrent.atomic.AtomicBoolean(false)
    private var retryMs = PERSIST_RETRY_FIRST_MS
    /** The member list each peer goes by, "" for one that checks nobody. */
    internal val peerLists = java.util.concurrent.ConcurrentHashMap<String, String>()
    /** What each peer said it understands; nothing for one that has not greeted yet. */
    internal val peerCaps = java.util.concurrent.ConcurrentHashMap<String, Set<String>>()
    private val peerLimits = java.util.concurrent.ConcurrentHashMap<String, com.nexusriot.rezoagwe.proto.StoreLimits>()
    val nodeId: String
    val store: KvStore
    val metrics = Metrics()

    /** What somebody may want to be told of; see [Notices]. */
    private val _notices = MutableSharedFlow<Notice>(extraBufferCapacity = 256, onBufferOverflow = BufferOverflow.DROP_OLDEST)
    val notices: SharedFlow<Notice> = _notices.asSharedFlow()

    /** Whether it started with nothing. What it is given first is no news then. */
    private val newcomer: Boolean

    private val repairs = RepairQueues(scope, config.repairRate, object : RepairQueues.Host {
        override fun entry(key: String) = provable(store.updatesFor(listOf(key))).firstOrNull()
        override fun largestValue(peer: String) = peerLimits[peer]?.maxValueBytes ?: 0
        override fun isPeer(addr: String) = synchronized(lock) { peers.containsKey(addr) }

        // Typed values travel under a kind of their own; see [Kind.TYPED].
        override fun encode(addr: String, updates: List<KVUpdate>, typed: Boolean) =
            framesFor(addr, codec.message(repairKind(typed), KVBatch(updates))).firstOrNull()
        override fun send(addr: String, pkt: ByteArray, typed: Boolean, connected: (Socket) -> Unit): RepairSend {
            var refused = true
            val sent = sendPacket(addr, repairKind(typed), pkt) { refused = false; connected(it) }
            return if (sent) RepairSend.SENT else if (refused && pkt.size > MAX_DATAGRAM_PAYLOAD) RepairSend.REFUSED else RepairSend.FAILED
        }
        override fun deferred(addr: String, count: Int) {
            metrics.aeDeferred.addAndGet(count.toLong())
            logActivity("repair queue for ${nickOf(addr).ifEmpty { addr }} is full; $count left for a later round")
        }
        override fun sent(bytes: Int) { metrics.repairBytes.addAndGet(bytes.toLong()) }
        private fun repairKind(typed: Boolean) = if (typed) Kind.TYPED else Kind.KV_BATCH
    })

    internal val codec: Codec

    /** Told when the pre-shared key was changed. */
    @Volatile var onKeys: (KeySet) -> Unit = {}

    /** The number of the key change this node goes by, 0 before any. */
    @Volatile private var keySeq = 0L
    private val keyLock = Any()

    /** Why the rendezvous that answered last gave no list of nodes, or "". */
    @Volatile private var rosterRefused = ""

    /** Derives the keys now rather than when they are first needed. */
    fun prepareKeys() {
        codec.fingerprint
        publishMembers()
    }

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
    private val talk = ChatHistory(dataFile?.let(ChatHistory::fileFor), config.chatHistory, vault, config.durability == "journal-sync")
    /** Why some of the older chat could not be read, or "". */
    private var chatError = ""
    /** This node's own broadcast counter; [chatGaps] follows everyone else's. */
    private var chatSeq = 0L
    /** Whether [chatSeq] has had its [freshStart]. */
    private var chatSkipped = false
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

    private val _membersFlow = MutableStateFlow(MemberOverview())
    val membersFlow: StateFlow<MemberOverview> = _membersFlow.asStateFlow()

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
        newcomer = saved == null
        // Identity is persisted, not derived from the address: a phone changes
        // networks constantly, and its writes have to keep sorting consistently.
        nodeId = saved?.nodeId?.takeIf { it.isNotEmpty() } ?: UUID.randomUUID().toString()
        members = openMembers()
        codec = Codec(
            config.psk, config.cluster, config.acceptPsks, config.allowUnencrypted,
            identity = members.self, alwaysSign = members.managed,
        )
        useKeys()
        store = KvStore(nodeId)
        store.setSigner { members.self.signValue(config.cluster, it) }
        store.setLimits(config.limits)
        store.privacy = members
        store.textOnly = config.allowUnencrypted
        val writer = dataFile?.takeIf { locked.isEmpty() }?.let { WriterFile.take(it, saved) }.orEmpty()
        // With no state there is a new identity, and nothing published under it.
        val behind = !saved?.nodeId.isNullOrEmpty() && writer.isEmpty()
        store.setWriter(writer.ifEmpty { WriterFile.newId() }, behind)
        if (saved != null) {
            store.loadState(saved.clock, saved.entries)
            rulesChanged()
            chatSeq = saved.chatSeq
            if (behind) {
                // At once rather than with the next line, so that heartbeats give
                // the peers the new run's start and its first line can be missed.
                chatSeq = freshStart(chatSeq)
                chatSkipped = true
            }
        }
        if (locked.isEmpty()) {
            chatError = talk.open(saved?.chat.orEmpty())
            persister?.also = talk::save
        }
        // The log on disk knows how far each author had got. Without this the
        // tracker starts blank and anything said while this node was down is
        // lost in silence.
        chatGaps.seed(talk.filter { true })
        store.setOnChange(::persist)
        // A new identity is written at once rather than debounced: until it is
        // on disk, a crash would mint yet another one.
        // So is a state that is not stored the way it should be from now on.
        if (saved == null || saved.nodeId != nodeId || persister?.rewrite == true || talk.owed) {
            persistDirty.set(true)
            flushPersistence()
        }
        publishAll()
    }

    /**
     * Loads this node's key and the member list. Without them it does not start:
     * a mistyped administrator must not mean that nobody is checked.
     */
    private fun openMembers(): MemberList {
        try {
            if (locked.isEmpty()) {
                val list = MemberList(dataFile?.let(MemberList::fileFor), vault, config.cluster, config.admins, nodeId, config.nick, psk = config.psk)
                require(!list.managed || !config.allowUnencrypted) {
                    "Administrators and \"Allow nodes that do not encrypt yet\" exclude each other: such nodes cannot prove who they are"
                }
                return list
            }
        } catch (e: LockedException) {
            membersLocked = e.message!!
        } catch (e: Exception) {
            membersError = e.message ?: e.javaClass.simpleName
        }
        return MemberList(cluster = config.cluster, node = nodeId, nick = config.nick, psk = config.psk)
    }

    fun start() {
        synchronized(lock) {
            if (transport != null) return
            // Starting empty would throw away a state that is perfectly good, for want of a key.
            if (locked.isNotEmpty()) throw LockedException(locked)
            check(membersError.isEmpty()) { membersError }
            // Left by a stop in this same process; from here on it could go stale.
            dataFile?.let { WriterFile.take(it, null) }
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
            saveLast()
            return
        }
        // Announce first: peers drop us at once instead of waiting out the
        // eviction timeout.
        broadcast(Kind.GOODBYE, Goodbye(from = addr, nick = nick))
        members.keepContacts(gossipPeers())
        jobs.forEach { it.cancel() }
        jobs.clear()
        repairs.cancelAll()
        tr.close()
        saveLast()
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

    /** The save a shutdown waits for, and with it the word to the next start that nothing is missing. */
    private fun saveLast() {
        if (persister == null) return
        members.flush()
        // The clock also moves on updates that change nothing, which save nothing.
        persistDirty.set(true)
        flushPersistence()
        val health = persistenceHealth()
        if (health.pending || health.error.isNotEmpty()) return
        try {
            store.writerFile()?.copy(chatSeq = synchronized(lock) { chatSeq })?.leave(dataFile!!)
        } catch (e: java.io.IOException) {
            logActivity("writer id not kept: ${e.message}")
        }
    }

    val isRunning: Boolean get() = synchronized(lock) { transport != null }

    // ---- outbound -------------------------------------------------------

    private inline fun <reified T : Any> send(addr: String, kind: Byte, value: T) {
        sendMessage(addr, codec.message(kind, value))
    }

    /** A message as an address gets it, which is not at all when no member was heard there. */
    private fun framesFor(addr: String, msg: Codec.Message): List<ByteArray> =
        if (maySend(addr, msg.kind)) msg.frames(normalizeAddr(addr)) else emptyList()

    /** Sends a message in the form, or forms, the peer understands. */
    private fun sendMessage(addr: String, msg: Codec.Message) {
        val frames = try {
            framesFor(addr, msg)
        } catch (e: Exception) {
            metrics.sendFailed(normalizeAddr(addr), e)
            return
        }
        for (pkt in frames) sendPacket(addr, msg.kind, pkt)
    }

    /**
     * The half of [send] that works on an already-encoded frame, so a broadcast can
     * encode once. Reports whether the frame left, and hands over the connection if
     * it needed one and got it.
     */
    fun sendPacket(addr: String, kind: Byte, pkt: ByteArray, connected: (Socket) -> Unit = {}): Boolean {
        val tr = synchronized(lock) { transport } ?: return false
        try {
            tr.send(addr, pkt)
            metrics.sent(kind, pkt.size)
            metrics.sentTo(normalizeAddr(addr), pkt.size)
            return true
        } catch (e: Exception) {
            // Too big for a datagram is not a network failure: the stream path
            // carries the identical authenticated frame, and the peer
            // dispatches it exactly as it would a datagram. Without this an
            // entry larger than a packet is counted as a send error and
            // dropped on every gossip tick, so the cluster stays divergent for
            // as long as the key lives — and anti-entropy, whose whole job is
            // to repair that, is the very thing retrying the send that cannot
            // work.
            if (e is PacketTooLargeException && sendStream(addr, kind, pkt, connected)) return true
            // The reason matters: "3 send errors" reads as a flaky network, but the
            // cause can equally be this process (a datagram sent from the UI thread
            // throws NetworkOnMainThreadException). Record the class and message so
            // the diagnostics can tell those apart.
            metrics.sendFailed(normalizeAddr(addr), e)
            return false
        }
    }

    /**
     * Delivers one already-encoded frame over a stream, reporting whether the
     * peer took it.
     *
     * One-way: unlike [roundTrip] there is no reply to wait for, so the
     * connection closes as soon as the frame is written.
     */
    fun sendStream(addr: String, kind: Byte, pkt: ByteArray, connected: (Socket) -> Unit = {}): Boolean {
        val tr = synchronized(lock) { transport } ?: return false
        if (!tr.streamsAvailable) return false
        val conn = tr.dial(addr) ?: return false
        connected(conn)
        return try {
            writeAll(conn, pkt)
            metrics.sent(kind, pkt.size)
            metrics.sentTo(normalizeAddr(addr), pkt.size)
            true
        } catch (e: Exception) {
            metrics.streamErrors.incrementAndGet()
            false
        } finally {
            runCatching { conn.close() }
        }
    }

    /**
     * Writes a frame. A socket's own timeout covers reading only, and a peer that
     * stops reading would block the write for as long as it stays connected.
     */
    private fun writeAll(conn: Socket, pkt: ByteArray) {
        val written = java.util.concurrent.atomic.AtomicLong()
        val watchdog = scope.launch(Dispatchers.IO) {
            var before = -1L
            while (written.get() != before) {
                before = written.get()
                delay(STREAM_STALL_MS)
            }
            runCatching { conn.close() }
        }
        try {
            val out = conn.getOutputStream()
            writeFrame(object : java.io.OutputStream() {
                override fun write(b: Int) = out.write(b)
                override fun write(b: ByteArray, off: Int, len: Int) {
                    var at = off
                    while (at < off + len) {
                        val n = minOf(64 * 1024, off + len - at)
                        out.write(b, at, n)
                        at += n
                        written.addAndGet(n.toLong())
                    }
                }
            }, pkt)
        } finally {
            watchdog.cancel()
        }
    }

    private inline fun <reified T : Any> broadcast(kind: Byte, value: T) {
        val peers = peerAddrs()
        // A packet that has to travel by stream costs a TCP dial per peer, and
        // an unreachable peer costs the whole dial timeout. Taken in turn, a
        // handful of dead peers would block the caller for as long as it takes
        // every one of them to time out, so an oversized packet fans out at
        // once and the wait is one timeout instead of N. Datagrams stay in
        // line: they never block, and a thread apiece would be churn for
        // nothing.
        val msg = codec.message(kind, value)
        if ((runCatching { msg.size }.getOrNull() ?: 0) > MAX_DATAGRAM_PAYLOAD) {
            peers.map { peer -> thread(isDaemon = true) { sendMessage(peer, msg) } }
                .forEach { it.join() }
            return
        }
        for (peer in peers) sendMessage(peer, msg)
    }

    internal fun peerAddrs(): List<String> = synchronized(lock) { peers.keys.toList() }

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

    private fun helloMessage() = Hello(from = addr, nick = nick, id = nodeId, chatSeq = chatSeq, limits = com.nexusriot.rezoagwe.proto.StoreLimits(config.limits.maxValueBytes, config.limits.maxKeys), caps = listOf(CAP_TREE, CAP_SEALED, CAP_SIGNED, CAP_HISTORY, CAP_CONFIRM, CAP_MAPS, CAP_RULES, CAP_KEYS, CAP_PRIVATE), members = members.hash, rules = members.ruleHash, privates = members.privateHash, session = codec.sessionKey(), key = keyState())

    /** Changes the storage limits of a running node, and tells the peers, who warn when limits differ. */
    fun setRepairRate(rate: Int) {
        config = config.copy(repairRate = rate)
        repairs.setRate(rate)
    }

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

    internal fun helloAllPeers() = broadcast(Kind.HELLO, helloMessage())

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
            repairs.cancel(peerAddr)
            peerCaps.remove(peerAddr)
            peerLists.remove(peerAddr)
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
        writeRefusal(key) ?: store.admit(key, value) ?: if (store.wrongType(key)) Refusal.WRONG_TYPE else null

    /** Why every other node would refuse what is written here, to one key or to any at all, or null. */
    fun writeRefusal(key: String? = null): Refusal? = when {
        membersError.isEmpty() && members.writable ->
            if (key == null || members.mayChange(key, members.self.member)) null else Refusal.RULED_OUT
        members.selfRole == Role.READER -> Refusal.READ_ONLY_MEMBER
        members.selfRole == Role.REMOVED -> Refusal.REMOVED_MEMBER
        else -> Refusal.NOT_APPROVED
    }

    /** [Refusal.explain], naming those a write rule does let change the key. */
    fun explain(refusal: Refusal, key: String): String {
        val rule = if (refusal == Refusal.RULED_OUT) members.ruleFor(key) else null
        return rule?.let {
            "this node may not write here: only ${members.writersOf(it)} may change ${RuleView.describePrefix(preview(it.prefix))}"
        } ?: refusal.explain()
    }

    private fun write(key: String, value: String, ttlSeconds: Long, expect: Version?): KVUpdate? {
        if (writeRefusal(key) != null) return null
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
        if (members.managed && u.version.node != nodeId) {
            // Out of an import: passed on, not written here.
            broadcast(if (u.type.isEmpty()) Kind.KV_BATCH else Kind.TYPED, KVBatch(listOf(u)))
            return
        }
        if (u.type.isEmpty()) broadcast(Kind.KV, u) else broadcast(Kind.TYPED, KVBatch(listOf(u)))
    }

    /** What an operation on a counter or a set left behind: the entry as it now reads, or why it was refused. */
    data class Operated(val entry: Entry?, val refusal: Refusal?)

    /** Adds [delta] to a counter, creating it at zero. Concurrent increments on other nodes all count. */
    fun increment(key: String, delta: Long = 1): Operated = operated(key) { store.increment(key, delta) }

    /** Adds an element to a set, creating it empty. */
    fun addElement(key: String, element: String): Operated = operated(key) { store.addElement(key, element) }

    /** Removes an element from a set; an add on another node that this one has not seen survives. */
    fun removeElement(key: String, element: String): Operated = operated(key) { store.removeElement(key, element) }

    /**
     * Gives one field of a map a value, creating the map. Fields set elsewhere at
     * the same time stay; of two values for the same field one wins.
     */
    fun setField(key: String, name: String, value: String): Operated {
        if (peerAddrs().any { peerCaps[it]?.contains(CAP_MAPS) == false }) return Operated(store.entry(key), Refusal.NO_MAPS)
        return operated(key) { store.setField(key, name, value) }
    }

    /** Removes one field of a map. Removing one that is not there is not an error. */
    fun removeField(key: String, name: String): Operated = operated(key) { store.removeField(key, name) }

    /**
     * Has peers save what this node holds for a key, and says which did; null when
     * it holds nothing. [copies] is how many have to, 0 for all, and [synced] asks
     * for copies that survive a power cut. Blocking, for up to [timeoutMs].
     */
    fun confirm(key: String, copies: Int = 0, synced: Boolean = false, timeoutMs: Long = CONFIRM_TIMEOUT_MS): Confirmation? =
        store.updatesFor(listOf(key)).firstOrNull()?.let { confirm(it, copies, synced, timeoutMs) }

    internal fun confirmMessage(u: KVUpdate) = codec.message(Kind.CONFIRM, Confirm(addr, u))

    internal val syncs: Boolean get() = persister?.syncs == true

    /** Applies an update another node wants confirmed. */
    internal fun take(u: KVUpdate) {
        if (applyRemote(u)) publishEntries()
    }

    /** Saves what is held now. Returns "", what went wrong, or null when nothing is ever saved. */
    internal fun saveNow(): String? {
        val p = persister ?: return null
        flushPersistence() // also waits for a save that is under way
        return p.health.run { if (pending || error.isNotEmpty()) error.ifEmpty { "the save did not finish" } else "" }
    }

    private fun operated(key: String, operation: () -> KvStore.Operation): Operated {
        writeRefusal(key)?.let { return Operated(store.entry(key), it) }
        val op = operation()
        val entry = store.entry(key)
        op.update?.let { published(it) }
        return Operated(entry, op.refusal)
    }

    fun delete(key: String): KVUpdate? = remove(key, null)

    fun compareAndDelete(key: String, expect: Version): KVUpdate? = remove(key, expect)

    private fun remove(key: String, expect: Version?): KVUpdate? {
        if (writeRefusal(key) != null) return null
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
        writeRefusal()?.let { error(it.explain()) }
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
                val ruledOut = writeRefusal(u.key)
                if (ruledOut != null) {
                    refuse(u.key, explain(ruledOut, u.key))
                    continue
                }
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
                // One from another cluster was signed for that one.
                val foreign = file.cluster != config.cluster
                val update = if (foreign) u.copy(by = "", sig = "", was = "") else u
                val outcome = merge(update)
                if (outcome.applied) {
                    applied++
                    replicate(update)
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

    // ---- restore ---------------------------------------------------------

    /** Everything held, tombstones included, for comparing with a backup. */
    internal fun restorable(): List<KVUpdate> = store.updates()

    /**
     * The counter a restored version must exceed for reachable peers to take
     * it. Blocking, like [checkConsistency].
     */
    internal fun restoreFloor(): Long {
        val before = checkConsistency()
        // A peer's clock is its own claim; one at the protocol maximum would
        // leave no version to write.
        return before.peers.filter { it.reachable && it.clock < MAX_VERSION_COUNTER }
            .fold(before.clock) { floor, p -> maxOf(floor, p.clock) }
    }

    /** Writes one key of a backup, if it still reads as it did in the preview, and replicates it. */
    internal fun restore(item: RestoreItem, floor: Long): RestoreOutcome {
        writeRefusal(item.key)?.let { return RestoreOutcome(item.key, RestoreStatus.REFUSED, error = explain(it, item.key)) }
        val to = item.desired
        val opt = WriteOptions(
            expiresAt = to.expiresAt, type = to.type, replace = true, unchanged = Unchanged(item.current), after = floor,
        )
        val update = if (to.deleted) store.remove(item.key, WriteOptions(unchanged = opt.unchanged, after = floor))
        else store.write(item.key, to.value, opt)
        if (update == null) {
            if (store.updatesFor(listOf(item.key)).firstOrNull() != item.current) {
                return RestoreOutcome(item.key, RestoreStatus.CHANGED, error = "the key changed since the preview")
            }
            val why = if (to.deleted) null else store.admit(item.key, to.value)
            return RestoreOutcome(item.key, RestoreStatus.REFUSED, error = why?.explain() ?: "the store refused it")
        }
        metrics.kvLocalWrites.incrementAndGet()
        // The list is published once, at the end: rebuilding it for every key
        // would cost the square of a large restore.
        replicate(update)
        return RestoreOutcome(item.key, RestoreStatus.WRITTEN, version = formatVersion(update.version))
    }

    internal fun restoreEnded(what: String) {
        logActivity(what)
        publishEntries()
    }

    /** Why an unconditional write just returned null. */
    private fun whyRefused(key: String, value: String): String =
        admit(key, value)?.let { explain(it, key) } ?: "the version counter is exhausted"

    // ---- chat -----------------------------------------------------------

    fun sendChat(text: String) = sendChatMessage(text, action = false)

    fun sendAction(text: String) = sendChatMessage(text, action = true)

    /**
     * Looks through lines a peer holds for one of this node's own that it does
     * not know it said, and starts a new run of numbers if there is one. Once is
     * enough, and two nodes sharing an identity would never stop.
     */
    private fun checkChatSeq(entries: List<ChatEntry>) = synchronized(lock) {
        for (e in entries) {
            if (e.node != nodeId || e.seq <= chatSeq || chatSkipped) continue
            chatSeq = freshStart(minOf(e.seq, MAX_VERSION_COUNTER))
            chatSkipped = true
        }
    }

    private fun sendChatMessage(text: String, action: Boolean) {
        val ts = System.currentTimeMillis() / 1000
        val seq = synchronized(lock) { ++chatSeq }
        // The sequence goes into the log as well as onto the wire: this node is
        // the only one that can answer a pull for its own seq 7, and it answers
        // it out of here.
        val line = members.self.signChat(ChatMessage(
            sender = addr, nick = nick, text = text, ts = ts,
            action = action, seq = seq, node = nodeId,
        ))
        appendChat(
            ChatEntry(
                ts = ts,
                sender = line.sender,
                nick = line.nick,
                text = text,
                kind = if (action) ChatKind.ACTION else ChatKind.MESSAGE,
                seq = seq,
                node = nodeId,
                key = line.key,
                sig = line.sig,
            )
        )
        broadcast(Kind.CHAT, line)
    }

    /**
     * Asks each author for the lines of its own that never arrived.
     *
     * Rides the gossip tick rather than firing on the gap itself: a missing
     * sequence is most often a reordering that resolves within milliseconds,
     * and asking immediately would turn every reorder into a round trip.
     */
    fun pullChatGaps() {
        val (plans, lost) = chatGaps.pullPlans(
            { a -> synchronized(lock) { peers.containsKey(a) } }, { author, a -> historian(author, a) != null },
        )
        if (lost > 0) {
            metrics.chatLost.addAndGet(lost.toLong())
            logActivity("gave up on $lost chat line(s) this node missed: nobody here has them")
        }
        for (plan in plans) {
            if (plan.seqs.isNotEmpty()) {
                metrics.chatPullsSent.incrementAndGet()
                send(plan.addr, Kind.CHAT_PULL, ChatPull(from = addr, seqs = plan.seqs))
            }
            if (plan.others.isNotEmpty()) historian(plan.author, plan.addr)?.let {
                metrics.chatPullsSent.incrementAndGet()
                send(it, Kind.CHAT_PULL, ChatPull(from = addr, seqs = plan.others, author = plan.author))
            }
        }
    }

    /** A peer, any one, that can be asked for the lines of an author. An author known only by address has none to ask. */
    private fun historian(author: String, authorAddr: String): String? =
        if (author == authorAddr) null
        else peerAddrs().filter { it != authorAddr && peerCaps[it]?.contains(CAP_HISTORY) == true }.randomOrNull()

    /** Passes on lines of another author, as they were signed. */
    private fun answerForAuthor(req: ChatPull) {
        val wanted = req.seqs.take(MAX_CHAT_PULL).toSet()
        val messages = talk.filter { it.node == req.author && it.seq in wanted && it.sig.isNotEmpty() && ChatHistory.said(it) }.map { it.message() }
        if (messages.isEmpty()) return
        metrics.chatPullsServed.incrementAndGet()
        send(req.from, Kind.CHAT_BACKLOG, ChatBacklog(from = addr, author = req.author, messages = messages))
    }

    /**
     * Takes lines of an author from somebody else, if they are missing here and
     * prove themselves: by a member who writes under that node id or, with nobody
     * to say who belongs, by the key that author was known by before.
     */
    private fun takeForAuthor(reply: ChatBacklog) {
        val known by lazy(LazyThreadSafetyMode.NONE) {
            talk.member(reply.author).ifEmpty {
                members.memberAt(normalizeAddr(synchronized(lock) { idToAddr[reply.author] }.orEmpty()))
            }
        }
        for (m in reply.messages) {
            if (m.node.isEmpty() || m.node != reply.author || !chatGaps.waiting(m.node, m.seq)) {
                metrics.chatUnsolicited.incrementAndGet()
                continue
            }
            val author = Identity.chatAuthor(m)
            if (members.managed) {
                if (!members.wrote(m.node, author)) {
                    metrics.memberDrops.incrementAndGet()
                    continue
                }
            } else if (author.isEmpty() || author != known) {
                metrics.chatUnsolicited.incrementAndGet()
                logActivity("ignored a chat line that ${nickOf(reply.from).ifEmpty { reply.from }} says is by ${writerName(m.node)}: it does not prove it")
                continue
            }
            acceptChat(m)
        }
    }

    /** A page of the conversation; see [ChatHistory.page]. */
    fun chatPage(before: String = "", query: String = "", limit: Int = 100): ChatPage = talk.page(before, query, limit)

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
            key = m.key,
            sig = m.sig,
        )
        // A repaired line is older than everything that followed it, so it goes
        // back where it was said rather than at the bottom.
        if (recovered) insertChat(entry) else appendChat(entry)
        return true
    }

    /**
     * Answers a peer asking for lines of ours it never received.
     *
     * Or, when the request names another author, for lines of theirs that carry
     * their signature. Without one a copy is hearsay.
     */
    private fun handleChatPull(req: ChatPull) {
        if (req.from.isEmpty() || req.seqs.isEmpty()) return
        if (req.author.isNotEmpty() && req.author != nodeId) return answerForAuthor(req)
        val wanted = req.seqs.take(MAX_CHAT_PULL)
        // See `ownsChatEntry`: by node id, not by this node's current address.
        val self = addr
        val mine = talk.filter { it.seq != 0L && ownsChatEntry(it.node, it.sender, nodeId, self) }.associateBy { it.seq }
        val messages = mutableListOf<ChatMessage>()
        val gone = mutableListOf<Long>()
        for (s in wanted) {
            val e = mine[s]
            if (e == null) {
                gone += s
            } else {
                messages += members.self.signChat(ChatMessage(
                    sender = e.sender, nick = e.nick, text = e.text, ts = e.ts,
                    action = e.kind == ChatKind.ACTION, seq = e.seq, node = nodeId,
                ))
            }
        }
        metrics.chatPullsServed.incrementAndGet()
        send(req.from, Kind.CHAT_BACKLOG, ChatBacklog(from = addr, messages = messages, unavailable = gone))
    }

    /** Folds a backlog into the log, and records what the author cannot supply. */
    private fun handleChatBacklog(reply: ChatBacklog) {
        if (reply.author.isNotEmpty()) return takeForAuthor(reply)
        for (m in reply.messages) {
            // A repair repairs; it never introduces. See ChatTracker.expecting
            // for what accepting an unasked-for line costs.
            val author = m.node.ifEmpty { m.sender }
            if (!chatGaps.expecting(author, reply.from, m.seq)) {
                metrics.chatUnsolicited.incrementAndGet()
                logActivity("ignored an unasked-for chat line in a backlog from ${nickOf(reply.from)}")
                continue
            }
            if (authentic(m)) acceptChat(m)
        }
        if (reply.unavailable.isNotEmpty()) {
            chatGaps.markUnavailable(reply.from, reply.unavailable)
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
                    "/incr <key> [amount]  /sadd <key> <element>  /srem <key> <element>  /hset <key> <field> <value>  /hdel <key> <field>  " +
                    "/confirm <key>  /search <text>  /members  /approve <member> [reader]  /remove <member> [key]  " +
                    "/invite [reader|rendezvous]  /invites  /uninvite <id>  /key  /changekey  /rules  /rule <prefix> <member…|anyone|admins|off>  " +
                    "/private [<prefix> <member…|admins|off>]  /vouch"
            )
            "members" -> describeMembers()
            "invite", "invites", "uninvite", "key", "changekey" -> joiningFromChat(cmd.lowercase(), rest)
            "rules" -> describeRules()
            "rule" -> ruleFromChat(rest.split(Regex("\\s+")).filter { it.isNotEmpty() })
            "private" -> privateFromChat(rest.split(Regex("\\s+")).filter { it.isNotEmpty() })
            "vouch" -> try {
                system(vouch().describe())
            } catch (e: IllegalStateException) {
                system("nothing was signed: ${e.message}")
            }
            "approve", "remove" -> {
                val (member, role) = split2(rest)
                decideFromChat(cmd.lowercase(), member, role)
            }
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
                else system(store.entry(rest)?.let { "$rest = ${it.shown()}" } ?: "$rest is not set")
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
            "hset" -> {
                val (key, more) = split2(rest)
                val (name, value) = split2(more)
                if (key.isEmpty() || name.isEmpty()) system("usage: /hset <key> <field> <value>")
                else reportOperated(key, setField(key, name, value))
            }
            "hdel" -> {
                val (key, name) = split2(rest)
                if (key.isEmpty() || name.isEmpty()) system("usage: /hdel <key> <field>")
                else reportOperated(key, removeField(key, name))
            }
            "confirm" -> if (rest.isEmpty()) system("usage: /confirm <key>") else scope.launch(Dispatchers.IO) {
                // It waits for peers, and nothing else should.
                system(confirm(rest)?.let { "${preview(rest)}: ${it.describe()}" } ?: "${preview(rest)} is not set")
            }
            "search" -> if (rest.isEmpty()) system("usage: /search <text>") else searchChat(rest)
            "del", "delete" -> {
                if (rest.isEmpty()) system("usage: /del <key>") else {
                    if (delete(rest) != null) system("deleted $rest")
                    else system("${preview(rest)} was not deleted: ${whyRefused(rest, "")}")
                }
            }
            else -> system("unknown command: /$cmd (try /help)")
        }
    }

    private fun searchChat(text: String) {
        val found = ArrayList<ChatEntry>()
        var before = ""
        do {
            val page = talk.page(before, text, 200)
            page.lines.asReversed().filterTo(found) { it.kind != ChatKind.SYSTEM }
            before = page.next
        } while (before.isNotEmpty() && found.size <= SEARCH_LINES)
        if (found.isEmpty()) return system("nothing here holds \"${preview(text)}\"")
        system("lines with \"${preview(text)}\"${if (found.size > SEARCH_LINES) ", the newest $SEARCH_LINES" else ""}:")
        val stamp = java.text.SimpleDateFormat("yyyy-MM-dd HH:mm", java.util.Locale.US)
        for (e in found.take(SEARCH_LINES).reversed()) {
            system("${stamp.format(java.util.Date(e.ts * 1000))} <${e.nick.ifEmpty { e.sender }}> ${e.text}")
        }
    }

    /** Answers a command that operated on a counter or the like. */
    private fun reportOperated(key: String, result: Operated) = system(
        when {
            result.refusal != null -> "${preview(key)} was not changed: ${explain(result.refusal, key)}"
            result.entry == null -> "$key is not set"
            else -> "$key = ${result.entry.shown()}"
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
        talk.insert(entry)
        persist()
        publishChat()
    }

    private fun appendChat(entry: ChatEntry) {
        talk.add(entry)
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
        synchronized(lock) { _activity.value = activityLog.toList() }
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
            reject(e, source)
            return
        }
        // A chat line names its author, who may not be the peer that sent it.
        val sender = senderOf(frame.body)
        val claimed = if (frame.kind == Kind.CHAT) "" else sender.orEmpty()
        codec.heard(claimed.ifEmpty { source }, frame)
        metrics.received(frame.kind, packet.data.size)
        metrics.receivedFrom(source, packet.data.size)
        // A roster only ever comes from a rendezvous service, which is not a peer
        // and never will be. Remember where it came from so the diagnostics stop
        // reporting the configured seed as an unknown source.
        if (frame.kind == Kind.BOOTSTRAP_ROSTER) synchronized(lock) { rendezvousAddrs.add(source) }
        if (frame.kind == Kind.RENDEZVOUS) {
            synchronized(lock) { rendezvousAddrs.add(source) }
            runCatching { handleRendezvous(source, frame, WireJson.decodeFromString<Rendezvous>(String(frame.body))) }
                .onFailure { metrics.malformedDrops.incrementAndGet() }
            return
        }
        if (!admit(frame, sender)) return
        dispatch(frame.kind, String(frame.body))
    }

    /** Counts a packet that could not be opened. [source] is empty for a stream. */
    private fun reject(e: DecodeException, source: String = "") {
        when (e.reason) {
            DecodeError.OLD_SESSION -> { // the next hello tells its sender this node's new key
                metrics.oldSessionDrops.incrementAndGet()
                return
            }
            DecodeError.TWIN -> return // the message arrived; this is its other form
            DecodeError.UNENCRYPTED -> {
                // Genuine, so the body can say who needs upgrading.
                metrics.unencryptedDrops.incrementAndGet()
                e.frame?.let { codec.heard(senderOf(it.body).orEmpty().ifEmpty { source }, it) }
                return
            }
            DecodeError.BAD_MAC -> metrics.authFailures
            DecodeError.REPLAY -> metrics.replayDrops
            DecodeError.CLOCK_SKEW -> metrics.skewDrops
            else -> metrics.malformedDrops
        }.incrementAndGet()
        // Attributed to the socket source: a rejected frame is exactly the case
        // where the sender's claim about who it is cannot be trusted.
        if (source.isNotEmpty()) metrics.rejectedFrom(source)
    }

    @kotlinx.serialization.Serializable
    private data class Sender(val from: String = "", val sender: String = "")

    /**
     * The address a body says it comes from, which is the one the cluster knows
     * the peer by. "" when it names none, and null when that cannot be read.
     */
    private fun senderOf(body: ByteArray): String? {
        val s = runCatching { WireJson.decodeFromString<Sender>(String(body)) }.getOrNull() ?: return null
        return s.from.ifEmpty { s.sender }.let { if (it.isEmpty()) "" else normalizeAddr(it) }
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
                Kind.MEMBERS -> handleMembers(WireJson.decodeFromString<Members>(body))
                Kind.KEYS -> handleKeys(WireJson.decodeFromString<Keys>(body))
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
        val outcome = merge(u)
        if (outcome.applied) {
            metrics.kvApplied.incrementAndGet()
            noticeKey(u)
            val who = writerName(u.version.node)
            if (u.deleted) logActivity("$who deleted ${preview(u.key)} (v${u.version.counter})")
            else logActivity("$who set ${preview(u.key)} = ${preview(describeValue(Typed.render(u.type, u.value)))} (v${u.version.counter})")
            return true
        }
        // "Stale" and "refused" are not the same event and must not share a
        // counter. A node at its key limit used to narrate every entry it
        // would never hold as "ignored stale", for keys it had never seen,
        // while its diagnostics reported it healthy — the one node that could
        // not converge was the one claiming nothing was wrong.
        val refusal = outcome.refusal
        if (refusal != null) {
            if (refusal != Refusal.UNPROVEN && refusal != Refusal.BARRED) metrics.kvRefused.incrementAndGet()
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

    /** Reports a change somebody else made. */
    private fun noticeKey(u: KVUpdate) {
        if (u.version.node == nodeId) return // from before a restart
        _notices.tryEmit(Notice.Key(u.key, u.deleted, writerName(u.version.node)))
    }

    private fun handleKv(u: KVUpdate) {
        if (applyRemote(u)) publishEntries()
    }

    private fun handleChat(m: ChatMessage) {
        if (!authentic(m)) return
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
        _notices.tryEmit(Notice.Message(m.sender, m.nick.ifEmpty { nickOf(m.sender) }, m.text))
    }

    private fun handleStateRequest(req: StateRequest) {
        touchPeer(req.from)
        if (!maySend(req.from, Kind.STATE_RESPONSE)) return
        metrics.stateSyncOut.incrementAndGet()
        if (req.session.isNotEmpty()) codec.learnSession(normalizeAddr(req.from), req.session)
        send(req.from, Kind.STATE_RESPONSE, stateResponse(req.have, DATAGRAM_SYNC_LIMIT))
    }

    /** What came of one answer to a state request, over all its parts. */
    private class Tally(var parts: Int = 0, var entries: Int = 0, var unproven: Int = 0, var changed: Boolean = false)

    /** Merges an answer as if a peer had sent it. */
    internal fun applyState(resp: StateResponse) = mergeState(resp)

    /** From when on chat would be asked for. */
    internal fun wantedSince(): Long = talk.wanted().second

    private fun mergeState(resp: StateResponse) = Tally().let { got ->
        takeState(resp, got)
        finishState(got)
    }

    private fun finishState(got: Tally) {
        if (got.parts > 0) metrics.stateSyncIn.incrementAndGet()
        if (got.unproven > 0) logActivity("state sync: refused ${got.unproven} entries that no member who may write there signed")
        if (got.changed) logActivity("state sync merged ${got.entries} entries")
    }

    /** Merges one part of an answer, adding to the tally of the whole. */
    private fun takeState(resp: StateResponse, got: Tally) {
        var changed = false
        got.parts++
        got.entries += resp.kv.size + resp.typed.size
        for (u in resp.kv + resp.typed) {
            val outcome = merge(u)
            when {
                outcome.applied -> {
                    if (!newcomer) noticeKey(u) // it happened while this node was away
                    metrics.kvApplied.incrementAndGet()
                    changed = true
                }
                outcome.refusal == Refusal.UNPROVEN || outcome.refusal == Refusal.BARRED -> got.unproven++
                outcome.refusal != null -> metrics.kvRefused.incrementAndGet()
                else -> metrics.kvRejectedStale.incrementAndGet()
            }
        }
        val chat = if (members.managed) resp.chat.filter { provenLine(it) } else resp.chat
        if (chat.isNotEmpty()) {
            // A snapshot carries history this node may already hold.
            val grew = talk.merge(chat)
            // A snapshot delivers history in bulk rather than line by line, so
            // the tracker has to be told what it holds — otherwise this node
            // keeps asking the author for lines it now has.
            chatGaps.seed(chat)
            checkChatSeq(chat)
            if (grew) {
                persist()
                publishChat()
            }
        }
        if (changed) {
            got.changed = true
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
        peerLists[h.from] = h.members
        if(h.limits != null) peerLimits[h.from] = h.limits else peerLimits.remove(h.from)
        peerCaps[h.from] = h.caps.toSet()
        if (CAP_SEALED in h.caps) codec.understands(normalizeAddr(h.from))
        if (CAP_SIGNED in h.caps) codec.understandsSigned(normalizeAddr(h.from))
        if (members.managed) greetedWithKey(h)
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
        offerMembers(h)
        // Until it has this node's, what it sends is only as safe as the shared key.
        if (codec.learnSession(normalizeAddr(h.from), h.session)) send(h.from, Kind.HELLO, helloMessage())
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
        codec.learnSession(normalizeAddr(g.from), "") // its key is gone with it
        val known = synchronized(lock) { peers.containsKey(g.from) }
        if (!known) return
        val peerNick = g.nick.ifEmpty { nickOf(g.from) }
        removePeer(g.from)
        announceLeave(g.from, peerNick)
    }

    // ---- members ---------------------------------------------------------

    /**
     * Decides whether an opened frame is acted on. What a member passes on for
     * others (repairs, state, chat history) is taken on that member's word; what
     * they send as their own has to be their own. [claimed] is the address the
     * body gives, null when that could not be read.
     */
    private fun admit(frame: Frame, claimed: String?): Boolean {
        val kind = frame.kind
        val member = frame.member
        members.learn(member, frame.public)
        if (kind == Kind.MEMBERS || kind in Kind.BOOTSTRAP_REGISTER..Kind.BOOTSTRAP_ROSTER) return true // proves itself, or is from a rendezvous
        if (!members.managed) {
            if (member.isNotEmpty() && kind != Kind.CHAT && !claimed.isNullOrEmpty()) members.at(claimed, member) // only to show who is where
            return true
        }
        fun refuse(): Boolean {
            metrics.memberDrops.incrementAndGet()
            return false
        }
        fun impostor(why: String): Boolean {
            metrics.memberImpostors.incrementAndGet()
            logActivity("refused a ${Kind.name(kind)} from ${preview(claimed.orEmpty())}: member $member $why")
            return refuse()
        }
        try {
            val body by lazy(LazyThreadSafetyMode.NONE) { String(frame.body) }
            if (member.isEmpty() || !members.belongs(member)) {
                if (kind == Kind.HELLO) meet(frame, WireJson.decodeFromString<Hello>(body))
                return refuse()
            }
            // Who sent it is known. What it says about that has to agree.
            if (claimed == null) return refuse()
            if (kind != Kind.CHAT && claimed.isNotEmpty() && !members.at(claimed, member)) {
                return impostor("claims the address of another")
            }
            val id = when (kind) {
                Kind.HELLO -> WireJson.decodeFromString<Hello>(body).id
                Kind.PEER_GOSSIP -> WireJson.decodeFromString<PeerGossip>(body).id
                Kind.KV -> WireJson.decodeFromString<KVUpdate>(body).version.node
                else -> ""
            }
            if (!members.claim(id, member)) {
                return impostor(if (kind == Kind.KV) "writes as another" else "claims the node id of another")
            }
        } catch (_: IllegalArgumentException) { // not the message its kind says
            metrics.malformedDrops.incrementAndGet()
            return false
        }
        return when (kind) {
            Kind.KV, Kind.KV_BATCH, Kind.TYPED, Kind.STATE_RESPONSE -> members.mayWrite(member) || refuse()
            else -> true
        }
    }

    /**
     * Whether a chat line is by the member whose node id it bears. It may have
     * come through others.
     */
    private fun authentic(m: ChatMessage): Boolean {
        if (!members.managed) return true
        val author = Identity.chatAuthor(m)
        if (author.isNotEmpty() && members.belongs(author) && m.node.isNotEmpty() && members.claim(m.node, author)) return true
        metrics.memberDrops.incrementAndGet()
        return false
    }

    /** Answers a greeting from somebody who does not belong, or not yet. */
    private fun meet(frame: Frame, h: Hello) {
        val member = frame.member
        if (h.from.isEmpty()) return
        if (member.isEmpty()) {
            // It does not sign because it does not know that this node reads that.
            if (CAP_SIGNED in h.caps) send(h.from, Kind.HELLO, helloMessage())
            return
        }
        // A key that was changed to keep somebody out is no introduction.
        if (members.role(member).isEmpty() && codec.replaced(frame.key)) return
        if (members.role(member).isEmpty() && members.wait(Waiting(member, h.nick, h.id, h.from))) {
            logActivity("${preview(h.nick)} (${h.from}) asks to join: member $member")
            publishMembers()
            if (members.isAdmin) _notices.tryEmit(Notice.Join(h.nick, member))
        }
        offerMembers(h)
    }

    private fun memberList() = members.passedOn().copy(from = addr)

    /** Sends the list to a peer that has another. */
    private fun offerMembers(h: Hello) {
        members.offer(normalizeAddr(h.from), h)?.let { send(h.from, Kind.MEMBERS, it.copy(from = addr)) }
    }

    private fun handleMembers(m: Members) {
        val before = members.selfRole
        val hash = members.hash
        try {
            members.merge(m.records)
        } catch (e: Exception) {
            logActivity("the member list could not be saved: ${e.message}")
        }
        if (!members.managed) publishMembers()
        val ruled = try {
            members.mergeRules(m.rules)
        } catch (e: Exception) {
            logActivity("the write rules could not be saved: ${e.message}")
            true
        }
        if (ruled) {
            rulesChanged()
            logActivity("the write rules changed")
        }
        val secret = try {
            members.mergePrivate(m.privates)
        } catch (e: Exception) {
            logActivity("who can read private values could not be saved: ${e.message}")
            true
        }
        if (secret) {
            logActivity("who can read private values changed")
            publishEntries() // some can be read now, or no longer
        }
        if (members.hash == hash) {
            if (ruled || secret) shareRules()
            return
        }
        membersChanged(before)
        if (m.from.isNotEmpty()) send(m.from, Kind.HELLO, helloMessage()) // it may be nobody's peer yet
    }

    /** Has the store go by the write rules as they are now. */
    private fun rulesChanged() =
        store.setBar(if (members.ruled) { u -> !members.mayChange(u.key, Identity.namedSigner(u)) } else null)

    private fun shareRules() {
        broadcast(Kind.MEMBERS, memberList())
        helloAllPeers()
        publishMembers()
    }

    /** [adopted] values that others wrote were signed as this node's, so that they still count. */
    data class Ruled(val rule: WriteRule, val adopted: Int) {
        fun describe() = if (adopted == 0) "" else "$adopted value(s) that others wrote there were signed as this node's, so that they still count"
    }

    /**
     * Decides who may change the keys under a prefix; see [MemberList.setRule].
     * Values that others wrote there before would stop counting, so this node
     * signs those it holds as its own. Sends, so callers must be off the main
     * thread.
     */
    fun setRule(prefix: String, writers: List<String>, off: Boolean = false): Ruled {
        val rule = members.setRule(prefix, writers, off)
        logActivity(
            if (off) "no write rule for ${preview(prefix)} any more"
            else "only ${members.writersOf(rule)} may change ${RuleView.describePrefix(preview(prefix))}",
        )
        rulesChanged()
        shareRules()
        val keys = store.barred().filter { it.startsWith(prefix) }
        return Ruled(rule, if (keys.isEmpty()) 0 else vouch(keys).signed)
    }

    /** Peers whose version does not know write rules, while there are any. They take and pass on what others refuse. */
    internal fun unruled(): List<String> =
        if (!members.ruled) emptyList() else peerAddrs().filter { peerCaps[it]?.contains(CAP_RULES) == false }.sorted()

    private fun describeRules() {
        val rules = members.overview().rules
        if (rules.isEmpty()) system("no write rules: every writer may change every key")
        for (r in rules) system("${RuleView.describePrefix(preview(r.prefix))}: ${r.who}")
    }

    private fun ruleFromChat(words: List<String>) {
        val to = MemberList.parseWriters(words.drop(1))
        if (to == null) {
            system("usage: /rule <prefix> <member…|anyone|admins|off>; the prefix * is every key")
            return
        }
        try {
            val done = setRule(if (words[0] == "*") "" else words[0], to.first, to.second)
            if (done.adopted > 0) system(done.describe())
        } catch (e: Exception) {
            system("nothing was changed: ${e.message}")
            return
        }
        describeRules()
    }

    // ---- private values: Go's pkg/discovery/node/private.go ---------------

    /** What choosing readers did to the values that were there. [typed] are counters and the like, which cannot be private. */
    data class Readers(val rule: PrivateRule, val rewritten: Int, val typed: Int, val failed: Int, val failure: String) {
        fun describe(): String = buildString {
            append(if (rule.off) "\"${rule.prefix}\" is not private any more: $rewritten value(s) decrypted" else "\"${rule.prefix}\" is private: $rewritten value(s) encrypted")
            if (typed > 0) append("; $typed counter(s), sets or maps there stay readable for everybody")
            if (failed > 0) append("; $failed value(s) stay as they were, first $failure")
        }
    }

    /**
     * Decides who can read the values under a prefix; see [MemberList.setReaders]. It
     * rewrites those that are there, so that the decision holds for them too. What
     * somebody read or kept before, nobody can take back. Sends, so callers must be off
     * the main thread.
     */
    fun setReaders(prefix: String, readers: List<String>, off: Boolean = false): Readers {
        val rule = members.setReaders(prefix, readers, off)
        logActivity(
            if (off) "values under ${preview(prefix)} are not private any more"
            else "only ${members.readersOf(rule)} can read values under ${preview(prefix)}",
        )
        return privateChanged(rule)
    }

    /** Tells the others of a rule made here and rewrites the values. */
    private fun privateChanged(rule: PrivateRule): Readers {
        shareRules() // first: a reader could not read the values without it
        val done = ArrayList<String>()
        var typed = 0
        var failed = 0
        var failure = ""
        for ((key, type) in store.under(rule.prefix)) {
            if (type.isNotEmpty()) {
                if (members.isPrivate(key)) typed++
                continue
            }
            val op = store.reseal(key) ?: continue
            if (op.update != null) done += key
            else if (failed++ == 0) failure = "${preview(key)}: ${op.refusal?.explain().orEmpty()}"
        }
        if (done.isNotEmpty()) {
            metrics.kvLocalWrites.addAndGet(done.size.toLong())
            for (peer in peerAddrs()) queueRepairs(peer, done)
        }
        publishEntries()
        publishMembers()
        return Readers(rule, done.size, typed, failed, failure)
    }

    /** Takes a removed member out of the readers. */
    private fun dropReader(member: String) {
        val dropped = members.readersWithout(member)
        if (dropped.error.isNotEmpty()) logActivity("$member can still read some private values: ${dropped.error}")
        for (prefix in dropped.prefixes) {
            val rule = members.sortedPrivate().find { it.prefix == prefix } ?: continue
            val r = privateChanged(rule)
            if (r.failed > 0) logActivity("${r.failed} value(s) under ${preview(prefix)} could not be encrypted anew, first ${r.failure}")
        }
    }

    /** Peers whose version encrypts nothing, while something is private. */
    internal fun unprivate(): List<String> =
        if (!members.secretive) emptyList() else peerAddrs().filter { peerCaps[it]?.contains(CAP_PRIVATE) == false }.sorted()

    private fun privateFromChat(words: List<String>) {
        if (words.isNotEmpty()) {
            val to = PrivateValues.parseReaders(words.drop(1))
            system(
                if (to == null) "usage: /private <prefix> <member…|admins|off>"
                else try {
                    setReaders(words[0], to.first, to.second).describe()
                } catch (e: Exception) {
                    "nothing was changed: ${e.message}"
                },
            )
            return
        }
        val rules = members.listPrivate()
        if (rules.isEmpty()) system("nothing is private: every member can read every value")
        for (r in rules) system("values under ${preview(r.prefix)}: only ${r.who} can read them")
    }

    /** Acts on a new list and passes it on. */
    private fun membersChanged(before: String) {
        for (peer in peerAddrs()) {
            val member = members.memberAt(normalizeAddr(peer))
            if (member.isEmpty() || members.role(member) != Role.REMOVED) continue
            val peerNick = nickOf(peer)
            send(peer, Kind.MEMBERS, Members(from = addr, records = members.only(member)))
            removePeer(peer)
            announceLeave(peer, peerNick)
        }
        broadcast(Kind.MEMBERS, memberList())
        val role = members.selfRole
        if (role != before) when (role) {
            Role.REMOVED -> system("an administrator removed this node from the cluster")
            Role.READER -> system("this node is a read-only member of the cluster")
            Role.WRITER -> system("this node is a member of the cluster")
        }
        publishMembers()
        helloAllPeers()
        // It dials peers, and this may be the packet loop.
        if (before.isEmpty() || before == Role.REMOVED) scope.launch(Dispatchers.IO) { requestStateFromPeers() }
    }

    // ---- invitations and the pre-shared key ------------------------------
    //
    // Go's pkg/discovery/node/joining.go.

    /** Lets this node into the cluster of an invitation, before it is started. It asks over the network. */
    fun useInvitation(v: Invitation) {
        if (locked.isNotEmpty()) throw LockedException(locked)
        check(membersError.isEmpty()) { membersError }
        check(!isRunning) { "stop the node first" }
        members.useInvitation(v, Join(nick = nick, node = nodeId))
        useKeys()
        codec.alwaysSign = members.managed
        if (config.seeds.isEmpty()) config = config.copy(seeds = members.joined?.seeds.orEmpty())
        // It is in the member list as what it is now, so that has to stay.
        persistDirty.set(true)
        flushPersistence()
        prepareKeys()
    }

    /** Finds the cluster again without a rendezvous. */
    private fun lookUpContacts() {
        if (peerAddrs().isEmpty()) members.contacts.forEach(::addPeer)
    }

    /** Makes an invitation for one device. [addrs] are where it can reach this node, if not at the address it advertises. */
    fun invite(role: String = Role.WRITER, seconds: Long = Invitations.DEFAULT_INVITE_SEC, addrs: List<String> = emptyList()): Invited {
        val at = addrs.ifEmpty { listOf(addr) }
        for (a in at) require(validPeerAddr(a) && hostOf(a) !in setOf("", "0.0.0.0", "::")) { "\"$a\" is not an address like 192.168.1.5:3137" }
        check(synchronized(lock) { transport }?.streamsAvailable != false) { "this node cannot be asked, as it has no TCP port" }
        val self = members.self.member
        Invitation(config.cluster, self, at, ByteArray(Invitation.SECRET_LEN), 0).code() // before anything is kept
        val (made, secret) = members.invite(role, seconds)
        val code = Invitation(config.cluster, self, at, secret, made.expires).code()
        logActivity("made invitation ${made.id} for a ${made.role}, good until ${moment(made.expires)}")
        publishMembers()
        return Invited(made.id, made.role, made.expires, code, at, Qr.rows(code))
    }

    fun cancelInvite(id: String) {
        members.cancelInvite(id)
        logActivity("cancelled invitation $id")
        publishMembers()
    }

    /** Answers a frame that is sealed for an invitation; false when it is none. */
    private fun serveInvitation(conn: Socket, raw: ByteArray): Boolean {
        val before = members.selfRole
        val done = try {
            members.answerInvitation(raw, sharedSeeds(), gossipPeers() + addr) ?: return false
        } catch (e: Exception) {
            reject(e as? DecodeException ?: DecodeException(DecodeError.MALFORMED))
            return true
        }
        writeFrame(conn.getOutputStream(), done.answer)
        done.joined?.let {
            logActivity("${preview(it.nick.ifEmpty { "a device" })} joined with an invitation: member ${it.member}, ${it.role}")
            membersChanged(before)
        }
        return true
    }

    /** This node's seeds as another device can use them. */
    private fun sharedSeeds(): List<String> = config.seeds.filter(::validPeerAddr).map { seed ->
        val host = hostOf(seed)
        val local = host.isEmpty() || host == "localhost" || host == "0.0.0.0" || host.startsWith("127.")
        joinHostPort(if (local) hostOf(addr) else host, seed.substringAfterLast(':').toInt())
    }

    /** Has the codec go by the keys as they stand. */
    private fun useKeys() {
        val keys = members.keys
        // Without proof of who sent it, a replaced key says nothing.
        val older = if (members.managed) keys.older else emptyList()
        if (keys.seq > 0 || older.isNotEmpty() || keys.current != config.psk) codec.setKeys(keys.current, older, config.acceptPsks)
        keySeq = keys.seq
    }

    /** Names this node's key for the others, once it was changed. */
    private fun keyState() = if (keySeq == 0L) null else KeyState(keySeq, codec.fingerprint)

    /**
     * Makes a new pre-shared key, which the members get by themselves. Only an
     * administrator's node can. It takes a while and sends, so callers must be off
     * the main thread.
     */
    fun changeKey(): KeyStatus {
        members.changeKey()
        logActivity("changed the pre-shared key; members get the new one by themselves")
        keyChanged()
        return keyStatus()
    }

    /** Goes by a key that was changed. Working it out takes a while, and until then the old one goes on. */
    private fun keyChanged() = synchronized(keyLock) {
        Codec.deriveKey(members.keys.current, config.cluster)
        useKeys()
        onKeys(members.keys)
        helloAllPeers()
        registerWithBootstrap()
        publishMembers()
    }

    /** Compares keys with a member that greeted, and asks for a newer one. */
    private fun greetedWithKey(h: Hello) {
        // One that does not know them would not know what to do with a key.
        compareKeys(h.from, members.memberAt(normalizeAddr(h.from)), h.key, if (CAP_KEYS in h.caps) h.session else "")
        if ((h.key?.seq ?: 0) > keySeq) send(h.from, Kind.HELLO, helloMessage())
    }

    /**
     * Looks at which key a peer says it has, and gives it the newer ones. [session]
     * is the temporary key from the same greeting: a member that was only just heard
     * at an address must not be answered with one from before.
     */
    private fun compareKeys(addr: String, member: String, theirs: KeyState?, session: String) {
        val at = normalizeAddr(addr)
        val t = theirs ?: KeyState()
        val ours = keyState() ?: KeyState()
        val had = codec.keyOf(at)
        codec.saysKey(at, t.id)
        if (keySeq > 0 && codec.keyOf(at) != had) publishMembers()
        val role = members.role(member)
        if (t == ours || t.seq > ours.seq || role.isEmpty() || role == Role.REMOVED) return
        val keys = Keys(from = this.addr, records = synchronized(members) { members.ring.changes })
        codec.message(Kind.KEYS, keys).toSession(at, session)?.let { sendPacket(addr, Kind.KEYS, it) }
    }

    private fun handleKeys(k: Keys) {
        val changed = try {
            members.mergeKeys(k.records)
        } catch (e: Exception) {
            logActivity("the new pre-shared key could not be saved: ${e.message}")
            true
        }
        if (!changed) return
        logActivity("an administrator changed the pre-shared key; this node has the new one")
        scope.launch(Dispatchers.IO) { keyChanged() }
    }

    /** What a rendezvous that checks members says about itself. */
    private fun handleRendezvous(source: String, frame: Frame, r: Rendezvous) {
        if (!members.managed || frame.member.isEmpty()) return
        val from = if (r.seed in config.seeds) r.seed else source
        val at = normalizeAddr(from)
        codec.heard(at, frame)
        members.at(at, frame.member)
        if (members.role(frame.member).isEmpty() && !codec.replaced(frame.key) &&
            members.wait(Waiting(frame.member, "rendezvous", addr = from, rendezvous = true))
        ) {
            logActivity("the rendezvous $from asks to join: member ${frame.member}")
            publishMembers()
        }
        members.offer(at, Hello(members = r.members, rules = members.ruleHash))
            ?.let { send(from, Kind.MEMBERS, Members(from = addr, records = it.records)) }
        compareKeys(from, frame.member, r.key, r.session)
    }

    /** How far a change of the key has come. */
    fun keyStatus(): KeyStatus {
        if (!codec.ready) return KeyStatus() // that takes a while, and this may be the main thread
        val keys = members.keys
        val id = codec.fingerprint
        if (keys.seq == 0L) return KeyStatus(id)
        val here = hashSetOf(members.self.member)
        val behind = ArrayList<KeyBehind>()
        for (peer in peerAddrs()) {
            val at = normalizeAddr(peer)
            here += members.memberAt(at)
            val has = codec.keyOf(at)
            if (has.isNotEmpty() && has != id) behind += KeyBehind(peer, nickOf(peer), old = peerCaps[peer]?.contains(CAP_KEYS) == false)
        }
        var unnamed = false // a rendezvous that has not said which member it is
        for (seed in config.seeds) {
            val at = normalizeAddr(seed)
            val who = members.memberAt(at)
            here += who
            if (who.isEmpty()) unnamed = true
            if (codec.keyOf(at) != id) behind += KeyBehind(seed, rendezvous = true)
        }
        val away = members.overview().members.filter {
            it.role != Role.REMOVED && it.member !in here && !(unnamed && it.role == Role.RENDEZVOUS)
        }.map { it.nick.ifEmpty { it.member } }
        return KeyStatus(id, keys.seq, keys.at, behind.sortedBy { it.addr }, away)
    }

    /** Shuts a member out, and with [changeKey] changes the key it knows. */
    fun removeMember(member: String, changeKey: Boolean = false): MemberRecord {
        val r = setMember(member, Role.REMOVED)
        if (changeKey) changeKey()
        return r
    }

    /** The chat commands about invitations and the key. */
    private fun joiningFromChat(cmd: String, rest: String) {
        try {
            when (cmd) {
                "invite" -> {
                    val i = invite(rest.lowercase().ifEmpty { Role.WRITER })
                    // Not here: other members are given these lines with the chat history.
                    logActivity("the code of invitation ${i.id}: ${i.code}")
                    system("invitation ${i.id} lets in one ${i.role}, once, until ${moment(i.expires)}; its code is in the activity feed")
                }
                "invites" -> members.listInvites().let { list ->
                    if (list.isEmpty()) system("no invitations")
                    list.forEach { system("${it.id}  ${it.role}  ${preview(it.describe())}") }
                }
                "uninvite" -> {
                    cancelInvite(rest)
                    system("invitation $rest cannot be used any more")
                }
                "changekey" -> changeKey().describe().forEach(::system)
                else -> keyStatus().describe().forEach(::system)
            }
        } catch (e: Exception) {
            system("nothing was changed: ${e.message}")
        }
    }

    /**
     * Gives a member a role. Only an administrator's node can, and other nodes
     * follow within seconds. Sends, so callers must be off the main thread.
     */
    fun setMember(member: String, role: String): MemberRecord {
        val waiting = members.overview().waiting
        val before = members.selfRole
        val r = members.decide(member, role)
        logActivity("${preview(r.nick.ifEmpty { "member" })} ${r.member} is now: ${r.role}")
        membersChanged(before)
        if (r.role == Role.REMOVED) dropReader(r.member) // now that it is nobody's peer any more
        waiting.firstOrNull { it.member == r.member }?.let {
            // It is nobody's peer yet, and hears of this now instead of at its next hello.
            send(it.addr, Kind.MEMBERS, memberList())
            send(it.addr, Kind.HELLO, helloMessage())
        }
        return r
    }

    /**
     * Keeps what the cluster holds from addresses no member was heard at.
     * Requests may go out: the answer says who gave it.
     */
    internal fun maySend(addr: String, kind: Byte): Boolean {
        if (!members.managed) return true
        return when (kind) {
            Kind.HELLO, Kind.GOODBYE, Kind.MEMBERS, Kind.STATE_REQUEST, Kind.FINGERPRINT,
            Kind.BOOTSTRAP_REGISTER, Kind.BOOTSTRAP_DISCOVER -> true
            // Everybody would refuse a read-only node's.
            Kind.KV, Kind.KV_BATCH, Kind.TYPED, Kind.STATE_RESPONSE -> members.writable && members.trusted(normalizeAddr(addr))
            else -> members.trusted(normalizeAddr(addr))
        }
    }

    // ---- signed values --------------------------------------------------
    //
    // With administrators, a value has to prove who it is from, whoever passes it
    // on. Without them nothing is checked, but values are signed all the same, so
    // that they can prove themselves once there are. Go's
    // pkg/discovery/node/proof.go.

    /** Applies an update that came from elsewhere, if it proves itself. */
    internal fun merge(u: KVUpdate): KvStore.ApplyOutcome {
        if (members.managed && store.wants(u)) {
            val signer = provenSigner(u)
            if (signer.isEmpty()) {
                metrics.kvUnproven.incrementAndGet()
                return KvStore.ApplyOutcome(false, Refusal.UNPROVEN)
            }
            if (!members.mayChange(u.key, signer)) {
                metrics.kvBarred.incrementAndGet()
                return KvStore.ApplyOutcome(false, Refusal.BARRED)
            }
        }
        return store.applyWithReason(u)
    }

    /**
     * The node id a value's signer has to own. The version of a counter or a set
     * is that of its latest operation, which need not be the signer's.
     */
    private fun writtenAs(u: KVUpdate) = if (u.type.isEmpty()) u.version.node else ""

    /** The member an update is shown to be from, if they may write the key, or "". */
    internal fun proven(u: KVUpdate): String = provenSigner(u).let { if (members.mayChange(u.key, it)) it else "" }

    private fun provenSigner(u: KVUpdate): String {
        // It says that it has expired, and has not.
        if (u.deleted && u.expiresAt > System.currentTimeMillis() / 1000 + EXPIRY_SLACK_SEC) return ""
        if (u.type.isNotEmpty()) {
            // What is stored is the canonical form.
            val canonical = try { Typed.normalize(u.type, u.value) } catch (_: Typed.BadState) { return "" }
            if (canonical != u.value) return ""
        }
        val member = Identity.valueSigner(config.cluster, u)
        if (!members.wrote(writtenAs(u), member)) return ""
        members.claim(writtenAs(u), member)
        return member
    }

    /** [proven] without the arithmetic, for what this node holds: that was checked when it came, or is from before. */
    private fun likelyProven(u: KVUpdate) = Identity.namedSigner(u).let { members.wrote(writtenAs(u), it) && members.mayChange(u.key, it) }

    /** Leaves out what every other node would refuse. */
    internal fun provable(updates: List<KVUpdate>) = if (members.managed) updates.filter(::likelyProven) else updates

    /** The keys that [provable] leaves out, except because of a write rule. */
    internal fun unproven(): List<String> =
        if (members.managed) store.unlike { likelyProven(it) || !members.mayChange(it.key, Identity.namedSigner(it)) } else emptyList()

    private fun membersOverview() = members.overview().copy(unproven = unproven().size, key = keyStatus())

    /** Whether a line of somebody's history is by its author. */
    private fun provenLine(e: ChatEntry) = e.node.isNotEmpty() &&
        (e.kind == ChatKind.MESSAGE || e.kind == ChatKind.ACTION) && members.wrote(e.node, Identity.chatAuthor(e.message()))

    /**
     * Who a stored value is from. [member] is empty when nobody signed it, [barred]
     * says that a write rule does not let them change the key, and [writers] who
     * may, if a rule holds. [readers] can read its values, if they are private.
     */
    data class SignedBy(
        val member: String, val nick: String, val proven: Boolean, val barred: Boolean = false, val writers: String = "",
        val readers: String = "",
    ) {
        fun describe(): String = signedBy() + (if (writers.isEmpty()) "" else " Only $writers may change this key.") +
            if (readers.isEmpty()) "" else " Only $readers can read its values."

        private fun signedBy() = when {
            member.isEmpty() -> "The current version is not signed."
            barred -> "The current version is signed by ${nick.ifEmpty { "a member" }} (member $member), who may not " +
                "change this key, so other nodes do not take it."
            !proven -> "The current version is signed by $member, who is not a known member."
            else -> "The current version is signed by ${nick.ifEmpty { "a member" }} (member $member)."
        }
    }

    /** Who a stored key is from, or null when there is no such key. */
    fun signature(key: String): SignedBy? {
        val u = store.updatesFor(listOf(key)).firstOrNull() ?: return null
        val member = Identity.valueSigner(config.cluster, u)
        return SignedBy(
            member, members.nickOf(member),
            proven = member.isNotEmpty() && members.managed && proven(u).isNotEmpty(),
            barred = member.isNotEmpty() && members.managed && !members.mayChange(key, member),
            writers = members.ruleFor(key)?.let(members::writersOf).orEmpty(),
            readers = members.privateFor(key)?.let(members::readersOf).orEmpty(),
        )
    }

    data class Vouched(val signed: Int, val refused: Int) {
        fun describe() = "signed $signed key(s) as this node's" +
            if (refused > 0) "; $refused refused, by a write rule or because the version counter is exhausted" else ""
    }

    /**
     * Signs what this node holds and no member is shown to have written, under
     * new versions, so that other nodes take it. That says this node's owner
     * believes the values, and nothing about where they came from.
     */
    fun vouch(keys: List<String>? = null): Vouched {
        writeRefusal()?.let { error(it.explain()) }
        fun mine(key: String) = !members.managed || members.mayChange(key, members.self.member)
        val signed = mutableListOf<String>()
        var refused = 0
        for (key in (keys ?: store.unlike { !mine(it.key) }).distinct()) {
            val u = store.updatesFor(listOf(key)).firstOrNull() ?: continue
            val by = if (members.managed) proven(u) else Identity.valueSigner(config.cluster, u)
            if (by.isNotEmpty()) continue
            if (!mine(key)) {
                refused++
                continue
            }
            val op = store.vouch(key, u.version)
            // One that somebody wrote meanwhile needs no vouching.
            if (op.update != null) signed += key else if (op.refusal != Refusal.VERSION_MISMATCH) refused++
        }
        val result = Vouched(signed.size, refused)
        if (signed.isNotEmpty()) {
            metrics.kvLocalWrites.addAndGet(signed.size.toLong())
            logActivity(result.describe())
            for (peer in peerAddrs()) queueRepairs(peer, signed)
            publishEntries()
            publishMembers()
        }
        return result
    }

    /** Members that have no administrators set. They take part, and let in whoever has the pre-shared key. */
    internal fun unchecking(): List<String> =
        if (!members.managed) emptyList() else peerAddrs().filter { peerLists[it] == "" }.sorted()

    private fun describeMembers() {
        val o = members.overview()
        system("this node is member ${o.self}")
        if (!o.managed) system("no administrator is set, so everybody with the pre-shared key belongs")
        for (m in o.members) system("${m.member}  ${m.role}  ${preview(m.nick)}")
        for (w in o.waiting) system("${w.member}  waiting  ${preview(w.nick)} (${w.addr})")
    }

    private fun decideFromChat(cmd: String, member: String, given: String) {
        val role = if (cmd == "remove") Role.REMOVED else given.ifEmpty { Role.WRITER }
        if (member.isEmpty() || (cmd == "approve" && role == Role.REMOVED) || (cmd == "remove" && given !in setOf("", "key"))) {
            system("usage: /approve <member> [reader], or /remove <member> [key] (key also changes the pre-shared key)")
            return
        }
        try {
            val r = if (role == Role.REMOVED) removeMember(member, given == "key") else setMember(member, role)
            system("${preview(r.nick)} ${r.member} is now: ${r.role}")
        } catch (e: Exception) {
            system("nothing was changed: ${e.message}")
        }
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
        if (peerCaps[target]?.contains(CAP_TREE) == true) {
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
    private fun exchange(peer: String, found: List<KVUpdate>, pull: List<String>) {
        val push = provable(found)
        if (push.isNotEmpty()) {
            metrics.aePushed.addAndGet(push.size.toLong())
            logActivity("anti-entropy: pushing ${push.size} entries to ${nickOf(peer).ifEmpty { peer }}")
            queueRepairs(peer, push.map { it.key })
        }
        if (pull.isNotEmpty()) {
            metrics.aePulled.addAndGet(pull.size.toLong())
            logActivity("anti-entropy: pulling ${pull.size} entries from ${nickOf(peer).ifEmpty { peer }}")
            send(peer, Kind.PULL_REQUEST, PullRequest(from = addr, keys = pull))
        }
    }

    private fun handlePull(req: PullRequest) {
        touchPeer(req.from)
        queueRepairs(req.from, req.keys)
    }

    private fun queueRepairs(peer: String, keys: List<String>) {
        if (isRunning) repairs.add(peer, keys)
    }

    // ---- state sync & bootstrap ----------------------------------------

    /** A snapshot for a joining peer, without what its summary shows it has. A limit of 0 means all of it. */
    private fun stateResponse(have: String, limit: Int): StateResponse {
        val updates = provable(store.updates(have)).let { if (limit > 0 && it.size > limit) it.take(limit) else it }
        // Direct messages are stripped: handing a joining node someone else's
        // private conversation because it asked for history would be a quiet leak.
        return stateOf(updates, talk.recent().filter { it.kind != ChatKind.DIRECT }.takeLast(STATE_SYNC_CHAT_LINES))
    }

    private fun stateOf(updates: List<KVUpdate>, chat: List<ChatEntry>, more: Boolean = false): StateResponse {
        val (plain, typed) = updates.partition { it.type.isEmpty() }
        return StateResponse(kv = plain, chat = chat, typed = typed, more = more)
    }

    /**
     * Answers a state request on a stream. A joiner that reads parts gets parts;
     * to any other the whole store has to go in one frame.
     */
    private fun serveState(req: StateRequest, reply: (StateResponse) -> Unit) {
        if (!req.chunks) return reply(stateResponse(req.have, 0))
        val keys = store.keysBeyond(req.have)
        val chat = talk.shared(req.chatSince, req.chatLines.coerceIn(0, MAX_CHAT_HISTORY))
        var at = 0
        var said = 0
        while (true) {
            val (updates, next) = store.updatesFrom(keys, at, STATE_CHUNK_ENTRIES, STATE_CHUNK_BYTES)
            at = next
            val sent = provable(updates)
            val lines = ArrayList<ChatEntry>()
            if (at == keys.size) {
                var size = 0
                while (said < chat.size && lines.size < STATE_CHUNK_ENTRIES && size < STATE_CHUNK_BYTES) {
                    size += chat[said].text.toByteArray().size + 300
                    lines.add(chat[said++])
                }
            }
            val more = at < keys.size || said < chat.size
            if (!more || sent.isNotEmpty() || lines.isNotEmpty()) reply(stateOf(sent, lines, more)) // else none of these can be passed on
            if (!more) return
        }
    }

    private fun serveStream(conn: Socket) {
        val frame = try {
            val raw = readFrame(conn.getInputStream())
            if (serveInvitation(conn, raw)) return
            codec.decode(raw)
        } catch (e: DecodeException) {
            reject(e)
            return
        } catch (e: Exception) {
            metrics.streamErrors.incrementAndGet()
            return
        }
        val sender = senderOf(frame.body)
        if (frame.kind != Kind.CHAT) codec.heard(sender.orEmpty(), frame)
        metrics.received(frame.kind, frame.body.size)
        if (!admit(frame, sender)) return
        if (frame.kind == Kind.STATE_REQUEST) {
            val req = WireJson.decodeFromString<StateRequest>(String(frame.body))
            touchPeer(req.from)
            codec.answerTo(frame, req.session)
            if (!maySend(req.from, Kind.STATE_RESPONSE)) return // a read-only node's copy is nobody's source
            metrics.stateSyncOut.incrementAndGet()
            serveState(req) {
                val pkt = codec.message(Kind.STATE_RESPONSE, it).reply(frame)
                writeAll(conn, pkt)
                metrics.sent(Kind.STATE_RESPONSE, pkt.size)
            }
        } else if (frame.kind == Kind.CONFIRM) {
            val req = WireJson.decodeFromString<Confirm>(String(frame.body))
            touchPeer(req.from)
            val pkt = codec.message(Kind.CONFIRMED, confirmFor(req, frame.member)).reply(frame)
            writeFrame(conn.getOutputStream(), pkt)
            metrics.sent(Kind.CONFIRMED, pkt.size)
        } else if (frame.kind == Kind.FINGERPRINT) {
            val req = WireJson.decodeFromString<Fingerprint>(String(frame.body))
            touchPeer(req.from)
            // A stream has no datagram ceiling, so this is where a request
            // that named buckets gets the keys in them answered.
            val pkt = codec.message(Kind.FINGERPRINT_REPLY, fingerprintReply(req.buckets, req.digestVersion)).reply(frame)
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

    /** Asks a peer for its summary. A consistency check needs the reply itself, not a side effect. */
    private fun requestFingerprint(peer: String, buckets: List<Int> = emptyList()): FingerprintReply? {
        val request = Fingerprint(from = addr, buckets = buckets, digestVersion = 2)
        val frame = roundTrip(peer, codec.message(Kind.FINGERPRINT, request)) ?: return null
        if (frame.kind != Kind.FINGERPRINT_REPLY) return null
        return try {
            WireJson.decodeFromString<FingerprintReply>(String(frame.body))
        } catch (e: Exception) {
            metrics.streamErrors.incrementAndGet()
            null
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
    private inline fun <reified T : Any> exchangeStream(peer: String, kind: Byte, value: T): Boolean {
        val frame = roundTrip(peer, codec.message(kind, value)) ?: return false
        dispatch(frame.kind, String(frame.body))
        return true
    }

    /**
     * Sends a request over a stream and returns the answer. A peer that may be
     * from before encryption hangs up on an encrypted request, and is then asked
     * again in the form it knows. [next] is given each frame of the answer, and
     * says whether another follows; [problem] is told what went wrong.
     */
    internal fun roundTrip(
        peer: String, request: Codec.Message, timeoutMs: Int = 0, next: (Frame) -> Boolean = { false }, problem: (String) -> Unit = {},
    ): Frame? {
        val from = normalizeAddr(peer)
        var failed = false
        for (pkt in framesFor(from, request)) {
            val conn = synchronized(lock) { transport }?.dial(peer)
            if (conn == null) {
                problem("it could not be connected to")
                return null
            }
            if (timeoutMs > 0) conn.soTimeout = timeoutMs
            var answer: Frame? = null
            try {
                writeFrame(conn.getOutputStream(), pkt)
                metrics.sent(request.kind, pkt.size)
                do {
                    val raw = readFrame(conn.getInputStream())
                    failed = false
                    val frame = codec.decode(raw)
                    codec.heard(from, frame)
                    metrics.received(frame.kind, frame.body.size)
                    if (!admit(frame, "")) {
                        problem("the answer is not from a member")
                        return null
                    }
                    answer = frame
                } while (next(frame))
                return answer
            } catch (e: DecodeException) {
                reject(e)
                problem(e.message ?: e.reason.name)
                if (answer != null) return answer
            } catch (e: Exception) {
                failed = true
                problem(e.message ?: e.javaClass.simpleName)
                if (answer != null) {
                    metrics.streamErrors.incrementAndGet()
                    return answer
                }
            } finally {
                runCatching { conn.close() }
            }
        }
        if (failed) metrics.streamErrors.incrementAndGet()
        return null
    }

    /** Pulls what a peer has over this node. [progress] is told of every part that arrives. */
    fun requestStateFrom(peer: String, progress: () -> Unit = {}) {
        val (lines, since) = talk.wanted()
        val request = StateRequest(addr, store.treeSummary(), chunks = true, chatLines = lines, chatSince = since, session = codec.sessionKey())
        val got = Tally()
        var broken = ""
        var more = false
        val answer = roundTrip(peer, codec.message(Kind.STATE_REQUEST, request), next = { frame ->
            more = false
            broken = ""
            if (frame.kind != Kind.STATE_RESPONSE) {
                dispatch(frame.kind, String(frame.body))
            } else {
                val resp = WireJson.decodeFromString<StateResponse>(String(frame.body))
                takeState(resp, got)
                progress()
                // An empty part that is not the last would let a peer keep this up.
                more = resp.more && resp.kv.size + resp.typed.size + resp.chat.size > 0
            }
            more
        }) { broken = it }
        finishState(got)
        if (got.parts > 0) {
            // What a broken transfer brought is kept, and the next request, to
            // this peer or another, says so.
            if (broken.isEmpty() && !more) talk.full = true
            else logActivity("state sync from ${nickOf(peer).ifEmpty { peer }} broke off after ${got.entries} entries: ${broken.ifEmpty { "stopped" }}")
            return
        }
        if (answer != null) return
        // Deeper than two levels would not fit a datagram.
        send(peer, Kind.STATE_REQUEST, StateRequest(addr, store.treeSummary(2), session = codec.sessionKey()))
    }

    /**
     * Pulls the snapshots of a few random peers and merges them. One peer's
     * snapshot carries that peer's gaps; what several hold between them carries
     * far fewer, and merging is safe in any order.
     *
     * They are asked in turn, because each request says what the joiner holds by
     * then: the first peer sends the store and the others only what it lacked.
     * One from which nothing has come for [STATE_SYNC_STAGGER_MS] holds up the
     * next no longer.
     */
    internal fun requestStateFromPeers() = kotlinx.coroutines.runBlocking {
        for (peer in peerAddrs().shuffled().take(STATE_SYNC_PEERS)) {
            val heard = java.util.concurrent.atomic.AtomicLong(System.nanoTime())
            val pull = launch(Dispatchers.IO) { requestStateFrom(peer) { heard.set(System.nanoTime()) } }
            while (pull.isActive) {
                val left = STATE_SYNC_STAGGER_MS - (System.nanoTime() - heard.get()) / 1_000_000
                if (left <= 0) break
                withTimeoutOrNull(left) { pull.join() }
            }
        }
    }

    internal fun join() {
        registerWithBootstrap()
        discoverFromBootstrap()
        lookUpContacts()
        helloAllPeers()
        requestStateFromPeers()
    }

    private fun registerWithBootstrap() {
        val reg = BootstrapRegister(from = addr, nick = nick).let {
            if (members.managed) it.copy(members = members.hash, key = keyState()) else it
        }
        for (seed in config.seeds) if (seed.isNotEmpty()) {
            send(seed, Kind.BOOTSTRAP_REGISTER, if (members.managed) reg.copy(seed = seed) else reg)
        }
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
        rosterRefused = roster.refused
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
            if (peerAddrs().isEmpty()) {
                discoverFromBootstrap()
                lookUpContacts()
            }
            helloAllPeers()
            members.flush()
            publishStatus()
            publishMembers()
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
                chat = talk.recent(),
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
        publishMembers()
    }

    private fun publishMembers() {
        _membersFlow.value = membersOverview()
    }

    private fun publishEntries() {
        synchronized(entriesLock) { _entries.value = store.entries() }
        publishStatus()
    }

    private fun publishPeers() {
        synchronized(lock) { _peerList.value = peers.values.sortedBy { it.addr } }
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
        synchronized(lock) { _chat.value = talk.recent() }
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
            keyFingerprint = codec.fingerprint,
            pskSet = members.keys.current.isNotEmpty(),
            key = keyStatus(),
            rosterRefused = rosterRefused,
            allowUnencrypted = config.allowUnencrypted,
            acceptedKeys = codec.acceptedKeys(),
            links = codec.links(),
            members = membersOverview(),
            unchecking = unchecking(),
            unproven = unproven(),
            barred = store.barred(),
            unruled = unruled(),
            exposed = if (members.secretive) store.exposed() else emptyList(),
            unprivate = unprivate(),
            configuredPort = config.port,
            boundPort = tr?.port ?: 0,
            streamListener = tr?.streamsAvailable ?: false,
            advertiseHost = config.advertiseHost,
            localIpv4 = localIpv4(),
            advertiseMismatch = advertiseMismatch(),
            dataFile = dataFile?.path ?: "",
            loadError = persister?.loadError ?: "",
            chatError = chatError,
            locked = locked,
            plainFiles = if (vault.seals && dataFile != null) Profiles.plainLeftovers(dataFile) else emptyList(),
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
            repairs = repairs.stats(),
            repairRate = config.repairRate,
            chatGaps = chatGapStats(),
            idConflicts = idConflicts(),
            impostors = impostors(),
            store = store.stats().copy(digestCursor = sweepSummary()),
            metrics = snapshot,
            topology = _topology.value,
            chatLines = talk.size,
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
