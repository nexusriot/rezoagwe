package com.nexusriot.rezoagwe.core

import com.nexusriot.rezoagwe.net.MAX_DATAGRAM_PAYLOAD
import com.nexusriot.rezoagwe.proto.KVAction
import com.nexusriot.rezoagwe.proto.KVUpdate
import com.nexusriot.rezoagwe.proto.WireJson
import com.nexusriot.rezoagwe.proto.valueSize
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.delay
import kotlinx.coroutines.launch
import kotlinx.serialization.encodeToString
import java.net.Socket

/** What waits to be sent to one peer, and how sending has gone. */
data class RepairStat(
    val addr: String,
    val queued: Int = 0,
    /** How long the entry next in line has been waiting. */
    val oldestSec: Long = 0,
    val bytes: Long = 0,
    /** Of the current run, or of the last one. */
    val bytesPerSec: Long = 0,
    /** Entries that found the queue full, and ones that could not be sent. A later round finds both again. */
    val deferred: Long = 0,
    val failed: Long = 0,
)

/** What became of one frame. */
enum class RepairSend { SENT, FAILED, REFUSED }

/**
 * Sends repairs, each peer's from a queue and a coroutine of its own, so that
 * one peer taking its time costs the others nothing.
 *
 * Keys are queued rather than entries: a queue holds no values, a key asked for
 * twice is sent once, and what is sent is the entry as it is by then. The same
 * rules as Go's pkg/discovery/node/repairqueue.go.
 */
class RepairQueues(
    private val scope: CoroutineScope,
    /** The most bytes a second all queues together may send, 0 for no limit. */
    rate: Int,
    private val host: Host,
) {
    /** What the queues need of the node they send for. */
    interface Host {
        fun entry(key: String): KVUpdate?
        fun largestValue(peer: String): Int
        fun isPeer(addr: String): Boolean

        /** The frame for a peer, or null when it could not read any of it. */
        fun encode(addr: String, updates: List<KVUpdate>, typed: Boolean): ByteArray?

        /** Sends one frame, handing over the connection first if it takes one. */
        fun send(addr: String, pkt: ByteArray, typed: Boolean, connected: (Socket) -> Unit): RepairSend
        fun deferred(addr: String, count: Int)
        fun sent(bytes: Int)
    }

    class Queue(val addr: String) {
        internal val keys = ArrayDeque<Pair<String, Long>>()
        internal val held = HashSet<String>()

        /** The bytes this queue has been granted; the lowest goes next. */
        internal var share = 0.0
        internal var waiting = false
        internal var running = false

        @Volatile
        internal var cancelled = false
        internal var conn: Socket? = null
        internal var since = 0L
        internal var oldest = 0L
        internal var runBytes = 0L
        internal var bps = 0L
        internal var bytes = 0L
        internal var deferred = 0L
        internal var failed = 0L
    }

    private val lock = Any()
    private val peers = HashMap<String, Queue>()
    private var rate = rate.toDouble()

    // One frame may overdraw this, and the next waits until that is paid off, so
    // frames larger than a second's worth still go.
    private var tokens = 0.0
    private var filled = System.nanoTime()

    // The share of the queue sent from last. One that starts sending starts
    // there, not at zero, or it would be owed all it never asked for.
    private var turn = 0.0

    /** Puts keys in line for a peer. */
    fun add(addr: String, wanted: List<String>) {
        if (addr.isEmpty() || wanted.isEmpty()) return
        var left = 0
        var start: Queue? = null
        synchronized(lock) {
            val q = peers.getOrPut(addr) { Queue(addr) }
            val now = System.nanoTime()
            for (key in wanted) {
                if (key in q.held) continue
                if (q.held.size >= MAX_QUEUED) {
                    left++
                    continue
                }
                q.held += key
                q.keys.addLast(key to now)
            }
            q.deferred += left
            if (!q.running && q.keys.isNotEmpty()) {
                q.running = true
                q.since = now
                q.runBytes = 0
                q.share = maxOf(q.share, turn)
                start = q
            }
        }
        if (left > 0) host.deferred(addr, left)
        start?.let { q ->
            scope.launch(Dispatchers.IO) {
                try {
                    run(q)
                } finally {
                    synchronized(lock) { if (q.running) drop(q) } // it failed, or the scope ended
                }
            }
        }
    }

    /** Drops what is queued for a peer, and cuts off what is being sent. */
    fun cancel(addr: String) = synchronized(lock) { peers[addr]?.let { drop(it) } ?: Unit }

    fun cancelAll() = synchronized(lock) { peers.values.toList().forEach { drop(it) } }

    private fun drop(q: Queue) {
        if (peers[q.addr] === q) peers.remove(q.addr)
        q.cancelled = true
        // Closing a socket that is being written to can wait for the writer.
        q.conn?.let { conn -> kotlin.concurrent.thread(isDaemon = true) { runCatching { conn.close() } } }
    }

    fun setRate(bytesPerSec: Int) = synchronized(lock) {
        rate = bytesPerSec.toDouble()
        tokens = 0.0
    }

    /** Sends one peer's queue until it is empty. */
    private suspend fun run(q: Queue) {
        var noStreams = false
        var noStreamsUntil = 0L
        while (!q.cancelled) {
            val (batch, keys) = next(q)
            for (typed in listOf(false, true)) {
                val updates = batch.filter { it.type.isNotEmpty() == typed }
                if (updates.isEmpty()) continue
                val pkt = host.encode(q.addr, updates, typed) ?: continue
                if (noStreams && System.nanoTime() - noStreamsUntil > 0) noStreams = false
                var sent = false
                if (pkt.size <= MAX_DATAGRAM_PAYLOAD || !noStreams) {
                    if (!take(q, pkt.size)) return
                    val outcome = host.send(q.addr, pkt, typed) { conn ->
                        synchronized(lock) {
                            q.conn = conn
                            if (q.cancelled) runCatching { conn.close() }
                        }
                    }
                    synchronized(lock) { q.conn = null }
                    if (outcome == RepairSend.REFUSED) {
                        noStreams = true
                        noStreamsUntil = System.nanoTime() + NO_STREAMS_NANOS
                    }
                    sent = outcome == RepairSend.SENT
                }
                synchronized(lock) {
                    if (sent) {
                        q.bytes += pkt.size
                        q.runBytes += pkt.size
                    } else {
                        q.failed += updates.size
                    }
                }
                if (sent) host.sent(pkt.size)
            }
            val peer = host.isPeer(q.addr) // asked before taking the lock: the node may hold its own while it cancels
            synchronized(lock) {
                q.held -= keys.toSet()
                q.bps = speed(q)
                if (q.keys.isEmpty() || q.cancelled) {
                    q.running = false
                    if (!peer) drop(q) // no departure will
                    return
                }
            }
        }
    }

    private fun speed(q: Queue): Long {
        val nanos = System.nanoTime() - q.since
        return if (nanos <= 0) 0 else (q.runBytes * 1e9 / nanos).toLong()
    }

    /** Takes one frame's worth of keys off a queue and reads what the store holds for them now. */
    private fun next(q: Queue): Pair<List<KVUpdate>, List<String>> {
        val max = host.largestValue(q.addr)
        val batch = ArrayList<KVUpdate>()
        val keys = ArrayList<String>()
        var size = 0
        while (keys.size < BATCH_ENTRIES) {
            val (key, at) = synchronized(lock) { q.keys.firstOrNull() } ?: break
            if (keys.isEmpty()) synchronized(lock) { q.oldest = at }
            val u = host.entry(key)
            // One over the peer's own limit would only be refused there.
            if (u != null && !(u.action == KVAction.SET && max > 0 && valueSize(u.value) > max)) {
                val bytes = WireJson.encodeToString(u).toByteArray(Charsets.UTF_8).size + 1
                if (batch.isNotEmpty() && size + bytes > BATCH_BYTES) break
                size += bytes
                batch += u
            }
            synchronized(lock) { q.keys.removeFirst() }
            keys += key
        }
        return batch to keys
    }

    /**
     * Waits until a queue may send size bytes, or gives false when it was
     * cancelled first. Of the queues waiting, the one that has been granted the
     * fewest bytes goes first, so a peer that needs large values gets no more
     * than one that does not.
     */
    private suspend fun take(q: Queue, size: Int): Boolean {
        while (!q.cancelled) {
            val wait = grant(q, size, System.nanoTime())
            if (wait == 0L) return true
            // In steps, so that a cancelled queue or a new limit is noticed.
            delay(minOf(wait, 200))
        }
        return false
    }

    /** Gives a queue its turn, or says in how many milliseconds to ask again. */
    internal fun grant(q: Queue, size: Int, nowNanos: Long): Long = synchronized(lock) {
        if (rate <= 0) return 0
        // A tenth of a second is the most that builds up while nothing is sent.
        tokens = minOf(rate / 10, tokens + rate * (nowNanos - filled) / 1e9)
        filled = nowNanos
        q.waiting = true
        if (tokens <= 0) return maxOf(1L, kotlin.math.ceil(-tokens / rate * 1000).toLong())
        if (peers.values.any { it !== q && it.waiting && it.share < q.share }) return 2 // it is about to take its turn
        q.waiting = false
        turn = q.share
        q.share += size
        tokens -= size
        return 0
    }

    /** The queues, by address. */
    fun stats(): List<RepairStat> = synchronized(lock) {
        val now = System.nanoTime()
        peers.values.sortedBy { it.addr }.map { q ->
            RepairStat(
                addr = q.addr,
                queued = q.held.size,
                oldestSec = if (q.running && q.oldest != 0L) (now - q.oldest) / 1_000_000_000 else 0,
                bytes = q.bytes,
                bytesPerSec = if (q.running) speed(q) else q.bps,
                deferred = q.deferred,
                failed = q.failed,
            )
        }
    }

    /** For tests: a queue known to the scheduler that sends nothing by itself. */
    internal fun idle(addr: String): Queue = synchronized(lock) { peers.getOrPut(addr) { Queue(addr) } }

    companion object {
        /** Soft byte budget and entry cap for one frame. */
        private const val BATCH_BYTES = 48 * 1024
        private const val BATCH_ENTRIES = 64

        /** The most keys that wait for one peer. What does not fit is found again by a later anti-entropy round. */
        const val MAX_QUEUED = 1024

        /**
         * How long large entries are skipped for a peer that would not take a
         * connection. Each attempt can cost the whole dial timeout, and what fits
         * a datagram must not wait for that. A later round finds them again.
         */
        private const val NO_STREAMS_NANOS = 30_000_000_000L
    }
}
