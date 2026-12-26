package com.nexusriot.rezoagwe

import com.nexusriot.rezoagwe.core.BootstrapConfig
import com.nexusriot.rezoagwe.core.BootstrapServer
import com.nexusriot.rezoagwe.core.KvStore
import com.nexusriot.rezoagwe.core.Limits
import com.nexusriot.rezoagwe.core.NodeConfig
import com.nexusriot.rezoagwe.core.NodeEngine
import com.nexusriot.rezoagwe.core.Refusal
import com.nexusriot.rezoagwe.net.UdpTransport
import com.nexusriot.rezoagwe.proto.Codec
import com.nexusriot.rezoagwe.proto.Hello
import com.nexusriot.rezoagwe.proto.KVAction
import com.nexusriot.rezoagwe.proto.KVUpdate
import com.nexusriot.rezoagwe.proto.Kind
import com.nexusriot.rezoagwe.proto.Version
import java.net.BindException
import java.net.DatagramPacket
import java.net.DatagramSocket
import java.net.InetSocketAddress
import java.nio.file.Files
import kotlin.concurrent.thread
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.SupervisorJob
import kotlinx.coroutines.cancel
import org.junit.After
import org.junit.Assert.assertEquals
import org.junit.Assert.assertNull
import org.junit.Assert.assertTrue
import org.junit.Assert.fail
import org.junit.Test

/** Regressions found reviewing the three ports side by side. */
class ReviewTest {
    private val scope = CoroutineScope(SupervisorJob() + Dispatchers.IO)

    @After
    fun tearDown() = scope.cancel()

    private fun limited(maxValueBytes: Int) =
        NodeEngine(NodeConfig(limits = Limits(maxValueBytes = maxValueBytes)), null, scope)

    @Test
    fun `a stale update over the limit is stale, not refused`() {
        val kv = KvStore("a")
        kv.write("k", "small")
        kv.write("k", "newer")
        kv.setLimits(Limits(maxValueBytes = 8))
        val u = KVUpdate(action = KVAction.SET, key = "k", value = "far too large", version = Version(1, "0"))
        assertNull(kv.applyWithReason(u).refusal)
        assertEquals(Refusal.TOO_LARGE, kv.applyWithReason(u.copy(version = Version(9, "0"))).refusal)
    }

    @Test
    fun `a refused slash command says so instead of claiming success`() {
        val e = limited(4)
        for (line in listOf("/set k too-large", "/setttl k 60 too-large")) {
            e.submit(line)
            assertTrue(line, e.chat.value.last().text.contains("was not set"))
        }
        e.submit("/del \ud800")
        assertTrue(e.chat.value.last().text.contains("was not deleted"))
        e.submit("/set k ok")
        assertEquals("set k", e.chat.value.last().text)
    }

    @Test
    fun `an import counts what it refused`() {
        val file = """{"cluster":"c","entries":[
            {"action":"set","key":"big","value":"too-large","version":{"counter":1,"node":"x"}},
            {"action":"set","key":"ok","value":"fine","version":{"counter":2,"node":"x"}}]}"""
        for (seed in listOf(false, true)) {
            val r = limited(4).importFile(file, seed)
            assertEquals("seed=$seed", 1, r.applied)
            assertEquals("seed=$seed", 1, r.refused)
            assertTrue(r.message("c"), r.message("c").contains("refused 1 (big: "))
        }
    }

    @Test
    fun `a peer learned from its hello has its nickname at once`() {
        val port = freePort()
        val e = NodeEngine(NodeConfig(port = port, advertiseHost = "127.0.0.1"), null, scope)
        e.start()
        try {
            val hello = Codec("", Codec.DEFAULT_CLUSTER).encode(Kind.HELLO, Hello(from = "10.255.255.2:3137", nick = "bob"))
            DatagramSocket().use { it.send(DatagramPacket(hello, hello.size, InetSocketAddress("127.0.0.1", port))) }
            val deadline = System.currentTimeMillis() + 3000
            while (e.peerList.value.isEmpty() && System.currentTimeMillis() < deadline) Thread.sleep(5)
            Thread.sleep(50)
            assertEquals(listOf("bob"), e.peerList.value.map { it.nick })
        } finally {
            e.stop()
        }
    }

    /** A changed setting restarts a role at once; the port was not always free yet. */
    @Test
    fun `a closed transport has given up its port`() {
        val port = freePort()
        repeat(500) {
            val t = UdpTransport(port, onPacket = {}, onStream = {})
            assertTrue("round $it lost its stream listener", t.streamsAvailable)
            t.close()
        }
    }

    /** With SO_REUSEADDR the second bind succeeded and one of the two went silent. */
    @Test
    fun `a port already in use is an error, not a silent split`() {
        val first = UdpTransport(freePort(), onPacket = {}, onStream = {})
        try {
            UdpTransport(first.port, onPacket = {}, onStream = {}).close()
            fail("two transports share port ${first.port}")
        } catch (_: BindException) {
        } finally {
            first.close()
        }
    }

    @Test
    fun `concurrent registrations all reach disk`() {
        val dir = Files.createTempDirectory("rezoagwe-review").toFile()
        try {
            val file = dir.resolve("bootstrap.json")
            repeat(5) { round ->
                val server = BootstrapServer(BootstrapConfig(), file, scope)
                (0 until 32).map { i -> thread { server.register("10.0.$round.$i:3137", "") } }.forEach { it.join() }
                assertEquals((round + 1) * 32, BootstrapServer(BootstrapConfig(), file, scope).roster.value.size)
            }
        } finally {
            dir.deleteRecursively()
        }
    }
}
