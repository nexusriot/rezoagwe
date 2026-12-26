package com.nexusriot.rezoagwe.proto

import java.math.BigInteger
import java.nio.ByteBuffer
import java.security.GeneralSecurityException
import java.security.KeyFactory
import java.security.KeyPairGenerator
import java.security.MessageDigest
import java.security.PublicKey
import java.security.Signature
import java.security.interfaces.ECPrivateKey
import java.security.interfaces.ECPublicKey
import java.security.spec.ECFieldFp
import java.security.spec.ECGenParameterSpec
import java.security.spec.ECParameterSpec
import java.security.spec.ECPoint
import java.security.spec.ECPrivateKeySpec
import java.security.spec.ECPublicKeySpec
import java.util.Base64
import javax.crypto.KeyAgreement
import kotlinx.serialization.EncodeDefault
import kotlinx.serialization.ExperimentalSerializationApi
import kotlinx.serialization.SerialName
import kotlinx.serialization.Serializable

object Role {
    const val ADMIN = "admin"
    const val WRITER = "writer"
    const val READER = "reader"
    const val REMOVED = "removed"

    /** A rendezvous that administrators approved. It gets the key and the member list, and nothing else. */
    const val RENDEZVOUS = "rendezvous"
    val ALL = setOf(ADMIN, WRITER, READER, REMOVED, RENDEZVOUS)
}

/** What an administrator decided about a member, signed by them. */
@Serializable
data class MemberRecord(
    val member: String = "",
    val role: String = "",
    val nick: String = "",
    /** The node id the member writes under. Nobody else may use it. */
    val node: String = "",
    /** Orders decisions about one member: the highest holds. */
    val seq: Long = 0,
    val at: Long = 0,
    val by: String = "",
    val sig: String = "",
) {
    internal fun parts(cluster: String): Array<Any> = arrayOf(cluster, member, role, nick, node, seq, at)

    /** Whether this replaces [other]. Administrators deciding at once settle it by signature. */
    fun newerThan(other: MemberRecord): Boolean = if (seq != other.seq) seq > other.seq else sig > other.sig
}

/** A pre-shared key that an administrator made, signed by them. [seq] counts the changes. */
@Serializable
data class KeyRecord(val seq: Long = 0, val key: String = "", val at: Long = 0, val by: String = "", val sig: String = "") {
    internal fun parts(cluster: String): Array<Any> = arrayOf(cluster, seq, key, at)

    /** Whether this replaces [other]. Administrators deciding at once settle it by signature. */
    fun newerThan(other: KeyRecord): Boolean = if (seq != other.seq) seq > other.seq else sig > other.sig
}

/**
 * Who may change the keys that start with [prefix], signed by an administrator.
 * Go's pkg/proto/rule.go says how rules are read.
 */
@OptIn(ExperimentalSerializationApi::class)
@Serializable
data class WriteRule(
    @EncodeDefault val prefix: String = "",
    /** Member ids in order, or [ANY_WRITER] alone. Administrators need no mention. */
    @EncodeDefault val writers: List<String> = emptyList(),
    /** Takes the rule for this prefix away. */
    val off: Boolean = false,
    val seq: Long = 0,
    val at: Long = 0,
    val by: String = "",
    val sig: String = "",
) {
    internal fun parts(cluster: String): Array<Any> = arrayOf(cluster, prefix, off, writers.joinToString(","), seq, at)

    /** Whether this replaces [other]. Administrators deciding at once settle it by signature. */
    fun newerThan(other: WriteRule): Boolean = if (seq != other.seq) seq > other.seq else sig > other.sig

    /** What is wrong with the form of the rule, or "". There is one way to write each. */
    fun fault(): String {
        val bytes = prefix.toByteArray()
        return when {
            bytes.size > MAX_PREFIX || String(bytes) != prefix -> "a prefix is text of at most $MAX_PREFIX bytes"
            writers.size > MAX_WRITERS -> "a rule names at most $MAX_WRITERS members"
            off && writers.isNotEmpty() -> "a rule that is off names nobody"
            writers == listOf(ANY_WRITER) -> ""
            writers.any { Identity.parseMember(it) != it } -> "a rule names members by their ids"
            writers.zipWithNext().any { (a, b) -> a >= b } -> "the members of a rule are in order, each once"
            else -> ""
        }
    }

    companion object {
        /** Among the writers it stands for every member that may write at all. */
        const val ANY_WRITER = "*"
        const val MAX_RULES = 1024
        private const val MAX_WRITERS = 256
        internal const val MAX_PREFIX = 512
    }
}

@Serializable
data class Members(
    val from: String = "", val records: List<MemberRecord> = emptyList(), val rules: List<WriteRule> = emptyList(),
    /** Who can read which values. */
    @SerialName("private") val privates: List<PrivateRule> = emptyList(),
)

private const val COORDINATE = 32
private const val CHAT_DOMAIN = "rezoagwe/chat/v1"
private const val MEMBER_DOMAIN = "rezoagwe/member/v1"
private const val VALUE_DOMAIN = "rezoagwe/value/v1"
private const val KEY_DOMAIN = "rezoagwe/key/v1"
private const val RULE_DOMAIN = "rezoagwe/rule/v1"

private fun ChatMessage.parts(): Array<Any> = arrayOf(node, seq, ts, sender, nick, text, action)

/**
 * What a value's signature covers, or null when it has a form no writer gives it.
 * Go's pkg/proto/signed.go says why values are signed, and by whom.
 */
private fun KVUpdate.parts(cluster: String): Array<Any>? {
    var action = action
    var hash = if (value.isEmpty()) "" else {
        MessageDigest.getInstance("SHA-256").digest(valueBytes(value)).joinToString("") { "%02x".format(it) }
    }
    var deletedAt = deletedAt
    when {
        this.action == KVAction.SET ->
            if (was.isNotEmpty() || deletedAt != 0L || (type.isNotEmpty() && expiresAt != 0L)) return null
        !deleted || value.isNotEmpty() || type.isNotEmpty() || baseCounter != 0L || baseNode.isNotEmpty() -> return null
        expiresAt != 0L -> {
            // Expired. Every node does that by itself, so nobody signs it.
            action = KVAction.SET
            hash = was
            deletedAt = 0
        }
        was.isNotEmpty() || deletedAt == 0L -> return null // the time would be filled in by whoever stores it
    }
    return arrayOf(
        cluster, key, action, hash, version.counter, version.node, expiresAt, deletedAt, type, baseCounter, baseNode,
    )
}

/** What a signature covers. Each part goes with its length, so that no two messages read the same. */
internal inline fun cover(domain: String, parts: Array<out Any>, update: (ByteArray) -> Unit) {
    update("$domain\u0000".toByteArray())
    for (p in parts) {
        val data = p as? ByteArray ?: p.toString().toByteArray()
        update(ByteBuffer.allocate(4).putInt(data.size).array())
        update(data)
    }
}

/** A positive number as exactly 32 bytes. */
private fun BigInteger.fixed(): ByteArray {
    val b = toByteArray()
    return ByteArray(COORDINATE).also { out ->
        val from = maxOf(0, b.size - COORDINATE)
        b.copyInto(out, COORDINATE - (b.size - from), from)
    }
}

/**
 * A node's own key pair, the twin of Go's pkg/proto/identity.go. Everybody in a
 * cluster has the pre-shared key, so it cannot say which of them sent something;
 * a signature can. The curve is P-256, which every platform here can do.
 */
class Identity private constructor(private val d: BigInteger, point: ECPoint) {
    /** The public key: both coordinates, 64 bytes. */
    val public: ByteArray = encode(point)
    val member: String = memberOf(public)

    /** The private key, to be stored. */
    val secret: String get() = scalar.joinToString("") { "%02x".format(it) }
    internal val scalar: ByteArray get() = d.fixed()

    private val key = KeyFactory.getInstance("EC").generatePrivate(ECPrivateKeySpec(d, curve))

    fun sign(domain: String, vararg parts: Any): ByteArray = Signature.getInstance(ALGORITHM).run {
        initSign(key)
        cover(domain, parts, ::update)
        fromDer(sign())
    }

    /** What only this key and the one [other] is the public half of can work out; null if that is no point of the curve. */
    internal fun agree(other: ByteArray): ByteArray? {
        val public = publicKey(other) ?: return null
        return KeyAgreement.getInstance("ECDH").run {
            init(key)
            doPhase(public, true)
            generateSecret()
        }
    }

    private fun text(b: ByteArray) = Base64.getEncoder().encodeToString(b)

    /** A chat line signed as its author, for the peers it reaches through others. */
    fun signChat(m: ChatMessage): ChatMessage = m.copy(key = text(public), sig = text(sign(CHAT_DOMAIN, *m.parts())))

    /** An update signed as this member's. */
    fun signValue(cluster: String, u: KVUpdate): KVUpdate {
        val parts = u.parts(cluster) ?: return u.copy(by = "", sig = "")
        return u.copy(by = text(public), sig = text(sign(VALUE_DOMAIN, *parts)))
    }

    /** A decision about a member, signed. */
    fun signMember(cluster: String, r: MemberRecord): MemberRecord =
        r.copy(by = text(public), sig = text(sign(MEMBER_DOMAIN, *r.parts(cluster))))

    /** A pre-shared key this administrator made, signed. */
    fun signKey(cluster: String, r: KeyRecord): KeyRecord =
        r.copy(by = text(public), sig = text(sign(KEY_DOMAIN, *r.parts(cluster))))

    /** A write rule, signed. */
    fun signRule(cluster: String, r: WriteRule): WriteRule =
        r.copy(by = text(public), sig = text(sign(RULE_DOMAIN, *r.parts(cluster))))

    /** Who can read the values under a prefix, signed. */
    fun signPrivate(cluster: String, r: PrivateRule): PrivateRule =
        r.copy(by = text(public), sig = text(sign(PrivateRule.DOMAIN, *r.parts(cluster))))

    companion object {
        const val PUBLIC_KEY_LEN = 2 * COORDINATE
        const val SIGNATURE_LEN = 2 * COORDINATE
        internal const val FRAME_DOMAIN = "rezoagwe/frame/v1"
        private const val ALGORITHM = "SHA256withECDSA"

        internal fun newPair() = KeyPairGenerator.getInstance("EC").run {
            initialize(ECGenParameterSpec("secp256r1"))
            generateKeyPair()
        }

        /** The curve, off a key: the one way to its numbers that every Android version has. */
        private val curve: ECParameterSpec by lazy { (newPair().public as ECPublicKey).params }
        private val prime: BigInteger by lazy { (curve.curve.field as ECFieldFp).p }

        fun new(): Identity {
            val pair = newPair()
            return Identity((pair.private as ECPrivateKey).s, (pair.public as ECPublicKey).w)
        }

        /** Restores the identity [secret] came from. */
        fun of(secret: String): Identity {
            require(Regex("[0-9a-fA-F]{64}").matches(secret)) { "not a member key" }
            val d = BigInteger(secret, 16)
            require(d.signum() > 0 && d < curve.order) { "not a member key" }
            return Identity(d, times(d))
        }

        /** The public point of a private key, which the platform offers no way to compute. */
        private fun times(d: BigInteger): ECPoint {
            var sum: ECPoint? = null
            var step = curve.generator
            for (i in 0 until d.bitLength()) {
                if (d.testBit(i)) sum = sum?.let { add(it, step) } ?: step
                step = add(step, step)
            }
            return sum!!
        }

        /** Neither the point at infinity nor a point and its mirror image comes up in [times]. */
        private fun add(a: ECPoint, b: ECPoint): ECPoint {
            val slope = if (a == b) {
                (a.affineX.pow(2) * BigInteger.valueOf(3) + curve.curve.a) * (a.affineY.shiftLeft(1)).modInverse(prime)
            } else {
                (b.affineY - a.affineY) * (b.affineX - a.affineX).modInverse(prime)
            }.mod(prime)
            val x = (slope.pow(2) - a.affineX - b.affineX).mod(prime)
            return ECPoint(x, (slope * (a.affineX - x) - a.affineY).mod(prime))
        }

        private fun onCurve(x: BigInteger, y: BigInteger): Boolean = x < prime && y < prime &&
            (y.pow(2) - x.pow(3) - curve.curve.a * x - curve.curve.b).mod(prime).signum() == 0

        private fun encode(p: ECPoint) = p.affineX.fixed() + p.affineY.fixed()

        internal fun publicOf(key: ECPublicKey): ByteArray = encode(key.w)

        /** Reads a public key, or null if it is no point of the curve. */
        internal fun publicKey(public: ByteArray): PublicKey? {
            if (public.size != PUBLIC_KEY_LEN) return null
            val x = BigInteger(1, public.copyOf(COORDINATE))
            val y = BigInteger(1, public.copyOfRange(COORDINATE, PUBLIC_KEY_LEN))
            if (!onCurve(x, y)) return null
            return KeyFactory.getInstance("EC").generatePublic(ECPublicKeySpec(ECPoint(x, y), curve))
        }

        /** The id of a public key: short enough to compare by eye. */
        fun memberOf(public: ByteArray): String =
            MessageDigest.getInstance("SHA-256").digest(public).copyOf(16).joinToString("") { "%02x".format(it) }

        /** Reads a member id as a person may have copied it; null if it is none. */
        fun parseMember(s: String): String? =
            s.replace("-", "").replace(" ", "").lowercase().takeIf { Regex("[0-9a-f]{32}").matches(it) }

        fun verify(public: ByteArray, sig: ByteArray, domain: String, vararg parts: Any): Boolean {
            if (sig.size != SIGNATURE_LEN) return false
            return try {
                val key = publicKey(public) ?: return false
                Signature.getInstance(ALGORITHM).run {
                    initVerify(key)
                    cover(domain, parts, ::update)
                    verify(toDer(sig))
                }
            } catch (_: GeneralSecurityException) {
                false
            }
        }

        /** The member who signed, or "". */
        private fun signer(key: String, sig: String, domain: String, parts: Array<Any>): String {
            val public = base64(key)
            return if (verify(public, base64(sig), domain, *parts)) memberOf(public) else ""
        }

        /** Only the one way to write it: every port has to accept the same. */
        internal fun base64(s: String): ByteArray = try {
            Base64.getDecoder().decode(s).takeIf { Base64.getEncoder().encodeToString(it) == s }
        } catch (_: IllegalArgumentException) {
            null
        } ?: ByteArray(0)

        /** The member who signed an update, or "". */
        fun valueSigner(cluster: String, u: KVUpdate): String {
            if (u.sig.isEmpty()) return ""
            return signer(u.by, u.sig, VALUE_DOMAIN, u.parts(cluster) ?: return "")
        }

        /** The member an update names, without checking the signature. */
        fun namedSigner(u: KVUpdate): String {
            if (u.sig.isEmpty()) return ""
            return base64(u.by).takeIf { it.size == PUBLIC_KEY_LEN }?.let { memberOf(it) }.orEmpty()
        }

        /** The member who signed a chat line, or "". */
        fun chatAuthor(m: ChatMessage): String = signer(m.key, m.sig, CHAT_DOMAIN, m.parts())

        /** The member who signed a record, or "". */
        fun recordAdmin(cluster: String, r: MemberRecord): String = signer(r.by, r.sig, MEMBER_DOMAIN, r.parts(cluster))

        /** The member who signed a key record, or "". */
        fun keyAdmin(cluster: String, r: KeyRecord): String = signer(r.by, r.sig, KEY_DOMAIN, r.parts(cluster))

        /** The member who signed a write rule, or "". */
        fun ruleAdmin(cluster: String, r: WriteRule): String = signer(r.by, r.sig, RULE_DOMAIN, r.parts(cluster))

        /** The member who signed a private rule, or "". */
        fun privateAdmin(cluster: String, r: PrivateRule): String = signer(r.by, r.sig, PrivateRule.DOMAIN, r.parts(cluster))

        // The platform writes a signature as two DER integers, and the protocol
        // as two numbers of 32 bytes. Each takes 33 bytes at most, so that every
        // length here fits one byte.

        internal fun toDer(sig: ByteArray): ByteArray {
            fun int(from: Int): ByteArray {
                val b = BigInteger(1, sig.copyOfRange(from, from + COORDINATE)).toByteArray()
                return byteArrayOf(2, b.size.toByte()) + b
            }
            val body = int(0) + int(COORDINATE)
            return byteArrayOf(0x30, body.size.toByte()) + body
        }

        internal fun fromDer(der: ByteArray): ByteArray {
            fun int(at: Int) = BigInteger(1, der.copyOfRange(at + 2, at + 2 + der[at + 1]))
            return int(2).fixed() + int(4 + der[3]).fixed()
        }
    }
}
