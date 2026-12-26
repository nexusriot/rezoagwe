package com.nexusriot.rezoagwe.proto

import java.nio.ByteBuffer
import java.security.GeneralSecurityException
import java.security.MessageDigest
import java.security.SecureRandom
import java.util.Base64
import javax.crypto.Cipher
import javax.crypto.Mac
import javax.crypto.SecretKeyFactory
import javax.crypto.spec.GCMParameterSpec
import javax.crypto.spec.PBEKeySpec
import javax.crypto.spec.SecretKeySpec
import kotlinx.serialization.encodeToString

/** Why a frame was rejected. Each maps to a counter, so drops are never silent. */
enum class DecodeError {
    SHORT_FRAME, BAD_MAC, CLOCK_SKEW, REPLAY, MALFORMED,

    /** A genuine frame of this cluster, from a version before encryption. */
    UNENCRYPTED,

    /** The second form of a message sent both ways, which is not a fault. */
    TWIN,

    /** Sealed for a temporary key this node no longer has: the sender knows it from before it restarted. */
    OLD_SESSION,
}

/** [frame] comes with [DecodeError.UNENCRYPTED] only: it is genuine, so its body can say who sent it. */
class DecodeException(val reason: DecodeError, val frame: Frame? = null) : Exception(reason.name)

/** An opened packet: its kind and its still-encoded JSON body. */
class Frame(
    val kind: Byte,
    val body: ByteArray,
    val encrypted: Boolean = true,
    /** The id of the key it was made with. */
    val key: String = "",
    /** The member who signed it, or "". */
    val member: String = "",
    /** The temporary key an answer is sealed for. */
    internal var session: ByteArray? = null,
    /** Their public key. */
    val public: ByteArray? = null,
)

/** How a node was last heard. */
data class Link(val addr: String = "", val encrypted: Boolean = false, val key: String = "", val temporary: Boolean = false)

/**
 * Frames, encrypts and replay-checks packets; the twin of pkg/proto/codec.go.
 *
 * A sealed frame, which is what every packet is:
 *
 *     byte[0]     = SEALED_MAGIC
 *     byte[1..4]  = key id
 *     byte[5..28] = nonce
 *     byte[29..]  = XAES-256-GCM of kind || unix timestamp (big endian) || body,
 *                   authenticating the five bytes before the nonce too
 *
 * One that starts with MEMBER_MAGIC says which member sent it: between the
 * timestamp and the body, the plaintext has the sender's public key and their
 * signature over nonce, kind || timestamp, and body.
 *
 * One that starts with SESSION_MAGIC goes under temporary keys; see [Sessions]:
 *
 *     byte[0]      = SESSION_MAGIC
 *     byte[1..4]   = id of the receiver's temporary key
 *     byte[5..28]  = nonce
 *     byte[29..92] = the sender's temporary public key
 *     byte[93..]   = XAES-256-GCM of form || kind || unix timestamp || body
 *
 * where form is 1 if a public key and a signature stand before the body, else 0.
 *
 * A signed frame is what nodes sent before encryption existed: authenticated,
 * but readable by anyone on the network. One is only made or accepted with
 * [allowUnencrypted]:
 *
 *     byte[0]      = kind
 *     byte[1..8]   = nonce
 *     byte[9..16]  = unix timestamp
 *     byte[17..48] = HMAC-SHA256 tag over the rest
 *     byte[49..]   = body
 */
class Codec(
    psk: String,
    cluster: String,
    /** Further keys whose frames are opened but never made. */
    accept: List<String> = emptyList(),
    val allowUnencrypted: Boolean = false,
    private val skewMillis: Long = DEFAULT_SKEW_MILLIS,
    private val now: () -> Long = System::currentTimeMillis,
    /**
     * Signs what is sent to nodes that understand it, and with [alwaysSign] to
     * every node, which a cluster with administrators needs.
     */
    private val identity: Identity? = null,
    @Volatile internal var alwaysSign: Boolean = false,
    /** Replaces the pre-shared key by one that is no passphrase, for the packets of an invitation. */
    key: ByteArray? = null,
) {
    internal class Key(val seal: ByteArray, val sign: ByteArray) {
        val id: ByteArray = keyId(seal)
        val name: String = hex(id)
    }

    /** The key to use, those it replaced, and further ones that are accepted. [older] has the names of those replaced. */
    private class Ring(val keys: List<Key>, val older: Set<String>)

    private val clusterName = cluster
    @Volatile private var ring: Lazy<Ring> = if (key != null) lazyOf(Ring(listOf(Key(key, key)), emptySet())) else ringOf(psk, emptyList(), accept)
    private val keys: List<Key> get() = ring.value.keys

    // Lazy: stretching a pre-shared key takes a while, and an engine is built on
    // the main thread.
    private fun ringOf(psk: String, older: List<String>, accept: List<String>) = lazy {
        val all = (listOf(psk) + older + accept).distinct()
        val keys = all.map { Key(deriveKey(it, clusterName), deriveSignKey(it, clusterName)) }
        Ring(keys, keys.indices.filter { it > 0 && all[it] in older }.map { keys[it].name }.toSet())
    }

    /**
     * Replaces the pre-shared keys: the one to use, those it replaced, and further
     * ones to accept. A peer that does not have the new one yet is still talked to
     * with an older one ([keyFor]). Whoever cannot wait works out the new key with
     * [deriveKey] first.
     */
    fun setKeys(psk: String, older: List<String>, accept: List<String>) {
        ring = ringOf(psk, older, accept)
    }

    /** Whether the keys are worked out, which takes a while. */
    val ready: Boolean get() = ring.isInitialized()

    /** The fingerprint of the key in use. */
    val fingerprint: String get() = keys.first().name

    /** Whether a key change replaced a key. Whoever only has such a one may have been shut out since. */
    fun replaced(name: String): Boolean = name in ring.value.older

    /** Records which key a peer said is its newest, by its fingerprint. */
    fun saysKey(addr: String, name: String) = synchronized(links) { link(addr).says = name }

    /** The newest key a peer heard lately is known to have, or "". */
    fun keyOf(addr: String): String = synchronized(links) {
        links[addr]?.takeIf { it.sealedAt > now() - LINK_MEMORY_MILLIS }?.let { it.says.ifEmpty { it.key } }.orEmpty()
    }

    /**
     * The key to talk to a peer with, and whether that is known to be right. Until
     * the keys were changed it is the only one frames are made with. After that it
     * is the newest that both have: the peer's own newest if it is known here, or
     * else the one it was last heard with, or for one not heard lately the newest.
     */
    private fun keyFor(addr: String): Pair<Key, Boolean> {
        val ring = ring.value
        val newest = ring.keys.first()
        if (ring.older.isEmpty()) return newest to true
        val (says, last) = synchronized(links) {
            links[addr]?.takeIf { it.sealedAt > now() - LINK_MEMORY_MILLIS }?.let { it.says to it.key }
        } ?: return newest to false
        val key = ring.keys.find { it.name == says } ?: ring.keys.find { it.name == last }
        return if (key == null) newest to false else key to true
    }

    /** The keys to send a message with, each in its own frame. A greeting for somebody who may have been away goes out with all. */
    private fun keysFor(addr: String, kind: Byte): List<Key> {
        val (key, heard) = keyFor(addr)
        if (heard || kind !in FIRST_CONTACT) return listOf(key)
        val ring = ring.value
        return ring.keys.filterIndexed { i, k -> i == 0 || k.name in ring.older }
    }

    private val random = SecureRandom()
    private class Seen(val at: Long, val encrypted: Boolean)
    private val seen = HashMap<Long, Seen>()
    private var lastPrune = 0L

    private class Heard(var sealedAt: Long = NEVER, var signedAt: Long = NEVER, var provesAt: Long = NEVER, var key: String = "", var says: String = "")
    private val links = HashMap<String, Heard>()
    internal var sessions = Sessions(now)

    /** The public half of this node's temporary key, for its hello. */
    fun sessionKey(): String = Base64.getEncoder().encodeToString(sessions.own().public)

    /** Records the temporary key a peer gave; true if it is another than before. */
    fun learnSession(addr: String, key: String): Boolean = sessions.learn(addr, key)

    /** The temporary key to send a message to [addr] with, or null. */
    private fun sessionWith(addr: String, kind: Byte): ByteArray? =
        if (!takesSession(kind)) null else sessions.of(addr)?.takeIf { given(it) }

    /** Whether this can be used as somebody's temporary key. */
    private fun given(public: ByteArray): Boolean = public.size == Identity.PUBLIC_KEY_LEN &&
        keys.first().let { sessions.sending(it.seal, it.name, public) } != null

    /** Has the answer to a request sealed for the temporary key that came with it, if one did. */
    fun answerTo(frame: Frame, key: String) {
        val public = Identity.base64(key)
        if (given(public)) frame.session = public
    }

    /** The fingerprints of the other keys accepted, without those that a key change replaced. */
    fun acceptedKeys(): List<String> = ring.value.let { r -> r.keys.drop(1).map { it.name }.filterNot { it in r.older } }

    /**
     * One message in whichever forms its receivers need, each made once. Both
     * begin their nonce with the same bytes, which is what lets a receiver that
     * understands both take the message once.
     */
    inner class Message(val kind: Byte, body: () -> ByteArray, unencryptedBody: () -> ByteArray?) {
        private val nonce = ByteArray(SEAL_NONCE_LEN).also(random::nextBytes)
        private val bytes: ByteArray by lazy(body)
        private val sealedFrames = HashMap<String, ByteArray>()
        private val provenFrames = HashMap<String, ByteArray>()

        /** The encrypted frame. Like the others it is made with the newest key unless told otherwise. */
        val sealed: ByteArray get() = sealed(keys.first())
        private fun sealed(key: Key): ByteArray = synchronized(sealedFrames) {
            sealedFrames.getOrPut(key.name) { seal(SEALED_MAGIC, nonce, header(kind), bytes, key = key) }
        }

        /**
         * The encrypted frame that says which member sent it. Its nonce is its
         * own: this is another plaintext under the same key.
         */
        val proven: ByteArray get() = proven(keys.first())
        private fun proven(key: Key): ByteArray {
            // A rendezvous may be older, and only cares who asks when there are administrators.
            if (identity == null || (kind in Kind.BOOTSTRAP_REGISTER..Kind.BOOTSTRAP_ROSTER && !alwaysSign)) return sealed(key)
            return synchronized(provenFrames) { provenFrames.getOrPut(key.name) {
                val own = ByteArray(SEAL_NONCE_LEN).also(random::nextBytes)
                val head = header(kind)
                val sig = identity.sign(Identity.FRAME_DOMAIN, own, head, bytes)
                seal(MEMBER_MAGIC, own, head, identity.public, sig, bytes, key = key)
            } }
        }

        private inner class Content(signer: Identity?) {
            val nonce = ByteArray(SEAL_NONCE_LEN).also(random::nextBytes)
            val parts: Array<ByteArray> = header(kind).let { head ->
                if (signer == null) arrayOf(byteArrayOf(0), head, bytes)
                else arrayOf(byteArrayOf(1), head, signer.public, signer.sign(Identity.FRAME_DOMAIN, nonce, head, bytes), bytes)
            }
        }
        private val bare by lazy { Content(null) }
        private val named by lazy { Content(identity) }

        /**
         * The frame only the holder of a temporary key can open. All receivers get
         * the same nonce, each under another key.
         */
        private fun forSession(receiver: ByteArray, proven: Boolean, key: Key): ByteArray {
            val content = if (proven) named else bare
            return sealSession(receiver, content.nonce, *content.parts, key = key)
        }

        /** The most any of its frames takes. */
        val size: Int get() = SESSION_OVERHEAD + PROOF_LEN + bytes.size

        /** The unencrypted frame, or null when it could carry nothing. */
        val signed: ByteArray? by lazy { unencryptedBody()?.let { sign(kind, nonce.copyOf(SIGN_NONCE_LEN), it) } }

        /**
         * What to send a peer so that it understands the message: normally the
         * sealed frame alone. While unencrypted nodes are allowed, one last heard
         * unencrypted gets the signed frame, and one not heard at all gets both,
         * sealed first.
         */
        fun frames(addr: String): List<ByteArray> {
            sessionWith(addr, kind)?.let { return listOf(forSession(it, proves(addr), keyFor(addr).first)) } // whoever gives a key encrypts
            val (useSealed, useSigned) = speaks(addr)
            val encrypted = if (!useSealed) emptyList() else keysFor(addr, kind).map { if (proves(addr)) proven(it) else sealed(it) }
            return encrypted + listOfNotNull(if (useSigned) signed else null)
        }

        /** The frame to answer another with: whoever sent it understands its form, and has its key. */
        fun reply(to: Frame): ByteArray {
            val key = keys.find { it.name == to.key && replaced(it.name) } ?: keys.first()
            return to.session?.takeIf { takesSession(kind) }?.let {
                forSession(it, to.member.isNotEmpty() || alwaysSign, key)
            } ?: when {
                to.member.isNotEmpty() || alwaysSign -> proven(key)
                to.encrypted -> sealed(key)
                else -> signed ?: sealed(key)
            }
        }

        /** The frame for a peer that just gave its temporary key, whatever was known about its address before; null if that is no key. */
        fun toSession(addr: String, session: String): ByteArray? =
            Identity.base64(session).takeIf { given(it) }?.let { forSession(it, true, keyFor(addr).first) }
    }

    inline fun <reified T : Any> message(kind: Byte, value: T): Message = Message(
        kind,
        { WireJson.encodeToString(value).toByteArray() },
        { (withoutBinary(value) as T?)?.let { WireJson.encodeToString(it).toByteArray() } },
    )

    /** Seals a message. */
    inline fun <reified T : Any> encode(kind: Byte, value: T): ByteArray = message(kind, value).sealed

    private fun timestamp() = ByteBuffer.allocate(TS_LEN).putLong(now() / 1000).array()

    /** What precedes a body inside a sealed frame. */
    internal fun header(kind: Byte): ByteArray = byteArrayOf(kind) + timestamp()

    internal fun seal(magic: Byte, nonce: ByteArray, vararg parts: ByteArray, key: Key = keys.first()): ByteArray =
        box(key.seal, byteArrayOf(magic) + key.id, nonce, ByteArray(0), *parts)

    /** [parts] begin with the form. */
    internal fun sealSession(receiver: ByteArray, nonce: ByteArray, vararg parts: ByteArray, key: Key = keys.first()): ByteArray {
        val (own, pair) = sessions.sending(key.seal, key.name, receiver) ?: throw DecodeException(DecodeError.MALFORMED)
        return box(pair, byteArrayOf(SESSION_MAGIC) + TemporaryKey.idOf(receiver), nonce, own.public, *parts)
    }

    /** [head], which is authenticated, the nonce, [clear], and the sealed parts. */
    private fun box(key: ByteArray, head: ByteArray, nonce: ByteArray, clear: ByteArray, vararg parts: ByteArray): ByteArray {
        val c = Cipher.getInstance(GCM)
        c.init(Cipher.ENCRYPT_MODE, xaesKey(key, nonce), GCMParameterSpec(SEAL_TAG_LEN * 8, nonce, 12, 12))
        c.updateAAD(head)
        val plain = ByteBuffer.allocate(parts.sumOf { it.size }).also { parts.forEach(it::put) }
        val at = BOX_AT + clear.size
        val frame = ByteBuffer.allocate(at + plain.capacity() + SEAL_TAG_LEN).put(head).put(nonce).put(clear)
        c.doFinal(plain.array(), 0, plain.capacity(), frame.array(), at)
        return frame.array()
    }

    /** What the box at [at] of a frame holds, or null if this key does not open it. */
    private fun unbox(key: ByteArray, frame: ByteArray, nonce: ByteArray, at: Int): ByteArray? {
        val c = Cipher.getInstance(GCM)
        c.init(Cipher.DECRYPT_MODE, xaesKey(key, nonce), GCMParameterSpec(SEAL_TAG_LEN * 8, nonce, 12, 12))
        c.updateAAD(frame, 0, HEAD_LEN)
        return try {
            c.doFinal(frame, at, frame.size - at)
        } catch (_: GeneralSecurityException) {
            null
        }
    }

    internal fun sign(kind: Byte, nonce: ByteArray, body: ByteArray): ByteArray {
        val head = byteArrayOf(kind) + nonce + timestamp()
        return head + hmac(keys.first().sign, head, body) + body
    }

    /**
     * Authenticates a frame and gives its content. Frames that fail
     * authentication, sit outside the accepted clock skew, reuse a nonce or are
     * not encrypted when they have to be throw a [DecodeException].
     */
    fun decode(frame: ByteArray): Frame = when {
        frame.isEmpty() -> throw DecodeException(DecodeError.SHORT_FRAME)
        frame[0] == SESSION_MAGIC -> openSession(frame)
        frame[0] == SEALED_MAGIC || frame[0] == MEMBER_MAGIC -> openSealed(frame)
        else -> openSigned(frame)
    }

    private fun openSealed(frame: ByteArray): Frame {
        if (frame.size < SEALED_OVERHEAD) throw DecodeException(DecodeError.SHORT_FRAME)
        val id = frame.copyOfRange(1, HEAD_LEN)
        val nonce = frame.copyOfRange(HEAD_LEN, BOX_AT)
        for (k in keys) {
            if (!k.id.contentEquals(id)) continue
            val plain = unbox(k.seal, frame, nonce, BOX_AT) ?: continue
            return unwrap(plain, nonce, frame[0] == MEMBER_MAGIC, k.name)
        }
        throw DecodeException(DecodeError.BAD_MAC)
    }

    private fun openSession(frame: ByteArray): Frame {
        if (frame.size < SESSION_OVERHEAD) throw DecodeException(DecodeError.SHORT_FRAME)
        val nonce = frame.copyOfRange(HEAD_LEN, BOX_AT)
        val sender = frame.copyOfRange(BOX_AT, SESSION_BOX_AT)
        val own = sessions.byId(frame.copyOfRange(1, HEAD_LEN)) ?: throw DecodeException(DecodeError.OLD_SESSION)
        for (k in keys) {
            val key = sessions.opening(own, k.seal, k.name, sender) ?: break
            val plain = unbox(key, frame, nonce, SESSION_BOX_AT) ?: continue
            sessions.opened(own, k.name, sender, key)
            if (plain[0] !in 0..1) throw DecodeException(DecodeError.SHORT_FRAME)
            return unwrap(plain.copyOfRange(1, plain.size), nonce, plain[0].toInt() == 1, k.name, sender)
        }
        throw DecodeException(DecodeError.BAD_MAC)
    }

    /** What an opened box holds. */
    private fun unwrap(plain: ByteArray, nonce: ByteArray, proven: Boolean, key: String, session: ByteArray? = null): Frame {
        var bodyAt = 1 + TS_LEN
        var member = ""
        var by: ByteArray? = null
        if (proven) {
            bodyAt += PROOF_LEN
            if (plain.size < bodyAt) throw DecodeException(DecodeError.SHORT_FRAME)
            val head = plain.copyOf(1 + TS_LEN)
            val public = plain.copyOfRange(head.size, head.size + Identity.PUBLIC_KEY_LEN)
            val sig = plain.copyOfRange(head.size + Identity.PUBLIC_KEY_LEN, bodyAt)
            if (!Identity.verify(public, sig, Identity.FRAME_DOMAIN, nonce, head, plain.copyOfRange(bodyAt, plain.size))) {
                throw DecodeException(DecodeError.BAD_MAC)
            }
            member = Identity.memberOf(public)
            by = public
        }
        val opened = Frame(plain[0], plain.copyOfRange(bodyAt, plain.size), true, key, member, session, by)
        return admit(opened, ByteBuffer.wrap(plain, 1, TS_LEN).long, ByteBuffer.wrap(nonce).long)
    }

    private fun openSigned(frame: ByteArray): Frame {
        if (frame.size < SIGN_HEADER_LEN) throw DecodeException(DecodeError.SHORT_FRAME)
        val tagAt = 1 + SIGN_NONCE_LEN + TS_LEN
        val head = frame.copyOf(tagAt)
        val tag = frame.copyOfRange(tagAt, SIGN_HEADER_LEN)
        val body = frame.copyOfRange(SIGN_HEADER_LEN, frame.size)
        for (k in keys) {
            if (!MessageDigest.isEqual(tag, hmac(k.sign, head, body))) continue
            val opened = Frame(frame[0], body, encrypted = false, key = k.name)
            return admit(opened, ByteBuffer.wrap(frame, 1 + SIGN_NONCE_LEN, TS_LEN).long, ByteBuffer.wrap(frame, 1, SIGN_NONCE_LEN).long)
        }
        throw DecodeException(DecodeError.BAD_MAC)
    }

    /** The checks an authentic frame still has to pass. */
    private fun admit(frame: Frame, ts: Long, nonce: Long): Frame {
        val nowMillis = now()
        val delta = nowMillis - ts * 1000
        if (delta > skewMillis || delta < -skewMillis) throw DecodeException(DecodeError.CLOCK_SKEW)
        synchronized(seen) {
            // Entries older than twice the skew can never be accepted again on
            // timestamp grounds, so they are dropped rather than kept forever.
            if (nowMillis - lastPrune > skewMillis) {
                val cutoff = nowMillis - 2 * skewMillis
                seen.values.removeAll { it.at < cutoff }
                lastPrune = nowMillis
            }
            seen[nonce]?.let {
                throw DecodeException(if (it.encrypted == frame.encrypted) DecodeError.REPLAY else DecodeError.TWIN)
            }
            // Not remembered: a sender that does not know this node yet sends the
            // sealed form as well, which has to get through.
            if (!frame.encrypted && !allowUnencrypted) throw DecodeException(DecodeError.UNENCRYPTED, frame)
            seen[nonce] = Seen(nowMillis, frame.encrypted)
        }
        return frame
    }

    /** Records how a peer was last heard. */
    fun heard(addr: String, frame: Frame) {
        if (addr.isEmpty()) return
        synchronized(links) {
            val l = link(addr)
            if (frame.encrypted) l.sealedAt = now() else l.signedAt = now()
            l.key = frame.key
        }
    }

    /**
     * Records that a peer said it opens sealed frames, though it said so in the
     * other form. Without it, two nodes that each lost the other's sealed
     * greeting would go on talking in the clear.
     */
    fun understands(addr: String) = synchronized(links) { link(addr).sealedAt = now() }

    /**
     * Records that a peer said it opens frames that name their member. Until it
     * does it gets frames that every encrypting version reads.
     */
    fun understandsSigned(addr: String) = synchronized(links) {
        val l = link(addr)
        l.sealedAt = now()
        l.provesAt = l.sealedAt
    }

    private fun proves(addr: String): Boolean {
        if (identity == null || alwaysSign) return alwaysSign
        return synchronized(links) { (links[addr]?.provesAt ?: NEVER) > now() - LINK_MEMORY_MILLIS }
    }

    private fun link(addr: String): Heard {
        links[addr]?.let { return it }
        if (links.size >= MAX_LINKS) {
            val cutoff = now() - LINK_MEMORY_MILLIS
            links.values.removeAll { it.sealedAt <= cutoff && it.signedAt <= cutoff }
            if (links.size >= MAX_LINKS) links.clear() // only costs sending both forms for a moment
        }
        return Heard().also { links[addr] = it }
    }

    private fun speaks(addr: String): Pair<Boolean, Boolean> {
        if (!allowUnencrypted) return true to false
        val cutoff = now() - LINK_MEMORY_MILLIS
        synchronized(links) {
            val l = links[addr]
            if (l != null && l.sealedAt > cutoff) return true to false
            if (l != null && l.signedAt > cutoff) return false to true
        }
        return true to true
    }

    /** How each node heard within the last half minute was heard. */
    fun links(): List<Link> {
        val cutoff = now() - LINK_MEMORY_MILLIS
        return synchronized(links) {
            links.filterValues { it.sealedAt > cutoff || it.signedAt > cutoff }
                .map { (addr, l) -> Link(addr, l.sealedAt > cutoff, l.key, sessions.of(addr) != null) }
        }.sortedBy { it.addr }
    }

    companion object {
        /** No message kind, so a first byte tells the two forms apart. */
        const val SEALED_MAGIC: Byte = 0xe3.toByte()

        /** A sealed frame that says which member sent it. */
        const val MEMBER_MAGIC: Byte = 0xe4.toByte()

        /** A frame under temporary keys. */
        const val SESSION_MAGIC: Byte = 0xe5.toByte()
        const val DEFAULT_SKEW_MILLIS = 30_000L
        const val DEFAULT_CLUSTER = "rezoagwe"

        private const val TS_LEN = 8
        private const val SEAL_NONCE_LEN = 24
        private const val SEAL_TAG_LEN = 16
        private const val HEAD_LEN = 1 + 4
        private const val BOX_AT = HEAD_LEN + SEAL_NONCE_LEN

        /** What sealing adds to a body. */
        const val SEALED_OVERHEAD = BOX_AT + 1 + TS_LEN + SEAL_TAG_LEN
        private const val PROOF_LEN = Identity.PUBLIC_KEY_LEN + Identity.SIGNATURE_LEN
        private const val SESSION_BOX_AT = BOX_AT + Identity.PUBLIC_KEY_LEN
        private const val SESSION_OVERHEAD = SESSION_BOX_AT + 1 + 1 + TS_LEN + SEAL_TAG_LEN

        /** Not how nodes meet, or part, which has to be readable without a temporary key, nor what a rendezvous reads. */
        private fun takesSession(kind: Byte) = kind == Kind.KEYS || kind == Kind.JOINED || (kind < Kind.BOOTSTRAP_REGISTER &&
            kind != Kind.HELLO && kind != Kind.GOODBYE && kind != Kind.MEMBERS && kind != Kind.STATE_REQUEST)

        /** How nodes meet, or meet again. */
        private val FIRST_CONTACT = setOf(Kind.HELLO, Kind.BOOTSTRAP_REGISTER, Kind.BOOTSTRAP_DISCOVER)

        /** The fingerprint of the key a frame says it is sealed with, if it names its member, or "". */
        fun frameKey(frame: ByteArray): String =
            if (frame.size >= HEAD_LEN && frame[0] == MEMBER_MAGIC) hex(frame.copyOfRange(1, HEAD_LEN)) else ""

        private const val SIGN_NONCE_LEN = 8
        private const val SIGN_HEADER_LEN = 1 + SIGN_NONCE_LEN + TS_LEN + 32

        private const val HMAC = "HmacSHA256"
        private const val GCM = "AES/GCM/NoPadding"
        private const val SEAL_DOMAIN = "rezoagwe/wire/v3"
        private const val SIGN_DOMAIN = "rezoagwe/wire/v2"

        /** Makes each guess at a pre-shared key expensive; see the Go code. */
        private const val STRETCH_ROUNDS = 600_000

        /** How long what a peer last sent decides what it is sent. */
        private const val LINK_MEMORY_MILLIS = 30_000L
        private const val MAX_LINKS = 4096
        private const val NEVER = Long.MIN_VALUE

        private val stretched = HashMap<Pair<String, String>, ByteArray>()

        private fun hmac(key: ByteArray, vararg parts: ByteArray): ByteArray {
            // Java rejects an empty key. One zero byte is the same key: HMAC pads
            // a short one with zeros.
            val mac = Mac.getInstance(HMAC)
            mac.init(SecretKeySpec(if (key.isEmpty()) byteArrayOf(0) else key, HMAC))
            parts.forEach(mac::update)
            return mac.doFinal()
        }

        /**
         * Turns (psk, cluster) into the key frames are sealed with; matches Go's
         * proto.DeriveKey. With no pre-shared key it only keeps clusters apart:
         * the name is public.
         */
        fun deriveKey(psk: String, cluster: String): ByteArray {
            val name = cluster.ifEmpty { DEFAULT_CLUSTER }
            val salt = "$SEAL_DOMAIN\u0000$name".toByteArray()
            if (psk.isEmpty()) return hmac(ByteArray(0), salt)
            return stretchKey(psk, salt)
        }

        /** Turns a passphrase into a 32-byte key, expensively. */
        internal fun stretchKey(passphrase: String, salt: ByteArray): ByteArray = synchronized(stretched) {
            stretched.getOrPut(passphrase to hex(salt)) {
                // The digest rather than the key itself: only ASCII passwords
                // mean the same to every implementation of the factory.
                val password = hex(MessageDigest.getInstance("SHA-256").digest(passphrase.toByteArray()))
                SecretKeyFactory.getInstance("PBKDF2WithHmacSHA256")
                    .generateSecret(PBEKeySpec(password.toCharArray(), salt, STRETCH_ROUNDS, 256)).encoded
            }
        }

        /** The key of the frames that came before encryption. */
        private fun deriveSignKey(psk: String, cluster: String): ByteArray =
            hmac(psk.toByteArray(), "$SIGN_DOMAIN\u0000${cluster.ifEmpty { DEFAULT_CLUSTER }}".toByteArray())

        private fun keyId(key: ByteArray) = MessageDigest.getInstance("SHA-256").digest(key).copyOf(4)

        private fun hex(bytes: ByteArray) = bytes.joinToString("") { "%02x".format(it) }

        /**
         * A short, shareable identity for the key, and the key id its frames
         * carry. Two devices that cannot talk compare fingerprints to tell "the
         * key differs" from "the network drops packets". It is a hash of the
         * key, never a prefix of it.
         */
        fun keyFingerprint(psk: String, cluster: String): String = hex(keyId(deriveKey(psk, cluster)))

        /** The AES-256-GCM key XAES-256-GCM (c2sp.org/XAES-256-GCM) derives from the first half of a nonce. */
        internal fun xaesKey(key: ByteArray, nonce: ByteArray): SecretKeySpec {
            val aes = Cipher.getInstance("AES/ECB/NoPadding")
            aes.init(Cipher.ENCRYPT_MODE, SecretKeySpec(key, "AES"))
            val k1 = aes.doFinal(ByteArray(16))
            var carry = 0
            for (i in 15 downTo 0) {
                val b = k1[i].toInt() and 0xff
                k1[i] = ((b shl 1) or carry).toByte()
                carry = b shr 7
            }
            if (carry == 1) k1[15] = (k1[15].toInt() xor 0x87).toByte()
            val m = ByteArray(32)
            for (half in 0..1) {
                val at = half * 16
                m[at + 1] = (half + 1).toByte()
                m[at + 2] = 'X'.code.toByte()
                nonce.copyInto(m, at + 4, 0, 12)
                for (j in 0..15) m[at + j] = (m[at + j].toInt() xor k1[j].toInt()).toByte()
            }
            return SecretKeySpec(aes.doFinal(m), "AES")
        }

        /** A message without its binary values, which an old node cannot tell from text; null when nothing is left. */
        @PublishedApi
        internal fun withoutBinary(v: Any): Any? {
            fun text(list: List<KVUpdate>) = list.filterNot { isBinary(it.value) }
            return when (v) {
                is KVUpdate -> v.takeUnless { isBinary(it.value) }
                is KVBatch -> text(v.updates).let { if (it.size == v.updates.size) v else if (it.isEmpty()) null else KVBatch(it) }
                is StateResponse -> v.copy(kv = text(v.kv))
                else -> v
            }
        }
    }
}
