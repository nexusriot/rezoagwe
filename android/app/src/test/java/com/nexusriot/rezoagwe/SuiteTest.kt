package com.nexusriot.rezoagwe

import com.nexusriot.rezoagwe.core.ChatHistory
import com.nexusriot.rezoagwe.core.Confirmation
import com.nexusriot.rezoagwe.core.KeyIndex
import com.nexusriot.rezoagwe.core.KvStore
import com.nexusriot.rezoagwe.core.MemberList.Companion.SELF
import com.nexusriot.rezoagwe.core.NodeConfig
import com.nexusriot.rezoagwe.core.NodeEngine
import com.nexusriot.rezoagwe.core.PeerConfirmation
import com.nexusriot.rezoagwe.core.Profiles
import com.nexusriot.rezoagwe.core.Refusal
import com.nexusriot.rezoagwe.core.Settings
import com.nexusriot.rezoagwe.core.ValueFile
import com.nexusriot.rezoagwe.core.Vault
import com.nexusriot.rezoagwe.core.confirmFor
import com.nexusriot.rezoagwe.core.healthChecks
import com.nexusriot.rezoagwe.net.readFrame
import com.nexusriot.rezoagwe.net.writeFrame
import com.nexusriot.rezoagwe.proto.CAP_TREE
import com.nexusriot.rezoagwe.proto.ChatBacklog
import com.nexusriot.rezoagwe.proto.ChatEntry
import com.nexusriot.rezoagwe.proto.ChatKind
import com.nexusriot.rezoagwe.proto.ChatMessage
import com.nexusriot.rezoagwe.proto.Codec
import com.nexusriot.rezoagwe.proto.Confirm
import com.nexusriot.rezoagwe.proto.Confirmed
import com.nexusriot.rezoagwe.proto.Hello
import com.nexusriot.rezoagwe.proto.KVAction
import com.nexusriot.rezoagwe.proto.KVUpdate
import com.nexusriot.rezoagwe.proto.Kind
import com.nexusriot.rezoagwe.proto.LARGE_FILE_BYTES
import com.nexusriot.rezoagwe.proto.MAX_CHAT_HISTORY
import com.nexusriot.rezoagwe.proto.MAX_REPLICABLE_VALUE_BYTES
import com.nexusriot.rezoagwe.proto.Role
import com.nexusriot.rezoagwe.proto.StateRequest
import com.nexusriot.rezoagwe.proto.StateResponse
import com.nexusriot.rezoagwe.proto.Typed
import com.nexusriot.rezoagwe.proto.Version
import com.nexusriot.rezoagwe.proto.WireJson
import com.nexusriot.rezoagwe.proto.compareWireStrings
import com.nexusriot.rezoagwe.proto.valueBytes
import java.io.File
import java.io.InputStream
import java.net.ServerSocket
import java.net.Socket
import java.nio.file.Files
import java.util.concurrent.LinkedBlockingQueue
import java.util.concurrent.TimeUnit
import kotlin.concurrent.thread
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.SupervisorJob
import kotlinx.coroutines.cancel
import kotlinx.serialization.decodeFromString
import kotlinx.serialization.encodeToString
import org.junit.After
import org.junit.Assert.assertArrayEquals
import org.junit.Assert.assertEquals
import org.junit.Assert.assertFalse
import org.junit.Assert.assertNull
import org.junit.Assert.assertThrows
import org.junit.Assert.assertTrue
import org.junit.Assert.fail
import org.junit.Test

/**
 * Confirmed writes, maps, chat from others, transfers in parts and history: the
 * twin of Go's node/suite_test.go and the desktop client's suite.test.js.
 */
class SuiteTest {
    private val scope = CoroutineScope(SupervisorJob() + Dispatchers.IO)
    private val cleanup = ArrayList<() -> Unit>()

    @After
    fun tearDown() {
        cleanup.asReversed().forEach { runCatching(it) }
        scope.cancel()
    }

    private fun scratch(): File = Files.createTempDirectory("rezo-suite").toFile().also { cleanup += { it.deleteRecursively() } }

    private var made = 0

    private fun node(file: File? = null, change: NodeConfig.() -> NodeConfig = { this }): NodeEngine {
        val hour = 3_600_000L
        val config = NodeConfig(
            advertiseHost = "127.0.0.1", port = freePort(), nick = "n${++made}", psk = "k", cluster = "suite",
            gossipIntervalMs = hour, heartbeatIntervalMs = hour, evictThresholdMs = hour, sweepIntervalMs = hour,
        ).change()
        val n = NodeEngine(config, file, scope)
        n.start()
        cleanup += { n.stop() }
        n.awaitJoined()
        return n
    }

    private fun greet(vararg all: NodeEngine) {
        for (a in all) for (b in all) if (a !== b) a.addPeer(b.addr)
        repeat(3) {
            all.forEach { it.helloAllPeers() }
            Thread.sleep(50)
        }
    }

    private fun until(what: String, ms: Long = 5000, check: () -> Boolean) {
        val end = System.currentTimeMillis() + ms
        while (!check()) {
            if (System.currentTimeMillis() > end) fail("timed out waiting for $what")
            Thread.sleep(10)
        }
    }

    private fun line(i: Int, text: String = "said $i") = ChatEntry(ts = 100_000L + i, sender = "10.0.0.9:1", nick = "nine", text = text)
    private fun texts(lines: List<ChatEntry>) = lines.map { it.text }
    private fun NodeEngine.said() = texts(chat.value.filter { it.kind == ChatKind.MESSAGE })

    // ---- transfers ------------------------------------------------------

    @Test
    fun `a broken sync keeps what arrived, and the next one goes on from there`() {
        val a = node { copy(chatHistory = 5000) }
        val b = node { copy(chatHistory = 5000) }
        repeat(3500) { a.store.write("k/%05d".format(it), "value") }
        a.applyState(StateResponse(chat = List(2300) { line(it) }))
        a.system("a notice")

        // Between the two, and lets two parts through.
        val relay = ServerSocket(0)
        cleanup += { relay.close() }
        thread(isDaemon = true) {
            relay.accept().use { there ->
                Socket("127.0.0.1", a.config.port).use { here ->
                    writeFrame(here.getOutputStream(), readFrame(there.getInputStream()))
                    repeat(2) { writeFrame(there.getOutputStream(), readFrame(here.getInputStream())) }
                }
            }
        }
        b.requestStateFrom("127.0.0.1:${relay.localPort}")
        assertEquals("the two parts before the break", 2000, b.store.size())
        assertTrue(b.activity.value.joinToString("\n"), b.activity.value.any { "broke off after 2000 entries" in it })
        assertEquals("a broken sync counts as having all of the history", 0L, b.wantedSince())

        val stale = b.metrics.kvRejectedStale.get()
        b.requestStateFrom(a.addr)
        assertEquals(3500, b.store.size())
        assertTrue("entries were sent again", b.metrics.kvRejectedStale.get() - stale < 1000)
        val lines = b.chatPage(limit = 5000).lines
        assertEquals("and not the notice", 2300, lines.size)
        assertEquals("said 0", lines[0].text)
        assertTrue("the whole history would be asked for again", b.wantedSince() > 0)
    }

    @Test
    fun `a state request without parts gets one frame, and one with parts gets several`() {
        val a = node()
        repeat(2500) { a.store.write("k$it", "v") }
        val codec = Codec("k", "suite")
        for ((chunks, sizes) in listOf(false to listOf(2500), true to listOf(1000, 1000, 500))) {
            val got = Socket("127.0.0.1", a.config.port).use { s ->
                s.soTimeout = 5000
                writeFrame(s.getOutputStream(), codec.encode(Kind.STATE_REQUEST, StateRequest("127.0.0.1:1", chunks = chunks)))
                val out = ArrayList<StateResponse>()
                do out += WireJson.decodeFromString<StateResponse>(String(codec.decode(readFrame(s.getInputStream())).body)) while (out.last().more)
                assertEquals("something follows the last part", -1, s.getInputStream().read())
                out
            }
            assertEquals(sizes, got.map { it.kv.size })
        }
    }

    @Test
    fun `an empty part ends a sync, whatever it promises`() {
        val b = node()
        val codec = Codec("k", "suite")
        val liar = ServerSocket(0)
        cleanup += { liar.close() }
        thread(isDaemon = true) {
            liar.accept().use { s ->
                readFrame(s.getInputStream())
                runCatching { repeat(50) { writeFrame(s.getOutputStream(), codec.encode(Kind.STATE_RESPONSE, StateResponse(more = true))) } }
                Thread.sleep(500)
            }
        }
        var parts = 0
        b.requestStateFrom("127.0.0.1:${liar.localPort}") { parts++ }
        assertEquals(1, parts)
    }

    @Test
    fun `parts are bounded by bytes, and a typed value is held only with every part of it`() {
        val b = KvStore("b", nowSec = { 1000 })
        val keys = listOf("a", "b", "c")
        for (k in keys) b.write(k, "x".repeat(600))
        for ((bytes, want) in listOf(1500 to 2, 100 to 1, (1 shl 20) to 3)) {
            val (updates, next) = b.updatesFrom(keys, 0, 10, bytes)
            assertEquals("within $bytes bytes", want to want, updates.size to next)
        }
        b.increment("n", 1)
        val held = b.updatesFor(listOf("n")).single()
        assertEquals(KvStore.Holding.IT, b.holds(held))
        val other = held.copy(value = "[[\"a\",5,0]]")
        assertEquals("claims an increment that it does not have", KvStore.Holding.NOT, b.holds(other))
        b.apply(other)
        assertEquals(KvStore.Holding.IT, b.holds(other))
    }

    @Test
    fun `a store larger than a frame arrives`() {
        val a = node()
        val b = node()
        repeat(5) { a.store.write("big/$it", ('a' + it).toString().repeat(15 shl 20)) }
        b.requestStateFrom(a.addr)
        assertEquals(5, b.store.size())
        assertEquals(a.store["big/4"], b.store["big/4"])
    }

    @Test
    fun `the index forgets what is dropped, and takes it back`() {
        val x = KeyIndex(listOf("c", "a", "b"))
        assertEquals(listOf("a", "b", "c"), x.keys())
        x.drop("b"); x.put("d")
        assertEquals(listOf("a", "c", "d"), x.keys())
        x.drop("a"); x.put("a"); x.put("e"); x.drop("e")
        assertEquals(listOf("a", "c", "d"), x.keys())
    }

    @Test
    fun `the index of keys keeps up, whatever is written and removed`() {
        val kv = KvStore("self", nowSec = { 1000 })
        repeat(300) { kv.write("k%03d".format(it * 7 % 300), "v") }
        assertEquals(300, kv.keysBeyond().size)
        repeat(100) { kv.write("a$it", "v"); kv.remove("k%03d".format(it)) }
        kv.write("\uffff", "after"); kv.write("\ud83d\ude00", "last of all")
        assertEquals(kv.updates().map { it.key }.sortedWith(::compareWireStrings), kv.keysBeyond())
        assertEquals("\ud83d\ude00", kv.keysBeyond().last())
        assertEquals(302, kv.entries().size)
    }

    // ---- chat -----------------------------------------------------------

    @Test
    fun `a line is recovered from somebody else`() {
        for (gone in listOf(true, false)) {
            val (a, b, c) = List(3) { node() }
            greet(a, b, c)
            a.sendChat("first")
            until("the first line") { c.said() == listOf("first") }
            a.forgetPeer(c.addr)
            a.sendChat("missed by c")
            until("the second line") { b.said().size == 2 }
            if (!gone) repeat(600) { a.system("notice $it") } // more than it keeps
            a.addPeer(c.addr)
            a.helloAllPeers()
            until("the gap") { c.chatGapStats().any { it.outstanding == 1 } }
            if (gone) {
                a.stop()
                until("the goodbye") { c.peerList.value.none { it.addr == a.addr } }
            }
            for (i in 0 until 4) if (c.metrics.chatRecovered.get() == 0L) { c.pullChatGaps(); Thread.sleep(150) }
            assertEquals("author gone: $gone", listOf("first", "missed by c"), c.said())
            assertEquals(0, c.metrics.chatLost.get())
        }
    }

    @Test
    fun `a line nobody has is given up on, and counted`() {
        val a = node()
        val b = node()
        greet(a, b)
        a.forgetPeer(b.addr)
        repeat(2) { a.sendChat("gone $it") }
        repeat(600) { a.system("notice $it") }
        greet(a, b)
        until("the gap") { b.chatGapStats().any { it.outstanding == 2 } }
        repeat(3) { b.pullChatGaps(); Thread.sleep(150) }
        assertEquals(2, b.metrics.chatLost.get())
        assertEquals(0, b.chatGapStats().sumOf { it.outstanding })
    }

    @Test
    fun `a forged line is not taken from somebody else`() {
        val (a, b, c) = List(3) { node() }
        greet(a, b, c)
        a.sendChat("first")
        until("the first line") { c.said() == listOf("first") }
        val codec = Codec("k", "suite", identity = b.members.self, alwaysSign = true)
        fun send(kind: Byte, pkt: ByteArray) = assertTrue(b.sendPacket(c.addr, kind, pkt))
        send(Kind.HELLO, Codec("k", "suite", identity = a.members.self, alwaysSign = true).message(Kind.HELLO, Hello(from = a.addr, nick = "n", id = a.nodeId, chatSeq = 4)).proven)
        until("the gap") { c.chatGapStats().any { it.outstanding == 3 } }
        fun says(by: NodeEngine, text: String, seq: Long) =
            by.members.self.signChat(ChatMessage(sender = a.addr, nick = "n1", text = text, ts = 5, seq = seq, node = a.nodeId))
        val refused = c.metrics.chatUnsolicited.get()
        send(Kind.CHAT_BACKLOG, codec.message(Kind.CHAT_BACKLOG, ChatBacklog(from = b.addr, author = a.nodeId, messages = listOf(
            says(b, "forged", 2), says(a, "bare", 3).copy(key = "", sig = ""), says(a, "unasked", 9), says(a, "genuine", 4),
        ))).proven)
        until("the genuine line") { "genuine" in c.said() }
        assertEquals(listOf("genuine", "first"), c.said())
        assertEquals(3, c.metrics.chatUnsolicited.get() - refused)
    }

    @Test
    fun `history outlives the recent lines, in the clear and encrypted`() {
        for (key in listOf("", "storage key")) {
            val state = File(scratch(), "node.json")
            val file = ChatHistory.fileFor(state)
            fun open(keep: Int = 1000, vault: Vault = Vault(key), saved: List<ChatEntry> = emptyList()) =
                ChatHistory(file, keep, vault).also { assertEquals("", it.open(saved)) }
            var h = open()
            for (i in 0 until 1100) {
                h.add(line(i))
                if (i % 300 == 0) h.save()
            }
            h.insert(line(1050, "found again"))
            h.save()
            assertEquals(key.isEmpty(), "said 5" in file.readText())

            h = open(saved = listOf(line(1099), line(1100))) // the state is ahead by a line
            var all = h.filter { true }
            assertEquals(1000, all.size)
            assertEquals(listOf("said 1098", "said 1099", "said 1100"), texts(all).takeLast(3))
            assertEquals(1, all.count { it.text == "found again" })
            assertTrue(h.owed)
            for (i in 1101 until 1400) h.add(line(i))
            h.save()
            assertEquals("the file was not cut back", 1000, file.readLines().size)
            if (key.isNotEmpty()) {
                assertTrue(Profiles.opens(state.parentFile!!, Vault(older = listOf(key))))
                assertFalse(Profiles.opens(state.parentFile!!, Vault(older = listOf("another"))))
                assertTrue("left encrypted after that was turned off", open(vault = Vault(older = listOf(key))).owed)
            }
            all = open(keep = 100).filter { true }
            assertFalse("kept although it should not be", file.exists())
            assertEquals(0, all.size)
        }
    }

    @Test
    fun `a damaged history is kept, and the rest of it read`() {
        val dir = scratch()
        val file = File(dir, "node.json.chat")
        ChatHistory(file, 1000).apply { open(emptyList()); repeat(5) { add(line(it)) }; save() }
        val data = file.readLines().toMutableList()
        data[2] = "{\"ts\": oops"
        file.writeText(data.joinToString("\n", postfix = "\n") + "{\"cut off")
        val n = NodeEngine(NodeConfig(chatHistory = 1000), File(dir, "node.json"), scope)
        assertEquals(listOf("said 0", "said 1", "said 3", "said 4"), texts(n.chatPage().lines))
        val d = n.diagnostics()
        assertTrue(d.chatError, "1 line(s) cannot be read; the file as it was is" in d.chatError)
        assertEquals("a chat line is not the whole store", "", d.loadError)
        assertTrue(healthChecks(d, System.currentTimeMillis()).any { it.title == "Some older chat could not be read" })
        assertTrue("oops" in dir.listFiles()!!.single { ".corrupt-" in it.name }.readText())
        n.flushPersistence()
        assertEquals(4, file.readLines().size)
    }

    @Test
    fun `chat pages hold still while lines arrive, also when the same was said twice`() {
        val h = ChatHistory(keep = 1000)
        val wanted = (0..10) + listOf(10, 10) + (11..19)
        h.open(wanted.map { line(it) })
        val all = ArrayList<String>()
        var before = ""
        var n = 0
        do {
            val page = h.page(before, limit = 3)
            all.addAll(0, texts(page.lines))
            before = page.next
            h.add(line(100 + n++))
            h.insert(line(19, "late"))
        } while (before.isNotEmpty())
        assertEquals(wanted.map { "said $it" }, all)
        assertEquals(List(3) { "said 10" }, texts(h.page(query = "SAID 10", limit = 50).lines).take(3))
        for (bad in listOf("nonsense", "1.2", "99999999999999999999.ab.0")) assertThrows(IllegalArgumentException::class.java) { h.page(bad) }
    }

    @Test
    fun `a node keeps its history over a restart, and answers search from it`() {
        val file = File(scratch(), "node.json")
        val a = node(file) { copy(chatHistory = 2000) }
        repeat(700) { a.sendChat("line $it") }
        assertEquals("the screen is only given the recent ones", 500, a.chat.value.size)
        a.stop()
        val again = node(file) { copy(chatHistory = 2000) }
        assertEquals(700, again.chatPage(query = "line", limit = 1000).lines.size)
        again.submit("/search line 7")
        assertEquals(
            listOf("lines with \"line 7\":") + listOf(7, 70, 71, 72, 73, 74, 75, 76, 77, 78, 79).map { "line $it" },
            texts(again.chat.value).takeLast(12).map { it.replace(Regex("^.*> "), "") },
        )
        again.submit("/confirm nothing")
        until("the answer") { again.chat.value.last().text == "nothing is not set" }
    }

    // ---- confirmed writes -----------------------------------------------

    private fun NodeEngine.saved(key: String, copies: Int = 0, synced: Boolean = false, ms: Long = 5000): Confirmation = confirm(key, copies, synced, ms)!!

    @Test
    fun `a confirmed write says who saved it, and what does not count`() {
        val dir = scratch()
        val a = node(File(dir, "a.json"))
        val b = node(File(dir, "b.json")) { copy(durability = "journal-sync") }
        val c = node(File(dir, "c.json"))
        val d = node()
        greet(a, b, c, d)
        a.set("k", "v")
        val two = a.saved("k", copies = 2)
        assertEquals(true to 2, two.ok to two.confirmed)

        val all = a.saved("k")
        assertTrue("c said that it saved the value and did not", "\"v\"" in File(dir, "c.json").readText())
        assertEquals(false to 2, all.ok to all.confirmed)
        val states = all.peers.associate { it.addr to it.state }
        assertEquals(listOf(Confirmed.SYNCED, Confirmed.SAVED, Confirmed.MEMORY), listOf(b, c, d).map { states[it.addr] })
        val synced = a.saved("k", copies = 2, synced = true)
        assertEquals("a copy that is not synced counted", false to 1, synced.ok to synced.confirmed)
        assertTrue(a.saved("k", copies = 1, synced = true).ok)

        // Another node has a newer value than the one to be confirmed.
        val old = a.store.updatesFor(listOf("k"))
        b.forgetPeer(a.addr)
        repeat(3) { b.set("k", "newer $it") }
        val gone = NodeEngine(NodeConfig(port = freePort(), advertiseHost = "127.0.0.1", psk = "k", cluster = "suite"), null, scope)
        gone.start(); cleanup += { gone.stop() }
        gone.awaitJoined()
        gone.store.apply(old.single())
        gone.addPeer(b.addr)
        val lost = gone.saved("k", copies = 1, ms = 2000)
        assertEquals(false to true, lost.ok to lost.superseded)

        // A counter that others added to meanwhile still holds this one's part.
        for (n in listOf(a, b, c)) n.increment("n", 2)
        assertTrue(a.saved("n", copies = 2).ok)
        a.delete("k")
        assertTrue("a delete", a.saved("k", copies = 1).ok)

        for (n in listOf(b, c, d)) n.stop()
        a.addPeer(b.addr)
        a.set("alone", "v")
        val started = System.nanoTime()
        val none = a.saved("alone", copies = 1, ms = 300)
        assertEquals(false to 0, none.ok to none.confirmed)
        assertTrue("and not later than the time it was given", System.nanoTime() - started < 2_000_000_000)
        assertNull(a.confirm("no such key"))
    }

    @Test
    fun `only what is really there counts, and only once`() {
        val dir = scratch()
        val a = node()
        val b = node(File(dir, "b.json"))
        a.set("k", "v")
        assertFalse("confirmed by all of nobody", a.saved("k").ok)
        b.set("mine", "v")
        b.flushPersistence()
        File(dir, "b.json").copyTo(File(dir, "twin.json"))
        val twin = node(File(dir, "twin.json"))
        assertEquals(b.nodeId, twin.nodeId)
        greet(a, b, twin)
        val r = a.saved("k", copies = 2, ms = 2000)
        assertEquals("one node counted twice", false to 1, r.ok to r.confirmed)
        assertTrue(r.peers.toString(), r.peers.any { "the same node under another address" in it.reason })

        val other = KVUpdate(KVAction.SET, "colour", "blue", Version(7, "shared"))
        a.store.apply(other)
        for (n in listOf(b, twin)) n.store.apply(other.copy(value = "green"))
        val none = a.saved("colour", copies = 1, ms = 1000)
        assertEquals("another value was confirmed", 0, none.confirmed)
        assertTrue(none.peers.toString(), none.peers.any { "another value under the same version" in it.reason })
    }

    @Test
    fun `among members a node is who signed the answer, not who it says it is`() {
        val dir = scratch()
        val admin = node { copy(admins = listOf(SELF)) }
        val asMember: NodeConfig.() -> NodeConfig = { copy(admins = listOf(admin.members.self.member)) }
        val b = node(File(dir, "b.json"), asMember)
        greet(admin, b)
        admin.setMember(b.members.self.member, Role.WRITER)
        until("the list") { b.members.hash == admin.members.hash }
        b.flushPersistence()
        val renamed = "7".repeat(b.nodeId.length)
        for (f in dir.listFiles()!!.filter { it.name.startsWith("b.json") }) {
            File(dir, f.name.replace("b.json", "twin.json")).writeText(f.readText().replace(b.nodeId, renamed))
        }
        val twin = node(File(dir, "twin.json"), asMember)
        assertEquals(b.members.self.member to renamed, twin.members.self.member to twin.nodeId)
        greet(admin, b, twin)
        admin.set("k", "v")
        val r = admin.saved("k", copies = 2, ms = 1500)
        assertEquals(r.peers.toString(), false to 1, r.ok to r.confirmed)
    }

    @Test
    fun `a write is refused while the disk is full, and confirmed after`() {
        val dir = scratch()
        val a = node()
        val b = node(File(dir, "b.json"))
        greet(a, b)
        b.flushPersistence()
        val blocker = File(dir, "b.json.tmp").apply { assertTrue(mkdir()) }
        a.set("k", "v")
        val refused = a.saved("k", copies = 1)
        assertFalse(refused.ok)
        assertTrue(refused.peers[0].reason, "could not save it" in refused.peers[0].reason)
        assertTrue(blocker.delete())
        assertTrue(a.saved("k", copies = 1).ok)
    }

    @Test
    fun `only members that may write confirm, and a forged value is not taken that way`() {
        val admin = node { copy(admins = listOf(SELF)) }
        val (b, c) = List(2) { node { copy(admins = listOf(admin.members.self.member)) } }
        greet(admin, b, c)
        admin.setMember(b.members.self.member, Role.WRITER)
        admin.setMember(c.members.self.member, Role.READER)
        until("the list") { listOf(b, c).all { it.members.hash == admin.members.hash } }
        greet(admin, b, c)
        val u = admin.set("k", "v")!!
        val r = admin.saved("k", copies = 2, ms = 1500)
        assertTrue("read-only" in r.peers.single { it.addr == c.addr }.reason)
        assertEquals(Confirmed.MEMORY, r.peers.single { it.addr == b.addr }.state)

        // A reader passes on no value that b does not have, even a signed one.
        b.forgetPeer(admin.addr); admin.forgetPeer(b.addr)
        val fresh = admin.set("unseen", "v")!!
        assertNull(b.store["unseen"])
        assertTrue("sender is read-only" in b.confirmFor(Confirm(c.addr, fresh), c.members.self.member).reason)
        greet(admin, b)

        val forged = u.copy(value = "forged", version = Version(u.version.counter + 5, u.version.node))
        val frame = admin.roundTrip(b.addr, admin.confirmMessage(forged))!!
        val answer = WireJson.decodeFromString<Confirmed>(String(frame.body))
        assertEquals(Confirmed.REFUSED, answer.state)
        assertEquals("v", b.store["k"])
    }

    // ---- maps -----------------------------------------------------------

    @Test
    fun `a map keeps edits of different fields, and waits for peers that have none`() {
        val a = node()
        val b = node()
        greet(a, b)
        a.setField("m", "colour", "red")
        until("the map") { b.store["m"] == "{\"colour\":\"red\"}" }
        a.forgetPeer(b.addr); b.forgetPeer(a.addr)
        a.setField("m", "colour", "blue")
        b.setField("m", "10", "ten")
        b.setField("m", "9", "nine")
        b.removeField("m", "9")
        greet(a, b)
        a.requestStateFrom(b.addr); b.requestStateFrom(a.addr)
        for (n in listOf(a, b)) assertEquals("{\"10\":\"ten\",\"colour\":\"blue\"}", n.store["m"])
        assertEquals(listOf("10" to "ten", "colour" to "blue"), Typed.shown(a.store["m"]!!).toList())
        a.submit("/hset m note two words")
        a.submit("/hdel m colour")
        assertEquals("{\"10\":\"ten\",\"note\":\"two words\"}", a.store["m"])

        a.peerCaps[b.addr] = setOf(CAP_TREE)
        assertEquals(Refusal.NO_MAPS, a.setField("m", "x", "1").refusal)
        assertEquals(Refusal.NOT_REPRESENTABLE, b.setField("m", "\ud800", "1").refusal)
    }

    // ---- files and settings ---------------------------------------------

    @Test
    fun `a file becomes a value and comes back the same, and a large one has to be meant`() {
        for (bytes in listOf("a\r\nb\u00e9".toByteArray(), byteArrayOf(0, -1, 1, -128), ByteArray(0))) {
            assertArrayEquals(bytes, valueBytes(ValueFile.read("f", bytes.inputStream()).value()))
        }
        assertFalse(ValueFile("f", ByteArray(LARGE_FILE_BYTES - 1)).large)
        assertTrue(ValueFile("f", ByteArray(LARGE_FILE_BYTES)).large)
        val endless = object : InputStream() {
            override fun read() = 0
            override fun read(b: ByteArray) = b.size
        }
        assertThrows(IllegalArgumentException::class.java) { ValueFile.read("f", endless) }
        assertTrue(MAX_REPLICABLE_VALUE_BYTES > LARGE_FILE_BYTES)
        for ((key, name) in listOf("a/b.txt" to "b.txt", ".." to "value", "a/" to "value", "x:y\u0000" to "x_y_", ".ssh" to "ssh")) {
            assertEquals(name, ValueFile.nameFor(key))
        }
    }

    @Test
    fun `the screen says who saved a value, and never more than they did`() {
        val c = Confirmation("k", "1.a", 2, 1, ok = false, synced = false, superseded = false, peers = listOf(
            PeerConfirmation("h:2", "a", Confirmed.SAVED), PeerConfirmation("h:1", "", reason = "no answer in time"),
        ))
        assertEquals(listOf("Only 1 of 2 other node(s) saved it", "a: saved it", "h:1: no answer in time"), c.lines())
        assertTrue("only this one" in c.copy(wanted = 0, confirmed = 0, peers = emptyList()).lines()[0])
    }

    @Test
    fun `how much chat to keep is a whole number within bounds`() {
        assertEquals(5000, Settings().toNodeConfig().chatHistory)
        assertEquals(0, Settings(chatHistory = 0).sanitized().chatHistory)
        for (bad in listOf(-1, MAX_CHAT_HISTORY + 1)) {
            assertEquals(5000, Settings(chatHistory = bad).sanitized().chatHistory)
            assertEquals(1, Settings(chatHistory = bad).refusals().size)
        }
    }
}
