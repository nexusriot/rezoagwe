package com.nexusriot.rezoagwe

import com.nexusriot.rezoagwe.core.KvStore
import com.nexusriot.rezoagwe.core.Limits
import com.nexusriot.rezoagwe.core.PersistState
import com.nexusriot.rezoagwe.core.Refusal
import com.nexusriot.rezoagwe.proto.KVUpdate
import com.nexusriot.rezoagwe.proto.TREE_DEPTH
import com.nexusriot.rezoagwe.proto.TreeNode
import com.nexusriot.rezoagwe.proto.Typed
import com.nexusriot.rezoagwe.proto.WireJson
import com.nexusriot.rezoagwe.proto.describeValue
import java.io.File
import kotlinx.serialization.SerialName
import kotlinx.serialization.Serializable
import kotlinx.serialization.decodeFromString
import kotlinx.serialization.encodeToString
import org.junit.Assert.assertEquals
import org.junit.Assert.assertTrue
import org.junit.Test

/**
 * testdata/vectors.json is run by all three implementations; the Go runner
 * (pkg/discovery/model/vectors_test.go) is the one that writes it.
 */
class VectorsTest {
    @Serializable
    private data class Vectors(val typed: List<TypedVector>, val scenarios: List<Scenario>)

    @Serializable
    private data class TypedVector(
        val op: String,
        val type: String,
        val a: String = "",
        val b: String = "",
        val node: String = "",
        val by: Long = 0,
        val arg: String = "",
        val to: String = "",
        val out: String = "",
        val view: String = "",
        val error: Boolean = false,
    )

    @Serializable
    private data class Scenario(val name: String, val limits: StepLimits? = null, val steps: List<Step>, val expect: Expect)

    @Serializable
    private data class StepLimits(
        @SerialName("max_value_bytes") val maxValueBytes: Int = 0,
        @SerialName("max_keys") val maxKeys: Int = 0,
    )

    @Serializable
    private data class Step(
        val op: String,
        val key: String = "",
        val value: String = "",
        val to: String = "",
        val by: Long = 0,
        val update: KVUpdate? = null,
        val result: String,
    )

    @Serializable
    private data class Expect(
        val clock: Long,
        val entries: List<KVUpdate>,
        val views: Map<String, String>,
        val fingerprint: List<String>,
        val tree: List<TreeNode>,
        val summary: String,
    )

    private val vectors: Vectors = WireJson.decodeFromString(
        listOf(File("../testdata/vectors.json"), File("../../testdata/vectors.json")).first { it.exists() }.readText(),
    )

    private fun run(v: TypedVector): String = when (v.op) {
        "normalize" -> Typed.normalize(v.type, v.a)
        "merge" -> Typed.merge(v.type, v.a, v.b)
        "incr" -> Typed.increment(v.a, v.node, v.by)
        "add" -> Typed.add(v.a, v.node, v.arg)
        // The Go function returns the state unchanged when the element is absent.
        "remove" -> Typed.remove(v.a, v.arg) ?: v.a
        "hset" -> Typed.setField(v.a, v.node, v.arg, v.to)
        "hdel" -> Typed.removeField(v.a, v.node, v.arg) ?: v.a
        else -> throw AssertionError("unknown op ${v.op}")
    }

    @Test
    fun `typed vectors`() {
        assertTrue(vectors.typed.isNotEmpty())
        vectors.typed.forEachIndexed { i, v ->
            val out = try {
                run(v)
            } catch (e: Typed.BadState) {
                assertTrue("$i: $v", v.error)
                return@forEachIndexed
            } catch (e: Typed.Overflow) {
                assertTrue("$i: $v", v.error)
                return@forEachIndexed
            }
            assertEquals("$i: $v", false, v.error)
            assertEquals("$i: $v", v.out, out)
            assertEquals("$i: $v", v.view, Typed.render(v.type, out))
        }
    }

    private fun run(kv: KvStore, st: Step): String {
        fun landed(op: KvStore.Operation) = (op.update != null) to op.refusal
        val (applied, refusal) = when (st.op) {
            "set" -> {
                val why = kv.admit(st.key, st.value) ?: if (kv.wrongType(st.key)) Refusal.WRONG_TYPE else null
                (kv.write(st.key, st.value) != null) to why
            }
            "delete" -> (kv.remove(st.key) != null) to null
            "incr" -> landed(kv.increment(st.key, st.by))
            "add" -> landed(kv.addElement(st.key, st.value))
            "remove" -> landed(kv.removeElement(st.key, st.value))
            "hset" -> landed(kv.setField(st.key, st.value, st.to))
            "hdel" -> landed(kv.removeField(st.key, st.value))
            "apply" -> kv.applyWithReason(st.update!!).let { it.applied to it.refusal }
            "sweep" -> (kv.sweepExpired() > 0) to null
            else -> throw AssertionError("unknown op ${st.op}")
        }
        return refusal?.name?.lowercase() ?: if (applied) "applied" else "stale"
    }

    @Test
    fun scenarios() {
        assertTrue(vectors.scenarios.isNotEmpty())
        for (s in vectors.scenarios) {
            val kv = KvStore("self") { 1_800_000_000 }
            s.limits?.let { kv.setLimits(Limits(it.maxValueBytes, it.maxKeys)) }
            kv.treeNode("") // so that what is compared below was maintained, not built at the end
            assertEquals(s.name, s.steps.map { it.result }, s.steps.map { run(kv, it) })
            assertEquals(s.name, s.expect.clock, kv.snapshotState().first)
            // Compared as they travel, not only as objects: field names and omissions are the contract.
            assertEquals(s.name, WireJson.encodeToString(s.expect.entries), WireJson.encodeToString(kv.updates()))
            assertEquals(s.name, s.expect.views, kv.entries().associate { it.key to describeValue(it.value) })
            assertEquals(s.name, s.expect.fingerprint, kv.fingerprint(16, 2).buckets)

            fun walk(prefix: String): List<TreeNode> {
                val n = kv.treeNode(prefix)!!
                if (n.keys == 0) return emptyList()
                return listOf(n) + if (prefix.length < TREE_DEPTH) "0123456789abcdef".flatMap { walk(prefix + it) } else emptyList()
            }
            assertEquals(s.name, s.expect.tree, walk(""))
            assertEquals(s.name, s.expect.summary, kv.treeSummary())
            assertEquals(s.name, 0, kv.updates(s.expect.summary).size)

            val (clock, entries) = kv.snapshotState()
            val saved = WireJson.decodeFromString<PersistState>(
                WireJson.encodeToString(PersistState(nodeId = "self", clock = clock, entries = entries)),
            )
            val reloaded = KvStore("self") { 1_800_000_000 }
            reloaded.loadState(saved.clock, saved.entries)
            assertEquals(s.name, kv.updates(), reloaded.updates())
            assertEquals(s.name, kv.treeNode(""), reloaded.treeNode(""))
        }
    }
}
