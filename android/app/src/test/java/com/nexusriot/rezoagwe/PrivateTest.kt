package com.nexusriot.rezoagwe

import com.nexusriot.rezoagwe.core.Entry
import com.nexusriot.rezoagwe.core.MemberList
import com.nexusriot.rezoagwe.core.MemberList.Companion.SELF
import com.nexusriot.rezoagwe.core.NodeConfig
import com.nexusriot.rezoagwe.core.NodeEngine
import com.nexusriot.rezoagwe.core.Notice
import com.nexusriot.rezoagwe.core.PrivateValues
import com.nexusriot.rezoagwe.core.Refusal
import com.nexusriot.rezoagwe.core.Restore
import com.nexusriot.rezoagwe.core.RestoreStatus
import com.nexusriot.rezoagwe.core.Secrecy
import com.nexusriot.rezoagwe.core.healthChecks
import com.nexusriot.rezoagwe.proto.BoxKey
import com.nexusriot.rezoagwe.proto.CAP_PRIVATE
import com.nexusriot.rezoagwe.proto.CAP_RULES
import com.nexusriot.rezoagwe.proto.Hello
import com.nexusriot.rezoagwe.proto.Identity
import com.nexusriot.rezoagwe.proto.PrivateReader
import com.nexusriot.rezoagwe.proto.PrivateRule
import com.nexusriot.rezoagwe.proto.PrivateSender
import com.nexusriot.rezoagwe.proto.Role
import com.nexusriot.rezoagwe.proto.WireJson
import com.nexusriot.rezoagwe.proto.privateKeyOf
import com.nexusriot.rezoagwe.proto.valueOf
import java.io.File
import java.nio.file.Files
import java.util.concurrent.CopyOnWriteArrayList
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.CoroutineStart
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.SupervisorJob
import kotlinx.coroutines.cancel
import kotlinx.coroutines.launch
import kotlinx.serialization.Serializable
import kotlinx.serialization.decodeFromString
import kotlinx.serialization.encodeToString
import kotlinx.serialization.json.JsonElement
import kotlinx.serialization.json.jsonObject
import org.junit.After
import org.junit.Assert.assertEquals
import org.junit.Assert.assertFalse
import org.junit.Assert.assertNull
import org.junit.Assert.assertThrows
import org.junit.Assert.assertTrue
import org.junit.Assert.fail
import org.junit.Test

/** Values only chosen members can read; the twin of the private tests in Go and the desktop client. */
class PrivateTest {
    private val scope = CoroutineScope(SupervisorJob() + Dispatchers.IO)
    private val cleanup = ArrayList<() -> Unit>()

    @After
    fun tearDown() {
        cleanup.asReversed().forEach { runCatching(it) }
        scope.cancel()
    }

    @Serializable
    private data class Vector(val key: String, val hex: String = "", val stored: String)

    @Serializable
    private data class Vectors(
        val cluster: String, val admin: String, val reader: String, val sender: String, val nonce: String,
        val rule: PrivateRule, val off: PrivateRule, val key_ids: List<String>, val values: List<Vector>,
        val unreadable: List<Vector>, val bad: List<PrivateRule>,
    )

    private fun bytes(hex: String) = hex.chunked(2).map { it.toInt(16).toByte() }.toByteArray()

    @Test
    fun `private values are encrypted and read the way Go does it`() {
        val raw = listOf(File("../testdata/private.json"), File("../../testdata/private.json")).first { it.exists() }.readText()
        val v = WireJson.decodeFromString<Vectors>(raw)
        val self = BoxKey.of(bytes(v.reader))!!
        for ((name, r) in listOf("rule" to v.rule, "off" to v.off)) {
            assertEquals("", r.fault())
            assertEquals(v.admin to "", Identity.privateAdmin(v.cluster, r) to Identity.privateAdmin("other", r))
            val json = WireJson.decodeFromString<JsonElement>(raw).jsonObject[name]
            assertEquals(json, WireJson.decodeFromString<JsonElement>(WireJson.encodeToString(r)))
            val keys = r.keys(v.cluster, self)
            assertEquals(v.key_ids, keys.map { it.id })
            val reader = PrivateReader(keys)
            for (x in v.values) assertEquals(valueOf(bytes(x.hex)), reader.open(v.cluster, x.key, x.stored))
            assertTrue(v.unreadable.isNotEmpty())
            for (x in v.unreadable) assertNull(x.stored, reader.open(v.cluster, x.key, x.stored))
            assertNull(reader.open("other", v.values[0].key, v.values[0].stored))
        }
        assertTrue(v.rule.keys(v.cluster, BoxKey()).isEmpty())
        assertTrue(v.bad.isNotEmpty())
        v.bad.forEachIndexed { i, r ->
            assertTrue("bad rule $i is taken", r.fault().isNotEmpty() || Identity.privateAdmin(v.cluster, r).isEmpty())
        }
        val first = v.values[0]
        assertEquals(
            first.stored,
            PrivateSender(v.rule.public, BoxKey.of(bytes(v.sender))!!).seal(v.cluster, first.key, valueOf(bytes(first.hex)), bytes(v.nonce)),
        )
    }

    @Test
    fun `two administrators at once lose no value`() {
        val dir = Files.createTempDirectory("rezo-private").toFile()
        cleanup += { dir.deleteRecursively() }
        val keys = List(2) { Identity.new() }
        val lists = keys.mapIndexed { i, k ->
            val file = File(dir, "m$i").apply { writeText("""{"key":"${k.secret}"}""") }
            val other = keys[1 - i]
            MemberList(file, cluster = "c", admins = listOf(SELF, other.member)).also { it.learn(other.member, other.public) }
        }
        lists.forEach { it.setReaders("s/", emptyList()) }
        val values = lists.map { it.sealValue("s/x", "v") }
        val rules = lists.map { it.sortedPrivate() }
        lists.forEachIndexed { i, l -> l.mergePrivate(rules[1 - i]) }
        // Whichever lost put its key into the rule that won.
        lists[0].mergePrivate(lists[1].sortedPrivate())
        lists[1].mergePrivate(lists[0].sortedPrivate())
        assertEquals(lists[0].privateHash, lists[1].privateHash)
        assertEquals(2L, lists[0].sortedPrivate().single().seq)
        for (l in lists) assertEquals(listOf("v", "v"), values.map { l.openValue("s/x", it) })
    }

    @Test
    fun `private rules and the keys of members are kept`() {
        val dir = Files.createTempDirectory("rezo-private").toFile()
        cleanup += { dir.deleteRecursively() }
        val file = File(dir, "sub/m")
        fun open() = MemberList(file, cluster = "c", admins = listOf(SELF))
        val a = open()
        val reader = Identity.new()
        a.decide(reader.member, Role.READER)
        for ((prefix, who, why) in listOf(
            Triple("s/", listOf(reader.member), "not heard"), Triple("s/", listOf("f".repeat(32)), "no member that could read"),
            Triple("é".repeat(257), emptyList(), "512 bytes"), Triple("\ud800", emptyList(), "512 bytes"),
        )) {
            val e = assertThrows(IllegalArgumentException::class.java) { a.setReaders(prefix, who) }
            assertTrue(e.message, why in e.message!!)
        }
        assertThrows(IllegalArgumentException::class.java) { a.setReaders("s/", emptyList(), off = true) }
        assertEquals("" to false, a.privateHash to a.secretive)
        a.learn(reader.member, reader.public)
        a.setReaders("s/", listOf(reader.member.take(8), a.self.member))
        val value = a.sealValue("s/x", "v")
        val again = open()
        assertEquals(a.privateHash, again.privateHash)
        assertEquals("v", again.openValue("s/x", value))
        assertEquals("its key was forgotten", listOf(reader.member), again.setReaders("t/", listOf(reader.member)).readers)

        // One that cannot be saved was not made.
        val hash = again.privateHash
        file.parentFile!!.deleteRecursively()
        file.parentFile!!.writeText("in the way")
        for (prefix in listOf("new", "s/")) assertThrows(Exception::class.java) { again.setReaders(prefix, emptyList()) }
        assertEquals(hash to "v", again.privateHash to again.openValue("s/x", value))
        assertFalse(again.isPrivate("new"))

        // What a node cannot read is left as it is, and nobody else makes a rule.
        val other = MemberList(cluster = "c", admins = listOf(a.self.member))
        assertThrows(IllegalStateException::class.java) { other.setReaders("s/", emptyList()) }
        val stranger = MemberList(cluster = "c", admins = listOf(SELF)).also { it.setReaders("s/", emptyList()) }
        assertFalse(other.mergePrivate(stranger.sortedPrivate()))
        assertTrue(other.mergePrivate(a.sortedPrivate()))
        assertFalse(other.mergePrivate(a.sortedPrivate()))
        assertEquals(value to null, other.sealValue("s/x", value) to other.openValue("s/x", value))
        assertFalse(MemberList(cluster = "c").mergePrivate(a.sortedPrivate()))
        repeat(9) { stranger.setReaders("s/", emptyList()) }
        assertFalse("not even one that looks newer", other.mergePrivate(stranger.sortedPrivate()))
        // Encrypted with a key that was replaced, a value is encrypted anew when it is written.
        stranger.decide(reader.member, Role.READER)
        stranger.learn(reader.member, reader.public)
        stranger.setReaders("s/", listOf(reader.member))
        val before = stranger.sealValue("s/x", "v")
        stranger.setReaders("s/", emptyList())
        assertFalse(stranger.sealedRight("s/x", before))
        assertTrue(stranger.sealedRight("s/x", stranger.sealValue("s/x", before)))
    }

    @Test
    fun `private rules are offered to whoever has others, but not for ever to a version without them`() {
        val a = MemberList(cluster = "c", admins = listOf(SELF))
        a.setReaders("x", emptyList())
        assertNull(a.offer("old", Hello(members = a.hash, caps = listOf(CAP_RULES))))
        assertNull(a.offer("same", Hello(members = a.hash, privates = a.privateHash, caps = listOf(CAP_RULES, CAP_PRIVATE))))
        assertEquals(1, a.offer("x", Hello(members = a.hash, caps = listOf(CAP_RULES, CAP_PRIVATE)))!!.privates.size)
    }

    @Test
    fun `readers are read as a person says them`() {
        assertEquals(emptyList<String>() to false, PrivateValues.parseReaders(listOf("Admins")))
        assertEquals(emptyList<String>() to true, PrivateValues.parseReaders(listOf("off")))
        assertEquals(listOf("a", "off") to false, PrivateValues.parseReaders(listOf("a", "off")))
        assertNull(PrivateValues.parseReaders(emptyList()))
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

    private fun titles(n: NodeEngine) = healthChecks(n.diagnostics(), System.currentTimeMillis()).joinToString { it.title }

    private fun NodeEngine.stored(key: String) = store.updatesFor(listOf(key)).single().value
    private fun NodeEngine.shown(key: String) = store.entry(key)?.let { it.value to it.secrecy }
    private val locked = "" to Secrecy.LOCKED
    private fun open(value: String) = value to Secrecy.OPEN

    @Test
    fun `only readers read a private value`() {
        val (admin, b, c) = managed()
        c.set("secret/old", "written before", 3600)
        c.increment("secret/n", 1)
        until("the writes") { admin.store.entry("secret/old") != null && admin.store.entry("secret/n") != null }
        val before = admin.store.entry("secret/old")!!
        val report = admin.setReaders("secret/", listOf(b.id))
        assertEquals(Triple(1, 1, 0), Triple(report.rewritten, report.typed, report.failed))
        until("the encrypted value") { b.shown("secret/old") == open("written before") && c.shown("secret/old") == locked }
        assertEquals(before.expiresAt, admin.store.entry("secret/old")!!.expiresAt)

        // Somebody who cannot read may still write.
        for (v in listOf("from c", "", valueOf(bytes("ff00")))) {
            assertTrue(privateKeyOf(c.set("secret/new", v)!!.value).isNotEmpty())
            until("c's write") { b.shown("secret/new") == open(v) }
            assertEquals(locked, c.shown("secret/new"))
        }
        c.set("open", "x")
        assertEquals("x" to Secrecy.NONE, c.shown("open"))
        // Nothing shows it by another way.
        assertTrue(c.history("secret/new").size >= 3 && c.history("secret/new").all { it.value == Entry.LOCKED_VALUE })
        assertEquals("from c", b.history("secret/new").first().value)
        assertFalse(Regex("written before|from c").containsMatchIn(c.export()))
        for (line in b.activity.value + c.activity.value) assertFalse(line, "rezoagwe:private" in line || "from c" in line)
        c.submit("/get secret/new")
        until("the answer") { c.chat.value.last().text.endsWith(Entry.LOCKED_VALUE) }
        assertEquals(
            List(3) { Refusal.PRIVATE_TYPED },
            listOf(b.increment("secret/n", 1), b.addElement("secret/s", "x"), b.setField("secret/m", "f", "v")).map { it.refusal },
        )
        assertThrows(IllegalStateException::class.java) { b.setReaders("x", emptyList()) }
        val said = c.signature("secret/new")!!.describe()
        assertTrue(said, Regex("Only \"bob\" \\(\\w+\\) and administrators can read its values").containsMatchIn(said))
        until("one store") { sameTree(admin, b, c) }
        assertEquals(Refusal.NOT_REPRESENTABLE, c.admit("secret/x", "\ud800"))
        assertNull(c.set("secret/x", "\ud800"))
        until("the list on screen") { c.membersFlow.value.privates.map { it.prefix to it.readable } == listOf("secret/" to false) }
    }

    @Test
    fun `changing who reads`() {
        val (admin, b, c) = managed()
        admin.setReaders("secret/", listOf(b.id))
        until("the rule") { b.members.secretive && c.members.secretive }
        b.set("secret/a", "one")
        until("the write") { admin.shown("secret/a") == open("one") && c.shown("secret/a") == locked }
        val first = admin.members.privateFor("secret/a")!!.public
        assertEquals(0, admin.setReaders("secret/", listOf(b.id, c.id)).rewritten)
        until("c to read") { c.shown("secret/a") == open("one") }
        assertEquals("a new reader needs no new key", first, admin.members.privateFor("secret/a")!!.public)

        // One that is a reader no more has the old key, so there is a new one.
        assertEquals(1, admin.setReaders("secret/", listOf(c.id)).rewritten)
        until("b not to read") { b.shown("secret/a") == locked && c.shown("secret/a") == open("one") }
        assertTrue(first != admin.members.privateFor("secret/a")!!.public)

        // Removing a member takes them out of the readers.
        val second = admin.members.privateFor("secret/a")!!.public
        admin.setMember(c.id, Role.REMOVED)
        admin.members.privateFor("secret/a")!!.let { assertEquals(emptyList<String>() to false, it.readers to (it.public == second)) }
        assertEquals(open("one"), admin.shown("secret/a"))
        assertTrue(privateKeyOf(admin.stored("secret/a")) == admin.members.privateFor("secret/a")!!.keyId())

        assertEquals(1, admin.setReaders("secret/", emptyList(), off = true).rewritten)
        until("the plain value") { b.shown("secret/a") == "one" to Secrecy.NONE }
        assertEquals("", b.members.privateFor("secret/a")?.prefix.orEmpty())
        admin.setReaders("secret/", emptyList(), off = true) // again, for what came in since
        assertThrows(IllegalArgumentException::class.java) { admin.setReaders("other/", emptyList(), off = true) }
    }

    @Test
    fun `the longest private prefix holds, alone`() {
        val (admin, b, c) = managed()
        admin.set("s/in/x", "v")
        admin.setReaders("s/", listOf(b.id))
        assertEquals(1, admin.setReaders("s/in/", listOf(c.id)).rewritten)
        until("c alone to read") { b.shown("s/in/x") == locked && c.shown("s/in/x") == open("v") }
        assertEquals(1, admin.setReaders("s/in/", emptyList(), off = true).rewritten)
        until("b alone to read") { b.shown("s/in/x") == open("v") && c.shown("s/in/x") == locked }
    }

    @Test
    fun `a plain value under a private prefix is reported and put right`() {
        val (admin, b, c) = managed()
        admin.setReaders("secret/", listOf(b.id))
        until("the rule") { c.members.secretive }
        c.store.privacy = null // as a version that does not know this
        c.set("secret/a", "plain")
        until("the write") { admin.store["secret/a"] == "plain" }
        assertEquals(listOf("secret/a") to emptyList<String>(), admin.diagnostics().let { it.exposed to it.unprivate })
        assertTrue(titles(admin), "1 value(s) should be private and are not" in titles(admin))
        admin.peerCaps[c.addr] = admin.peerCaps.getValue(c.addr) - CAP_PRIVATE
        assertTrue(titles(admin), "1 member(s) do not encrypt private values" in titles(admin))
        assertEquals(1, admin.setReaders("secret/", listOf(b.id)).rewritten)
        assertTrue(admin.diagnostics().exposed.isEmpty())
    }

    @Test
    fun `restoring private values`() {
        val (admin, b) = managed()
        admin.set("secret/a", "plain once")
        val old = admin.export()
        admin.setReaders("secret/", listOf(b.id))
        fun preview(data: String) = Restore.preview(admin, data, deleteMissing = false, allowCrossCluster = false).items
        assertTrue("the same value differs", preview(old).isEmpty())
        val backup = admin.export()
        assertFalse("plain once" in backup)
        for (data in listOf(old, backup)) {
            admin.set("secret/a", "changed")
            val item = preview(data).single()
            assertEquals("changed" to "plain once", Restore.describe(item.shownCurrent) to Restore.describe(item.shownDesired))
            assertEquals(RestoreStatus.WRITTEN, admin.restore(item, 0).status)
            assertTrue("restored in plain", privateKeyOf(admin.stored("secret/a")).isNotEmpty())
            until("the restored value") { b.shown("secret/a") == open("plain once") }
        }
    }

    @Test
    fun `a node reports what others do, and never a value`() {
        val (admin, b) = managed()
        fun heard(n: NodeEngine) = CopyOnWriteArrayList<Notice>().also { list ->
            scope.launch(start = CoroutineStart.UNDISPATCHED) { n.notices.collect { list += it } }
        }
        val atAdmin = heard(admin)
        val atB = heard(b)
        admin.set("lamp", "on")
        until("the write") { b.store["lamp"] == "on" }
        b.set("door", "shut")
        until("b's write") { admin.store["door"] == "shut" }
        b.delete("door")
        until("the delete") { admin.store["door"] == null }
        b.sendDirect(admin.addr, "psst")
        until("three notices") { atAdmin.size == 3 }
        assertEquals(
            listOf(Notice.Key("door", false, "bob"), Notice.Key("door", true, "bob"), Notice.Message(b.addr, "bob", "psst")),
            atAdmin.toList(),
        )
        assertEquals(listOf<Notice>(Notice.Key("lamp", false, "admin")), atB.toList())
        val d = node("dave", admin.id)
        greet(admin, d)
        greet(b, d)
        until("the request") { atAdmin.size > 3 }
        assertEquals(listOf<Notice>(Notice.Join("dave", d.id)), atAdmin.drop(3))
        assertEquals("it could not approve anybody", 1, atB.size)
    }
}
