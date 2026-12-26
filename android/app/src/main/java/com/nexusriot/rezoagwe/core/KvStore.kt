package com.nexusriot.rezoagwe.core

import com.nexusriot.rezoagwe.proto.Digest
import com.nexusriot.rezoagwe.proto.FINGERPRINT_BUCKETS
import com.nexusriot.rezoagwe.proto.FingerprintReply
import com.nexusriot.rezoagwe.proto.KVAction
import com.nexusriot.rezoagwe.proto.KVUpdate
import com.nexusriot.rezoagwe.proto.KeyVersion
import com.nexusriot.rezoagwe.proto.MAX_REPLICABLE_VALUE_BYTES
import com.nexusriot.rezoagwe.proto.TREE_DEPTH
import com.nexusriot.rezoagwe.proto.TREE_LEAF_KEYS
import com.nexusriot.rezoagwe.proto.TreeLeaf
import com.nexusriot.rezoagwe.proto.TreeNode
import com.nexusriot.rezoagwe.proto.Typed
import com.nexusriot.rezoagwe.proto.Version
import com.nexusriot.rezoagwe.proto.decodeValue
import com.nexusriot.rezoagwe.proto.describeValue
import com.nexusriot.rezoagwe.proto.encodeValue
import com.nexusriot.rezoagwe.proto.escapedLen
import com.nexusriot.rezoagwe.proto.isBinary
import com.nexusriot.rezoagwe.proto.privateKeyOf
import com.nexusriot.rezoagwe.proto.valueBytes
import com.nexusriot.rezoagwe.proto.valueOf
import com.nexusriot.rezoagwe.proto.valueSize
import kotlinx.serialization.KSerializer
import kotlinx.serialization.encoding.Decoder
import kotlinx.serialization.encoding.Encoder
import java.security.MessageDigest
import com.nexusriot.rezoagwe.proto.compareWireStrings
import kotlinx.serialization.SerialName
import kotlinx.serialization.Serializable

/** How many versions of a key are remembered. History is a debugging aid: it is neither persisted nor synced. */
private const val HISTORY_PER_KEY = 20

/** A versioned value. Deletes are kept as tombstones so a stale set cannot resurrect a key. */
@Serializable(with = KvEntrySerializer::class)
data class KvEntry(
    val value: String = "",
    val version: Version = Version(),
    val deleted: Boolean = false,
    val expiresAt: Long = 0,
    val deletedAt: Long = 0,
    /** Set for a counter or a set, whose value is then its replicated state; see [Typed]. */
    val type: String = "",
    val baseCounter: Long = 0,
    val baseNode: String = "",
    /** Those of [KVUpdate]: they prove who this is from. */
    val by: String = "",
    val sig: String = "",
    val was: String = "",
) {
    fun expired(nowSec: Long): Boolean = expiresAt != 0L && nowSec >= expiresAt
    fun visible(nowSec: Long): Boolean = !deleted && !expired(nowSec)

    /**
     * Summarises the value for the consistency check, which compares replicas
     * without shipping what they hold.
     *
     * A tombstone always hashes as empty. Applying a remote update stores
     * whatever value rides along with a delete, and nothing on the wire
     * guarantees that field is cleared, so folding it in would let a harmless
     * difference in an unused field read as divergence. What a tombstone means
     * is carried by [deleted].
     */
    fun valueHash(): String {
        if (deleted || value.isEmpty()) return ""
        return MessageDigest.getInstance("SHA-256").digest(valueBytes(value)).hex()
    }

    /** What entries are first ordered by: the version it was created over for a typed value. */
    fun epoch(): Version = if (type.isEmpty()) version else Version(baseCounter, baseNode)

    /**
     * Compares two entries for one key: positive when this supersedes [o],
     * negative when [o] supersedes this, zero when neither does — the same
     * ordinary write, or two states of one typed value that have to be merged.
     *
     * Epoch first, then type, then the merge: a lexicographic product of two
     * total orders and a join, so the result does not depend on the order in
     * which replicas learn of the entries.
     */
    fun order(o: KvEntry): Int = when {
        epoch().newerThan(o.epoch()) -> 1
        o.epoch().newerThan(epoch()) -> -1
        else -> Typed.rank(type) - Typed.rank(o.type)
    }

    /** What a reader sees: the value, a counter's total, or a set's elements. */
    fun view(): String = Typed.render(type, value)

    fun keyVersion(key: String) = KeyVersion(
        key = key, version = version, deleted = deleted, valueHash = valueHash(), expiresAt = expiresAt,
        type = type, baseCounter = baseCounter, baseNode = baseNode,
    )

    /**
     * The hash of everything two replicas must agree on for a key. Digest
     * version 2 adds the expiry; a typed value adds its type and base to either.
     */
    fun hash(key: String, digestVersion: Int): ByteArray {
        val digest = MessageDigest.getInstance("SHA-256")
        digest.update(key.toByteArray())
        digest.update("\u0000${version.counter}/${version.node}/$deleted\u0000${valueHash()}".toByteArray())
        if (digestVersion == 2) digest.update("\u0000$expiresAt".toByteArray())
        if (type.isNotEmpty()) digest.update("\u0000$type\u0000$baseCounter/$baseNode".toByteArray())
        return digest.digest()
    }
}

/** A [KvEntry] as the state file holds it. */
@Serializable
@SerialName("KvEntry")
private data class KvEntryJson(
    val value: String = "",
    val enc: String = "",
    val version: Version = Version(),
    val deleted: Boolean = false,
    @SerialName("expires_at") val expiresAt: Long = 0,
    @SerialName("deleted_at") val deletedAt: Long = 0,
    val type: String = "",
    @SerialName("base_counter") val baseCounter: Long = 0,
    @SerialName("base_node") val baseNode: String = "",
    val by: String = "",
    val sig: String = "",
    val was: String = "",
)

internal object KvEntrySerializer : KSerializer<KvEntry> {
    private val json = KvEntryJson.serializer()
    override val descriptor = json.descriptor

    override fun serialize(encoder: Encoder, value: KvEntry) = with(value) {
        val (text, enc) = encodeValue(this.value)
        json.serialize(encoder, KvEntryJson(text, enc, version, deleted, expiresAt, deletedAt, type, baseCounter, baseNode, by, sig, was))
    }

    override fun deserialize(decoder: Decoder): KvEntry = with(json.deserialize(decoder)) {
        KvEntry(decodeValue(value, enc), version, deleted, expiresAt, deletedAt, type, baseCounter, baseNode, by, sig, was)
    }
}

/** Whether a value is encrypted for chosen members, and whether this node can read it. */
enum class Secrecy { NONE, OPEN, LOCKED }

/**
 * Encrypts and decrypts the values under private prefixes; [PrivateValues] is one. The
 * store holds them encrypted, like every other node: they are encrypted where a local
 * write comes in and decrypted where a value is shown, so that whatever passes them
 * on, hashes or saves them needs to know nothing of it.
 */
interface Privacy {
    /** Whether the values of a key are private. */
    fun isPrivate(key: String): Boolean

    /** How a value of a key is stored: encrypted if a rule says so. Throws when that rule has no key to do it with. */
    fun sealValue(key: String, value: String): String

    /** Reads an encrypted value, or null when this node cannot. */
    fun openValue(key: String, stored: String): String?

    /** Whether a stored value is encrypted the way the rules want it now, or not at all if they do not. */
    fun sealedRight(key: String, stored: String): Boolean
}

/** The exported view of a live key. */
data class Entry(
    val key: String,
    val value: String,
    val version: Version,
    val expiresAt: Long,
    /** Empty for an ordinary value, or [Typed.COUNTER] or [Typed.SET]; [value] is then what a reader sees. */
    val type: String = "",
    /** When [Secrecy.LOCKED], [value] is empty: this node cannot read it. */
    val secrecy: Secrecy = Secrecy.NONE,
) {
    /** What to show a person. */
    fun shown(): String = if (secrecy == Secrecy.LOCKED) LOCKED_VALUE else describeValue(value)

    companion object {
        const val LOCKED_VALUE = "(private: this node is not one of its readers)"
    }
}

/** One observed version of a key. [local] separates a write made here from one merged in from a peer. */
data class HistoryEntry(
    val version: Version,
    /** What to show a person. */
    val value: String,
    val deleted: Boolean,
    val local: Boolean,
    val at: Long,
    val secrecy: Secrecy = Secrecy.NONE,
)

/**
 * A write option set. The zero value is an unconditional write with no expiry.
 *
 * [expect] turns the write into a compare-and-swap: it only lands if the current
 * version matches. A zero Version requires the key to be absent, which is what
 * makes "claim this lock" work.
 */
data class WriteOptions(
    val expiresAt: Long = 0,
    val expect: Version? = null,
    /** Makes the value a typed state, installed whole: it replaces what is there instead of merging. */
    val type: String = "",
    /** Permits a write over a live value of another type. */
    val replace: Boolean = false,
    /** Makes the write land only if the key still reads exactly like this. */
    val unchanged: Unchanged? = null,
    /** The counter the new version has to exceed. */
    val after: Long = 0,
)

/** What a key read when it was looked at. A null [update] is a key that was not held, not even as a tombstone. */
data class Unchanged(val update: KVUpdate?)

/** What reconciliation decided after comparing a peer's digest with local state. */
data class Reconciliation(
    val push: List<KVUpdate>,
    val pull: List<String>,
)

/**
 * Bounds on what a store will hold. Both are off (0) by default.
 *
 * A limit is a choice to stay up rather than to converge: an update refused for
 * size is a deliberate divergence from the peer that sent it, and nothing on the
 * wire reports that. Set the same values on every replica, or the cluster splits
 * along whichever node was configured tightest.
 */
/**
 * Why a write was refused. A bare "false" says only that it did not land,
 * which reads the same for a lost compare-and-swap and a value no peer could
 * ever receive — and those need opposite answers.
 */
/**
 * The largest Lamport counter any replica accepts or issues, in all three
 * ports: 2^53-1, the largest integer the JavaScript port holds exactly.
 *
 * The clock advances past every counter it sees, so without a ceiling one
 * update carrying a huge counter — even one then refused for size — left the
 * clock where no later local write could follow it, persisted, and spread to
 * every replica by anti-entropy. Go's MaxVersionCounter.
 */
const val MAX_VERSION_COUNTER: Long = (1L shl 53) - 1

enum class Refusal {
    NOT_REPRESENTABLE,

    /** A binary value, while nodes from before encryption are allowed: they would never be sent it. */
    BINARY_NOT_YET,

    /** A map, while a peer is known that would refuse it. */
    NO_MAPS,
    UNSHIPPABLE,
    TOO_LARGE,
    TOO_MANY_KEYS,
    VERSION_MISMATCH,
    IMPLAUSIBLE_VERSION,
    CLOCK_EXHAUSTED,

    /**
     * An operation on a live key that holds another type. A plain write over a
     * counter or a set is refused too: it would discard what every other
     * replica has added. Deleting the key first says that is meant.
     */
    WRONG_TYPE,
    BAD_TYPED_STATE,
    COUNT_OVERFLOW,

    /** Writes every other node would refuse, since an administrator did not allow this one any. */
    NOT_APPROVED,
    READ_ONLY_MEMBER,
    REMOVED_MEMBER,

    /** Passed on by somebody, but no member can be shown to have written it. */
    UNPROVEN,

    /** A write rule does not let whoever signed the value change the key. */
    BARRED,

    /** A write rule does not let this node change the key. */
    RULED_OUT,

    /** A counter or the like where values are private: every node has to read one to merge it. */
    PRIVATE_TYPED,
    NO_PRIVATE_KEY,

    /** Encrypted, and this node is no reader. */
    LOCKED,
    ;

    /** What to tell someone looking at the screen. */
    fun explain(): String = when (this) {
        NOT_REPRESENTABLE ->
            "not valid text — it holds an unpaired surrogate, which every peer would " +
                "store as something else"
        BINARY_NOT_YET ->
            "a binary value cannot be stored while nodes that do not encrypt are allowed: they could not read it"
        NO_MAPS -> "a peer's version has no maps yet, so it would never hold this one; update it first"
        UNSHIPPABLE ->
            "too large to replicate to any peer — no setting makes a value this big travel"
        TOO_LARGE -> "larger than this node's configured value limit"
        TOO_MANY_KEYS -> "the store is at its configured key limit"
        VERSION_MISMATCH -> "the key no longer holds the expected version"
        IMPLAUSIBLE_VERSION -> "its version counter is beyond what the protocol carries"
        CLOCK_EXHAUSTED -> "the version counter is exhausted"
        WRONG_TYPE -> "it holds a value of another type; delete it first"
        BAD_TYPED_STATE -> "not a valid state for its type"
        COUNT_OVERFLOW -> "the counter is at the largest value the protocol can carry"
        NOT_APPROVED -> "this node may not write: it is waiting for an administrator to approve it"
        READ_ONLY_MEMBER -> "this node may not write: it is a read-only member"
        REMOVED_MEMBER -> "this node may not write: an administrator removed it"
        UNPROVEN -> "no member signed it"
        BARRED -> "the member who signed it may not change this key"
        RULED_OUT -> "this node may not write here: a write rule lets only others change this key"
        PRIVATE_TYPED -> "values are private here, and a counter, a set or a map cannot be"
        NO_PRIVATE_KEY -> "the rule that makes it private has no key to encrypt it with"
        LOCKED -> "it is encrypted with a key this node does not have"
    }
}

/** Whether a value can cross the wire: text that does, or the exact form of some bytes that are not text. */
internal fun representableValue(v: String): Boolean =
    if (isBinary(v)) runCatching { valueOf(valueBytes(v)) == v }.getOrDefault(false) else representable(v)

/**
 * Whether a string survives a round trip through the wire unchanged.
 *
 * Bodies are JSON and a Kotlin String is UTF-16, so it may hold an unpaired
 * surrogate that no JSON encoder can represent. Every implementation
 * substitutes something different for it — this one writes "?", the Go node
 * writes U+FFFD, the desktop client keeps the original — so one write lands as
 * three different values at the *same version*, which anti-entropy compares and
 * is right to call agreement. Nothing can then repair it.
 *
 * Measured on a three-node cluster: a value written on the desktop client
 * reached the Go node as U+FFFD and this one as "?", and the split was
 * permanent.
 */
fun representable(s: String): Boolean {
    var i = 0
    while (i < s.length) {
        val c = s[i]
        if (c.isHighSurrogate()) {
            if (i + 1 >= s.length || !s[i + 1].isLowSurrogate()) return false
            i++
        } else if (c.isLowSurrogate()) {
            return false
        }
        i++
    }
    return true
}

/**
 * Which bucket a key name folds into: the first four bytes of SHA-256(key),
 * big endian and unsigned, modulo the bucket count — exactly what Go's
 * binary.BigEndian.Uint32 does. The one definition, so a digest and a listing
 * can never disagree about where a key lives.
 */
internal fun bucketOf(key: String, buckets: Int): Int {
    val nameHash = MessageDigest.getInstance("SHA-256").digest(key.toByteArray())
    var u32 = 0L
    for (i in 0 until 4) u32 = (u32 shl 8) or (nameHash[i].toLong() and 0xff)
    return (u32 % buckets).toInt()
}

data class Limits(
    val maxValueBytes: Int = 0,
    val maxKeys: Int = 0,
)

/**
 * Version-aware KV store with last-write-wins merge — the Kotlin twin of the Go
 * `model.KVStore`. Both sides have to agree on every rule here, or two replicas of
 * the same cluster silently disagree about what a key holds.
 */
class KvStore(
    private val nodeId: String,
    private val nowSec: () -> Long = { System.currentTimeMillis() / 1000 },
) {
    private val lock = Any()
    private var clock: Long = 0
    private val store = HashMap<String, KvEntry>()
    /** What was stored, and how: it is decrypted when somebody asks. */
    private class Past(val entry: KvEntry, val local: Boolean, val at: Long)

    private val history = HashMap<String, MutableList<Past>>()
    private var onChange: (() -> Unit)? = null
    private var limits = Limits()

    /**
     * What this store's own counts are recorded under in counters and sets.
     * [behind] means this node may have published versions it no longer knows
     * of, so the next one it issues has to skip past them; [skipped], that it
     * has done so. See [WriterFile].
     */
    private var writer = nodeId
    private var behind = false
    private var skipped = false

    fun setWriter(id: String, behind: Boolean) = synchronized(lock) {
        writer = id
        this.behind = behind
    }

    /**
     * What to leave for the next start, or null when this store is still
     * behind, having written nothing since it was loaded: so is the next then.
     */
    internal fun writerFile(): WriterFile? = synchronized(lock) {
        if (behind) null else WriterFile(writer, nodeId, clock)
    }

    /** Issues the next version, or null when the counter is exhausted. Callers hold the lock. */
    private fun tick(): Version? {
        if (behind) {
            clock = freshStart(clock)
            behind = false
            skipped = true
        }
        if (clock >= MAX_VERSION_COUNTER) return null
        clock++
        return Version(clock, nodeId)
    }

    /**
     * Retires the writer id if a replica holds counts under it that this one
     * does not: they were lost here, and counting on from the older number would
     * repeat them. Callers hold the lock.
     */
    private fun checkWriter(entry: KvEntry, current: KvEntry?) {
        if (entry.type.isEmpty() || writer !in entry.value) return
        val mine = if (current?.type == entry.type) current.value else ""
        if (Typed.ahead(entry.type, entry.value, mine, writer)) writer = WriterFile.newId()
    }

    /** All keys in order, once somebody has asked for them. */
    private var keyIndex: KeyIndex? = null

    /** Callers hold the lock. */
    private fun sortedKeys(): List<String> = (keyIndex ?: KeyIndex(store.keys).also { keyIndex = it }).keys()

    /** Built the first time a peer asks for it, and kept up to date from then on. */
    private var keyTree: KeyTree? = null

    /** Signs what this node writes or merges. */
    private var sign: ((KVUpdate) -> KVUpdate)? = null

    fun setSigner(f: (KVUpdate) -> KVUpdate) = synchronized(lock) { sign = f }

    /** Each public key once: most entries share a few. */
    private val signers = HashMap<String, String>()

    /** Callers hold the lock. */
    private fun oneSigner(e: KvEntry): KvEntry {
        if (e.by.isEmpty()) return e
        if (signers.size >= 1024 && e.by !in signers) signers.clear() // only costs memory
        val by = signers.getOrPut(e.by) { e.by }
        return if (by === e.by) e else e.copy(by = by)
    }

    private fun signed(key: String, e: KvEntry): KvEntry {
        val bare = e.copy(by = "", sig = "", was = "")
        val u = sign?.invoke(entryUpdate(key, bare)) ?: return bare
        return bare.copy(by = u.by, sig = u.sig)
    }

    /** Callers hold the lock. */
    private fun commitLocal(key: String, entry: KvEntry): KVUpdate {
        val e = signed(key, entry)
        put(key, e)
        record(key, e, local = true)
        return entryUpdate(key, e)
    }

    /** Every change to the map goes through put or drop, so the tree cannot miss one. */
    private fun put(key: String, entry: KvEntry) {
        val e = oneSigner(entry)
        if (store.put(key, e) == null) keyIndex?.put(key)
        place(key, e, bar?.invoke(entryUpdate(key, e)) == true)
    }

    /** Decides which entries are barred; see [setBar]. */
    private var bar: ((KVUpdate) -> Boolean)? = null
    private val barred = HashSet<String>()

    /**
     * Has [f] decide which entries are barred, now and whenever one is stored:
     * those a write rule did not let their signer write. They stay readable, but
     * between nodes they count as absent, so that a peer sends what it has for the
     * key and that replaces them whatever its version. Null bars nothing. Go's
     * pkg/discovery/model/barred.go.
     */
    fun setBar(f: ((KVUpdate) -> Boolean)?) = synchronized(lock) {
        bar = f
        for ((k, e) in store) place(k, e, f?.invoke(entryUpdate(k, e)) == true)
    }

    /** The keys whose entry is barred, sorted. */
    fun barred(): List<String> = synchronized(lock) { barred.toList() }.sortedWith(::compareWireStrings)

    /** Sets whether an entry counts between nodes. Callers hold the lock. */
    private fun place(key: String, e: KvEntry, isBarred: Boolean) {
        if (isBarred) barred.add(key) else barred.remove(key)
        val tree = keyTree ?: return
        if (isBarred) tree.drop(key) else tree.put(key, treeHash(key, e))
    }

    /** The entry for a key as other nodes see it: a barred one is not there. */
    private fun counted(key: String): KvEntry? = if (key in barred) null else store[key]

    private fun drop(key: String) {
        if (store.remove(key) != null) keyIndex?.drop(key)
        history.remove(key)
        barred.remove(key)
        keyTree?.drop(key)
    }

    private fun treeHash(key: String, e: KvEntry) = e.hash(key, 2).copyOf(TREE_HASH_BYTES)

    /** Callers hold the lock. */
    private fun tree(): KeyTree = keyTree ?: KeyTree().also { t ->
        for ((k, e) in store) if (k !in barred) t.put(k, treeHash(k, e))
        keyTree = t
    }

    fun setOnChange(f: () -> Unit) = synchronized(lock) { onChange = f }

    fun setLimits(l: Limits) = synchronized(lock) { limits = l }

    fun limits(): Limits = synchronized(lock) { limits }

    @Volatile internal var privacy: Privacy? = null

    /** A value of this node as it will be stored, or why it will not be. Callers hold the lock. */
    private fun prepare(key: String, value: String, now: Long, type: String = ""): Pair<String, Refusal?> {
        if (textOnly && isBinary(value)) return value to Refusal.BINARY_NOT_YET
        var stored = value
        val p = privacy
        if (p != null && representable(key) && representableValue(value)) {
            if (type.isNotEmpty()) {
                if (p.isPrivate(key)) return value to Refusal.PRIVATE_TYPED
            } else {
                stored = try {
                    p.sealValue(key, value)
                } catch (_: IllegalArgumentException) {
                    return value to Refusal.NO_PRIVATE_KEY
                }
            }
        }
        return stored to admitLocked(key, stored, now)
    }

    /** A stored value as a reader sees it. */
    private fun reveal(key: String, type: String, stored: String): Pair<String, Secrecy> {
        if (type.isNotEmpty()) return Typed.render(type, stored) to Secrecy.NONE
        val p = privacy
        if (p == null || privateKeyOf(stored).isEmpty()) return stored to Secrecy.NONE
        return p.openValue(key, stored)?.let { it to Secrecy.OPEN } ?: ("" to Secrecy.LOCKED)
    }

    /** An update with its value decrypted, if this node can. */
    fun readable(u: KVUpdate): KVUpdate {
        if (u.type.isNotEmpty() || privateKeyOf(u.value).isEmpty()) return u
        val (value, secrecy) = reveal(u.key, "", u.value)
        return if (secrecy == Secrecy.OPEN) u.copy(value = value) else u
    }

    /**
     * Writes a value again that is not stored the way it should be, encrypted or not.
     * It does not change and neither does its expiry. Null when it is right as it is.
     */
    fun reseal(key: String): Operation? {
        val update: KVUpdate
        synchronized(lock) {
            val held = store[key]
            if (held == null || held.deleted || held.type.isNotEmpty() || privacy?.sealedRight(key, held.value) != false) return null
            val (value, secrecy) = reveal(key, "", held.value)
            if (secrecy == Secrecy.LOCKED) return Operation(refusal = Refusal.LOCKED)
            val (stored, refusal) = prepare(key, value, nowSec())
            if (refusal != null) return Operation(refusal = refusal)
            val version = tick() ?: return Operation(refusal = Refusal.CLOCK_EXHAUSTED)
            update = commitLocal(key, KvEntry(value = stored, version = version, expiresAt = held.expiresAt))
        }
        onChange?.invoke()
        return Operation(update)
    }

    /** The keys that start with a prefix and are not deleted, with their type. */
    fun under(prefix: String): Map<String, String> = synchronized(lock) {
        sortedKeys().filter { it.startsWith(prefix) && !store.getValue(it).deleted }.associateWith { store.getValue(it).type }
    }

    /** The keys that should be private, going by their name, and hold a value in plain. */
    fun exposed(): List<String> = synchronized(lock) {
        val now = nowSec()
        sortedKeys().filter { k ->
            val e = store.getValue(k)
            e.type.isEmpty() && e.visible(now) && privateKeyOf(e.value).isEmpty() && privacy?.isPrivate(k) == true
        }
    }

    /** Refuses local writes of binary values ([Refusal.BINARY_NOT_YET]). */
    @Volatile var textOnly = false

    /**
     * Why a value may not be stored under this key, or null when it may.
     * Callers hold the lock. Enforced against a peer as well as a local writer: a
     * limit the node it protects is the only one that cannot fill is not a limit.
     *
     * The reason matters: "refused" reads the same for a lost race and a value
     * that will never fit, and the caller owes the user different answers —
     * and for a while owed them none at all, since a refusal was reported as
     * success.
     */
    private fun admitLocked(key: String, value: String, now: Long): Refusal? {
        // Before anything about size: a key or value that cannot cross the wire
        // unchanged is refused outright, whatever its length. The key matters
        // more than the value — a mangled key becomes a *different* key, so the
        // entry exists under one name here and another everywhere else.
        if (!representable(key) || !representableValue(value)) return Refusal.NOT_REPRESENTABLE
        // Measured as the value will be written on the wire, not as it sits in
        // memory: an unpaired surrogate is escaped, and a raw length check
        // would wave it through to strand itself.
        //
        // The cheap test first, because the exact one walks the value and
        // almost every value is nowhere near: nothing shorter than a sixth of
        // the ceiling can exceed it however badly it escapes. escapedLen
        // counts the quotes, which the reserve covers, so they come off here.
        if (value.length > MAX_REPLICABLE_VALUE_BYTES / 6 &&
            (if (isBinary(value)) value.length - 1 else escapedLen(value) - 2) > MAX_REPLICABLE_VALUE_BYTES
        ) {
            return Refusal.UNSHIPPABLE
        }
        if (limits.maxValueBytes > 0 && valueSize(value) > limits.maxValueBytes) {
            return Refusal.TOO_LARGE
        }
        if (limits.maxKeys <= 0) return null
        val existing = store[key]
        if (existing != null && existing.visible(now)) return null // an update never grows the keyspace
        return if (store.count { it.value.visible(now) } < limits.maxKeys) null else Refusal.TOO_MANY_KEYS
    }

    /** Why a write of this value would be refused, or null when it would be taken. */
    fun admit(key: String, value: String): Refusal? =
        synchronized(lock) { prepare(key, value, nowSec()).second }

    /**
     * The (key, version) pairs held in the named buckets, sorted by key,
     * tombstones included.
     *
     * This is the second half of a consistency check: the digests say which
     * sixteenth of the keyspace two replicas disagree about, and this says
     * which keys. Bounded by the buckets asked for, so naming the divergence
     * costs a slice of the store rather than all of it.
     */
    fun bucketEntries(buckets: Int = FINGERPRINT_BUCKETS, want: List<Int>): List<KeyVersion> {
        if (want.isEmpty()) return emptyList()
        val n = if (buckets > 0) buckets else FINGERPRINT_BUCKETS
        val wanted = want.toSet()
        return synchronized(lock) {
            store.entries
                .filter { wanted.contains(bucketOf(it.key, n)) }
                .map { it.value.keyVersion(it.key) }
        }.sortedWith { a, b -> compareWireStrings(a.key, b.key) }
    }

    fun loadState(savedClock: Long, entries: Map<String, KvEntry>) = synchronized(lock) {
        clock = savedClock
        store.clear()
        barred.clear()
        for ((k, e) in entries) store[k] = oneSigner(e)
        keyTree = null
        keyIndex = null
    }

    fun snapshotState(): Pair<Long, Map<String, KvEntry>> = synchronized(lock) {
        clock to HashMap(store)
    }

    private fun record(key: String, entry: KvEntry, local: Boolean) {
        val list = history.getOrPut(key) { mutableListOf() }
        list.add(Past(entry, local, nowSec()))
        while (list.size > HISTORY_PER_KEY) list.removeAt(0)
    }

    /** Records a local set. Null means a compare-and-swap precondition failed. */
    fun write(key: String, value: String, opt: WriteOptions = WriteOptions()): KVUpdate? =
        mutate(key, value, remove = false, opt = opt)

    /** Records a local tombstone. Null means a compare-and-swap precondition failed. */
    fun remove(key: String, opt: WriteOptions = WriteOptions()): KVUpdate? =
        mutate(key, "", remove = true, opt = opt)

    private fun mutate(key: String, value: String, remove: Boolean, opt: WriteOptions): KVUpdate? {
        val update: KVUpdate
        synchronized(lock) {
            val now = nowSec()
            // A delete carries a key and no value, so it skips admits entirely
            // — and a key that cannot survive the wire tombstones a different
            // key on every other replica.
            if (!representable(key)) return null
            if (opt.unchanged != null && store[key]?.let { entryUpdate(key, it) } != opt.unchanged.update) return null
            var state = if (remove || opt.type.isEmpty()) value else {
                if (opt.expiresAt != 0L) return null // a counter or a set cannot expire
                try {
                    Typed.normalize(opt.type, value)
                } catch (_: Typed.BadState) {
                    return null
                }
            }
            if (!remove) {
                val (stored, refusal) = prepare(key, state, now, opt.type)
                if (refusal != null || (!opt.replace && holdsOtherType(key, opt.type, now))) return null
                state = stored
            }
            val expect = opt.expect
            if (expect != null) {
                val current = store[key]
                if (current == null || !current.visible(now)) {
                    // Missing, tombstoned and expired all read as absent.
                    if (!expect.isZero) return null
                } else if (current.version != expect) {
                    return null
                }
            }
            clock = maxOf(clock, opt.after)
            val version = tick() ?: return null
            val entry = if (remove) {
                KvEntry(value = "", version = version, deleted = true, deletedAt = now)
            } else if (opt.type.isEmpty()) {
                KvEntry(value = state, version = version, expiresAt = opt.expiresAt)
            } else {
                // Based on this very version, which nothing else has: it outranks
                // every state that exists, and later operations merge with it.
                KvEntry(value = state, version = version, type = opt.type, baseCounter = version.counter, baseNode = nodeId)
            }
            update = commitLocal(key, entry)
        }
        onChange?.invoke()
        return update
    }

    /** Whether a live key holds a counter or a set that a write of this type would discard. Callers hold the lock. */
    private fun holdsOtherType(key: String, type: String, now: Long): Boolean {
        val e = store[key] ?: return false
        return e.type.isNotEmpty() && e.type != type && e.visible(now)
    }

    fun wrongType(key: String): Boolean = synchronized(lock) { holdsOtherType(key, "", nowSec()) }

    /** The outcome of an operation on a typed value. Both null means it had nothing to change. */
    data class Operation(val update: KVUpdate? = null, val refusal: Refusal? = null)

    /** Adds [delta] to a counter, creating it at zero. */
    fun increment(key: String, delta: Long): Operation =
        operate(key, Typed.COUNTER) { Typed.increment(it, writer, delta) }

    /** Adds an element to a set, creating it empty. */
    fun addElement(key: String, element: String): Operation =
        if (!representable(element)) Operation(refusal = Refusal.NOT_REPRESENTABLE)
        else operate(key, Typed.SET) { Typed.add(it, writer, element) }

    /** Removes an element from a set. */
    fun removeElement(key: String, element: String): Operation =
        operate(key, Typed.SET) { Typed.remove(it, element) }

    /** Gives one field of a map a value, creating the map. */
    fun setField(key: String, name: String, value: String): Operation =
        if (!representable(name) || !representable(value)) Operation(refusal = Refusal.NOT_REPRESENTABLE)
        else operate(key, Typed.MAP) { Typed.setField(it, writer, name, value) }

    /** Removes a field from a map. */
    fun removeField(key: String, name: String): Operation =
        operate(key, Typed.MAP) { Typed.removeField(it, writer, name) }

    private fun operate(key: String, type: String, op: (String) -> String?): Operation {
        val update: KVUpdate
        synchronized(lock) {
            if (!representable(key)) return Operation(refusal = Refusal.NOT_REPRESENTABLE)
            if (privacy?.isPrivate(key) == true) return Operation(refusal = Refusal.PRIVATE_TYPED)
            val now = nowSec()
            val current = store[key]
            val live = current != null && current.visible(now)
            if (live && current!!.type != type) return Operation(refusal = Refusal.WRONG_TYPE)
            val next = try {
                op(if (live) current!!.value else "")
            } catch (_: Typed.BadState) {
                return Operation(refusal = Refusal.BAD_TYPED_STATE)
            } catch (_: Typed.Overflow) {
                return Operation(refusal = Refusal.COUNT_OVERFLOW)
            } ?: return Operation()
            admitLocked(key, next, now)?.let { return Operation(refusal = it) }
            val version = tick() ?: return Operation(refusal = Refusal.CLOCK_EXHAUSTED)
            // Over a tombstone: based on it, so that replicas which have both
            // seen the delete start the same new value.
            val base = current?.epoch() ?: Version()
            val entry = KvEntry(
                value = next, version = version,
                type = type, baseCounter = base.counter, baseNode = base.node,
            )
            update = commitLocal(key, entry)
        }
        onChange?.invoke()
        return Operation(update)
    }

    /**
     * Merges a remote update under last-write-wins, reporting whether local state
     * changed. The Lamport clock advances past any counter seen, so this node's
     * later writes sort after it.
     */
    fun apply(u: KVUpdate): Boolean = applyWithReason(u).applied

    /**
     * The outcome of [applyWithReason]: whether the store changed, and — when
     * it did not — why.
     *
     * A null [refusal] with [applied] false is the ordinary stale case.
     */
    data class ApplyOutcome(val applied: Boolean, val refusal: Refusal? = null)

    /**
     * [apply], and additionally why an update did not land.
     *
     * A bare Boolean collapses two outcomes that deserve opposite responses.
     * "Not newer" is last-write-wins working; a refusal from [admitLocked]
     * means this node will not hold the entry at all, so it can never converge
     * with the peer that sent it and someone has to raise a limit or free a
     * key. Callers that read both as "stale" counted a store at its limit as
     * healthy — the one state where the counters most need to say otherwise.
     */
    fun applyWithReason(u: KVUpdate): ApplyOutcome {
        // Checked before the clock moves: a refused update must not advance it.
        if (u.version.counter !in 0..MAX_VERSION_COUNTER || u.baseCounter !in 0..MAX_VERSION_COUNTER) {
            return ApplyOutcome(false, Refusal.IMPLAUSIBLE_VERSION)
        }
        var entry = KvEntry(
            value = u.value,
            version = u.version,
            deleted = u.deleted,
            expiresAt = u.expiresAt,
            deletedAt = if (u.deleted && u.deletedAt == 0L) nowSec() else u.deletedAt,
            by = u.by, sig = u.sig, was = u.was,
        )
        if (u.type.isNotEmpty() && !u.deleted) { // a tombstone has no type
            val state = try {
                Typed.normalize(u.type, u.value)
            } catch (_: Typed.BadState) {
                return ApplyOutcome(false, Refusal.BAD_TYPED_STATE)
            }
            entry = KvEntry(state, u.version, type = u.type, baseCounter = u.baseCounter, baseNode = u.baseNode, by = u.by, sig = u.sig)
        }
        synchronized(lock) {
            if (u.version.counter > clock) {
                // Its own write, and one it does not know of. Once is enough: the
                // skip clears whatever else is still to come back, and two nodes
                // sharing an identity would set each other off without end.
                if (u.version.node == nodeId && !skipped) behind = true
                clock = u.version.counter
            }
            // Staleness first: an update that lost the race would not have been
            // stored whatever its size, so calling it refused reports a
            // divergence that does not exist.
            val current = counted(u.key)
            var joined = false
            if (current != null) {
                val order = entry.order(current)
                if (order < 0 || (order == 0 && entry.type.isEmpty())) return ApplyOutcome(false)
                checkWriter(entry, current)
                if (order == 0) {
                    val given = entry
                    // Two states of one value: join them, under the newer of the versions.
                    entry = entry.copy(
                        value = try {
                            Typed.merge(entry.type, current.value, entry.value)
                        } catch (_: Typed.BadState) {
                            return ApplyOutcome(false, Refusal.BAD_TYPED_STATE)
                        },
                        version = if (current.version.newerThan(entry.version)) current.version else entry.version,
                    )
                    if (entry.value == current.value && entry.version == current.version) return ApplyOutcome(false)
                    if (entry.value != given.value || entry.version != given.version) {
                        // Nobody has signed this. If both parts were, this node does.
                        joined = given.sig.isNotEmpty() && current.sig.isNotEmpty()
                        entry = if (joined) signed(u.key, entry)
                        else entry.copy(by = "", sig = "")
                    }
                }
            } else {
                checkWriter(entry, null)
            }
            if (!u.deleted) {
                val refusal = admitLocked(u.key, entry.value, nowSec())
                if (refusal != null) return ApplyOutcome(false, refusal)
            }
            put(u.key, entry)
            // Every node that may write the key makes the same of the same two parts,
            // and signs that, so this one agrees with them although it may not.
            if (joined) place(u.key, entry, isBarred = false)
            record(u.key, entry, local = false)
        }
        onChange?.invoke()
        return ApplyOutcome(true)
    }

    /**
     * Whether an update would change anything here, so that one that would not
     * need not be checked. A counter past the clock is a change as well.
     */
    fun wants(u: KVUpdate): Boolean = synchronized(lock) {
        val current = counted(u.key)
        if (u.version.counter > clock || current == null) return true
        val e = if (u.deleted) KvEntry(version = u.version)
        else KvEntry(version = u.version, type = u.type, baseCounter = u.baseCounter, baseNode = u.baseNode)
        val order = e.order(current)
        order > 0 || (order == 0 && e.type.isNotEmpty() && (u.version != current.version || u.value != current.value))
    }

    /** The keys whose entry fails a check, sorted, tombstones included. */
    fun unlike(check: (KVUpdate) -> Boolean): List<String> = synchronized(lock) {
        store.entries.filterNot { check(entryUpdate(it.key, it.value)) }.map { it.key }
    }.sortedWith(::compareWireStrings)

    /**
     * Signs an entry as this node's, under a new version, if it still has the one
     * given. Unlike a rewrite it keeps the base of a counter or a set, so that
     * operations made elsewhere at the same time are not lost.
     */
    fun vouch(key: String, expect: Version): Operation {
        val update: KVUpdate
        synchronized(lock) {
            val held = store[key]
            if (held == null || held.version != expect) return Operation(refusal = Refusal.VERSION_MISMATCH)
            val version = tick() ?: return Operation(refusal = Refusal.CLOCK_EXHAUSTED)
            update = commitLocal(
                key,
                if (!held.deleted) held.copy(version = version)
                else KvEntry(version = version, deleted = true, deletedAt = if (held.deletedAt == 0L) nowSec() else held.deletedAt),
            )
        }
        onChange?.invoke()
        return Operation(update)
    }

    operator fun get(key: String): String? = entry(key)?.value

    fun entry(key: String): Entry? = synchronized(lock) {
        val e = store[key] ?: return null
        if (!e.visible(nowSec())) return null
        reading(key, e)
    }

    private fun reading(key: String, e: KvEntry): Entry {
        val (value, secrecy) = reveal(key, e.type, e.value)
        return Entry(key, value, e.version, e.expiresAt, e.type, secrecy)
    }

    fun entries(): List<Entry> = synchronized(lock) {
        val now = nowSec()
        sortedKeys().mapNotNull { k ->
            store.getValue(k).takeIf { it.visible(now) }?.let { reading(k, it) }
        }
    }

    fun size(): Int = synchronized(lock) { store.count { it.value.visible(nowSec()) } }

    fun tombstones(): Int = synchronized(lock) { store.count { it.value.deleted } }

    /** The shape of the store, for the diagnostics view: what it holds and how big it is. */
    fun stats(): StoreDiagnostics = synchronized(lock) {
        val now = nowSec()
        var valueBytes = 0L
        var largestKey = ""
        var largestValueBytes = 0
        for ((k, e) in store) {
            val size = valueSize(e.value)
            valueBytes += size
            if (size > largestValueBytes) {
                largestValueBytes = size
                largestKey = k
            }
        }
        StoreDiagnostics(
            keys = store.count { it.value.visible(now) },
            tombstones = store.count { it.value.deleted },
            valueBytes = valueBytes,
            clock = clock,
            historyKeys = history.size,
            largestKey = largestKey,
            largestValueBytes = largestValueBytes,
        )
    }

    /** What this store holds, for a [StateRequest]; see [KeyTree.summary]. */
    fun treeSummary(maxDepth: Int = TREE_DEPTH): String = synchronized(lock) { tree().summary(maxDepth) }

    /**
     * Every entry, tombstones included — the snapshot a joining peer merges —
     * without what the peer's tree summary shows it already holds.
     */
    fun updates(have: String = ""): List<KVUpdate> = synchronized(lock) {
        val keys = (if (have.isEmpty()) null else tree().keysBeyond(have)) ?: store.keys
        keys.map { entryUpdate(it, store.getValue(it)) }.sortedWith { a, b -> compareWireStrings(a.key, b.key) }
    }

    /** The keys of [updates], in order. */
    fun keysBeyond(have: String = ""): List<String> = synchronized(lock) {
        (if (have.isEmpty()) null else tree().keysBeyond(have))?.sortedWith(::compareWireStrings) ?: sortedKeys()
    }

    /** The entries of keys[from] and on, up to a number and a size but at least one, and where to go on. */
    fun updatesFrom(keys: List<String>, from: Int, maxCount: Int, maxBytes: Int): Pair<List<KVUpdate>, Int> = synchronized(lock) {
        val updates = ArrayList<KVUpdate>()
        var size = 0L
        for (i in from until keys.size) {
            val e = store[keys[i]] ?: continue // reclaimed meanwhile
            val weight = valueSize(e.value).toLong()
            if (updates.size == maxCount || (updates.isNotEmpty() && size + weight > maxBytes)) return updates to i
            updates.add(entryUpdate(keys[i], e))
            size += keys[i].length + weight
        }
        updates to keys.size
    }

    enum class Holding { IT, OTHER, NOT }

    /** Whether an update, or for a counter and the like all it says, is here, or something newer instead. */
    fun holds(u: KVUpdate): Holding = synchronized(lock) {
        val current = store[u.key] ?: return Holding.NOT
        val e = if (u.deleted) KvEntry(version = u.version)
        else KvEntry(version = u.version, type = u.type, baseCounter = u.baseCounter, baseNode = u.baseNode)
        val order = e.order(current)
        if (order != 0) return if (order < 0) Holding.OTHER else Holding.NOT
        val same = if (e.type.isEmpty()) current.deleted == u.deleted && (u.deleted || current.value == u.value)
        else runCatching { Typed.merge(e.type, current.value, u.value) == current.value }.getOrDefault(false)
        if (same) Holding.IT else Holding.NOT
    }

    fun updatesFor(keys: List<String>): List<KVUpdate> = synchronized(lock) {
        keys.mapNotNull { k -> store[k]?.let { entryUpdate(k, it) } }
    }

    fun history(key: String): List<HistoryEntry> = synchronized(lock) {
        history[key].orEmpty().map { past ->
            val (value, secrecy) = reveal(key, past.entry.type, past.entry.value)
            val shown = if (secrecy == Secrecy.LOCKED) Entry.LOCKED_VALUE else describeValue(value)
            HistoryEntry(past.entry.version, shown, past.entry.deleted, past.local, past.at, secrecy)
        }
    }

    /**
     * Advertises up to [limit] keys after [after], reporting the range `(lo, hi)`
     * it covers with both bounds exclusive. An empty `hi` means the digest reached
     * the end of the keyspace and the caller should restart its cursor.
     */
    /**
     * Summarises the whole store as a fixed set of bucket digests, so two replicas
     * can be compared without shipping either of them.
     *
     * A key's bucket comes from the hash of its **name alone**, and what is folded
     * in is the hash of the whole entry. Bucketing on the name keeps a key in one
     * place however its value changes, so a differing bucket names a stable region
     * of the keyspace; folding with XOR keeps a bucket independent of the order
     * entries were learned in. Tombstones count: two replicas that disagree about
     * whether a key is deleted have diverged just as much as two that disagree
     * about its value.
     *
     * Byte-for-byte identical to the Go and JavaScript stores, and pinned there.
     */
    fun fingerprint(buckets: Int = FINGERPRINT_BUCKETS, digestVersion: Int = 0): FingerprintReply = synchronized(lock) {
        val n = if (buckets > 0) buckets else FINGERPRINT_BUCKETS
        val folds = Array(n) { ByteArray(32) }
        var keys = 0
        var tombstones = 0
        val now = nowSec()

        for ((k, e) in store) {
            if (e.deleted) tombstones++ else if (e.visible(now)) keys++

            val idx = bucketOf(k, n)

            val sum = e.hash(k, digestVersion)

            val fold = folds[idx]
            for (i in fold.indices) fold[i] = (fold[i].toInt() xor sum[i].toInt()).toByte()
        }

        FingerprintReply(
            keys = keys,
            tombstones = tombstones,
            clock = clock,
            buckets = folds.map { it.hex() },
        )
    }

    /**
     * The exchange for peers older than the tree, which are also the peers that
     * cannot hold a typed value, so typed keys are left out of it.
     */
    fun digest(after: String, limit: Int): Digest = synchronized(lock) {
        val keys = store.filter { it.value.type.isEmpty() && it.key !in barred }.keys
            .filter { after.isEmpty() || compareWireStrings(it, after) > 0 }.sortedWith(::compareWireStrings)
        val batch = if (keys.size > limit) keys.take(limit) else keys
        // hi is exclusive and must be the last key's exact successor, so the next
        // batch starts where this one stopped. The Go side appends the same NUL.
        val hi = if (keys.size > limit) batch.last() + "\u0000" else ""
        Digest(
            lo = after,
            hi = hi,
            entries = batch.map { k ->
                val e = store.getValue(k)
                KeyVersion(k, e.version, e.deleted)
            },
        )
    }

    /**
     * Compares a peer's digest against local state: what to push back (this node is
     * newer, or the peer is missing it entirely) and what to pull (the peer is
     * newer, or this node has never seen it).
     */
    fun reconcile(d: Digest, maxPush: Int, maxPull: Int): Reconciliation = synchronized(lock) {
        val push = mutableListOf<KVUpdate>()
        val pull = mutableListOf<String>()
        val advertised = HashSet<String>(d.entries.size)

        for (adv in d.entries) {
            advertised.add(adv.key)
            val local = counted(adv.key)
            val (give, take) = if (local == null) false to true else compare(local, adv)
            if (give && local!!.type.isEmpty()) push.add(entryUpdate(adv.key, local))
            if (take) pull.add(adv.key)
        }
        for ((k, e) in store) {
            if (k in advertised || k in barred) continue
            if (e.type.isEmpty() && inDigestRange(k, d.lo, d.hi)) push.add(entryUpdate(k, e))
        }
        Reconciliation(
            push = push.sortedWith { a, b -> compareWireStrings(a.key, b.key) }.take(maxPush),
            pull = pull.sortedWith(::compareWireStrings).take(maxPull),
        )
    }

    /** What a repair has to do about one advertised entry: send ours, ask for theirs. */
    private fun compare(local: KvEntry, adv: KeyVersion): Pair<Boolean, Boolean> {
        val order = local.order(
            KvEntry(version = adv.version, type = adv.type, baseCounter = adv.baseCounter, baseNode = adv.baseNode),
        )
        if (order != 0) return (order > 0) to (order < 0)
        // Two states of one typed value: each side may hold what the other lacks.
        val differ = local.type.isNotEmpty() && (local.version != adv.version || local.valueHash() != adv.valueHash)
        return differ to differ
    }

    /** Summarises the keys under a hex prefix of their hash; null for no such prefix. */
    fun treeNode(prefix: String): TreeNode? = synchronized(lock) { tree().node(prefix) }

    /**
     * Answers a peer's tree nodes: for each that differs from this store's, the
     * nodes beneath it, or the entries themselves once there are few enough or
     * nothing is beneath it. Both budgets bound the answer; the caller shuffles
     * what it asks about, so what falls past them is reached on a later round.
     */
    fun compareTree(nodes: List<TreeNode>, maxNodes: Int, maxEntries: Int): Pair<List<TreeNode>, List<TreeLeaf>> =
        synchronized(lock) {
            val tree = tree()
            val below = ArrayList<TreeNode>()
            val leaves = ArrayList<TreeLeaf>()
            var listed = 0
            for (theirs in nodes) {
                val ours = tree.node(theirs.prefix) ?: continue
                if (ours.hash == theirs.hash) continue
                val few = theirs.keys >= 0 && ours.keys.toLong() + theirs.keys <= TREE_LEAF_KEYS
                if (theirs.prefix.length == TREE_DEPTH || few) {
                    if (listed > 0 && listed + ours.keys > maxEntries) continue
                    val entries = tree.keysUnder(theirs.prefix).sortedWith(::compareWireStrings)
                        .map { store.getValue(it).keyVersion(it) }
                    leaves.add(TreeLeaf(theirs.prefix, entries))
                    listed += entries.size + 1
                } else if (below.size + 16 <= maxNodes) {
                    for (d in "0123456789abcdef") tree.node(theirs.prefix + d)?.let { below.add(it) }
                }
            }
            below to leaves
        }

    /** Compares everything a peer holds under a prefix with what is here. */
    fun reconcileLeaf(leaf: TreeLeaf): Reconciliation = synchronized(lock) {
        val push = mutableListOf<KVUpdate>()
        val pull = mutableListOf<String>()
        val seen = HashSet<String>(leaf.entries.size)
        for (adv in leaf.entries) {
            seen.add(adv.key)
            val local = counted(adv.key)
            val (give, take) = if (local == null) false to true else compare(local, adv)
            if (give) push.add(entryUpdate(adv.key, local!!))
            if (take) pull.add(adv.key)
        }
        for (k in tree().keysUnder(leaf.prefix)) if (k !in seen) push.add(entryUpdate(k, store.getValue(k)))
        Reconciliation(push, pull)
    }

    /** What this store already holds that the given limits would refuse today. Such entries stay. */
    fun exceeding(l: Limits): Exceeding = synchronized(lock) {
        val live = store.filter { it.value.visible(nowSec()) }
        val oversized = if (l.maxValueBytes <= 0) emptyList() else {
            live.map { (k, e) -> k to valueSize(e.value) }.filter { it.second > l.maxValueBytes }
                .sortedWith { a, b -> if (a.second != b.second) b.second.compareTo(a.second) else compareWireStrings(a.first, b.first) }
        }
        Exceeding(live.size, oversized)
    }

    /** [oversized] is (key, bytes), largest first. */
    data class Exceeding(val liveKeys: Int, val oversized: List<Pair<String, Int>>)

    /**
     * Turns entries whose TTL has passed into tombstones, keeping each entry's
     * existing version.
     *
     * Keeping the version is what makes expiry safe: bumping the clock here would
     * let a sweep outrank a concurrent legitimate write, and every replica sweeps
     * independently. Expiry being deterministic, replicas agree without exchanging
     * a message.
     */
    fun sweepExpired(): Int {
        var swept = 0
        synchronized(lock) {
            val now = nowSec()
            for ((k, e) in store.entries.toList()) {
                if (e.deleted || !e.expired(now)) continue
                put(k, e.copy(value = "", deleted = true, deletedAt = now, was = if (e.sig.isEmpty()) "" else e.valueHash()))
                swept++
            }
        }
        if (swept > 0) onChange?.invoke()
        return swept
    }

    /**
     * Drops tombstones older than [olderThanSec].
     *
     * This is the one operation that can resurrect a key: a peer that never saw the
     * delete and still holds the value will push it back once the tombstone is
     * gone. The age has to exceed the longest partition expected to heal.
     */
    fun gcTombstones(olderThanSec: Long): Int {
        if (olderThanSec <= 0) return 0
        var removed = 0
        synchronized(lock) {
            val cutoff = nowSec() - olderThanSec
            for ((k, e) in store.entries.toList()) {
                if (e.deleted && e.deletedAt != 0L && e.deletedAt < cutoff) {
                    drop(k)
                    removed++
                }
            }
        }
        if (removed > 0) onChange?.invoke()
        return removed
    }

    private fun entryUpdate(key: String, e: KvEntry) = KVUpdate(
        action = if (e.deleted) KVAction.DELETE else KVAction.SET,
        key = key,
        value = e.value,
        version = e.version,
        expiresAt = e.expiresAt,
        deletedAt = e.deletedAt,
        type = e.type,
        baseCounter = e.baseCounter,
        baseNode = e.baseNode,
        by = e.by,
        sig = e.sig,
        was = e.was,
    )

    companion object {
        /** Lo is exclusive: it is the sender's cursor, the last key it already advertised. */
        fun inDigestRange(key: String, lo: String, hi: String): Boolean {
            if (lo.isNotEmpty() && compareWireStrings(key, lo) <= 0) return false
            return hi.isEmpty() || compareWireStrings(key, hi) < 0
        }
    }
}
