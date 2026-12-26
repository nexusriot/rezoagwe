package com.nexusriot.rezoagwe

import com.nexusriot.rezoagwe.core.MemberList
import com.nexusriot.rezoagwe.core.MemberList.Companion.SELF
import com.nexusriot.rezoagwe.core.MemberOverview
import com.nexusriot.rezoagwe.core.LockedException
import com.nexusriot.rezoagwe.core.NodeConfig
import com.nexusriot.rezoagwe.core.NodeEngine
import com.nexusriot.rezoagwe.core.Profiles
import com.nexusriot.rezoagwe.core.Refusal
import com.nexusriot.rezoagwe.core.Settings
import com.nexusriot.rezoagwe.core.Severity
import com.nexusriot.rezoagwe.core.Vault
import com.nexusriot.rezoagwe.core.Waiting
import com.nexusriot.rezoagwe.core.asReport
import com.nexusriot.rezoagwe.core.healthChecks
import com.nexusriot.rezoagwe.core.NodeDiagnostics
import com.nexusriot.rezoagwe.proto.ChatMessage
import com.nexusriot.rezoagwe.proto.Codec
import com.nexusriot.rezoagwe.proto.DecodeError
import com.nexusriot.rezoagwe.proto.DecodeException
import com.nexusriot.rezoagwe.proto.Goodbye
import com.nexusriot.rezoagwe.proto.Hello
import com.nexusriot.rezoagwe.proto.Identity
import com.nexusriot.rezoagwe.proto.KVBatch
import com.nexusriot.rezoagwe.proto.KVUpdate
import com.nexusriot.rezoagwe.proto.Kind
import com.nexusriot.rezoagwe.proto.MemberRecord
import com.nexusriot.rezoagwe.proto.Members
import com.nexusriot.rezoagwe.proto.Role
import com.nexusriot.rezoagwe.proto.StateResponse
import com.nexusriot.rezoagwe.proto.Version
import com.nexusriot.rezoagwe.proto.WireJson
import java.io.File
import java.math.BigInteger
import java.nio.file.Files
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.SupervisorJob
import kotlinx.coroutines.cancel
import kotlinx.serialization.Serializable
import kotlinx.serialization.decodeFromString
import kotlinx.serialization.encodeToString
import org.junit.After
import org.junit.Assert.assertArrayEquals
import org.junit.Assert.assertEquals
import org.junit.Assert.assertFalse
import org.junit.Assert.assertNotEquals
import org.junit.Assert.assertNull
import org.junit.Assert.assertThrows
import org.junit.Assert.assertTrue
import org.junit.Assert.fail
import org.junit.Test

/** Who is who, and what they may do; the twin of the member tests in Go and the desktop client. */
class MembersTest {
    private val scope = CoroutineScope(SupervisorJob() + Dispatchers.IO)
    private val cleanup = ArrayList<() -> Unit>()
    private val alice = "a".repeat(32)
    private val bob = "b".repeat(32)

    @After
    fun tearDown() {
        cleanup.asReversed().forEach { runCatching(it) }
        scope.cancel()
    }

    @Serializable
    private data class Vectors(
        val secret: String, val public: String, val member: String, val psk: String, val cluster: String,
        val frame: Sent, val chat: ChatMessage, val record: MemberRecord,
    )

    @Serializable
    private data class Sent(val kind: Byte, val ts: Long, val body: String, val frame: String, val forged: String)

    private fun hex(b: ByteArray) = b.joinToString("") { "%02x".format(it) }
    private fun bytes(s: String) = s.chunked(2).map { it.toInt(16).toByte() }.toByteArray()

    @Test
    fun `keys, signatures and records read the way Go writes them`() {
        val v: Vectors = WireJson.decodeFromString(
            listOf(File("../testdata/members.json"), File("../../testdata/members.json")).first { it.exists() }.readText(),
        )
        val id = Identity.of(v.secret)
        assertEquals(listOf(v.public, v.member, v.secret), listOf(hex(id.public), id.member, id.secret))
        val codec = Codec(v.psk, v.cluster, now = { v.frame.ts * 1000 })
        val f = codec.decode(bytes(v.frame.frame))
        assertEquals(listOf(v.member, v.frame.kind, v.frame.body), listOf(f.member, f.kind, String(f.body)))
        val forged = assertThrows(DecodeException::class.java) { codec.decode(bytes(v.frame.forged)) }
        assertEquals(DecodeError.BAD_MAC, forged.reason)
        assertEquals(v.member, Identity.chatAuthor(v.chat))
        assertEquals("", Identity.chatAuthor(v.chat.copy(text = "other")))
        assertEquals(v.member, Identity.recordAdmin(v.cluster, v.record))
        assertEquals("", Identity.recordAdmin("other", v.record))
    }

    @Test
    fun `a stored key gives the same identity, and signatures fit 64 bytes`() {
        repeat(5) {
            val id = Identity.new()
            assertArrayEquals(id.public, Identity.of(id.secret).public)
            val sig = Identity.of(id.secret).sign("d", "a", 1)
            assertEquals(64, sig.size)
            assertTrue(Identity.verify(id.public, sig, "d", "a", 1))
            assertFalse(Identity.verify(id.public, sig, "d", "a1", ""))
            assertFalse(Identity.verify(id.public.clone().also { b -> b[63] = (b[63] + 1).toByte() }, sig, "d", "a", 1))
        }
        // Numbers with leading zeros, and ones that need a sign byte.
        for (raw in listOf(ByteArray(64) { if (it % 32 == 31) 1 else 0 }, ByteArray(64) { -1 })) {
            assertArrayEquals(raw, Identity.fromDer(Identity.toDer(raw)))
        }
        for (bad in listOf("", "zz", "0".repeat(64), "f".repeat(64), "-" + "1".repeat(63))) {
            assertThrows(IllegalArgumentException::class.java) { Identity.of(bad) }
        }
        assertEquals(BigInteger.ONE, BigInteger(Identity.of("0".repeat(63) + "1").secret, 16))
        assertEquals(alice, Identity.parseMember("AAAA-aaaa aaaaaaaa-aaaaaaaaaaaaaaaa"))
        for (bad in listOf("", "self", "a".repeat(31), "g".repeat(32))) assertNull(Identity.parseMember(bad))
    }

    @Test
    fun `peers get signed frames once they read them, and a rendezvous where administrators are set`() {
        val id = Identity.new()
        fun first(c: Codec, kind: Byte = Kind.HELLO) = c.message(kind, Hello()).frames("p:1")[0][0]
        val open = Codec("k", "", identity = id)
        assertEquals(Codec.SEALED_MAGIC, first(open))
        open.understandsSigned("p:1")
        assertEquals(Codec.MEMBER_MAGIC, first(open))
        val strict = Codec("k", "", identity = id, alwaysSign = true)
        assertEquals(Codec.MEMBER_MAGIC, first(strict))
        assertEquals(Codec.SEALED_MAGIC, first(open, Kind.BOOTSTRAP_REGISTER))
        assertEquals("it could not tell who asks", Codec.MEMBER_MAGIC, first(strict, Kind.BOOTSTRAP_REGISTER))
        val m = open.message(Kind.HELLO, Hello())
        assertNotEquals("one nonce for two plaintexts", hex(m.sealed).substring(10, 58), hex(m.proven).substring(10, 58))
        open.learnSession("p:1", Codec("k", "").sessionKey())
        assertEquals("the largest frame", m.size, open.message(Kind.KV, Hello()).frames("p:1").single().size)
        assertEquals(id.member, Codec("k", "").decode(m.proven).member)
    }

    private fun list(admins: List<String> = emptyList(), file: File? = null, vault: Vault = Vault(), now: () -> Long = System::currentTimeMillis) =
        MemberList(file, vault, "c", admins, "mine", "nick", now)

    @Test
    fun `decisions converge in any order, and an old one does not come back`() {
        val a = list(listOf(SELF))
        val b = list(listOf(SELF))
        val admins = listOf(a.self.member, b.self.member)
        val ra = a.decide(alice, Role.WRITER)
        val rb = b.decide(alice, Role.REMOVED)
        val x = list(admins)
        val y = list(admins)
        x.merge(listOf(ra)); x.merge(listOf(rb))
        y.merge(listOf(rb)); y.merge(listOf(ra))
        assertEquals(x.role(alice), y.role(alice))
        assertEquals(x.hash, y.hash)
        val later = a.decide(alice, Role.READER)
        x.merge(listOf(later))
        assertFalse(x.merge(listOf(ra, rb, later)))
        assertEquals(Role.READER, x.role(alice))

        // Only administrators are believed, and only for this cluster.
        val wanted = later.copy(role = Role.WRITER, seq = 9)
        x.merge(listOf(Identity.new().signMember("c", wanted), wanted, a.self.signMember("other", wanted)))
        assertEquals(Role.READER, x.role(alice))
        x.merge(listOf(a.self.signMember("c", MemberRecord(member = bob, role = Role.ADMIN, seq = 1, at = 1))))
        assertEquals("a record made somebody an administrator", "", x.role(bob))
        assertThrows(IllegalStateException::class.java) { x.decide(alice, Role.WRITER) }
        assertThrows(IllegalArgumentException::class.java) { a.decide(a.self.member, Role.REMOVED) }
        assertThrows(IllegalArgumentException::class.java) { a.decide(alice, "owner") }
    }

    @Test
    fun `the file keeps the key and the list, encrypted if anything is`() {
        val dir = Files.createTempDirectory("rzg-members").toFile()
        cleanup += { dir.deleteRecursively() }
        val file = MemberList.fileFor(File(dir, "node.json"))
        val l = list(listOf(SELF), file)
        l.decide(alice, Role.WRITER)
        fun again(vault: Vault = Vault()) {
            val r = list(listOf(SELF), file, vault)
            assertEquals(listOf(l.self.member, Role.WRITER, ""), listOf(r.self.member, r.role(alice), r.loadError))
        }
        again()
        again(Vault("k"))
        assertTrue(Vault.isSealed(file.readBytes()))
        assertThrows(LockedException::class.java) { list(file = file) }
        assertFalse(Profiles.opens(dir, Vault(older = listOf("wrong"))))
        assertTrue(Profiles.opens(dir, Vault(older = listOf("k"))))

        // An engine without the key leaves the file alone and does not start.
        val locked = NodeEngine(NodeConfig(cluster = "c"), File(dir, "node.json"), scope)
        assertTrue(locked.locked.isNotEmpty())
        assertThrows(LockedException::class.java) { locked.start() }
        again(Vault("k"))

        File(dir, "node.json").delete()
        assertEquals(1, Profiles.setAsideLocked(dir, 1).size)
        file.writeText("{")
        val fresh = list(file = file)
        assertTrue(fresh.loadError.isNotEmpty())
        assertNotEquals(l.self.member, fresh.self.member)
        assertEquals(1, Profiles.plainLeftovers(File(dir, "node.json")).size)
    }

    @Test
    fun `a failed save is made up for`() {
        val dir = Files.createTempDirectory("rzg-members").toFile()
        cleanup += { dir.deleteRecursively() }
        val blocker = File(dir, "dir").apply { writeText("") } // where the directory should be
        val file = File(blocker, "n.members")
        val l = list(listOf(SELF), file)
        assertTrue(l.overview().saveError.isNotEmpty())
        assertFalse(l.flush())
        assertThrows(java.io.IOException::class.java) { l.decide(alice, Role.WRITER) }
        assertEquals("", l.role(alice))
        assertTrue(blocker.delete())
        assertTrue(l.flush())
        assertEquals("", l.overview().saveError)
        assertEquals(l.self.member, list(listOf(SELF), file).self.member)
    }

    @Test
    fun `node ids and addresses have one owner each`() {
        var now = 1_000_000_000_000L
        val l = list(listOf(SELF), now = { now })
        assertFalse(l.claim("mine", alice))
        assertTrue(l.claim("n1", alice) && l.claim("n1", alice) && !l.claim("n1", bob))
        l.wait(Waiting(bob, node = "n2", addr = "h:2"))
        l.decide(bob.take(6), Role.WRITER)
        assertFalse(l.claim("n2", alice))
        assertTrue(l.at("h:1", alice) && !l.at("h:1", bob))
        now += MemberList.ADDR_MEMORY_MS
        assertEquals("", l.memberAt("h:1"))
        assertTrue(l.at("h:1", bob))
        assertThrows(IllegalArgumentException::class.java) { l.decide("bbb", Role.READER) }
        assertThrows(IllegalArgumentException::class.java) { l.decide("123456", Role.READER) }
        repeat(300) { l.wait(Waiting(it.toString().padStart(32, '0'))) }
        assertTrue(l.overview().waiting.size <= MemberList.MAX_WAITING)
    }

    // ---- between nodes ---------------------------------------------------

    private val nodes = ArrayList<NodeEngine>()

    private fun node(nick: String, vararg admins: String, allow: Boolean = false): NodeEngine {
        val hour = 3_600_000L
        val n = NodeEngine(
            NodeConfig(
                advertiseHost = "127.0.0.1", port = freePort(), nick = nick, psk = "k", cluster = "test",
                admins = admins.toList(), allowUnencrypted = allow, gossipIntervalMs = hour, heartbeatIntervalMs = hour,
                evictThresholdMs = hour, sweepIntervalMs = hour,
            ),
            null, scope,
        )
        n.start()
        cleanup += { n.stop() }
        n.awaitJoined()
        nodes += n
        return n
    }

    private val NodeEngine.id get() = members.self.member

    private fun until(what: String, check: () -> Boolean) {
        val end = System.currentTimeMillis() + 5000
        while (!check()) {
            if (System.currentTimeMillis() > end) fail("timed out waiting for $what")
            Thread.sleep(5)
        }
    }

    /** Long enough for packets on the loopback to have been acted on. */
    private fun settle() = Thread.sleep(200)

    private fun greet(vararg all: NodeEngine) {
        for (a in all) for (b in all) if (a !== b) a.addPeer(b.addr)
        repeat(3) {
            all.forEach { it.helloAllPeers() }
            Thread.sleep(50)
        }
    }

    private class Three(val admin: NodeEngine, val b: NodeEngine, val c: NodeEngine)

    private fun managed(): Three {
        val admin = node("admin", SELF)
        val b = node("bob", admin.id)
        val c = node("carol", admin.id)
        greet(admin, b, c)
        admin.setMember(b.id, Role.WRITER)
        admin.setMember(c.id, Role.WRITER)
        until("the list") { listOf(b, c).all { it.members.hash == admin.members.hash } }
        greet(admin, b, c)
        assertEquals(listOf(Role.WRITER, Role.WRITER), listOf(b, c).map { it.members.selfRole })
        return Three(admin, b, c)
    }

    private fun NodeEngine.said(text: String) = chat.value.any { it.text == text }

    /** Sends as a node that keeps to no rule, with its genuine signature. */
    private inline fun <reified T : Any> NodeEngine.force(to: NodeEngine, kind: Byte, body: T) {
        val pkt = Codec("k", "test", identity = members.self, alwaysSign = true).message(kind, body).proven
        assertTrue(sendPacket(to.addr, kind, pkt))
    }

    @Test
    fun `only approved nodes get anything`() {
        val admin = node("admin", SELF)
        admin.set("secret", "s")
        val joiner = node("joiner", admin.id)
        assertNull(joiner.set("k", "v"))
        assertEquals(Refusal.NOT_APPROVED, joiner.admit("k", "v"))
        greet(admin, joiner)
        joiner.requestStateFromPeers()
        admin.sendChat("private")
        admin.set("later", "s")
        settle()
        assertEquals(listOf(joiner.id to "joiner"), admin.membersFlow.value.waiting.map { it.member to it.nick })
        assertNull(joiner.store["secret"])
        assertNull(joiner.store["later"])
        assertFalse(joiner.said("private"))

        admin.submit("/approve ${joiner.id.take(8)}")
        until("the approval to bring the store") { joiner.store["secret"] == "s" }
        assertEquals(Role.WRITER, joiner.members.selfRole)
        joiner.set("k", "v")
        until("the write") { admin.store["k"] == "v" }
    }

    @Test
    fun `a removed node is shut out, and can come back`() {
        val t = managed()
        assertThrows(IllegalStateException::class.java) { t.b.setMember(t.c.id, Role.REMOVED) }
        t.admin.setMember(t.c.id, Role.REMOVED)
        until("the removal") { t.c.members.selfRole == Role.REMOVED && t.b.members.role(t.c.id) == Role.REMOVED }
        settle()
        assertTrue(listOf(t.admin, t.b).none { n -> n.peerList.value.any { it.addr == t.c.addr } })
        assertNull(t.c.set("k", "late"))
        assertEquals(Refusal.REMOVED_MEMBER, t.c.writeRefusal())
        t.b.set("after", "x")
        t.c.requestStateFrom(t.admin.addr)
        settle()
        assertEquals("x", t.admin.store["after"])
        assertNull(t.c.store["after"])

        t.admin.setMember(t.c.id, Role.WRITER)
        greet(t.admin, t.b, t.c)
        t.c.requestStateFrom(t.admin.addr)
        until("the store") { t.c.store["after"] == "x" }
    }

    @Test
    fun `a read-only member reads and chats, and changes nothing`() {
        val (admin, b, c) = managed().run { Triple(admin, b, c) }
        admin.setMember(c.id, Role.READER)
        until("the demotion") { c.members.selfRole == Role.READER && b.members.role(c.id) == Role.READER }
        settle()
        assertNull(c.set("k", "v"))
        assertNull(c.delete("k"))
        assertNull(c.compareAndDelete("k", Version()))
        for (op in listOf(c.increment("n"), c.addElement("s", "e"), c.removeElement("s", "e"))) {
            assertEquals(Refusal.READ_ONLY_MEMBER, op.refusal)
        }
        assertEquals(0, c.store.updates().size)
        assertThrows(IllegalStateException::class.java) { c.importFile("""{"entries":[]}""", false) }
        c.submit("/del k")
        assertTrue(c.chat.value.last().text.contains("read-only member"))

        // One that writes all the same is not listened to.
        val u = c.store.write("k", "forced")!!
        c.force(b, Kind.KV, u)
        c.force(b, Kind.KV_BATCH, KVBatch(listOf(u)))
        c.force(b, Kind.STATE_RESPONSE, StateResponse(kv = listOf(u)))
        // Nor is it a source for repairs.
        val served = c.metrics.stateSyncOut.get()
        b.antiEntropyRound(c.addr)
        b.requestStateFrom(c.addr)
        b.set("still", "read")
        c.sendChat("hello from the reader")
        until("reading on") { c.store["still"] == "read" && b.said("hello from the reader") }
        settle()
        assertNull(b.store["k"])
        assertNull(admin.store["k"])
        assertEquals(served, c.metrics.stateSyncOut.get())
    }

    @Test
    fun `no member passes for another`() {
        val (admin, b, c) = managed().run { Triple(admin, b, c) }
        val line = ChatMessage(
            sender = b.addr, nick = "bob", text = "I resign", ts = System.currentTimeMillis() / 1000, seq = 1L shl 40, node = b.nodeId,
        )
        c.force(admin, Kind.CHAT, line)
        val signed = c.members.self.signChat(line)
        c.force(admin, Kind.CHAT, signed)
        c.force(admin, Kind.DIRECT_MESSAGE, signed)
        c.force(admin, Kind.KV, KVUpdate(action = "set", key = "k", value = "forged", version = Version(9999, b.nodeId)))
        c.force(admin, Kind.HELLO, Hello(from = c.addr, id = b.nodeId, nick = "bob"))
        c.force(admin, Kind.GOODBYE, Goodbye(from = b.addr))
        until("the packets") { admin.metrics.memberImpostors.get() == 4L }
        // A part nobody reads must not hide who it says it is from.
        val dropped = admin.metrics.memberDrops.get()
        c.force(admin, Kind.GOODBYE, kotlinx.serialization.json.JsonObject(mapOf(
            "from" to kotlinx.serialization.json.JsonPrimitive(b.addr),
            "sender" to kotlinx.serialization.json.JsonObject(emptyMap()),
        )))
        until("the malformed one") { admin.metrics.memberDrops.get() == dropped + 1 }
        settle()
        assertFalse(admin.said("I resign"))
        assertNull(admin.store["k"])
        assertTrue(admin.peerList.value.any { it.addr == b.addr })

        // The real one, through somebody else.
        val real = b.members.self.signChat(line)
        c.force(admin, Kind.CHAT, real.copy(text = "changed on the way"))
        c.force(admin, Kind.CHAT, real)
        until("the real line") { admin.said("I resign") }
        assertFalse(admin.said("changed on the way"))
    }

    @Test
    fun `the pre-shared key alone gets nobody in`() {
        val t = managed()
        val stranger = node("stranger")
        stranger.addPeer(t.admin.addr)
        stranger.set("k", "v")
        until("the request to join") {
            stranger.helloAllPeers()
            Thread.sleep(50)
            t.admin.membersFlow.value.waiting.any { it.member == stranger.id }
        }
        until("the invitation") { stranger.membersFlow.value.invited == t.admin.id }
        val own = stranger.members.self.signMember("test", MemberRecord(member = stranger.id, role = Role.WRITER, seq = 9, at = 1))
        stranger.force(t.admin, Kind.MEMBERS, Members(stranger.addr, listOf(own)))
        settle()
        assertNull(t.admin.store["k"])
        assertFalse(t.admin.peerList.value.any { it.addr == stranger.addr })
        assertFalse(t.admin.members.belongs(stranger.id))
    }

    @Test
    fun `a cluster without administrators goes on as it was`() {
        val a = node("a")
        val b = node("b")
        greet(a, b)
        a.set("k", "v")
        until("the write") { b.store["k"] == "v" }
        assertEquals(a.id, b.members.memberAt(a.addr))
    }

    @Test
    fun `a node that cannot tell its administrators does not start`() {
        for (config in listOf(NodeConfig(admins = listOf("nonsense")), NodeConfig(admins = listOf(SELF), allowUnencrypted = true))) {
            val n = NodeEngine(config, null, scope)
            assertThrows(IllegalStateException::class.java) { n.start() }
            assertNull("it wrote for nobody to check", n.set("k", "v"))
        }
    }

    @Test
    fun `administrators in the settings`() {
        val s = Settings(admins = " Self , ${alice.uppercase()}").sanitized()
        assertEquals("self, $alice", s.admins)
        assertEquals(listOf(SELF, alice), s.toNodeConfig().admins)
        val typo = s.copy(admins = "abc")
        assertEquals("a typo must not turn the checks off", s.admins, typo.sanitized(s).admins)
        assertTrue(typo.refusals(s).single().contains("Administrators"))
        assertEquals("", s.copy(admins = "").sanitized(s).admins)
    }

    @Test
    fun `the health checks explain membership`() {
        val t = managed()
        fun titles(d: NodeDiagnostics) = healthChecks(d, System.currentTimeMillis())
            .filter { it.severity != Severity.OK }.joinToString("\n") { it.title }
        val d = t.b.diagnostics()
        assertFalse(titles(d), Regex("approve|join|member").containsMatchIn(titles(d)))
        assertTrue(d.asReport(0).contains("3 member(s), 0 waiting; this node: writer, ${t.b.id}"))
        fun having(o: MemberOverview, unchecking: List<String> = emptyList()) = titles(d.copy(members = o, unchecking = unchecking))
        val m = d.members
        for ((o, title) in listOf(
            m.copy(role = "") to "waiting to be approved",
            m.copy(role = Role.REMOVED) to "removed this node",
            m.copy(role = Role.READER) to "read-only",
            m.copy(managed = false, invited = alice) to "does not know them",
            m.copy(loadError = "damaged") to "could not be read",
            m.copy(saveError = "full") to "not saved",
            m.copy(waiting = listOf(Waiting(alice, "n", addr = "a:1"))) to "1 node(s) ask to join",
        )) assertTrue(title, having(o).contains(title))
        assertTrue(having(m, listOf("a:1")).contains("check nobody"))
        t.admin.peerLists[t.b.addr] = ""
        assertEquals(listOf(t.b.addr), t.admin.unchecking())
        assertEquals(7, (Role.ALL.map { MemberOverview(managed = true, role = it) } + MemberOverview(managed = true) + MemberOverview())
            .map { it.describe() }.toSet().size)
    }

    // ---- signed values ---------------------------------------------------

    @Serializable
    private data class ValueVectors(val member: String, val cluster: String, val good: List<KVUpdate>, val bad: List<BadValue>)

    @Serializable
    private data class BadValue(val why: String, val update: KVUpdate)

    @Test
    fun `value signatures are judged the way Go judges them`() {
        val text = listOf(File("../testdata/values.json"), File("../../testdata/values.json")).first { it.exists() }.readText()
        val v: ValueVectors = WireJson.decodeFromString(text)
        assertTrue(v.good.isNotEmpty() && v.bad.isNotEmpty())
        for (u in v.good) {
            assertEquals(u.key, v.member, Identity.valueSigner(v.cluster, u))
            assertEquals("", Identity.valueSigner("other", u))
            assertEquals(v.member, Identity.namedSigner(u))
            assertEquals(u, WireJson.decodeFromString<KVUpdate>(WireJson.encodeToString(u)))
        }
        for (b in v.bad) assertEquals(b.why, "", Identity.valueSigner(v.cluster, b.update))
    }

    private fun NodeEngine.held(key: String) = store.updatesFor(listOf(key)).first()
    private fun now() = System.currentTimeMillis() / 1000

    @Test
    fun `a member cannot pass on what nobody wrote`() {
        val (admin, b, c) = managed().let { listOf(it.admin, it.b, it.c) }
        c.set("k", "true", 3600)
        c.increment("n")
        until("the writes") { admin.store["k"] == "true" && admin.store["n"] == "1" }
        val genuine = c.held("k")
        val count = c.held("n")
        val clock = admin.store.snapshotState().first
        fun made(node: String) = KVUpdate("set", "k", "false", Version(90, node))
        val early = genuine.copy(action = "delete", value = "", deletedAt = 1, was = "00".repeat(32))
        val altered = count.copy(value = count.value.replace(",1,", ",1000,"))
        val forgeries = mapOf(
            "altered" to genuine.copy(value = "false", version = Version(90, c.nodeId)),
            "unsigned" to made(c.nodeId),
            "another's name" to b.members.self.signValue("test", made(c.nodeId)),
            "a stranger's" to Identity.new().signValue("test", made("nobody")),
            "a delete" to made(c.nodeId).copy(action = "delete", value = "", deletedAt = 1),
            "an altered counter" to altered,
            "a state written oddly" to c.members.self.signValue("test",
                count.copy(value = " " + count.value, version = Version(count.version.counter + 1, c.nodeId))),
            "a counter far ahead" to genuine.copy(version = Version((1L shl 53) - 2, c.nodeId)),
            "an early expiry" to early.copy(version = Version(91, c.nodeId)),
        )
        for ((what, u) in forgeries) {
            val before = admin.metrics.kvUnproven.get()
            b.force(admin, Kind.KV_BATCH, KVBatch(listOf(u)))
            until("$what to be refused") { admin.metrics.kvUnproven.get() == before + 1 }
        }
        // Signed by its author, but it says too early that it has expired.
        val hash = java.security.MessageDigest.getInstance("SHA-256").digest("true".toByteArray())
        assertEquals("", admin.proven(early.copy(was = hex(hash))))
        assertEquals(c.id, Identity.valueSigner("test", early.copy(was = hex(hash))))

        val before = admin.metrics.kvUnproven.get()
        b.force(admin, Kind.STATE_RESPONSE, StateResponse(kv = listOf(forgeries.getValue("another's name")), typed = listOf(altered)))
        until("the state to be refused") { admin.metrics.kvUnproven.get() == before + 2 }
        assertEquals(listOf("true", "1", clock), listOf(admin.store["k"], admin.store["n"], admin.store.snapshotState().first))
        assertTrue(healthChecks(admin.diagnostics(), System.currentTimeMillis()).any { "refused because no member signed" in it.title })
    }

    @Test
    fun `a new member gets everybody's values from one, whoever they are by now`() {
        val (admin, b, c) = managed().let { listOf(it.admin, it.b, it.c) }
        c.set("by-c", "1")
        c.set("gone", "x")
        c.delete("gone")
        c.set("short", "x", 1)
        c.sendChat("hello from c")
        // Operations made at the same time, so that nobody but those who merge them has the sum.
        val mine = b.store.increment("n", 2).update!!
        val theirs = c.store.increment("n", 3).update!!
        for (to in listOf(admin, c)) b.force(to, Kind.TYPED, KVBatch(listOf(mine)))
        for (to in listOf(admin, b)) c.force(to, Kind.TYPED, KVBatch(listOf(theirs)))
        until("the sum") { listOf(admin, b, c).all { it.store["n"] == "5" } }
        until("the rest") { b.store["by-c"] == "1" && b.store.updatesFor(listOf("gone", "short")).size == 2 && b.said("hello from c") }
        Thread.sleep(1100)
        b.store.sweepExpired()
        assertTrue(b.held("short").deleted && b.held("gone").deleted)
        admin.setMember(c.id, Role.REMOVED)
        until("b to know") { b.members.role(c.id) == Role.REMOVED }
        c.stop()

        // The administrator holds nothing it could give.
        val d = node("dave", admin.id)
        admin.store.loadState(admin.store.snapshotState().first, emptyMap())
        greet(admin, d)
        admin.setMember(d.id, Role.WRITER)
        until("d to belong") { d.members.selfRole == Role.WRITER && b.members.belongs(d.id) }
        greet(b, d)
        d.requestStateFromPeers()
        until("everything") { d.store["by-c"] == "1" && d.store["n"] == "5" && d.store.updatesFor(listOf("gone", "short")).size == 2 && d.said("hello from c") }
        assertEquals(0, d.metrics.kvUnproven.get())
        for (key in listOf("by-c", "gone", "short")) assertEquals(key, NodeEngine.SignedBy(c.id, "carol", true), d.signature(key))
        assertTrue(d.signature("n")!!.proven)
        assertNull(d.signature("none"))
        assertTrue("carol" in d.signature("by-c")!!.describe())
    }

    @Test
    fun `a member cannot make up a conversation`() {
        val (admin, b, c) = managed().let { listOf(it.admin, it.b, it.c) }
        c.sendChat("said")
        until("the line") { admin.said("said") && b.said("said") }
        val said = b.chat.value.first { it.text == "said" }
        val made = listOf(said.copy(text = "never said"), said.bare().copy(text = "never signed"),
            said.copy(text = "never announced", kind = "system"), said)
        val syncs = admin.metrics.stateSyncIn.get()
        b.force(admin, Kind.STATE_RESPONSE, StateResponse(chat = made))
        until("the state") { admin.metrics.stateSyncIn.get() > syncs }
        settle()
        assertEquals(1, admin.chat.value.count { it.text == "said" })
        assertFalse(admin.chat.value.any { it.text.startsWith("never") })
    }

    @Test
    fun `vouching for what nobody signed`() {
        val admin = node("admin", SELF)
        admin.set("signed", "1")
        val until = now() + 3600
        assertTrue(admin.store.apply(KVUpdate("set", "plain", "p", Version(1, "before"), expiresAt = until)))
        assertTrue(admin.store.apply(KVUpdate("set", "count", """[["w",7,0]]""", Version(2, "before"), type = "counter")))
        assertTrue(admin.store.apply(KVUpdate("delete", "gone", "", Version(3, "before"), deletedAt = now())))
        assertEquals(listOf("count", "gone", "plain"), admin.unproven())
        assertTrue(healthChecks(admin.diagnostics(), System.currentTimeMillis()).any { "3 key(s) are not signed" in it.title })

        val b = node("bob", admin.id)
        greet(admin, b)
        admin.setMember(b.id, Role.WRITER)
        until("the approval") { b.members.selfRole == Role.WRITER }
        greet(admin, b)
        b.requestStateFromPeers()
        until("what is signed") { b.store["signed"] == "1" }
        settle()
        assertNull(b.store["plain"])
        assertEquals(0, b.metrics.kvUnproven.get())
        assertTrue("not signed" in admin.signature("plain")!!.describe())

        assertEquals(NodeEngine.Vouched(1, 0), admin.vouch(listOf("plain", "nothing", "plain")))
        admin.submit("/vouch")
        assertTrue(admin.chat.value.last().text.startsWith("signed 2 key"))
        until("the rest") { b.store["plain"] == "p" && b.store["count"] == "7" && b.store.updatesFor(listOf("gone")).size == 1 }
        assertEquals(until, b.held("plain").expiresAt)
        assertEquals("the counter was started over", 0, b.held("count").baseCounter)
        assertEquals(admin.store.treeNode(""), b.store.treeNode(""))
        assertEquals(0, admin.membersFlow.value.unproven)
        assertEquals(NodeEngine.Vouched(0, 0), admin.vouch())
        admin.setMember(b.id, Role.READER)
        until("the role") { b.members.selfRole == Role.READER }
        assertThrows(IllegalStateException::class.java) { b.vouch() }
    }

    @Test
    fun `an import has to prove itself, unless it is written anew`() {
        val (admin, b) = managed().let { listOf(it.admin, it.b) }
        b.set("k", "v")
        until("the write") { admin.store["k"] == "v" }
        val file = admin.exportFile()
        val bad = WireJson.encodeToString(file.copy(entries = file.entries.map { it.copy(value = "w", version = Version(99, it.version.node)) }))
        val merged = admin.importFile(bad, false)
        assertEquals(listOf(0, 1), listOf(merged.applied, merged.refused))
        assertTrue(merged.refusal, "no member signed it" in merged.refusal)
        assertEquals(1, admin.importFile(bad, true).applied)
        until("the seed") { b.store["k"] == "w" }

        // One from another cluster was signed for that one.
        val open = node("open")
        assertEquals(1, open.importFile(admin.export().replace("\"cluster\":\"test\"", "\"cluster\":\"other\""), false).applied)
        assertEquals("", open.held("k").sig)
    }

    @Test
    fun `signatures survive a restart, and two unsigned parts stay unsigned`() {
        val key = Identity.new()
        fun store() = com.nexusriot.rezoagwe.core.KvStore("n").apply { setSigner { key.signValue("c", it) } }
        val kv = store()
        kv.write("k", "v")
        kv.addElement("s", "e")
        val (clock, entries) = kv.snapshotState()
        val again = store()
        again.loadState(clock, WireJson.decodeFromString(WireJson.encodeToString(entries)))
        for (u in again.updatesFor(listOf("k", "s"))) assertEquals(u.key, key.member, Identity.valueSigner("c", u))

        fun part(writer: String, n: Long) = KVUpdate("set", "n", """[["$writer",1,0]]""", Version(n, writer), type = "counter")
        val half = store()
        half.apply(part("a", 1))
        half.apply(key.signValue("c", part("b", 2)))
        assertEquals("2" to "", half["n"] to half.updatesFor(listOf("n")).first().sig)
        val whole = store()
        whole.apply(key.signValue("c", part("a", 1)))
        whole.apply(key.signValue("c", part("b", 2)))
        assertEquals(key.member, Identity.valueSigner("c", whole.updatesFor(listOf("n")).first()))
    }
}
