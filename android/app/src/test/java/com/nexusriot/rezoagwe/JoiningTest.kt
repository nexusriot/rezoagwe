package com.nexusriot.rezoagwe

import com.nexusriot.rezoagwe.core.BootstrapConfig
import com.nexusriot.rezoagwe.core.BootstrapServer
import com.nexusriot.rezoagwe.core.KeyBehind
import com.nexusriot.rezoagwe.core.KeyStatus
import com.nexusriot.rezoagwe.core.MemberList
import com.nexusriot.rezoagwe.core.MemberList.Companion.SELF
import com.nexusriot.rezoagwe.core.NodeConfig
import com.nexusriot.rezoagwe.core.NodeEngine
import com.nexusriot.rezoagwe.core.Settings
import com.nexusriot.rezoagwe.core.Vault
import com.nexusriot.rezoagwe.core.healthChecks
import com.nexusriot.rezoagwe.core.joinWith
import com.nexusriot.rezoagwe.proto.Codec
import com.nexusriot.rezoagwe.proto.DecodeException
import com.nexusriot.rezoagwe.proto.Hello
import com.nexusriot.rezoagwe.proto.Identity
import com.nexusriot.rezoagwe.proto.Invitation
import com.nexusriot.rezoagwe.proto.Join
import com.nexusriot.rezoagwe.proto.Joined
import com.nexusriot.rezoagwe.proto.KeyRecord
import com.nexusriot.rezoagwe.proto.Kind
import com.nexusriot.rezoagwe.proto.Qr
import com.nexusriot.rezoagwe.proto.Role
import com.nexusriot.rezoagwe.proto.WireJson
import java.io.File
import java.nio.file.Files
import java.security.MessageDigest
import java.util.concurrent.atomic.AtomicBoolean
import kotlin.concurrent.thread
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.SupervisorJob
import kotlinx.coroutines.cancel
import kotlinx.serialization.SerialName
import kotlinx.serialization.Serializable
import kotlinx.serialization.decodeFromString
import org.junit.After
import org.junit.Assert.assertEquals
import org.junit.Assert.assertFalse
import org.junit.Assert.assertNotEquals
import org.junit.Assert.assertNull
import org.junit.Assert.assertThrows
import org.junit.Assert.assertTrue
import org.junit.Assert.fail
import org.junit.Test

/** Coming in with an invitation, and changing the key for those who stay; the twin of the joining tests in Go and the desktop client. */
class JoiningTest {
    private val scope = CoroutineScope(SupervisorJob() + Dispatchers.IO)
    private val cleanup = ArrayList<() -> Unit>()
    private val dir = Files.createTempDirectory("rezoagwe-join").toFile()

    @After
    fun tearDown() {
        cleanup.asReversed().forEach { runCatching(it) }
        scope.cancel()
        dir.deleteRecursively()
    }

    @Serializable
    private data class Vectors(val codes: List<Code>, val broken: List<String>, val frame: Sent, val record: Signed, val qr: List<Drawn>)

    @Serializable
    private data class Code(
        val code: String, val cluster: String, val admin: String, val addrs: List<String>, val secret: String,
        val expires: Long, val key: String, @SerialName("key_id") val keyId: String,
    )

    @Serializable
    private data class Sent(val code: Int, val ts: Long, val frame: String, val member: String, val body: String)

    @Serializable
    private data class Signed(val cluster: String, val admin: String, val record: KeyRecord)

    @Serializable
    private data class Drawn(val text: String, val size: Int, val sha256: String)

    private fun hex(b: ByteArray) = b.joinToString("") { "%02x".format(it) }
    private fun bytes(s: String) = s.chunked(2).map { it.toInt(16).toByte() }.toByteArray()

    @Test
    fun `invitation codes, key records and QR codes are those of Go`() {
        val v = WireJson.decodeFromString<Vectors>(
            listOf(File("../testdata/joining.json"), File("../../testdata/joining.json")).first { it.exists() }.readText(),
        )
        for (c in v.codes) {
            assertEquals(c.code, Invitation(c.cluster, c.admin, c.addrs, bytes(c.secret), c.expires).code())
            val got = Invitation.parse("\n REZOAGWE://${c.code.substring(9, 40)}\n  ${c.code.substring(40)} ")
            assertEquals(listOf(c.cluster, c.admin, c.addrs, c.secret, c.expires), listOf(got.cluster, got.admin, got.addrs, hex(got.secret), got.expires))
            assertEquals(c.key, hex(got.key()))
        }
        for (b in v.broken) assertThrows(b, IllegalArgumentException::class.java) { Invitation.parse(b) }

        val c = v.codes[v.frame.code]
        val raw = bytes(v.frame.frame)
        val f = Codec("", c.cluster, now = { v.frame.ts * 1000 }, key = bytes(c.key)).decode(raw)
        assertEquals(listOf(Kind.JOIN, v.frame.member, v.frame.body), listOf(f.kind, f.member, String(f.body)))
        assertEquals(c.keyId, Codec.frameKey(raw))

        val r = v.record.record
        assertEquals(v.record.admin, Identity.keyAdmin(v.record.cluster, r))
        for (bad in listOf(r.copy(seq = 4), r.copy(key = "x"), r.copy(at = 1))) assertEquals("", Identity.keyAdmin(v.record.cluster, bad))
        assertEquals("", Identity.keyAdmin("another", r))

        for (q in v.qr) {
            val rows = Qr.rows(q.text)!!
            assertEquals(q.size, rows.size)
            assertEquals(q.sha256, hex(MessageDigest.getInstance("SHA-256").digest(rows.joinToString("\n").toByteArray())))
        }
        assertNull(Qr.rows("x".repeat(667)))
    }

    // ---- between nodes ---------------------------------------------------

    private val hour = 3_600_000L
    private fun node(name: String, port: Int = freePort(), psk: String = "", admins: List<String> = emptyList(), seeds: List<String> = emptyList()) =
        NodeEngine(
            NodeConfig(
                advertiseHost = "127.0.0.1", port = port, nick = name, psk = psk, cluster = "home", admins = admins, seeds = seeds,
                gossipIntervalMs = hour, heartbeatIntervalMs = hour, evictThresholdMs = hour, sweepIntervalMs = hour,
            ),
            File(dir, "$name.json"), scope,
        )

    private fun NodeEngine.up() = apply {
        start()
        cleanup += { stop() }
        awaitJoined()
    }

    private fun admin(seeds: List<String> = emptyList()) = node("admin", psk = "k", admins = listOf(SELF), seeds = seeds).up()

    private val NodeEngine.id get() = members.self.member
    private val NodeEngine.keyId get() = diagnostics().keyFingerprint

    private fun until(what: String, check: () -> Boolean) {
        val end = System.currentTimeMillis() + 10_000
        while (!check()) {
            if (System.currentTimeMillis() > end) fail("timed out waiting for $what")
            Thread.sleep(5)
        }
    }

    private fun refused(why: String, what: () -> Unit) {
        val e = assertThrows(Exception::class.java) { what() }
        assertTrue("${e.message} does not say $why", why in e.message.orEmpty())
    }

    @Test
    fun `an invitation is all a device needs, and it works once`() {
        val admin = admin()
        admin.set("a", "1")
        val made = admin.invite(Role.READER)
        assertEquals(Qr.rows(made.code), made.qr)
        val v = Invitation.parse(made.code)

        val port = freePort()
        var b = node("b", port)
        b.useInvitation(v)
        b.up()
        until("the store") { b.store["a"] == "1" }
        assertEquals(Role.READER, b.members.selfRole)
        assertEquals(admin.keyId, b.keyId)
        assertEquals(listOf(made.id to b.id), admin.members.listInvites().map { it.id to it.member })
        assertEquals("the screens are given what the code is made of", listOf(""), admin.members.listInvites().map { it.key })
        b.stop()

        // Started again it needs neither the code nor a key, and the code does no harm.
        b = node("b", port)
        b.useInvitation(Invitation(v.cluster, v.admin, v.addrs, v.secret, 1))
        b.up()
        assertEquals(Role.READER, b.members.selfRole)
        assertTrue("without a rendezvous it does not find the cluster again", b.peerList.value.any { it.addr == admin.addr })

        val other = node("other")
        refused("used already, by another device") { other.useInvitation(v) }
        assertNull(other.members.joined)
        val cancelled = admin.invite()
        admin.cancelInvite(cancelled.id)
        refused("gave no answer") { other.useInvitation(Invitation.parse(cancelled.code)) }
        refused("expired") { other.useInvitation(Invitation(v.cluster, v.admin, v.addrs, ByteArray(16), 1)) }
        refused("not an administrator") { b.invite() }
        refused("not an administrator") { b.changeKey() }
        refused("not an address") { admin.invite(addrs = listOf("0.0.0.0:1")) }

        // A removed device needs a new code, and that one counts although it had one before.
        admin.removeMember(b.id, changeKey = true)
        until("it to hear that") { b.members.selfRole == Role.REMOVED }
        b.stop()
        b = node("b", port)
        b.useInvitation(v)
        assertEquals(Role.REMOVED, b.members.selfRole)
        b.useInvitation(Invitation.parse(admin.invite().code))
        b.up()
        assertEquals(Role.WRITER, b.members.selfRole)
        assertEquals(admin.keyId, b.keyId)
    }

    @Test
    fun `an invitation runs out, and holds only for what it was made for`() {
        var now = 1_000_000_000L
        val l = MemberList(cluster = "c", admins = listOf(SELF), psk = "k", now = { now })
        val guest = "a".repeat(32)
        val (late, _) = l.invite(lifeSec = 10)
        val (forRendezvous, _) = l.invite(Role.RENDEZVOUS)
        refused("for a rendezvous") { l.redeem(forRendezvous.id, guest, Join()) }
        now += 10_000
        refused("expired") { l.redeem(late.id, guest, Join()) }
        assertEquals("", l.role(guest))
        val (first, _) = l.invite()
        l.decide(guest, Role.WRITER)
        now += 1000
        l.decide(guest, Role.REMOVED)
        refused("was removed") { l.redeem(first.id, guest, Join()) }
        assertThrows(IllegalArgumentException::class.java) { l.invite(Role.ADMIN) }
        assertThrows(IllegalArgumentException::class.java) { l.invite(lifeSec = 31 * 24 * 3600L) }
    }

    @Test
    fun `a greeting reaches whoever missed a change of the key`() {
        val c = Codec("k", "c")
        val behind = Codec("k", "c")
        c.setKeys("new", listOf("k"), listOf("accepted"))
        fun frames(kind: Byte) = c.message(kind, Hello()).frames("p:1")
        assertEquals(2, frames(Kind.HELLO).size)
        behind.decode(frames(Kind.HELLO)[1])
        assertEquals(1, frames(Kind.KV).size)
        c.heard("p:1", c.decode(behind.message(Kind.HELLO, Hello()).frames("c:1")[0]))
        for (kind in listOf(Kind.HELLO, Kind.KV)) behind.decode(frames(kind).single())
    }

    @Test
    fun `an invitation that cannot be stored lets nobody in`() {
        val file = File(dir, "x/node.json").apply { parentFile!!.mkdirs() }
        val l = MemberList(MemberList.fileFor(file), Vault(), "c", listOf(SELF), psk = "k")
        val (made, _) = l.invite()
        dir.resolve("x").deleteRecursively()
        dir.resolve("x").writeText("in the way")
        assertThrows(Exception::class.java) { l.redeem(made.id, "a".repeat(32), Join()) }
        assertEquals("", l.role("a".repeat(32)))
        assertEquals(0L, l.listInvites().single().used)
        val before = l.keys
        assertThrows(Exception::class.java) { l.changeKey() }
        assertEquals(before, l.keys)
    }

    @Test
    fun `whoever finds the code later cannot read a recorded answer`() {
        val admin = MemberList(cluster = "c", psk = "k", admins = listOf(SELF))
        val (_, secret) = admin.invite()
        val key = Invitation("c", "", emptyList(), secret, 0).key()
        val guest = Codec("", "c", key = key, identity = Identity.new(), alwaysSign = true)
        fun ask(session: String) = guest.message(Kind.JOIN, Join(session = session)).proven
        assertThrows(IllegalArgumentException::class.java) { admin.answerInvitation(ask(""), emptyList(), emptyList()) }
        val answer = admin.answerInvitation(ask(guest.sessionKey()), emptyList(), emptyList())!!.answer
        assertThrows(DecodeException::class.java) { Codec("", "c", key = key).decode(answer) }
        assertEquals("k", WireJson.decodeFromString<Joined>(String(guest.decode(answer).body)).first)
    }

    @Test
    fun `changing the key interrupts nothing, and a removed member does not get it`() {
        val admin = admin()
        val (b, c) = listOf("b", "c").map { name -> node(name).also { it.useInvitation(Invitation.parse(admin.invite().code)) }.up() }
        val all = listOf(admin, b, c)
        fun greet() = repeat(3) { all.forEach { it.helloAllPeers() }; Thread.sleep(50) }
        for (x in all) for (y in all) if (x !== y) x.addPeer(y.addr)
        greet()
        fun drops() = all.map { it.metrics.authFailures.get() to it.metrics.memberDrops.get() }
        val before = drops()
        val going = AtomicBoolean(true)
        var writes = 0
        val writer = thread {
            while (going.get()) {
                b.set("k", "${++writes}")
                Thread.sleep(5)
            }
        }
        val old = admin.keyId
        admin.changeKey()
        until("the key everywhere") { listOf(b, c).all { it.keyId == admin.keyId } }
        assertNotEquals(old, admin.keyId)
        greet()
        going.set(false)
        writer.join()
        until("the last write") { c.store["k"] == "$writes" }
        assertEquals(before, drops())
        until("both to have been heard with the new key") { admin.keyStatus().run { behind.isEmpty() && away.isEmpty() } }

        val known = c.keyId
        admin.removeMember(c.id, changeKey = true)
        until("b to have the next key") { b.keyId == admin.keyId }
        assertNotEquals(known, admin.keyId)
        c.addPeer(admin.addr)
        c.addPeer(b.addr)
        c.helloAllPeers()
        Thread.sleep(300)
        assertEquals("a removed member was given the new key", known, c.keyId)
        assertEquals(Role.REMOVED, c.members.selfRole)

        // Nor is the key it knows an introduction for somebody else.
        val thief = node("thief", psk = "k", admins = listOf(admin.id)).up()
        thief.addPeer(admin.addr)
        thief.helloAllPeers()
        Thread.sleep(300)
        assertTrue(admin.members.overview().waiting.isEmpty())
        // A key somebody else signed is none.
        assertFalse(b.members.mergeKeys(listOf(b.members.self.signKey("home", KeyRecord(99, "mine", 1)))))
    }

    @Test
    fun `a member that was away for several changes is given the key when it returns`() {
        val admin = admin()
        val port = freePort()
        var b = node("b", port)
        b.useInvitation(Invitation.parse(admin.invite().code))
        b.up()
        until("a peer") { admin.peerList.value.any { it.addr == b.addr } }
        b.stop()
        until("it to be gone") { admin.peerList.value.none { it.addr == b.addr } }
        repeat(4) { admin.changeKey() }
        assertEquals(listOf("b"), admin.keyStatus().away)
        admin.set("since", "v")
        b = node("b", port).up()
        until("the key") { b.keyId == admin.keyId }
        until("what it missed") { b.store["since"] == "v" }

        val want = admin.keyId
        admin.stop()
        assertEquals("after a restart it uses the first key", want, node("admin", psk = "k", admins = listOf(SELF)).keyId)
        val byHand = node("admin", psk = "by hand", admins = listOf(SELF)).members.keys
        assertEquals("by hand" to 0L, byHand.current to byHand.seq)
    }

    @Test
    fun `a rendezvous only for members`() {
        val port = freePort()
        val seeds = listOf("127.0.0.1:$port")
        val admin = admin(seeds)
        val server = BootstrapServer(
            BootstrapConfig(port = port, psk = "k", cluster = "home", admins = listOf(admin.id), membersOnly = true), File(dir, "roster.json"), scope,
        )
        cleanup += { server.stop() }
        server.start()
        admin.join()
        until("it to ask") { admin.members.overview().waiting.any { it.rendezvous } }
        val r = admin.setMember(server.status.value.member, Role.WRITER)
        assertEquals("it became a member that is sent data", Role.RENDEZVOUS, r.role)
        until("it to know") { server.status.value.role == Role.RENDEZVOUS }

        val stranger = node("stranger", psk = "k", admins = listOf(admin.id), seeds = seeds).up()
        assertEquals("waiting", stranger.diagnostics().rosterRefused)
        until("the request") { admin.members.overview().waiting.any { it.member == stranger.id } }
        assertEquals(listOf(admin.addr), server.roster.value.map { it.addr })
        val outsider = node("outsider", psk = "k", seeds = seeds).up()
        assertEquals("unsigned", outsider.diagnostics().rosterRefused)
        assertTrue(outsider.peerList.value.isEmpty())
        assertTrue(healthChecks(outsider.diagnostics(), System.currentTimeMillis()).any { "only serves members" in it.title })

        admin.changeKey()
        until("the word that it has the key") {
            admin.join()
            admin.keyStatus().behind.none { it.rendezvous }
        }
        stranger.join()
        assertEquals("waiting", stranger.diagnostics().rosterRefused)
        assertTrue(server.roster.value.none { it.addr == stranger.addr })

        // It can be removed as well, and does not get what comes after.
        val id = server.status.value.member
        admin.removeMember(id, changeKey = true)
        until("it to know") { server.status.value.role == Role.REMOVED }
        repeat(3) {
            admin.join()
            Thread.sleep(100)
        }
        assertTrue("a removed rendezvous was given the new key", admin.keyStatus().behind.any { it.rendezvous })

        val open = BootstrapServer(BootstrapConfig(port = freePort(), membersOnly = true), null, scope)
        refused("no administrator") { open.start() }
    }

    @Test
    fun `a replaced key introduces no rendezvous`() {
        val port = freePort()
        val admin = admin(listOf("127.0.0.1:$port"))
        admin.changeKey()
        val server = BootstrapServer(BootstrapConfig(port = port, psk = "k", cluster = "home", admins = listOf(admin.id), membersOnly = true), null, scope)
        cleanup += { server.stop() }
        server.start()
        admin.join()
        until("the two to be in touch") { admin.members.memberAt("127.0.0.1:$port") == server.status.value.member }
        Thread.sleep(50)
        assertTrue(admin.members.overview().waiting.isEmpty())
    }

    @Test
    fun `a rendezvous that checks nobody goes by the node's key`() {
        val port = freePort()
        val admin = admin(listOf("127.0.0.1:$port"))
        val server = BootstrapServer(BootstrapConfig(port = port, psk = "k", cluster = "home"), null, scope)
        cleanup += { server.stop() }
        server.start()
        admin.onKeys = server::adoptKeys
        admin.changeKey()
        val b = node("b").also { it.useInvitation(Invitation.parse(admin.invite().code)) }.up()
        assertEquals(listOf("127.0.0.1:$port"), b.config.seeds)
        until("both on the list") { server.roster.value.map { it.addr }.toSet() == setOf(admin.addr, b.addr) }
    }

    @Test
    fun `the code of an invitation stays out of the chat, which other members are given`() {
        val admin = admin()
        fun said(line: String): String {
            val n = admin.chat.value.size
            admin.submit(line)
            return admin.chat.value.drop(n).joinToString("\n") { it.text }
        }
        assertTrue("activity feed" in said("/Invite reader"))
        val code = admin.activity.value.firstNotNullOf { Regex("rezoagwe:\\S+").find(it)?.value }
        assertEquals(admin.id, Invitation.parse(code).admin)
        assertTrue(admin.chat.value.none { "rezoagwe:" in it.text })
        assertTrue("open until" in said("/invites"))
        assertTrue("nothing was changed" in said("/invite nobody"))
        assertTrue("nothing was changed" in said("/uninvite x"))
        assertTrue("never changed" in said("/key"))
        val changed = said("/changekey")
        assertTrue(changed, "change 1" in changed && "every member has it" in changed)
        assertTrue("usage" in said("/remove abcdef writer"))
    }

    @Test
    fun `the settings after joining are those of the cluster`() {
        val admin = admin(listOf(":9999"))
        val before = Settings(advertiseHost = "127.0.0.1", port = freePort(), nick = "phone", cluster = "before", psk = "mine", pskAccept = "older", admins = "x")
        val file = File(dir, "joined/node.json").apply { parentFile!!.mkdirs() }
        val bad = admin.invite()
        admin.cancelInvite(bad.id)
        refused("gave no answer") { joinWith(before, Invitation.parse(bad.code), file, scope, Vault()) }
        val s = joinWith(before, Invitation.parse(admin.invite().code), file, scope, Vault())
        assertEquals(before.copy(cluster = "home", psk = "k", pskAccept = "", admins = admin.id, seeds = "127.0.0.1:9999"), s)
        val e = NodeEngine(s.toNodeConfig(), file, scope).up()
        assertEquals(Role.WRITER, e.members.selfRole)
        until("a peer") { e.peerList.value.any { it.addr == admin.addr } }
        var kept = ""
        e.onKeys = { kept = it.current }
        admin.changeKey()
        until("the key for the settings") { kept == admin.members.keys.current }
    }

    @Test
    fun `the health checks explain a key change`() {
        val d = admin().diagnostics()
        val at = System.currentTimeMillis() / 1000
        fun titles(ago: Long, vararg behind: KeyBehind) =
            healthChecks(d.copy(key = KeyStatus("x", 1, at - ago, behind.toList(), listOf("carol"))), at * 1000).map { it.title }
        assertTrue(titles(0).any { "when they return" in it })
        assertTrue(titles(0, KeyBehind("a:1", old = true)).any { "cannot take" in it })
        assertTrue("it has only just been changed", titles(10, KeyBehind("a:1")).none { "do not have" in it })
        assertTrue(titles(100, KeyBehind("a:1")).any { "do not have" in it })
        assertTrue(titles(100, KeyBehind("a:1", rendezvous = true)).any { "rendezvous does not have" in it })
    }
}
