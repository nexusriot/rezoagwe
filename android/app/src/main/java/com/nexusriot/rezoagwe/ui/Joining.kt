package com.nexusriot.rezoagwe.ui

import androidx.compose.foundation.Canvas
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.aspectRatio
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.layout.widthIn
import androidx.compose.foundation.rememberScrollState
import androidx.compose.foundation.text.selection.SelectionContainer
import androidx.compose.foundation.verticalScroll
import androidx.compose.material3.AlertDialog
import androidx.compose.material3.Card
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.OutlinedTextField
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
import androidx.compose.ui.Modifier
import androidx.compose.ui.geometry.Offset
import androidx.compose.ui.geometry.Size
import androidx.compose.ui.graphics.Color
import androidx.compose.ui.platform.LocalClipboardManager
import androidx.compose.ui.platform.LocalContext
import androidx.compose.ui.text.AnnotatedString
import androidx.compose.ui.text.font.FontFamily
import androidx.compose.ui.text.font.FontWeight
import androidx.compose.ui.unit.dp
import com.nexusriot.rezoagwe.core.Invitations
import com.nexusriot.rezoagwe.core.Invited
import com.nexusriot.rezoagwe.core.MemberOverview
import com.nexusriot.rezoagwe.core.NodeEngine
import com.nexusriot.rezoagwe.core.Runtime
import com.nexusriot.rezoagwe.core.moment
import com.nexusriot.rezoagwe.proto.Role
import com.nexusriot.rezoagwe.service.NodeService
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.launch

/** The margin a QR code needs, in modules. */
private const val QR_MARGIN = 4

/** A code drawn from lines of # and ., always dark on white: that is what readers look for. */
@Composable
private fun QrCode(rows: List<String>) {
    Canvas(modifier = Modifier.widthIn(max = 280.dp).fillMaxWidth().aspectRatio(1f)) {
        // Whole pixels, or thin lines show between the modules.
        val unit = (size.width / (rows.size + 2 * QR_MARGIN)).toInt().coerceAtLeast(1).toFloat()
        val from = (size.width - unit * rows.size) / 2
        drawRect(Color.White)
        rows.forEachIndexed { y, row ->
            row.forEachIndexed { x, m ->
                if (m == '#') drawRect(Color.Black, Offset(from + x * unit, from + y * unit), Size(unit, unit))
            }
        }
    }
}

@Composable
private fun InvitationDialog(i: Invited, onDismiss: () -> Unit) {
    val clipboard = LocalClipboardManager.current
    AlertDialog(
        onDismissRequest = {}, // it is shown only once, so a stray touch must not take it away
        title = { Text("Invitation") },
        text = {
            Column(modifier = Modifier.verticalScroll(rememberScrollState())) {
                Text("It lets in one ${i.role}, once, until ${moment(i.expires)}. Scan it with the other device’s camera, or paste the code " +
                    "in its settings. It is shown only now, and whoever has it can use it.")
                i.qr?.let { QrCode(it) }
                SelectionContainer { Text(i.code, fontFamily = FontFamily.Monospace, style = MaterialTheme.typography.bodySmall) }
                Text("The device looks for this node at ${i.addrs.joinToString(" or ")}, and this node has to be running then.",
                    style = MaterialTheme.typography.bodySmall, modifier = Modifier.padding(top = 8.dp))
            }
        },
        confirmButton = { TextButton(onClick = onDismiss) { Text("Done") } },
        dismissButton = { TextButton(onClick = { clipboard.setText(AnnotatedString(i.code)) }) { Text("Copy code") } },
    )
}

/** What an administrator does about invitations, and what everybody sees about the key. */
@Composable
internal fun JoiningCard(node: NodeEngine, o: MemberOverview) {
    val scope = rememberCoroutineScope()
    var role by rememberSaveable { mutableStateOf(Role.WRITER) }
    var days by rememberSaveable { mutableStateOf(1L) }
    var address by rememberSaveable { mutableStateOf("") }
    var notice by remember { mutableStateOf("") }
    var made by remember { mutableStateOf<Invited?>(null) }
    var changing by remember { mutableStateOf(false) }

    // Keys take a while to work out, and packets may not be sent from the UI thread.
    fun act(what: () -> String) {
        scope.launch(Dispatchers.IO) {
            notice = try { what() } catch (e: Exception) { "Nothing was changed: ${e.message}" }
        }
    }

    made?.let { InvitationDialog(it) { made = null } }
    if (changing) {
        AlertDialog(
            onDismissRequest = { changing = false },
            title = { Text("Change the pre-shared key?") },
            text = { Text("Every member that is here gets the new one within seconds, and the others when they return. Nobody else does.") },
            confirmButton = {
                TextButton(onClick = {
                    changing = false
                    act { node.changeKey(); "The key was changed" }
                }) { Text("Change it") }
            },
            dismissButton = { TextButton(onClick = { changing = false }) { Text("Cancel") } },
        )
    }

    Card(modifier = Modifier.fillMaxWidth().padding(12.dp)) {
        Column(modifier = Modifier.padding(12.dp)) {
            if (notice.isNotEmpty()) Text(notice, style = MaterialTheme.typography.bodySmall)
            if (o.admin) {
                Text("Invitations", fontWeight = FontWeight.Bold)
                Text("An invitation lets one device in, once, without a key to type.",
                    style = MaterialTheme.typography.bodySmall, color = MaterialTheme.colorScheme.onSurfaceVariant)
                o.invites.forEach { i ->
                    Text("${i.id}  ·  ${i.describe()}", modifier = Modifier.padding(top = 8.dp))
                    TextButton(onClick = { act { node.cancelInvite(i.id); "" } }) { Text(if (i.isOpen()) "Cancel it" else "Clear") }
                }
                RadioChoice("It may read and write", role == Role.WRITER) { role = Role.WRITER }
                RadioChoice("It may only read", role == Role.READER) { role = Role.READER }
                RadioChoice("It is a rendezvous", role == Role.RENDEZVOUS) { role = Role.RENDEZVOUS }
                Row {
                    for (n in listOf(1L, 7L, 30L)) {
                        TextButton(onClick = { days = n }) {
                            Text(if (n == 1L) "1 day" else "$n days", fontWeight = if (days == n) FontWeight.Bold else FontWeight.Normal,
                                color = if (days == n) MaterialTheme.colorScheme.primary else MaterialTheme.colorScheme.outline)
                        }
                    }
                }
                OutlinedTextField(
                    value = address, onValueChange = { address = it }, singleLine = true, modifier = Modifier.fillMaxWidth(),
                    label = { Text("Address of this node") },
                    supportingText = { Text("Leave it empty for ${node.addr}.") },
                )
                TextButton(onClick = {
                    act {
                        made = node.invite(role, days * Invitations.DEFAULT_INVITE_SEC, address.split(',').map { it.trim() }.filter { it.isNotEmpty() })
                        ""
                    }
                }) { Text("Invite a device") }
            }
            Text("Pre-shared key", fontWeight = FontWeight.Bold, modifier = Modifier.padding(top = 8.dp))
            o.key.describe().forEach { Text(it.replaceFirstChar(Char::uppercase), style = MaterialTheme.typography.bodySmall) }
            if (o.admin) TextButton(onClick = { changing = true }) { Text("Change the key") }
        }
    }
}

/** Joining another cluster with a code that was pasted. One that was scanned comes in through [Runtime.invitation]. */
@Composable
internal fun JoinCard() {
    var code by rememberSaveable { mutableStateOf("") }
    Card(modifier = Modifier.fillMaxWidth()) {
        Column(modifier = Modifier.padding(12.dp)) {
            Text("Join a cluster", fontWeight = FontWeight.Bold)
            Text("Scan the code of an invitation with the camera, or paste it here. An administrator makes one on their Peers screen.",
                style = MaterialTheme.typography.bodySmall, color = MaterialTheme.colorScheme.onSurfaceVariant)
            OutlinedTextField(value = code, onValueChange = { code = it }, label = { Text("Invitation code") }, modifier = Modifier.fillMaxWidth())
            TextButton(enabled = code.isNotBlank(), onClick = { Runtime.offerInvitation(code) }) { Text("Join") }
        }
    }
}

/** Asks before anything is done with a code: a link can come from anywhere. */
@Composable
internal fun JoinDialog() {
    val code by Runtime.invitation.collectAsState()
    val text = code ?: return
    val context = LocalContext.current
    // Not the screen's: joining goes on when the phone is turned meanwhile.
    val busy by Runtime.joining.collectAsState()
    val problem by Runtime.joinError.collectAsState()
    val preview = remember(text) { runCatching { Runtime.previewInvitation(text) } }
    val v = preview.getOrNull()
    val close = { Runtime.offerInvitation(null) }
    AlertDialog(
        onDismissRequest = { if (!busy) close() },
        title = { Text(if (v == null) "This is no invitation" else "Join the cluster \"${v.cluster}\"?") },
        text = {
            Column(modifier = Modifier.verticalScroll(rememberScrollState())) {
                if (v == null) Text(preview.exceptionOrNull()?.message.orEmpty())
                else Text("The invitation is from administrator ${v.admin}, whose node is at ${v.addrs.joinToString(" or ")}. The cluster, " +
                    "pre-shared key, administrators and seeds in the settings are replaced. What this node holds of " +
                    "\"${Runtime.settings.value.cluster}\" stays stored under that name.")
                if (busy) Text("Asking…", modifier = Modifier.padding(top = 8.dp))
                if (problem.isNotEmpty()) Text(problem, color = MaterialTheme.colorScheme.error, modifier = Modifier.padding(top = 8.dp))
            }
        },
        confirmButton = {
            if (v != null) TextButton(enabled = !busy, onClick = {
                Runtime.join(context.applicationContext, text) { NodeService.ensureRunning(context.applicationContext) }
            }) { Text("Join") }
        },
        dismissButton = { TextButton(enabled = !busy, onClick = close) { Text(if (v == null) "Close" else "Cancel") } },
    )
}
