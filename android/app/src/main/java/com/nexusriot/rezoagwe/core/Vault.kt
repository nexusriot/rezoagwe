package com.nexusriot.rezoagwe.core

import com.nexusriot.rezoagwe.proto.Codec
import java.security.GeneralSecurityException
import java.security.MessageDigest
import java.security.SecureRandom
import javax.crypto.Cipher
import javax.crypto.spec.GCMParameterSpec

/** The data is encrypted and none of the keys opens it. */
class LockedException(message: String) : IllegalStateException(message)

/** Keeps stretched keys, so that a start does not have to wait for them. */
interface KeyCache {
    fun get(header: String): ByteArray?
    fun put(header: String, key: ByteArray)
}

/**
 * Encrypts what is kept on disk, in the format of Go's pkg/vault:
 *
 *     sealed = magic(8) salt(16) check(8) nonce(24) box
 *
 * It seals with [current], or not at all if that is empty, and opens with it and
 * [older]. The check, the first bytes of the key's hash, is what tells a wrong
 * key from a damaged file. Damage is set aside and lived without, while a file
 * whose key is merely missing must be left alone until somebody supplies it.
 *
 * [lost] says that data has to be encrypted and the key cannot be had: then
 * nothing is stored.
 */
class Vault(
    private val current: String = "",
    private val older: List<String> = emptyList(),
    val lost: Boolean = false,
    private val cache: KeyCache? = null,
) {
    private class Key(val header: ByteArray, val secret: ByteArray, val current: Boolean)
    class Opened(val plain: ByteArray, val current: Boolean)

    /** What to seal with, once a salt is settled: one for all files means deriving one key. */
    private var sealer: Key? = null

    val seals: Boolean get() = lost || current.isNotEmpty()

    private fun derive(passphrase: String, salt: ByteArray) = Codec.stretchKey(passphrase, DOMAIN + salt)

    @Synchronized private fun key(header: ByteArray): Key {
        val salt = header.copyOfRange(MAGIC.size, MAGIC.size + SALT_LEN)
        val check = header.copyOfRange(MAGIC.size + SALT_LEN, HEADER_LEN)
        val passphrases = (listOf(current) + older).filter { it.isNotEmpty() }
        if (passphrases.isEmpty()) throw LockedException("encrypted, and no key was given")
        sealer?.let { if (it.header.contentEquals(header)) return it }
        for (p in passphrases) {
            // A cached key belongs to the passphrase it is stored under, or it
            // would go on opening files after that passphrase was given up.
            val name = checkOf(p.toByteArray()).hex() + header.hex()
            val cached = cache?.get(name)?.takeIf { checkOf(it).contentEquals(check) }
            val secret = cached ?: derive(p, salt)
            if (!checkOf(secret).contentEquals(check)) continue
            if (cached == null) cache?.put(name, secret)
            val key = Key(header, secret, p == current)
            if (key.current && sealer == null) sealer = key
            return key
        }
        throw LockedException("encrypted with another key, or its first bytes are damaged")
    }

    @Synchronized private fun sealer(): Key = sealer ?: run {
        val salt = random(SALT_LEN)
        val secret = derive(current, salt)
        key(MAGIC + salt + checkOf(secret))
    }

    /** The sealed bytes, or [data] as it is when the vault does not encrypt. */
    fun seal(kind: String, data: ByteArray, nonce: ByteArray = random(NONCE_LEN)): ByteArray {
        if (!seals) return data
        if (lost) throw LockedException("the storage key could not be read")
        val k = sealer()
        return k.header + nonce + crypt(Cipher.ENCRYPT_MODE, k, kind, nonce, data)
    }

    /** What was sealed, and whether this is how it would be stored now. */
    fun open(kind: String, data: ByteArray): Opened {
        if (!isSealed(data)) return Opened(data, !seals)
        if (data.size < HEADER_LEN + NONCE_LEN + TAG_LEN) throw java.io.IOException(DAMAGED)
        val k = key(data.copyOf(HEADER_LEN))
        val nonce = data.copyOfRange(HEADER_LEN, HEADER_LEN + NONCE_LEN)
        val box = data.copyOfRange(HEADER_LEN + NONCE_LEN, data.size)
        return try {
            Opened(crypt(Cipher.DECRYPT_MODE, k, kind, nonce, box), k.current)
        } catch (_: GeneralSecurityException) {
            throw java.io.IOException(DAMAGED)
        }
    }

    /** Whether there is a key for [data]. */
    fun hasKeyFor(data: ByteArray): Boolean = try {
        if (isSealed(data) && data.size >= HEADER_LEN) key(data.copyOf(HEADER_LEN))
        true
    } catch (_: LockedException) {
        false
    }

    private fun crypt(mode: Int, k: Key, kind: String, nonce: ByteArray, data: ByteArray): ByteArray {
        val c = Cipher.getInstance("AES/GCM/NoPadding")
        c.init(mode, Codec.xaesKey(k.secret, nonce), GCMParameterSpec(TAG_LEN * 8, nonce, 12, 12))
        c.updateAAD(k.header)
        c.updateAAD(kind.toByteArray())
        return c.doFinal(data)
    }

    companion object {
        const val STATE = "state"
        const val JOURNAL = "journal"
        const val ROSTER = "roster"
        const val EXPORT = "export"
        const val MEMBERS = "members"
        const val CHAT = "chat"

        private val MAGIC = "RZGWENC1".toByteArray()
        private val DOMAIN = "rezoagwe/file/v1\u0000".toByteArray()
        private const val SALT_LEN = 16
        private const val CHECK_LEN = 8
        private const val NONCE_LEN = 24
        private const val TAG_LEN = 16
        private const val DAMAGED = "damaged: it does not decrypt"
        val HEADER_LEN = MAGIC.size + SALT_LEN + CHECK_LEN

        fun isSealed(data: ByteArray): Boolean =
            data.size >= MAGIC.size && MAGIC.indices.all { data[it] == MAGIC[it] }

        /** A key nobody has to remember, in letters somebody can still copy. */
        fun newKey(): String = random(32).hex()

        private fun random(n: Int) = ByteArray(n).also { SecureRandom().nextBytes(it) }
        private fun checkOf(secret: ByteArray) =
            MessageDigest.getInstance("SHA-256").digest(secret).copyOf(CHECK_LEN)

        /**
         * Reads a backup that may be encrypted, with the password somebody typed
         * or, for a snapshot, a storage key. Null when it needs another password.
         */
        fun openBackup(data: ByteArray, password: String, storageKey: String): String? = try {
            String(Vault(password, listOf(storageKey)).open(EXPORT, data).plain, Charsets.UTF_8)
        } catch (_: LockedException) {
            null
        }
    }
}
