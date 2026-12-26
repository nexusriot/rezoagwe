package com.nexusriot.rezoagwe.core

import com.nexusriot.rezoagwe.proto.Role

/** How much attention a finding deserves. */
enum class Severity { OK, INFO, WARN, ERROR }

/**
 * One thing worth knowing about this node's health, phrased as what to do about
 * it. A counter on its own says a packet was dropped; a check says which
 * misconfiguration drops packets that way.
 */
data class HealthCheck(val severity: Severity, val title: String, val detail: String)

/**
 * How often one node id must change hands before it is reported. A node that
 * genuinely moved address rebinds once and stays; two nodes sharing an
 * identity rebind on every heartbeat either one sends.
 */
const val ID_CONFLICT_FLIPS = 3L

/**
 * How long a send failure stays a warning.
 *
 * Gossip runs every few seconds, so a device that has had nothing fail to send
 * in this long is one whose network came back. Past that the count is history:
 * it stays on the screen, as information, instead of holding a node that works
 * at "warning" for as long as it runs.
 */
const val SEND_ERROR_RECENT_WINDOW_MS = 120_000L

/** How long an entry may wait in a repair queue before that is reported. */
const val REPAIR_WAIT_WARN_SEC = 60L

/**
 * How long an address stays on the unknown-source list after its last packet.
 *
 * The list answers "who is talking to us wrongly *now*", and a misconfigured
 * node talks continuously, so it stays. One packet from an address that then
 * goes quiet is the other case entirely, and keeping those forever turned
 * every departure into a permanent anomaly.
 */
const val STRANGER_QUIET_WINDOW_MS = 300_000L

/** What this node has seen claim one node id. */
data class IdBinding(
    val addr: String,
    val other: String = "",
    val flips: Long = 0,
    val at: Long = 0,
)

/** One node id claimed by two different addresses. */
data class IdConflict(
    val id: String,
    val addrs: List<String>,
    val flips: Long,
    val at: Long,
)

/** Everything known about one peer, or about an address that talks to us without being one. */
data class PeerDiagnostics(
    val addr: String,
    val nick: String = "",
    val known: Boolean = true,
    val firstSeenMs: Long = 0,
    val lastSeenMs: Long = 0,
    val packetsOut: Long = 0,
    val packetsIn: Long = 0,
    val bytesOut: Long = 0,
    val bytesIn: Long = 0,
    val rejected: Long = 0,
    val sendErrors: Long = 0,
    /** Peers this one advertised when it last gossiped, -1 when it never has. */
    val advertisedPeers: Int = -1,
    val lastGossipMs: Long = 0,
)

data class StoreDiagnostics(
    val keys: Int = 0,
    val tombstones: Int = 0,
    val valueBytes: Long = 0,
    val clock: Long = 0,
    val historyKeys: Int = 0,
    val largestKey: String = "",
    val largestValueBytes: Int = 0,
    /** How far the per-peer anti-entropy sweeps have walked, as one readable line. */
    val digestCursor: String = "",
)

/**
 * A full picture of one node at one instant: identity, sockets, configuration,
 * per-peer traffic, store shape and the counters.
 *
 * Gathered in one place so a report can be read — or exported and sent — without
 * walking six screens, and so [healthChecks] can reason over all of it at once.
 */
data class NodeDiagnostics(
    val replicationWarnings: List<String> = emptyList(),
    val repairs: List<RepairStat> = emptyList(),
    val repairRate: Int = 0,
    val addr: String = "",
    val nick: String = "",
    val nodeId: String = "",
    val cluster: String = "",
    val keyFingerprint: String = "",
    val pskSet: Boolean = false,

    /** How far a change of that key has come. */
    val key: KeyStatus = KeyStatus(),

    /** Why the rendezvous gave no list of nodes, or "": unsigned, waiting or removed. */
    val rosterRefused: String = "",
    val allowUnencrypted: Boolean = false,
    /** The fingerprints of the other keys accepted. */
    val acceptedKeys: List<String> = emptyList(),
    /** How each node heard in the last half minute was heard. */
    val links: List<com.nexusriot.rezoagwe.proto.Link> = emptyList(),
    val members: MemberOverview = MemberOverview(),
    /** Members that have no administrators set, by address. */
    val unchecking: List<String> = emptyList(),
    /** Keys whose entry here no member signed, with administrators. */
    val unproven: List<String> = emptyList(),
    /** Keys whose value here a write rule did not let its signer write. */
    val barred: List<String> = emptyList(),
    /** Peers that do not know write rules, while there are any. */
    val unruled: List<String> = emptyList(),
    /** Keys whose value should be private and is not. */
    val exposed: List<String> = emptyList(),
    /** Peers that do not encrypt private values, while there are any. */
    val unprivate: List<String> = emptyList(),
    val configuredPort: Int = 0,
    val boundPort: Int = 0,
    val streamListener: Boolean = false,
    val advertiseHost: String = "",
    val localIpv4: String = "",
    /**
     * The address a rendezvous service saw this node's packets arrive from, when
     * it names a different host from the advertised one. The rendezvous is the
     * only component that can see this, so when it is set it outranks the
     * loopback heuristic below: that can say an address looks wrong, this says
     * which one is right.
     */
    val advertiseMismatch: String = "",
    /** The state file, and why it could not be read. */
    val dataFile: String = "",
    val loadError: String = "",
    /** Why some of the older chat could not be read. */
    val chatError: String = "",
    /** Why the stored state cannot be opened. */
    val locked: String = "",
    /** Files from before stored data was encrypted. */
    val plainFiles: List<String> = emptyList(),
    val persistence: PersistenceHealth = PersistenceHealth(enabled = false),
    val running: Boolean = false,
    val startedAtMs: Long = 0,
    val uptimeSec: Long = 0,
    val gossipIntervalMs: Long = 0,
    val heartbeatIntervalMs: Long = 0,
    val evictThresholdMs: Long = 0,
    val sweepIntervalMs: Long = 0,
    val tombstoneTtlSec: Long = 0,
    val seeds: List<String> = emptyList(),
    val peers: List<PeerDiagnostics> = emptyList(),
    /** Addresses that sent us packets without being peers — a NAT or an advertise-host mismatch. */
    val strangers: List<PeerDiagnostics> = emptyList(),
    /** Each author's chat delivery record. Chat is the one payload with no
     *  digest behind it, so a missing line leaves no trace in the store. */
    val chatGaps: List<ChatGapStat> = emptyList(),
    /** Node ids seen claimed by more than one address. */
    val idConflicts: List<IdConflict> = emptyList(),
    /** Peer addresses seen claiming this node's own id. */
    val impostors: List<String> = emptyList(),
    val store: StoreDiagnostics = StoreDiagnostics(),
    val metrics: MetricsSnapshot = MetricsSnapshot(),
    val topology: Topology = Topology(),
    val chatLines: Int = 0,
    val activityLines: Int = 0,
)

/**
 * Turns a diagnostics snapshot into the short list of things actually wrong.
 *
 * Pure on purpose: every rule here is a claim about the protocol ("auth failures
 * mean a key mismatch"), and a claim like that is worth a test.
 */
/**
 * The saved-state line, worded as the desktop words it. It printed the raw
 * epoch ("Last save: 1792946341473 ms UTC") and a leading space whenever there
 * was no error to put in front of it.
 */
internal fun persistenceDetail(p: PersistenceHealth): String {
    val last = if (p.lastSuccessMs > 0) java.time.Instant.ofEpochMilli(p.lastSuccessMs).toString() else "never"
    val detail = "Mode: ${p.mode}; durable: ${p.durable}; Last save: $last; pending: ${p.pending}; " +
        "recovery: ${p.recoveryFile.ifEmpty { "none" }}"
    return if (p.error.isEmpty()) detail else "${p.error} $detail"
}

fun healthChecks(
    d: NodeDiagnostics,
    nowMs: Long,
    device: DeviceReport? = null,
): List<HealthCheck> {
    val checks = mutableListOf<HealthCheck>()
    for (warning in d.replicationWarnings) checks += HealthCheck(Severity.WARN,"Replication limits differ",warning)
    for (r in d.repairs) {
        if (r.oldestSec < REPAIR_WAIT_WARN_SEC) continue
        val why = if (d.repairRate > 0) {
            "Repairs to all peers together are limited to ${d.repairRate} bytes a second in Settings. If " +
                "other peers are repaired quickly, the connection to this one is slow."
        } else {
            "The connection to it is slow or stalled. Other peers are not held up."
        }
        checks += HealthCheck(
            Severity.WARN,
            "Repairs to ${r.addr} are backing up",
            "${r.queued} entries it lacks are waiting, one of them for ${r.oldestSec}s, and " +
                "${r.bytesPerSec} bytes a second get through. $why",
        )
    }
    val p = d.persistence
    if (p.enabled) checks += HealthCheck(
        if (p.error.isNotEmpty()) Severity.ERROR else if (p.pending) Severity.INFO else Severity.OK,
        if (p.error.isNotEmpty()) "State is not safely saved" else if (p.pending) "State save pending" else "State saved",
        persistenceDetail(p),
    )
    val m = d.metrics

    // The phone's own state comes first, because when it is the cause every
    // check below it is a guess. `deviceReport` was collected for exactly this
    // — "the usual causes are not in the protocol at all" — and then read by
    // nothing: with Wi-Fi off the Device card said `network none` while Health
    // blamed "a peer address that no longer routes, or Wi-Fi dropping" and sent
    // the user to check a bootstrap that was fine.
    val offline = device != null && device.transport == "none"
    if (offline) {
        checks += HealthCheck(
            Severity.ERROR,
            "This device has no network",
            "Android reports no active connection, so nothing this node sends can leave the " +
                "device and no peer can reach it. The send errors and missing peers below follow " +
                "from that, not from the cluster's configuration. Reconnect to Wi-Fi.",
        )
    }
    if (device != null && device.powerSaveMode) {
        checks += HealthCheck(
            Severity.WARN,
            "Battery saver is on",
            "Power saving can stretch or freeze the gossip timers while the screen is off, and " +
                "peers evict this node ${d.evictThresholdMs / 1000}s after its last packet.",
        )
    }

    if (d.plainFiles.isNotEmpty()) {
        checks += HealthCheck(
            Severity.WARN,
            "${d.plainFiles.size} older file(s) are not encrypted",
            "They are from before stored data was encrypted, or were set aside, and this node does not use them any " +
                "more: ${d.plainFiles.joinToString(", ")}. Nothing but this app can read them, and clearing its " +
                "storage removes them along with everything else.",
        )
    }
    if (d.locked.isNotEmpty()) {
        checks += HealthCheck(
            Severity.ERROR,
            "The stored data is locked",
            "${d.locked}. Nothing was changed, and nothing is saved until it is opened. Enter the recovery key in Settings.",
        )
    }

    if (!d.running) {
        checks += HealthCheck(
            Severity.INFO,
            "Node stopped",
            "Nothing is gossiping. Start the node on the Peers tab.",
        )
    }

    if (m.authFailures > 0) {
        checks += HealthCheck(
            Severity.ERROR,
            "${m.authFailures} packet(s) failed authentication",
            "Something on this network frames packets with a different key: check that every node " +
                "shares the pre-shared key and the cluster name \"${d.cluster}\" " +
                "(key fingerprint ${d.keyFingerprint}).",
        )
    }

    for (peerAddr in d.impostors) {
        checks += HealthCheck(
            Severity.ERROR,
            "$peerAddr is using this node's identity",
            "That peer announces node id ${d.nodeId}, which is this node's. A node generates its " +
                "id once and keeps it, so the two are running from copies of one state file. Every " +
                "version both write is stamped with the same id, so their writes to a shared key " +
                "compare equal, neither replica accepts the other, and the values stay different " +
                "for good. Stop one and delete its state file so it starts with a fresh identity.",
        )
    }

    for (c in d.idConflicts) {
        // One rebinding is what a node changing address looks like.
        if (c.flips < ID_CONFLICT_FLIPS) continue
        checks += HealthCheck(
            Severity.ERROR,
            "node id ${c.id.take(8)} is claimed by ${c.addrs[0]} and ${c.addrs[1]}",
            "The claim has moved between those addresses ${c.flips} times. A node that changed " +
                "address would rebind once; repeated rebinding means both are live and sharing one " +
                "identity, so their writes compare equal and any key they both set stays split " +
                "permanently. Stop one and delete its state file.",
        )
    }

    if (m.skewDrops > 0) {
        checks += HealthCheck(
            Severity.ERROR,
            "${m.skewDrops} packet(s) dropped for clock skew",
            "A peer's clock differs from this device's by more than 30s. Packets outside that window " +
                "are refused as replays, so the two cannot talk until a clock is corrected.",
        )
    }

    if (m.malformedDrops > 0) {
        checks += HealthCheck(
            Severity.WARN,
            "${m.malformedDrops} malformed packet(s)",
            "Authenticated frames whose body did not parse. Usually a peer running an older or newer " +
                "protocol version.",
        )
    }

    if (m.chatUnsolicited > 0 || m.chatSelfAttributed > 0) {
        // Both are refusals, so nothing is broken here — but neither has a
        // legitimate cause. A backlog only ever answers a request this node
        // made, and no peer ever echoes this node its own lines. Left
        // unchecked these are exactly the frames that used to raise an
        // author's sequence out of reach and silence them here for good.
        checks += HealthCheck(
            Severity.WARN,
            "${m.chatUnsolicited + m.chatSelfAttributed} chat frame(s) refused as malformed repair",
            "${m.chatUnsolicited} backlog line(s) nobody asked for and ${m.chatSelfAttributed} " +
                "line(s) claiming to be written by this node. Both were dropped, and neither has " +
                "a legitimate cause: a backlog only answers a request this node made, and no peer " +
                "echoes a node its own lines. Some peer is running something that does not match " +
                "the protocol.",
        )
    }

    if (d.chatGaps.isNotEmpty()) {
        // Chat is the one payload with no digest behind it, so a line that
        // never arrived leaves nothing in the store to compare. Before the
        // sequence existed this was not a quiet failure, it was an invisible
        // one: the author's log said sent, every receiver simply never had it,
        // and no counter moved at either end.
        val lost = d.chatGaps.sumOf { it.lost }
        val outstanding = d.chatGaps.sumOf { it.outstanding.toLong() }
        val worst = d.chatGaps.firstOrNull { it.lost > 0 }?.let { g -> g.nick.ifEmpty { g.addr } }
        when {
            lost > 0 -> checks += HealthCheck(
                Severity.WARN,
                "$lost chat line(s) lost",
                "These will not arrive: the author no longer holds them, or never answered a " +
                    "request for them. Unlike a key, a chat line has no digest to repair it from " +
                    "a third party, only its author can re-send it, and only while it is still " +
                    "in that node's ring." +
                    (if (worst != null) " The earliest were from $worst." else ""),
            )
            outstanding > 0 -> checks += HealthCheck(
                Severity.INFO,
                "$outstanding chat line(s) not yet arrived",
                "A gap in an author's sequence. Most are a reordering that closes on its own; " +
                    "the rest are asked for on the next gossip tick.",
            )
        }
    }

    if (m.kvRefused > 0) {
        // The only condition here that no amount of gossip repairs: a peer
        // holds entries this store has declined, so the two stay divergent
        // until a limit moves. The anti-entropy sweep will offer the same
        // entries every ten seconds for as long as the node runs.
        checks += HealthCheck(
            Severity.ERROR,
            "${m.kvRefused} remote update(s) refused by this node's limits",
            "This node refused remote updates its store would not hold — a value over the " +
                "configured value limit, a key past the key limit, or an entry too large to " +
                "replicate at all. They are not stale and will not arrive later: the peers that " +
                "hold them stay divergent from this node until a limit is raised or keys are " +
                "freed. Verify replicas names the buckets that differ.",
        )
    }

    if (m.replayDrops > 0) {
        checks += HealthCheck(
            Severity.INFO,
            "${m.replayDrops} replayed packet(s) ignored",
            "The same nonce arrived twice. Duplicated datagrams are normal on a lossy network; a " +
                "steadily climbing count is not.",
        )
    }

    if (m.sendErrors > 0) {
        val last = m.lastSendError
        // Whether anything is wrong *now* is a separate question from whether
        // anything ever went wrong. On a phone the two come apart constantly:
        // Wi-Fi power saving, roaming between access points and Doze all make
        // a send fail for a moment, and the counter never comes back down. A
        // tablet replicating happily in a four-node cluster was still warning
        // about failures minutes old — and a warning that cannot clear is one
        // the reader learns to scroll past, which costs the real ones their
        // only chance of being read. Sending from the UI thread is exempt: it
        // is a bug in this app rather than weather, and it does not heal.
        val recent = last == null || last.onMainThread ||
            nowMs - last.atMs <= SEND_ERROR_RECENT_WINDOW_MS
        checks += HealthCheck(
            when {
                last?.onMainThread == true -> Severity.ERROR
                !recent -> Severity.INFO
                else -> Severity.WARN
            },
            if (recent) "${m.sendErrors} send error(s)" else "${m.sendErrors} send error(s), none recent",
            when {
                offline ->
                    "This device has no network, so nothing could leave it. Nothing here points at " +
                        "a peer address or at the cluster's configuration." +
                        (if (last == null) "" else " Last: $last.")
                last == null ->
                    "Datagrams could not leave the device — usually a peer address that no longer " +
                        "routes, or Wi-Fi dropping while the node stays up."
                // Worth its own wording: the packets are not lost on the network, they
                // were never handed to it, and no amount of looking at Wi-Fi will show that.
                last.onMainThread ->
                    "Datagrams were sent from the UI thread, which Android refuses — this is a bug " +
                        "in the app, not the network. The writes survive locally and reach peers " +
                        "only on the next anti-entropy round. Last: $last."
                // Also worth its own wording: an oversized frame and an
                // unroutable peer both arrive here as "send error", and the
                // advice is opposite. Blaming the route for the first sends
                // the reader to check an address that is perfectly fine.
                last.oversize ->
                    "A frame too large for one datagram could not be sent. Nothing is wrong with " +
                        "the route: an entry this big travels over a stream instead, and that did " +
                        "not work. " +
                        (
                            if (d.streamListener) {
                                "The peer's stream port is the thing to look at: a firewall that " +
                                    "passes UDP and blocks TCP looks exactly like this."
                            } else {
                                "This device has no stream listener, which is why — see the check below."
                            }
                            ) +
                        " Until it does, that entry cannot reach that peer by any path, and the " +
                        "replicas stay divergent however long anti-entropy runs. Last: $last."
                !recent ->
                    "Nothing has failed to leave this device in the last " +
                        "${SEND_ERROR_RECENT_WINDOW_MS / 60_000}m, so this is history rather than " +
                        "a fault to chase. Wi-Fi power saving and roaming between access points " +
                        "both look like this. Last: $last."
                else ->
                    "Datagrams could not leave the device — usually a peer address that no longer " +
                        "routes, or Wi-Fi dropping while the node stays up. Last: $last."
            },
        )
    }

    // Counted since the beginning and explained by nothing: on a tablet with a
    // wrong key, five stream errors against an unreachable seed raised not one
    // word. The stream is the only path for a value too big for a datagram and
    // for a whole-store sync on join, so a node whose streams fail is not
    // slightly degraded.
    if (m.streamErrors > 0) {
        checks += HealthCheck(
            Severity.WARN,
            "${m.streamErrors} stream (TCP) error(s)",
            "A stream to a peer or a seed failed. Datagrams and streams share a port number but " +
                "not a protocol, so a firewall that passes UDP and blocks TCP looks exactly like " +
                "this. Until it works, a joiner falls back to the bounded datagram state sync, and " +
                "any entry too large for one datagram cannot replicate at all.",
        )
    }

    if (d.running && !d.streamListener) {
        checks += HealthCheck(
            Severity.WARN,
            "No stream listener on port ${d.configuredPort}",
            "Another app holds the TCP port, so large state syncs fall back to datagrams and a big " +
                "keyspace may take several gossip rounds to converge." +
                if (m.lastSendError?.oversize == true) {
                    " It is also why the oversized frame above had nowhere to go: the stream is the " +
                        "only path for an entry that does not fit a datagram."
                } else {
                    ""
                },
        )
    }

    if (d.running && d.peers.isEmpty()) {
        checks += if (d.seeds.isEmpty()) {
            HealthCheck(
                Severity.WARN,
                "No peers and no seeds",
                "A node with no bootstrap seed only ever learns peers that contact it first. Add a " +
                    "seed in Settings, or run the Bootstrap role here and point the others at this device.",
            )
        } else {
            HealthCheck(
                Severity.WARN,
                "No peers learned from ${d.seeds.size} seed(s)",
                if (offline) {
                    "The seeds ${d.seeds.joinToString(", ")} could not be reached because this device " +
                        "has no network. There is nothing to check about the bootstrap or the key " +
                        "until it is back."
                } else {
                    "The seeds ${d.seeds.joinToString(", ")} answered nothing. Check the bootstrap is " +
                        "running, that this device is on the same network, that the cluster name and key " +
                        "match, and that it is not a version from before encryption."
                },
            )
        }
    }

    // Reported before anything else that could be a *consequence* of it: a node
    // that started empty will also look like one that has fallen behind.
    if (d.chatError.isNotEmpty()) checks += HealthCheck(Severity.WARN, "Some older chat could not be read", "${d.chatError}. Everything else was loaded.")
    if (d.loadError.isNotEmpty()) {
        checks += HealthCheck(
            Severity.ERROR,
            "State file could not be read",
            "${d.dataFile} did not parse (${d.loadError}), so this node started with an empty store " +
                "and a new identity. The original is retained for recovery, or saves are blocked if retention failed. Its " +
                "earlier writes are outranked until anti-entropy refills it from a peer, and every " +
                "chat line it has said before now reads as coming from a different author.",
        )
    }

    val loopback = d.addr.startsWith("127.") || d.addr.startsWith("localhost:")

    // The rendezvous service is the one component that sees where this node's
    // packets actually come from, so when it has told us, that outranks the
    // heuristics below: they can say "that address looks wrong" and only this
    // can say which address is right.
    //
    // Except with the radio off. A device with no network advertises loopback
    // because it has nowhere else to advertise, and the address a rendezvous
    // saw before the outage describes where this node *used to be*. Reported
    // then, it tells someone whose Wi-Fi has dropped to hard-code the address
    // they had — advice that is wrong now and still wrong on the next network.
    // The loopback rule below says the useful thing: reconnect.
    if (d.advertiseMismatch.isNotEmpty() && !offline) {
        val suggestion = NodeEngine.hostOf(d.advertiseMismatch)
            .takeIf { it.isNotEmpty() }
            ?.let { "$it:${d.configuredPort}" }
            ?: d.advertiseMismatch
        checks += HealthCheck(
            Severity.ERROR,
            "Advertising an address the cluster does not see this node at",
            "Peers are told to reach this node at ${d.addr}, and the rendezvous service received " +
                "its packets from ${d.advertiseMismatch}. Every peer resolves what it is told, so " +
                "they are reaching somewhere else — usually their own loopback. Set the advertise " +
                "host in Settings to ${NodeEngine.hostOf(d.advertiseMismatch)}, which makes this " +
                "node $suggestion.",
        )
    } else if (d.running && loopback) {
        checks += HealthCheck(
            Severity.WARN,
            "Advertising a loopback address",
            "Peers are told to reach this node at ${d.addr}, which only resolves to this device. " +
                "Connect to a network, or set an advertise host in Settings.",
        )
    }

    if (d.advertiseMismatch.isEmpty() &&
        d.advertiseHost.isNotEmpty() && d.localIpv4 != d.advertiseHost && !loopback
    ) {
        checks += HealthCheck(
            Severity.INFO,
            "Advertise host is overridden",
            "Peers are told ${d.advertiseHost}, while this device's own address is ${d.localIpv4}. " +
                "That is right behind a port forward and wrong on a plain LAN.",
        )
    }

    if (d.strangers.isNotEmpty()) {
        checks += HealthCheck(
            Severity.INFO,
            "${d.strangers.size} address(es) sent packets without being a peer",
            "Traffic from ${d.strangers.take(3).joinToString(", ") { it.addr }} — a node whose advertised " +
                "address differs from the one its packets come from, which is what a NAT or a wrong " +
                "advertise host looks like.",
        )
    }

    val stale = d.peers.filter {
        d.evictThresholdMs > 0 && it.lastSeenMs > 0 && nowMs - it.lastSeenMs > d.evictThresholdMs / 2
    }
    if (stale.isNotEmpty()) {
        checks += HealthCheck(
            Severity.WARN,
            "${stale.size} peer(s) going stale",
            "No packet from ${stale.take(3).joinToString(", ") { it.nick.ifEmpty { it.addr } }} for over half " +
                "the eviction window. They will be dropped from the cluster shortly.",
        )
    }

    val silent = d.peers.filter { it.packetsIn == 0L && it.packetsOut > 0 }
    if (silent.isNotEmpty()) {
        checks += HealthCheck(
            Severity.ERROR,
            "${silent.size} peer(s) never answered",
            "This node sends to ${silent.take(3).joinToString(", ") { it.addr }} and receives nothing back. " +
                "One-way UDP like this is a firewall or a wrong advertised port, not packet loss.",
        )
    }

    val components = d.topology.components()
    if (components.size > 1) {
        checks += HealthCheck(
            Severity.ERROR,
            "Cluster looks partitioned into ${components.size} groups",
            "Known nodes split as " + components.joinToString(" | ") { "${it.size}" } +
                ". Each group converges on its own and diverges from the others until a link is restored.",
        )
    }

    val unconfirmed = d.topology.unconfirmed()
    if (unconfirmed.isNotEmpty()) {
        checks += HealthCheck(
            Severity.INFO,
            "${unconfirmed.size} link(s) claimed by one end only",
            "Gossip carries each node's own peer list, so a link either end has not yet reported stays " +
                "unconfirmed. Normal shortly after a node joins.",
        )
    }

    if (d.tombstoneTtlSec == 0L && d.store.tombstones > 0) {
        checks += HealthCheck(
            Severity.INFO,
            "${d.store.tombstones} tombstone(s) kept forever",
            "Deletes replicate as tombstones and are never reclaimed while the GC age is 0. Set one " +
                "in Settings if deletes are frequent — it has to exceed the longest outage you " +
                "expect a node to come back from. A node that was away longer still holds the " +
                "value, and pushes it back once the tombstone is gone, silently undoing the delete.",
        )
    }

    // The other half of that advice, which nothing said once it was taken. A
    // reclaimed tombstone is the only record that a key was deleted, so the
    // undoing it warns about leaves no trace at all: the delete is reversed on
    // every replica and the consistency check calls the result converged,
    // because it is. It cannot be detected after the fact — a node cannot tell
    // a resurrection from someone writing the key again — so the exposure is
    // named while it is configured, which is the only honest moment.
    if (d.tombstoneTtlSec > 0) {
        checks += HealthCheck(
            Severity.INFO,
            "Tombstones are reclaimed after ${d.tombstoneTtlSec}s",
            "A delete is remembered for ${d.tombstoneTtlSec}s and then forgotten. A node that is " +
                "away for longer comes back still holding the value, and the delete is undone on " +
                "every replica with nothing to report it — the cluster converges on the " +
                "resurrected value. Keep the age above the longest outage a node can return from, " +
                "or set it to 0 and let tombstones accumulate.",
        )
    }

    checks += encryptionChecks(d)
    checks += memberChecks(d)
    checks += joiningChecks(d, nowMs)

    // A stopped node already says so; a second line claiming health would only
    // dilute it.
    if (d.running && checks.none { it.severity == Severity.WARN || it.severity == Severity.ERROR }) {
        checks.add(
            0,
            HealthCheck(
                Severity.OK,
                "Node looks healthy",
                "${d.peers.size} peer(s), ${d.store.keys} key(s), no dropped packets.",
            ),
        )
    }
    return checks
}

private fun names(list: List<String>) =
    if (list.size <= 5) list.joinToString(", ") else "${list.take(5).joinToString(", ")} and ${list.size - 5} more"

private fun joiningChecks(d: NodeDiagnostics, nowMs: Long): List<HealthCheck> = buildList {
    fun check(severity: Severity, title: String, detail: String) = add(HealthCheck(severity, title, detail))
    when (d.rosterRefused) {
        "unsigned" -> check(Severity.ERROR, "The rendezvous only serves members",
            "It goes by administrators and this node by none, so it is given no list of nodes. Join with an invitation, or enter " +
                "the same administrators in Settings.")
        "removed" -> check(Severity.ERROR, "The rendezvous does not serve this node", "An administrator removed it from the cluster.")
    }
    val k = d.key
    if (k.seq == 0L) return@buildList
    val old = k.behind.filter { it.old }.map { it.addr }
    val slow = k.behind.filter { !it.old && !it.rendezvous }.map { it.addr }
    val seeds = k.behind.filter { it.rendezvous }.map { it.addr }
    // The others take a few seconds, which is nothing to report.
    val settled = nowMs / 1000 - k.at > KEY_CHANGE_SECONDS
    if (old.isNotEmpty()) {
        check(Severity.WARN, "${old.size} member(s) cannot take the new pre-shared key",
            "${names(old)}: an older version. They are still talked to with the old key, and what goes to them outside temporary " +
                "keys can be read by whoever has that. Upgrade them.")
    }
    if (slow.isNotEmpty() && settled) {
        check(Severity.WARN, "${slow.size} member(s) do not have the new pre-shared key",
            "${names(slow)}. They were offered it and still use the old one. If they go by another administrator they do not take it.")
    }
    if (seeds.isNotEmpty() && settled) {
        check(Severity.WARN, "A rendezvous does not have the new pre-shared key",
            "${names(seeds)}. Whoever has the old key can still ask it for the addresses of the nodes. Have it serve only members " +
                "(-admin, or in Settings of the app that runs it) and approve it.")
    }
    if (k.away.isNotEmpty()) {
        check(Severity.INFO, "${k.away.size} member(s) get the new pre-shared key when they return",
            "${names(k.away)}. They prove who they are with their own key. Whoever is not coming back is better removed.")
    }
}

/** How long a changed key takes to reach everybody that is here, generously. */
private const val KEY_CHANGE_SECONDS = 60

private fun memberChecks(d: NodeDiagnostics): List<HealthCheck> = buildList {
    fun check(severity: Severity, title: String, detail: String) = add(HealthCheck(severity, title, detail))
    val m = d.members
    if (m.loadError.isNotEmpty()) {
        check(Severity.WARN, "This node's member key could not be read",
            "${m.loadError}. It made a new one, so in a cluster with administrators it has to be approved again.")
    }
    if (m.saveError.isNotEmpty()) {
        check(Severity.WARN, "This node's member key and list are not saved",
            "${m.saveError}. It is tried again. After a restart before that works, this node could have a new key and " +
                "have to be approved again.")
    }
    if (!m.managed) {
        if (m.invited.isNotEmpty()) {
            check(Severity.ERROR, "This cluster has administrators, and this node does not know them",
                "Other nodes only talk to members that an administrator approved. If ${m.invited} is one you trust, " +
                    "enter it under Administrators in Settings, and have it approve ${m.self}.")
        }
        return@buildList
    }
    when (m.role) {
        "" -> check(Severity.ERROR, "This node is waiting to be approved",
            "Nothing is sent to it or taken from it until an administrator approves member ${m.self}.")
        Role.REMOVED -> check(Severity.ERROR, "An administrator removed this node",
            "The others no longer talk to it. What it had stored is still here, and it cannot write.")
        Role.RENDEZVOUS -> check(Severity.ERROR, "This node was approved as a rendezvous",
            "So nothing is sent to it. On an administrator's node, approve it again.")
        Role.READER -> check(Severity.INFO, "This node is read-only",
            "An administrator approved it for reading and chat. Writes made here are refused.")
    }
    if (m.waiting.isNotEmpty()) {
        check(Severity.WARN, "${m.waiting.size} node(s) ask to join",
            names(m.waiting.map { "${it.nick} (${it.addr}, member ${it.member})" }) + ". " +
                if (m.admin) "Compare the member id with what that node shows, then approve it on the Peers screen, or ignore it."
                else "Decide on an administrator's node.")
    }
    if (d.unchecking.isNotEmpty()) {
        check(Severity.WARN, "${d.unchecking.size} member(s) check nobody",
            "${names(d.unchecking)}: no administrators are set there, so they take writes from anybody with the " +
                "pre-shared key and pass them on as members. Set the same administrators on every node.")
    }
    if (d.unproven.isNotEmpty()) {
        check(Severity.WARN, "${d.unproven.size} key(s) are not signed by a member",
            "${names(d.unproven)}. They were stored before members were checked, or by somebody who is no member now. " +
                "They stay readable here and are not passed on. If the values are right, \"Sign them\" on the Peers " +
                "screen signs them as this node's.")
    }
    if (d.barred.isNotEmpty()) {
        check(Severity.WARN, "${d.barred.size} value(s) here are not by anybody who may write them",
            "${names(d.barred)}. They were stored before a write rule for them came. No other node takes them, and they " +
                "are replaced when one has another value. If they are right, an administrator or a member the rule " +
                "names can write them again.")
    }
    if (d.unruled.isNotEmpty()) {
        check(Severity.WARN, "${d.unruled.size} member(s) do not know write rules",
            "${names(d.unruled)}: an older version, which takes any member's writes. Other nodes still refuse what the " +
                "rules do not allow, but these can hold different values until they are upgraded.")
    }
    if (d.exposed.isNotEmpty()) {
        check(Severity.WARN, "${d.exposed.size} value(s) should be private and are not",
            "${names(d.exposed)}. A node wrote them that did not know the prefix is private. Every member can read them. " +
                "Writing them again, or choosing the readers again on an administrator's node, encrypts them.")
    }
    if (d.unprivate.isNotEmpty()) {
        check(Severity.WARN, "${d.unprivate.size} member(s) do not encrypt private values",
            "${names(d.unprivate)}: an older version. What they write under a private prefix can be read by every " +
                "member. Upgrade them.")
    }
    for (p in d.members.privates.filter { d.members.admin && it.readable && it.without.isNotEmpty() }) {
        check(Severity.WARN, "${p.without.size} administrator(s) cannot read the values under \"${p.prefix}\"",
            "${names(p.without)}: this node had not heard them when the readers were chosen. Choose them again once they " +
                "are connected.")
    }
    if (d.metrics.kvBarred > 0) {
        check(Severity.INFO, "${d.metrics.kvBarred} update(s) refused by a write rule",
            "Their signer may not change those keys. A few are normal right after a rule is made; if it goes on, the " +
                "activity feed names the keys.")
    }
    if (d.metrics.kvUnproven > 0) {
        check(Severity.WARN, "${d.metrics.kvUnproven} update(s) refused because no member signed them",
            "Somebody passed them on: a node without administrators set, or one that made them up. Diagnostics there " +
                "name the keys, if it holds them itself.")
    }
    if (d.metrics.memberImpostors > 0) {
        check(Severity.WARN, "${d.metrics.memberImpostors} packet(s) claimed to be from another member",
            "They were refused; the activity feed names who signed them. A node that got a new key while keeping its " +
                "address causes a few of these for half a minute.")
    }
}

private fun encryptionChecks(d: NodeDiagnostics): List<HealthCheck> = buildList {
    val plain = d.links.filterNot { it.encrypted }.map { it.addr }
    val otherKey = d.links.filter { it.encrypted && it.key in d.acceptedKeys }.map { it.addr }
    val peers = d.peers.map { it.addr }.toSet()
    val lasting = d.links.filter { it.encrypted && !it.temporary && it.addr in peers }.map { it.addr }
    if (lasting.isNotEmpty()) {
        add(HealthCheck(
            Severity.INFO,
            "${lasting.size} node(s) use no temporary keys",
            "${names(lasting)}: an older version. What is sent to them can be read by anybody who records it now and " +
                "learns the pre-shared key one day.",
        ))
    }
    if (d.allowUnencrypted && plain.isNotEmpty()) {
        add(HealthCheck(
            Severity.WARN,
            "${plain.size} node(s) do not encrypt yet",
            "${names(plain)}: a version from before encryption. What is sent to and from them can be read on the " +
                "network. Upgrade them, then stop allowing nodes that do not encrypt, everywhere.",
        ))
    } else if (d.allowUnencrypted) {
        add(HealthCheck(
            Severity.WARN,
            "Unencrypted packets are still allowed",
            "Every node heard in the last half minute encrypts. If no other node is waiting to be upgraded, stop " +
                "allowing nodes that do not encrypt in Settings: until then packets to a node not heard from yet " +
                "can be read on the network, and binary values are refused.",
        ))
    } else if (plain.isNotEmpty()) {
        add(HealthCheck(
            Severity.WARN,
            "${plain.size} node(s) refused because they do not encrypt",
            "${names(plain)}: a version from before encryption, or one that still allows them and has not heard " +
                "this node. Upgrade them, or allow nodes that do not encrypt in Settings until they are.",
        ))
    }
    if (otherKey.isNotEmpty()) {
        add(HealthCheck(
            Severity.INFO,
            "${otherKey.size} node(s) use another accepted key",
            "${names(otherKey)}. This node sends with key ${d.keyFingerprint}. While the cluster moves to a new " +
                "key, keep accepting the old one until this is gone.",
        ))
    } else if (d.acceptedKeys.isNotEmpty()) {
        add(HealthCheck(
            Severity.INFO,
            "No node uses the other accepted key",
            "Key ${d.acceptedKeys.joinToString(", ")} is accepted beside this node's own, ${d.keyFingerprint}, and " +
                "nobody heard in the last half minute used it. If the move to a new key is finished, remove it " +
                "from Settings.",
        ))
    }
    if (!d.pskSet) {
        add(HealthCheck(
            Severity.INFO,
            "No pre-shared key",
            "The key comes from the cluster name alone. That keeps two clusters on one network apart but provides " +
                "no secrecy: anyone who knows the name can read and write.",
        ))
    }
}

/** The diagnostics snapshot as text, for pasting into a bug report. */
fun NodeDiagnostics.asReport(nowMs: Long): String = buildString {
    appendLine("rezoagwe node diagnostics")
    appendLine("addr            $addr")
    appendLine("nick            $nick")
    appendLine("node id         $nodeId")
    appendLine("cluster         $cluster (key ${keyFingerprint}${if (pskSet) ", psk set" else ", no psk"})")
    appendLine(
        "encryption      ${if (allowUnencrypted) "not required (nodes that do not encrypt are allowed)" else "required"}" +
            if (acceptedKeys.isEmpty()) "" else ", also accepting key ${acceptedKeys.joinToString(", ")}",
    )
    appendLine(
        "members         " + (
            if (!members.managed) "not checked (Settings)"
            else "${members.members.size} member(s), ${members.waiting.size} waiting; this node: ${members.role.ifEmpty { "waiting" }}"
            ) + ", ${members.self}",
    )
    if (key.seq > 0) {
        appendLine("key changes     ${key.seq}, last ${java.time.Instant.ofEpochSecond(key.at)}; ${key.behind.size} here without it, ${key.away.size} away")
    }
    appendLine(
        "stored data     " + when {
            !persistence.enabled -> "nothing is stored"
            persistence.encrypted -> "encrypted"
            else -> "not encrypted (Settings)"
        },
    )
    appendLine("running         $running${if (running) ", up ${uptimeSec}s" else ""}")
    appendLine("port            configured $configuredPort, bound $boundPort, streams $streamListener")
    appendLine("addresses       local $localIpv4, advertising ${advertiseHost.ifEmpty { "(auto)" }}")
    appendLine("seeds           ${seeds.joinToString(", ").ifEmpty { "(none)" }}")
    appendLine("intervals       gossip ${gossipIntervalMs}ms, heartbeat ${heartbeatIntervalMs}ms, evict ${evictThresholdMs}ms")
    appendLine("store           ${store.keys} keys, ${store.tombstones} tombstones, ${store.valueBytes} value bytes, clock ${store.clock}")
    appendLine("traffic         ${metrics.packetsSent} sent / ${metrics.packetsReceived} received, ${metrics.bytesSent}B / ${metrics.bytesReceived}B")
    appendLine("drops           auth ${metrics.authFailures}, replay ${metrics.replayDrops}, skew ${metrics.skewDrops}, malformed ${metrics.malformedDrops}, unencrypted ${metrics.unencryptedDrops}, not allowed ${metrics.memberDrops}")
    appendLine("replication     ${metrics.kvApplied} applied, ${metrics.kvRejectedStale} stale, ${metrics.kvRefused} refused by limits")
    appendLine("chat delivery   ${metrics.chatGapsFound} gaps, ${metrics.chatRecovered} recovered, ${metrics.chatLost} lost, ${metrics.chatDuplicates} duplicates")
    appendLine("confirmations   ${metrics.confirmOk} ok, ${metrics.confirmFailed} not enough, ${metrics.confirmServed} given to others")
    appendLine("anti-entropy    ${metrics.aeRounds} rounds, ${metrics.aePushed} pushed, ${metrics.aePulled} pulled")
    for (r in repairs) {
        appendLine(
            "repairs         ${r.addr}: ${r.queued} queued (oldest ${r.oldestSec}s), ${r.bytes}B sent, " +
                "${r.bytesPerSec}B/s, ${r.deferred} deferred, ${r.failed} failed",
        )
    }
    appendLine()
    appendLine("peers (${peers.size})")
    for (p in peers) {
        appendLine(
            "  ${p.addr}  ${p.nick.ifEmpty { "-" }}  in ${p.packetsIn}/${p.bytesIn}B  out ${p.packetsOut}/${p.bytesOut}B  " +
                "seen ${if (p.lastSeenMs == 0L) "never" else "${(nowMs - p.lastSeenMs) / 1000}s ago"}  advertises ${p.advertisedPeers}",
        )
    }
    if (strangers.isNotEmpty()) {
        appendLine()
        appendLine("unknown sources (${strangers.size})")
        for (p in strangers) appendLine("  ${p.addr}  in ${p.packetsIn}/${p.bytesIn}B  rejected ${p.rejected}")
    }
    appendLine()
    appendLine("topology: ${topology.nodes.size} nodes, ${topology.links.size} links, ${topology.components().size} component(s)")
    for (link in topology.links) appendLine("  ${link.a} -- ${link.b} (${link.kind.name.lowercase()})")
    appendLine()
    appendLine("checks")
    for (c in healthChecks(this@asReport, nowMs)) appendLine("  [${c.severity.name}] ${c.title}: ${c.detail}")
}
