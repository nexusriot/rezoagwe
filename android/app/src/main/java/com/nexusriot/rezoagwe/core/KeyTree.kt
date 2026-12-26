package com.nexusriot.rezoagwe.core

import com.nexusriot.rezoagwe.proto.TREE_DEPTH
import com.nexusriot.rezoagwe.proto.TreeNode
import java.security.MessageDigest
import java.util.Base64

internal const val TREE_HASH_BYTES = 16

private val HEX = "0123456789abcdef".toCharArray()

internal fun ByteArray.hex(from: Int = 0, to: Int = size): String = buildString((to - from) * 2) {
    for (i in from until to) append(HEX[(this@hex[i].toInt() shr 4) and 15]).append(HEX[this@hex[i].toInt() and 15])
}

/**
 * A fixed three-level tree over the hash of the key name, the twin of Go's
 * keyTree. Each node folds, by XOR, the hashes of the entries beneath it, so it
 * does not depend on the order they were learned in and is updated in place:
 * comparing two stores costs what differs between them, not what they hold.
 *
 * Not synchronised: the store calls it under its own lock.
 */
internal class KeyTree {
    private val hashes = ByteArray(NODES * TREE_HASH_BYTES)
    private val counts = IntArray(NODES)

    /** leaf → key → the hash folded in for it. */
    private val leaves = HashMap<Int, HashMap<String, ByteArray>>()

    fun put(key: String, hash: ByteArray) {
        val leaf = leafOf(key)
        leaves.getOrPut(leaf) { HashMap() }.put(key, hash)?.let { fold(leaf, it, -1) }
        fold(leaf, hash, 1)
    }

    fun drop(key: String) {
        val leaf = leafOf(key)
        leaves[leaf]?.remove(key)?.let { fold(leaf, it, -1) }
    }

    /** Null for a prefix this tree does not have. */
    fun node(prefix: String): TreeNode? {
        val pos = locate(prefix) ?: return null
        val i = LEVEL_START[prefix.length] + pos
        return TreeNode(prefix, hashes.hex(i * TREE_HASH_BYTES, (i + 1) * TREE_HASH_BYTES), counts[i])
    }

    /**
     * One level of the tree, for a state request: the hashes of its nodes in
     * order, in base64. It takes the shallowest level with a node per key, and
     * is empty when there is nothing to summarise.
     */
    fun summary(maxDepth: Int): String {
        if (counts[0] == 0) return ""
        var depth = 1
        while (depth < maxDepth && (1 shl (4 * depth)) < counts[0]) depth++
        val from = LEVEL_START[depth] * TREE_HASH_BYTES
        return Base64.getEncoder().encodeToString(hashes.copyOfRange(from, from + (TREE_HASH_BYTES shl (4 * depth))))
    }

    /** Every key where this tree differs from a summary of another; null when it is not a summary. */
    fun keysBeyond(summary: String): List<String>? {
        val theirs = try {
            Base64.getDecoder().decode(summary)
        } catch (_: IllegalArgumentException) {
            return null
        }
        val depth = (1..TREE_DEPTH).firstOrNull { theirs.size == TREE_HASH_BYTES shl (4 * it) } ?: return null
        val from = LEVEL_START[depth] * TREE_HASH_BYTES
        return (0 until (1 shl (4 * depth))).filter { pos ->
            (0 until TREE_HASH_BYTES).any { b ->
                val at = pos * TREE_HASH_BYTES + b
                theirs[at] != hashes[from + at]
            }
        }.flatMap { keysUnder(it.toString(16).padStart(depth, '0')) }
    }

    /** Every key under a prefix, unordered. */
    fun keysUnder(prefix: String): List<String> {
        val pos = locate(prefix) ?: return emptyList()
        val shift = 4 * (TREE_DEPTH - prefix.length)
        return ((pos shl shift) until ((pos + 1) shl shift)).flatMap { leaves[it]?.keys ?: emptySet() }
    }

    private fun fold(leaf: Int, hash: ByteArray, delta: Int) {
        for (level in 0..TREE_DEPTH) {
            val i = LEVEL_START[level] + (leaf shr (4 * (TREE_DEPTH - level)))
            for (b in 0 until TREE_HASH_BYTES) {
                val at = i * TREE_HASH_BYTES + b
                hashes[at] = (hashes[at].toInt() xor hash[b].toInt()).toByte()
            }
            counts[i] += delta
        }
    }

    private companion object {
        /** Index of each level's first node: 1 + 16 + 256 + 4096 in all. */
        val LEVEL_START = intArrayOf(0, 1, 17, 273)
        const val NODES = 273 + 4096

        /** The first three hex digits of the hash of a key's name. */
        fun leafOf(key: String): Int {
            val h = MessageDigest.getInstance("SHA-256").digest(key.toByteArray())
            return ((h[0].toInt() and 255) shl 4) or ((h[1].toInt() and 255) shr 4)
        }

        fun locate(prefix: String): Int? {
            if (prefix.length > TREE_DEPTH || prefix.any { it !in '0'..'9' && it !in 'a'..'f' }) return null
            return if (prefix.isEmpty()) 0 else prefix.toInt(16)
        }
    }
}
