package com.nexusriot.rezoagwe

import com.nexusriot.rezoagwe.core.BootstrapConfig
import com.nexusriot.rezoagwe.core.BootstrapServer
import com.nexusriot.rezoagwe.core.KvEntry
import com.nexusriot.rezoagwe.core.KvStore
import com.nexusriot.rezoagwe.core.Limits
import com.nexusriot.rezoagwe.core.NodeConfig
import com.nexusriot.rezoagwe.core.NodeEngine
import com.nexusriot.rezoagwe.core.Refusal
import com.nexusriot.rezoagwe.core.Settings
import com.nexusriot.rezoagwe.core.asReport
import com.nexusriot.rezoagwe.core.healthChecks
import com.nexusriot.rezoagwe.net.readFrame
import com.nexusriot.rezoagwe.net.writeFrame
import com.nexusriot.rezoagwe.proto.Codec
import com.nexusriot.rezoagwe.proto.Hello
import com.nexusriot.rezoagwe.proto.KVAction
import com.nexusriot.rezoagwe.proto.KVUpdate
import com.nexusriot.rezoagwe.proto.Kind
import com.nexusriot.rezoagwe.proto.StateResponse
import com.nexusriot.rezoagwe.proto.Version
import com.nexusriot.rezoagwe.proto.WireJson
import com.nexusriot.rezoagwe.proto.valueOf
import java.net.DatagramPacket
import java.net.DatagramSocket
import java.net.InetAddress
import java.net.ServerSocket
import kotlin.concurrent.thread
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.SupervisorJob
import kotlinx.coroutines.cancel
import kotlinx.serialization.decodeFromString
import kotlinx.serialization.encodeToString
import org.junit.After
import org.junit.Assert.assertEquals
import org.junit.Assert.assertNull
import org.junit.Assert.assertTrue
import org.junit.Assert.fail
import org.junit.Test

/** Changing a running cluster to encryption, or to another key, and values that are not text. */
class RolloutTest {
    private val scope = CoroutineScope(SupervisorJob() + Dispatchers.IO)
    private val cleanup = ArrayList<() -> Unit>()

    @After
    fun tearDown() {
        cleanup.asReversed().forEach { runCatching(it) }
        scope.cancel()
    }

    private fun node(
        psk: String = "k", accept: List<String> = emptyList(), allow: Boolean = false,
        port: Int = freePort(), seeds: List<String> = emptyList(),
    ): NodeEngine {
        val hour = 3_600_000L
        val n = NodeEngine(
            NodeConfig(
                advertiseHost = "127.0.0.1", port = port, nick = "n$port", seeds = seeds, psk = psk, cluster = "rollout",
                acceptPsks = accept, allowUnencrypted = allow,
                gossipIntervalMs = hour, heartbeatIntervalMs = hour, evictThresholdMs = hour, sweepIntervalMs = hour,
            ),
            null, scope,
        )
        n.start()
        cleanup += { n.stop() }
        n.awaitJoined() // or its first state sync could bring what a test waits to see replicated
        return n
    }

    private fun until(what: String, check: () -> Boolean) {
        val end = System.currentTimeMillis() + 5000
        while (!check()) {
            if (System.currentTimeMillis() > end) fail("timed out waiting for $what")
            Thread.sleep(5)
        }
    }

    private fun link(a: NodeEngine, b: NodeEngine) {
        a.addPeer(b.addr)
        b.addPeer(a.addr)
        a.helloAllPeers()
        b.helloAllPeers()
    }

    private fun titles(n: NodeEngine) = healthChecks(n.diagnostics(), System.currentTimeMillis()).map { it.title }

    /** A peer from before encryption: it reads and writes signed packets, and hangs up on anything else. */
    private inner class OldPeer(private val held: List<KVUpdate> = emptyList()) {
        private val codec = Codec("k", "rollout", allowUnencrypted = true)
        private val tcp = ServerSocket(0, 5, InetAddress.getByName("127.0.0.1"))
        private val udp = DatagramSocket(tcp.localPort, InetAddress.getByName("127.0.0.1"))
        val addr = "127.0.0.1:${tcp.localPort}"
        val received = java.util.concurrent.CopyOnWriteArrayList<String>()

        init {
            cleanup += { tcp.close(); udp.close() }
            thread(isDaemon = true) {
                runCatching {
                    while (true) tcp.accept().use { conn ->
                        val raw = readFrame(conn.getInputStream())
                        if (raw[0] != Codec.SEALED_MAGIC && codec.decode(raw).kind == Kind.STATE_REQUEST) {
                            writeFrame(conn.getOutputStream(), codec.message(Kind.STATE_RESPONSE, StateResponse(kv = held)).signed!!)
                        }
                    }
                }
            }
            thread(isDaemon = true) {
                runCatching {
                    val buf = ByteArray(65536)
                    while (true) {
                        val p = DatagramPacket(buf, buf.size).also(udp::receive)
                        val raw = buf.copyOf(p.length)
                        if (raw[0] != Codec.SEALED_MAGIC) received += String(codec.decode(raw).body)
                    }
                }
            }
        }

        fun send(to: NodeEngine, kind: Byte, hello: Hello) = send(to, codec.message(kind, hello).signed!!)
        fun send(to: NodeEngine, u: KVUpdate) = send(to, codec.message(Kind.KV, u).signed!!)
        private fun send(to: NodeEngine, pkt: ByteArray) =
            udp.send(DatagramPacket(pkt, pkt.size, InetAddress.getByName("127.0.0.1"), to.config.port))
    }

    private fun set(key: String, value: String, counter: Long = 1) = KVUpdate(KVAction.SET, key, value, Version(counter, "other"))

    @Test
    fun `an upgraded node works with one from before encryption while it is allowed to`() {
        val old = OldPeer(List(200) { set("k$it", "x".repeat(500)) })
        val n = node(allow = true)
        n.addPeer(old.addr)
        n.requestStateFrom(old.addr) // the old node hangs up on the first form
        assertEquals(200, n.store.size())
        assertEquals("asking again in the old form counted as an error", 0, n.metrics.streamErrors.get())
        old.send(n, Kind.HELLO, Hello(from = old.addr, nick = "old"))
        until("the warning") { "1 node(s) do not encrypt yet" in titles(n) }
        n.set("from-new", "2")
        until("the write on the old node") { old.received.any { "from-new" in it } }
        assertEquals(0, n.metrics.authFailures.get() + n.metrics.replayDrops.get())
    }

    @Test
    fun `a node that requires encryption refuses the others, and names them`() {
        val old = OldPeer()
        val n = node()
        old.send(n, Kind.HELLO, Hello(from = old.addr, nick = "old"))
        old.send(n, set("k", "v"))
        until("both refusals") { n.metrics.unencryptedDrops.get() == 2L }
        assertNull(n.store["k"])
        assertEquals(0, n.metrics.authFailures.get())
        assertTrue(titles(n).toString(), "1 node(s) refused because they do not encrypt" in titles(n))
        assertTrue("encryption      required\n" in n.diagnostics().asReport(System.currentTimeMillis()))
    }

    @Test
    fun `two upgraded nodes encrypt to each other although both still allow the old form`() {
        val a = node(allow = true)
        val b = node(allow = true)
        link(a, b)
        until("both to know") { listOf(a, b).all { n -> n.diagnostics().links.singleOrNull()?.encrypted == true } }
        Thread.sleep(200) // each greets once more when it has the other's temporary key
        val sent = a.metrics.packetsSent.get()
        a.set("k", "v")
        until("the write") { b.store["k"] == "v" }
        assertEquals("a second, readable copy was sent", sent + 1, a.metrics.packetsSent.get())
        assertEquals(0, a.metrics.replayDrops.get() + b.metrics.replayDrops.get())
        assertTrue("Unencrypted packets are still allowed" in titles(a))
    }

    @Test
    fun `the cluster changes its key without a node losing the others`() {
        val ports = List(2) { freePort() }
        val steps = listOf("old" to emptyList(), "old" to listOf("new"), "new" to listOf("old"), "new" to emptyList<String>())
        val nodes = MutableList(2) { node(steps[0].first, steps[0].second, port = ports[it]) }
        var n = 0
        fun talk(step: Int) {
            val (a, b) = nodes
            link(a, b)
            n++
            a.set("a$n", "x")
            b.set("b$n", "y")
            until("step $step") { b.store["a$n"] == "x" && a.store["b$n"] == "y" }
            assertEquals(0, a.metrics.authFailures.get() + b.metrics.authFailures.get())
        }
        for (step in 1..3) for (i in 0..1) {
            nodes[i].stop()
            // Its goodbye would otherwise undo the link made below.
            until("the goodbye") { nodes[1 - i].peerList.value.isEmpty() }
            nodes[i] = node(steps[step].first, steps[step].second, port = ports[i])
            talk(step)
            if (step == 2) {
                val title = if (i == 0) "1 node(s) use another accepted key" else "No node uses the other accepted key"
                until(title) { title in titles(nodes[0]) }
            }
        }
    }

    @Test
    fun `a rendezvous still answers nodes from before encryption`() {
        val port = freePort()
        val server = BootstrapServer(BootstrapConfig(port = port, psk = "k", cluster = "rollout", allowUnencrypted = true), null, scope)
        server.start()
        cleanup += { server.stop() }
        val strict = node(seeds = listOf("127.0.0.1:$port"))
        until("the first node") { server.roster.value.size == 1 }
        val next = node(seeds = listOf("127.0.0.1:$port"), allow = true)
        until("the roster") { next.peerList.value.any { it.addr == strict.addr } }

        val codec = Codec("k", "rollout", allowUnencrypted = true)
        java.net.Socket("127.0.0.1", port).use { conn ->
            val req = com.nexusriot.rezoagwe.proto.BootstrapDiscover(from = "127.0.0.1:1")
            writeFrame(conn.getOutputStream(), codec.message(Kind.BOOTSTRAP_DISCOVER, req).signed!!)
            assertEquals(false, codec.decode(readFrame(conn.getInputStream())).encrypted)
        }
    }

    @Test
    fun `a value that is not text is replicated, compared, saved and shown as its bytes`() {
        val binary = valueOf(byteArrayOf(0, -1, -2, 10))
        val a = node()
        val b = node()
        link(a, b)
        a.set("bin", binary)
        until("the value") { b.store["bin"] == binary }
        assertTrue(a.checkConsistency().converged)
        assertEquals(4L, b.store.stats().valueBytes)

        val saved = WireJson.encodeToString(b.store.snapshotState().second)
        assertTrue(saved, "\"enc\":\"b64\"" in saved)
        assertEquals(binary, WireJson.decodeFromString<Map<String, KvEntry>>(saved).getValue("bin").value)
        until("the activity line") { b.activity.value.any { "(binary, 4 bytes)" in it } }
    }

    @Test
    fun `binary values are limited by their bytes and refused while old nodes are allowed`() {
        val kv = KvStore("n")
        val four = valueOf(byteArrayOf(0, -1, -2, 10))
        kv.setLimits(Limits(4, 0))
        assertNull(kv.admit("k", four))
        assertEquals(Refusal.TOO_LARGE, kv.admit("k", valueOf(ByteArray(5) { -1 })))
        kv.textOnly = true
        assertEquals(Refusal.BINARY_NOT_YET, kv.admit("k", four))
        assertNull(kv.write("k", four))
        assertTrue("one that arrives is kept", kv.applyWithReason(set("k", four)).applied)
    }

    @Test
    fun `the settings reach both roles and restart both`() {
        val s = Settings(psk = "new", pskAccept = " old\n", allowUnencrypted = true).sanitized()
        assertEquals(listOf("old"), s.toNodeConfig().acceptPsks)
        assertEquals(listOf("old"), s.toBootstrapConfig().acceptPsks)
        assertTrue(s.toNodeConfig().allowUnencrypted && s.toBootstrapConfig().allowUnencrypted)
        assertTrue(s.codecDiffers(s.copy(pskAccept = "")) && s.codecDiffers(s.copy(allowUnencrypted = false)))
        assertEquals(emptyList<String>(), Settings().toNodeConfig().acceptPsks)
    }
}
