package com.nexusriot.rezoagwe

import com.nexusriot.rezoagwe.core.KvStore
import com.nexusriot.rezoagwe.core.Limits
import com.nexusriot.rezoagwe.core.MAX_VERSION_COUNTER
import com.nexusriot.rezoagwe.core.Refusal
import com.nexusriot.rezoagwe.core.WriteOptions
import com.nexusriot.rezoagwe.proto.Digest
import com.nexusriot.rezoagwe.proto.KVAction
import com.nexusriot.rezoagwe.proto.KVUpdate
import com.nexusriot.rezoagwe.proto.KeyVersion
import com.nexusriot.rezoagwe.proto.Version
import org.junit.Assert.assertEquals
import org.junit.Assert.assertFalse
import org.junit.Assert.assertNotNull
import org.junit.Assert.assertNull
import org.junit.Assert.assertNotEquals
import org.junit.Assert.assertTrue
import org.junit.Test

class KvStoreTest {

    @Test
    fun applyIsLastWriteWins() {
        val kv = KvStore("self")
        kv.write("k", "local")

        assertFalse(
            "an older version must not win",
            kv.apply(KVUpdate(KVAction.SET, "k", "stale", Version(0, "peer"))),
        )
        assertEquals("local", kv["k"])

        assertTrue(kv.apply(KVUpdate(KVAction.SET, "k", "fresh", Version(9, "peer"))))
        assertEquals("fresh", kv["k"])
    }

    @Test
    fun tombstoneBlocksStaleResurrect() {
        val kv = KvStore("self")
        kv.apply(KVUpdate(KVAction.SET, "k", "v", Version(2, "a")))
        kv.apply(KVUpdate(KVAction.DELETE, "k", "", Version(5, "a")))
        assertNull(kv["k"])

        kv.apply(KVUpdate(KVAction.SET, "k", "zombie", Version(3, "b")))
        assertNull("a stale set must not resurrect a deleted key", kv["k"])

        kv.apply(KVUpdate(KVAction.SET, "k", "back", Version(6, "b")))
        assertEquals("back", kv["k"])
    }

    @Test
    fun clockAdvancesOnApply() {
        val kv = KvStore("self")
        kv.apply(KVUpdate(KVAction.SET, "k", "v", Version(100, "peer")))
        val update = kv.write("mine", "x")!!
        assertTrue("local write must sort after everything seen", update.version.counter > 100)
    }

    /** The Go and Kotlin stores must resolve a conflict the same way, or replicas diverge. */
    @Test
    fun concurrentWritesConvergeOnNodeIdTiebreak() {
        val a = KvStore("node-a")
        val b = KvStore("node-b")

        val fromA = a.write("k", "from-a")!!
        val fromB = b.write("k", "from-b")!!
        a.apply(fromB)
        b.apply(fromA)

        assertEquals(a["k"], b["k"])
        assertEquals("from-b", a["k"])
    }

    @Test
    fun compareAndSwap() {
        val kv = KvStore("self")
        val first = kv.write("lock", "alice")!!

        assertNull(
            "CAS against the wrong version must fail",
            kv.write("lock", "bob", WriteOptions(expect = Version(99, "x"))),
        )
        assertEquals("alice", kv["lock"])

        assertNotNull(kv.write("lock", "bob", WriteOptions(expect = first.version)))
        assertEquals("bob", kv["lock"])
    }

    @Test
    fun compareAndSwapAgainstAbsence() {
        val kv = KvStore("self")
        assertNotNull("claiming a free key must succeed", kv.write("lock", "alice", WriteOptions(expect = Version())))
        assertNull("claiming a held key must fail", kv.write("lock", "bob", WriteOptions(expect = Version())))
        assertEquals("alice", kv["lock"])
    }

    @Test
    fun ttlHidesExpiredKey() {
        var now = 1000L
        val kv = KvStore("self") { now }
        kv.write("session", "token", WriteOptions(expiresAt = 1010))

        assertEquals("token", kv["session"])
        now = 1011
        assertNull("an expired key must read as absent", kv["session"])
        assertEquals(0, kv.size())
    }

    /**
     * Expiry must not bump the Lamport clock: a sweep that outranked a concurrent
     * legitimate write would silently destroy it.
     */
    @Test
    fun sweepKeepsVersion() {
        var now = 1000L
        val kv = KvStore("self") { now }
        val written = kv.write("session", "token", WriteOptions(expiresAt = 1001))!!

        now = 1002
        assertEquals(1, kv.sweepExpired())

        val update = kv.updatesFor(listOf("session")).single()
        assertEquals(KVAction.DELETE, update.action)
        assertEquals(written.version, update.version)

        kv.write("session", "fresh")
        assertEquals("a later write must still beat the swept tombstone", "fresh", kv["session"])
    }

    @Test
    fun gcReclaimsOldTombstonesOnly() {
        var now = 1000L
        val kv = KvStore("self") { now }
        kv.write("a", "1")
        kv.remove("a")
        kv.write("b", "2")

        assertEquals(0, kv.gcTombstones(3600))
        now = 1000 + 7200
        assertEquals(1, kv.gcTombstones(3600))
        assertEquals(0, kv.tombstones())
        assertEquals("2", kv["b"])
    }

    @Test
    fun digestPaginatesTheKeyspace() {
        val kv = KvStore("self")
        listOf("a", "b", "c", "d").forEach { kv.write(it, it) }

        val first = kv.digest("", 2)
        assertEquals(listOf("a", "b"), first.entries.map { it.key })
        assertTrue("a truncated digest must report an upper bound", first.hi.isNotEmpty())

        val second = kv.digest("b", 2)
        assertEquals(listOf("c", "d"), second.entries.map { it.key })
        assertEquals("the final batch reaches the end of the keyspace", "", second.hi)
    }

    @Test
    fun reconcilePushesAndPulls() {
        val local = KvStore("local")
        local.apply(KVUpdate(KVAction.SET, "shared", "new", Version(5, "x")))
        local.apply(KVUpdate(KVAction.SET, "only-local", "v", Version(1, "x")))
        local.apply(KVUpdate(KVAction.SET, "stale-local", "old", Version(1, "x")))

        val (push, pull) = local.reconcile(
            Digest(
                from = "peer",
                entries = listOf(
                    KeyVersion("shared", Version(2, "x")),
                    KeyVersion("stale-local", Version(9, "x")),
                    KeyVersion("only-peer", Version(1, "x")),
                ),
            ),
            maxPush = 100,
            maxPull = 100,
        )

        val pushed = push.map { it.key }.toSet()
        assertTrue("shared" in pushed)
        assertTrue("only-local" in pushed)
        assertFalse("must not push what the peer holds newer", "stale-local" in pushed)
        assertEquals(setOf("stale-local", "only-peer"), pull.toSet())
    }

    /** A key outside the advertised range was simply not reached yet, and must not be pushed. */
    @Test
    fun reconcileRespectsDigestRange() {
        val local = KvStore("local")
        listOf("a" to "1", "m" to "2", "z" to "3").forEach { (k, v) -> local.write(k, v) }

        val (push, _) = local.reconcile(
            Digest(from = "peer", lo = "", hi = "n", entries = listOf(KeyVersion("a", Version(99, "x")))),
            maxPush = 100,
            maxPull = 100,
        )
        assertEquals(listOf("m"), push.map { it.key })
    }

    @Test
    fun historyRecordsWriters() {
        val kv = KvStore("self")
        kv.write("k", "v1")
        kv.apply(KVUpdate(KVAction.SET, "k", "v2", Version(50, "peer")))

        val history = kv.history("k")
        assertEquals(2, history.size)
        assertTrue(history[0].local)
        assertFalse(history[1].local)
        assertEquals("v2", history[1].value)
    }

    @Test
    fun digestRangeBoundsMatchGo() {
        // Lo is exclusive (it is the sender's cursor), hi is exclusive.
        assertFalse(KvStore.inDigestRange("a", "a", ""))
        assertTrue(KvStore.inDigestRange("b", "a", ""))
        assertTrue(KvStore.inDigestRange("b", "a", "c"))
        assertFalse(KvStore.inDigestRange("c", "a", "c"))
    }

    /**
     * apply collapsed "I have something newer" and "I will not hold this at
     * all" into one false, and every caller read the pair as staleness. They
     * need opposite responses — one is last-write-wins working, the other is a
     * replica that cannot converge — so the store has to say which it was.
     */
    @Test
    fun applyWithReasonSeparatesRefusalFromStaleness() {
        val kv = KvStore("n1")
        kv.setLimits(Limits(maxValueBytes = 8, maxKeys = 2))

        assertTrue(kv.applyWithReason(KVUpdate(KVAction.SET, "a", "ok", Version(1, "p"))).applied)

        // Genuinely stale: the store already holds a newer version, no refusal.
        val stale = kv.applyWithReason(KVUpdate(KVAction.SET, "a", "old", Version(0, "p")))
        assertFalse(stale.applied)
        assertNull("a stale update is not a refusal", stale.refusal)

        val tooBig = kv.applyWithReason(
            KVUpdate(KVAction.SET, "b", "far too long to fit", Version(9, "p")),
        )
        assertFalse(tooBig.applied)
        assertEquals(Refusal.TOO_LARGE, tooBig.refusal)

        assertTrue(kv.applyWithReason(KVUpdate(KVAction.SET, "b", "fits", Version(10, "p"))).applied)
        val tooMany = kv.applyWithReason(KVUpdate(KVAction.SET, "c", "fits", Version(11, "p")))
        assertFalse(tooMany.applied)
        assertEquals(Refusal.TOO_MANY_KEYS, tooMany.refusal)

        // apply keeps its Boolean contract for callers that only ask whether
        // the store changed.
        assertFalse(kv.apply(KVUpdate(KVAction.SET, "d", "fits", Version(12, "p"))))
    }

    /**
     * The case the fingerprint was blind to.
     *
     * Two nodes started from copies of one state file share a node id, so
     * their writes to a shared key carry the *same* version. Neither is newer,
     * so neither replica ever accepts the other and the values stay different
     * for good — and the fingerprint, which folded the version but not the
     * value, reported the two as identical. Measured on a live six-node
     * cluster: 45 seconds of anti-entropy, both sides still split,
     * `converged: true`.
     */
    @Test
    fun `two values at one version do not fingerprint the same`() {
        val ver = Version(100, "00000000-dead-beef")
        val a = KvStore("node-a")
        a.apply(KVUpdate(action = KVAction.SET, key = "race", value = "written-by-A", version = ver))
        val b = KvStore("node-b")
        b.apply(KVUpdate(action = KVAction.SET, key = "race", value = "written-by-B", version = ver))

        assertNotEquals(
            "two replicas holding different values at one version fingerprinted identically",
            a.fingerprint().buckets,
            b.fingerprint().buckets,
        )

        // And the second round names the key rather than reporting a bucket it
        // cannot explain.
        val idx = a.fingerprint().buckets.indices.first {
            a.fingerprint().buckets[it] != b.fingerprint().buckets[it]
        }
        val ea = a.bucketEntries(want = listOf(idx)).single()
        val eb = b.bucketEntries(want = listOf(idx)).single()
        assertEquals("race", ea.key)
        assertEquals("the test is not reproducing the equal-version case", ea.version, eb.version)
        assertTrue(ea.valueHash.isNotEmpty())
        assertNotEquals("the value hashes did not distinguish the two", ea.valueHash, eb.valueHash)
    }

    /**
     * Applying a remote update stores whatever value rides along with a
     * delete, and nothing on the wire guarantees that field is cleared.
     * Folding it in would make two replicas holding the same tombstone report
     * as divergent.
     */
    @Test
    fun `a value carried by a tombstone is not fingerprinted`() {
        val ver = Version(4, "node-a")
        val clean = KvStore("node-a")
        clean.apply(KVUpdate(action = KVAction.DELETE, key = "gone", version = ver, deletedAt = 1700000000))
        val noisy = KvStore("node-b")
        noisy.apply(
            KVUpdate(
                action = KVAction.DELETE, key = "gone", value = "left over",
                version = ver, deletedAt = 1700000000,
            ),
        )

        assertEquals(
            "a value carried by a delete made two identical tombstones look divergent",
            clean.fingerprint().buckets,
            noisy.fingerprint().buckets,
        )
    }

    // Found on a three-node cluster of real hardware: a value holding an
    // unpaired surrogate written on the desktop client reached the Go node as
    // U+FFFD and this one as "?" — three different values at one version, which
    // anti-entropy compares and is right to call agreement. Nothing can then
    // repair it.
    private val lone = "blob-" + '\uD800' + "-end"

    @Test
    fun refusesAValueThatCannotSurviveTheWire() {
        val kv = KvStore("n1")
        assertEquals(Refusal.NOT_REPRESENTABLE, kv.admit("k", lone))
        assertNull(kv.write("k", lone))
        assertNull("a refused value was stored anyway", kv.get("k"))
    }

    @Test
    fun refusesAKeyThatCannotSurviveTheWire() {
        val kv = KvStore("n1")
        assertNull(kv.write(lone, "fine"))
        assertTrue(kv.entries().isEmpty())
    }

    // A delete carries a key and no value, so it skips the value checks — and a
    // mangled key tombstones a different key on every other replica.
    @Test
    fun refusesADeleteWithAnUnrepresentableKey() {
        val kv = KvStore("n1")
        assertNull(kv.remove(lone))
        kv.write("ordinary", "v")
        assertNotNull("an ordinary delete must still work", kv.remove("ordinary"))
    }

    @Test
    fun refusesARemoteUpdateThatCannotSurviveTheWire() {
        val kv = KvStore("n1")
        val outcome = kv.applyWithReason(
            KVUpdate(action = KVAction.SET, key = "k", value = lone, version = Version(9, "peer")),
        )
        assertFalse(outcome.applied)
        assertEquals(Refusal.NOT_REPRESENTABLE, outcome.refusal)
    }

    // The refusal is about bytes that cannot arrive as they left, not about
    // bytes that look unusual.
    @Test
    fun stillAcceptsAwkwardButValidValues() {
        val kv = KvStore("n1")
        for (value in listOf("", "plain", "h\u00e9llo", "\uD83D\uDE42", "\u65E5\u672C\u8A9E", "\u0000\u0001", "a\nb", "\uFFFD")) {
            assertNotNull("refused ${value.toByteArray().toList()}", kv.write("k:$value", value))
            assertEquals(value, kv.get("k:$value"))
        }
    }

    // Mirrors Go's clockcap_test.go: one update with a huge counter used to
    // leave the clock where no later local write could follow it.
    @Test
    fun `an update past the counter ceiling is refused and leaves writes working`() {
        val kv = KvStore("me")
        for (c in listOf(Long.MAX_VALUE, MAX_VERSION_COUNTER + 1, -1L)) {
            val out = kv.applyWithReason(KVUpdate(KVAction.SET, "k", "v", Version(c, "evil")))
            assertFalse(out.applied)
            assertEquals(Refusal.IMPLAUSIBLE_VERSION, out.refusal)
        }
        assertNotNull("local write after a refused update", kv.write("k", "mine"))
        assertEquals(1L, kv.entry("k")!!.version.counter)
    }

    @Test
    fun `the clock stops at the ceiling instead of overflowing`() {
        val kv = KvStore("me")
        assertTrue(kv.apply(KVUpdate(KVAction.SET, "k", "v", Version(MAX_VERSION_COUNTER, "p"))))
        assertNull(kv.write("j", "x"))
    }
}
