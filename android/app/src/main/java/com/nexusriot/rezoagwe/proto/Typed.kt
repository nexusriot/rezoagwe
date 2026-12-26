package com.nexusriot.rezoagwe.proto

import kotlinx.serialization.decodeFromString
import java.math.BigInteger

/**
 * Typed values: state-based CRDTs carried in [KVUpdate.value], the twin of Go's
 * pkg/proto/typed.go and the JavaScript typed.js.
 *
 * The state is a string in one canonical form — what JavaScript's
 * JSON.stringify writes for nested arrays, every list sorted by code point —
 * because replicas compare hashes of it.
 *
 *     counter  [["node",added,removed],…]
 *     set      [[["node",seen],…],[["element",[["node",dot],…]],…]]
 *     map      [["field",count,"node","value" or null],…]
 */
object Typed {
    const val COUNTER = "counter"
    const val SET = "set"
    const val MAP = "map"

    /** Bounds every number in a typed state: the largest integer JavaScript holds exactly. */
    const val MAX_COUNT: Long = (1L shl 53) - 1

    class BadState : IllegalArgumentException("not a valid state for its type")
    class Overflow : ArithmeticException("counter is at the largest value the protocol can carry")

    /** Orders types, so replicas creating one key as different types agree. */
    fun rank(type: String): Int = listOf("", COUNTER, SET, MAP).indexOf(type)

    /** Validates a state and returns its canonical form. */
    fun normalize(type: String, state: String): String = when (type) {
        COUNTER -> encodeCounter(parseCounter(state))
        SET -> parseSet(state).encode()
        MAP -> encodeMap(parseMap(state))
        else -> throw BadState()
    }

    /** Joins two states: commutative, associative and idempotent. */
    fun merge(type: String, a: String, b: String): String = when (type) {
        COUNTER -> {
            val out = parseCounter(a)
            for ((node, n) in parseCounter(b)) {
                val mine = out[node] ?: Tally(0, 0)
                out[node] = Tally(maxOf(mine.added, n.added), maxOf(mine.removed, n.removed))
            }
            encodeCounter(out)
        }
        SET -> parseSet(a).merge(parseSet(b)).encode()
        MAP -> {
            val out = parseMap(a)
            for ((name, f) in parseMap(b)) if (out[name]?.let { f.over(it) } != false) out[name] = f
            encodeMap(out)
        }
        else -> throw BadState()
    }

    /** What a reader sees: a counter's total, a set's elements as a JSON array, or a map's fields as an object. An ordinary value is itself. */
    fun render(type: String, state: String): String {
        if (type.isEmpty()) return state
        return try {
            when (type) {
                SET -> sorted(parseSet(state).items.keys).joinToString(",", "[", "]", transform = ::quote)
                MAP -> fields(state).entries.joinToString(",", "{", "}") { (name, value) -> "${quote(name)}:${quote(value)}" }
                else -> parseCounter(state).values.fold(BigInteger.ZERO) { total, n ->
                    total + BigInteger.valueOf(n.added) - BigInteger.valueOf(n.removed)
                }.toString()
            }
        } catch (_: BadState) {
            ""
        }
    }

    /** Adds [delta] as [node]. An empty state is a counter at zero. */
    fun increment(state: String, node: String, delta: Long): String {
        val c = parseCounter(state)
        val n = c[node] ?: Tally(0, 0)
        if (delta < -MAX_COUNT || delta > MAX_COUNT) throw Overflow()
        val next = if (delta < 0) n.copy(removed = n.removed - delta) else n.copy(added = n.added + delta)
        if (next.added > MAX_COUNT || next.removed > MAX_COUNT) throw Overflow()
        c[node] = next
        return encodeCounter(c)
    }

    fun add(state: String, node: String, element: String): String {
        val s = parseSet(state)
        val next = (s.seen[node] ?: 0) + 1
        if (next > MAX_COUNT) throw Overflow()
        s.seen[node] = next
        // The new dot replaces every one this replica has seen for the element;
        // an add it has not seen survives the merge on its own dot.
        s.items[element] = hashMapOf(node to next)
        return s.encode()
    }

    /** Removes the adds this replica has seen; null when the element is absent. */
    fun remove(state: String, element: String): String? {
        val s = parseSet(state)
        return if (s.items.remove(element) == null) null else s.encode()
    }

    /** The fields a map has, sorted. */
    fun fields(state: String): Map<String, String> {
        val m = parseMap(state)
        return sorted(m.keys).mapNotNull { name -> m.getValue(name).value?.let { name to it } }.toMap(LinkedHashMap())
    }

    /** The fields of a map from what [render] made of it, in the same order. */
    fun shown(view: String): Map<String, String> = runCatching { WireJson.decodeFromString<Map<String, String>>(view) }.getOrDefault(emptyMap())

    /** Gives one field of a map a value. An empty state is a map without fields. */
    fun setField(state: String, node: String, name: String, value: String): String {
        val m = parseMap(state)
        m[name] = Field(nextCount(m), node, value)
        return encodeMap(m)
    }

    /** Removes a field; null when it is absent. A marker stays, or an older value would come back. */
    fun removeField(state: String, node: String, name: String): String? {
        val m = parseMap(state)
        if (m[name]?.value == null) return null
        m[name] = Field(nextCount(m), node, null)
        return encodeMap(m)
    }

    /**
     * Whether [state] counts further for one writer than [mine] does. A writer
     * that sees this of itself has lost operations it already published.
     */
    fun ahead(type: String, state: String, mine: String, writer: String): Boolean = try {
        if (type == SET) {
            (parseSet(state).seen[writer] ?: 0) > (parseSet(mine).seen[writer] ?: 0)
        } else if (type == MAP) {
            val held = parseMap(mine)
            parseMap(state).any { (name, f) -> f.node == writer && held[name]?.let { f.over(it) } != false }
        } else {
            val theirs = parseCounter(state)[writer] ?: Tally(0, 0)
            val ours = parseCounter(mine)[writer] ?: Tally(0, 0)
            theirs.added > ours.added || theirs.removed > ours.removed
        }
    } catch (_: BadState) {
        false // a broken state is the merge's to refuse
    }

    /** A field of a map. [value] is null once it was removed. */
    private class Field(val count: Long, val node: String, val value: String?) {
        /** Whether this one wins: the later write, and between writes at the same time any rule everybody shares. */
        fun over(o: Field): Boolean {
            if (count != o.count) return count > o.count
            val byNode = compareWireStrings(node, o.node)
            if (byNode != 0) return byNode > 0
            return value != null && (o.value == null || compareWireStrings(value, o.value) > 0)
        }
    }

    /** Later than every field of the map: a write has to win over all that its writer saw. */
    private fun nextCount(m: Map<String, Field>): Long {
        val last = m.values.maxOfOrNull { it.count } ?: 0
        if (last >= MAX_COUNT) throw Overflow()
        return last + 1
    }

    private fun parseMap(state: String): HashMap<String, Field> {
        val m = HashMap<String, Field>()
        if (state.isEmpty()) return m
        for (row in list(StateReader(state).read())) {
            val (name, count, node, value) = list(row, 4)
            val f = Field(count(count), text(node), if (value === Null) null else text(value))
            if (f.count == 0L || m.put(text(name), f) != null) throw BadState()
        }
        return m
    }

    private fun encodeMap(m: Map<String, Field>): String = sorted(m.keys).joinToString(",", "[", "]") {
        val f = m.getValue(it)
        "[${quote(it)},${f.count},${quote(f.node)},${f.value?.let(::quote) ?: "null"}]"
    }

    /** What the reader gives for null. */
    private object Null

    private data class Tally(val added: Long, val removed: Long)

    private fun parseCounter(state: String): HashMap<String, Tally> {
        val c = HashMap<String, Tally>()
        if (state.isEmpty()) return c
        for (row in list(StateReader(state).read())) {
            val (node, added, removed) = list(row, 3)
            if (c.put(text(node), Tally(count(added), count(removed))) != null) throw BadState()
        }
        return c
    }

    private fun encodeCounter(c: Map<String, Tally>): String = sorted(c.keys).joinToString(",", "[", "]") {
        val n = c.getValue(it)
        "[${quote(it)},${n.added},${n.removed}]"
    }

    /**
     * An observed-remove set without tombstones: [seen] records the latest add
     * known from each node, so a dot it covers that is absent from [items] was
     * removed rather than never heard of.
     */
    private class ElementSet(
        val seen: HashMap<String, Long> = HashMap(),
        val items: HashMap<String, HashMap<String, Long>> = HashMap(),
    ) {
        fun merge(other: ElementSet): ElementSet {
            val out = ElementSet(HashMap(seen))
            for ((node, n) in other.seen) out.seen[node] = maxOf(out.seen[node] ?: 0, n)
            out.keep(this, other)
            out.keep(other, this)
            return out
        }

        /** A dot survives when both sides hold it, or when the side without it has never seen it. */
        private fun keep(from: ElementSet, other: ElementSet) {
            for ((element, dots) in from.items) {
                for ((node, n) in dots) {
                    if (other.items[element]?.get(node) != n && n <= (other.seen[node] ?: 0)) continue
                    val kept = items.getOrPut(element) { HashMap() }
                    kept[node] = maxOf(kept[node] ?: 0, n)
                }
            }
        }

        fun encode(): String = "[${encodeDots(seen)}," +
            sorted(items.keys).joinToString(",", "[", "]") { "[${quote(it)},${encodeDots(items.getValue(it))}]" } + "]"
    }

    private fun encodeDots(d: Map<String, Long>): String =
        sorted(d.keys).joinToString(",", "[", "]") { "[${quote(it)},${d.getValue(it)}]" }

    private fun parseDots(v: Any): HashMap<String, Long> {
        val d = HashMap<String, Long>()
        for (row in list(v)) {
            val (node, n) = list(row, 2)
            if (count(n) == 0L || d.put(text(node), count(n)) != null) throw BadState()
        }
        return d
    }

    private fun parseSet(state: String): ElementSet {
        if (state.isEmpty()) return ElementSet()
        val (seen, items) = list(StateReader(state).read(), 2)
        val s = ElementSet(parseDots(seen))
        for (row in list(items)) {
            val (element, dots) = list(row, 2)
            val d = parseDots(dots)
            if (d.isEmpty() || d.any { (node, n) -> n > (s.seen[node] ?: 0) }) throw BadState()
            if (s.items.put(text(element), d) != null) throw BadState()
        }
        return s
    }

    @Suppress("UNCHECKED_CAST")
    private fun list(v: Any, size: Int = -1): List<Any> {
        if (v !is List<*> || (size >= 0 && v.size != size)) throw BadState()
        return v as List<Any>
    }

    private fun text(v: Any): String = v as? String ?: throw BadState()

    private fun count(v: Any): Long = v as? Long ?: throw BadState()

    private fun sorted(keys: Collection<String>) = keys.sortedWith(::compareWireStrings)

    /** Writes [s] as JSON.stringify would. */
    private fun quote(s: String): String = buildString(s.length + 2) {
        append('"')
        for (c in s) {
            when {
                c == '"' || c == '\\' -> append('\\').append(c)
                c == '\b' -> append("\\b")
                c == '\u000c' -> append("\\f")
                c == '\n' -> append("\\n")
                c == '\r' -> append("\\r")
                c == '\t' -> append("\\t")
                c < ' ' -> append("\\u").append(c.code.toString(16).padStart(4, '0'))
                else -> append(c)
            }
        }
        append('"')
    }

    /**
     * Reads the subset of JSON a state is made of: arrays, strings, null, and
     * numbers written as plain digits. A general parser accepts forms (1.0, 1e3) that
     * the other ports refuse, and a state only some replicas accept never
     * converges.
     */
    private class StateReader(private val s: String) {
        private var i = 0

        fun read(): Any {
            val v = value(0)
            space()
            if (i != s.length) throw BadState()
            return v
        }

        private fun space() {
            while (i < s.length && s[i] in " \t\n\r") i++
        }

        private fun next(): Char = if (i < s.length) s[i++] else throw BadState()

        private fun value(depth: Int): Any {
            space()
            return when (next()) {
                '[' -> if (depth > MAX_DEPTH) throw BadState() else array(depth)
                '"' -> string()
                in '0'..'9' -> number()
                'n' -> if (next() == 'u' && next() == 'l' && next() == 'l') Null else throw BadState()
                else -> throw BadState()
            }
        }

        private fun array(depth: Int): List<Any> {
            val out = ArrayList<Any>()
            space()
            if (i < s.length && s[i] == ']') {
                i++
                return out
            }
            while (true) {
                out.add(value(depth + 1))
                space()
                when (next()) {
                    ',' -> continue
                    ']' -> return out
                    else -> throw BadState()
                }
            }
        }

        private fun number(): Long {
            val start = i - 1
            while (i < s.length && s[i] in '0'..'9') i++
            val digits = s.substring(start, i)
            if (digits.length > 16 || (digits.length > 1 && digits[0] == '0')) throw BadState()
            return digits.toLong().also { if (it > MAX_COUNT) throw BadState() }
        }

        private fun string(): String {
            val out = StringBuilder()
            while (true) {
                val c = next()
                when {
                    c == '"' -> break
                    c < ' ' -> throw BadState()
                    c != '\\' -> out.append(c)
                    else -> when (val e = next()) {
                        '"', '\\', '/' -> out.append(e)
                        'b' -> out.append('\b')
                        'f' -> out.append('\u000c')
                        'n' -> out.append('\n')
                        'r' -> out.append('\r')
                        't' -> out.append('\t')
                        'u' -> {
                            var code = 0
                            repeat(4) { code = code * 16 + Character.digit(next(), 16).also { d -> if (d < 0) throw BadState() } }
                            out.append(code.toChar())
                        }
                        else -> throw BadState()
                    }
                }
            }
            // An unpaired surrogate does not survive the trip through UTF-8.
            return out.toString().also { if (String(it.toByteArray()) != it) throw BadState() }
        }

        private companion object {
            /** Deeper than any state goes, and far short of the stack. */
            const val MAX_DEPTH = 8
        }
    }
}
