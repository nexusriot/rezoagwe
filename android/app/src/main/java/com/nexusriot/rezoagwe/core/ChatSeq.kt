package com.nexusriot.rezoagwe.core

import com.nexusriot.rezoagwe.proto.ChatEntry
import com.nexusriot.rezoagwe.proto.ChatMessage
import com.nexusriot.rezoagwe.proto.MAX_CHAT_PULL

/**
 * A chat broadcast is one datagram per peer and nothing re-sends it.
 * Anti-entropy repairs the KV store because every entry carries a version a
 * digest can compare; a chat line carried nothing, so a dropped one was not
 * merely unrecoverable — it was undetectable. The sender's log showed it sent,
 * every receiver's log simply never had it, and no counter anywhere moved.
 *
 * A per-author sequence is the smallest thing that changes that: it makes a
 * gap nameable, which makes it askable-for, and makes a re-delivery
 * recognisable instead of a second copy of the same line.
 *
 * A port of the Go `chatTracker`; the rules are protocol and must match.
 */

/** Bounds the per-author gap set against a badly unreachable peer. */
const val MAX_TRACKED_GAPS = 512

/** How many times a gap is asked for before it is declared lost. */
const val MAX_PULL_ATTEMPTS = 5

/**
 * Bounds how many authors are followed at once. Every heartbeat from every
 * peer names an author, and a node that restarts without a state file comes
 * back with a *new* id, so the set grows with cluster churn and nothing in the
 * protocol ever shrinks it. The gaps inside each author were bounded from the
 * start; the authors were not.
 */
const val MAX_TRACKED_AUTHORS = 64

/** What a receiver should do with a message it just decoded. */
enum class ChatOutcome {
    /** Not seen before. Append it. */
    ACCEPT,

    /** Had been missing. Append it; the gap closes. */
    FILLED_GAP,

    /**
     * Already held. Dropping it is the point: without a sequence a
     * re-delivery — the repair path's whole job — would append a second copy
     * of a line already on screen.
     */
    DUPLICATE,
}

/** One author's delivery record, for the diagnostics. */
data class ChatGapStat(
    val addr: String,
    val nick: String = "",
    /** Gaps still being asked for — they may yet arrive. */
    val outstanding: Int = 0,
    /** Gaps that will not: the author no longer holds them, or never answered. */
    val lost: Long = 0,
    /** Gaps a pull actually filled, which is the evidence the repair works. */
    val recovered: Long = 0,
)

/**
 * The distance from which a jump means that the author came back from a loss and
 * started a new run of numbers ([freshStart]), not that this many lines are missing.
 */
private const val CHAT_RUN_JUMP = 1L shl 16

/**
 * Where the gap between [last] and a higher [seq] begins. Across the start of a
 * new run only the lines of that run count: the numbers skipped were never used.
 */
private fun firstMissing(last: Long, seq: Long): Long =
    if (seq - last in 0 until CHAT_RUN_JUMP) last + 1 else seq - seq % RUN_ALIGN + 1

/** What to ask for of one author: [seqs] of itself at [addr], and [others] of somebody else who may have them. */
data class ChatPullPlan(val addr: String, val seqs: List<Long>, val others: List<Long> = emptyList(), val author: String = "")

/** The requests to make, and how many lines were given up on just now. */
data class ChatPulls(val plans: List<ChatPullPlan>, val lost: Int)

/**
 * Whether a logged line is one this node wrote, and may therefore serve from a
 * pull.
 *
 * It is the node id that decides, not the address. The id is what the sequence
 * numbering belongs to and it outlives a restart and a change of address; the
 * address is recomputed from whatever interface the device has right now. A
 * phone that loses Wi-Fi falls back to advertising loopback, and anything it
 * says there is stamped with that address — so matching on the address meant
 * the node disowned those lines the moment Wi-Fi came back, and answered the
 * pull for its own seq 7 with "gone for good" while that line was on its own
 * screen. The asker then counts it lost, which is the one outcome this whole
 * mechanism exists to prevent.
 *
 * Address is the fallback for entries written before a chat entry carried an
 * id, and only then: an entry that names a *different* author is hearsay
 * whatever address it arrived under.
 */
fun ownsChatEntry(entryNode: String, entrySender: String, selfId: String, selfAddr: String): Boolean =
    if (entryNode.isNotEmpty()) entryNode == selfId else entrySender.isNotEmpty() && entrySender == selfAddr

private class ChatSenderState(
    var addr: String,
    var last: Long,
    val missing: MutableMap<Long, Int> = mutableMapOf(),
    var lost: Long = 0,
    var recovered: Long = 0,
    /** Orders authors by how recently anything was heard about them. */
    var touched: Long = 0,
    /** Those of [missing] that the author no longer has. */
    val gone: MutableSet<Long> = mutableSetOf(),
) {
    /** Stops waiting for a line, and says whether it did wait. */
    fun drop(seq: Long): Boolean {
        gone.remove(seq)
        return missing.remove(seq) != null
    }
}

/**
 * Follows every author's sequence, independently of the engine, so the rules
 * are testable without a network.
 *
 * Authors are keyed by **node id**, not address: the id is persistent and the
 * address is not, so a node that moves ports stays one author — and a node
 * that restarts with no state file gets a fresh id and is correctly treated as
 * a new one, rather than appearing to rewind its whole conversation.
 */
class ChatTracker {
    private val lock = Any()
    private val senders = mutableMapOf<String, ChatSenderState>()

    /** Orders activity without depending on wall time, which a peer can be wrong about. */
    private var clock = 0L

    /**
     * Marks an author as recently active and trims the set if it has outgrown
     * the bound. The least recently active goes: dropping it is safe, because
     * an author heard from again is simply treated as one newly met, which
     * claims nothing.
     */
    private fun touch(st: ChatSenderState) {
        st.touched = ++clock
        if (senders.size <= MAX_TRACKED_AUTHORS) return
        val oldest = senders.minByOrNull { it.value.touched }?.key ?: return
        senders.remove(oldest)
    }

    /**
     * Records one received broadcast and says what to do with it.
     *
     * An unsequenced message (seq 0 — a direct message, or a peer older than
     * the field) is always accepted and never gap-checked: claiming a gap
     * against a sender that does not number its lines would invent losses on
     * every hop.
     */
    fun observe(m: ChatMessage): ChatOutcome {
        if (m.seq == 0L) return ChatOutcome.ACCEPT
        val author = m.node.ifEmpty { m.sender }
        if (author.isEmpty()) return ChatOutcome.ACCEPT

        synchronized(lock) {
            val st = senders[author]
            if (st == null) {
                // First line ever heard from this author. Whatever came before
                // belongs to a conversation this node was not in, so it is not
                // a gap: a joiner that reported every earlier line as lost
                // would cry wolf on every join.
                senders[author] = ChatSenderState(addr = m.sender, last = m.seq).also { touch(it) }
                return ChatOutcome.ACCEPT
            }
            if (m.sender.isNotEmpty()) st.addr = m.sender
            touch(st)

            when {
                m.seq == st.last + 1 -> {
                    st.last = m.seq
                    return ChatOutcome.ACCEPT
                }
                m.seq > st.last + 1 -> {
                    markMissing(st, firstMissing(st.last, m.seq), m.seq - 1)
                    st.last = m.seq
                    return ChatOutcome.ACCEPT
                }
            }

            // At or below the high-water mark: either the gap we asked for, or
            // a line already held.
            if (st.drop(m.seq)) {
                st.recovered++
                return ChatOutcome.FILLED_GAP
            }
            return ChatOutcome.DUPLICATE
        }
    }

    /**
     * Records lo..hi (inclusive) as gaps, at a cost bounded by MAX_TRACKED_GAPS.
     *
     * The range is whatever the sender claims. Filling it one entry at a time
     * and trimming afterwards let one HELLO with a huge chat_seq allocate
     * hundreds of megabytes under the tracker lock. Only the newest
     * MAX_TRACKED_GAPS survive [trim] anyway, so the rest are counted as lost
     * up front: the same outcome.
     */
    private fun markMissing(st: ChatSenderState, from: Long, hi: Long) {
        if (hi < from) return
        var lo = from
        if (hi - lo >= MAX_TRACKED_GAPS) {
            val skip = hi - lo - MAX_TRACKED_GAPS + 1
            st.lost += skip
            lo += skip
        }
        for (s in lo..hi) st.missing[s] = 0
        trim(st)
    }

    /**
     * Keeps the gap set bounded by dropping the oldest, which are the least
     * likely to still be in the author's ring. They are counted as lost rather
     * than forgotten silently.
     */
    private fun trim(st: ChatSenderState) {
        if (st.missing.size <= MAX_TRACKED_GAPS) return
        val drop = st.missing.keys.sorted().take(st.missing.size - MAX_TRACKED_GAPS)
        for (s in drop) {
            st.drop(s)
            st.lost++
        }
    }

    /**
     * Records what a bulk delivery of history already contains, without
     * claiming anything is missing.
     *
     * Two paths put lines into the log without them arriving one at a time:
     * the state file at startup, and a state-sync snapshot on join. The
     * startup case is the one that matters — a node holding alice's lines 1..5
     * restarts, alice says 6 while it is down, and a fresh tracker treats 7 as
     * the first line it has ever seen from her. Line 6 is then lost in
     * silence, in exactly the situation where a line is most likely to have
     * been missed: the node was not running.
     *
     * It only closes gaps and raises the high-water mark, never invents one: a
     * snapshot is a bounded slice of someone else's ring, so what it leaves
     * out is not evidence of a loss.
     */
    fun seed(entries: List<ChatEntry>) = synchronized(lock) {
        for (e in entries) {
            if (e.seq == 0L) continue
            val author = e.node.ifEmpty { e.sender }
            if (author.isEmpty()) continue
            val st = senders[author]
            if (st == null) {
                senders[author] = ChatSenderState(addr = e.sender, last = e.seq).also { touch(it) }
                continue
            }
            if (e.sender.isNotEmpty() && st.addr.isEmpty()) st.addr = e.sender
            if (st.drop(e.seq)) st.recovered++
            if (e.seq > st.last) st.last = e.seq
        }
    }

    /**
     * Records how far an author says its own numbering has got, from a
     * heartbeat rather than from a line it spoke.
     *
     * Seeding only from the first line an author is *heard* to say conflates a
     * node that was not there when the earlier lines were said, which has
     * nothing to report, with one that was there the whole time and simply did
     * not hear them, which has lost them. Measured on a real cluster: a peer
     * that had never spoken said three lines while one node was off the air,
     * and that node reported nothing.
     *
     * The first announcement only sets the mark — seq 0 included, which is a
     * peer saying it has said nothing yet and is the most useful baseline
     * there is. Later ones name everything in between.
     */
    fun announce(author: String, addr: String, seq: Long) = synchronized(lock) {
        if (author.isEmpty()) return@synchronized
        val st = senders[author]
        if (st == null) {
            senders[author] = ChatSenderState(addr = addr, last = seq).also { touch(it) }
            return@synchronized
        }
        if (addr.isNotEmpty()) st.addr = addr
        touch(st)
        if (seq <= st.last) return@synchronized
        markMissing(st, firstMissing(st.last, seq), seq)
        st.last = seq
    }

    /**
     * Lists the requests worth making now, charging an attempt to each gap it
     * names. A gap asked for [MAX_PULL_ATTEMPTS] times without ever being
     * answered is given up on here — an author that is simply gone would
     * otherwise be asked for the same line on every tick forever.
     *
     * Others are asked too once the author has not answered the first time, and
     * at once when it cannot: when it is no peer now or said that the line is
     * gone. [canAsk], given the author and its address, says whether there are
     * any; a gap nobody can be asked about waits.
     */
    fun pullPlans(isPeer: (String) -> Boolean = { true }, canAsk: (String, String) -> Boolean = { _, _ -> false }): ChatPulls = synchronized(lock) {
        val plans = mutableListOf<ChatPullPlan>()
        var lost = 0
        for ((author, st) in senders) {
            if (st.missing.isEmpty()) continue
            val there = st.addr.isNotEmpty() && isPeer(st.addr)
            val elsewhere = canAsk(author, st.addr)
            if (!there && !elsewhere) continue
            val seqs = mutableListOf<Long>()
            for ((s, attempts) in st.missing.entries.toList()) {
                if (attempts >= MAX_PULL_ATTEMPTS || (s in st.gone && !elsewhere)) {
                    st.drop(s)
                    st.lost++
                    lost++
                } else {
                    seqs += s
                }
            }
            if (seqs.isEmpty()) continue
            seqs.sort()
            val asking = seqs.take(MAX_CHAT_PULL)
            plans += ChatPullPlan(
                addr = st.addr,
                seqs = asking.filter { there && it !in st.gone },
                others = asking.filter { elsewhere && (!there || it in st.gone || st.missing.getValue(it) > 0) },
                author = author,
            )
            for (s in asking) st.missing[s] = st.missing.getValue(s) + 1
        }
        ChatPulls(plans.sortedBy { it.addr }, lost)
    }

    /** Whether a line of an author is missing here. */
    fun waiting(author: String, seq: Long): Boolean = synchronized(lock) { senders[author]?.missing?.containsKey(seq) == true }

    /**
     * Whether this node is waiting for exactly this line from exactly this
     * peer.
     *
     * The gate on the repair channel. A backlog arrives because we asked for
     * something, so anything else in one is not a repair: a reply that
     * introduced a line nobody asked for would let one datagram raise an
     * author's high-water mark arbitrarily, after which every genuine line
     * that author sends sorts below it and is dropped as a duplicate —
     * silencing them, permanently and silently, through the mechanism built to
     * stop chat going missing.
     *
     * The address has to match too: a line that does not prove itself is taken
     * from its author only. See [waiting] for one that does.
     */
    fun expecting(author: String, addr: String, seq: Long): Boolean = synchronized(lock) {
        val st = senders[author] ?: return false
        if (st.addr != addr) return false
        return st.missing.containsKey(seq)
    }

    /**
     * Records lines the author says it no longer holds, so that it is not asked
     * again. Only somebody else can have them now ([pullPlans]).
     */
    fun markUnavailable(addr: String, seqs: List<Long>) = synchronized(lock) {
        for (st in senders.values) {
            if (st.addr != addr) continue
            for (s in seqs) {
                if (s in st.missing) st.gone.add(s)
            }
        }
    }

    /** Every gap still waited on, across all authors. */
    fun outstanding(): Int = synchronized(lock) { senders.values.sumOf { it.missing.size } }

    /** Summarises every author with something to report, stable by address. */
    fun stats(): List<ChatGapStat> = synchronized(lock) {
        senders.values
            .filter { it.missing.isNotEmpty() || it.lost > 0 || it.recovered > 0 }
            .map {
                ChatGapStat(
                    addr = it.addr,
                    outstanding = it.missing.size,
                    lost = it.lost,
                    recovered = it.recovered,
                )
            }
            .sortedBy { it.addr }
    }

    /** Drops an author's bookkeeping, for a peer this node no longer tracks. */
    fun forget(addr: String) = synchronized(lock) {
        senders.entries.removeAll { it.value.addr == addr }
        Unit
    }

    /** Clears everything, for a node that is stopping. */
    fun reset() = synchronized(lock) { senders.clear() }
}
