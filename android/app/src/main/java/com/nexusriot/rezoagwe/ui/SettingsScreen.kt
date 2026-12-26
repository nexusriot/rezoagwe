package com.nexusriot.rezoagwe.ui

import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.fillMaxSize
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.layout.widthIn
import androidx.compose.foundation.rememberScrollState
import androidx.compose.foundation.text.KeyboardOptions
import androidx.compose.foundation.verticalScroll
import androidx.compose.material3.Button
import androidx.compose.material3.Checkbox
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.OutlinedTextField
import androidx.compose.material3.Text
import androidx.compose.runtime.Composable
import androidx.compose.runtime.collectAsState
import androidx.compose.runtime.getValue
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.saveable.rememberSaveable
import androidx.compose.runtime.rememberCoroutineScope
import androidx.compose.runtime.setValue
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.platform.LocalContext
import androidx.compose.ui.text.input.KeyboardType
import androidx.compose.ui.text.input.PasswordVisualTransformation
import androidx.compose.ui.text.input.VisualTransformation
import androidx.compose.ui.unit.dp
import com.nexusriot.rezoagwe.core.ExportFile
import com.nexusriot.rezoagwe.core.NodeEngine
import com.nexusriot.rezoagwe.core.Restore
import com.nexusriot.rezoagwe.core.Runtime
import com.nexusriot.rezoagwe.core.Vault
import com.nexusriot.rezoagwe.proto.WireJson
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.launch
import kotlinx.coroutines.withContext

/** Keeps settings that wait for a confirmation across a rotation. */
private val SettingsSaver = androidx.compose.runtime.saveable.listSaver<com.nexusriot.rezoagwe.core.Settings?, Any>(
    save = { s ->
        if (s == null) emptyList() else listOf(
            s.nick, s.port, s.advertiseHost, s.seeds, s.psk, s.cluster, s.bootstrapPort, s.tombstoneTtlSec, s.durability,
            s.maxValueBytes, s.maxKeys, s.repairRate, s.pskAccept, s.allowUnencrypted, s.encryptStorage, s.admins, s.chatHistory,
            s.bootstrapMembersOnly, s.startAtBoot, s.notifyMessages, s.notifyJoins, s.notifyKeys,
        )
    },
    restore = { v ->
        if (v.isEmpty()) null else com.nexusriot.rezoagwe.core.Settings(
            v[0] as String, v[1] as Int, v[2] as String, v[3] as String, v[4] as String, v[5] as String,
            v[6] as Int, v[7] as Long, v[8] as String, v[9] as Int, v[10] as Int, v[11] as Int,
            v[12] as String, v[13] as Boolean, v[14] as Boolean, v[15] as String, chatHistory = v[16] as Int,
            bootstrapMembersOnly = v[17] as Boolean, startAtBoot = v[18] as Boolean, notifyMessages = v[19] as Boolean,
            notifyJoins = v[20] as Boolean, notifyKeys = v[21] as String,
        )
    },
)

@Composable
fun SettingsScreen() {
    val context = LocalContext.current
    val scope = rememberCoroutineScope()
    val saved by Runtime.settings.collectAsState()

    // Saveable, not merely remembered: a rotation threw away every unsaved edit
    // and reseeded the form from storage, which on a tablet is one wrist
    // movement away at any moment.
    // The key alone can change by itself, which must not undo what somebody is typing.
    val form = saved.copy(psk = "")
    var durability by rememberSaveable(form) { mutableStateOf(saved.durability) }
    var nick by rememberSaveable(form) { mutableStateOf(saved.nick) }
    var port by rememberSaveable(form) { mutableStateOf(saved.port.toString()) }
    var advertiseHost by rememberSaveable(form) { mutableStateOf(saved.advertiseHost) }
    var seeds by rememberSaveable(form) { mutableStateOf(saved.seeds) }
    var psk by rememberSaveable(saved.psk) { mutableStateOf(saved.psk) }
    var pskAccept by rememberSaveable(form) { mutableStateOf(saved.pskAccept) }
    var allowUnencrypted by rememberSaveable(form) { mutableStateOf(saved.allowUnencrypted) }
    var admins by rememberSaveable(form) { mutableStateOf(saved.admins) }
    var membersOnly by rememberSaveable(form) { mutableStateOf(saved.bootstrapMembersOnly) }
    var startAtBoot by rememberSaveable(form) { mutableStateOf(saved.startAtBoot) }
    var notifyMessages by rememberSaveable(form) { mutableStateOf(saved.notifyMessages) }
    var notifyJoins by rememberSaveable(form) { mutableStateOf(saved.notifyJoins) }
    var notifyKeys by rememberSaveable(form) { mutableStateOf(saved.notifyKeys) }
    var encryptStorage by rememberSaveable(form) { mutableStateOf(saved.encryptStorage) }
    var cluster by rememberSaveable(form) { mutableStateOf(saved.cluster) }
    var bootstrapPort by rememberSaveable(form) { mutableStateOf(saved.bootstrapPort.toString()) }
    var tombstoneTtl by rememberSaveable(form) { mutableStateOf(saved.tombstoneTtlSec.toString()) }
    var maxValueBytes by rememberSaveable(form) { mutableStateOf(saved.maxValueBytes.toString()) }
    var maxKeys by rememberSaveable(form) { mutableStateOf(saved.maxKeys.toString()) }
    var repairRate by rememberSaveable(form) { mutableStateOf(saved.repairRate.toString()) }
    var chatHistory by rememberSaveable(form) { mutableStateOf(saved.chatHistory.toString()) }
    // What the last Apply would not keep. Without this a refused value stays in
    // the field with nothing in effect behind it.
    var refusals by rememberSaveable { mutableStateOf(listOf<String>()) }
    var notice by rememberSaveable { mutableStateOf("") }
    var restoring by rememberSaveable { mutableStateOf(false) }
    var pendingSwitch by rememberSaveable(stateSaver = SettingsSaver) { mutableStateOf<com.nexusriot.rezoagwe.core.Settings?>(null) }
    var pendingLimits by rememberSaveable(stateSaver = SettingsSaver) { mutableStateOf<com.nexusriot.rezoagwe.core.Settings?>(null) }
    var limitsWarning by rememberSaveable { mutableStateOf("") }

    fun proceed(updated: com.nexusriot.rezoagwe.core.Settings) {
        // Applying restarts a role, which closes and rebinds sockets: not work
        // for the frame the button was pressed on.
        if (updated.cluster != saved.cluster) pendingSwitch = updated
        else scope.launch(Dispatchers.IO) { Runtime.applySettings(context, updated) }
    }

    if (restoring) RestoreDialog(onDismiss = { restoring = false })
    pendingLimits?.let { target ->
        androidx.compose.material3.AlertDialog(
            onDismissRequest = { pendingLimits = null },
            title = { Text("Apply these storage limits?") },
            text = { Text(limitsWarning, modifier = Modifier.verticalScroll(rememberScrollState())) },
            confirmButton = { Button(onClick = {
                pendingLimits = null
                proceed(target)
            }) { Text("Apply") } },
            dismissButton = { Button(onClick = { pendingLimits = null }) { Text("Cancel") } },
        )
    }
    pendingSwitch?.let { target ->
        androidx.compose.material3.AlertDialog(
            onDismissRequest = { pendingSwitch = null },
            title = { Text("Switch cluster profile?") },
            text = { Text("Switch from ${saved.cluster} to ${target.cluster}. Current values, chat and identity stay in their profile. The destination loads its own data or starts empty with a new identity. Nothing is copied. Use Export then Import to migrate data explicitly.") },
            confirmButton = { Button(onClick = {
                pendingSwitch = null
                scope.launch(Dispatchers.IO) { Runtime.applySettings(context, target) }
            }) { Text("Switch") } },
            dismissButton = { Button(onClick = { pendingSwitch = null }) { Text("Cancel") } },
        )
    }

    // Saveable: a rotation while the file picker is open would otherwise come back
    // with no password, and write the file unencrypted.
    var exportPassword by rememberSaveable { mutableStateOf("") }
    var askingExport by rememberSaveable { mutableStateOf(false) }
    var encryptedImport by pendingImport
    var wrongPassword by rememberSaveable { mutableStateOf(false) }

    val export = androidx.activity.compose.rememberLauncherForActivityResult(
        androidx.activity.result.contract.ActivityResultContracts.CreateDocument("application/json")
    ) { uri -> if (uri != null) scope.launch(Dispatchers.IO) {
        refusals = emptyList(); notice = ""
        try {
            val file = Runtime.engine(context).exportFile()
            val data = WireJson.encodeToString(ExportFile.serializer(), file).toByteArray()
            val sealed = Vault(exportPassword).seal(Vault.EXPORT, data)
            (context.contentResolver.openOutputStream(uri) ?: error("the file could not be opened")).use { it.write(sealed) }
            notice = "Exported ${file.entries.size} entries from cluster ${file.cluster}" + if (exportPassword.isEmpty()) "" else ", encrypted"
        } catch (e: Exception) { refusals = listOf("Export failed: ${e.message}") }
        finally { exportPassword = "" }
    } }
    val importLauncher = androidx.activity.compose.rememberLauncherForActivityResult(
        androidx.activity.result.contract.ActivityResultContracts.OpenDocument()
    ) { uri -> if (uri != null) scope.launch(Dispatchers.IO) {
        refusals = emptyList(); notice = ""
        try {
            val data = (context.contentResolver.openInputStream(uri) ?: error("the file could not be opened")).use(Restore::read)
            wrongPassword = false
            val text = Vault.openBackup(data, "", Runtime.recoveryKey)
            if (text == null) encryptedImport = data
            else notice = Runtime.engine(context).importFile(text, false).message(saved.cluster)
        } catch (e: Exception) { refusals = listOf("Import failed: ${e.message}") }
    } }
    if (askingExport) {
        PasswordDialog(
            title = "Export profile data",
            text = "With a password, only that password opens the file, here or in the desktop app and rezoagwectl. " +
                "Leave it empty to export without encryption.",
            confirm = "Export",
            twice = true,
            onDismiss = { askingExport = false },
        ) {
            askingExport = false
            exportPassword = it
            export.launch("rezoagwe-${saved.cluster}-${System.currentTimeMillis()}.json")
        }
    }
    encryptedImport?.let { data ->
        PasswordDialog(
            title = "This file is encrypted",
            text = if (wrongPassword) "That is not its password." else BACKUP_PASSWORD_HINT,
            confirm = "Open",
            onDismiss = { encryptedImport = null },
        ) { password ->
            scope.launch(Dispatchers.IO) {
                try {
                    val text = Vault.openBackup(data, password, "")
                    wrongPassword = text == null
                    if (text != null) {
                        encryptedImport = null
                        notice = Runtime.engine(context).importFile(text, false).message(saved.cluster)
                    }
                } catch (e: Exception) {
                    encryptedImport = null
                    refusals = listOf("Import failed: ${e.message}")
                }
            }
        }
    }
    Column(
        modifier = Modifier
            .fillMaxSize()
            .verticalScroll(rememberScrollState())
            .padding(16.dp)
            .widthIn(max = 560.dp),
    ) {
        JoinCard()
        Field(nick, { nick = it }, "Nickname")
        Field(durability, { durability = it }, "Durability: snapshot, journal, journal-sync")
        Check("Start the node again when the phone starts, if it was running", startAtBoot) { startAtBoot = it }
        Text("Notify me, while this app is not on the screen, of", modifier = Modifier.padding(top = 8.dp))
        Check("messages to me", notifyMessages) { notifyMessages = it }
        Check("devices that ask to join, on an administrator’s node", notifyJoins) { notifyJoins = it }
        Field(notifyKeys, { notifyKeys = it }, "Changes of keys that start with (comma separated, * for all)")
        Text(
            text = "A notification names the keys and never shows a value.",
            style = MaterialTheme.typography.bodySmall,
            color = MaterialTheme.colorScheme.onSurfaceVariant,
        )
        Field(port, { port = it.filter(Char::isDigit) }, "Node port", numeric = true)
        Field(
            value = advertiseHost,
            onChange = { advertiseHost = it },
            label = "Advertise host (blank = ${NodeEngine.localIpv4()})",
        )
        Field(seeds, { seeds = it }, "Bootstrap seeds, comma separated")
        Field(cluster, { cluster = it }, "Cluster name")
        Field(psk, { psk = it }, "Pre-shared key", secret = true)
        Field(pskAccept, { pskAccept = it }, "Another key to accept (only while changing the key)", secret = true)
        Row(verticalAlignment = Alignment.CenterVertically) {
            Checkbox(checked = allowUnencrypted, onCheckedChange = { allowUnencrypted = it })
            Text("Allow nodes that do not encrypt yet (only while upgrading)")
        }
        Field(admins, { admins = it }, "Administrators: member ids, comma separated, or self")
        Text(
            text = "With administrators, only members they approve are talked to; the Peers screen lists them and " +
                "shows this node’s member id. Enter the same ones on every node. Blank: everybody with the key belongs.",
            style = MaterialTheme.typography.bodySmall,
            color = MaterialTheme.colorScheme.onSurfaceVariant,
        )
        Field(bootstrapPort, { bootstrapPort = it.filter(Char::isDigit) }, "Bootstrap port", numeric = true)
        Row(verticalAlignment = Alignment.CenterVertically) {
            Checkbox(checked = membersOnly, onCheckedChange = { membersOnly = it })
            Text("Rendezvous only for members: with administrators, nobody else gets the addresses of the nodes. Every node has to be of this version")
        }
        Field(
            value = tombstoneTtl,
            onChange = { tombstoneTtl = it.filter(Char::isDigit) },
            label = "Tombstone GC after (seconds, 0 = never)",
            numeric = true,
        )
        Field(maxValueBytes, { maxValueBytes = it.filter(Char::isDigit) }, "Largest value accepted, bytes (0 = no limit)", numeric = true)
        Field(maxKeys, { maxKeys = it.filter(Char::isDigit) }, "Most keys accepted (0 = no limit)", numeric = true)
        Text(
            text = "Limits apply to writes made here and to what peers send. Nothing already stored is " +
                "deleted. Use the same limits on every node: a key one node refuses and another holds " +
                "never converges.",
            style = MaterialTheme.typography.bodySmall,
            color = MaterialTheme.colorScheme.onSurfaceVariant,
        )
        Field(chatHistory, { chatHistory = it.filter(Char::isDigit) }, "Lines of chat to keep (0 = only the last 500)", numeric = true)
        Text(
            text = "Older lines can be scrolled back to and searched, and are passed on to nodes that missed them.",
            style = MaterialTheme.typography.bodySmall,
            color = MaterialTheme.colorScheme.onSurfaceVariant,
        )
        Row(verticalAlignment = Alignment.CenterVertically) {
            Checkbox(checked = encryptStorage, onCheckedChange = { encryptStorage = it })
            Text("Encrypt stored data")
        }
        StorageCard()
        Field(repairRate, { repairRate = it.filter(Char::isDigit) }, "Repair rate, bytes a second (0 = no limit)", numeric = true)
        Text(
            text = "The most this node sends to repair other nodes, for slow connections. Shared fairly " +
                "between the nodes that need repairs; new writes and chat are not slowed.",
            style = MaterialTheme.typography.bodySmall,
            color = MaterialTheme.colorScheme.onSurfaceVariant,
        )

        Text(
            text = "Every packet is encrypted. Without a pre-shared key the key comes from the " +
                "cluster name alone, which keeps two clusters on one network apart but provides " +
                "no secrecy. With administrators, change the key on an administrator’s Peers screen: the " +
                "members get it by themselves. Without: accept the new key on " +
                "every node, then use it on every node and accept the old one, then stop accepting " +
                "the old one. Nodes only talk to peers with the same key and cluster. " +
                "Spaces around the key and the cluster name are trimmed, since a keyboard that " +
                "adds one would otherwise cut this node off with nothing on screen to show it.",
            style = MaterialTheme.typography.bodySmall,
            color = MaterialTheme.colorScheme.onSurfaceVariant,
            modifier = Modifier.padding(vertical = 12.dp),
        )

        Button(
            modifier = Modifier.fillMaxWidth(),
            onClick = {
                val typed = saved.copy(
                    durability = durability,
                    nick = nick,
                    port = port.toIntOrNull() ?: saved.port,
                    advertiseHost = advertiseHost,
                    seeds = seeds,
                    psk = psk,
                    pskAccept = pskAccept,
                    allowUnencrypted = allowUnencrypted,
                    admins = admins,
                    bootstrapMembersOnly = membersOnly,
                    startAtBoot = startAtBoot,
                    notifyMessages = notifyMessages,
                    notifyJoins = notifyJoins,
                    notifyKeys = notifyKeys,
                    encryptStorage = encryptStorage,
                    cluster = cluster,
                    bootstrapPort = bootstrapPort.toIntOrNull() ?: saved.bootstrapPort,
                    tombstoneTtlSec = tombstoneTtl.toLongOrNull() ?: 0,
                    // Too many digits is refused with a reason, not read as something else.
                    maxValueBytes = if (maxValueBytes.isEmpty()) 0 else maxValueBytes.toIntOrNull() ?: -1,
                    maxKeys = if (maxKeys.isEmpty()) 0 else maxKeys.toIntOrNull() ?: -1,
                    repairRate = if (repairRate.isEmpty()) 0 else repairRate.toIntOrNull() ?: -1,
                    chatHistory = if (chatHistory.isEmpty()) 0 else chatHistory.toIntOrNull() ?: -1,
                )
                val updated = typed.sanitized(saved)
                refusals = typed.refusals(saved)
                // The form must never show a value that is not in effect, and the
                // state flow does not re-seed it when the only edit was refused:
                // the sanitized settings are identical to the stored ones, so
                // nothing recomposes. Put the kept values back by hand.
                nick = updated.nick
                port = updated.port.toString()
                advertiseHost = updated.advertiseHost
                seeds = updated.seeds
                notifyKeys = updated.notifyKeys
                psk = updated.psk
                encryptStorage = updated.encryptStorage
                pskAccept = updated.pskAccept
                admins = updated.admins
                cluster = updated.cluster
                bootstrapPort = updated.bootstrapPort.toString()
                tombstoneTtl = updated.tombstoneTtlSec.toString()
                maxValueBytes = updated.maxValueBytes.toString()
                maxKeys = updated.maxKeys.toString()
                repairRate = updated.repairRate.toString()
                chatHistory = updated.chatHistory.toString()
                if (updated.limits() == saved.limits()) proceed(updated) else scope.launch {
                    limitsWarning = withContext(Dispatchers.IO) {
                        Runtime.engine(context).previewLimits(updated.limits()).describe()
                    }
                    if (limitsWarning.isEmpty()) proceed(updated) else pendingLimits = updated
                }
            },
        ) { Text("Apply") }

        Text("Data migration is explicit. Export before switching, then import into the destination profile (merge by version).")
        Button(onClick = { askingExport = true }) { Text("Export profile data") }
        Button(onClick = { importLauncher.launch(arrayOf("application/json")) }) { Text("Import into this profile") }
        Text("Or preview a backup first, and restore only the keys you choose.", modifier = Modifier.padding(top = 8.dp))
        Button(onClick = { restoring = true }) { Text("Restore from a backup") }
        if (notice.isNotEmpty()) {
            Text(text = notice, style = MaterialTheme.typography.bodySmall, modifier = Modifier.padding(top = 8.dp))
        }
        if (refusals.isNotEmpty()) {
            Text(
                text = refusals.joinToString("\n"),
                style = MaterialTheme.typography.bodySmall,
                color = MaterialTheme.colorScheme.error,
                modifier = Modifier.padding(top = 8.dp),
            )
        }

        Text(
            text = "Changing the port, cluster or key restarts whichever role is running: those are " +
                "baked into the socket and the codec.",
            style = MaterialTheme.typography.bodySmall,
            color = MaterialTheme.colorScheme.onSurfaceVariant,
            modifier = Modifier.padding(top = 8.dp),
        )
    }
}

/** An encrypted file waiting for its password. Kept here, as saved state has no room for a file. */
private val pendingImport = mutableStateOf<ByteArray?>(null)

internal const val BACKUP_PASSWORD_HINT = "Enter its password, or the storage key if a node wrote it as a snapshot."

/** What protects the stored data and the keys, and the way back in when they are locked. */
@Composable
private fun StorageCard() {
    val context = LocalContext.current
    val scope = rememberCoroutineScope()
    val clipboard = androidx.compose.ui.platform.LocalClipboardManager.current
    val status by Runtime.storage.collectAsState()
    var key by rememberSaveable { mutableStateOf("") }
    var settingAside by rememberSaveable { mutableStateOf(false) }
    for (line in status.describe()) {
        Text(
            text = line,
            style = MaterialTheme.typography.bodySmall,
            color = if (status.locked.isNotEmpty()) MaterialTheme.colorScheme.error else MaterialTheme.colorScheme.onSurfaceVariant,
        )
    }
    if (status.hasKey) {
        Button(onClick = {
            clipboard.setText(androidx.compose.ui.text.AnnotatedString(Runtime.recoveryKey))
        }) { Text("Copy recovery key") }
    }
    if (status.locked.isEmpty()) return
    Field(key, { key = it }, "Recovery key", secret = true)
    Button(onClick = {
        scope.launch(Dispatchers.IO) { if (Runtime.unlock(context, key)) key = "" }
    }) { Text("Unlock") }
    Button(onClick = { settingAside = true }) { Text("Set locked data aside") }
    if (settingAside) {
        androidx.compose.material3.AlertDialog(
            onDismissRequest = { settingAside = false },
            title = { Text("Start again without the locked data?") },
            text = {
                Text("The files are renamed, not deleted, and only their recovery key opens them. This node starts empty " +
                    "with a new identity and fills up from other nodes.")
            },
            confirmButton = { Button(onClick = {
                settingAside = false
                scope.launch(Dispatchers.IO) { Runtime.setAsideLocked(context) }
            }) { Text("Set aside") } },
            dismissButton = { Button(onClick = { settingAside = false }) { Text("Cancel") } },
        )
    }
}

/** Asks for a password, [twice] when a typing mistake would lock somebody out. */
@Composable
internal fun PasswordDialog(
    title: String,
    text: String,
    confirm: String,
    twice: Boolean = false,
    onDismiss: () -> Unit,
    onConfirm: (String) -> Unit,
) {
    var password by rememberSaveable { mutableStateOf("") }
    var again by rememberSaveable { mutableStateOf("") }
    androidx.compose.material3.AlertDialog(
        onDismissRequest = onDismiss,
        title = { Text(title) },
        text = {
            Column(modifier = Modifier.verticalScroll(rememberScrollState())) {
                Text(text)
                Field(password, { password = it }, "Password", secret = true)
                if (twice) {
                    Field(again, { again = it }, "Password again", secret = true)
                    if (again.isNotEmpty() && again != password) Text("The passwords differ.", color = MaterialTheme.colorScheme.error)
                }
            }
        },
        confirmButton = { Button(enabled = !twice || again == password, onClick = { onConfirm(password) }) { Text(confirm) } },
        dismissButton = { Button(onClick = onDismiss) { Text("Cancel") } },
    )
}

@Composable
private fun Check(text: String, checked: Boolean, onChange: (Boolean) -> Unit) {
    Row(verticalAlignment = Alignment.CenterVertically) {
        Checkbox(checked = checked, onCheckedChange = onChange)
        Text(text)
    }
}

@Composable
private fun Field(
    value: String,
    onChange: (String) -> Unit,
    label: String,
    numeric: Boolean = false,
    secret: Boolean = false,
) {
    OutlinedTextField(
        value = value,
        onValueChange = onChange,
        label = { Text(label) },
        singleLine = true,
        keyboardOptions = if (numeric) {
            KeyboardOptions(keyboardType = KeyboardType.Number)
        } else {
            KeyboardOptions.Default
        },
        visualTransformation = if (secret) PasswordVisualTransformation() else VisualTransformation.None,
        modifier = Modifier
            .fillMaxWidth()
            .padding(vertical = 4.dp),
    )
}
