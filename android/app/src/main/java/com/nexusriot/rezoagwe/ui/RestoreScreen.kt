package com.nexusriot.rezoagwe.ui

import androidx.activity.compose.rememberLauncherForActivityResult
import androidx.activity.result.contract.ActivityResultContracts
import androidx.compose.foundation.clickable
import androidx.compose.foundation.layout.Arrangement
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.ColumnScope
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.fillMaxSize
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.lazy.LazyColumn
import androidx.compose.foundation.lazy.items
import androidx.compose.foundation.rememberScrollState
import androidx.compose.foundation.verticalScroll
import androidx.compose.material3.AlertDialog
import androidx.compose.material3.Button
import androidx.compose.material3.Checkbox
import androidx.compose.material3.HorizontalDivider
import androidx.compose.material3.LinearProgressIndicator
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.Surface
import androidx.compose.material3.Text
import androidx.compose.material3.TextButton
import androidx.compose.runtime.Composable
import androidx.compose.runtime.collectAsState
import androidx.compose.runtime.getValue
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.remember
import androidx.compose.runtime.rememberCoroutineScope
import androidx.compose.runtime.saveable.rememberSaveable
import androidx.compose.runtime.setValue
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.platform.LocalContext
import androidx.compose.ui.text.font.FontFamily
import androidx.compose.ui.unit.dp
import androidx.compose.ui.window.Dialog
import androidx.compose.ui.window.DialogProperties
import com.nexusriot.rezoagwe.core.Restore
import com.nexusriot.rezoagwe.core.RestoreItem
import com.nexusriot.rezoagwe.core.RestoreJob
import com.nexusriot.rezoagwe.core.RestorePlan
import com.nexusriot.rezoagwe.core.RestorePhase
import com.nexusriot.rezoagwe.core.RestoreSession
import com.nexusriot.rezoagwe.core.RestoreStatus
import com.nexusriot.rezoagwe.core.Runtime
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.launch

/** Longer values than this stall the text layout; the export has the rest. */
private const val COMPARED_CHARS = 20_000

/**
 * Preview a backup, choose keys, and restore them. What it shows is kept in
 * [Runtime.restore], so neither a rotation nor closing it loses the choice or a
 * job that is running.
 */
@Composable
fun RestoreDialog(onDismiss: () -> Unit) {
    val session = Runtime.restore
    val state by session.state.collectAsState()
    Dialog(onDismissRequest = onDismiss, properties = DialogProperties(usePlatformDefaultWidth = false)) {
        Surface(modifier = Modifier.fillMaxSize()) {
            Column(modifier = Modifier.fillMaxSize().padding(16.dp)) {
                Text("Restore from a backup", style = MaterialTheme.typography.titleLarge)
                if (state.error.isNotEmpty()) {
                    Text(state.error, color = MaterialTheme.colorScheme.error, modifier = Modifier.padding(vertical = 8.dp))
                }
                val job = state.job
                val plan = state.plan
                when {
                    job != null -> JobView(session, job, onDismiss)
                    plan != null -> PlanView(session, plan, state.chosen, onDismiss)
                    else -> OpenView(session, state.loading, onDismiss)
                }
            }
        }
    }
}

@Composable
private fun ColumnScope.OpenView(session: RestoreSession, loading: Boolean, onDismiss: () -> Unit) {
    val context = LocalContext.current
    val scope = rememberCoroutineScope()
    var deleteMissing by rememberSaveable { mutableStateOf(false) }
    var crossCluster by rememberSaveable { mutableStateOf(false) }
    val picker = rememberLauncherForActivityResult(ActivityResultContracts.OpenDocument()) { uri ->
        if (uri != null) {
            scope.launch(Dispatchers.IO) {
                session.open(Runtime.engine(context), deleteMissing, crossCluster, storageKey = Runtime.recoveryKey) {
                    context.contentResolver.openInputStream(uri)?.use(Restore::read) ?: error("The file could not be opened")
                }
            }
        }
    }
    if (session.state.collectAsState().value.needsPassword) {
        PasswordDialog("This backup is encrypted", BACKUP_PASSWORD_HINT, "Open", onDismiss = session::clear) { password ->
            scope.launch(Dispatchers.IO) { session.open(Runtime.engine(context), deleteMissing, crossCluster, password) }
        }
    }
    Column(modifier = Modifier.weight(1f).verticalScroll(rememberScrollState())) {
        Text("Choose an export to see what it would change on this node. Nothing is written until you choose keys and restore them.")
        Option("Also delete keys that are not in the backup", deleteMissing, !loading) { deleteMissing = it }
        Option("Allow a backup from another cluster", crossCluster, !loading) { crossCluster = it }
        if (loading) {
            Text("Comparing…", modifier = Modifier.padding(top = 8.dp))
            LinearProgressIndicator(modifier = Modifier.fillMaxWidth())
        }
    }
    Actions {
        TextButton(onClick = onDismiss) { Text("Close") }
        Button(enabled = !loading, onClick = { picker.launch(arrayOf("application/json")) }) { Text("Choose a backup") }
    }
}

@Composable
private fun ColumnScope.PlanView(session: RestoreSession, plan: RestorePlan, chosen: Set<String>, onDismiss: () -> Unit) {
    val context = LocalContext.current
    val scope = rememberCoroutineScope()
    var comparing by rememberSaveable { mutableStateOf<String?>(null) }
    Text("From ${plan.sourceCluster.ifEmpty { "(no cluster)" }} / ${plan.sourceNode.ifEmpty { "unknown node" }}")
    if (plan.items.isEmpty()) {
        Text("This node already matches the backup.", modifier = Modifier.weight(1f).padding(top = 8.dp))
    } else {
        Option("${chosen.size} of ${plan.items.size} keys chosen", chosen.size == plan.items.size, true, session::chooseAll)
        HorizontalDivider()
        LazyColumn(modifier = Modifier.weight(1f).fillMaxWidth()) {
            items(plan.items, key = { it.key }) { item ->
                ItemRow(item, item.key in chosen, { session.choose(item.key, it) }) { comparing = item.key }
                HorizontalDivider()
            }
        }
    }
    Actions {
        TextButton(onClick = onDismiss) { Text("Close") }
        TextButton(onClick = session::clear) { Text("Other backup") }
        Button(
            enabled = chosen.isNotEmpty(),
            onClick = { scope.launch(Dispatchers.IO) { session.start(Runtime.engine(context)) } },
        ) { Text("Restore ${chosen.size}") }
    }
    comparing?.let { key ->
        val item = plan.items.firstOrNull { it.key == key }
        if (item == null) comparing = null else CompareDialog(item) { comparing = null }
    }
}

@Composable
private fun ItemRow(item: RestoreItem, chosen: Boolean, onChoose: (Boolean) -> Unit, onCompare: () -> Unit) {
    Row(modifier = Modifier.fillMaxWidth().clickable(onClick = onCompare), verticalAlignment = Alignment.CenterVertically) {
        Checkbox(checked = chosen, onCheckedChange = onChoose)
        Column(modifier = Modifier.weight(1f).padding(vertical = 6.dp)) {
            Text("${item.change.name.lowercase()}: ${item.key}", maxLines = 2)
            Side("Now", Restore.describe(item.shownCurrent))
            Side("Backup", Restore.describe(item.shownDesired))
        }
    }
}

@Composable
private fun Side(label: String, value: String) {
    Text("$label: $value", style = MaterialTheme.typography.bodySmall, fontFamily = FontFamily.Monospace, maxLines = 3)
}

@Composable
private fun CompareDialog(item: RestoreItem, onDismiss: () -> Unit) {
    fun shown(text: String) =
        if (text.length <= COMPARED_CHARS) text else "${text.take(COMPARED_CHARS)}…\n(${text.length} characters in all)"
    AlertDialog(
        onDismissRequest = onDismiss,
        title = { Text(item.key, maxLines = 3) },
        text = {
            Column(modifier = Modifier.verticalScroll(rememberScrollState())) {
                Text("On this node now", style = MaterialTheme.typography.labelLarge)
                Text(shown(Restore.describe(item.shownCurrent, full = true)), fontFamily = FontFamily.Monospace)
                Text("In the backup", style = MaterialTheme.typography.labelLarge, modifier = Modifier.padding(top = 12.dp))
                Text(shown(Restore.describe(item.shownDesired, full = true)), fontFamily = FontFamily.Monospace)
            }
        },
        confirmButton = { TextButton(onClick = onDismiss) { Text("Close") } },
    )
}

@Composable
private fun ColumnScope.JobView(session: RestoreSession, job: RestoreJob, onDismiss: () -> Unit) {
    val context = LocalContext.current
    val scope = rememberCoroutineScope()
    val progress by job.progress.collectAsState()
    var saved by rememberSaveable { mutableStateOf("") }
    val saver = rememberLauncherForActivityResult(ActivityResultContracts.CreateDocument("application/json")) { uri ->
        if (uri != null) {
            scope.launch(Dispatchers.IO) {
                saved = try {
                    val out = context.contentResolver.openOutputStream(uri) ?: error("the file could not be opened")
                    out.use { it.write(job.results().toByteArray()) }
                    "Results saved. They list key names, not values."
                } catch (e: Exception) {
                    "Results not saved: ${e.message}"
                }
            }
        }
    }
    LinearProgressIndicator(
        progress = { if (progress.total == 0) 0f else progress.processed.toFloat() / progress.total },
        modifier = Modifier.fillMaxWidth().padding(vertical = 8.dp),
    )
    Text(progress.describe())
    if (saved.isNotEmpty()) Text(saved, style = MaterialTheme.typography.bodySmall)
    if (progress.running) {
        Column(modifier = Modifier.weight(1f)) {
            Text(
                "Closing this does not stop the restore. Cancelling keeps what is already written.",
                style = MaterialTheme.typography.bodySmall,
                color = MaterialTheme.colorScheme.onSurfaceVariant,
                modifier = Modifier.padding(top = 8.dp),
            )
        }
        Actions {
            TextButton(onClick = onDismiss) { Text("Close") }
            Button(enabled = progress.phase != RestorePhase.COMPARING, onClick = session::cancel) { Text("Cancel restore") }
        }
        return
    }
    // What needs attention first: the keys that were written are the ordinary case.
    val outcomes = remember(job, progress.state) { job.outcomes().sortedBy { it.status == RestoreStatus.WRITTEN } }
    LazyColumn(modifier = Modifier.weight(1f).fillMaxWidth().padding(top = 8.dp)) {
        items(outcomes, key = { it.key }) { o ->
            val status = when (o.status) {
                RestoreStatus.WRITTEN -> "written"
                RestoreStatus.CHANGED -> "skipped"
                RestoreStatus.REFUSED -> "refused"
                RestoreStatus.NOT_ATTEMPTED, RestoreStatus.PENDING -> "not attempted"
            }
            Text(
                "$status: ${o.key}${if (o.error.isEmpty()) "" else " — ${o.error}"}",
                style = MaterialTheme.typography.bodySmall,
                modifier = Modifier.padding(vertical = 4.dp),
            )
        }
    }
    Actions {
        TextButton(onClick = { saver.launch("rezoagwe-restore-${System.currentTimeMillis()}.json") }) { Text("Save results") }
        TextButton(onClick = session::clear) { Text("New restore") }
        Button(onClick = onDismiss) { Text("Close") }
    }
}

@Composable
private fun Option(label: String, checked: Boolean, enabled: Boolean, onChange: (Boolean) -> Unit) {
    Row(
        modifier = Modifier.fillMaxWidth().clickable(enabled = enabled) { onChange(!checked) },
        verticalAlignment = Alignment.CenterVertically,
    ) {
        Checkbox(checked = checked, onCheckedChange = onChange, enabled = enabled)
        Text(label)
    }
}

@Composable
private fun Actions(content: @Composable () -> Unit) {
    Row(modifier = Modifier.fillMaxWidth().padding(top = 8.dp), horizontalArrangement = Arrangement.spacedBy(8.dp, Alignment.End)) {
        content()
    }
}
