package com.nexusriot.rezoagwe

import java.io.File
import org.junit.Assert.assertTrue
import org.junit.Test

/**
 * A notice must never be an item of a lazy list.
 *
 * Found on the M10: the Keys screen put "guarded write refused" in as the
 * LazyColumn's first item. A lazy list keeps its scroll anchored to the key of
 * the row on screen, so an item inserted above it appears just out of view —
 * with the list at its very top, the refusal was invisible and the edit simply
 * vanished. Nothing renders in a JVM test, so this reads the source, the way
 * [UiThreadingTest] does.
 */
class LazyListNoticeTest {
    private val uiDir = listOf(
        File("src/main/java/com/nexusriot/rezoagwe/ui"),
        File("app/src/main/java/com/nexusriot/rezoagwe/ui"),
    ).first { it.isDirectory }

    /** The text of every `LazyColumn(...) { ... }` / `LazyRow` body in [src]. */
    private fun lazyBodies(src: String): List<String> {
        val out = mutableListOf<String>()
        val start = Regex("""\bLazy(Column|Row)\s*\(""")
        for (m in start.findAll(src)) {
            // Skip the argument list, then take the trailing lambda by brace depth.
            var i = m.range.last
            var depth = 0
            while (i < src.length) {
                if (src[i] == '(') depth++
                if (src[i] == ')') { depth--; if (depth == 0) break }
                i++
            }
            val open = src.indexOf('{', i)
            if (open < 0) continue
            depth = 0
            var j = open
            while (j < src.length) {
                if (src[j] == '{') depth++
                if (src[j] == '}') { depth--; if (depth == 0) break }
                j++
            }
            out += src.substring(open, j + 1)
        }
        return out
    }

    @Test
    fun `no screen renders a notice as a lazy list item`() {
        val offenders = uiDir.listFiles { f -> f.extension == "kt" }!!.flatMap { f ->
            lazyBodies(f.readText())
                .filter { Regex("""\bnotice\b""").containsMatchIn(it) }
                .map { f.name }
        }
        assertTrue("a notice inside a lazy list scrolls out of view in: $offenders", offenders.isEmpty())
    }

    @Test
    fun `the scanner does see a notice placed inside a lazy list`() {
        val bad = """
            LazyColumn(modifier = Modifier.fillMaxSize()) {
                notice?.let { text -> item { Text(text) } }
                items(entries) { }
            }
        """
        assertTrue(lazyBodies(bad).single().contains("notice"))
    }
}
