package com.nexusriot.rezoagwe.proto

import kotlin.math.abs
import kotlin.math.max

/**
 * Draws a text as a QR code, for another phone to read an invitation from the
 * screen. The twin of Go's pkg/qr: byte mode and error correction level M, up to
 * version 20.
 */
object Qr {
    // By version from 1: error correction bytes per block, and blocks.
    private val ECC_PER_BLOCK = intArrayOf(10, 16, 26, 18, 24, 16, 18, 22, 22, 26, 30, 22, 22, 24, 24, 28, 28, 26, 26, 26)
    private val BLOCKS = intArrayOf(1, 1, 1, 2, 2, 4, 4, 4, 5, 5, 5, 8, 9, 9, 10, 10, 11, 13, 14, 16)

    /**
     * The smallest code that holds the text, line by line with # for dark, or null
     * when it is too long. It has no margin; a reader needs one of four modules.
     */
    fun rows(text: String): List<String>? {
        val bytes = text.toByteArray()
        for (v in 1..BLOCKS.size) {
            val countBits = if (v >= 10) 16 else 8
            if (4 + countBits + 8 * bytes.size > 8 * dataBytes(v)) continue
            return draw(v, withEcc(v, content(bytes, countBits, dataBytes(v)))).map { row ->
                row.joinToString("") { if (it) "#" else "." }
            }
        }
        return null
    }

    /** How many modules of a version hold data. */
    private fun rawModules(v: Int): Int {
        var n = (16 * v + 128) * v + 64
        if (v >= 2) {
            val align = v / 7 + 2
            n -= (25 * align - 10) * align - 55
            if (v >= 7) n -= 36
        }
        return n
    }

    private fun dataBytes(v: Int) = rawModules(v) / 8 - ECC_PER_BLOCK[v - 1] * BLOCKS[v - 1]

    private fun content(text: ByteArray, countBits: Int, size: Int): IntArray {
        val bits = ArrayList<Int>()
        fun add(value: Int, n: Int) { for (i in n - 1 downTo 0) bits.add((value shr i) and 1) }
        add(4, 4) // byte mode
        add(text.size, countBits)
        for (b in text) add(b.toInt() and 255, 8)
        add(0, minOf(4, 8 * size - bits.size))
        while (bits.size % 8 != 0) bits.add(0)
        val used = bits.size / 8
        return IntArray(size) { i ->
            if (i < used) (0 until 8).fold(0) { a, k -> a * 2 + bits[8 * i + k] } else if ((i - used) % 2 == 0) 0xec else 0x11
        }
    }

    /** Multiplies in GF(256) over 0x11D. */
    private fun mul(x: Int, y: Int): Int {
        var z = 0
        for (i in 7 downTo 0) {
            z = (z shl 1) xor ((z shr 7) * 0x11d)
            z = z xor (((y shr i) and 1) * x)
        }
        return z and 255
    }

    private fun divisor(degree: Int): IntArray {
        val out = IntArray(degree)
        out[degree - 1] = 1
        var root = 1
        repeat(degree) {
            for (j in 0 until degree) out[j] = mul(out[j], root) xor (if (j + 1 < degree) out[j + 1] else 0)
            root = mul(root, 2)
        }
        return out
    }

    private fun remainder(data: IntArray, div: IntArray): IntArray {
        val out = IntArray(div.size)
        for (b in data) {
            val factor = b xor out[0]
            out.copyInto(out, 0, 1)
            out[out.size - 1] = 0
            for (i in out.indices) out[i] = out[i] xor mul(div[i], factor)
        }
        return out
    }

    /** Splits the data into blocks, adds their error correction, and interleaves them. */
    private fun withEcc(v: Int, data: IntArray): List<Int> {
        val blocks = BLOCKS[v - 1]
        val ecc = ECC_PER_BLOCK[v - 1]
        val raw = rawModules(v) / 8
        val short = blocks - raw % blocks
        val shortLen = raw / blocks - ecc
        val div = divisor(ecc)
        var at = 0
        val parts = List(blocks) { i ->
            val n = shortLen + if (i >= short) 1 else 0
            data.copyOfRange(at, at + n).also { at += n }
        }
        val sums = parts.map { remainder(it, div) }
        val out = ArrayList<Int>()
        for (i in 0..shortLen) for (p in parts) if (i < p.size) out.add(p[i])
        for (i in 0 until ecc) for (s in sums) out.add(s[i])
        return out
    }

    private fun alignments(v: Int, size: Int): List<Int> {
        if (v == 1) return emptyList()
        val n = v / 7 + 2
        val step = (v * 8 + n * 3 + 5) / (n * 4 - 4) * 2
        return List(n) { i -> if (i == 0) 6 else size - 7 - (n - 1 - i) * step }
    }

    private val MASKS: List<(Int, Int) -> Boolean> = listOf(
        { x, y -> (x + y) % 2 == 0 },
        { _, y -> y % 2 == 0 },
        { x, _ -> x % 3 == 0 },
        { x, y -> (x + y) % 3 == 0 },
        { x, y -> (x / 3 + y / 2) % 2 == 0 },
        { x, y -> (x * y) % 2 + (x * y) % 3 == 0 },
        { x, y -> ((x * y) % 2 + (x * y) % 3) % 2 == 0 },
        { x, y -> ((x + y) % 2 + (x * y) % 3) % 2 == 0 },
    )

    private class Canvas(val size: Int) {
        val dark = Array(size) { BooleanArray(size) }

        /** Modules that are no data. */
        val fixed = Array(size) { BooleanArray(size) }

        fun set(x: Int, y: Int, on: Boolean) {
            dark[y][x] = on
            fixed[y][x] = true
        }

        fun format(mask: Int) {
            var rem = mask // level M is 0
            repeat(10) { rem = (rem shl 1) xor ((rem shr 9) * 0x537) }
            val bits = ((mask shl 10) or rem) xor 0x5412
            fun bit(i: Int) = (bits shr i) and 1 == 1
            for (i in 0 until 6) set(8, i, bit(i))
            set(8, 7, bit(6))
            set(8, 8, bit(7))
            set(7, 8, bit(8))
            for (i in 9 until 15) set(14 - i, 8, bit(i))
            for (i in 0 until 8) set(size - 1 - i, 8, bit(i))
            for (i in 8 until 15) set(8, size - 15 + i, bit(i))
            set(8, size - 8, true)
        }

        fun mask(m: Int) {
            for (y in 0 until size) for (x in 0 until size) if (!fixed[y][x] && MASKS[m](x, y)) dark[y][x] = !dark[y][x]
        }

        /** How hard the code is to read. */
        fun penalty(): Int {
            var total = 0
            for (at in listOf<(Int, Int) -> Boolean>({ y, x -> dark[y][x] }, { x, y -> dark[y][x] })) {
                for (a in 0 until size) {
                    fun light(from: Int) = (from until from + 4).none { it in 0 until size && at(a, it) }
                    var run = 0
                    for (b in 0 until size) {
                        run = if (b > 0 && at(a, b) == at(a, b - 1)) run + 1 else 1
                        if (run == 5) total += 3 else if (run > 5) total++
                        // 1011101 with four light modules on a side looks like a corner.
                        if (b + 7 <= size && at(a, b) && !at(a, b + 1) && at(a, b + 2) && at(a, b + 3) && at(a, b + 4) &&
                            !at(a, b + 5) && at(a, b + 6)
                        ) total += (if (light(b - 4)) 40 else 0) + (if (light(b + 7)) 40 else 0)
                    }
                }
            }
            var count = 0
            for (y in 0 until size) for (x in 0 until size) {
                val d = dark[y][x]
                if (d) count++
                if (x > 0 && y > 0 && d == dark[y - 1][x] && d == dark[y][x - 1] && d == dark[y - 1][x - 1]) total += 3
            }
            val all = size * size
            return total + 10 * ((abs(20 * count - 10 * all) + all - 1) / all - 1)
        }
    }

    private fun draw(v: Int, data: List<Int>): Array<BooleanArray> {
        val size = 17 + 4 * v
        val c = Canvas(size)
        for (i in 0 until size) {
            c.set(6, i, i % 2 == 0)
            c.set(i, 6, i % 2 == 0)
        }
        for ((cx, cy) in listOf(3 to 3, size - 4 to 3, 3 to size - 4)) {
            for (dy in -4..4) for (dx in -4..4) {
                val x = cx + dx
                val y = cy + dy
                val d = max(abs(dx), abs(dy))
                if (x in 0 until size && y in 0 until size) c.set(x, y, d != 2 && d != 4)
            }
        }
        val marks = alignments(v, size)
        val last = marks.size - 1
        for ((i, x) in marks.withIndex()) for ((j, y) in marks.withIndex()) {
            if ((i == 0 && (j == 0 || j == last)) || (i == last && j == 0)) continue // a corner
            for (dy in -2..2) for (dx in -2..2) c.set(x + dx, y + dy, max(abs(dx), abs(dy)) != 1)
        }
        c.format(0)
        if (v >= 7) {
            var rem = v
            repeat(12) { rem = (rem shl 1) xor ((rem shr 11) * 0x1f25) }
            val bits = (v shl 12) or rem
            for (i in 0 until 18) {
                val on = (bits shr i) and 1 == 1
                c.set(size - 11 + i % 3, i / 3, on)
                c.set(i / 3, size - 11 + i % 3, on)
            }
        }
        var i = 0
        var right = size - 1
        while (right >= 1) {
            if (right == 6) right = 5
            for (n in 0 until size) {
                val y = if ((right + 1) and 2 == 0) size - 1 - n else n
                for (x in right downTo right - 1) {
                    if (c.fixed[y][x] || i >= 8 * data.size) continue
                    c.dark[y][x] = (data[i shr 3] shr (7 - i % 8)) and 1 == 1
                    i++
                }
            }
            right -= 2
        }
        val best = (0 until 8).minByOrNull { m ->
            c.mask(m)
            c.format(m)
            c.penalty().also { c.mask(m) } // a second time undoes it
        }!!
        c.mask(best)
        c.format(best)
        return c.dark
    }
}
