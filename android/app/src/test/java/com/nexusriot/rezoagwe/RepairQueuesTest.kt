package com.nexusriot.rezoagwe

import com.nexusriot.rezoagwe.core.NodeConfig
import com.nexusriot.rezoagwe.core.NodeDiagnostics
import com.nexusriot.rezoagwe.core.NodeEngine
import com.nexusriot.rezoagwe.core.RepairQueues
import com.nexusriot.rezoagwe.core.RepairSend
import com.nexusriot.rezoagwe.core.RepairStat
import com.nexusriot.rezoagwe.core.Settings
import com.nexusriot.rezoagwe.core.healthChecks
import com.nexusriot.rezoagwe.proto.KVAction
import com.nexusriot.rezoagwe.proto.KVUpdate
import com.nexusriot.rezoagwe.proto.Version
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.SupervisorJob
import kotlinx.coroutines.cancel
import org.junit.After
import org.junit.Assert.assertEquals
import org.junit.Assert.assertTrue
import org.junit.Assert.fail
import org.junit.Test
import java.net.InetAddress
import java.net.ServerSocket
import java.net.Socket

class RepairQueuesTest {
    private val scope = CoroutineScope(SupervisorJob() + Dispatchers.Default)
    private val engines = ArrayList<NodeEngine>()
    private val servers = ArrayList<ServerSocket>()

    @After
    fun tearDown() {
        engines.forEach { it.stop() }
        servers.forEach { it.close() }
        scope.cancel()
    }

    private fun engine(rate: Int = 0): NodeEngine {
        val hour = 3_600_000L
        val port = freePort()
        val e = NodeEngine(
            NodeConfig(
                advertiseHost = "127.0.0.1", port = port, nick = "n$port", psk = "k", cluster = "repairs",
                gossipIntervalMs = hour, heartbeatIntervalMs = hour, evictThresholdMs = hour, sweepIntervalMs = hour,
                repairRate = rate,
            ),
            null, scope,
        )
        e.start()
        engines += e
        return e
    }

    private fun until(what: String, ms: Long = 5000, check: () -> Boolean) {
        val end = System.currentTimeMillis() + ms
        while (!check()) {
            if (System.currentTimeMillis() > end) fail("timed out waiting for $what")
            Thread.sleep(5)
        }
    }

    /** Asks [from] for keys, as [to] would. */
    private fun ask(from: NodeEngine, to: String, vararg keys: String) {
        from.addPeer(to)
        from.repairQueues().add(to, keys.toList())
    }

    private fun NodeEngine.repairQueues(): RepairQueues =
        NodeEngine::class.java.getDeclaredField("repairs").apply { isAccessible = true }.get(this) as RepairQueues

    @Test
    fun `a peer that stops reading does not hold up the others`() {
        val a = engine()
        val b = engine()
        a.store.write("huge", "x".repeat(16 shl 20)) // more than the socket buffers take
        a.store.write("large", "x".repeat(200_000))
        a.store.write("small", "v")
        val slow = List(3) {
            val s = ServerSocket(0, 5, InetAddress.getByName("127.0.0.1")) // connects, and is never read from
            servers += s
            "127.0.0.1:${s.localPort}"
        }
        slow.forEach { ask(a, it, "huge") }
        val taken = servers.map { it.soTimeout = 20_000; it.accept() } // connected, and nobody will read
        ask(a, b.addr, "large", "small")
        until("the healthy peer") { b.store.get("large")?.length == 200_000 && b.store.get("small") == "v" }
        assertEquals("the stalled transfers did not stall", 3, a.diagnostics().repairs.count { it.queued == 1 })

        val errors = a.metrics.streamErrors.get()
        a.forgetPeer(slow[0])
        until("the departed peer to be cut off", 2000) { a.metrics.streamErrors.get() > errors }
        assertEquals(3, a.diagnostics().repairs.size)
        // The others are given up on once nothing has moved for a while.
        until("the stalled transfers to end", 25_000) { a.diagnostics().repairs.count { it.failed == 1L } == 2 }
        taken.forEach { it.close() }
    }

    private class Fake(val peer: Boolean = true) : RepairQueues.Host {
        val sent = ArrayList<KVUpdate>()
        var streams = 0
        var left = 0
        override fun entry(key: String) = 
            KVUpdate(action = KVAction.SET, key = key, value = if (key.startsWith("large")) "x".repeat(200_000) else "v", version = Version(1, "n"))
        override fun largestValue(peer: String) = 0
        override fun isPeer(addr: String) = peer
        override fun encode(addr: String, updates: List<KVUpdate>, typed: Boolean) =
            ByteArray(updates.sumOf { it.value.length }).also { synchronized(this) { sent += updates } }
        override fun send(addr: String, pkt: ByteArray, typed: Boolean, connected: (Socket) -> Unit): RepairSend {
            if (pkt.size <= 65507) return RepairSend.SENT
            streams++
            return RepairSend.REFUSED
        }
        override fun deferred(addr: String, count: Int) { left += count }
        override fun sent(bytes: Int) = Unit
    }

    @Test
    fun `a peer without streams still gets what fits a datagram`() {
        val host = Fake()
        val queues = RepairQueues(scope, 0, host)
        queues.add("b:1", (0 until 6).flatMap { listOf("large$it", "small$it") })
        until("an empty queue") { queues.stats().single().queued == 0 }
        assertEquals(6L, queues.stats().single().failed)
        assertEquals("each attempt can cost the whole timeout", 1, host.streams)
        assertEquals(6, host.sent.count { it.key.startsWith("small") })
    }

    @Test
    fun `a key waits once and a queue has a limit`() {
        val host = Fake()
        val queues = RepairQueues(scope, 1, host) // so slow that nothing leaves
        queues.add("b:1", listOf("large"))
        queues.add("b:1", listOf("large", "large"))
        assertTrue(queues.stats().single().queued <= 1)
        queues.setRate(1)
        val other = RepairQueues(scope, 0, host)
        other.add("c:1", List(3000) { "k$it" })
        assertEquals(3000 - RepairQueues.MAX_QUEUED, host.left)
        val strangers = RepairQueues(scope, 0, Fake(peer = false))
        strangers.add("s:1", listOf("k"))
        until("the queue of an address that is no peer to go") { strangers.stats().isEmpty() }
    }

    @Test
    fun `the rate is kept and shared by bytes`() {
        val rate = 100_000
        val queues = RepairQueues(scope, rate, Fake())
        val sizes = mapOf(queues.idle("small") to 5_000, queues.idle("big") to 200_000)
        val sent = HashMap<RepairQueues.Queue, Long>()
        val start = System.nanoTime()
        for (ms in 0L until 100_000L) {
            for ((q, size) in if (ms % 2 == 0L) sizes.entries.toList() else sizes.entries.reversed()) {
                if (queues.grant(q, size, start + ms * 1_000_000) == 0L) sent.merge(q, size.toLong(), Long::plus)
            }
        }
        val total = sent.values.sum()
        assertTrue("$total bytes in 100 s", total in 95L * rate..105L * rate)
        val (x, y) = sent.values.toList()
        assertTrue("$x against $y", x.toDouble() / y in 0.9..1.1)
    }

    @Test
    fun `a limit slows repairs and can be lifted while they wait`() {
        val a = engine(rate = 1000)
        val b = engine()
        val keys = Array(20) { "k$it" }
        keys.forEach { a.store.write(it, "x".repeat(40_000)) }
        ask(a, b.addr, *keys)
        until("the first frame") { b.store.get("k0") != null }
        Thread.sleep(200)
        assertTrue("more than the limit allows", b.store.get("k2") == null)
        a.setRepairRate(0)
        // Sent at full speed, some may not fit the socket's buffer.
        until("the rest") {
            val left = keys.filter { b.store.get(it) == null }
            if (left.isNotEmpty() && a.diagnostics().repairs.single().queued == 0) ask(a, b.addr, *left.toTypedArray())
            left.isEmpty()
        }
    }

    @Test
    fun `queues that back up are reported`() {
        val slow = RepairStat("10.0.0.9:3137", queued = 12, oldestSec = 61, bytesPerSec = 700)
        fun warned(stat: RepairStat, rate: Int = 0) =
            healthChecks(NodeDiagnostics(repairs = listOf(stat), repairRate = rate), System.currentTimeMillis())
                .filter { "backing up" in it.title }.joinToString { it.title + it.detail }
        assertEquals("", warned(slow.copy(oldestSec = 59)))
        assertTrue(warned(slow), "10.0.0.9:3137" in warned(slow) && "not held up" in warned(slow))
        assertTrue("limited to 5000 bytes" in warned(slow, 5000))
    }

    @Test
    fun `the setting is checked and reaches the node`() {
        assertEquals(5000, Settings(repairRate = 5000).toNodeConfig().repairRate)
        val saved = Settings(repairRate = 7)
        assertEquals(7, saved.copy(repairRate = -1).sanitized(saved).repairRate)
        assertEquals(1, saved.copy(repairRate = -1).refusals(saved).size)
    }
}
