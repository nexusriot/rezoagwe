package com.nexusriot.rezoagwe.proto

import java.nio.ByteBuffer
import java.security.MessageDigest
import java.util.Base64
import javax.crypto.Mac
import javax.crypto.spec.SecretKeySpec

/**
 * An invitation, which lets one device into a cluster; the twin of Go's
 * pkg/proto/invite.go. Its code says where an administrator's node is and holds a
 * secret only that node knows, and not the pre-shared key.
 */
class Invitation(val cluster: String, val admin: String, val addrs: List<String>, val secret: ByteArray, val expires: Long) {
    /** What the frames of this invitation are sealed with. */
    fun key(): ByteArray = Mac.getInstance("HmacSHA256").run {
        init(SecretKeySpec(secret, "HmacSHA256"))
        doFinal("$DOMAIN\u0000$cluster".toByteArray())
    }

    /** Writes it down. */
    fun code(): String {
        val adminBytes = Identity.parseMember(admin)?.chunked(2)?.map { it.toInt(16).toByte() }?.toByteArray()
        if (adminBytes == null || secret.size != SECRET_LEN || expires !in 0..0xffffffffL || addrs.size !in 1..MAX_ADDRS) throw incomplete()
        val texts = (listOf(cluster) + addrs).map { s ->
            val b = s.toByteArray()
            require(b.size in 1..MAX_TEXT && String(b) == s) { "a cluster name or an address in an invitation is text of at most $MAX_TEXT bytes" }
            byteArrayOf(b.size.toByte()) + b
        }
        var out = byteArrayOf(VERSION) + ByteBuffer.allocate(4).putInt(expires.toInt()).array() + secret + adminBytes +
            texts[0] + addrs.size.toByte()
        for (t in texts.drop(1)) out += t
        return PREFIX + Base64.getUrlEncoder().withoutPadding().encodeToString(out + checksum(out))
    }

    companion object {
        const val SECRET_LEN = 16

        /** What a code starts with, which also makes it a link a phone can open. */
        const val PREFIX = "rezoagwe:"
        private const val DOMAIN = "rezoagwe/invite/v1"
        private const val VERSION: Byte = 1
        private const val SUM_LEN = 4
        private const val ADMIN_LEN = 16
        private const val MAX_ADDRS = 4
        private const val MAX_TEXT = 255

        private fun checksum(b: ByteArray) = MessageDigest.getInstance("SHA-256").digest(b).copyOf(SUM_LEN)
        private fun incomplete() = IllegalArgumentException("not a complete invitation code")

        /** Reads a code as somebody may have copied it. Throws when it is none. */
        fun parse(code: String): Invitation {
            val text = code.filterNot { it.isWhitespace() }
            if (!text.startsWith(PREFIX, ignoreCase = true)) throw incomplete()
            val encoded = text.substring(PREFIX.length).removePrefix("//")
            val all = try {
                Base64.getUrlDecoder().decode(encoded)
            } catch (_: IllegalArgumentException) {
                throw incomplete()
            }
            if (all.size < 1 + 4 + SECRET_LEN + ADMIN_LEN + SUM_LEN) throw incomplete()
            val data = all.copyOf(all.size - SUM_LEN)
            if (!checksum(data).contentEquals(all.copyOfRange(data.size, all.size))) throw incomplete()
            require(data[0] == VERSION) { "this invitation is from a newer version" }
            var at = 5 + SECRET_LEN + ADMIN_LEN
            fun byte() = if (at < data.size) data[at++].toInt() and 255 else throw incomplete()
            fun next(): String {
                val n = byte()
                if (at + n > data.size) throw incomplete()
                return String(data, at, n).also { at += n }
            }
            val cluster = next()
            val v = Invitation(
                cluster = cluster,
                admin = data.copyOfRange(5 + SECRET_LEN, 5 + SECRET_LEN + ADMIN_LEN).joinToString("") { "%02x".format(it) },
                addrs = List(byte()) { next() },
                secret = data.copyOfRange(5, 5 + SECRET_LEN),
                expires = ByteBuffer.wrap(data, 1, 4).int.toLong() and 0xffffffffL,
            )
            if (at != data.size || v.code() != PREFIX + encoded) throw incomplete()
            return v
        }
    }
}
