package com.nexusriot.rezoagwe

import com.nexusriot.rezoagwe.core.KvStore
import com.nexusriot.rezoagwe.core.MemberList
import com.nexusriot.rezoagwe.core.MemberList.Companion.SELF
import com.nexusriot.rezoagwe.core.NodeConfig
import com.nexusriot.rezoagwe.core.NodeEngine
import com.nexusriot.rezoagwe.core.Reconciliation
import com.nexusriot.rezoagwe.core.Refusal
import com.nexusriot.rezoagwe.core.WriteOptions
import com.nexusriot.rezoagwe.core.healthChecks
import com.nexusriot.rezoagwe.proto.CAP_RULES
import com.nexusriot.rezoagwe.proto.CAP_TREE
import com.nexusriot.rezoagwe.proto.Codec
import com.nexusriot.rezoagwe.proto.Hello
import com.nexusriot.rezoagwe.proto.Identity
import com.nexusriot.rezoagwe.proto.KVBatch
import com.nexusriot.rezoagwe.proto.Kind
import com.nexusriot.rezoagwe.proto.Role
import com.nexusriot.rezoagwe.proto.Sessions
import com.nexusriot.rezoagwe.proto.StateResponse
import com.nexusriot.rezoagwe.proto.TreeLeaf
import com.nexusriot.rezoagwe.proto.WireJson
import com.nexusriot.rezoagwe.proto.WriteRule
import java.io.File
import java.nio.file.Files
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.SupervisorJob
import kotlinx.coroutines.cancel
import kotlinx.serialization.Serializable
import kotlinx.serialization.decodeFromString
import org.junit.After
import org.junit.Assert.assertEquals
import org.junit.Assert.assertFalse
import org.junit.Assert.assertNull
import org.junit.Assert.assertThrows
import org.junit.Assert.assertTrue
import org.junit.Assert.fail
import org.junit.Test

/** Which members may change which keys; the twin of the rules tests in Go and the desktop client. */
class RulesTest {
    private val scope = CoroutineScope(SupervisorJob() + Dispatchers.IO)
    private val cleanup = ArrayList<() -> Unit>()
    private val alice = "a".repeat(32)

    @After
    fun tearDown() {
        cleanup.asReversed().forEach { runCatching(it) }
        scope.cancel()
    }

    @Serializable
    private data class Bad(val why: String, val rule: WriteRule)

    @Serializable
    private data class Holds(val key: String, val prefix: String? = null, val may: List<Boolean>)

    @Serializable
    private data class Vectors(
        val cluster: String, val admin: String, val good: List<WriteRule>, val bad: List<Bad>, val hash: String,
        val writers: List<String>, val holds: List<Holds>,
    )

    @Test
    fun `write rules are judged the way Go judges them`() {
        val v = WireJson.decodeFromString<Vectors>(
            listOf(File("../testdata/rules.json"), File("../../testdata/rules.json")).first { it.exists() }.readText(),
        )
        val list = MemberList(cluster = v.cluster, admins = listOf(v.admin))
        assertTrue(v.good.isNotEmpty() && v.bad.isNotEmpty() && v.holds.isNotEmpty())
        for ((why, rule) in v.bad) assertFalse(why, list.mergeRules(listOf(rule)))
        for (r in v.good.reversed()) {
            assertEquals("", r.fault())
            assertEquals("", Identity.ruleAdmin("other", r))
            assertTrue(r.prefix, list.mergeRules(listOf(r)))
        }
        assertEquals(v.hash, list.ruleHash)
        for ((key, prefix, may) in v.holds) {
            assertEquals(key, prefix, list.ruleFor(key)?.prefix)
            assertEquals(key, may, v.writers.map { list.mayChange(key, it) })
        }
        assertEquals(listOf(false, true, true), listOf("config/a", "config/open/a", "free").map { list.mayChange(it, "") })
    }

    @Test
    fun `rules are made, kept and replaced`() {
        val dir = Files.createTempDirectory("rezo-rules").toFile()
        cleanup += { dir.deleteRecursively() }
        val file = File(dir, "sub/m")
        fun open() = MemberList(file, cluster = "c", admins = listOf(SELF))
        val a = open()
        a.decide(alice, Role.WRITER)
        val b = MemberList(cluster = "c", admins = listOf(a.self.member))
        assertThrows(IllegalStateException::class.java) { b.setRule("x", emptyList()) }
        val any = WriteRule.ANY_WRITER
        for ((prefix, who, off) in listOf(
            Triple("x", listOf("ffffff"), false), Triple("x", listOf(any, alice), false), Triple("x", emptyList(), true),
            Triple("é".repeat(257), emptyList(), false), Triple("\ud800", emptyList(), false),
        )) assertThrows("$prefix $who", IllegalArgumentException::class.java) { a.setRule(prefix, who, off) }
        assertEquals("" to false, a.ruleHash to a.ruled)
        val first = a.setRule("x/", listOf(alice.take(8), alice))
        assertEquals(listOf(alice), first.writers)
        val second = a.setRule("x/", emptyList())
        b.mergeRules(listOf(second))
        assertFalse(b.mergeRules(listOf(first)))
        assertEquals(a.ruleHash, b.ruleHash)
        assertEquals("the rules were not kept", a.ruleHash, open().ruleHash)
        val off = a.setRule("x/", emptyList(), off = true)
        assertTrue(!a.ruled && a.overview().rules.isEmpty())
        b.mergeRules(listOf(off))
        assertFalse("an old rule came back", b.mergeRules(listOf(first, second)))
        val stranger = MemberList(cluster = "c", admins = listOf(SELF))
        repeat(9) { // as new as it likes
            assertFalse("anybody can make a rule", b.mergeRules(listOf("x/", "y/").map { stranger.setRule(it, emptyList()) }))
        }
        assertFalse("a rule without administrators", MemberList(cluster = "c").mergeRules(listOf(second)))

        // One that cannot be saved was not made.
        val hash = a.ruleHash
        file.parentFile!!.deleteRecursively()
        file.parentFile!!.writeText("in the way")
        for (prefix in listOf("y", "x/")) assertThrows(Exception::class.java) { a.setRule(prefix, emptyList()) }
        assertEquals(hash, a.ruleHash)
    }

    @Test
    fun `the list is offered to whoever has other rules, but not for ever to a version without them`() {
        val a = MemberList(cluster = "c", admins = listOf(SELF))
        val same = Hello(members = a.hash, caps = listOf(CAP_RULES))
        assertNull(a.offer("x", same))
        a.setRule("x", emptyList())
        assertNull(a.offer("old", Hello(members = a.hash)))
        assertEquals(1, a.offer("x", same)!!.rules.size)
        assertNull("offered again at once", a.offer("x", same))
    }

    @Test
    fun `a barred entry counts as absent between nodes`() {
        var now = 1000L
        val kv = KvStore("a", { now })
        val other = KvStore("b", { now })
        repeat(5) { kv.write("k", "mine") }
        kv.write("ttl", "x", WriteOptions(expiresAt = 1010))
        other.write("k", "theirs") // an older version
        kv.treeNode("")
        kv.setBar { it.version.node == "a" }
        assertEquals(listOf("k", "ttl"), kv.barred())
        assertEquals(KvStore("e").treeNode(""), kv.treeNode(""))
        assertTrue(kv.digest("", 10).entries.isEmpty())
        assertEquals("mine", kv["k"])
        val pull = Reconciliation(emptyList(), listOf("k"))
        val advertised = other.digest("", 10)
        assertEquals(pull, kv.reconcile(advertised, 9, 9))
        assertEquals(pull, kv.reconcileLeaf(TreeLeaf("", advertised.entries)))
        val theirs = other.updatesFor(listOf("k")).single()
        assertTrue(kv.wants(theirs))
        assertTrue(kv.apply(theirs))
        assertEquals("theirs", kv["k"])
        now = 1020
        assertEquals(1, kv.sweepExpired())
        assertEquals("expiring made it no better", listOf("ttl"), kv.barred())
        assertEquals(other.treeNode(""), kv.treeNode(""))
        now = 9000
        kv.gcTombstones(1)
        assertTrue(kv.barred().isEmpty())
        kv.write("z", "v")
        kv.setBar(null)
        val fresh = KvStore("f")
        kv.snapshotState().let { (at, entries) -> fresh.loadState(at, entries) }
        assertEquals(fresh.treeNode(""), kv.treeNode(""))
    }

    // ---- between nodes ---------------------------------------------------

    private fun node(nick: String, vararg admins: String): NodeEngine {
        val hour = 3_600_000L
        val n = NodeEngine(
            NodeConfig(
                advertiseHost = "127.0.0.1", port = freePort(), nick = nick, psk = "k", cluster = "test",
                admins = admins.toList(), gossipIntervalMs = hour, heartbeatIntervalMs = hour, evictThresholdMs = hour,
                sweepIntervalMs = hour,
            ),
            null, scope,
        )
        n.start()
        cleanup += { n.stop() }
        n.awaitJoined()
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

    private class Three(val admin: NodeEngine, val b: NodeEngine, val c: NodeEngine) {
        operator fun component1() = admin
        operator fun component2() = b
        operator fun component3() = c
    }

    private fun managed(): Three {
        val admin = node("admin", SELF)
        val b = node("bob", admin.id)
        val c = node("carol", admin.id)
        greet(admin, b, c)
        admin.setMember(b.id, Role.WRITER)
        admin.setMember(c.id, Role.WRITER)
        until("the list") { listOf(b, c).all { it.members.hash == admin.members.hash } }
        greet(admin, b, c)
        return Three(admin, b, c)
    }

    private fun sameTree(vararg all: NodeEngine) = all.map { it.store.treeNode("") }.distinct().size == 1

    /** Has every node repair with every other until [done]. */
    private fun repair(vararg all: NodeEngine, done: () -> Boolean) {
        repeat(20) {
            greet(*all)
            for (a in all) for (b in all) if (a !== b) a.antiEntropyRound(b.addr)
            Thread.sleep(100)
            if (done()) return
        }
        fail("the repairs came to no end")
    }

    /** Sends as a node that keeps to no rule, with its genuine signature. */
    private inline fun <reified T : Any> NodeEngine.force(to: NodeEngine, kind: Byte, body: T) {
        val pkt = Codec("k", "test", identity = members.self, alwaysSign = true).message(kind, body).proven
        assertTrue(sendPacket(to.addr, kind, pkt))
    }

    private fun titles(n: NodeEngine) = healthChecks(n.diagnostics(), System.currentTimeMillis()).joinToString { it.title }

    @Test
    fun `only whom a rule names changes a key`() {
        val (admin, b, c) = managed()
        assertThrows(IllegalStateException::class.java) { b.setRule("x", emptyList()) }
        admin.setRule("config/", listOf(b.id))
        until("the rule") { listOf(b, c).all { it.members.ruleHash == admin.members.ruleHash } }
        assertNull(c.set("config/a", "v"))
        assertNull(c.delete("config/a"))
        assertEquals(Refusal.RULED_OUT, c.increment("config/n").refusal)
        assertEquals(Refusal.RULED_OUT, c.admit("config/a", "v"))
        val why = c.explain(Refusal.RULED_OUT, "config/a")
        assertTrue(why, Regex("""only "bob" \([0-9a-f]{8}\) and administrators may change keys that start with "config/"""").containsMatchIn(why))
        val file = """{"cluster":"test","entries":[{"action":"delete","key":"config/b","version":{}},""" +
            """{"action":"set","key":"config/a","value":"x","version":{}},{"action":"set","key":"free","value":"x","version":{}}]}"""
        assertEquals(1 to 2, c.importFile(file, asLocalWrites = true).let { it.applied to it.refused })
        b.set("config/a", "by b")
        until("b's write") { admin.store["config/a"] == "by b" }
        admin.set("config/a", "by admin")
        until("the administrator's write") { c.store["config/a"] == "by admin" }

        // A changed program does not get past the others, and comes back to what they have.
        until("all to be stored") { sameTree(admin, b, c) }
        val clock = admin.store.stats().clock
        repeat(9) { c.store.write("config/a", "forced") }
        val u = c.store.updatesFor(listOf("config/a"))
        c.force(admin, Kind.KV_BATCH, KVBatch(u))
        c.force(admin, Kind.STATE_RESPONSE, StateResponse(kv = u))
        until("both refusals") { admin.metrics.kvBarred.get() == 2L }
        assertEquals("by admin" to clock, admin.store["config/a"] to admin.store.stats().clock)
        repair(admin, b, c) { c.store["config/a"] == "by admin" && sameTree(admin, b, c) }
    }

    @Test
    fun `a rule keeps what is there, and what nobody else has stays readable`() {
        val (admin, b, c) = managed()
        b.set("config/a", "by b")
        c.increment("config/n", 3)
        c.set("free", "by c")
        until("the writes") { listOf("config/a", "config/n", "free").all { admin.store[it] != null } }
        c.store.write("config/only", "c's own") // nobody else heard of it
        assertEquals(2, admin.setRule("config/", emptyList()).adopted)
        repair(admin, b, c) { sameTree(admin, b, c) && c.store.barred() == listOf("config/only") }
        assertEquals("a key without a rule was signed anew", c.id, admin.signature("free")!!.member)

        assertEquals("c's own", c.store["config/only"])
        assertNull(admin.store["config/only"])
        val d = c.diagnostics()
        assertEquals(listOf("config/only") to emptyList<String>(), d.barred to d.unproven)
        assertTrue(titles(c), "not by anybody who may write them" in titles(c))
        val said = c.signature("config/only")!!.describe()
        assertTrue(said, "may not change this key" in said && "Only administrators may change this key." in said)
        assertTrue("offered to those who will refuse it", c.provable(c.store.updatesFor(listOf("config/only"))).isEmpty())
        assertEquals(NodeEngine.Vouched(0, 0), c.vouch())
        assertEquals(NodeEngine.Vouched(0, 1), c.vouch(listOf("config/only")))

        val late = node("dave", admin.id)
        greet(admin, late)
        admin.setMember(late.id, Role.WRITER)
        repair(admin, late) { listOf("config/a", "config/n", "free").map { late.store[it] } == listOf("by b", "3", "by c") }

        admin.setRule("config/", emptyList(), off = true)
        repair(admin, b, c) { admin.store["config/only"] == "c's own" }
    }

    @Test
    fun `what a node makes of two permitted parts counts, although it may not write`() {
        val (admin, b, c) = managed()
        admin.setRule("n", listOf(b.id))
        until("the rule") { listOf(b, c).all { it.members.ruled } }
        // Two that write at once, and c is the first to have both.
        val parts = listOf(admin, b).map { it.store.increment("n", 1); it.store.updatesFor(listOf("n")).single() }
        parts.forEach { c.store.apply(it) }
        assertEquals("2", c.store["n"])
        assertTrue(c.store.barred().isEmpty())
    }

    @Test
    fun `counters under a rule come to the same everywhere`() {
        val (admin, b, c) = managed()
        admin.setRule("n", listOf(b.id))
        until("the rule") { listOf(b, c).all { it.members.ruled } }
        repeat(5) { for (n in listOf(admin, b)) assertNull(n.increment("n").refusal) }
        repair(admin, b, c) { listOf(admin, b, c).all { it.store["n"] == "10" } && sameTree(admin, b, c) }
        assertTrue(c.store.barred().isEmpty())
    }

    @Test
    fun `rules by chat command, and a peer that does not know them`() {
        val (admin, b, _) = managed()
        fun say(line: String): String {
            val from = admin.chat.value.size
            admin.submit(line)
            return admin.chat.value.drop(from).joinToString("\n") { it.text }
        }
        fun assertSays(line: String, vararg parts: String) = say(line).let { said -> assertTrue(said, parts.all { it in said }) }
        assertSays("/rules", "no write rules")
        assertTrue(admin.diagnostics().unruled.isEmpty())
        assertSays("/rule config/ ${b.id.take(8)}", "config/", "\"bob\"")
        assertSays("/rule * anyone", "every writer")
        assertEquals("", admin.members.ruleFor("anything")!!.prefix)
        assertSays("/rule config/", "usage")
        assertSays("/rule other/ off", "nothing was changed")
        admin.peerCaps[b.addr] = setOf(CAP_TREE)
        assertEquals(listOf(b.addr), admin.diagnostics().unruled)
        assertTrue("do not know write rules" in titles(admin))
    }

    @Test
    fun `who a rule is for, as a person says it`() {
        assertEquals(listOf("*") to false, MemberList.parseWriters(listOf("Anyone")))
        assertEquals(emptyList<String>() to false, MemberList.parseWriters(listOf("admins")))
        assertEquals(emptyList<String>() to true, MemberList.parseWriters(listOf("off")))
        assertEquals(listOf("ab", "off") to false, MemberList.parseWriters(listOf("ab", "off")))
        assertNull(MemberList.parseWriters(emptyList()))
    }

    @Test
    fun `nodes use temporary keys once they met, and find each other again after a restart`() {
        val a = node("a")
        val b = node("b")
        greet(a, b)
        assertEquals(listOf(true, true), listOf(a, b).map { it.diagnostics().links.single().temporary })
        a.set("k", "v")
        until("the write") { b.store["k"] == "v" }
        b.codec.sessions = Sessions(System::currentTimeMillis) // as a restart does
        a.set("k", "lost on the way")
        until("the packet nobody can open") { b.metrics.oldSessionDrops.get() == 1L }
        assertEquals("an old temporary key was taken for a wrong pre-shared one", 0, b.metrics.authFailures.get())
        b.helloAllPeers()
        until("the answer to a new key") { b.diagnostics().links.single().temporary }
        a.set("k", "w")
        until("the next write") { b.store["k"] == "w" }
    }
}
