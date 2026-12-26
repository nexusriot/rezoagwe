package com.nexusriot.rezoagwe.core

import com.nexusriot.rezoagwe.proto.LARGE_FILE_BYTES
import com.nexusriot.rezoagwe.proto.MAX_REPLICABLE_VALUE_BYTES
import com.nexusriot.rezoagwe.proto.valueOf
import java.io.ByteArrayOutputStream
import java.io.InputStream

/** A file about to be stored. Every node keeps a copy of every value, so a large one has to be meant. */
class ValueFile(val name: String, val bytes: ByteArray) {
    val large: Boolean get() = bytes.size >= LARGE_FILE_BYTES
    fun value(): String = valueOf(bytes)

    companion object {
        /** Reads a file, but no more of it than a value can hold. The size a provider names is only a claim. */
        fun read(name: String, input: InputStream): ValueFile {
            val out = ByteArrayOutputStream()
            val chunk = ByteArray(64 * 1024)
            while (true) {
                val n = input.read(chunk)
                if (n < 0) return ValueFile(name, out.toByteArray())
                out.write(chunk, 0, n)
                require(out.size() <= MAX_REPLICABLE_VALUE_BYTES) { Refusal.UNSHIPPABLE.explain() }
            }
        }

        /** A file name to offer for a key, which may hold anything. */
        fun nameFor(key: String): String = key.substringAfterLast('/')
            .replace(Regex("[\\\\:*?\"<>|\\u0000-\\u001f]"), "_").trimStart('.').take(100).ifEmpty { "value" }
    }
}
