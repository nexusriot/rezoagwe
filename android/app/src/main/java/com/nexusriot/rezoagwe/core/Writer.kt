package com.nexusriot.rezoagwe.core

import com.nexusriot.rezoagwe.proto.WireJson
import java.io.File
import java.io.RandomAccessFile
import java.security.SecureRandom
import kotlinx.serialization.SerialName
import kotlinx.serialization.Serializable
import kotlinx.serialization.decodeFromString
import kotlinx.serialization.encodeToString

/** What every fresh start is a multiple of. A receiver of chat relies on it to tell where a run began. */
internal const val RUN_ALIGN = 1L shl 10

/** How far a fresh start is past the numbers known when the wall clock is of no use. */
private const val MIN_SKIP = 1L shl 24

/**
 * A number past any this node can have used, given the last one it knows of. It
 * follows the wall clock, because the numbers issued after one loss can be lost
 * too, and a fixed distance would then lead to them again.
 */
internal fun freshStart(after: Long, nowMs: Long = System.currentTimeMillis()): Long {
    if (after >= MAX_VERSION_COUNTER) return after
    var start = after - after % RUN_ALIGN + MIN_SKIP
    if (nowMs in 1 until MAX_VERSION_COUNTER / RUN_ALIGN) start = maxOf(start, nowMs * RUN_ALIGN)
    return if (start < MAX_VERSION_COUNTER) start else after // no room left to skip in
}

/**
 * What a clean shutdown leaves in `<state file>.writer`.
 *
 * A counter merges by taking, for each writer, the highest number seen. That is
 * right only while a writer never uses a number twice, and a node that comes
 * back with older state than it had published would: its next increments repeat
 * numbers its peers already hold, and vanish into them.
 *
 * Versions have the same weakness. A node that issues one twice, for different
 * values, splits the cluster on that key: neither value is newer, so neither
 * replica gives way.
 *
 * So has chat: peers drop a line whose number they have already seen.
 *
 * So a node has to tell whether anything was lost. The file holds the clock and
 * the chat number that were saved with the state, and the next start takes it
 * away before relying on it. After a crash the file is not there, and after an
 * older state is put back one of the two differs, since every local change and
 * every line raises one. Either way the node counts under a new writer id — it
 * has one of its own rather than its node id for that reason — and numbers its
 * versions and its chat from a [freshStart].
 */
@Serializable
internal data class WriterFile(
    val writer: String,
    @SerialName("node_id") val nodeId: String,
    val clock: Long,
    @SerialName("chat_seq") val chatSeq: Long = 0,
) {
    /** Vouches for the state to the next start, after a last save that succeeded. */
    fun leave(stateFile: File) = at(stateFile).writeText(WireJson.encodeToString(this))

    companion object {
        private fun at(stateFile: File) = File(stateFile.path + ".writer")

        fun newId(): String = ByteArray(8).also { SecureRandom().nextBytes(it) }.hex()

        /** The id a clean shutdown left for this exact state, or "". The file is gone, durably, on return. */
        fun take(stateFile: File, saved: PersistState?): String {
            val file = at(stateFile)
            if (!file.exists()) return ""
            return try {
                val raw = file.readText()
                // Emptied and synced first: not every system can sync a removal,
                // and one that a power cut undid would hand out the id again.
                RandomAccessFile(file, "rw").use { it.setLength(0); it.fd.sync() }
                if (!file.delete()) return ""
                val w = WireJson.decodeFromString<WriterFile>(raw)
                val same = saved != null && w.nodeId == saved.nodeId &&
                    w.clock == saved.clock && w.chatSeq == saved.chatSeq
                if (same) w.writer else ""
            } catch (_: Exception) {
                ""
            }
        }
    }
}
