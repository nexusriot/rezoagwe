package com.nexusriot.rezoagwe

import com.nexusriot.rezoagwe.core.KvStore
import com.nexusriot.rezoagwe.core.Limits
import com.nexusriot.rezoagwe.core.NodeConfig
import com.nexusriot.rezoagwe.core.NodeEngine
import com.nexusriot.rezoagwe.core.Refusal
import com.nexusriot.rezoagwe.core.Settings
import com.nexusriot.rezoagwe.core.WriteOptions
import com.nexusriot.rezoagwe.proto.Digest
import com.nexusriot.rezoagwe.proto.KVAction
import com.nexusriot.rezoagwe.proto.KVUpdate
import com.nexusriot.rezoagwe.proto.Typed
import com.nexusriot.rezoagwe.proto.Version
import java.io.File
import java.nio.file.Files
import kotlin.random.Random
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.SupervisorJob
import kotlinx.coroutines.cancel
import org.junit.After
import org.junit.Assert.assertEquals
import org.junit.Assert.assertNotNull
import org.junit.Assert.assertNull
import org.junit.Assert.assertTrue
import org.junit.Assert.fail
import org.junit.Test

/** Counters and sets, tree comparison, state sync from several peers, save retries and storage limits. */
class FeaturesTest {
    private val scope = CoroutineScope(SupervisorJob() + Dispatchers.IO)
    private val nodes = ArrayList<NodeEngine>()

    @After
    fun tearDown() {
        nodes.forEach { it.stop() }
        scope.cancel()
    }

    private fun idle(config: NodeConfig = NodeConfig(), file: File? = null) = NodeEngine(config, file, scope)

    /** A running node whose own timers never fire during a test. */
    private fun node(): NodeEngine {
        val hour = 3_600_000L
        val port = freePort()
        val e = idle(
            NodeConfig(
                advertiseHost = "127.0.0.1", port = port, nick = "n$port", psk = "k", cluster = "test",
                gossipIntervalMs = hour, heartbeatIntervalMs = hour, evictThresholdMs = hour, sweepIntervalMs = hour,
            ),
        )
        e.start()
        e.awaitJoined()
        nodes += e
        return e
    }

    private fun until(what: String, check: () -> Boolean) {
        repeat(250) {
            if (check()) return
            Thread.sleep(20)
        }
        fail("timed out waiting for $what")
    }

    private fun link(a: NodeEngine, b: NodeEngine) {
        a.addPeer(b.addr)
        b.addPeer(a.addr)
        a.setLimits(Limits()) // says hello, which is what announces the tree
        b.setLimits(Limits())
        until("the greetings") { a.previewLimits(Limits()).unknown.isEmpty() && b.previewLimits(Limits()).unknown.isEmpty() }
    }

    private fun same(a: NodeEngine, b: NodeEngine) = a.store.treeNode("") == b.store.treeNode("")

    private fun converge(a: NodeEngine, b: NodeEngine) {
        for (i in 0 until 80) {
            if (same(a, b)) return
            a.antiEntropyRound(b.addr)
            Thread.sleep(50)
        }
        assertTrue("the stores never converged", same(a, b))
    }

    // ---- typed values ---------------------------------------------------

    @Test
    fun `counters and sets changed on several replicas converge whatever the delivery order`() {
        val rnd = Random(7) // fixed: a failure has to be reproducible
        repeat(60) { round ->
            val stores = listOf("a", "b", "c").map { id -> KvStore(id) { 1000 } }
            val log = ArrayList<KVUpdate>()
            repeat(25) {
                val kv = stores[rnd.nextInt(3)]
                val key = listOf("x", "y")[rnd.nextInt(2)]
                val update = when (rnd.nextInt(6)) {
                    0 -> kv.remove(key)
                    1 -> kv.write(key, "v${rnd.nextInt(3)}")
                    2 -> kv.increment(key, rnd.nextLong(9) - 4).update
                    3 -> kv.removeElement(key, "e${rnd.nextInt(3)}").update
                    else -> kv.addElement(key, "e${rnd.nextInt(3)}").update
                }
                update?.let { log += it }
                if (log.isNotEmpty()) stores[rnd.nextInt(3)].apply(log[rnd.nextInt(log.size)])
            }
            for (kv in stores) (log + log).shuffled(rnd).forEach { kv.apply(it) }
            for (kv in stores.drop(1)) {
                assertEquals("round $round", stores[0].updates(), kv.updates())
                assertEquals("round $round", stores[0].treeNode(""), kv.treeNode(""))
            }
        }
    }

    @Test
    fun `increments made on two nodes at once both count`() {
        val a = node()
        val b = node()
        link(a, b)
        a.store.increment("hits", 2)
        b.store.increment("hits", 5)
        converge(a, b)
        assertEquals("7", a.store["hits"])
        assertEquals("7", b.store["hits"])
    }

    @Test
    fun `an operation reaches a peer without waiting for a repair`() {
        val a = node()
        val b = node()
        link(a, b)
        a.increment("hits", 2)
        a.addElement("tags", "x")
        until("both operations") { b.store["hits"] == "2" && b.store["tags"] == """["x"]""" }
    }

    @Test
    fun `a plain write over a counter is refused, and a delete makes way for one`() {
        val e = idle()
        e.increment("k", 1)
        assertNull(e.set("k", "v"))
        assertEquals(Refusal.WRONG_TYPE, e.admit("k", "v"))
        assertEquals(Refusal.WRONG_TYPE, e.addElement("k", "x").refusal)
        assertEquals("1", e.store["k"])
        e.delete("k")
        assertNotNull(e.set("k", "v"))
        assertEquals("v", e.store["k"])
    }

    @Test
    fun `the chat commands for counters and sets answer as the other nodes do`() {
        val e = idle()
        listOf(
            "/incr hits", "/incr hits -3", "/incr hits x", "/sadd tags one two", "/srem tags one two",
            "/srem none x", "/incr tags", "/set tags x",
        ).forEach(e::submit)
        assertEquals(
            listOf(
                "hits = 1", "hits = -2", "usage: /incr <key> [amount]", """tags = ["one two"]""", "tags = []",
                "none is not set", "tags was not changed: it holds a value of another type; delete it first",
                "tags was not set: it holds a value of another type; delete it first",
            ),
            e.chat.value.map { it.text }.takeLast(8),
        )
    }

    @Test
    fun `export, seed and restore keep a typed value typed`() {
        val a = idle()
        a.increment("hits", 2)
        val dump = a.export()
        a.increment("hits", 5)
        assertEquals(1, a.import(dump, asLocalWrites = true))
        assertEquals("seeding means the file wins", "2", a.store["hits"])
        a.increment("hits", 1)
        assertEquals("3", a.store["hits"])

        val b = idle()
        assertEquals(1, b.import(dump, asLocalWrites = false))
        assertEquals(Typed.COUNTER, b.store.entry("hits")!!.type)
    }

    @Test
    fun `seeding replaces a counter by the plain value in the file, expiry included`() {
        val e = idle()
        e.increment("k", 1)
        val at = System.currentTimeMillis() / 1000 + 500
        val file = """{"entries":[{"action":"set","key":"k","value":"v","version":{"counter":1,"node":"x"},"expires_at":$at}]}"""
        assertEquals(1, e.import(file, asLocalWrites = true))
        assertEquals("v", e.store["k"])
        assertEquals(at, e.store.entry("k")!!.expiresAt)
    }

    @Test
    fun `a state that is not canonical is normalised, and a broken one is refused`() {
        val kv = KvStore("n")
        fun u(value: String, counter: Long) =
            KVUpdate(action = KVAction.SET, key = "c", value = value, version = Version(counter, "x"), type = Typed.COUNTER)
        assertTrue(kv.apply(u("""[[ "b",1,0 ],["a",1,0]]""", 1)))
        assertEquals("""[["a",1,0],["b",1,0]]""", kv.updates()[0].value)
        val nested = "[".repeat(100_000)
        for (broken in listOf("""[["a",1.0,0]]""", """[["a",1e3,0]]""", """[["a",01,0]]""", """[["a",-1,0]]""", "{}", "null",
            """[["\ud800",1,0]]""", "[[a,1,0]]", "[]]", "[", nested)) {
            assertEquals(broken.take(40), Refusal.BAD_TYPED_STATE, kv.applyWithReason(u(broken, 9)).refusal)
        }
        assertEquals("a refused update moved the clock", 1L, kv.snapshotState().first)
    }

    // ---- the tree -------------------------------------------------------

    @Test
    fun `one tree round repairs a few differences in a large store`() {
        val a = node()
        val b = node()
        link(a, b)
        repeat(3000) { b.store.apply(a.store.write("k$it", "v")!!) }
        a.store.write("k7", "newer here")
        b.store.write("k2999", "newer there")
        a.store.remove("k1234")
        b.store.write("only there", "x")
        converge(a, b)
        val pushed = a.metrics.aePushed.get() + b.metrics.aePushed.get()
        assertTrue("$pushed entries pushed for four differences", pushed <= 16)
        val (below, leaves) = b.store.compareTree(listOf(a.store.treeNode("")!!), 512, 1024)
        assertTrue(below.isEmpty() && leaves.isEmpty())
    }

    @Test
    fun `tree rounds fill an empty store`() {
        val a = node()
        val b = node()
        link(a, b)
        repeat(1500) { b.store.write("k$it", "v") }
        converge(a, b)
        assertEquals(1500, a.store.size())
    }

    @Test
    fun `the maintained tree is the tree a fresh build gives`() {
        var now = 1000L
        val kv = KvStore("n") { now }
        kv.treeNode("")
        repeat(300) { kv.write("k${it % 90}", "v$it", WriteOptions(expiresAt = if (it % 7 == 0) 1500 else 0)) }
        for (i in 0 until 90 step 4) kv.remove("k$i")
        kv.increment("c", 3)
        now = 5000
        assertTrue(kv.sweepExpired() > 0)
        now = 9000
        assertTrue(kv.gcTombstones(1000) > 0)
        val fresh = KvStore("n")
        kv.snapshotState().let { (clock, entries) -> fresh.loadState(clock, entries) }
        for (prefix in listOf("", "0", "a", "3f", "c01")) assertEquals(fresh.treeNode(prefix), kv.treeNode(prefix))
        assertNull(kv.treeNode("zz"))
        assertNull(kv.treeNode("0000"))
    }

    @Test
    fun `the exchange for older peers leaves typed keys out`() {
        val kv = KvStore("n")
        kv.write("plain", "v")
        kv.increment("hits", 1)
        assertEquals(listOf("plain"), kv.digest("", 10).entries.map { it.key })
        assertEquals(listOf("plain"), kv.reconcile(Digest(), 10, 10).push.map { it.key })
    }

    // ---- state sync -----------------------------------------------------

    @Test
    fun `a joiner merges the stores of several peers`() {
        val peers = listOf(node(), node())
        val joiner = node()
        peers.forEachIndexed { i, p -> p.store.write("from$i", "v") }
        peers[0].store.increment("hits", 3)
        peers.forEach { joiner.addPeer(it.addr) }
        joiner.requestStateFromPeers()
        until("both stores") { joiner.store.size() == 3 }
        assertEquals("3", joiner.store["hits"])
    }

    @Test
    fun `a joiner is sent only what it lacks`() {
        val a = node()
        val b = node()
        val joiner = node()
        repeat(3000) { b.store.apply(a.store.write("k$it", "v")!!) }
        joiner.addPeer(a.addr)
        joiner.addPeer(b.addr)
        joiner.requestStateFromPeers()
        until("the store") { same(a, joiner) }
        assertEquals("entries arrived twice", 0, joiner.metrics.kvRejectedStale.get())

        // Rejoining with a few differences costs the entries around them.
        b.store.write("k7", "newer")
        b.store.remove("k8")
        b.store.increment("hits", 2)
        joiner.requestStateFrom(b.addr)
        until("the differences") { same(b, joiner) }
        val again = joiner.metrics.kvRejectedStale.get()
        assertTrue("$again entries it already held", again <= 20)

        for (have in listOf("", "not base64!", "AAAA")) assertEquals(3001, b.store.updates(have).size)
        assertEquals(0, b.store.updates(joiner.store.treeSummary()).size)
    }

    // ---- counting after lost state ---------------------------------------

    private fun share(from: KvStore, to: KvStore) = from.updates().forEach { to.apply(it) }

    private fun stateFile() = File(Files.createTempDirectory("rezoagwe").toFile(), "node.json")

    @Test
    fun `increments made after a crash or an old state file still count`() {
        val file = stateFile()
        val peer = KvStore("peer")
        val first = idle(file = file)
        first.store.increment("hits", 3)
        first.stop()
        val backup = file.readBytes()

        // Crash: more was published than was saved, and nothing ran on the way out.
        val doomed = CoroutineScope(SupervisorJob())
        val crashed = NodeEngine(NodeConfig(), file, doomed)
        doomed.cancel()
        crashed.store.increment("hits", 4)
        share(crashed.store, peer)
        val second = idle(file = file)
        second.store.increment("hits", 2)
        share(second.store, peer)
        assertEquals("9", peer["hits"])

        // An older file put back over a clean shutdown.
        second.stop()
        file.writeBytes(backup)
        val third = idle(file = file)
        third.store.increment("hits", 1)
        share(third.store, peer)
        assertEquals("10", peer["hits"])
        third.stop()
    }

    @Test
    fun `a write made after lost state is newer than what was lost`() {
        val file = stateFile()
        val peer = KvStore("peer")
        idle(file = file).apply { store.write("k", "saved") }.stop()
        val doomed = CoroutineScope(SupervisorJob())
        val crashed = NodeEngine(NodeConfig(), file, doomed)
        doomed.cancel()
        crashed.store.write("k", "lost")
        crashed.store.write("other", "lost too")
        share(crashed.store, peer)

        // A restart that writes nothing must not make the next one look clean.
        idle(file = file).stop()
        assertTrue(!File(file.path + ".writer").exists())

        val e = idle(file = file)
        e.store.write("k", "after")
        share(e.store, peer)
        share(peer, e.store)
        for (s in listOf(e.store, peer)) assertEquals(listOf("after", "lost too"), listOf(s["k"], s["other"]))
        e.stop()
    }

    @Test
    fun `chat numbers and versions are not reused after lost state`() {
        val file = stateFile()
        val old = File(file.path + ".old")
        fun said(e: NodeEngine) = e.apply { sendChat("x") }.chat.value.last().seq
        idle(file = file).apply { assertEquals(1L, said(this)) }.stop()
        idle(file = file).apply { assertEquals("a clean restart goes on", 2L, said(this)) }.stop()
        file.copyTo(old)
        idle(file = file).apply { said(this) }.stop()

        // Only chat tells the copy from the current state: the clock is the same.
        val seen = List(2) {
            old.copyTo(file, overwrite = true)
            Thread.sleep(3) // no process restarts within one millisecond
            val e = idle(file = file)
            val got = said(e) to e.store.write("k", "v")!!.version.counter
            e.stop()
            got
        }
        assertTrue("$seen", seen[0].first > 3 && seen[0].first % 1024 == 1L)
        assertTrue("$seen", seen[1].first > seen[0].first && seen[1].second > seen[0].second)
        idle(file = file).apply { assertEquals("skips nothing", seen[1].first + 1, said(this)) }.stop()
    }

    @Test
    fun `a node shown a write it lost skips past the rest, once`() {
        val store = KvStore("n")
        val peer = KvStore("peer")
        val first = store.write("a", "1")!!
        peer.apply(first)
        peer.apply(store.write("b", "lost")!!)
        val back = KvStore("n")
        back.apply(first)
        peer.apply(back.write("b", "new")!!)
        assertEquals("new", peer["b"])
        val before = back.snapshotState().first
        back.apply(first.copy(version = Version(before + 10, "n")))
        assertEquals(before + 11, back.write("b", "newer")!!.version.counter)
    }

    @Test
    fun `a clean restart keeps the writer id`() {
        val file = stateFile()
        val writer = File(file.path + ".writer")
        var e = idle(file = file)
        e.store.addElement("tags", "x")
        val id = e.store.writerFile()!!.writer
        repeat(2) {
            e.stop()
            assertTrue(writer.exists())
            e = idle(file = file)
            assertTrue("still there while the node runs", !writer.exists())
            assertEquals(id, e.store.writerFile()?.writer)
            val before = e.store.snapshotState().first
            assertEquals("skips nothing", before + 1, e.store.write("k", "v$it")!!.version.counter)
        }
        e.stop()
    }

    @Test
    fun `a writer that finds its own numbers elsewhere starts again`() {
        val store = KvStore("n")
        store.setWriter("w", false)
        store.increment("hits", 3)
        val (clock, entries) = store.snapshotState()
        store.increment("hits", 4)
        val back = KvStore("n")
        back.loadState(clock, entries)
        back.setWriter("w", false)
        share(store, back)
        back.increment("hits", 2)
        assertTrue("still counting under the old id", back.writerFile()!!.writer != "w")
        share(back, store)
        assertEquals("9", store["hits"])
        val now = back.writerFile()?.writer
        share(store, back)
        assertEquals("its own state coming back is not a loss", now, back.writerFile()?.writer)
    }

    // ---- saving ---------------------------------------------------------

    @Test
    fun `a failed save is retried without another write`() {
        val dir = Files.createTempDirectory("rezoagwe-features").toFile()
        try {
            val blocker = File(dir, "state").apply { writeText("in the way") } // where the directory should be
            val file = File(blocker, "node.json")
            val e = idle(file = file)
            assertTrue(e.persistenceHealth().error.isNotEmpty())
            e.set("k", "kept")
            Thread.sleep(400) // past the debounce, so the write is owed too
            assertTrue(e.persistenceHealth().pending)
            assertTrue(blocker.delete())
            until("the retry to land") { !e.persistenceHealth().pending }
            assertEquals("", e.persistenceHealth().error)
            assertEquals("kept", idle(file = file).store["k"])
        } finally {
            dir.deleteRecursively()
        }
    }

    // ---- limits ---------------------------------------------------------

    @Test
    fun `storage limits are previewed, then applied to a running node without losing data`() {
        val e = node()
        val peer = node()
        link(e, peer)
        e.addPeer("127.0.0.1:1")
        e.set("large", "x".repeat(100))
        e.set("small", "x")
        val limits = Limits(maxValueBytes = 50, maxKeys = 2)
        val preview = e.previewLimits(limits)
        assertEquals(listOf("large" to 100), preview.exceeding.oversized)
        assertEquals(2, preview.exceeding.liveKeys)
        assertEquals("a preview must change nothing", Limits(), e.store.limits())
        val text = preview.describe()
        for (part in listOf("large (100 bytes)", "Nothing is deleted", "(value no limit, keys no limit)", "127.0.0.1:1")) {
            assertTrue("$part not in: $text", text.contains(part))
        }

        e.setLimits(limits)
        assertEquals("applying a limit dropped data", 100, e.store["large"]!!.length)
        assertEquals(Refusal.TOO_LARGE, e.admit("small", "x".repeat(51)))
        assertEquals(Refusal.TOO_MANY_KEYS, e.admit("third", "x"))
        until("the peer to hear of it") { peer.previewLimits(limits).differing.isEmpty() }
        assertEquals("", idle().previewLimits(limits).describe())
    }

    @Test
    fun `limits are part of the settings and a negative one is refused`() {
        val saved = Settings(maxValueBytes = 50, maxKeys = 2)
        assertEquals(Limits(50, 2), saved.toNodeConfig().limits)
        val typed = saved.copy(maxValueBytes = -1, maxKeys = -1)
        assertEquals(saved, typed.sanitized(saved))
        assertEquals(2, typed.refusals(saved).count { it.contains("must be a whole number") })
    }
}
