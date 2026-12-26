package com.nexusriot.rezoagwe.proto

import java.security.KeyPair
import java.security.MessageDigest
import java.security.interfaces.ECPublicKey
import javax.crypto.KeyAgreement
import javax.crypto.Mac
import javax.crypto.spec.SecretKeySpec

private const val SESSION_DOMAIN = "rezoagwe/session/v1"

/** A key pair whose secret half never leaves memory. */
internal class TemporaryKey(private val pair: KeyPair, val until: Long) {
    val public: ByteArray = Identity.publicOf(pair.public as ECPublicKey)
    val id: ByteArray = idOf(public)

    /** Derived keys by the peer's public key: for what is sent, and for what is opened. */
    val sends = HashMap<String, ByteArray>()
    val opens = HashMap<String, ByteArray>()

    /** The key for frames from [sender] to [receiver], one of which is this; null if [other] is no point of the curve. */
    fun derive(psk: ByteArray, other: ByteArray, sender: ByteArray, receiver: ByteArray): ByteArray? {
        val key = Identity.publicKey(other) ?: return null
        val shared = KeyAgreement.getInstance("ECDH").run {
            init(pair.private)
            doPhase(key, true)
            generateSecret()
        }
        return Mac.getInstance("HmacSHA256").run {
            init(SecretKeySpec(psk, "HmacSHA256"))
            update("$SESSION_DOMAIN\u0000".toByteArray())
            update(shared)
            update(sender)
            doFinal(receiver)
        }
    }

    companion object {
        const val ID_LEN = 4
        fun idOf(public: ByteArray): ByteArray = MessageDigest.getInstance("SHA-256").digest(public).copyOf(ID_LEN)
    }
}

/**
 * The temporary keys of this node and its peers, the twin of Go's
 * pkg/proto/session.go, which says what they protect and how a frame under them
 * looks. This holds the keys; [Codec] makes and opens the frames.
 */
internal class Sessions(private val now: () -> Long, private var current: TemporaryKey? = null) {
    private class Peer(val public: ByteArray, val at: Long)

    private var last: TemporaryKey? = null
    private val peers = HashMap<String, Peer>()

    /** This node's key. A pair whose time is up is replaced, and the one before it forgotten. */
    @Synchronized fun own(): TemporaryKey {
        val now = now()
        if (now >= (current?.until ?: Long.MIN_VALUE)) {
            last = current
            current = TemporaryKey(Identity.newPair(), now + LIFE_MS)
        }
        last?.let { if (now > it.until + GRACE_MS) last = null }
        return current!!
    }

    /** Records the key a peer gave; true if it is another than before. An empty one means its version has none. */
    @Synchronized fun learn(addr: String, key: String): Boolean {
        val public = Identity.base64(key)
        if (public.size != Identity.PUBLIC_KEY_LEN) {
            peers.remove(addr)
            return false
        }
        val old = peers[addr]
        if (old == null && peers.size >= MAX_PEERS) peers.clear() // each says its own again within seconds
        peers[addr] = Peer(public, now())
        return old == null || !old.public.contentEquals(public)
    }

    /** The key a peer lately gave, or null. */
    @Synchronized fun of(addr: String): ByteArray? = peers[addr]?.takeIf { now() - it.at < MEMORY_MS }?.public

    /** This node's key and the one to seal a frame for [receiver] with, or null when what it gave is no key. */
    @Synchronized fun sending(psk: ByteArray, pskName: String, receiver: ByteArray): Pair<TemporaryKey, ByteArray>? {
        val own = own()
        val name = receiver.name() + pskName
        val key = own.sends[name] ?: own.derive(psk, receiver, own.public, receiver)?.also { own.sends.keep(name, it) }
        return key?.let { own to it }
    }

    /** Whichever of this node's keys has an id, or null. */
    @Synchronized fun byId(id: ByteArray): TemporaryKey? {
        own()
        return listOfNotNull(current, last).find { it.id.contentEquals(id) }
    }

    @Synchronized fun opening(own: TemporaryKey, psk: ByteArray, pskName: String, sender: ByteArray): ByteArray? =
        own.opens[sender.name() + pskName] ?: own.derive(psk, sender, sender, own.public)

    /** Remembers a key by its sender, which is only right once it opened something: anybody can send a key. */
    @Synchronized fun opened(own: TemporaryKey, pskName: String, sender: ByteArray, key: ByteArray) =
        own.opens.keep(sender.name() + pskName, key)

    private fun ByteArray.name() = String(this, Charsets.ISO_8859_1)

    private fun HashMap<String, ByteArray>.keep(name: String, key: ByteArray) {
        if (size >= MAX_PAIR_KEYS && name !in this) clear()
        this[name] = key
    }

    companion object {
        const val LIFE_MS = 3_600_000L
        const val GRACE_MS = 120_000L

        /** How long a peer's key is used after it last said it. It has to be less than the grace. */
        const val MEMORY_MS = 90_000L
        private const val MAX_PAIR_KEYS = 8192
        private const val MAX_PEERS = 4096
    }
}
