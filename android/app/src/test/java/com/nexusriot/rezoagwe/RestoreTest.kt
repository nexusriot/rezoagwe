package com.nexusriot.rezoagwe

import com.nexusriot.rezoagwe.core.Limits
import com.nexusriot.rezoagwe.core.NodeConfig
import com.nexusriot.rezoagwe.core.NodeEngine
import com.nexusriot.rezoagwe.core.Restore
import com.nexusriot.rezoagwe.core.RestoreChange
import com.nexusriot.rezoagwe.core.RestoreException
import com.nexusriot.rezoagwe.core.RestoreJob
import com.nexusriot.rezoagwe.core.RestoreProgress
import com.nexusriot.rezoagwe.core.RestoreSession
import com.nexusriot.rezoagwe.core.RestoreState
import com.nexusriot.rezoagwe.core.RestoreStatus
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.SupervisorJob
import kotlinx.coroutines.cancel
import org.junit.After
import org.junit.Assert.assertEquals
import org.junit.Assert.assertFalse
import org.junit.Assert.assertNotNull
import org.junit.Assert.assertNull
import org.junit.Assert.assertThrows
import org.junit.Assert.assertTrue
import org.junit.Assert.fail
import org.junit.Test

class RestoreTest {
    private val scope = CoroutineScope(SupervisorJob() + Dispatchers.Default)

    @After
    fun tearDown() = scope.cancel()

    private fun engine(limits: Limits = Limits()) = NodeEngine(NodeConfig(cluster = "home", limits = limits), null, scope)

    private fun entry(key: String, value: String = "s3cret", extra: String = "") =
        """{"action":"set","key":"$key","value":"$value","version":{"counter":1,"node":"x"}$extra}"""

    private fun backup(vararg entries: String, cluster: String = "home") =
        """{"node":"old:1","cluster":"$cluster","entries":[${entries.joinToString(",")}]}"""

    private fun many(n: Int) = backup(*Array(n) { entry("k%05d".format(it)) })

    private fun NodeEngine.valueOf(key: String) = restorableForTest()[key]

    /** Reads the store through the export, which is what a user could check. */
    private fun NodeEngine.restorableForTest() = exportFile().entries.filter { !it.deleted }.associate { it.key to it.value }

    private fun open(node: NodeEngine, data: String, deleteMissing: Boolean = false) =
        RestoreSession(scope).also { it.open(node, deleteMissing, false) { data.toByteArray() } }

    private fun until(what: String, check: () -> Boolean) {
        val end = System.currentTimeMillis() + 20_000
        while (!check()) {
            if (System.currentTimeMillis() > end) fail("timed out waiting for $what")
            Thread.sleep(1)
        }
    }

    private fun finish(job: RestoreJob): RestoreProgress {
        until("the job") { !job.progress.value.running }
        return job.progress.value
    }

    @Test
    fun `a preview compares without writing`() {
        val node = engine()
        node.set("old", "current")
        node.set("same", "s3cret")
        node.set("extra", "local")
        val data = backup(entry("old"), entry("same"), entry("new"), entry("gone", extra = ""","expires_at":5"""))
        assertEquals(
            listOf("gone" to RestoreChange.DELETE, "new" to RestoreChange.ADD, "old" to RestoreChange.OVERWRITE),
            Restore.preview(node, data, deleteMissing = false, allowCrossCluster = false).items.map { it.key to it.change },
        )
        val all = Restore.preview(node, data, deleteMissing = true, allowCrossCluster = false)
        assertEquals(RestoreChange.DELETE, all.items.single { it.key == "extra" }.change)
        assertEquals(mapOf("old" to "current", "same" to "s3cret", "extra" to "local"), node.restorableForTest())
    }

    @Test
    fun `a file that is not a usable backup is refused`() {
        val node = engine()
        for ((name, data) in mapOf(
            "not json" to "hello",
            "no entries" to """{"cluster":"home"}""",
            "another cluster" to backup(cluster = "work"),
            "a key twice" to backup(entry("a"), entry("a")),
            "an unknown action" to backup(entry("a").replace("set", "merge")),
            "a negative expiry" to backup(entry("a", extra = ""","expires_at":-1""")),
            "a broken counter" to backup(entry("a", extra = ""","type":"counter"""")),
        )) {
            assertThrows(name, RestoreException::class.java) { Restore.preview(node, data, false, false) }
        }
        Restore.preview(node, backup(cluster = "work"), deleteMissing = false, allowCrossCluster = true)
    }

    @Test
    fun `only chosen keys are written, and a concurrent change is kept`() {
        val node = engine()
        node.set("old", "current")
        val session = open(node, backup(entry("old"), entry("new"), entry("left")))
        session.choose("old", true)
        session.choose("new", true)
        session.choose("left", true)
        session.choose("left", false)
        node.set("new", "concurrent")
        val job = session.start(node)!!
        val p = finish(job)
        assertEquals(RestoreState.DONE, p.state)
        assertEquals(listOf(2, 1, 1, 0), listOf(p.total, p.written, p.changed, p.refused))
        assertEquals(mapOf("old" to "s3cret", "new" to "concurrent"), node.restorableForTest())
        assertEquals(listOf("new"), job.outcomes(RestoreStatus.CHANGED).map { it.key })
        assertTrue(p.describe(), p.describe().endsWith("No peers were connected to compare with."))
        assertFalse("results hold values", job.results().contains("s3cret"))
        assertTrue(job.results().contains("\"status\":\"changed\""))
    }

    @Test
    fun `a deleted key that comes back, and one rewritten with the same value, both count as changed`() {
        val node = engine()
        node.set("a", "one")
        node.set("b", "two")
        node.delete("b")
        val session = open(node, backup(entry("a"), entry("b")))
        session.chooseAll(true)
        node.set("a", "one")
        node.set("b", "two")
        val p = finish(session.start(node)!!)
        assertEquals(2, p.changed)
        assertEquals("one", node.valueOf("a"))
    }

    @Test
    fun `cancelling reports exactly what was written`() {
        val node = engine()
        val session = open(node, many(5000))
        session.chooseAll(true)
        val job = session.start(node)!!
        assertNull("a second job started", session.start(node))
        assertThrows(RestoreException::class.java) { job.results() }
        until("a write") { job.progress.value.processed > 0 }
        session.clear()
        assertNotNull("a running job was forgotten", session.state.value.job)
        session.finishBeforeStop()
        val p = job.progress.value
        assertEquals("finishBeforeStop returned early", RestoreState.CANCELLED, p.state)
        assertTrue("$p", p.written > 0 && p.notAttempted > 0)
        assertEquals(5000, p.written + p.notAttempted)
        assertEquals(p.written, node.restorableForTest().size)
        assertEquals(p.notAttempted, job.outcomes(RestoreStatus.NOT_ATTEMPTED).size)
        assertEquals(p.notAttempted, Restore.preview(node, many(5000), false, false).items.size)
        session.clear()
        assertNull(session.state.value.job)
    }

    @Test
    fun `a refused key says why`() {
        val node = engine(Limits(maxValueBytes = 3))
        val session = open(node, backup(entry("big")))
        session.chooseAll(true)
        val job = session.start(node)!!
        assertEquals(1, finish(job).refused)
        assertTrue(job.outcomes().single().error.contains("limit"))
    }

    @Test
    fun `a preview does not outlive its profile or its ten minutes`() {
        val node = engine()
        val session = open(node, backup(entry("a")))
        assertNull(session.start(node))
        assertTrue(session.state.value.error.contains("Choose"))
        session.chooseAll(true)
        assertNull(session.start(engine()))
        assertTrue(session.state.value.error.contains("another profile"))
        assertNull(session.start(node, nowMs = System.currentTimeMillis() + 601_000))
        assertTrue(session.state.value.error.contains("expired"))
        assertTrue(node.restorableForTest().isEmpty())
        assertNotNull(session.start(node))
    }

    @Test
    fun `a restored value outranks what a connected peer holds`() {
        fun live() = NodeEngine(
            NodeConfig(
                advertiseHost = "127.0.0.1", port = freePort(), psk = "k", cluster = "home",
            ),
            null, scope,
        ).also { it.start() }
        val a = live()
        val b = live()
        try {
            // b alone has a far higher clock, on a key a does not know yet.
            repeat(300) { b.set("busy", "$it") }
            a.set("k", "current")
            val session = open(a, backup(entry("k")))
            session.chooseAll(true)
            a.addPeer(b.addr)
            until("a peer") { a.peerList.value.isNotEmpty() && b.peerList.value.isNotEmpty() }
            val job = session.start(a)!!
            val p = finish(job)
            assertEquals("$p ${job.outcomes()}", 1, p.written)
            assertEquals(1, p.peers)
            val counter = job.outcomes().single().version.substringBefore('.').toLong()
            assertTrue("version $counter does not outrank the peer", counter > 300)
            until("the peer to take it") { b.valueOf("k") == "s3cret" }
        } finally {
            a.stop()
            b.stop()
        }
    }

    @Test
    fun `an oversized file is refused while reading`() {
        val endless = object : java.io.InputStream() {
            override fun read() = 'x'.code
        }
        assertThrows(RestoreException::class.java) { Restore.read(endless) }
    }

    @Test
    fun `both sides of a comparison read as what they are`() {
        val node = engine()
        node.increment("hits", 3)
        val plan = Restore.preview(node, backup(entry("empty", "")), deleteMissing = true, allowCrossCluster = false)
        assertEquals("(empty)", Restore.describe(plan.items.single { it.key == "empty" }.desired))
        assertEquals("(absent)", Restore.describe(plan.items.single { it.key == "empty" }.current))
        assertEquals("3", Restore.describe(plan.items.single { it.key == "hits" }.current))
        assertEquals("(deleted)", Restore.describe(plan.items.single { it.key == "hits" }.desired))
    }
}
