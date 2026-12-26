package com.nexusriot.rezoagwe.proto

import java.security.GeneralSecurityException
import java.security.MessageDigest
import java.security.SecureRandom
import java.util.Base64
import javax.crypto.Cipher
import javax.crypto.Mac
import javax.crypto.spec.GCMParameterSpec
import javax.crypto.spec.SecretKeySpec
import kotlinx.serialization.EncodeDefault
import kotlinx.serialization.ExperimentalSerializationApi
import kotlinx.serialization.Serializable

/*
 * Values that only chosen members can read, the twin of Go's pkg/proto/private.go,
 * which says how it works. A prefix has a key pair; values are encrypted for its
 * public half, and the private half is in a signed rule, once for each reader.
 */

private const val BOX_DOMAIN = "rezoagwe/box/v1"
private const val SCALAR_LEN = 32
private const val NONCE_LEN = 24
private const val TAG_LEN = 16
private const val BOX_HEAD_LEN = Identity.PUBLIC_KEY_LEN + NONCE_LEN
private const val BOX_OVERHEAD = BOX_HEAD_LEN + TAG_LEN
private const val KEY_ID_LEN = 8

/** Starts a value that is encrypted, which goes on with the id of its key, a colon and a box. */
private const val PRIVATE_MARK = "rezoagwe:private:"
private const val PRIVATE_HEAD_LEN = PRIVATE_MARK.length + KEY_ID_LEN + 1

/** The id of the key a value is encrypted for, or "" when it is not. */
fun privateKeyOf(value: String): String =
    if (value.length >= PRIVATE_HEAD_LEN && value.startsWith(PRIVATE_MARK) && value[PRIVATE_HEAD_LEN - 1] == ':') {
        value.substring(PRIVATE_MARK.length, PRIVATE_HEAD_LEN - 1)
    } else ""

private val random = SecureRandom()
private fun nonce() = ByteArray(NONCE_LEN).also(random::nextBytes)
private fun text(b: ByteArray) = Base64.getEncoder().encodeToString(b)

private fun keyId(public: ByteArray) =
    MessageDigest.getInstance("SHA-256").digest(public).copyOf(KEY_ID_LEN / 2).joinToString("") { "%02x".format(it) }

/** What a box is bound to besides its key: it only opens where it belongs. */
private fun context(domain: String, vararg parts: Any): ByteArray =
    MessageDigest.getInstance("SHA-256").run { cover(domain, parts, ::update); digest() }

private fun crypt(mode: Int, key: ByteArray, nonce: ByteArray, about: ByteArray, data: ByteArray, from: Int = 0): ByteArray =
    Cipher.getInstance("AES/GCM/NoPadding").run {
        init(mode, Codec.xaesKey(key, nonce), GCMParameterSpec(TAG_LEN * 8, nonce, 12, 12))
        updateAAD(about)
        doFinal(data, from, data.size - from)
    }

private fun sealBox(key: ByteArray, sender: ByteArray, nonce: ByteArray, about: ByteArray, plain: ByteArray): String =
    text(sender + nonce + crypt(Cipher.ENCRYPT_MODE, key, nonce, about, plain))

private fun openBox(key: ByteArray, box: ByteArray, about: ByteArray): ByteArray? = try {
    crypt(Cipher.DECRYPT_MODE, key, box.copyOfRange(Identity.PUBLIC_KEY_LEN, BOX_HEAD_LEN), about, box, BOX_HEAD_LEN)
} catch (_: GeneralSecurityException) {
    null
}

/** A key pair that values or keys are encrypted for. */
class BoxKey(private val pair: Identity = Identity.new()) {
    val public: ByteArray get() = pair.public
    val publicText: String = text(pair.public)
    val id: String = keyId(pair.public)
    internal val scalar: ByteArray get() = pair.scalar

    /** The key of a box that [sender] made for [receiver], one of which is this; null if [other] is no point of the curve. */
    internal fun agree(other: ByteArray, sender: ByteArray, receiver: ByteArray): ByteArray? {
        val shared = pair.agree(other) ?: return null
        return Mac.getInstance("HmacSHA256").run {
            init(SecretKeySpec(shared, "HmacSHA256"))
            update("$BOX_DOMAIN\u0000".toByteArray())
            update(sender)
            doFinal(receiver)
        }
    }

    internal fun open(box: String, about: ByteArray): ByteArray? {
        val b = Identity.base64(box)
        if (b.size < BOX_OVERHEAD) return null
        val sender = b.copyOf(Identity.PUBLIC_KEY_LEN)
        return agree(sender, sender, public)?.let { openBox(it, b, about) }
    }

    companion object {
        /** The key [scalar] is the private half of, or null. */
        internal fun of(scalar: ByteArray): BoxKey? =
            runCatching { BoxKey(Identity.of(scalar.joinToString("") { "%02x".format(it) })) }.getOrNull()
    }
}

private fun boxFor(receiver: ByteArray, about: ByteArray, plain: ByteArray): String {
    val own = BoxKey()
    val key = requireNotNull(own.agree(receiver, own.public, receiver)) { "not a public key" }
    return sealBox(key, own.public, nonce(), about, plain)
}

/**
 * Encrypts values for one public key. Agreeing on a key is most of the work, so all
 * its values share one: the nonces are long enough to be random.
 */
class PrivateSender(public: String, private val own: BoxKey = BoxKey()) {
    private val receiver = Identity.base64(public)
    private val key = requireNotNull(own.agree(receiver, own.public, receiver)) { "the rule has no valid key" }
    private val head = "$PRIVATE_MARK${keyId(receiver)}:"

    /** Encrypts the value of a key, for that key only. */
    fun seal(cluster: String, key: String, value: String): String = seal(cluster, key, value, nonce())

    internal fun seal(cluster: String, key: String, value: String, nonce: ByteArray): String =
        head + sealBox(this.key, own.public, nonce, context(PrivateRule.DOMAIN, cluster, key), valueBytes(value))
}

/** Opens values with the keys of the rules a node reads by. Callers see to it that one thread does so at a time. */
class PrivateReader(keys: List<BoxKey> = emptyList()) {
    private val keys = keys.associateBy { it.id }
    private val agreed = HashMap<String, ByteArray>()

    /** The value of a key as it was written, or null. */
    fun open(cluster: String, key: String, value: String): String? {
        val id = privateKeyOf(value)
        val k = keys[id] ?: return null
        val box = Identity.base64(value.substring(PRIVATE_HEAD_LEN))
        if (box.size < BOX_OVERHEAD) return null
        val sender = box.copyOf(Identity.PUBLIC_KEY_LEN)
        val at = id + String(sender, Charsets.ISO_8859_1)
        val known = agreed[at]
        val shared = known ?: k.agree(sender, sender, k.public) ?: return null
        val plain = openBox(shared, box, context(PrivateRule.DOMAIN, cluster, key)) ?: return null
        if (known == null) {
            if (agreed.size >= MAX_AGREED) agreed.clear() // only costs time
            agreed[at] = shared
        }
        return valueOf(plain)
    }

    private companion object {
        const val MAX_AGREED = 8192
    }
}

/** The private half of a rule's key, encrypted for one member. */
@Serializable
data class KeyBox(val member: String = "", val box: String = "")

/** Who can read the values under [prefix], signed by an administrator. */
@OptIn(ExperimentalSerializationApi::class)
@Serializable
data class PrivateRule(
    @EncodeDefault val prefix: String = "",
    /** Member ids in order. Administrators read too and need no mention. */
    @EncodeDefault val readers: List<String> = emptyList(),
    /** Values are not private any more. The keys stay, for those that still are. */
    val off: Boolean = false,
    @EncodeDefault val public: String = "",
    @EncodeDefault val boxes: List<KeyBox> = emptyList(),
    /** The private halves this one replaced, newest first, encrypted for [public]. */
    val older: String = "",
    val seq: Long = 0,
    val at: Long = 0,
    val by: String = "",
    val sig: String = "",
) {
    internal fun parts(cluster: String): Array<Any> = arrayOf(
        cluster, prefix, off, readers.joinToString(","), public, boxes.joinToString(",") { "${it.member}:${it.box}" }, older, seq, at,
    )

    /** Whether this replaces [other]. Administrators deciding at once settle it by signature. */
    fun newerThan(other: PrivateRule): Boolean = if (seq != other.seq) seq > other.seq else sig > other.sig

    /** What is wrong with the form of the rule, or "". There is one way to write each. */
    fun fault(): String {
        val bytes = prefix.toByteArray()
        val old = Identity.base64(older)
        return when {
            boxes.any { Identity.base64(it.box).size != BOX_OVERHEAD + SCALAR_LEN } -> "a private rule has a box of the wrong size"
            bytes.size > WriteRule.MAX_PREFIX || String(bytes) != prefix -> "a prefix is text of at most ${WriteRule.MAX_PREFIX} bytes"
            readers.size > MAX_READERS || boxes.size > MAX_READERS -> "a private rule has at most $MAX_READERS readers"
            off && readers.isNotEmpty() -> "a rule that is off names nobody"
            !ordered(readers) || !ordered(boxes.map { it.member }) -> "a private rule names members by their ids, in order, each once"
            Identity.base64(public).size != Identity.PUBLIC_KEY_LEN -> "a private rule needs a public key"
            older.isNotEmpty() && (old.size <= BOX_OVERHEAD || (old.size - BOX_OVERHEAD) % SCALAR_LEN != 0 ||
                old.size > BOX_OVERHEAD + MAX_KEYS * SCALAR_LEN) -> "the older keys of a private rule have the wrong size"
            else -> ""
        }
    }

    /**
     * This rule with [keys] in it, the newest first, and the private half of that for
     * each reader. [publics] maps member ids to public keys in base64.
     */
    fun filled(cluster: String, keys: List<BoxKey>, publics: Map<String, String>): PrivateRule {
        val newest = keys.first()
        val boxes = publics.toSortedMap().map { (member, public) ->
            val p = Identity.base64(public)
            require(p.size == Identity.PUBLIC_KEY_LEN && Identity.memberOf(p) == member) { "not the public key of $member" }
            KeyBox(member, boxFor(p, context(BOX_DOMAIN, cluster, prefix, member), newest.scalar))
        }
        val replaced = keys.drop(1).take(MAX_KEYS).fold(ByteArray(0)) { all, k -> all + k.scalar }
        val older = if (replaced.isEmpty()) "" else boxFor(newest.public, context(BOX_DOMAIN, cluster, prefix, ""), replaced)
        return copy(public = newest.publicText, boxes = boxes, older = older)
    }

    /** The keys of this rule, newest first, or none if [self] is not a reader. [load] gives the key of a scalar. */
    fun keys(cluster: String, self: BoxKey, load: (ByteArray) -> BoxKey? = BoxKey::of): List<BoxKey> {
        val member = Identity.memberOf(self.public)
        val mine = boxes.find { it.member == member } ?: return emptyList()
        val newest = self.open(mine.box, context(BOX_DOMAIN, cluster, prefix, member))?.let(load)
        if (newest == null || newest.publicText != public) return emptyList()
        val old = (if (older.isEmpty()) null else newest.open(older, context(BOX_DOMAIN, cluster, prefix, ""))) ?: ByteArray(0)
        return listOf(newest) + (0 until old.size / SCALAR_LEN).mapNotNull { load(old.copyOfRange(it * SCALAR_LEN, (it + 1) * SCALAR_LEN)) }
    }

    /** The id of [public], which values encrypted by this rule name. */
    fun keyId(): String = keyId(Identity.base64(public))

    companion object {
        internal const val DOMAIN = "rezoagwe/private/v1"
        const val MAX_RULES = 256

        /** Administrators included. */
        private const val MAX_READERS = 128
        private const val MAX_KEYS = 8

        private fun ordered(ids: List<String>) =
            ids.all { Identity.parseMember(it) == it } && ids.zipWithNext().all { (a, b) -> a < b }
    }
}
