package com.nexusriot.rezoagwe.core

import com.nexusriot.rezoagwe.proto.KVAction
import com.nexusriot.rezoagwe.proto.KVUpdate
import com.nexusriot.rezoagwe.proto.Typed
import com.nexusriot.rezoagwe.proto.WireJson
import com.nexusriot.rezoagwe.proto.compareWireStrings
import com.nexusriot.rezoagwe.proto.describeValue
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.Job
import kotlinx.coroutines.delay
import kotlinx.coroutines.flow.MutableStateFlow
import kotlinx.coroutines.flow.StateFlow
import kotlinx.coroutines.flow.asStateFlow
import kotlinx.coroutines.flow.update
import kotlinx.coroutines.launch
import kotlinx.serialization.SerialName
import kotlinx.serialization.Serializable
import kotlinx.serialization.encodeToString
import java.io.InputStream
import java.time.Instant
import java.util.UUID

/** Values this long or longer are shown cut in the list. */
private const val SHOWN_CHARS = 512
private const val PLAN_LIFE_MS = 600_000L

// Each write is a datagram to every peer. Unpaced, a large restore overruns
// their socket buffers and leaves most of the work to anti-entropy.
private const val RESTORE_BURST = 50
private const val RESTORE_PAUSE_MS = 10L

enum class RestoreChange { ADD, OVERWRITE, DELETE }

/** One key whose local state differs from the backup. A null [current] means this node does not hold it. */
data class RestoreItem(
    val key: String,
    val current: KVUpdate?,
    val desired: KVUpdate,
    val change: RestoreChange,
    /** The two as a reader sees them: private values are decrypted, if this node can. */
    val shownCurrent: KVUpdate? = current,
    val shownDesired: KVUpdate = desired,
)

/** What restoring a backup would change here. Making one writes nothing. */
class RestorePlan(
    val nodeId: String,
    val sourceCluster: String,
    val sourceNode: String,
    val createdAtMs: Long,
    val items: List<RestoreItem>,
) {
    val id: String = UUID.randomUUID().toString()
}

/** An export whose entries must be there: a file without them is not an empty backup. */
@Serializable
private data class BackupFile(val node: String = "", val cluster: String = "", val entries: List<KVUpdate>)

class RestoreException(message: String) : Exception(message)

object Restore {
    /** A phone holds the file, its entries and the store at once. */
    const val MAX_BACKUP_BYTES = 32 * 1024 * 1024

    fun read(input: InputStream): ByteArray {
        val out = java.io.ByteArrayOutputStream()
        val buf = ByteArray(64 * 1024)
        while (true) {
            val n = input.read(buf)
            if (n < 0) return out.toByteArray()
            out.write(buf, 0, n)
            if (out.size() > MAX_BACKUP_BYTES) {
                throw RestoreException("The backup is over 32 MiB. Restore it from the desktop app or rezoagwectl")
            }
        }
    }

    fun preview(
        node: NodeEngine,
        data: String,
        deleteMissing: Boolean,
        allowCrossCluster: Boolean,
        nowMs: Long = System.currentTimeMillis(),
    ): RestorePlan {
        val backup = try {
            WireJson.decodeFromString<BackupFile>(data)
        } catch (e: IllegalArgumentException) {
            throw RestoreException("Not a Rezoagwe export: ${e.message.orEmpty().lineSequence().first().take(200)}")
        }
        val cluster = node.config.cluster
        if (backup.cluster != cluster && !allowCrossCluster) {
            throw RestoreException("The backup is from cluster ${backup.cluster.ifEmpty { "(none)" }}, not $cluster. Allow another cluster to restore it here")
        }
        val desired = HashMap<String, KVUpdate>()
        for (raw in backup.entries) {
            val u = normalized(raw, nowMs / 1000)
            if (desired.put(u.key, u) != null) throw RestoreException("The backup holds ${NodeEngine.preview(u.key)} twice")
        }
        val current = node.restorable().associateBy { it.key }
        if (deleteMissing) {
            for ((key, held) in current) {
                if (key !in desired) desired[key] = KVUpdate(action = KVAction.DELETE, key = key, version = held.version)
            }
        }
        val items = desired.values.filter { !same(node.store, current[it.key], it) }.map {
            val held = current[it.key]
            RestoreItem(
                it.key, held, it,
                if (it.deleted) RestoreChange.DELETE else if (held == null) RestoreChange.ADD else RestoreChange.OVERWRITE,
                held?.let(node.store::readable), node.store.readable(it),
            )
        }.sortedWith { a, b -> compareWireStrings(a.key, b.key) }
        return RestorePlan(node.nodeId, backup.cluster, backup.node, nowMs, items)
    }

    private fun normalized(u: KVUpdate, nowSec: Long): KVUpdate {
        fun invalid(): Nothing = throw RestoreException("The backup has an invalid entry: ${NodeEngine.preview(u.key)}")
        if (u.action != KVAction.SET && u.action != KVAction.DELETE) invalid()
        if (!representable(u.key) || !representableValue(u.value) || u.expiresAt < 0) invalid()
        if (u.deleted) return u
        // It would have expired by now, had it stayed where it was.
        if (u.expiresAt in 1..nowSec) return u.copy(action = KVAction.DELETE, value = "", expiresAt = 0)
        if (u.type.isEmpty()) return u
        return try {
            u.copy(value = Typed.normalize(u.type, u.value))
        } catch (_: Typed.BadState) {
            invalid()
        }
    }

    /** The same private value is never encrypted the same way twice, and an older backup may have it in plain. */
    private fun same(store: KvStore, held: KVUpdate?, to: KVUpdate): Boolean = held != null && held.action == to.action &&
        (to.deleted || (held.type == to.type && held.expiresAt == to.expiresAt &&
            (held.value == to.value || store.readable(held).value == store.readable(to).value)))

    /** One side of a comparison, in full or cut for a list. */
    fun describe(u: KVUpdate?, full: Boolean = false): String {
        if (u == null) return "(absent)"
        if (u.deleted) return "(deleted)"
        val value = describeValue(Typed.render(u.type, u.value))
        val shown = when {
            value.isEmpty() -> "(empty)"
            full || value.length <= SHOWN_CHARS -> value
            else -> value.take(SHOWN_CHARS) + "…"
        }
        return if (u.expiresAt == 0L) shown else "$shown · expires ${Instant.ofEpochSecond(u.expiresAt)}"
    }
}

@Serializable
enum class RestoreStatus {
    @SerialName("pending") PENDING,
    @SerialName("rewritten") WRITTEN,
    @SerialName("changed") CHANGED,
    @SerialName("refused") REFUSED,
    @SerialName("not-attempted") NOT_ATTEMPTED,
}

@Serializable
data class RestoreOutcome(
    val key: String,
    val status: RestoreStatus,
    val version: String = "",
    val error: String = "",
)

enum class RestoreState { RUNNING, DONE, CANCELLED, FAILED }
enum class RestorePhase { PREPARING, WRITING, COMPARING }

/** How a job stands. Local writes and what the peers hold are separate facts. */
data class RestoreProgress(
    val state: RestoreState = RestoreState.RUNNING,
    val phase: RestorePhase = RestorePhase.PREPARING,
    val total: Int = 0,
    val processed: Int = 0,
    val written: Int = 0,
    val changed: Int = 0,
    val refused: Int = 0,
    val peers: Int = 0,
    val converged: Boolean = false,
    val error: String = "",
) {
    val running: Boolean get() = state == RestoreState.RUNNING
    val notAttempted: Int get() = if (running) 0 else total - processed

    fun describe(): String {
        if (running) return when (phase) {
            RestorePhase.PREPARING -> "Asking peers for their versions…"
            RestorePhase.WRITING -> "$processed of $total keys"
            RestorePhase.COMPARING -> "Wrote $written of $total keys. Comparing replicas…"
        }
        val parts = mutableListOf("$written of $total keys written on this node")
        if (changed > 0) parts += "$changed skipped because they changed since the preview"
        if (refused > 0) parts += "$refused refused"
        if (notAttempted > 0) parts += "$notAttempted not attempted"
        val start = when (state) {
            RestoreState.CANCELLED -> "Cancelled. "
            RestoreState.FAILED -> "Failed: $error. "
            else -> ""
        }
        val replicas = when {
            state != RestoreState.DONE -> ""
            error.isNotEmpty() -> " Note: $error."
            peers == 0 -> " No peers were connected to compare with."
            converged -> " Every peer agrees."
            else -> " Not every peer agrees yet; run a consistency check later."
        }
        return "$start${parts.joinToString("; ")}.$replicas"
    }
}

/** What a saved results file holds: Go's field names, and no values. */
@Serializable
private data class RestoreResults(
    val id: String,
    @SerialName("plan_id") val planId: String,
    val cluster: String,
    @SerialName("node_id") val nodeId: String,
    @SerialName("source_cluster") val sourceCluster: String,
    @SerialName("source_node") val sourceNode: String,
    val state: String,
    val error: String,
    @SerialName("started_at") val startedAt: Long,
    @SerialName("finished_at") val finishedAt: Long,
    val total: Int,
    val processed: Int,
    val restored: Int,
    val changed: Int,
    val refused: Int,
    @SerialName("not_attempted") val notAttempted: Int,
    val applied: Boolean,
    val converged: Boolean,
    val items: List<RestoreOutcome>,
)

/**
 * Writes the chosen keys of a preview one at a time, each only if it still reads
 * as it did then. Cancelling takes effect between keys, and what was already
 * written stays written.
 */
class RestoreJob internal constructor(
    private val node: NodeEngine,
    private val plan: RestorePlan,
    items: List<RestoreItem>,
) {
    private val id = UUID.randomUUID().toString()
    private val startedAt = System.currentTimeMillis() / 1000

    @Volatile private var finishedAt = 0L
    @Volatile private var cancelled = false
    private var items: List<RestoreItem> = items
    private val outcomes = items.map { RestoreOutcome(it.key, RestoreStatus.PENDING) }.toMutableList()
    private val _progress = MutableStateFlow(RestoreProgress(total = items.size))
    val progress: StateFlow<RestoreProgress> = _progress.asStateFlow()

    internal var writing: Job? = null

    fun cancel() {
        cancelled = true
    }

    fun outcomes(status: RestoreStatus? = null): List<RestoreOutcome> = synchronized(outcomes) {
        if (status == null) outcomes.toList() else outcomes.filter { it.status == status }
    }

    internal suspend fun write() {
        var error = ""
        try {
            val floor = node.restoreFloor()
            _progress.update { it.copy(phase = RestorePhase.WRITING) }
            for ((i, item) in items.withIndex()) {
                if (i > 0 && i % RESTORE_BURST == 0) delay(RESTORE_PAUSE_MS)
                if (cancelled) break
                val outcome = node.restore(item, floor)
                synchronized(outcomes) { outcomes[i] = outcome }
                _progress.update {
                    it.copy(
                        processed = i + 1,
                        written = it.written + if (outcome.status == RestoreStatus.WRITTEN) 1 else 0,
                        changed = it.changed + if (outcome.status == RestoreStatus.CHANGED) 1 else 0,
                        refused = it.refused + if (outcome.status == RestoreStatus.REFUSED) 1 else 0,
                    )
                }
            }
        } catch (e: Throwable) {
            if (e is kotlinx.coroutines.CancellationException) throw e
            // Running out of memory included: a job left "running" would block the
            // next one, and what was written before it still has to be known.
            error = e.message ?: e.toString()
        }
        items = emptyList() // the values are no longer needed
        val done = _progress.value.processed
        if (done < _progress.value.total) {
            synchronized(outcomes) {
                for (i in done until outcomes.size) outcomes[i] = outcomes[i].copy(status = RestoreStatus.NOT_ATTEMPTED)
            }
            end(if (error.isEmpty()) RestoreState.CANCELLED else RestoreState.FAILED, error)
        } else {
            _progress.update { it.copy(phase = RestorePhase.COMPARING) }
        }
    }

    internal fun compare() {
        if (!_progress.value.running) return
        try {
            val after = node.checkConsistency()
            _progress.update { it.copy(peers = after.peers.size, converged = after.converged && after.complete) }
            end(RestoreState.DONE)
        } catch (e: Throwable) {
            end(RestoreState.DONE, "replicas not compared: ${e.message}")
        }
    }

    private fun end(state: RestoreState, error: String = "") {
        finishedAt = System.currentTimeMillis() / 1000
        _progress.update { it.copy(state = state, error = error) }
        val p = _progress.value
        val what = when (state) {
            RestoreState.CANCELLED -> "restore cancelled after writing"
            RestoreState.FAILED -> "restore failed after writing"
            else -> "restored"
        }
        node.restoreEnded(
            "$what ${p.written} of ${p.total} key(s) from a backup (${p.changed} changed since the preview, ${p.refused} refused)",
        )
    }

    /** Every result, for a file. It names keys but holds no values. */
    fun results(): String {
        val p = progress.value
        if (p.running) throw RestoreException("The restore is still running")
        return WireJson.encodeToString(
            RestoreResults(
                id = id, planId = plan.id, cluster = node.config.cluster, nodeId = plan.nodeId,
                sourceCluster = plan.sourceCluster, sourceNode = plan.sourceNode,
                state = p.state.name.lowercase(), error = p.error, startedAt = startedAt, finishedAt = finishedAt,
                total = p.total, processed = p.processed, restored = p.written, changed = p.changed, refused = p.refused,
                notAttempted = p.notAttempted, applied = p.written == p.total, converged = p.converged, items = outcomes(),
            ),
        )
    }
}

/**
 * The restore on screen: a preview, the keys chosen from it, and the job.
 *
 * It lives as long as the process rather than the screen, so turning the phone
 * loses neither the choice nor sight of a job that is already writing.
 */
class RestoreSession(private val scope: CoroutineScope) {
    data class State(
        val loading: Boolean = false,
        val plan: RestorePlan? = null,
        val chosen: Set<String> = emptySet(),
        val job: RestoreJob? = null,
        val error: String = "",
        /** The backup is encrypted, and waits for its password. */
        val needsPassword: Boolean = false,
    )

    /** The encrypted backup chosen last. */
    private var pending: ByteArray? = null

    private val _state = MutableStateFlow(State())
    val state: StateFlow<State> = _state.asStateFlow()

    private val running: RestoreJob? get() = _state.value.job?.takeIf { it.progress.value.running }
    val isRunning: Boolean get() = running != null

    /** Reads a backup and compares it. Blocking: callers must be off the main thread. */
    @Synchronized fun open(
        node: NodeEngine,
        deleteMissing: Boolean,
        allowCrossCluster: Boolean,
        password: String = "",
        storageKey: String = "",
        read: (() -> ByteArray)? = null,
    ) {
        if (isRunning) return
        _state.value = State(loading = true)
        _state.value = try {
            val data = read?.invoke() ?: pending ?: throw RestoreException("Choose a backup")
            val text = Vault.openBackup(data, password, storageKey)
            pending = if (text == null) data else null
            if (text == null) {
                State(needsPassword = true, error = if (password.isEmpty()) "" else "That is not its password.")
            } else {
                State(plan = Restore.preview(node, text, deleteMissing, allowCrossCluster))
            }
        } catch (e: OutOfMemoryError) {
            State(error = "The backup is too large for this device. Restore it from the desktop app or rezoagwectl")
        } catch (e: Exception) {
            State(error = e.message ?: e.toString())
        }
    }

    fun choose(key: String, chosen: Boolean) = _state.update {
        it.copy(chosen = if (chosen) it.chosen + key else it.chosen - key)
    }

    fun chooseAll(chosen: Boolean) = _state.update { s ->
        s.copy(chosen = if (chosen) s.plan?.items.orEmpty().mapTo(HashSet()) { it.key } else emptySet())
    }

    /** Starts writing the chosen keys, or says in the state why it did not. */
    @Synchronized fun start(node: NodeEngine, nowMs: Long = System.currentTimeMillis()): RestoreJob? {
        val s = _state.value
        val plan = s.plan ?: return null
        if (s.job != null) return null
        val problem = when {
            plan.nodeId != node.nodeId -> "The preview belongs to another profile; preview again"
            nowMs - plan.createdAtMs > PLAN_LIFE_MS -> "The preview has expired; preview again"
            s.chosen.isEmpty() -> "Choose at least one key"
            node.writeRefusal() != null -> node.writeRefusal()!!.explain()
            else -> null
        }
        if (problem != null) {
            _state.update { it.copy(error = problem) }
            return null
        }
        val job = RestoreJob(node, plan, plan.items.filter { it.key in s.chosen })
        _state.update { it.copy(job = job, error = "") }
        job.writing = scope.launch(Dispatchers.IO) { job.write() }
        scope.launch(Dispatchers.IO) {
            job.writing?.join()
            job.compare()
        }
        return job
    }

    fun cancel() {
        running?.cancel()
    }

    /**
     * Ends a running job before its node stops, and returns once it writes
     * nothing more. Blocking.
     */
    @Synchronized fun finishBeforeStop() {
        val job = running ?: return
        job.cancel()
        kotlinx.coroutines.runBlocking { job.writing?.join() }
    }

    /** Forgets the preview and the finished job. A running one is left alone. */
    @Synchronized fun clear() {
        if (!isRunning) _state.value = State()
    }
}
