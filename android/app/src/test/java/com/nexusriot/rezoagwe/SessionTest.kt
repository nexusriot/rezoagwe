package com.nexusriot.rezoagwe

import com.nexusriot.rezoagwe.proto.Codec
import com.nexusriot.rezoagwe.proto.DecodeError
import com.nexusriot.rezoagwe.proto.DecodeException
import com.nexusriot.rezoagwe.proto.Frame
import com.nexusriot.rezoagwe.proto.Hello
import com.nexusriot.rezoagwe.proto.Identity
import com.nexusriot.rezoagwe.proto.Kind
import com.nexusriot.rezoagwe.proto.Sessions
import com.nexusriot.rezoagwe.proto.TemporaryKey
import com.nexusriot.rezoagwe.proto.WireJson
import java.io.File
import java.math.BigInteger
import java.security.KeyFactory
import java.security.KeyPair
import java.security.interfaces.ECPublicKey
import java.security.spec.ECPrivateKeySpec
import java.util.Base64
import kotlinx.serialization.Serializable
import kotlinx.serialization.decodeFromString
import org.junit.Assert.assertEquals
import org.junit.Assert.assertFalse
import org.junit.Assert.assertThrows
import org.junit.Assert.assertTrue
import org.junit.Test

/** Temporary keys, which keep recorded packets closed when the pre-shared key gets known; the twin of Go's session_test.go. */
class SessionTest {
    @Serializable
    private data class Vector(
        val psk: String, val cluster: String, val sender: String, val receiver: String, val kind: Byte, val ts: Long,
        val nonce: String, val body: String, val frame: String, val signed: String, val member: String,
    )

    private fun hex(b: ByteArray) = b.joinToString("") { "%02x".format(it) }
    private fun bytes(s: String) = s.chunked(2).map { it.toInt(16).toByte() }.toByteArray()
    private fun reason(block: () -> Unit) = assertThrows(DecodeException::class.java) { block() }.reason

    private fun keyOf(secret: String): TemporaryKey {
        val params = (Identity.newPair().public as ECPublicKey).params
        val private = KeyFactory.getInstance("EC").generatePrivate(ECPrivateKeySpec(BigInteger(secret, 16), params))
        return TemporaryKey(KeyPair(Identity.publicKey(Identity.of(secret).public), private), Long.MAX_VALUE)
    }

    @Test
    fun `frames under temporary keys match the ones Go makes`() {
        val v = WireJson.decodeFromString<Vector>(
            listOf(File("../testdata/session.json"), File("../../testdata/session.json")).first { it.exists() }.readText(),
        )
        val now = { v.ts * 1000 }
        val from = Codec(v.psk, v.cluster, now = now)
        val to = Codec("other", v.cluster, listOf(v.psk), now = now)
        from.sessions = Sessions(now, keyOf(v.sender))
        to.sessions = Sessions(now, keyOf(v.receiver))
        val made = from.sealSession(to.sessions.own().public, bytes(v.nonce), byteArrayOf(0), from.header(v.kind), v.body.toByteArray())
        assertEquals(v.frame, hex(made))
        for ((frame, member) in listOf(v.frame to "", v.signed to v.member)) {
            val f = to.decode(bytes(frame))
            assertEquals(listOf(v.kind, v.body, member, true), listOf(f.kind, String(f.body), f.member, f.encrypted))
        }
    }

    private var clock = 1767225600_000L
    private fun codec(psk: String = "k", identity: Identity? = null) =
        Codec(psk, "c", now = { clock }, identity = identity, alwaysSign = identity != null)

    private fun meet(a: Codec, b: Codec) {
        a.learnSession("b", b.sessionKey())
        b.learnSession("a", a.sessionKey())
    }

    private fun Codec.frame(to: String, kind: Byte = Kind.KV) = message(kind, Hello(from = "x")).frames(to).single()

    @Test
    fun `recorded packets stay closed once the keys are gone, even to whoever has the pre-shared key`() {
        val (a, b) = codec() to codec()
        meet(a, b)
        val recorded = a.frame("b")
        assertEquals(Codec.SESSION_MAGIC, recorded[0])
        assertEquals(DecodeError.OLD_SESSION, reason { codec().decode(recorded) })

        // A key change loses nothing on the way.
        clock += Sessions.LIFE_MS - 1000
        meet(a, b)
        val old = b.sessionKey()
        clock += 2000
        assertFalse(old == b.sessionKey())
        assertEquals(Kind.KV, b.decode(a.frame("b")).kind)
        meet(a, b)
        assertEquals(Kind.KV, b.decode(a.frame("b")).kind)

        clock += Sessions.GRACE_MS
        assertEquals(DecodeError.OLD_SESSION, reason { b.decode(recorded) })
        assertTrue("a key is used for longer than it is opened", Sessions.MEMORY_MS + 30_000 <= Sessions.GRACE_MS)
    }

    @Test
    fun `what goes under temporary keys, and to whom`() {
        val (a, b) = codec() to codec()
        meet(a, b)
        for (kind in listOf(Kind.HELLO, Kind.GOODBYE, Kind.MEMBERS, Kind.STATE_REQUEST, Kind.BOOTSTRAP_REGISTER)) {
            assertEquals(Kind.name(kind), Codec.SEALED_MAGIC, a.frame("b", kind)[0])
        }
        for (kind in listOf(Kind.KV, Kind.CHAT, Kind.STATE_RESPONSE, Kind.TREE, Kind.CONFIRM, Kind.PEER_GOSSIP, Kind.DIRECT_MESSAGE)) {
            assertEquals(Kind.name(kind), Codec.SESSION_MAGIC, a.frame("b", kind)[0])
        }
        assertEquals(Codec.SEALED_MAGIC, a.frame("stranger")[0])
        a.heard("b", Frame(Kind.KV, ByteArray(0)))
        assertEquals(listOf(true), a.links().map { it.temporary })
        clock += Sessions.MEMORY_MS
        assertEquals("an old key was used", Codec.SEALED_MAGIC, a.frame("b")[0])
        meet(a, b)
        assertFalse(a.learnSession("b", b.sessionKey()))
        a.learnSession("b", "") // it went back to an older version
        assertEquals(Codec.SEALED_MAGIC, a.frame("b")[0])
        // A key that is no point of the curve is no reason to send nothing.
        a.learnSession("b", OFF_THE_CURVE)
        assertEquals(Codec.SEALED_MAGIC, a.frame("b")[0])
    }

    @Test
    fun `an answer uses the key of the request`() {
        val (a, b) = codec() to codec()
        meet(a, b)
        val f = b.decode(a.frame("b", Kind.FINGERPRINT))
        b.learnSession("a", "")
        val answer = b.message(Kind.FINGERPRINT_REPLY, Hello()).reply(f)
        assertEquals(Codec.SESSION_MAGIC, answer[0])
        assertEquals(Kind.FINGERPRINT_REPLY, a.decode(answer).kind)

        val stranger = codec()
        val req = b.decode(stranger.frame("b", Kind.STATE_REQUEST))
        b.answerTo(req, stranger.sessionKey())
        val state = b.message(Kind.STATE_RESPONSE, Hello()).reply(req)
        assertEquals(Codec.SESSION_MAGIC, state[0])
        assertEquals(Kind.STATE_RESPONSE, stranger.decode(state).kind)
        val plain = b.decode(stranger.frame("b", Kind.STATE_REQUEST))
        for (bad in listOf("", "nonsense", OFF_THE_CURVE)) b.answerTo(plain, bad)
        assertEquals(Codec.SEALED_MAGIC, b.message(Kind.STATE_RESPONSE, Hello()).reply(plain)[0])
    }

    @Test
    fun `frames under temporary keys that are not genuine are refused`() {
        val (a, b) = codec(identity = Identity.new()) to codec(identity = Identity.new())
        meet(a, b)
        val good = a.frame("b")
        for (i in good.indices) {
            val bad = good.copyOf().also { it[i] = (it[i].toInt() xor 1).toByte() }
            assertThrows("byte $i can be changed", DecodeException::class.java) { b.decode(bad) }
            assertThrows("$i bytes of it were opened", DecodeException::class.java) { b.decode(good.copyOf(i)) }
        }
        assertEquals("a key nobody proved to have was remembered", 0, b.sessions.own().opens.size)
        assertTrue(b.decode(good).member.isNotEmpty())
        assertEquals(DecodeError.REPLAY, reason { b.decode(good) })
        val outsider = codec("guess", Identity.new()) // the public keys are in the open
        outsider.learnSession("b", b.sessionKey())
        assertEquals(DecodeError.BAD_MAC, reason { b.decode(outsider.frame("b")) })
        // A frame that says it is signed has to be, and there are two forms.
        for (form in 1..2) {
            val pkt = a.sealSession(b.sessions.own().public, ByteArray(24), byteArrayOf(form.toByte()), a.header(Kind.KV), ByteArray(200))
            assertThrows("form $form", DecodeException::class.java) { b.decode(pkt) }
        }
    }

    private companion object {
        val OFF_THE_CURVE: String = Base64.getEncoder().encodeToString(ByteArray(64) { 1 })
    }
}
