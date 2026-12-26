package com.nexusriot.rezoagwe.core

import android.content.SharedPreferences
import android.security.keystore.KeyGenParameterSpec
import android.security.keystore.KeyProperties
import java.security.KeyStore
import java.util.Base64
import javax.crypto.Cipher
import javax.crypto.KeyGenerator
import javax.crypto.SecretKey
import javax.crypto.spec.GCMParameterSpec

/** Encrypts short texts with a key that never leaves the system. */
interface SecretBox {
    fun encrypt(text: String): String
    fun decrypt(sealed: String): String
}

/** A [SecretBox] on the Android Keystore. */
class KeystoreBox private constructor() : SecretBox {
    private fun key(): SecretKey {
        val store = KeyStore.getInstance(PROVIDER).apply { load(null) }
        (store.getKey(ALIAS, null) as? SecretKey)?.let { return it }
        val spec = KeyGenParameterSpec.Builder(ALIAS, KeyProperties.PURPOSE_ENCRYPT or KeyProperties.PURPOSE_DECRYPT)
            .setBlockModes(KeyProperties.BLOCK_MODE_GCM)
            .setEncryptionPaddings(KeyProperties.ENCRYPTION_PADDING_NONE)
            .setKeySize(256)
            .build()
        return KeyGenerator.getInstance(KeyProperties.KEY_ALGORITHM_AES, PROVIDER).apply { init(spec) }.generateKey()
    }

    override fun encrypt(text: String): String {
        val c = Cipher.getInstance("AES/GCM/NoPadding")
        c.init(Cipher.ENCRYPT_MODE, key()) // the Keystore insists on choosing the nonce
        return Base64.getEncoder().encodeToString(c.iv + c.doFinal(text.toByteArray()))
    }

    override fun decrypt(sealed: String): String {
        val data = Base64.getDecoder().decode(sealed)
        val c = Cipher.getInstance("AES/GCM/NoPadding")
        c.init(Cipher.DECRYPT_MODE, key(), GCMParameterSpec(128, data, 0, NONCE_LEN))
        return String(c.doFinal(data, NONCE_LEN, data.size - NONCE_LEN))
    }

    companion object {
        private const val PROVIDER = "AndroidKeyStore"
        private const val ALIAS = "rezoagwe"
        private const val NONCE_LEN = 12

        /** Null on a device whose Keystore does not work, which some do not. */
        fun open(): SecretBox? = try {
            KeystoreBox().takeIf { it.decrypt(it.encrypt("probe")) == "probe" }
        } catch (_: Exception) {
            null
        }
    }
}

/** Where [SecretSettings] keeps its texts. */
interface TextStore {
    fun get(name: String): String?

    /** Stores all of them, null removing one, and says whether they are on disk. */
    fun put(values: Map<String, String?>): Boolean
}

class PreferencesStore(private val prefs: SharedPreferences) : TextStore {
    override fun get(name: String): String? = prefs.getString(name, null)
    override fun put(values: Map<String, String?>): Boolean =
        prefs.edit().apply { values.forEach { (k, v) -> putString(k, v) } }.commit()
}

/**
 * The settings that are keys. They are stored as [box] encrypted them, or as they
 * are when there is none.
 *
 * One that cannot be decrypted stays where it is and is named in [unreadable]:
 * without the pre-shared key a node must not start, since it would talk to
 * whoever has none, and without the storage key it would start empty.
 */
class SecretSettings(private val store: TextStore, private val box: SecretBox?) : KeyCache {
    val available: Boolean get() = box != null
    private val values = HashMap<String, String>()
    private val failed = HashSet<String>()
    val unreadable: Set<String> get() = synchronized(this) { failed.toSet() }

    init {
        for (name in listOf(PSK, PSK_ACCEPT, STORAGE_KEY)) read(name)
        // From before keys were kept there.
        if (box != null && listOf(PSK, PSK_ACCEPT).any { !store.get(it).isNullOrEmpty() }) {
            try { setKeys(psk, pskAccept) } catch (_: java.security.GeneralSecurityException) { /* stays as it is */ }
        }
    }

    private fun read(name: String) {
        val sealed = store.get(SEALED + name)
        if (sealed == null) {
            values[name] = if (name == STORAGE_KEY) "" else store.get(name).orEmpty()
            return
        }
        try {
            values[name] = box!!.decrypt(sealed)
            failed -= name
        } catch (_: Exception) {
            values[name] = ""
            failed += name
        }
    }

    val psk: String get() = synchronized(this) { values.getValue(PSK) }
    val pskAccept: String get() = synchronized(this) { values.getValue(PSK_ACCEPT) }
    /** What stored data is, or was, encrypted with. */
    val storageKey: String get() = synchronized(this) { values.getValue(STORAGE_KEY) }

    /** Tries again what could not be decrypted. True if anything can be now. */
    @Synchronized fun retry(): Boolean {
        val before = failed.size
        failed.toList().forEach(::read)
        return failed.size < before
    }

    /** An empty value does not replace one that could not be read: that is what is shown for it. */
    @Synchronized fun setKeys(psk: String, pskAccept: String) {
        val changes = HashMap<String, String?>()
        for ((name, text) in listOf(PSK to psk, PSK_ACCEPT to pskAccept)) {
            if (text.isEmpty() && name in failed) continue
            values[name] = text
            failed -= name
            changes[name] = text.takeIf { box == null && it.isNotEmpty() }
            changes[SEALED + name] = text.takeIf { it.isNotEmpty() }?.let { box?.encrypt(it) }
        }
        store.put(changes)
    }

    /** Throws if the key could not be stored: data encrypted with it would be lost. */
    @Synchronized fun setStorageKey(key: String) {
        val b = checkNotNull(box) { "This device has no working Keystore to keep the key in" }
        check(store.put(mapOf(SEALED + STORAGE_KEY to b.encrypt(key)))) { "The storage key could not be saved" }
        values[STORAGE_KEY] = key
        failed -= STORAGE_KEY
    }

    /** Keeps a key that cannot be read under another name, in case it can be later. */
    @Synchronized fun retireStorageKey(stamp: Long) {
        store.get(SEALED + STORAGE_KEY)?.let { store.put(mapOf("$SEALED$STORAGE_KEY.$stamp" to it, SEALED + STORAGE_KEY to null)) }
        values[STORAGE_KEY] = ""
        failed -= STORAGE_KEY
    }

    override fun get(header: String): ByteArray? = try {
        box?.let { b -> store.get(FILE_KEY + header)?.let { Base64.getDecoder().decode(b.decrypt(it)) } }
    } catch (_: Exception) {
        null
    }

    override fun put(header: String, key: ByteArray) {
        try {
            box?.let { store.put(mapOf(FILE_KEY + header to it.encrypt(Base64.getEncoder().encodeToString(key)))) }
        } catch (_: Exception) {
            // Only the next start is slower.
        }
    }

    companion object {
        const val PSK = "psk"
        const val PSK_ACCEPT = "pskAccept"
        const val STORAGE_KEY = "storageKey"
        private const val SEALED = "sealed."
        private const val FILE_KEY = "fileKey."
    }
}

/** What protects the stored data and the keys, for the settings screen. */
data class StorageStatus(
    val available: Boolean = false,
    val encrypted: Boolean = false,
    val hasKey: Boolean = false,
    val locked: String = "",
    val unreadablePsk: Boolean = false,
) {
    fun describe(): List<String> {
        val out = mutableListOf<String>()
        if (locked.isNotEmpty()) out += "Locked: $locked. Nothing was changed. Stop both services to unlock it."
        if (unreadablePsk) out += "The pre-shared key could not be read from this device's Keystore. Type it again."
        if (!available) {
            return out + ("This device has no working Keystore, so the pre-shared key is kept readable in the app's private " +
                "settings and stored data cannot be encrypted.")
        }
        out += "The pre-shared key is kept encrypted by this device's Keystore."
        out += if (encrypted) {
            "Keys, values, chat and the rendezvous roster are stored encrypted, with a key kept by this device's Keystore. " +
                "Copy the recovery key: without either, the files cannot be opened, and only other nodes can refill this one."
        } else {
            "Stored data is protected only by Android keeping apps apart."
        }
        return out
    }
}
