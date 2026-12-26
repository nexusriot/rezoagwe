package com.nexusriot.rezoagwe

import com.nexusriot.rezoagwe.core.BootstrapConfig
import com.nexusriot.rezoagwe.core.BootstrapServer
import com.nexusriot.rezoagwe.core.KeyCache
import com.nexusriot.rezoagwe.core.LockedException
import com.nexusriot.rezoagwe.core.NodeConfig
import com.nexusriot.rezoagwe.core.NodeEngine
import com.nexusriot.rezoagwe.core.Profiles
import com.nexusriot.rezoagwe.core.RestoreSession
import com.nexusriot.rezoagwe.core.SecretBox
import com.nexusriot.rezoagwe.core.SecretSettings
import com.nexusriot.rezoagwe.core.Severity
import com.nexusriot.rezoagwe.core.TextStore
import com.nexusriot.rezoagwe.core.Vault
import com.nexusriot.rezoagwe.core.asReport
import com.nexusriot.rezoagwe.core.healthChecks
import java.io.File
import java.util.Base64
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.SupervisorJob
import kotlinx.coroutines.cancel
import kotlinx.serialization.json.Json
import kotlinx.serialization.json.jsonArray
import kotlinx.serialization.json.jsonObject
import kotlinx.serialization.json.jsonPrimitive
import org.junit.After
import org.junit.Assert.assertArrayEquals
import org.junit.Assert.assertEquals
import org.junit.Assert.assertFalse
import org.junit.Assert.assertNotEquals
import org.junit.Assert.assertNull
import org.junit.Assert.assertThrows
import org.junit.Assert.assertTrue
import org.junit.Rule
import org.junit.Test
import org.junit.rules.TemporaryFolder

class VaultTest {
    @get:Rule val temp = TemporaryFolder()
    private val scope = CoroutineScope(SupervisorJob() + Dispatchers.IO)

    @After fun tearDown() = scope.cancel()

    private fun unhex(s: String) = ByteArray(s.length / 2) { s.substring(2 * it, 2 * it + 2).toInt(16).toByte() }

    private fun engine(file: File, vault: Vault, mode: String = "snapshot") =
        NodeEngine(NodeConfig(port = 0, durability = mode), file, scope, vault)

    /** Every file under [dir] that shows the test's data, encoded or not. */
    private fun readable(dir: File): List<File> = dir.walk().filter { it.isFile }.filter { f ->
        f.readText(Charsets.ISO_8859_1).split('\n').any { line ->
            line.contains("visible") || try {
                String(Base64.getDecoder().decode(line), Charsets.ISO_8859_1).contains("visible")
            } catch (_: IllegalArgumentException) {
                false
            }
        }
    }.toList()

    @Test fun `files are sealed the way the Go programs do it`() {
        val file = listOf(File("../../testdata/vault.json"), File("../testdata/vault.json")).first { it.exists() }
        for (v in Json.parseToJsonElement(file.readText()).jsonArray.map { it.jsonObject }) {
            fun text(name: String) = v.getValue(name).jsonPrimitive.content
            val vault = Vault(text("passphrase"))
            val opened = vault.open(text("kind"), unhex(text("sealed")))
            assertArrayEquals(unhex(text("plain")), opened.plain)
            assertTrue(opened.current)
            // Having opened one, the vault goes on with its salt.
            assertArrayEquals(unhex(text("sealed")), vault.seal(text("kind"), opened.plain, unhex(text("nonce"))))
        }
    }

    @Test fun `a missing or wrong key is told from damage`() {
        val sealed = Vault("k").seal(Vault.STATE, "data".toByteArray())
        assertThrows(LockedException::class.java) { Vault().open(Vault.STATE, sealed) }
        assertThrows(LockedException::class.java) { Vault("x", listOf("y")).open(Vault.STATE, sealed) }
        val damaged = sealed.copyOf().also { it[it.size - 1] = (it.last().toInt() xor 1).toByte() }
        assertThrows(java.io.IOException::class.java) { Vault("k").open(Vault.STATE, damaged) }
        assertThrows(java.io.IOException::class.java) { Vault("k").open(Vault.STATE, sealed.copyOf(40)) }
        assertThrows(java.io.IOException::class.java) { Vault("k").open(Vault.ROSTER, sealed) }
        assertFalse(Vault("new", listOf("k")).open(Vault.STATE, sealed).current)
        assertThrows(LockedException::class.java) { Vault(lost = true).seal(Vault.STATE, "x".toByteArray()) }
    }

    @Test fun `a cached key does not outlive its passphrase`() {
        val cache = object : KeyCache {
            val keys = HashMap<String, ByteArray>()
            override fun get(header: String) = keys[header]
            override fun put(header: String, key: ByteArray) { keys[header] = key }
        }
        val sealed = Vault("cached", cache = cache).seal(Vault.STATE, "data".toByteArray())
        assertEquals(1, cache.keys.size)
        assertEquals("data", String(Vault("cached", cache = cache).open(Vault.STATE, sealed).plain))
        assertThrows(LockedException::class.java) { Vault("other", cache = cache).open(Vault.STATE, sealed) }
        cache.keys.keys.toList().forEach { cache.keys[it] = ByteArray(32) }
        assertEquals("data", String(Vault("cached", cache = cache).open(Vault.STATE, sealed).plain))
    }

    @Test fun `stored data is encrypted and decrypted again`() {
        for (mode in listOf("snapshot", "journal", "journal-sync")) {
            val dir = temp.newFolder(mode)
            val file = File(dir, "node.json")
            val first = engine(file, Vault(), mode)
            first.set("visible-key", "visible")
            first.stop()
            assertTrue(readable(dir).isNotEmpty())
            for ((vault, hidden) in listOf(Vault("a") to true, Vault("a") to true, Vault("b", listOf("a")) to true,
                Vault("b") to true, Vault(older = listOf("b")) to false, Vault() to false)) {
                val e = engine(file, vault, mode)
                assertEquals("$mode at the start: ${readable(dir)}", hidden, readable(dir).isEmpty())
                assertEquals(first.nodeId, e.nodeId)
                assertEquals("visible", e.store.get("visible-key"))
                assertTrue(e.diagnostics().asReport(0).contains(if (hidden) "stored data     encrypted" else "not encrypted (Settings)"))
                e.set("visible-late", "visible")
                e.stop()
                assertEquals("$mode at the end: ${readable(dir)}", hidden, readable(dir).isEmpty())
            }
        }
    }

    @Test fun `a locked node does not start or touch its files`() {
        for (mode in listOf("snapshot", "journal")) {
            val dir = temp.newFolder("locked-$mode")
            val file = File(dir, "node.json")
            engine(file, Vault("k"), mode).run { set("visible-key", "visible"); stop() }
            val before = dir.walk().filter { it.isFile }.associate { it.name to it.readBytes().toList() }
            for (vault in listOf(Vault(), Vault("wrong"), Vault(lost = true))) {
                val e = engine(file, vault, mode)
                assertThrows(LockedException::class.java) { e.start() }
                e.set("typed", "meanwhile")
                e.stop()
                val checks = healthChecks(e.diagnostics(), 0)
                assertTrue(checks.any { it.severity == Severity.ERROR && it.title == "The stored data is locked" })
                assertEquals(before, dir.walk().filter { it.isFile }.associate { it.name to it.readBytes().toList() })
            }
            assertTrue(Profiles.opens(dir, Vault(older = listOf("k"))))
            assertFalse(Profiles.opens(dir, Vault(older = listOf("wrong"))))
            assertTrue(Profiles.setAsideLocked(dir, 7).any { it.name == "node.json.locked-7" })
            val fresh = engine(file, Vault("new"), mode)
            assertNull(fresh.store.get("visible-key"))
            assertEquals("", fresh.locked)
        }
    }

    @Test fun `with its key lost a node stores nothing at all`() {
        val dir = temp.newFolder()
        val e = engine(File(dir, "node.json"), Vault(lost = true))
        e.set("visible-key", "visible")
        e.stop()
        assertEquals(emptyList<File>(), readable(dir))
    }

    @Test fun `the roster is encrypted and left alone when locked`() {
        val file = File(temp.newFolder(), "bootstrap.json")
        file.writeText("""{"nodes":[{"addr":"10.0.0.1:1","nick":"visible"}]}""")
        val config = BootstrapConfig(port = 0)
        assertEquals(1, BootstrapServer(config, file, scope, Vault("k")).roster.value.size)
        assertEquals(emptyList<File>(), readable(file.parentFile!!))
        val before = file.readBytes()
        assertThrows(LockedException::class.java) { BootstrapServer(config, file, scope, Vault("x")).start() }
        assertArrayEquals(before, file.readBytes())
        assertEquals("visible", BootstrapServer(config, file, scope, Vault("k")).roster.value.single().nick)
    }

    @Test fun `a restore asks for the password of an encrypted backup`() {
        val node = NodeEngine(NodeConfig(port = 0), null, scope)
        node.set("k", "v")
        val sealed = Vault("pw").seal(Vault.EXPORT, node.export().toByteArray())
        node.set("k", "changed")
        val session = RestoreSession(scope)
        session.open(node, false, false, storageKey = "own") { sealed }
        assertTrue(session.state.value.needsPassword && session.state.value.error.isEmpty())
        session.open(node, false, false, "no")
        assertTrue(session.state.value.needsPassword && session.state.value.error.isNotEmpty())
        session.open(node, false, false, "pw")
        assertEquals("k", session.state.value.plan!!.items.single().key)
        session.clear()
        session.open(node, false, false, storageKey = "pw") { sealed }
        assertEquals(1, session.state.value.plan!!.items.size)
    }

    private class Box : SecretBox {
        var broken = false
        override fun encrypt(text: String) = "!" + text.reversed()
        override fun decrypt(sealed: String) = if (broken) error("broken") else sealed.drop(1).reversed()
    }

    private class Texts : TextStore {
        val map = HashMap<String, String>()
        override fun get(name: String) = map[name]
        override fun put(values: Map<String, String?>): Boolean {
            values.forEach { (k, v) -> if (v == null) map.remove(k) else map[k] = v }
            return true
        }
    }

    @Test fun `keys move into the Keystore and survive it failing`() {
        val texts = Texts()
        SecretSettings(texts, null).setKeys("visible-psk", "")
        assertEquals("visible-psk", texts.map["psk"])
        val box = Box()
        assertEquals("visible-psk", SecretSettings(texts, box).psk)
        assertFalse(texts.map.values.any { "visible" in it })

        box.broken = true
        val s = SecretSettings(texts, box)
        assertEquals(setOf("psk"), s.unreadable)
        s.setKeys("", "other")
        box.broken = false
        assertTrue(s.retry())
        assertEquals("visible-psk", s.psk)
        s.setKeys("", "")
        assertEquals("", SecretSettings(texts, box).psk)
    }

    @Test fun `a storage key that cannot be read is kept when it is replaced`() {
        val texts = Texts()
        val box = Box()
        SecretSettings(texts, box).setStorageKey("first")
        box.broken = true
        val s = SecretSettings(texts, box)
        assertEquals("", s.storageKey)
        s.retireStorageKey(5)
        s.setStorageKey("second")
        box.broken = false
        assertEquals("second", SecretSettings(texts, box).storageKey)
        assertEquals("first", box.decrypt(texts.map.getValue("sealed.storageKey.5")))
        assertNotEquals("", Vault.newKey())
        assertThrows(IllegalStateException::class.java) { SecretSettings(texts, null).setStorageKey("x") }
    }

    @Test fun `older readable copies are named`() {
        val root = temp.newFolder()
        File(root, "node.json").writeText("""{"node_id":"a","clock":1}""")
        val file = File(Profiles.initialize(root, "c"), "node.json")
        File("${file.path}.corrupt-1").writeText("old")
        val e = engine(file, Vault("k"))
        assertEquals(listOf(File(root, "node.json").path, "${file.path}.corrupt-1").sorted(), e.diagnostics().plainFiles.sorted())
    }
}
