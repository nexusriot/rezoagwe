package com.nexusriot.rezoagwe.proto

import java.nio.ByteBuffer
import java.nio.charset.CharacterCodingException
import java.util.Base64
import kotlinx.serialization.KSerializer
import kotlinx.serialization.SerialName
import kotlinx.serialization.Serializable
import kotlinx.serialization.SerializationException
import kotlinx.serialization.encoding.Decoder
import kotlinx.serialization.encoding.Encoder

/**
 * Values that are not text. A Kotlin String is UTF-16 and cannot hold any bytes,
 * so such a value is kept as its base64 behind an unpaired surrogate, which no
 * text can begin with. Everything that only stores, compares or copies a value
 * can then treat it as the string it is; what looks inside one goes through this
 * file. On the wire it is the base64 alone, beside "enc":"b64".
 */
private const val MARK = '\udc00'
private const val ENC_BASE64 = "b64"

fun isBinary(value: String): Boolean = value.isNotEmpty() && value[0] == MARK

/** The value for some bytes: text when they are valid UTF-8, so that a value has one form only. */
fun valueOf(bytes: ByteArray): String = try {
    Charsets.UTF_8.newDecoder().decode(ByteBuffer.wrap(bytes)).toString()
} catch (_: CharacterCodingException) {
    MARK + Base64.getEncoder().encodeToString(bytes)
}

/** Throws IllegalArgumentException when a value only looks like a binary one. */
fun valueBytes(value: String): ByteArray =
    if (isBinary(value)) Base64.getDecoder().decode(value.substring(1)) else value.toByteArray()

/** How many bytes a value is. */
fun valueSize(value: String): Int = when {
    !isBinary(value) -> value.toByteArray().size
    else -> (value.length - 1) / 4 * 3 - if (value.endsWith("==")) 2 else if (value.endsWith("=")) 1 else 0
}

/** What to show a person: the value, or the size of one that is not text. One that is encrypted has nothing to show. */
fun describeValue(value: String): String = when {
    privateKeyOf(value).isNotEmpty() -> "(private)"
    isBinary(value) -> "(binary, ${valueSize(value)} bytes)"
    else -> value
}

/** The value as it is written in JSON, and its encoding. */
internal fun encodeValue(value: String): Pair<String, String> =
    if (isBinary(value)) value.substring(1) to ENC_BASE64 else value to ""

/** Undoes [encodeValue]. An encoding it does not know is an error: as text it would be another value. */
internal fun decodeValue(text: String, enc: String): String {
    // Text from JSON may hold an unpaired surrogate, which is refused later on
    // and must not pass for the mark.
    if (enc.isEmpty()) return if (isBinary(text)) "\udc01" + text.substring(1) else text
    if (enc != ENC_BASE64) throw SerializationException("unknown value encoding \"$enc\"")
    val bytes = try {
        Base64.getDecoder().decode(text)
    } catch (_: IllegalArgumentException) {
        null
    }
    // Encoded again because the decoder takes several spellings of one value.
    if (bytes == null || Base64.getEncoder().encodeToString(bytes) != text) {
        throw SerializationException("value is not valid base64")
    }
    return valueOf(bytes)
}

/** A [KVUpdate] as it travels. */
@Serializable
@SerialName("KVUpdate")
internal data class KVUpdateJson(
    val action: String,
    val key: String,
    val value: String = "",
    val enc: String = "",
    val version: Version,
    @SerialName("expires_at") val expiresAt: Long = 0,
    @SerialName("deleted_at") val deletedAt: Long = 0,
    val type: String = "",
    @SerialName("base_counter") val baseCounter: Long = 0,
    @SerialName("base_node") val baseNode: String = "",
    val by: String = "",
    val sig: String = "",
    val was: String = "",
)

internal object KVUpdateSerializer : KSerializer<KVUpdate> {
    private val json = KVUpdateJson.serializer()
    override val descriptor = json.descriptor

    override fun serialize(encoder: Encoder, value: KVUpdate) = with(value) {
        val (text, enc) = encodeValue(this.value)
        json.serialize(encoder, KVUpdateJson(action, key, text, enc, version, expiresAt, deletedAt, type, baseCounter, baseNode, by, sig, was))
    }

    override fun deserialize(decoder: Decoder): KVUpdate = with(json.deserialize(decoder)) {
        KVUpdate(action, key, decodeValue(value, enc), version, expiresAt, deletedAt, type, baseCounter, baseNode, by, sig, was)
    }
}
