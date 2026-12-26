package com.nexusriot.rezoagwe

import com.nexusriot.rezoagwe.core.NodeConfig
import com.nexusriot.rezoagwe.core.NodeEngine
import com.nexusriot.rezoagwe.core.Secrecy
import com.nexusriot.rezoagwe.proto.Invitation
import com.nexusriot.rezoagwe.proto.valueOf
import java.net.HttpURLConnection
import java.net.URL
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.SupervisorJob
import kotlinx.coroutines.cancel
import org.junit.After
import org.junit.Assert.assertEquals
import org.junit.Assert.assertTrue
import org.junit.Assume.assumeTrue
import org.junit.Test

/**
 * Live interop against a running Go cluster.
 *
 * The byte-level parity vectors in [WireVectorsTest] prove the framing agrees; this
 * proves the whole conversation does — bootstrap, gossip, replication — against
 * the real Go implementation rather than a fixture of it.
 *
 * Skipped unless a cluster is pointed at:
 *
 *     rezoagwe-bootstrap -headless -port 19999 -psk demo -cluster e2e -data -
 *     rezoagwe-discovery -headless -node 127.0.0.1:13137 -bootstrap 127.0.0.1:19999 \
 *         -psk demo -cluster e2e -http 127.0.0.1:18081 -data -
 *     REZOAGWE_GO_BOOTSTRAP=127.0.0.1:19999 REZOAGWE_GO_HTTP=127.0.0.1:18081 \
 *         ./gradlew :app:testDebugUnitTest --tests '*GoInteropTest'
 */
class GoInteropTest {
    private val scope = CoroutineScope(SupervisorJob() + Dispatchers.IO)
    private var engine: NodeEngine? = null

    private val bootstrap: String? = System.getenv("REZOAGWE_GO_BOOTSTRAP")

    /**
     * The gateway as host:port. A scheme is stripped rather than rejected,
     * because every other variable here is a bare address and pasting
     * "http://..." produced a URL of "http://http://..." — which threw on every
     * poll, was swallowed by the retry, and failed twenty seconds later saying
     * the Go node never received the write. It had; nothing could ask it.
     */
    private var goHttp: String? = System.getenv("REZOAGWE_GO_HTTP")
        ?.removePrefix("https://")
        ?.removePrefix("http://")
        ?.trimEnd('/')
        ?.ifBlank { null }
    private val psk: String = System.getenv("REZOAGWE_GO_PSK") ?: "demo"
    private val cluster: String = System.getenv("REZOAGWE_GO_CLUSTER") ?: "e2e"

    @After
    fun tearDown() {
        engine?.let { runCatching { it.stop() } }
        scope.cancel()
    }

    @Test
    fun replicatesWithAGoCluster() {
        assumeTrue("no Go cluster configured", bootstrap != null && goHttp != null)

        val port = freePort()
        val node = NodeEngine(
            NodeConfig(
                advertiseHost = "127.0.0.1",
                port = port,
                nick = "android",
                seeds = listOf(bootstrap!!),
                psk = psk,
                cluster = cluster,
                gossipIntervalMs = 1_000,
                heartbeatIntervalMs = 1_000,
            ),
            dataFile = null,
            scope = scope,
        )
        engine = node
        node.start()

        waitFor("the Go cluster to appear in the peer list") { node.peerList.value.isNotEmpty() }

        // Android → Go.
        val key = "from-android-$port"
        node.set(key, "kotlin-wrote-this")
        waitFor("the Go node to receive the write") { httpGet("/kv/$key") == "kotlin-wrote-this" }

        // Go → Android.
        httpPut("/kv/from-go-$port", "go-wrote-this")
        waitFor("the write to reach the Kotlin store") { node.store["from-go-$port"] == "go-wrote-this" }

        // A delete has to travel as a versioned tombstone in both directions.
        node.delete(key)
        waitFor("the Go node to apply the delete") { httpStatus("/kv/$key") == 404 }

        // A counter and a set changed on both sides keep both sides' changes.
        // The tree is what carries the ones a broadcast missed.
        val hits = "hits-$port"
        val tags = "tags-$port"
        node.increment(hits, 2)
        node.addElement(tags, "kotlin")
        httpPost("/counter/$hits?by=5")
        httpPost("/set/$tags?op=add", "go")
        val both = """["go","kotlin"]"""
        waitFor("both changes on the Go node") { httpGet("/kv/$hits") == "7" && httpGet("/kv/$tags") == both }
        waitFor("both changes here") { node.store[hits] == "7" && node.store[tags] == both }

        // Bytes that are not text stay the same bytes both ways.
        val bytes = byteArrayOf(0, -1, -2, 10)
        httpSend("PUT", "/kv/bytes-$port", bytes)
        waitFor("a binary value here") { node.store["bytes-$port"] == valueOf(bytes) }
        node.set("back-$port", valueOf(bytes))
        waitFor("a binary value on the Go node") { httpBytes("/kv/back-$port")?.contentEquals(bytes) == true }

        // Written past the engine, so that only a comparison of the two stores
        // can carry it. The peer has announced the tree, so that is what runs.
        node.store.increment("quiet-$port", 4)
        val go = node.peerList.value.first().addr
        node.antiEntropyRound(go)
        waitFor("the tree to carry an unsent counter") { httpGet("/kv/quiet-$port") == "4" }
        waitFor("equal stores") { node.checkConsistency().converged }

        // A state request says what this node already holds, and the Go node
        // sends only the rest: of two equal stores, nothing.
        val repeated = node.metrics.kvRejectedStale.get()
        node.requestStateFrom(go)
        assertEquals(repeated, node.metrics.kvRejectedStale.get())

        assertEquals(0, node.metrics.authFailures.get())
    }

    /**
     * Against a Go node started with `-admin self`, whose gateway is
     * REZOAGWE_GO_ADMIN_HTTP and whose address is REZOAGWE_GO_ADMIN_NODE.
     */
    @Test
    fun aGoAdministratorDecidesAboutThisNode() {
        val http = System.getenv("REZOAGWE_GO_ADMIN_HTTP")
        val goNode = System.getenv("REZOAGWE_GO_ADMIN_NODE")
        assumeTrue("no Go administrator configured", http != null && goNode != null)
        goHttp = http
        val admin = Regex("\"self\":\"([0-9a-f]{32})\"").find(httpGet("/members")!!.replace(" ", ""))!!.groupValues[1]
        httpPut("/kv/secret", "s")
        val node = NodeEngine(
            NodeConfig(
                advertiseHost = "127.0.0.1", port = freePort(), nick = "android", psk = psk,
                cluster = "managed", admins = listOf(admin), gossipIntervalMs = 500, heartbeatIntervalMs = 500,
            ),
            dataFile = null, scope = scope,
        )
        engine = node
        node.start()
        node.addPeer(goNode!!)
        val me = node.members.self.member
        waitFor("the request to join") { httpGet("/members")!!.contains(me) }
        assertEquals(null, node.store["secret"])
        assertEquals(null, node.set("k", "v"))

        fun decide(role: String) {
            httpPost("/members/$me", """{"role":"$role"}""")
            waitFor("the role $role") { node.members.selfRole == role }
        }
        decide("writer")
        waitFor("the store") { node.store["secret"] == "s" }
        node.set("from-kotlin", "v")
        node.sendChat("signed here")
        waitFor("the write") { httpGet("/kv/from-kotlin") == "v" }
        waitFor("the line") { httpGet("/chat")!!.contains("signed here") }
        httpPost("/chat", "signed there")
        waitFor("the Go line") { node.chat.value.any { it.text == "signed there" } }
        // Each side judges what the other one signed.
        fun signedBy(key: String) = httpGet("/signature/$key")!!.replace(" ", "")
        assertTrue(signedBy("from-kotlin"), "\"member\":\"$me\"" in signedBy("from-kotlin") && "\"proven\":true" in signedBy("from-kotlin"))
        assertEquals(admin to true, node.signature("secret")!!.let { it.member to it.proven })
        node.increment("n", 2)
        httpPost("/counter/n?by=3", "")
        waitFor("the sum") { node.store["n"] == "5" && httpGet("/kv/n") == "5" }
        httpPut("/kv/gone", "x")
        waitFor("a key to delete") { node.store["gone"] == "x" }
        node.delete("gone")
        waitFor("the delete") { "\"proven\":true" in signedBy("gone") && runCatching { httpGet("/kv/gone") }.getOrNull() == null }
        assertTrue("\"proven\":true" in signedBy("n") && node.signature("n")!!.proven)
        assertEquals(0, node.metrics.kvUnproven.get())

        // Write rules of a Go administrator, and temporary keys both ways.
        fun rule(prefix: String, vararg writers: String) =
            httpPost("/rules", """{"prefix":"$prefix","writers":[${writers.joinToString { "\"$it\"" }}]}""")
        rule("", "*")
        rule("from-")
        waitFor("the rules") { node.members.ruleFor("other")?.prefix == "" && node.signature("from-kotlin")!!.member == admin }
        assertEquals(null, node.set("from-kotlin", "mine"))
        httpPut("/kv/from-kotlin", "theirs")
        waitFor("the administrator's value") { node.store["from-kotlin"] == "theirs" }
        rule("from-", me)
        waitFor("the changed rule") { node.admit("from-kotlin", "x") == null }
        node.set("from-kotlin", "mine")
        waitFor("the write a rule allows") { httpGet("/kv/from-kotlin") == "mine" }
        assertEquals(listOf(true), node.diagnostics().links.map { it.temporary })
        assertTrue("\"temporary\":true" in httpGet("/diagnostics")!!.replace(" ", ""))

        // Values only some can read, with a Go administrator's rule, both ways.
        fun private(readers: String) = httpPost("/private", """{"prefix":"secret/","readers":[$readers]}""")
        httpPut("/kv/secret/a", "from go")
        waitFor("the value") { node.store["secret/a"] == "from go" }
        private("")
        waitFor("the value to be locked") { node.store.entry("secret/a")?.secrecy == Secrecy.LOCKED }
        node.set("secret/b", "from kotlin")
        waitFor("a write by one who cannot read") { httpGet("/kv/secret/b") == "from kotlin" }
        assertEquals(Secrecy.LOCKED, node.store.entry("secret/b")!!.secrecy)
        private("\"$me\"")
        waitFor("the values to open") { node.store["secret/a"] == "from go" && node.store["secret/b"] == "from kotlin" }
        assertEquals(0, node.metrics.kvUnproven.get())
        decide("reader")
        httpPut("/kv/more", "m")
        waitFor("reading on") { node.store["more"] == "m" }
        decide("removed")
        httpPut("/kv/after", "x")
        Thread.sleep(1500)
        assertEquals(null, node.store["after"])
        assertEquals(0, node.metrics.memberImpostors.get())
    }

    /** This client comes in with a Go administrator's code, and a Go administrator changes the key. */
    @Test
    fun joinsWithACodeFromGo() {
        val http = System.getenv("REZOAGWE_GO_JOIN_HTTP")
        assumeTrue("no Go administrator to join configured", http != null)
        goHttp = http
        fun field(json: String, name: String) = Regex("\"$name\":\\s*\"([^\"]+)\"").find(json)!!.groupValues[1]
        httpPut("/kv/secret", "s")
        val v = Invitation.parse(field(httpAnswer("/invites", "{}"), "code"))
        val node = NodeEngine(
            NodeConfig(
                advertiseHost = "127.0.0.1", port = freePort(), nick = "android", cluster = v.cluster,
                gossipIntervalMs = 500, heartbeatIntervalMs = 500,
            ),
            dataFile = null, scope = scope,
        )
        engine = node
        node.useInvitation(v)
        node.start()
        waitFor("the store") { node.store["secret"] == "s" }
        val id = field(httpAnswer("/key", "{}"), "id")
        waitFor("the changed key") { node.diagnostics().keyFingerprint == id }
        node.set("under-it", "v")
        waitFor("a write under it") { httpGet("/kv/under-it") == "v" }
        httpPost("/members/${node.members.self.member}", """{"role":"removed","change_key":true}""")
        waitFor("the removal") { node.members.selfRole == "removed" }
        Thread.sleep(1500)
        assertEquals("a removed member was given the next key", id, node.diagnostics().keyFingerprint)
    }

    /** Confirmed writes, maps, long chats and stores sent in parts, both ways. */
    @Test
    fun sharesTheNewerFeaturesWithAGoNode() {
        assumeTrue("no Go cluster configured", bootstrap != null && goHttp != null)
        val dir = java.nio.file.Files.createTempDirectory("rezo-go").toFile()
        val nodes = ArrayList<NodeEngine>()
        fun join(name: String) = NodeEngine(
            NodeConfig(
                advertiseHost = "127.0.0.1", port = freePort(), nick = name, seeds = listOf(bootstrap!!),
                psk = psk, cluster = cluster, gossipIntervalMs = 500, heartbeatIntervalMs = 500, chatHistory = 5000,
            ),
            java.io.File(dir, "$name.json"), scope,
        ).also { nodes += it; it.start() }
        try {
            val a = join("one")
            val run = "s${a.config.port}"
            waitFor("the Go node's greeting") { a.peerCaps.values.any { "confirm" in it } }
            repeat(2500) { a.store.write("$run/%04d".format(it), "v$it") }
            repeat(600) {
                a.sendChat("$run line $it")
                if (it % 20 == 0) Thread.sleep(10) // lost ones come back 64 at a time, every 10 s
            }
            waitFor("the store on the Go side") { httpGet("/kv/$run/2499") == "v2499" && httpGet("/kv/$run/0000") == "v0" }

            a.set("$run-mine", "v")
            val mine = a.confirm("$run-mine")!!
            assertEquals(mine.describe(), listOf(""), mine.peers.map { it.reason })
            assertEquals(mine.describe(), listOf("synced"), mine.peers.map { it.state })
            httpPut("/kv/$run-theirs", "v")
            httpPost("/confirm/$run-theirs?copies=1")
            // This node does not sync, and must not say so.
            assertEquals(503, httpStatus("/confirm/$run-theirs?copies=1&synced=true&timeout=1s", "POST"))

            a.setField("$run-map", "10", "kotlin")
            httpPost("/map/$run-map?field=9", "go")
            val both = """{"10":"kotlin","9":"go"}"""
            waitFor("one map") { a.store["$run-map"] == both && httpGet("/kv/$run-map") == both }
            httpPost("/map/$run-map?field=10&op=remove")
            waitFor("the removal") { a.store["$run-map"] == """{"9":"go"}""" }

            // With its author gone, a newcomer gets all of it from the Go node.
            waitFor("every line", 60_000) {
                val newest = httpGet("/chat?limit=500&q=$run")!!
                val older = httpGet("/chat?limit=500&q=$run&before=" + Regex("\"next\":\"([^\"]+)").find(newest)!!.groupValues[1])!!
                (newest + older).split("\"text\":\"$run line").size == 601
            }
            a.stop()
            val b = join("two")
            waitFor("the store in parts") { b.store["$run/2499"] == "v2499" && b.store["$run-map"] != null }
            waitFor("the long chat") { b.chatPage(query = "$run line ", limit = 1000).lines.size == 600 }
            assertEquals(List(600) { "$run line $it" }, b.chatPage(query = "$run line ", limit = 1000).lines.map { it.text })
            assertEquals(0, b.metrics.malformedDrops.get() + b.metrics.streamErrors.get())
        } finally {
            nodes.forEach { it.stop() }
            dir.deleteRecursively()
        }
    }

    private fun waitFor(what: String, timeoutMs: Long = 20_000, condition: () -> Boolean) {
        val deadline = System.currentTimeMillis() + timeoutMs
        var lastFailure: Throwable? = null
        while (System.currentTimeMillis() < deadline) {
            val outcome = runCatching(condition)
            if (outcome.getOrDefault(false)) return
            // Keep the last exception: a condition that *throws* every time is
            // a broken probe, not an unmet expectation, and reporting it as
            // "the cluster never did X" sends you to look in the wrong place.
            outcome.exceptionOrNull()?.let { lastFailure = it }
            Thread.sleep(50)
        }
        val because = lastFailure?.let { " (every check threw: $it)" } ?: ""
        throw AssertionError("timed out waiting for $what$because")
    }

    private fun httpGet(path: String): String? = httpBytes(path)?.let { String(it) }

    private fun httpBytes(path: String): ByteArray? {
        val conn = URL("http://$goHttp$path").openConnection() as HttpURLConnection
        return try {
            if (conn.responseCode != 200) null else conn.inputStream.readBytes()
        } finally {
            conn.disconnect()
        }
    }

    private fun httpStatus(path: String, method: String = "GET"): Int {
        val conn = URL("http://$goHttp$path").openConnection() as HttpURLConnection
        conn.requestMethod = method
        return try {
            conn.responseCode
        } finally {
            conn.disconnect()
        }
    }

    private fun httpPut(path: String, body: String) = httpSend("PUT", path, body.toByteArray())

    private fun httpAnswer(path: String, body: String): String {
        val c = URL("http://$goHttp$path").openConnection() as HttpURLConnection
        c.requestMethod = "POST"
        c.doOutput = true
        c.outputStream.use { it.write(body.toByteArray()) }
        return c.inputStream.use { String(it.readBytes()) }
    }

    private fun httpPost(path: String, body: String = "") = httpSend("POST", path, body.toByteArray())

    private fun httpSend(method: String, path: String, body: ByteArray) {
        val conn = (URL("http://$goHttp$path").openConnection() as HttpURLConnection).apply {
            requestMethod = method
            doOutput = true
        }
        try {
            conn.outputStream.use { it.write(body) }
            check(conn.responseCode in 200..299) { "$method $path failed: ${conn.responseCode}" }
        } finally {
            conn.disconnect()
        }
    }
}
