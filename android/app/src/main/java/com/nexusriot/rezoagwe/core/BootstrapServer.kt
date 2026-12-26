package com.nexusriot.rezoagwe.core

import com.nexusriot.rezoagwe.net.Packet
import com.nexusriot.rezoagwe.net.UdpTransport
import com.nexusriot.rezoagwe.net.readFrame
import com.nexusriot.rezoagwe.net.writeFrame
import com.nexusriot.rezoagwe.proto.BootstrapDiscover
import com.nexusriot.rezoagwe.proto.BootstrapPeer
import com.nexusriot.rezoagwe.proto.BootstrapRegister
import com.nexusriot.rezoagwe.proto.BootstrapRoster
import com.nexusriot.rezoagwe.proto.Codec
import com.nexusriot.rezoagwe.proto.Frame
import com.nexusriot.rezoagwe.proto.KeyRecord
import com.nexusriot.rezoagwe.proto.KeyState
import com.nexusriot.rezoagwe.proto.Keys
import com.nexusriot.rezoagwe.proto.Kind
import com.nexusriot.rezoagwe.proto.MemberRecord
import com.nexusriot.rezoagwe.proto.Members
import com.nexusriot.rezoagwe.proto.Rendezvous
import com.nexusriot.rezoagwe.proto.Role
import com.nexusriot.rezoagwe.proto.WireJson
import java.io.File
import java.net.Socket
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

data class BootstrapConfig(
    val port: Int = 9999,
    val nodeTimeoutMs: Long = 30_000,
    val psk: String = "",
    val cluster: String = Codec.DEFAULT_CLUSTER,
    val acceptPsks: List<String> = emptyList(),
    val allowUnencrypted: Boolean = false,
    /** Member ids whose decisions count. With [membersOnly], only members they approved get the list of nodes. */
    val admins: List<String> = emptyList(),
    val membersOnly: Boolean = false,
    /** Keys that [psk] replaced, for a rendezvous that is not told about changes itself. */
    val older: List<String> = emptyList(),
)

/** A registered node: where it is, what it calls itself, and when it last checked in. */
@Serializable
data class RosterEntry(
    val addr: String = "",
    val nick: String = "",
    val lastSeen: Long = 0,
)

@Serializable
private data class RosterFile(val nodes: List<RosterEntry> = emptyList())

data class BootstrapStatus(
    val running: Boolean = false,
    val port: Int = 0,
    val nodes: Int = 0,
    val uptimeSec: Long = 0,
    /** This rendezvous's own member id and role, when it is only for members. */
    val member: String = "",
    val role: String = "",
)

/**
 * The rendezvous service: it knows the set of node addresses, with [BootstrapConfig.membersOnly]
 * also who belongs, and nothing else — no KV data, no chat. Running it on a phone makes that phone the meeting point
 * for a LAN cluster.
 */
class BootstrapServer(
    var config: BootstrapConfig,
    private val dataFile: File?,
    private val scope: CoroutineScope,
    private val vault: Vault = Vault(),
) {
    /** Why the stored roster cannot be opened, or "". Until it is, the service does not start. */
    @Volatile var locked: String = ""
        private set
    private val lock = Any()
    /** Serialises roster writes: the UDP, stream and sweep threads all save. */
    private val saveLock = Any()
    private val nodes = LinkedHashMap<String, RosterEntry>()

    /** Who belongs, or null when nobody is checked. */
    @Volatile private var members: MemberList? = null
    @Volatile private var membersError = ""
    private val keyLock = Any()
    @Volatile private var codec = newCodec()
    private var transport: UdpTransport? = null
    private var startedAtMs = 0L
    private val jobs = mutableListOf<Job>()

    private val _roster = MutableStateFlow<List<RosterEntry>>(emptyList())
    val roster: StateFlow<List<RosterEntry>> = _roster.asStateFlow()

    private val _status = MutableStateFlow(BootstrapStatus())
    val status: StateFlow<BootstrapStatus> = _status.asStateFlow()

    init {
        load()
        publish()
    }

    val isRunning: Boolean get() = synchronized(lock) { transport != null }

    fun start() {
        synchronized(lock) {
            if (transport != null) return
            if (locked.isNotEmpty()) throw LockedException(locked)
            codec = newCodec()
            if (locked.isNotEmpty()) throw LockedException(locked)
            check(membersError.isEmpty()) { membersError }
            startedAtMs = System.currentTimeMillis()
            transport = UdpTransport(
                bindPort = config.port,
                onPacket = ::handlePacket,
                onStream = ::serveStream,
            )
        }
        jobs += scope.launch { sweepLoop() }
        publish()
    }

    fun stop() {
        val tr = synchronized(lock) { transport } ?: return
        jobs.forEach { it.cancel() }
        jobs.clear()
        tr.close()
        synchronized(lock) { transport = null }
        publish()
    }

    private fun newCodec(): Codec {
        val c = config
        members = null
        membersError = ""
        if (c.membersOnly && locked.isEmpty()) try {
            check(c.admins.isNotEmpty()) { "The rendezvous is only for members, and no administrator is set" }
            check(!c.allowUnencrypted) { "A rendezvous only for members cannot allow nodes that do not encrypt yet" }
            members = MemberList(dataFile?.let(MemberList::fileFor), vault, c.cluster, c.admins, nick = "rendezvous", psk = c.psk)
        } catch (e: LockedException) {
            locked = e.message!!
        } catch (e: Exception) {
            membersError = e.message ?: e.javaClass.simpleName
        }
        val m = members
        val codec = Codec(c.psk, c.cluster, c.acceptPsks, c.allowUnencrypted, identity = m?.self, alwaysSign = m != null)
        val keys = m?.keys ?: KeySet(c.psk, c.older)
        if (keys.older.isNotEmpty() || keys.current != c.psk) codec.setKeys(keys.current, keys.older, c.acceptPsks)
        return codec
    }

    /** Goes by a key that was changed, when it does not check members and so is not handed it. */
    fun adoptKeys(keys: KeySet) {
        config = config.copy(psk = keys.current, older = keys.older)
        if (members != null) return
        Codec.deriveKey(keys.current, config.cluster)
        codec.setKeys(keys.current, keys.older, config.acceptPsks)
    }

    /** Records (or refreshes) a node, reporting whether this was a new arrival. */
    fun register(addr: String, nick: String): Boolean {
        if (addr.isEmpty()) return false
        val isNew: Boolean
        var changed: Boolean
        synchronized(lock) {
            val previous = nodes[addr]
            isNew = previous == null
            val entry = RosterEntry(
                addr = addr,
                nick = nick.ifEmpty { previous?.nick.orEmpty() },
                lastSeen = System.currentTimeMillis() / 1000,
            )
            changed = isNew || previous?.nick != entry.nick
            nodes[addr] = entry
        }
        if (changed) save()
        publish()
        return isNew
    }

    fun removeStale(): List<RosterEntry> {
        val cutoff = System.currentTimeMillis() / 1000 - config.nodeTimeoutMs / 1000
        val removed = synchronized(lock) {
            val stale = nodes.values.filter { it.lastSeen < cutoff }
            stale.forEach { nodes.remove(it.addr) }
            stale
        }
        if (removed.isNotEmpty()) {
            save()
            publish()
        }
        return removed
    }

    /**
     * The roster as sent on the wire, minus the requester: a node has no use for
     * its own address.
     *
     * [seenAt] is the address this service observed the request arriving from.
     * It is the one fact about a joiner that only a rendezvous service holds, so
     * reporting it is not optional decoration: a node bound to a wildcard cannot
     * tell which of its addresses its packets leave by, and without this its
     * only clue that it advertises something unreachable is a loopback guess.
     */
    fun rosterFor(exclude: String, seenAt: String = ""): BootstrapRoster = synchronized(lock) {
        BootstrapRoster(
            peers = nodes.values
                .filter { it.addr != exclude }
                .sortedBy { it.addr }
                .map { BootstrapPeer(addr = it.addr, nick = it.nick, lastSeen = it.lastSeen) },
            seenAt = seenAt,
        )
    }

    private fun handlePacket(packet: Packet) {
        val frame = try {
            codec.decode(packet.data)
        } catch (e: Exception) {
            return // unauthenticated traffic on an open port is background noise
        }
        handle(frame, packet.from) { reply ->
            synchronized(lock) { transport }?.send(replyAddr(packet.from, frame.kind, String(frame.body)), reply)
        }
    }

    private fun serveStream(conn: Socket) {
        val frame = try {
            codec.decode(readFrame(conn.getInputStream()))
        } catch (e: Exception) {
            return
        }
        // A stream is dialled from an ephemeral source port, so only the host
        // of this address means anything — which is why the rule that consumes
        // it compares hosts. Formatted exactly as the datagram path formats
        // Packet.from, so a reader cannot tell which transport carried it.
        val from = conn.inetAddress?.hostAddress?.let { NodeEngine.joinHostPort(it, conn.port) } ?: ""
        handle(frame, from) { reply ->
            writeFrame(conn.getOutputStream(), reply)
        }
    }

    private fun handle(frame: Frame, from: String, reply: (ByteArray) -> Unit) {
        try {
            val body = String(frame.body)
            when (frame.kind) {
                Kind.BOOTSTRAP_REGISTER -> {
                    val reg = WireJson.decodeFromString<BootstrapRegister>(body)
                    if (reg.from.isNotEmpty()) {
                        introduce(frame, reg, reply)
                        if (refuses(frame, reg.from).isEmpty()) register(reg.from, reg.nick)
                    }
                }
                Kind.BOOTSTRAP_DISCOVER -> {
                    val req = WireJson.decodeFromString<BootstrapDiscover>(body)
                    // Asking for the roster is itself proof of life, so a joiner
                    // whose REGISTER was lost still ends up known.
                    val refused = refuses(frame, req.from)
                    if (req.from.isNotEmpty() && refused.isEmpty()) register(req.from, "")
                    var roster = rosterFor(req.from, from)
                    if (refused.isNotEmpty()) roster = roster.copy(refused = refused, peers = administrators(roster.peers, refused, frame))
                    reply(codec.message(Kind.BOOTSTRAP_ROSTER, roster).reply(frame))
                }
                Kind.MEMBERS -> members?.let { takeMembers(it, WireJson.decodeFromString<Members>(body).records) }
                Kind.KEYS -> members?.takeIf { it.belongs(frame.member) }?.let { takeKeys(it, WireJson.decodeFromString<Keys>(body).records) }
            }
        } catch (e: Exception) {
            // Malformed body: drop it.
        }
    }

    /** Why somebody does not get the list of nodes, or "". */
    private fun refuses(frame: Frame, claimed: String): String {
        val m = members ?: return ""
        return when {
            frame.member.isEmpty() -> "unsigned"
            m.role(frame.member) == Role.REMOVED -> "removed"
            !m.belongs(frame.member) -> "waiting"
            // Another member is at that address.
            claimed.isNotEmpty() && !m.at(NodeEngine.normalizeAddr(claimed), frame.member) -> "waiting"
            else -> ""
        }
    }

    private fun roleAt(m: MemberList, addr: String) = m.role(m.memberAt(NodeEngine.normalizeAddr(addr)))

    /**
     * The nodes somebody who waits may know about, so that they can ask to be let in.
     * A key that was changed is no introduction any more.
     */
    private fun administrators(peers: List<BootstrapPeer>, why: String, frame: Frame): List<BootstrapPeer> {
        val m = members
        if (m == null || why != "waiting" || codec.replaced(frame.key)) return emptyList()
        return peers.filter { roleAt(m, it.addr) == Role.ADMIN }
    }

    /**
     * Tells a node what this rendezvous does not know yet, when the node goes by
     * another list or key. Once the key was changed it answers every time: that is how
     * the nodes know that this rendezvous has it.
     */
    private fun introduce(frame: Frame, reg: BootstrapRegister, reply: (ByteArray) -> Unit) {
        val m = members ?: return
        if (frame.member.isEmpty()) return
        val key = m.keys.seq.takeIf { it > 0 }?.let { KeyState(it, codec.fingerprint) }
        if (m.selfRole == Role.RENDEZVOUS && reg.members == m.hash && key == null && (reg.key?.seq ?: 0) == 0L) return
        reply(codec.message(Kind.RENDEZVOUS, Rendezvous(reg.seed, m.hash, key, codec.sessionKey())).reply(frame))
    }

    // What could not be saved is used all the same, and asked for again after a restart.

    private fun takeMembers(m: MemberList, records: List<MemberRecord>) {
        if (!runCatching { m.merge(records) }.getOrDefault(true)) return
        // Whoever was removed must not be handed out until they time out.
        synchronized(lock) { nodes.keys.removeAll { roleAt(m, it) == Role.REMOVED } }
        save()
        publish()
    }

    private fun takeKeys(m: MemberList, records: List<KeyRecord>) {
        if (!runCatching { m.mergeKeys(records) }.getOrDefault(true)) return
        val codec = codec
        // Working a key out takes a while, and this may be the packet loop.
        scope.launch(Dispatchers.IO) {
            synchronized(keyLock) {
                val keys = m.keys
                Codec.deriveKey(keys.current, config.cluster)
                codec.setKeys(keys.current, keys.older, config.acceptPsks)
            }
            publish()
        }
    }

    /**
     * Where a datagram answer goes. The address a node advertises wins: a node
     * bound to a wildcard address is reachable there, while the source port of its
     * datagram may be ephemeral.
     */
    private fun replyAddr(from: String, kind: Byte, body: String): String {
        if (kind == Kind.BOOTSTRAP_DISCOVER) {
            val advertised = try {
                WireJson.decodeFromString<BootstrapDiscover>(body).from
            } catch (e: Exception) {
                ""
            }
            if (advertised.isNotEmpty()) return advertised
        }
        return from
    }

    private suspend fun sweepLoop() {
        val interval = (config.nodeTimeoutMs / 2).coerceAtLeast(1000)
        while (scope.isActive) {
            delay(interval)
            removeStale()
            publish()
        }
    }

    private fun load() {
        val file = dataFile ?: return
        if (!file.exists()) return
        try {
            // Every restored node's last-seen time is reset: the service was down,
            // so nobody could have checked in, and expiring the whole roster the
            // instant it loads would make persistence pointless.
            val now = System.currentTimeMillis() / 1000
            val opened = vault.open(Vault.ROSTER, file.readBytes())
            val saved = WireJson.decodeFromString<RosterFile>(String(opened.plain, Charsets.UTF_8))
            synchronized(lock) {
                saved.nodes.filter { it.addr.isNotEmpty() }.forEach {
                    nodes[it.addr] = it.copy(lastSeen = now)
                }
            }
            if (!opened.current) save()
        } catch (e: LockedException) {
            locked = "${file.path}: ${e.message}"
        } catch (e: Exception) {
            // A corrupt roster is not worth failing to start over.
        }
    }

    private fun save() {
        val file = dataFile?.takeIf { locked.isEmpty() } ?: return
        // One writer at a time, and the snapshot taken inside: two at once
        // interleaved in the same temporary file, and could leave the older
        // roster on disk.
        synchronized(saveLock) {
            try {
                val snapshot = synchronized(lock) { RosterFile(nodes.values.toList()) }
                file.parentFile?.mkdirs()
                val tmp = File(file.parentFile, file.name + ".tmp")
                tmp.writeBytes(vault.seal(Vault.ROSTER, WireJson.encodeToString(snapshot).toByteArray(Charsets.UTF_8)))
                if (!tmp.renameTo(file)) {
                    file.writeBytes(tmp.readBytes())
                    tmp.delete()
                }
            } catch (e: Exception) {
                // Best effort.
            }
        }
    }

    private fun publish() {
        synchronized(lock) { _roster.value = nodes.values.sortedBy { it.addr } }
        _status.value = BootstrapStatus(
            running = isRunning,
            port = config.port,
            nodes = _roster.value.size,
            uptimeSec = if (startedAtMs == 0L) 0 else (System.currentTimeMillis() - startedAtMs) / 1000,
            member = members?.self?.member.orEmpty(),
            role = members?.selfRole.orEmpty(),
        )
    }
}
