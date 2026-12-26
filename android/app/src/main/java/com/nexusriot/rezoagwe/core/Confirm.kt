package com.nexusriot.rezoagwe.core

import com.nexusriot.rezoagwe.proto.CAP_CONFIRM
import com.nexusriot.rezoagwe.proto.Confirm
import com.nexusriot.rezoagwe.proto.Confirmed
import com.nexusriot.rezoagwe.proto.KVUpdate
import com.nexusriot.rezoagwe.proto.Kind
import com.nexusriot.rezoagwe.proto.WireJson
import java.util.concurrent.LinkedBlockingQueue
import java.util.concurrent.TimeUnit
import kotlin.concurrent.thread
import kotlinx.serialization.decodeFromString

/*
 * A write is done as soon as this node has it, and reaches the others a moment
 * later. Whoever wants to know that it would survive this node asks its peers to
 * save it and to say so. That is no vote: two parts of a cluster that do not see
 * each other can each confirm another value. Go's pkg/discovery/node/confirm.go.
 */

internal const val CONFIRM_TIMEOUT_MS = 5_000L
private const val CONFIRM_MAX_TIMEOUT_MS = 60_000L

/** The pause before a peer that could not be reached is asked again. */
private const val CONFIRM_RETRY_MS = 500L

/** What one peer did: [state] is one of [Confirmed]'s, and [reason] says why it does not count. */
data class PeerConfirmation(val addr: String, val nick: String, val state: String = "", val reason: String = "")

/** Which other nodes saved a version of a key. */
data class Confirmation(
    val key: String,
    val version: String,
    /** How many had to, 0 for all. */
    val wanted: Int,
    val confirmed: Int,
    val ok: Boolean,
    /** Only copies that survive a power cut were counted. */
    val synced: Boolean,
    /** Some node has a newer value. */
    val superseded: Boolean,
    val peers: List<PeerConfirmation>,
) {
    fun describe(): String = (
        listOf("${if (wanted > 0 && !ok) "$confirmed of $wanted" else "$confirmed"} other node(s) saved it") +
            peers.map { "${it.nick.ifEmpty { it.addr }}: ${it.reason.ifEmpty { it.state }}" }
        ).joinToString("; ")

    /** For the screen: the count first, and a line for each node. */
    fun lines(): List<String> {
        if (peers.isEmpty()) return listOf("No other node is connected, so only this one has it.")
        val count = if (wanted > 0 && !ok) "Only $confirmed of $wanted" else "$confirmed"
        return listOf("$count other node(s) saved it" + if (superseded) "; one has a newer value already" else "") + peers.map {
            "${it.nick.ifEmpty { it.addr }}: " + it.reason.ifEmpty {
                when (it.state) {
                    Confirmed.SAVED -> "saved it"
                    Confirmed.SYNCED -> "saved it, and it would survive a power cut"
                    else -> it.state
                }
            }
        }
    }
}

private class Answer(val state: String = "", val reason: String = "", val id: String = "")

/**
 * Has peers save an update. Returns once enough of them did, all have answered,
 * or the time is up. Blocking: callers must be off the main thread.
 */
internal fun NodeEngine.confirm(u: KVUpdate, copies: Int, synced: Boolean, timeoutMs: Long): Confirmation {
    val deadline = System.nanoTime() + (if (timeoutMs > 0) timeoutMs else CONFIRM_TIMEOUT_MS).coerceAtMost(CONFIRM_MAX_TIMEOUT_MS) * 1_000_000
    fun left() = (deadline - System.nanoTime()) / 1_000_000
    val asked = peerAddrs().sorted()
    val peers = asked.mapTo(ArrayList()) { PeerConfirmation(it, nickOf(it), reason = "no answer in time") }
    val answers = LinkedBlockingQueue<Pair<Int, Answer>>()
    val threads = asked.mapIndexed { i, addr ->
        thread(isDaemon = true) {
            answers.add(i to runCatching { askToSave(addr, u, ::left) }.getOrElse { Answer(reason = "not reached: ${it.message}") })
        }
    }
    val counted = hashSetOf(nodeId)
    var confirmed = 0
    var superseded = false
    var waiting = threads.size
    while (waiting > 0 && (copies == 0 || confirmed < copies)) {
        val (i, said) = answers.poll(left().coerceAtLeast(0), TimeUnit.MILLISECONDS) ?: break
        waiting--
        var reason = said.reason
        when (said.state) {
            Confirmed.SYNCED, Confirmed.SAVED -> when {
                said.state == Confirmed.SAVED && synced -> reason = "saved, but it would not survive a power cut there"
                counted.add(said.id) -> confirmed++
                else -> reason = "the same node under another address"
            }
            Confirmed.MEMORY -> reason = "it keeps nothing on disk"
            Confirmed.SUPERSEDED -> {
                reason = "it has a newer value for the key"
                superseded = true
            }
        }
        peers[i] = peers[i].copy(state = said.state, reason = reason)
    }
    threads.forEach { it.interrupt() } // ends a pause; an answer that still comes is not waited for
    val ok = if (copies > 0) confirmed >= copies else peers.isNotEmpty() && confirmed == peers.size
    (if (ok) metrics.confirmOk else metrics.confirmFailed).incrementAndGet()
    return Confirmation(u.key, "${u.version.counter}.${u.version.node}", copies, confirmed, ok, synced, superseded, peers)
}

private fun NodeEngine.askToSave(addr: String, u: KVUpdate, left: () -> Long): Answer {
    if (peerCaps[addr]?.contains(CAP_CONFIRM) == false) return Answer(reason = "its version cannot confirm")
    if (!maySend(addr, Kind.CONFIRM)) return Answer(reason = "no approved member is known there")
    while (true) {
        var why = "no answer"
        val frame = roundTrip(addr, confirmMessage(u), left().coerceIn(1, Int.MAX_VALUE.toLong()).toInt()) { why = it }
        if (frame != null && frame.kind == Kind.CONFIRMED) {
            val r = WireJson.decodeFromString<Confirmed>(String(frame.body))
            return Answer(
                state = r.state,
                reason = if (r.state == Confirmed.REFUSED) "it refused: ${r.reason.take(200)}" else "",
                id = if (members.managed) frame.member else r.id, // the first of which it cannot make up
            )
        }
        if (!isRunning || left() <= CONFIRM_RETRY_MS) return Answer(reason = "not reached: $why")
        try {
            Thread.sleep(CONFIRM_RETRY_MS)
        } catch (_: InterruptedException) {
            return Answer(reason = "not reached: $why")
        }
    }
}

/** Takes an update for a peer and saves it. */
internal fun NodeEngine.confirmFor(req: Confirm, member: String): Confirmed {
    fun answer(state: String, reason: String = "") = Confirmed(addr, nodeId, state, reason)
    metrics.confirmServed.incrementAndGet()
    if (!members.writable) return answer(Confirmed.REFUSED, "it is read-only, so nobody could get the value back from it")
    val u = req.update
    if (store.wants(u)) {
        if (members.managed && !members.mayWrite(member)) return answer(Confirmed.REFUSED, "the sender is read-only")
        take(u)
    }
    return when (store.holds(u)) {
        KvStore.Holding.OTHER -> answer(Confirmed.SUPERSEDED)
        KvStore.Holding.NOT -> answer(Confirmed.REFUSED, merge(u).refusal?.explain() ?: "it holds another value under the same version")
        KvStore.Holding.IT -> when (val state = saveNow()) {
            null -> answer(Confirmed.MEMORY)
            "" -> answer(if (syncs) Confirmed.SYNCED else Confirmed.SAVED)
            else -> answer(Confirmed.REFUSED, "it could not save it: $state")
        }
    }
}
