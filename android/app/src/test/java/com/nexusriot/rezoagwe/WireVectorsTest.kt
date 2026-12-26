package com.nexusriot.rezoagwe

import com.nexusriot.rezoagwe.core.KvEntry
import com.nexusriot.rezoagwe.core.KvStore
import com.nexusriot.rezoagwe.core.Refusal
import com.nexusriot.rezoagwe.proto.ChatBacklog
import com.nexusriot.rezoagwe.proto.ChatPull
import com.nexusriot.rezoagwe.proto.Codec
import com.nexusriot.rezoagwe.proto.Confirm
import com.nexusriot.rezoagwe.proto.Confirmed
import com.nexusriot.rezoagwe.proto.Hello
import com.nexusriot.rezoagwe.proto.Kind
import com.nexusriot.rezoagwe.proto.Members
import com.nexusriot.rezoagwe.proto.StateRequest
import com.nexusriot.rezoagwe.proto.StateResponse
import com.nexusriot.rezoagwe.proto.DecodeError
import com.nexusriot.rezoagwe.proto.DecodeException
import com.nexusriot.rezoagwe.proto.WireJson
import com.nexusriot.rezoagwe.proto.decodeValue
import com.nexusriot.rezoagwe.proto.encodeValue
import com.nexusriot.rezoagwe.proto.isBinary
import com.nexusriot.rezoagwe.proto.valueBytes
import com.nexusriot.rezoagwe.proto.valueOf
import com.nexusriot.rezoagwe.proto.valueSize
import java.io.File
import kotlinx.serialization.Serializable
import kotlinx.serialization.SerializationException
import kotlinx.serialization.decodeFromString
import kotlinx.serialization.json.JsonArray
import kotlinx.serialization.json.JsonObject
import kotlinx.serialization.json.decodeFromJsonElement
import kotlinx.serialization.json.encodeToJsonElement
import org.junit.Assert.assertEquals
import org.junit.Assert.assertFalse
import org.junit.Assert.assertThrows
import org.junit.Test

/**
 * testdata/wire.json is checked by all three implementations; the Go runner
 * (pkg/proto/vectors_test.go) is the one that writes it.
 */
class WireVectorsTest {
    @Serializable
    private data class Vectors(val keys: List<Key>, val frames: List<Sent>, val values: List<Value>, val refused: List<Value>, val messages: List<Message>)

    @Serializable
    private data class Message(val kind: Byte, val body: JsonObject)

    @Serializable
    private data class Key(val psk: String = "", val cluster: String = "", val key: String, val id: String)

    @Serializable
    private data class Sent(
        val psk: String = "", val cluster: String = "", val kind: Byte, val ts: Long,
        val nonce: String, val body: String, val sealed: String, val signed: String,
    )

    @Serializable
    private data class Value(val bytes: String = "", val value: String = "", val enc: String = "", val hash: String = "")

    private val vectors: Vectors = WireJson.decodeFromString(
        listOf(File("../testdata/wire.json"), File("../../testdata/wire.json")).first { it.exists() }.readText(),
    )

    private fun hex(b: ByteArray) = b.joinToString("") { "%02x".format(it) }
    private fun bytes(s: String) = s.chunked(2).map { it.toInt(16).toByte() }.toByteArray()

    private fun reason(block: () -> Unit) = assertThrows(DecodeException::class.java) { block() }.reason

    @Test
    fun `keys and fingerprints match`() {
        for (v in vectors.keys) {
            assertEquals(v.key, hex(Codec.deriveKey(v.psk, v.cluster)))
            assertEquals(v.id, Codec.keyFingerprint(v.psk, v.cluster))
        }
    }

    @Test
    fun `frames match byte for byte and open again`() {
        for (v in vectors.frames) {
            fun codec(allow: Boolean) = Codec(v.psk, v.cluster, allowUnencrypted = allow, now = { v.ts * 1000 })
            val c = codec(true)
            assertEquals(v.sealed, hex(c.seal(Codec.SEALED_MAGIC, bytes(v.nonce), c.header(v.kind), v.body.toByteArray())))
            assertEquals(v.signed, hex(c.sign(v.kind, bytes(v.nonce).copyOf(8), v.body.toByteArray())))
            val f = c.decode(bytes(v.sealed))
            assertEquals(listOf(v.kind, v.body, true), listOf(f.kind, String(f.body), f.encrypted))
            assertEquals(DecodeError.TWIN, reason { c.decode(bytes(v.signed)) })
            assertEquals(v.body, String(codec(true).decode(bytes(v.signed)).body))
            assertEquals(DecodeError.UNENCRYPTED, reason { codec(false).decode(bytes(v.signed)) })
        }
    }

    @Test
    fun `values match, and hash as their bytes`() {
        for (v in vectors.values) {
            val value = valueOf(bytes(v.bytes))
            assertEquals(v.value to v.enc, encodeValue(value))
            assertEquals(value, decodeValue(v.value, v.enc))
            assertEquals(v.bytes, hex(valueBytes(value)))
            assertEquals(v.bytes.length / 2, valueSize(value))
            assertEquals(if (v.bytes.isEmpty()) "" else v.hash, KvEntry(value).valueHash())
        }
        for (v in vectors.refused) {
            assertThrows("$v", SerializationException::class.java) { decodeValue(v.value, v.enc) }
        }
    }

    private inline fun <reified T> through(body: JsonObject) = WireJson.encodeToJsonElement(WireJson.decodeFromJsonElement<T>(body))

    @Test
    fun `messages are read and written the way the others do`() {
        for ((kind, body) in vectors.messages) {
            // This one leaves out an empty list, which reads as the same.
            assertEquals(JsonObject(body.filterValues { it != JsonArray(emptyList()) }), when (kind) {
                Kind.HELLO -> through<Hello>(body)
                Kind.CHAT_PULL -> through<ChatPull>(body)
                Kind.CHAT_BACKLOG -> through<ChatBacklog>(body)
                Kind.MEMBERS -> through<Members>(body)
                Kind.STATE_REQUEST -> through<StateRequest>(body)
                Kind.STATE_RESPONSE -> through<StateResponse>(body)
                Kind.CONFIRM -> through<Confirm>(body)
                Kind.CONFIRMED -> through<Confirmed>(body)
                else -> throw AssertionError("no message of kind $kind here")
            })
        }
    }

    @Test
    fun `a stray surrogate never becomes a binary value`() {
        assertEquals("text", decodeValue("dGV4dA==", "b64"))
        assertFalse(isBinary(decodeValue("\udc00/w==", "")))
        val kv = KvStore("n")
        for (v in listOf(decodeValue("\udc00/w==", ""), "\udc00not base64", "\udc00dGV4dA==")) {
            assertEquals(Refusal.NOT_REPRESENTABLE, kv.admit("k", v))
        }
    }
}
