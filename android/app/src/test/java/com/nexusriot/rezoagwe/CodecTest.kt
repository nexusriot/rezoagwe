package com.nexusriot.rezoagwe

import com.nexusriot.rezoagwe.proto.Codec
import com.nexusriot.rezoagwe.proto.DecodeError
import com.nexusriot.rezoagwe.proto.DecodeException
import com.nexusriot.rezoagwe.proto.Hello
import com.nexusriot.rezoagwe.proto.KVAction
import com.nexusriot.rezoagwe.proto.KVBatch
import com.nexusriot.rezoagwe.proto.KVUpdate
import com.nexusriot.rezoagwe.proto.Kind
import com.nexusriot.rezoagwe.proto.StateResponse
import com.nexusriot.rezoagwe.proto.Version
import com.nexusriot.rezoagwe.proto.WireJson
import com.nexusriot.rezoagwe.proto.valueOf
import org.junit.Assert.assertEquals
import org.junit.Assert.assertNotEquals
import org.junit.Assert.assertTrue
import org.junit.Assert.fail
import org.junit.Test
import kotlinx.serialization.encodeToString
import kotlinx.serialization.decodeFromString

class CodecTest {

    @Test
    fun roundTrip() {
        val codec = Codec("secret", "prod")
        val frame = codec.encode(Kind.HELLO, Hello(from = ":3137", nick = "phone"))

        val decoded = Codec("secret", "prod").decode(frame)
        assertEquals(Kind.HELLO, decoded.kind)
        val hello = WireJson.decodeFromString<Hello>(String(decoded.body))
        assertEquals("phone", hello.nick)
    }

    @Test
    fun wrongKeyIsRejected() {
        val frame = Codec("secret", "prod").encode(Kind.HELLO, Hello(from = ":1"))
        assertRejects(DecodeError.BAD_MAC) { Codec("other", "prod").decode(frame) }
    }

    @Test
    fun clustersAreSeparated() {
        val frame = Codec("", "alpha").encode(Kind.HELLO, Hello(from = ":1"))
        assertRejects(DecodeError.BAD_MAC) { Codec("", "beta").decode(frame) }
        Codec("", "alpha").decode(frame) // same cluster still works
    }

    @Test
    fun tamperingIsDetected() {
        val frame = Codec("secret", "prod").encode(Kind.HELLO, Hello(from = ":1"))
        frame[frame.size - 1] = (frame[frame.size - 1].toInt() xor 0xff).toByte()
        assertRejects(DecodeError.BAD_MAC) { Codec("secret", "prod").decode(frame) }
    }

    @Test
    fun replayIsRejected() {
        val sender = Codec("secret", "prod")
        val receiver = Codec("secret", "prod")
        val frame = sender.encode(Kind.HELLO, Hello(from = ":1"))

        receiver.decode(frame)
        assertRejects(DecodeError.REPLAY) { receiver.decode(frame) }
    }

    @Test
    fun staleTimestampIsRejected() {
        val past = System.currentTimeMillis() - 10 * 60 * 1000
        val sender = Codec("secret", "prod", now = { past })
        val frame = sender.encode(Kind.HELLO, Hello(from = ":1"))
        assertRejects(DecodeError.CLOCK_SKEW) { Codec("secret", "prod").decode(frame) }
    }

    @Test
    fun shortFrameIsRejected() {
        assertRejects(DecodeError.SHORT_FRAME) { Codec("", "").decode(byteArrayOf(1, 2, 3)) }
    }

    /**
     * The fingerprint is the one thing two devices that cannot talk are told to
     * compare, and the Go node, this app and the desktop client all print it.
     * It therefore has to be the same function everywhere. It was not: this port
     * printed the first four bytes of the framing key while Go printed a digest
     * of it, so a phone and a Go node holding the *same* key reported a
     * mismatch — the loudest possible false alarm from a check whose job is to
     * be believed. These vectors come from Go's `Codec.KeyFingerprint`.
     */
    @Test
    fun keyFingerprintMatchesGo() {
        assertEquals("4501509b", Codec.keyFingerprint("", "rezoagwe"))
        assertEquals("0439919f", Codec.keyFingerprint("s3cret", "prod"))
        assertEquals("ac4dfc2e", Codec.keyFingerprint("demo", "hwtest"))
    }

    /**
     * And it must not be a prefix of the key. The fingerprint goes on screen and
     * onto the clipboard with *Copy report*; four bytes of the live framing key
     * is the opposite of what its own documentation promises.
     */
    @Test
    fun keyFingerprintIsNotKeyMaterial() {
        val keyPrefix = Codec.deriveKey("demo", "hwtest").toHex().take(8)
        assertNotEquals(keyPrefix, Codec.keyFingerprint("demo", "hwtest"))
    }

    /** What this app encodes has to be what Go expects to read; how it is sealed is in WireVectorsTest. */
    @Test
    fun encodesFrameGoCanRead() {
        val update = KVUpdate(
            action = KVAction.SET,
            key = "colour",
            value = "blue",
            version = com.nexusriot.rezoagwe.proto.Version(7, "go-node"),
        )
        val body = WireJson.encodeToString(update)
        assertEquals(
            """{"action":"set","key":"colour","value":"blue","version":{"counter":7,"node":"go-node"}}""",
            body,
        )

        val frame = Codec("s3cret", "prod").encode(Kind.KV, update)
        assertEquals(Codec.SEALED_OVERHEAD + body.length, frame.size)
        assertTrue("the packet can be read on the network", "colour" !in String(frame, Charsets.ISO_8859_1))
    }

    private fun forms(c: Codec, addr: String) = c.message(Kind.HELLO, Hello()).frames(addr).map { it[0] == Codec.SEALED_MAGIC }

    @Test
    fun `a peer gets the form it was last heard in, and both when it was not heard`() {
        var now = 1_000_000_000L
        val c = Codec("k", "c", allowUnencrypted = true, now = { now })
        assertEquals(listOf(true, false), forms(c, "a:1"))
        c.heard("a:1", c.decode(Codec("k", "c", allowUnencrypted = true, now = { now }).message(Kind.HELLO, Hello()).signed!!))
        assertEquals(listOf(false), forms(c, "a:1"))
        c.understands("a:1")
        assertEquals(listOf(true), forms(c, "a:1"))
        now += 31_000
        assertEquals(listOf(true, false), forms(c, "a:1"))
        assertEquals(0, c.links().size)
        assertEquals(listOf(true), forms(Codec("k", "c"), "a:1"))
    }

    @Test
    fun `a message sent both ways is taken once, whichever arrives first`() {
        for (order in listOf(listOf(0, 1), listOf(1, 0))) {
            val frames = Codec("k", "c", allowUnencrypted = true).message(Kind.HELLO, Hello()).frames("x:1")
            val to = Codec("k", "c", allowUnencrypted = true)
            to.decode(frames[order[0]])
            assertRejects(DecodeError.TWIN) { to.decode(frames[order[1]]) }
            assertRejects(DecodeError.REPLAY) { to.decode(frames[order[0]]) }
        }
    }

    @Test
    fun `a refused unencrypted packet does not use up its encrypted twin`() {
        val (sealed, signed) = Codec("k", "c", allowUnencrypted = true).message(Kind.HELLO, Hello(from = "x:1")).frames("x:1")
        val strict = Codec("k", "c")
        assertRejects(DecodeError.UNENCRYPTED) { strict.decode(signed) }
        strict.decode(sealed)
    }

    @Test
    fun `an unencrypted packet leaves out binary values, and is not sent for one alone`() {
        val c = Codec("k", "c", allowUnencrypted = true)
        val bin = KVUpdate(KVAction.SET, "b", valueOf(byteArrayOf(-1)), Version(1, "n"))
        val text = bin.copy(key = "t", value = "x")
        assertEquals(1, c.message(Kind.KV, bin).frames("a:1").size)
        assertEquals(null, c.message(Kind.KV_BATCH, KVBatch(listOf(bin))).signed)
        val batch = c.message(Kind.KV_BATCH, KVBatch(listOf(bin, text)))
        assertEquals(listOf(text), WireJson.decodeFromString<KVBatch>(String(c.decode(batch.signed!!).body)).updates)
        val state = c.message(Kind.STATE_RESPONSE, StateResponse(kv = listOf(bin, text)))
        assertEquals(listOf(text), WireJson.decodeFromString<StateResponse>(String(c.decode(state.signed!!).body)).kv)
        assertEquals(listOf(bin, text), WireJson.decodeFromString<StateResponse>(String(Codec("k", "c").decode(state.sealed).body)).kv)
    }

    @Test
    fun `a further key is opened, never used to send`() {
        val next = Codec("new", "c", accept = listOf("old"))
        val old = Codec("old", "c")
        assertEquals(Codec.keyFingerprint("old", "c"), next.decode(old.encode(Kind.HELLO, Hello())).key)
        assertEquals(listOf(Codec.keyFingerprint("old", "c")), next.acceptedKeys())
        assertRejects(DecodeError.BAD_MAC) { old.decode(next.encode(Kind.HELLO, Hello())) }
    }

    /** Fields Go omits with `omitempty` must not be written, or the wire drifts apart. */
    @Test
    fun defaultsAreOmittedLikeGo() {
        val json = WireJson.encodeToString(Hello(from = ":3137"))
        assertEquals("""{"from":":3137"}""", json)
        assertTrue("nick must be omitted when empty", !json.contains("nick"))
    }

    private fun assertRejects(expected: DecodeError, block: () -> Unit) {
        try {
            block()
            fail("expected $expected")
        } catch (e: DecodeException) {
            assertEquals(expected, e.reason)
        }
    }

    /**
     * The kind table is protocol, and it is read from three places: this app,
     * the Go node and the desktop client. A number that drifts here is a packet
     * dispatched to the wrong handler on one implementation only.
     */
    @Test
    fun `the kind table matches the wire protocol`() {
        val expected = mapOf<Byte, String>(
            0.toByte() to "kv",
            1.toByte() to "chat",
            2.toByte() to "state_request",
            3.toByte() to "state_response",
            4.toByte() to "peer_gossip",
            5.toByte() to "hello",
            6.toByte() to "goodbye",
            7.toByte() to "digest",
            8.toByte() to "pull_request",
            9.toByte() to "kv_batch",
            10.toByte() to "direct_message",
            11.toByte() to "fingerprint",
            12.toByte() to "fingerprint_reply",
            20.toByte() to "bootstrap_register",
            21.toByte() to "bootstrap_discover",
            22.toByte() to "bootstrap_roster",
        )
        expected.forEach { (kind, name) -> assertEquals(name, Kind.name(kind)) }
        assertEquals("unknown", Kind.name(99.toByte()))
    }

    private fun ByteArray.toHex(): String = joinToString("") { "%02x".format(it) }
}
