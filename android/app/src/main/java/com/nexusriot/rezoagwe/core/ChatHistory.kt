package com.nexusriot.rezoagwe.core

import com.nexusriot.rezoagwe.proto.ChatEntry
import com.nexusriot.rezoagwe.proto.ChatKind
import com.nexusriot.rezoagwe.proto.Identity
import com.nexusriot.rezoagwe.proto.MAX_CHAT_HISTORY
import com.nexusriot.rezoagwe.proto.WireJson
import java.io.File
import java.io.FileOutputStream
import java.io.IOException
import java.io.RandomAccessFile
import java.nio.channels.FileChannel
import java.nio.file.StandardOpenOption
import java.security.MessageDigest
import java.util.Base64
import kotlinx.serialization.decodeFromString
import kotlinx.serialization.encodeToString

/** The newest lines, which are also in the state file and on the screen. */
internal const val CHAT_RING = 500

/** A stretch of the history, and the cursor for what is older than it, "" when nothing is. */
data class ChatPage(val lines: List<ChatEntry>, val next: String)

/**
 * The conversation: Go's model/chathistory.go, with the same file.
 *
 * The state holds the last [CHAT_RING] lines and is rewritten as a whole. What is
 * older is only in memory and in a file of its own, one line each, that is
 * appended to. Without a [file] nothing older is kept on disk.
 */
internal class ChatHistory(
    private val file: File? = null,
    keep: Int = 0,
    private val vault: Vault = Vault(),
    private val syncs: Boolean = false,
) {
    private val keep = keep.coerceIn(0, MAX_CHAT_HISTORY)
    private val filed = file != null && this.keep > CHAT_RING
    private val lines = ArrayList<ChatEntry>()

    /** Lines in the file, and the ones that are not yet, in the order they came. */
    private var stored = 0
    private var pending = ArrayList<ChatEntry>()

    /** The file has to be written anew. */
    private var rewrite = false

    /** Whether some peer has given all it had, so that only what is new is asked for. */
    @get:Synchronized @set:Synchronized var full = false

    @get:Synchronized val size: Int get() = lines.size

    /** Whether the file is behind, or not encrypted the way it would be now. */
    @get:Synchronized val owed: Boolean get() = filed && (rewrite || pending.isNotEmpty())

    /** Reads the file, and adds what only the state has. Says what could not be read, having read the rest. */
    @Synchronized fun open(state: List<ChatEntry>): String {
        var problem = ""
        if (filed) {
            try {
                load()
            } catch (e: IOException) {
                problem = e.message ?: e.javaClass.simpleName
            }
            full = lines.isNotEmpty()
            merge(state)
        } else {
            file?.delete() // kept no longer
            lines.addAll(state)
        }
        trim()
        return problem
    }

    private fun load() {
        if (!file!!.exists()) return
        val data = file.readBytes()
        var bad = 0
        var start = 0
        for (end in data.indices) {
            if (data[end] != '\n'.code.toByte()) continue
            stored++
            try {
                val (entry, current) = decode(data.copyOfRange(start, end))
                if (!current) rewrite = true
                lines.add(entry)
            } catch (_: Exception) {
                bad++
            }
            start = end + 1
        }
        if (start < data.size) rewrite = true // cut off while it was written
        // Recovered lines are appended late. The sort keeps the order within a second.
        lines.sortWith { a, b ->
            val byTime = a.ts.compareTo(b.ts)
            if (byTime != 0 || a.sender != b.sender || a.seq == 0L || b.seq == 0L) byTime else a.seq.compareTo(b.seq)
        }
        if (bad == 0) return
        rewrite = true
        val backup = File("${file.path}.corrupt-${System.currentTimeMillis()}")
        try {
            backup.writeBytes(data)
        } catch (e: IOException) {
            throw IOException("chat history: $bad line(s) cannot be read, and setting them aside failed: ${e.message}")
        }
        throw IOException("chat history: $bad line(s) cannot be read; the file as it was is ${backup.path}")
    }

    private fun decode(line: ByteArray): Pair<ChatEntry, Boolean> {
        val raw = if (line.isNotEmpty() && line[0] == '{'.code.toByte()) line else Base64.getDecoder().decode(line)
        val opened = vault.open(Vault.CHAT, raw)
        return WireJson.decodeFromString<ChatEntry>(String(opened.plain, Charsets.UTF_8)) to opened.current
    }

    private fun encode(entries: List<ChatEntry>): ByteArray = buildString {
        for (e in entries) {
            val line = WireJson.encodeToString(e)
            append(if (vault.seals) Base64.getEncoder().encodeToString(vault.seal(Vault.CHAT, line.toByteArray())) else line).append('\n')
        }
    }.toByteArray()

    /** Brings the file up to date. The persister calls it as part of every save, one at a time. */
    fun save() {
        val taken: Int
        val whole: Boolean
        val write: List<ChatEntry>
        val after: Int
        synchronized(this) {
            if (!owed) return
            taken = pending.size
            // A quarter more than is kept may pile up, so that not every line costs a new file.
            whole = rewrite || stored + taken > keep + keep / 4
            write = ArrayList(if (whole) lines else pending)
            after = if (whole) lines.size else stored + taken
        }
        try {
            file!!.parentFile?.mkdirs()
            if (whole) replace(encode(write)) else append(encode(write))
        } catch (e: Exception) {
            throw IOException("chat history: ${e.message}", e)
        }
        synchronized(this) {
            pending = ArrayList(pending.subList(taken, pending.size))
            stored = after
            if (whole) rewrite = false
        }
    }

    private fun replace(data: ByteArray) {
        val tmp = File(file!!.path + ".tmp")
        FileOutputStream(tmp).use { it.write(data); if (syncs) it.fd.sync() }
        if (!tmp.renameTo(file)) throw IOException("rename failed")
        if (syncs) FileChannel.open(file.absoluteFile.parentFile!!.toPath(), StandardOpenOption.READ).use { it.force(true) }
    }

    private fun append(data: ByteArray) = RandomAccessFile(file!!, "rw").use { f ->
        val before = f.length()
        f.seek(before)
        try {
            f.write(data)
            if (syncs) f.fd.sync()
        } catch (e: Exception) {
            f.setLength(before) // a retry must not follow half a line
            throw e
        }
    }

    private fun note(e: ChatEntry) {
        if (filed) pending.add(e)
    }

    private fun trim() {
        val over = lines.size - maxOf(CHAT_RING, keep)
        if (over > 0) lines.subList(0, over).clear()
    }

    @Synchronized fun add(e: ChatEntry) {
        lines.add(e)
        note(e)
        trim()
    }

    /**
     * Puts a line where it belongs by time. Timestamps are whole seconds, so lines
     * of one author in the same second go by their sequence.
     */
    @Synchronized fun insert(e: ChatEntry) {
        var i = lines.size
        while (i > 0) {
            val prev = lines[i - 1]
            if (prev.ts < e.ts || (prev.ts == e.ts && !(prev.sender == e.sender && prev.seq > e.seq))) break
            i--
        }
        lines.add(i, e)
        note(e)
        trim()
    }

    /**
     * Adds what a history has over the log, in time order, and says if it did.
     *
     * Counted, not a set. Two identical lines are two things that were said:
     * nothing in a chat entry distinguishes them, so a set keeps one, and saying
     * "ok" twice in the same second lost one of them on the next state sync.
     */
    @Synchronized fun merge(history: List<ChatEntry>): Boolean {
        // Lines that are alike have the same time, so the rest need not be looked at.
        val times = history.mapTo(HashSet()) { it.ts }
        val held = HashMap<ChatEntry, Int>()
        for (e in lines) if (e.ts in times) held.merge(e.bare(), 1, Int::plus)
        val offered = HashMap<ChatEntry, Int>()
        for (e in history) offered.merge(e.bare(), 1, Int::plus)
        val before = lines.size
        for (e in history) {
            val bare = e.bare()
            val have = held[bare] ?: 0
            if (offered.getValue(bare) <= have) continue
            held[bare] = have + 1
            lines.add(e)
            note(e)
        }
        if (lines.size == before) return false
        lines.sortBy { it.ts }
        trim()
        return true
    }

    @Synchronized fun recent(): List<ChatEntry> = ArrayList(lines.subList(maxOf(0, lines.size - CHAT_RING), lines.size))

    /**
     * Up to [limit] lines older than a cursor, oldest first, whose text or nickname
     * contains a text in any case. No cursor starts at the newest.
     *
     * The cursor names the last line that was looked at, so lines that arrive or
     * are recovered between two pages move nothing.
     */
    @Synchronized fun page(before: String = "", query: String = "", limit: Int = 100): ChatPage {
        val found = ArrayList<ChatEntry>()
        var i = if (before.isEmpty()) lines.size else at(before)
        while (--i >= 0) {
            if (found.size == limit) return ChatPage(found.reversed(), cursor(i + 1))
            val e = lines[i]
            if (query.isEmpty() || e.text.contains(query, ignoreCase = true) || e.nick.contains(query, ignoreCase = true)) found.add(e)
        }
        return ChatPage(found.reversed(), "")
    }

    /** A line by its time, its hash, and how many like it come after it: the same thing can be said twice in one second. */
    private fun cursor(at: Int): String {
        val e = lines[at]
        val bare = e.bare()
        val same = (at + 1 until lines.size).count { lines[it].ts == e.ts && lines[it].bare() == bare }
        return "${e.ts}.${sum(bare)}.$same"
    }

    /** The line of a cursor. One that is no longer kept was the oldest, so nothing is left before it. */
    private fun at(cursor: String): Int {
        val (ts, hash, after) = requireNotNull(CURSOR.matchEntire(cursor)) { "malformed chat cursor" }.destructured
        var same = after.toInt()
        for (i in lines.indices.reversed()) {
            if (lines[i].ts == ts.toLong() && sum(lines[i].bare()) == hash && same-- == 0) return i
        }
        return 0
    }

    /**
     * The history a joiner may have: no direct messages, which are nobody else's
     * business, and no notices, which each node makes for itself.
     */
    @Synchronized fun shared(since: Long, limit: Int): List<ChatEntry> =
        lines.asReversed().asSequence().filter { it.ts >= since && said(it) }.take(limit).toList().reversed()

    /** How many lines this node keeps, and from when on it may lack some. A first history is asked for whole. */
    @Synchronized fun wanted(): Pair<Int, Long> {
        val last = if (full) lines.lastOrNull(::said) else null
        return maxOf(CHAT_RING, keep) to (last?.let { maxOf(0, it.ts - 3600) } ?: 0)
    }

    /** Lines a filter picks, oldest first. */
    @Synchronized fun filter(pick: (ChatEntry) -> Boolean): List<ChatEntry> = lines.filter(pick)

    /** The member whose signature is on the newest line of an author here, or "". */
    @Synchronized fun member(node: String): String = lines.asReversed().asSequence()
        .filter { it.node == node && it.sig.isNotEmpty() }.map { Identity.chatAuthor(it.message()) }.firstOrNull { it.isNotEmpty() }.orEmpty()

    companion object {
        private val CURSOR = Regex("(-?\\d{1,18})\\.([0-9a-f]+)\\.(\\d{1,9})")

        fun fileFor(stateFile: File) = File(stateFile.path + ".chat")

        fun said(e: ChatEntry) = e.kind == ChatKind.MESSAGE || e.kind == ChatKind.ACTION

        private fun sum(bare: ChatEntry) = MessageDigest.getInstance("SHA-256")
            .digest(WireJson.encodeToString(bare).toByteArray()).hex().take(16)
    }
}
