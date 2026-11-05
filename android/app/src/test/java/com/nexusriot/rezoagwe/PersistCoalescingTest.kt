package com.nexusriot.rezoagwe

import com.nexusriot.rezoagwe.core.NodeConfig
import com.nexusriot.rezoagwe.core.NodeEngine
import com.nexusriot.rezoagwe.core.PERSIST_DEBOUNCE_MS
import com.nexusriot.rezoagwe.core.Persister
import java.io.File
import java.nio.file.Files
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.SupervisorJob
import kotlinx.coroutines.cancel
import org.junit.After
import org.junit.Assert.assertEquals
import org.junit.Assert.assertTrue
import org.junit.Test

/**
 * Every change used to rewrite the whole state file synchronously on the
 * thread that made it — N writes for an N-entry state sync, on the UDP reader.
 */
class PersistCoalescingTest {
    private val scope = CoroutineScope(SupervisorJob() + Dispatchers.IO)
    private val dir: File = Files.createTempDirectory("rezo-persist").toFile()

    @After
    fun tearDown() {
        scope.cancel()
        dir.deleteRecursively()
    }

    private fun engine(file: File) = NodeEngine(NodeConfig(advertiseHost = "127.0.0.1", port = 3137), file, scope)

    private fun keysOnDisk(file: File): Set<String> = Persister(file).load()?.entries?.keys ?: emptySet()

    @Test
    fun `a burst of changes is one write, not one per change`() {
        val file = File(dir, "node.json")
        val e = engine(file)
        val afterIdentity = e.persistWrites()
        assertEquals("a new identity is written at once", 1L, afterIdentity)

        for (i in 0 until 200) e.set("k$i", "v$i")
        // Nothing was written on the caller's thread.
        assertEquals(afterIdentity, e.persistWrites())

        val deadline = System.currentTimeMillis() + 5_000
        while (keysOnDisk(file).size < 200 && System.currentTimeMillis() < deadline) Thread.sleep(PERSIST_DEBOUNCE_MS / 5)
        assertEquals(200, keysOnDisk(file).size)
        val writes = e.persistWrites() - afterIdentity
        assertTrue("200 changes took $writes writes", writes in 1..3)
    }

    @Test
    fun `stop writes pending changes without waiting for the debounce`() {
        val file = File(dir, "node.json")
        val e = engine(file)
        e.set("late", "v")
        e.stop() // not running: the profile-switch path, which reads health straight after
        assertTrue("stop() left a change unsaved", "late" in keysOnDisk(file))
    }

    @Test
    fun `the identity survives a restart from the coalesced file`() {
        val file = File(dir, "node.json")
        val first = engine(file)
        first.set("k", "v")
        first.flushPersistence()
        val second = engine(file)
        assertEquals(first.nodeId, second.nodeId)
        assertEquals("v", second.store["k"])
    }
}
