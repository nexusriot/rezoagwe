package com.nexusriot.rezoagwe.ui

import androidx.compose.foundation.background
import androidx.compose.foundation.clickable
import androidx.compose.foundation.layout.Box
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.fillMaxSize
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.PaddingValues
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.layout.widthIn
import androidx.compose.foundation.lazy.LazyColumn
import androidx.compose.foundation.lazy.items
import androidx.compose.foundation.text.KeyboardOptions
import androidx.compose.material.icons.Icons
import androidx.compose.material.icons.filled.Add
import androidx.compose.material.icons.filled.Delete
import androidx.compose.material.icons.filled.MoreVert
import androidx.compose.material.icons.filled.History
import androidx.compose.material3.AlertDialog
import androidx.compose.material3.Checkbox
import androidx.compose.material3.DropdownMenu
import androidx.compose.material3.DropdownMenuItem
import androidx.compose.material3.FloatingActionButton
import androidx.compose.material3.HorizontalDivider
import androidx.compose.material3.Icon
import androidx.compose.material3.IconButton
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.OutlinedTextField
import androidx.compose.material3.Text
import androidx.compose.material3.TextButton
import androidx.compose.runtime.Composable
import androidx.compose.runtime.LaunchedEffect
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
import androidx.compose.ui.text.font.FontWeight
import androidx.compose.ui.text.input.KeyboardType
import androidx.compose.ui.unit.dp
import com.nexusriot.rezoagwe.core.Entry
import com.nexusriot.rezoagwe.core.NodeEngine
import com.nexusriot.rezoagwe.core.Secrecy
import com.nexusriot.rezoagwe.core.ValueFile
import com.nexusriot.rezoagwe.proto.Typed
import com.nexusriot.rezoagwe.proto.Version
import com.nexusriot.rezoagwe.proto.describeValue
import com.nexusriot.rezoagwe.proto.isBinary
import com.nexusriot.rezoagwe.proto.valueBytes
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.launch
import kotlinx.coroutines.withContext

@Composable
fun KeysScreen(node: NodeEngine) {
    val entries by node.entries.collectAsState()
    // Which dialog is open survives a configuration change, because losing it
    // takes the half-typed key and value with it. A rotation is the common one
    // and a tablet is the device that gets rotated; a process death while the
    // dialog is open is the same loss, more rarely.
    //
    // The row being edited is held by key rather than by Entry: an Entry is not
    // saveable, and the key is the identity anyway. The version the dialog
    // opened against is kept beside it because that, not the current version, is
    // what the optional guard has to compare — re-reading the entry on restore
    // would quietly let through a peer write made while the screen was turning.
    var editingKey by rememberSaveable { mutableStateOf<String?>(null) }
    var editingVersionCounter by rememberSaveable { mutableStateOf(0L) }
    var editingVersionNode by rememberSaveable { mutableStateOf("") }
    var creating by rememberSaveable { mutableStateOf(false) }
    var historyOf by rememberSaveable { mutableStateOf<String?>(null) }
    var confirmDelete by rememberSaveable { mutableStateOf<String?>(null) }
    // A refused guarded write used to leave only a line in the chat log, which is
    // not the screen the user is looking at: the edit simply vanished.
    var notice by rememberSaveable { mutableStateOf<String?>(null) }
    val scope = rememberCoroutineScope()
    val context = LocalContext.current
    var creatingMap by rememberSaveable { mutableStateOf(false) }
    var savedWhere by rememberSaveable { mutableStateOf<String?>(null) }
    // The key whose value the file picker is writing out.
    var exporting by rememberSaveable { mutableStateOf("") }
    var adding by rememberSaveable { mutableStateOf(false) }

    /** Says why something came to nothing, here and in the log. */
    fun report(why: String) {
        node.system(why)
        notice = why
    }

    /** Runs a change of a counter, a set or a map, and says so if it was refused. */
    fun operate(key: String, operation: (NodeEngine) -> NodeEngine.Operated) {
        notice = null
        scope.launch {
            val refusal = withContext(Dispatchers.IO) { operation(node) }.refusal ?: return@launch
            report("$key was not changed: ${node.explain(refusal, key)}")
        }
    }

    /** Waits for other nodes to save a write, and tells if they did not. Off the main thread. */
    fun awaitCopies(key: String, copies: Int) {
        if (copies <= 0) return
        val c = node.confirm(key, copies)
        if (c?.ok != true) report("$key is stored here, but: ${c?.describe() ?: "it is gone again"}")
    }

    val pickFile = androidx.activity.compose.rememberLauncherForActivityResult(
        androidx.activity.result.contract.ActivityResultContracts.OpenDocument()
    ) { uri -> if (uri != null) scope.launch(Dispatchers.IO) {
        try {
            val name = context.contentResolver.query(uri, arrayOf(android.provider.OpenableColumns.DISPLAY_NAME), null, null, null)
                ?.use { if (it.moveToFirst()) it.getString(0) else null } ?: "file"
            pendingFile = (context.contentResolver.openInputStream(uri) ?: error("the file could not be opened")).use { ValueFile.read(name, it) }
        } catch (e: Exception) { notice = "The file was not read: ${e.message}" }
    } }
    val saveFile = androidx.activity.compose.rememberLauncherForActivityResult(
        androidx.activity.result.contract.ActivityResultContracts.CreateDocument("application/octet-stream")
    ) { uri -> if (uri != null) scope.launch(Dispatchers.IO) {
        try {
            val entry = node.store.entry(exporting) ?: error("$exporting is gone")
            check(entry.secrecy != Secrecy.LOCKED) { "the value is private, and this node is not one of its readers" }
            (context.contentResolver.openOutputStream(uri) ?: error("the file could not be opened")).use { it.write(valueBytes(entry.value)) }
        } catch (e: Exception) { notice = "The file was not saved: ${e.message}" }
    } }

    Box(modifier = Modifier.fillMaxSize()) {
        if (entries.isEmpty()) {
            Text(
                text = "No keys yet.",
                modifier = Modifier.align(Alignment.Center),
                color = MaterialTheme.colorScheme.onSurfaceVariant,
            )
        }
        // The notice sits above the list, not in it. As the list's first item it
        // was inserted above whatever row was on screen, and a LazyColumn keeps
        // its scroll anchored to that row's key — so the refusal appeared just
        // out of view and the edit seemed to vanish without a word. Found on
        // the M10 with the list at its very top.
        Column(modifier = Modifier.fillMaxSize()) {
            notice?.let { text ->
                Row(
                    modifier = Modifier
                        .fillMaxWidth()
                        .background(MaterialTheme.colorScheme.errorContainer)
                        .clickable { notice = null }
                        .padding(horizontal = 12.dp, vertical = 10.dp),
                    verticalAlignment = Alignment.CenterVertically,
                ) {
                    Text(
                        text = text,
                        modifier = Modifier.weight(1f),
                        style = MaterialTheme.typography.bodySmall,
                        color = MaterialTheme.colorScheme.onErrorContainer,
                    )
                    Text(
                        text = "Dismiss",
                        style = MaterialTheme.typography.labelSmall,
                        color = MaterialTheme.colorScheme.onErrorContainer,
                    )
                }
            }
            LazyColumn(
                modifier = Modifier.fillMaxWidth().weight(1f),
                // Room for the button that would otherwise sit on the last row.
                contentPadding = PaddingValues(bottom = 88.dp),
            ) {
                items(entries, key = { it.key }) { entry ->
                    KeyRow(
                        entry = entry,
                        onEdit = {
                            editingKey = entry.key
                            editingVersionCounter = entry.version.counter
                            editingVersionNode = entry.version.node
                        },
                        onHistory = { historyOf = entry.key },
                        onDelete = { confirmDelete = entry.key },
                        onSaveAs = {
                            exporting = entry.key
                            saveFile.launch(ValueFile.nameFor(entry.key))
                        },
                        onCopies = { savedWhere = entry.key },
                    )
                    HorizontalDivider()
                }
            }
        }
        Box(modifier = Modifier.align(Alignment.BottomEnd).padding(16.dp)) {
            FloatingActionButton(onClick = { adding = true }) { Icon(Icons.Filled.Add, contentDescription = "New key") }
            DropdownMenu(expanded = adding, onDismissRequest = { adding = false }) {
                DropdownMenuItem(text = { Text("New key") }, onClick = { adding = false; creating = true })
                DropdownMenuItem(text = { Text("New map") }, onClick = { adding = false; creatingMap = true })
                DropdownMenuItem(text = { Text("Store a file") }, onClick = { adding = false; pickFile.launch(arrayOf("*/*")) })
            }
        }
    }

    if (creating) {
        KeyDialog(
            title = "New key",
            initialKey = "",
            initialValue = "",
            initialTtl = 0,
            keyEditable = true,
            guardHint = "Guard (only write if the key does not exist)",
            onDismiss = { creating = false },
            onSave = { key, value, ttl, guard, copies ->
                creating = false
                notice = null
                // The write broadcasts to every peer, so it runs off the UI thread:
                // Android refuses a datagram sent from there, and the update reached
                // the cluster only on the next anti-entropy round.
                scope.launch {
                    // A store refusal is not a lost guard and must not be
                    // reported as one: "it already exists" is the wrong thing
                    // to tell someone whose value was simply too big, and for
                    // a while it was not reported at all.
                    val rejected = withContext(Dispatchers.IO) { node.admit(key, value) }
                    if (rejected != null) {
                        val why = "$key was not written: ${node.explain(rejected, key)}"
                        node.system(why)
                        notice = why
                        return@launch
                    }
                    val refused = withContext(Dispatchers.IO) {
                        if (guard) {
                            node.compareAndSet(key, value, ttl, Version()) == null
                        } else {
                            node.set(key, value, ttl)
                            false
                        }
                    }
                    if (refused) {
                        val why = "guarded write to $key refused: it already exists"
                        node.system(why)
                        notice = why
                        return@launch
                    }
                    withContext(Dispatchers.IO) { awaitCopies(key, copies) }
                }
            },
        )
    }

    if (creatingMap) {
        MapDialog(null, onDismiss = { creatingMap = false }) { key, operation ->
            creatingMap = false
            operate(key, operation)
        }
    }
    pendingFile?.let { file ->
        FileDialog(file, onDismiss = { pendingFile = null }) { key, copies ->
            pendingFile = null
            notice = null
            scope.launch(Dispatchers.IO) {
                val value = file.value()
                val refusal = node.admit(key, value)
                if (refusal != null) report("$key was not written: ${node.explain(refusal, key)}")
                else if (node.set(key, value) == null) report("$key was not written: the store refused it")
                else awaitCopies(key, copies)
            }
        }
    }
    savedWhere?.let { key -> SavedWhereDialog(node, key) { savedWhere = null } }

    // The entry may have been deleted by a peer while the dialog was open, and
    // after a restore it may be gone entirely; the dialog closes rather than
    // editing something that is no longer there.
    editingKey?.let { openKey ->
        val entry = entries.firstOrNull { it.key == openKey }
        if (entry == null || isBinary(entry.value)) {
            if (entry != null) notice = "$openKey holds a binary value, which cannot be edited here."
            editingKey = null
            return@let
        }
        if (entry.type == Typed.MAP) {
            MapDialog(entry, onDismiss = { editingKey = null }) { key, operation ->
                editingKey = null
                operate(key, operation)
            }
            return@let
        }
        if (entry.type.isNotEmpty()) {
            OperateDialog(entry, onDismiss = { editingKey = null }) { operation ->
                editingKey = null
                operate(entry.key, operation)
            }
            return@let
        }
        val openedAt = Version(editingVersionCounter, editingVersionNode)
        KeyDialog(
            title = if (entry.secrecy == Secrecy.LOCKED) "Replace ${entry.key}: it is private, and this node cannot read it"
                else "Edit ${entry.key}",
            initialKey = entry.key,
            initialValue = entry.value,
            initialTtl = if (entry.expiresAt > 0) {
                (entry.expiresAt - System.currentTimeMillis() / 1000).coerceAtLeast(0)
            } else {
                0
            },
            keyEditable = false,
            guardHint = "Guard (refuse if a peer changed it meanwhile)",
            onDismiss = { editingKey = null },
            onSave = { key, value, ttl, guard, copies ->
                editingKey = null
                notice = null
                scope.launch {
                    val rejected = withContext(Dispatchers.IO) { node.admit(key, value) }
                    if (rejected != null) {
                        val why = "$key was not written: ${node.explain(rejected, key)}"
                        node.system(why)
                        notice = why
                        return@launch
                    }
                    val refused = withContext(Dispatchers.IO) {
                        if (guard) {
                            // The version on screen when the dialog opened is the guard:
                            // if a peer wrote the key in the meantime, the save is refused
                            // rather than silently overwriting the newer value.
                            node.compareAndSet(key, value, ttl, openedAt) == null
                        } else {
                            node.set(key, value, ttl)
                            false
                        }
                    }
                    if (refused) {
                        val why = "guarded write to $key refused: it changed since the form opened"
                        node.system(why)
                        notice = why
                        return@launch
                    }
                    withContext(Dispatchers.IO) { awaitCopies(key, copies) }
                }
            },
        )
    }

    historyOf?.let { key ->
        HistoryDialog(node, key) { historyOf = null }
    }

    confirmDelete?.let { key ->
        AlertDialog(
            onDismissRequest = { confirmDelete = null },
            title = { Text("Delete $key?") },
            text = { Text("The delete replicates as a versioned tombstone, so it cannot be undone by a stale write.") },
            confirmButton = {
                TextButton(onClick = {
                    scope.launch(Dispatchers.IO) {
                        if (node.delete(key) == null) {
                            notice = "$key was not deleted: ${node.writeRefusal(key)?.let { node.explain(it, key) } ?: "the store refused it"}"
                        }
                    }
                    confirmDelete = null
                }) { Text("Delete") }
            },
            dismissButton = {
                TextButton(onClick = { confirmDelete = null }) { Text("Cancel") }
            },
        )
    }
}

@Composable
private fun KeyRow(
    entry: Entry, onEdit: () -> Unit, onHistory: () -> Unit, onDelete: () -> Unit, onSaveAs: () -> Unit, onCopies: () -> Unit,
) {
    var more by rememberSaveable { mutableStateOf(false) }
    Row(
        modifier = Modifier
            .fillMaxWidth()
            .clickable(onClick = onEdit)
            .padding(horizontal = 12.dp, vertical = 10.dp),
        verticalAlignment = Alignment.CenterVertically,
    ) {
        Column(modifier = Modifier.weight(1f)) {
            Row(verticalAlignment = Alignment.CenterVertically) {
                Text(displayKey(entry.key), fontWeight = FontWeight.Bold)
                if (entry.expiresAt > 0) {
                    val remaining = (entry.expiresAt - System.currentTimeMillis() / 1000).coerceAtLeast(0)
                    Text(
                        text = "  ⏳ ${formatUptime(remaining)}",
                        style = MaterialTheme.typography.labelSmall,
                        color = MaterialTheme.colorScheme.secondary,
                    )
                }
            }
            Text(
                text = displayValue(entry.shown()),
                style = MaterialTheme.typography.bodySmall,
                fontFamily = FontFamily.Monospace,
                color = MaterialTheme.colorScheme.onSurfaceVariant,
            )
            Text(
                text = "v${entry.version.counter}" + (if (entry.type.isEmpty()) "" else " · ${entry.type}") +
                    if (entry.secrecy == Secrecy.NONE) "" else " · private",
                style = MaterialTheme.typography.labelSmall,
                color = MaterialTheme.colorScheme.outline,
            )
        }
        IconButton(onClick = onHistory) {
            Icon(Icons.Filled.History, contentDescription = "History")
        }
        IconButton(onClick = onDelete) {
            Icon(Icons.Filled.Delete, contentDescription = "Delete")
        }
        Box {
            IconButton(onClick = { more = true }) { Icon(Icons.Filled.MoreVert, contentDescription = "More") }
            DropdownMenu(expanded = more, onDismissRequest = { more = false }) {
                DropdownMenuItem(text = { Text("Save as a file") }, onClick = { more = false; onSaveAs() })
                DropdownMenuItem(text = { Text("Who has saved it") }, onClick = { more = false; onCopies() })
            }
        }
    }
}

/** A file that was picked and waits to be stored. Kept here, as saved state has no room for a file. */
private var pendingFile by mutableStateOf<ValueFile?>(null)

@Composable
private fun FileDialog(file: ValueFile, onDismiss: () -> Unit, onStore: (key: String, copies: Int) -> Unit) {
    var key by rememberSaveable { mutableStateOf(file.name) }
    var copies by rememberSaveable { mutableStateOf("") }
    var meant by rememberSaveable { mutableStateOf(false) }
    AlertDialog(
        onDismissRequest = onDismiss,
        title = { Text("Store ${file.name}") },
        text = {
            Column(modifier = Modifier.widthIn(max = 520.dp)) {
                Text("${formatBytes(file.bytes.size.toLong())}. Replaces what the key holds now.", style = MaterialTheme.typography.bodySmall)
                OutlinedTextField(
                    value = key, onValueChange = { key = it }, label = { Text("Key") }, singleLine = true, modifier = Modifier.fillMaxWidth(),
                )
                CopiesField(copies) { copies = it }
                if (file.large) {
                    Row(verticalAlignment = Alignment.CenterVertically) {
                        Checkbox(checked = meant, onCheckedChange = { meant = it })
                        Text(
                            "Every node keeps a copy of this file, in memory and on disk. Store it anyway.",
                            style = MaterialTheme.typography.bodySmall,
                        )
                    }
                }
            }
        },
        confirmButton = {
            TextButton(
                enabled = key.isNotBlank() && (meant || !file.large),
                onClick = { onStore(key.trim(), copies.toIntOrNull() ?: 0) },
            ) { Text("Store") }
        },
        dismissButton = { TextButton(onClick = onDismiss) { Text("Cancel") } },
    )
}

@Composable
private fun CopiesField(value: String, onChange: (String) -> Unit) = OutlinedTextField(
    value = value,
    onValueChange = { onChange(it.filter(Char::isDigit)) },
    label = { Text("Wait until this many other nodes saved it (blank = do not wait)") },
    keyboardOptions = KeyboardOptions(keyboardType = KeyboardType.Number),
    singleLine = true,
    modifier = Modifier.fillMaxWidth(),
)

@Composable
private fun SavedWhereDialog(node: NodeEngine, key: String, onDismiss: () -> Unit) {
    var synced by rememberSaveable { mutableStateOf(false) }
    var lines by remember { mutableStateOf(emptyList<String>()) }
    LaunchedEffect(key, synced) {
        lines = listOf("Asking every node…")
        lines = withContext(Dispatchers.IO) { node.confirm(key, synced = synced)?.lines() } ?: listOf("There is no such key any more.")
    }
    AlertDialog(
        onDismissRequest = onDismiss,
        title = { Text("Who has saved ${displayKey(key)}") },
        text = {
            LazyColumn {
                item {
                    Row(verticalAlignment = Alignment.CenterVertically) {
                        Checkbox(checked = synced, onCheckedChange = { synced = it })
                        Text("Count only copies that survive a power cut", style = MaterialTheme.typography.bodySmall)
                    }
                }
                items(lines) { Text(it, modifier = Modifier.padding(vertical = 2.dp)) }
                item {
                    Text(
                        "Nodes that lack the value are sent it. This is no vote: while the cluster is split, each side can " +
                            "save another value for the key.",
                        style = MaterialTheme.typography.bodySmall,
                    )
                }
            }
        },
        confirmButton = { TextButton(onClick = onDismiss) { Text("Close") } },
    )
}

/** Changes the fields of a map one at a time; without an [entry], makes a new one. */
@Composable
private fun MapDialog(entry: Entry?, onDismiss: () -> Unit, onRun: (key: String, (NodeEngine) -> NodeEngine.Operated) -> Unit) {
    val id = entry?.key.orEmpty()
    var key by rememberSaveable(id) { mutableStateOf(id) }
    var name by rememberSaveable(id) { mutableStateOf("") }
    var value by rememberSaveable(id) { mutableStateOf("") }
    val fields = remember(entry?.value) { entry?.let { Typed.shown(it.value) }.orEmpty() }
    AlertDialog(
        onDismissRequest = onDismiss,
        title = { Text(if (entry == null) "New map" else "Change ${displayKey(entry.key)}") },
        text = {
            LazyColumn(modifier = Modifier.widthIn(max = 520.dp)) {
                items(fields.entries.toList(), key = { it.key }) { (field, held) ->
                    Row(verticalAlignment = Alignment.CenterVertically) {
                        Column(modifier = Modifier.weight(1f).clickable { name = field; value = held }) {
                            Text(displayKey(field), fontWeight = FontWeight.Bold)
                            Text(displayValue(held), style = MaterialTheme.typography.bodySmall, fontFamily = FontFamily.Monospace)
                        }
                        IconButton(onClick = { onRun(id) { it.removeField(id, field) } }) {
                            Icon(Icons.Filled.Delete, contentDescription = "Remove the field")
                        }
                    }
                }
                item {
                    if (entry == null) {
                        OutlinedTextField(
                            value = key, onValueChange = { key = it }, label = { Text("Key") }, singleLine = true,
                            modifier = Modifier.fillMaxWidth(),
                        )
                    }
                    OutlinedTextField(
                        value = name, onValueChange = { name = it }, label = { Text("Field") }, singleLine = true,
                        modifier = Modifier.fillMaxWidth(),
                    )
                    OutlinedTextField(
                        value = value, onValueChange = { value = it }, label = { Text("Value") }, modifier = Modifier.fillMaxWidth(),
                    )
                    Text(
                        "Other fields changed elsewhere at the same time are kept; of two values for one field the later wins.",
                        style = MaterialTheme.typography.bodySmall,
                    )
                }
            }
        },
        confirmButton = {
            TextButton(
                enabled = key.isNotBlank() && name.isNotEmpty(),
                onClick = {
                    val at = if (entry == null) key.trim() else id
                    onRun(at) { it.setField(at, name, value) }
                },
            ) { Text("Set field") }
        },
        dismissButton = { TextButton(onClick = onDismiss) { Text("Cancel") } },
    )
}

/** A counter or a set is changed by an operation, which merges with everyone else's, not by a new value. */
@Composable
private fun OperateDialog(entry: Entry, onDismiss: () -> Unit, onRun: ((NodeEngine) -> NodeEngine.Operated) -> Unit) {
    val counter = entry.type == Typed.COUNTER
    var input by rememberSaveable(entry.key) { mutableStateOf(if (counter) "1" else "") }
    AlertDialog(
        onDismissRequest = onDismiss,
        title = { Text("Change ${entry.key}") },
        text = {
            Column(modifier = Modifier.widthIn(max = 520.dp)) {
                Text(displayValue(describeValue(entry.value)), fontFamily = FontFamily.Monospace)
                OutlinedTextField(
                    value = input,
                    onValueChange = { input = it },
                    label = { Text(if (counter) "Add this amount (negative to subtract)" else "Element") },
                    singleLine = true,
                    modifier = Modifier.fillMaxWidth(),
                )
                Text(
                    "Changes made on other nodes at the same time are kept too.",
                    style = MaterialTheme.typography.bodySmall,
                )
            }
        },
        confirmButton = {
            Row {
                if (!counter) {
                    TextButton(
                        enabled = input.isNotEmpty(),
                        onClick = { onRun { it.removeElement(entry.key, input) } },
                    ) { Text("Remove") }
                }
                TextButton(
                    enabled = if (counter) input.trim().toLongOrNull() != null else input.isNotEmpty(),
                    onClick = {
                        if (counter) onRun { it.increment(entry.key, input.trim().toLong()) }
                        else onRun { it.addElement(entry.key, input) }
                    },
                ) { Text("Add") }
            }
        },
        dismissButton = { TextButton(onClick = onDismiss) { Text("Cancel") } },
    )
}

@Composable
private fun KeyDialog(
    title: String,
    initialKey: String,
    initialValue: String,
    initialTtl: Long,
    keyEditable: Boolean,
    guardHint: String,
    onDismiss: () -> Unit,
    onSave: (key: String, value: String, ttlSeconds: Long, guard: Boolean, copies: Int) -> Unit,
) {
    // Saveable, not merely remembered: everything in this dialog is typed by
    // hand, and a rotation threw all of it away along with the dialog itself.
    // The seeds are keyed on the initial key so that opening a different row
    // re-seeds the form rather than showing the previous row's text.
    var key by rememberSaveable(initialKey) { mutableStateOf(initialKey) }
    var value by rememberSaveable(initialKey) { mutableStateOf(initialValue) }
    var ttl by rememberSaveable(initialKey) {
        mutableStateOf(if (initialTtl > 0) initialTtl.toString() else "")
    }
    var guard by rememberSaveable(initialKey) { mutableStateOf(false) }
    var copies by rememberSaveable(initialKey) { mutableStateOf("") }

    AlertDialog(
        onDismissRequest = onDismiss,
        title = { Text(title) },
        text = {
            Column(modifier = Modifier.widthIn(max = 520.dp)) {
                OutlinedTextField(
                    value = key,
                    onValueChange = { key = it },
                    label = { Text("Key") },
                    enabled = keyEditable,
                    singleLine = true,
                    modifier = Modifier.fillMaxWidth(),
                )
                OutlinedTextField(
                    value = value,
                    onValueChange = { value = it },
                    label = { Text("Value") },
                    modifier = Modifier.fillMaxWidth(),
                )
                OutlinedTextField(
                    value = ttl,
                    onValueChange = { ttl = it.filter(Char::isDigit) },
                    label = { Text("TTL in seconds (blank = never expires)") },
                    keyboardOptions = KeyboardOptions(keyboardType = KeyboardType.Number),
                    singleLine = true,
                    modifier = Modifier.fillMaxWidth(),
                )
                CopiesField(copies) { copies = it }
                Row(verticalAlignment = Alignment.CenterVertically) {
                    Checkbox(checked = guard, onCheckedChange = { guard = it })
                    Text(guardHint, style = MaterialTheme.typography.bodySmall)
                }
            }
        },
        confirmButton = {
            TextButton(
                enabled = key.isNotBlank(),
                onClick = { onSave(key.trim(), value, ttl.toLongOrNull() ?: 0, guard, copies.toIntOrNull() ?: 0) },
            ) { Text("Save") }
        },
        dismissButton = { TextButton(onClick = onDismiss) { Text("Cancel") } },
    )
}

@Composable
private fun HistoryDialog(node: NodeEngine, key: String, onDismiss: () -> Unit) {
    val history = remember(key) { node.history(key) }
    val signature = remember(key) { node.signature(key) }
    AlertDialog(
        onDismissRequest = onDismiss,
        title = { Text("History of $key") },
        text = {
            if (history.isEmpty()) {
                Text("No recorded versions.")
            } else {
                LazyColumn {
                    signature?.let { item { Text(it.describe(), style = MaterialTheme.typography.bodySmall) } }
                    // Newest first: the last thing that happened is what you want.
                    items(history.reversed()) { h ->
                        Column(modifier = Modifier.padding(vertical = 4.dp)) {
                            Text(
                                text = "v${h.version.counter} ${if (h.deleted) "delete" else "set"} " +
                                    "by ${node.writerName(h.version.node)} ${if (h.local) "(local)" else "(remote)"}",
                                style = MaterialTheme.typography.labelMedium,
                                fontWeight = FontWeight.Bold,
                            )
                            if (!h.deleted) {
                                Text(
                                    text = h.value.take(120),
                                    style = MaterialTheme.typography.bodySmall,
                                    fontFamily = FontFamily.Monospace,
                                )
                            }
                        }
                    }
                }
            }
        },
        confirmButton = { TextButton(onClick = onDismiss) { Text("Close") } },
    )
}
