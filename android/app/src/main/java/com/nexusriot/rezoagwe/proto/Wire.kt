package com.nexusriot.rezoagwe.proto

import kotlinx.serialization.SerialName
import kotlinx.serialization.Serializable
import kotlinx.serialization.json.Json

/**
 * Wire protocol v2, byte-for-byte compatible with the Go implementation.
 *
 * Every packet is `kind(1) | nonce(8) | timestamp(8, big endian) | HMAC-SHA256(32) | JSON body`.
 * The field names below are the Go struct tags: they are the contract, so renaming a
 * property here without a [SerialName] silently stops this app from talking to a cluster.
 */
object Kind {
    const val KV: Byte = 0
    const val CHAT: Byte = 1
    const val STATE_REQUEST: Byte = 2
    const val STATE_RESPONSE: Byte = 3
    const val PEER_GOSSIP: Byte = 4
    const val HELLO: Byte = 5
    const val GOODBYE: Byte = 6
    const val DIGEST: Byte = 7
    const val PULL_REQUEST: Byte = 8
    const val KV_BATCH: Byte = 9
    const val DIRECT_MESSAGE: Byte = 10

    // Allocated by the consistency check (DESIGN §14). This app does not answer
    // one yet — a checker reports it unreachable rather than divergent — but the
    // numbers are protocol, so the table stays complete and a packet that does
    // arrive is labelled rather than counted as "unknown".
    const val FINGERPRINT: Byte = 11
    const val FINGERPRINT_REPLY: Byte = 12
    const val CHAT_PULL: Byte = 13
    const val CHAT_BACKLOG: Byte = 14

    /**
     * A [KVBatch] of typed values. A kind of its own, so that a peer too old to
     * merge them drops the packet instead of storing states as ordinary values.
     */
    const val TYPED: Byte = 15
    const val TREE: Byte = 16

    /** What administrators decided about members. */
    const val MEMBERS: Byte = 17

    /** Asks a peer to save an update and to say so. Streams only. */
    const val CONFIRM: Byte = 18
    const val CONFIRMED: Byte = 19

    const val BOOTSTRAP_REGISTER: Byte = 20
    const val BOOTSTRAP_DISCOVER: Byte = 21
    const val BOOTSTRAP_ROSTER: Byte = 22

    /** Hands a member the pre-shared keys it does not have yet. */
    const val KEYS: Byte = 23

    /** Redeems an invitation, over a stream, and the answer. */
    const val JOIN: Byte = 24
    const val JOINED: Byte = 25

    /** What a rendezvous that checks members says about itself. */
    const val RENDEZVOUS: Byte = 26

    fun name(kind: Byte): String = when (kind) {
        KV -> "kv"
        CHAT -> "chat"
        STATE_REQUEST -> "state_request"
        STATE_RESPONSE -> "state_response"
        PEER_GOSSIP -> "peer_gossip"
        HELLO -> "hello"
        GOODBYE -> "goodbye"
        DIGEST -> "digest"
        PULL_REQUEST -> "pull_request"
        KV_BATCH -> "kv_batch"
        DIRECT_MESSAGE -> "direct_message"
        FINGERPRINT -> "fingerprint"
        FINGERPRINT_REPLY -> "fingerprint_reply"
        CHAT_PULL -> "chat_pull"
        CHAT_BACKLOG -> "chat_backlog"
        TYPED -> "typed"
        TREE -> "tree"
        MEMBERS -> "members"
        CONFIRM -> "confirm"
        CONFIRMED -> "confirmed"
        BOOTSTRAP_REGISTER -> "bootstrap_register"
        BOOTSTRAP_DISCOVER -> "bootstrap_discover"
        BOOTSTRAP_ROSTER -> "bootstrap_roster"
        KEYS -> "keys"
        JOIN -> "join"
        JOINED -> "joined"
        RENDEZVOUS -> "rendezvous"
        else -> "unknown"
    }
}

/**
 * Per-key logical clock: a Lamport counter with the writing node's id as a
 * deterministic tiebreak for concurrent writes at the same counter.
 */
@Serializable
data class Version(
    val counter: Long = 0,
    val node: String = "",
) {
    /** True when this version should win over [other]. Equal is *not* newer. */
    fun newerThan(other: Version): Boolean =
        if (counter != other.counter) counter > other.counter else compareWireStrings(node, other.node) > 0

    val isZero: Boolean get() = counter == 0L && node.isEmpty()
}

/**
 * How finely a store is summarised for a consistency check. Protocol: it must
 * match the Go and JavaScript stores, or two converged replicas cannot be
 * compared bucket by bucket.
 */
const val FINGERPRINT_BUCKETS = 16

/**
 * The largest frame a stream will carry, and so the hard ceiling on anything
 * that has to replicate. The same number as transport.MaxFrameSize in Go and
 * MAX_FRAME_SIZE in the desktop client; a test pins them together.
 */
const val MAX_FRAME_BYTES = 64 shl 20

/** Room for the key, the version, the expiry, and the envelope around them. */
private const val FRAME_RESERVE = 64 shl 10

/**
 * The largest a value may be, measured as it will be written on the wire
 * rather than as it sits in memory, and still fit in a frame. Plain text costs
 * its own length, so this is also the plain answer to "how big can a value
 * be"; anything the encoder has to escape costs more.
 *
 * A value past this is not merely large, it is unreplicable: the datagram path
 * refuses it on size, the stream path refuses the frame, and a state sync
 * builds that same frame — so it would be accepted locally, reported as
 * written, and then sit on one replica forever with nothing able to repair it.
 * Refusing the write is the only honest answer, and it is a property of the
 * protocol rather than a tuning knob.
 */
const val MAX_REPLICABLE_VALUE_BYTES = MAX_FRAME_BYTES - FRAME_RESERVE

/**
 * What each character below 0x80 costs inside a JSON string, derived from the
 * encoder rather than from memory. A test re-derives the whole table and fails
 * if kotlinx.serialization ever disagrees.
 */
private val ASCII_ESCAPE_LEN = IntArray(0x80) { c ->
    when {
        c == 0x08 || c == 0x09 || c == 0x0a || c == 0x0c || c == 0x0d || c == 0x22 || c == 0x5c -> 2
        c < 0x20 -> 6 // \u00xx
        else -> 1
    }
}

/**
 * How many bytes [s] occupies once encoded as a JSON string, counted without
 * building it — the point is to measure values far too big to want a second
 * copy of.
 *
 * Counted in UTF-8 bytes, since that is what goes on the wire — which is not
 * the string's length: one character of CJK is three bytes, and a control
 * character is six once escaped.
 */
fun escapedLen(s: String): Int {
    var n = 2 // the surrounding quotes
    var i = 0
    while (i < s.length) {
        val c = s[i]
        when {
            c.code < 0x80 -> n += ASCII_ESCAPE_LEN[c.code]
            c.code < 0x800 -> n += 2
            c.isHighSurrogate() && i + 1 < s.length && s[i + 1].isLowSurrogate() -> {
                n += 4 // a well-formed pair is one four-byte code point
                i++
            }
            // kotlinx.serialization writes an unpaired surrogate through
            // unescaped, and Java's UTF-8 encoder replaces it with '?'. One
            // byte, not the six an escape would cost — measured, because
            // guessing it the other way refuses values that would have fit.
            c.isSurrogate() -> n += 1
            else -> n += 3
        }
        i++
    }
    return n
}

/** Asks a peer to summarise its whole store. */
@Serializable
data class Fingerprint(
    @SerialName("digest_version") val digestVersion: Int = 0,
    val from: String = "",
    /**
     * When set, also asks for the (key, version) pairs held in those buckets.
     * A checker fills it on a second request, once the digests have said which
     * buckets disagree — which turns "you differ somewhere in this sixteenth
     * of the keyspace" into the names of the keys.
     *
     * Asking for nothing is the old request exactly, and a peer that does not
     * understand the field answers with no entries, so a report against an
     * older node degrades to bucket indices rather than failing.
     */
    val buckets: List<Int> = emptyList(),
)

/**
 * A whole-store summary. Anti-entropy repairs divergence but never reports it,
 * so a cluster can sit split for as long as nobody looks; this is the looking.
 */
@Serializable
data class FingerprintReply(
    @SerialName("digest_version") val digestVersion: Int = 0,
    val capabilities: List<String> = emptyList(),
    val from: String = "",
    val nick: String = "",
    val keys: Int = 0,
    val tombstones: Int = 0,
    val clock: Long = 0,
    val buckets: List<String> = emptyList(),
    /**
     * Every (key, version) the sender holds in the buckets the request named,
     * sorted by key, tombstones included — a key deleted on one replica and
     * live on the other is exactly the kind of divergence worth naming. Empty
     * unless [Fingerprint.buckets] asked.
     */
    val entries: List<KeyVersion> = emptyList(),
)

object KVAction {
    const val SET = "set"
    const val DELETE = "delete"
}

/** [value] may be binary; see isBinary. */
@Serializable(with = KVUpdateSerializer::class)
data class KVUpdate(
    val action: String,
    val key: String,
    val value: String = "",
    val version: Version,
    val expiresAt: Long = 0,
    val deletedAt: Long = 0,
    /** Set for a counter or a set, whose value is then its replicated state; see [Typed]. */
    val type: String = "",
    val baseCounter: Long = 0,
    val baseNode: String = "",
    /** The public key and the signature of the member this comes from; see [Identity.signValue]. */
    val by: String = "",
    val sig: String = "",
    /** The hash of the value a tombstone left by an expiry had: the signature is still the one of that value. */
    val was: String = "",
) {
    val deleted: Boolean get() = action == KVAction.DELETE
}

@Serializable
data class KVBatch(val updates: List<KVUpdate> = emptyList())

@Serializable
data class ChatMessage(
    val sender: String = "",
    val nick: String = "",
    val text: String = "",
    val ts: Long = 0,
    val action: Boolean = false,
    val to: String = "",
    /**
     * The author's own broadcast counter, from 1, surviving a restart with the
     * state file. Chat is one datagram per peer with nothing re-sending it, so
     * without a sequence a dropped line is indistinguishable from one that was
     * never sent — at both ends. Zero means unsequenced and is never
     * gap-checked.
     */
    val seq: Long = 0,
    /**
     * The author's persistent node id, which is what [seq] counts against.
     * Keying on the id rather than the address matches how a KV version already
     * identifies a writer, and keeps a node that restarts with no state file
     * from appearing to rewind its whole conversation.
     */
    val node: String = "",
    /** The public key and the signature of the author; see [Identity.signChat]. */
    val key: String = "",
    val sig: String = "",
)

/** Asks an author to re-send its broadcasts by sequence number, or, naming the author, somebody else with [CAP_HISTORY]. */
@Serializable
data class ChatPull(
    val from: String = "",
    val seqs: List<Long> = emptyList(),
    /** The node id of the author, when it is not the one that is asked. */
    val author: String = "",
)

/** Answers a [ChatPull]. */
@Serializable
data class ChatBacklog(
    val from: String = "",
    val messages: List<ChatMessage> = emptyList(),
    /**
     * The sequence numbers the author no longer holds. Saying so turns "still
     * waiting" into "gone", and a receiver that is not told keeps asking
     * forever.
     */
    val unavailable: List<Long> = emptyList(),
    /** That of the [ChatPull]. */
    val author: String = "",
)

/** Bounds how many sequence numbers one [ChatPull] may name. */
const val MAX_CHAT_PULL = 64

/** The most lines of chat a node keeps, and the most a joiner is sent. */
const val MAX_CHAT_HISTORY = 100_000

/** A state answer in chunks has at most this much in each frame. */
const val STATE_CHUNK_ENTRIES = 1000
const val STATE_CHUNK_BYTES = 1 shl 20

/** The size from which a file is only stored as a value when somebody confirms it: every node keeps a copy. */
const val LARGE_FILE_BYTES = 8 shl 20

object ChatKind {
    const val MESSAGE = ""
    const val SYSTEM = "system"
    const val ACTION = "action"
    const val DIRECT = "dm"
}

@Serializable
data class ChatEntry(
    val ts: Long = 0,
    val sender: String = "",
    val nick: String = "",
    val text: String = "",
    val kind: String = ChatKind.MESSAGE,
    val to: String = "",
    /** The author's own sequence number, carried into the log so the author
     *  can answer a pull for it and a re-delivery is recognised as one. */
    val seq: Long = 0,
    /** The author's persistent id, which [seq] counts against. A log that kept
     *  only the address could not tell the tracker whose numbering a stored
     *  line belongs to, so the baseline would not survive a restart. */
    val node: String = "",
    /** Those of [ChatMessage], so that history proves itself too. */
    val key: String = "",
    val sig: String = "",
) {
    /** The line without its signature, of which one line can have several. */
    fun bare() = copy(key = "", sig = "")

    /** The broadcast it was made from. */
    fun message() = ChatMessage(
        sender = sender, nick = nick, text = text, ts = ts, action = kind == ChatKind.ACTION, seq = seq, node = node, key = key, sig = sig,
    )
}

@Serializable
data class StateRequest(
    val from: String = "",
    /** What the joiner already holds, so that it is sent only what differs; see KeyTree.summary. */
    val have: String = "",
    /** It reads an answer in several frames, all but the last with [StateResponse.more]. */
    val chunks: Boolean = false,
    /** How much chat it keeps, and from when on it wants it. */
    @SerialName("chat_lines") val chatLines: Int = 0,
    @SerialName("chat_since") val chatSince: Long = 0,
    /** The temporary key to seal the answer with, as the two may never have met. */
    val session: String = "",
)

@Serializable
data class StateResponse(
    val kv: List<KVUpdate> = emptyList(),
    val chat: List<ChatEntry> = emptyList(),
    /** Typed values, apart from [kv] so that an older joiner does not store them as ordinary ones. */
    val typed: List<KVUpdate> = emptyList(),
    /** Another part follows on the same stream. */
    val more: Boolean = false,
)

/** See [Kind.CONFIRM]. */
@Serializable
data class Confirm(val from: String = "", val update: KVUpdate)

/** What a peer did with a [Confirm]: one of [SAVED] and the others. */
@Serializable
data class Confirmed(
    val from: String = "",
    val id: String = "",
    val state: String = "",
    val reason: String = "",
) {
    companion object {
        const val SAVED = "saved"

        /** Saved in a way that survives a power cut. */
        const val SYNCED = "synced"

        /** Held, by a node that keeps nothing on disk. */
        const val MEMORY = "memory"

        /** It has a newer value for the key. */
        const val SUPERSEDED = "superseded"
        const val REFUSED = "refused"
    }
}

@Serializable
data class PeerGossip(
    val from: String = "",
    val nick: String = "",
    val id: String = "",
    val peers: List<String> = emptyList(),
)

@Serializable
data class StoreLimits(
 @SerialName("max_value_bytes") val maxValueBytes: Int = 0,
 @SerialName("max_keys") val maxKeys: Int = 0,
)

@Serializable
data class Hello(
 val limits: StoreLimits? = null,
    val from: String = "",
    val nick: String = "",
    val id: String = "",
    /**
     * How many lines this node has broadcast, carried on the heartbeat so a
     * peer learns where our numbering stands when we *meet* rather than when
     * we first happen to speak.
     */
    @SerialName("chat_seq") val chatSeq: Long = 0,
    /** What this node understands beyond the protocol's first release; see [CAP_TREE]. */
    val caps: List<String> = emptyList(),
    /** Which member list this node goes by, empty when it checks nobody. */
    val members: String = "",
    /** Which write rules it goes by, "" when there never was one. */
    val rules: String = "",
    /** Which private rules it goes by, "" when there never was one. */
    @SerialName("private") val privates: String = "",
    /** The public half of its temporary key; see [Sessions]. */
    val session: String = "",
    /** Which pre-shared key it has, once that was changed. */
    val key: KeyState? = null,
)

/** A pre-shared key's number and fingerprint. */
@Serializable
data class KeyState(val seq: Long = 0, val id: String = "")

/** See [Kind.KEYS]. */
@Serializable
data class Keys(val from: String = "", val records: List<KeyRecord> = emptyList())

/** See [Kind.JOIN]. */
@Serializable
data class Join(
    val nick: String = "",
    val node: String = "",
    val rendezvous: Boolean = false,
    /** The temporary key for the answer, so that whoever finds the code later cannot read it. */
    val session: String = "",
)

/** Lets a device in, or says why not. */
@Serializable
data class Joined(
    val refused: String = "",
    val role: String = "",
    /** The key from before any change; [bare] if there was none. */
    val first: String = "",
    val bare: Boolean = false,
    val keys: List<KeyRecord> = emptyList(),
    val admins: List<String> = emptyList(),
    val seeds: List<String> = emptyList(),
    val peers: List<String> = emptyList(),
    val records: List<MemberRecord> = emptyList(),
    val rules: List<WriteRule> = emptyList(),
    @SerialName("private") val privates: List<PrivateRule> = emptyList(),
)

/** See [Kind.RENDEZVOUS]. [seed] is the address the node asked it at. */
@Serializable
data class Rendezvous(val seed: String = "", val members: String = "", val key: KeyState? = null, val session: String = "")

@Serializable
data class Goodbye(
    val from: String = "",
    val nick: String = "",
)

@Serializable
data class KeyVersion(
    val key: String,
    val version: Version,
    val deleted: Boolean = false,
    /**
     * sha256 of the value, hex, empty for a tombstone or an empty value. It is
     * what lets the checker tell apart two replicas that agree on the version
     * but hold different data — the one divergence last-write-wins cannot
     * repair, because neither side's version is newer. Absent from a peer too
     * old to send it, which reads as "cannot compare" rather than a difference.
     */
    @SerialName("vhash") val valueHash: String = "",
    @SerialName("expires_at") val expiresAt: Long = 0,
    /** Set for a counter or a set, whose value is then its replicated state; see [Typed]. */
    val type: String = "",
    @SerialName("base_counter") val baseCounter: Long = 0,
    @SerialName("base_node") val baseNode: String = "",
)

/** Advertised in [Hello.caps] by a node that understands [Kind.TREE]. */
const val CAP_TREE = "tree"

/** Opens sealed frames, which every version that has them says. */
const val CAP_SEALED = "sealed"

/** Opens frames that say which member sent them. */
const val CAP_SIGNED = "signed"

/** Gives out the chat lines of others, and reads a state in chunks. */
const val CAP_HISTORY = "history"

/** Answers [Kind.CONFIRM]. */
const val CAP_CONFIRM = "confirm"

/** Has [Typed.MAP]. */
const val CAP_MAPS = "maps"

/** Knows write rules and enforces them. */
const val CAP_RULES = "rules"

/** Encrypts what it writes under a private prefix. */
const val CAP_PRIVATE = "private"

/** Takes a new pre-shared key from the others. */
const val CAP_KEYS = "keys"

/** How many hex digits of a key's hash the comparison tree distinguishes. */
const val TREE_DEPTH = 3

/** How many keys two replicas may hold between them under a node before it is cheaper to descend than to list them. */
const val TREE_LEAF_KEYS = 64

/** Summarises every key whose name hashes under [prefix]. */
@Serializable
data class TreeNode(val prefix: String = "", val hash: String = "", val keys: Int = 0)

/** Everything the sender holds under [prefix]. An empty list is meaningful: it holds nothing there. */
@Serializable
data class TreeLeaf(val prefix: String = "", val entries: List<KeyVersion> = emptyList())

/**
 * One step of comparing two stores. A round starts with the root node alone;
 * whoever receives nodes answers, for each that differs from its own, with the
 * sixteen beneath it or with the entries themselves.
 */
@Serializable
data class TreeDigest(
    val from: String = "",
    val nodes: List<TreeNode> = emptyList(),
    val leaves: List<TreeLeaf> = emptyList(),
)

/**
 * What the sender holds for a contiguous slice of the sorted keyspace, `(lo, hi)`
 * with both bounds exclusive. The range is what lets the receiver tell "the
 * sender has nothing for this key" from "that key was outside this batch".
 */
@Serializable
data class Digest(
    val from: String = "",
    val lo: String = "",
    val hi: String = "",
    val entries: List<KeyVersion> = emptyList(),
)

@Serializable
data class PullRequest(
    val from: String = "",
    val keys: List<String> = emptyList(),
)

@Serializable
data class BootstrapRegister(
    val from: String = "",
    val nick: String = "",
    /** Which member list and key the node goes by, and the address it asks at, for a rendezvous that checks members. */
    val members: String = "",
    val key: KeyState? = null,
    val seed: String = "",
)

@Serializable
data class BootstrapDiscover(val from: String = "")

@Serializable
data class BootstrapPeer(
    val addr: String = "",
    val nick: String = "",
    @SerialName("last_seen") val lastSeen: Long = 0,
)

@Serializable
data class BootstrapRoster(
    val peers: List<BootstrapPeer> = emptyList(),
    /**
     * The source address this rendezvous service observed the request arriving
     * from — the asker's own address as the network sees it, rather than as the
     * asker believes it.
     *
     * It is the one thing a node cannot work out for itself: bound to a
     * wildcard it knows every address its machine has and not which one its
     * packets leave by. Without it the rule for a wrong advertise host is a
     * local guess about loopback, which can say an address looks wrong and
     * never which one is right.
     *
     * Only the host is dependable. A datagram arrives from the node's own bound
     * socket so its port is right too, but a stream is dialled with an ephemeral
     * source port and that port means nothing. Compare hosts.
     */
    @SerialName("seen_at") val seenAt: String = "",
    /** Why a rendezvous that checks members gives no list, or "": unsigned, waiting or removed. */
    val refused: String = "",
)

/**
 * JSON tuned to match Go's encoding/json:
 * - defaults are not written, mirroring `omitempty`
 * - unknown keys are ignored, so a newer peer can add fields without breaking us
 * - an explicit `null` falls back to the property's default
 *
 * The last one is not a nicety. Go marshals a nil slice as `null` for every field
 * without `omitempty` — `entries` in a digest, `kv` in a state response, `peers`
 * in gossip — so an empty Go node's anti-entropy round arrives as
 * `{"from":"…","entries":null}`. Without coercion that frame authenticates and
 * then fails to parse, and the repair it was carrying is silently dropped.
 */
val WireJson: Json = Json {
    encodeDefaults = false
    ignoreUnknownKeys = true
    explicitNulls = false
    coerceInputValues = true
}

/** Go orders protocol strings by unsigned UTF-8 bytes, not UTF-16 code units. */
fun compareWireStrings(a: String, b: String): Int {
    val x = a.toByteArray(Charsets.UTF_8); val y = b.toByteArray(Charsets.UTF_8)
    for (i in 0 until minOf(x.size, y.size)) {
        val d = (x[i].toInt() and 255) - (y[i].toInt() and 255)
        if (d != 0) return d
    }
    return x.size - y.size
}
