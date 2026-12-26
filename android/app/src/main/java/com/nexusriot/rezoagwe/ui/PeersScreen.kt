package com.nexusriot.rezoagwe.ui

import androidx.compose.foundation.clickable
import androidx.compose.foundation.layout.Arrangement
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.fillMaxSize
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.lazy.LazyColumn
import androidx.compose.foundation.lazy.items
import androidx.compose.material3.AlertDialog
import androidx.compose.material3.Button
import androidx.compose.material3.Card
import androidx.compose.material3.Checkbox
import androidx.compose.material3.HorizontalDivider
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.OutlinedButton
import androidx.compose.material3.OutlinedTextField
import androidx.compose.material3.RadioButton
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
import androidx.compose.ui.platform.LocalClipboardManager
import androidx.compose.ui.platform.LocalContext
import androidx.compose.ui.text.AnnotatedString
import androidx.compose.ui.text.font.FontFamily
import androidx.compose.ui.text.font.FontWeight
import androidx.compose.ui.unit.dp
import com.nexusriot.rezoagwe.core.MemberOverview
import com.nexusriot.rezoagwe.core.NodeEngine
import com.nexusriot.rezoagwe.core.RuleView
import com.nexusriot.rezoagwe.core.Runtime
import com.nexusriot.rezoagwe.proto.Role
import com.nexusriot.rezoagwe.proto.WriteRule
import com.nexusriot.rezoagwe.service.NodeService
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.launch

@Composable
fun PeersScreen(node: NodeEngine) {
    val peers by node.peerList.collectAsState()
    val status by node.status.collectAsState()
    val members by node.membersFlow.collectAsState()
    val settings by Runtime.settings.collectAsState()
    val context = LocalContext.current
    val scope = rememberCoroutineScope()

    Column(modifier = Modifier.fillMaxSize()) {
        Card(modifier = Modifier
            .fillMaxWidth()
            .padding(12.dp)) {
            Column(modifier = Modifier.padding(12.dp)) {
                Text("Node", fontWeight = FontWeight.Bold)
                Text(
                    text = "id ${status.nodeId.take(8)}  ·  cluster ${status.cluster}",
                    style = MaterialTheme.typography.bodySmall,
                    fontFamily = FontFamily.Monospace,
                    color = MaterialTheme.colorScheme.onSurfaceVariant,
                )
                Text(
                    text = "seeds " + settings.seedList().joinToString(", ").ifEmpty { "(none)" },
                    style = MaterialTheme.typography.bodySmall,
                    color = MaterialTheme.colorScheme.onSurfaceVariant,
                )
                Row(
                    modifier = Modifier.padding(top = 8.dp),
                    horizontalArrangement = Arrangement.spacedBy(8.dp),
                ) {
                    if (status.running) {
                        // Stopping sends a goodbye to every peer, so it belongs off
                        // the UI thread: Android refuses a datagram sent from there,
                        // and the goodbye was being dropped.
                        OutlinedButton(onClick = {
                            scope.launch(Dispatchers.IO) { Runtime.stopNode(context) }
                        }) { Text("Stop node") }
                    } else {
                        Button(onClick = {
                            scope.launch(Dispatchers.IO) { Runtime.startNode(context) }
                            // The service is what keeps the node gossiping once the
                            // screen goes away.
                            NodeService.ensureRunning(context)
                        }) { Text("Start node") }
                    }
                }
            }
        }

        if (peers.isEmpty()) {
            Text(
                text = if (status.running) {
                    "No peers yet. Check that a bootstrap seed is reachable, or that another node is on this network."
                } else {
                    "The node is stopped."
                },
                modifier = Modifier.padding(16.dp),
                color = MaterialTheme.colorScheme.onSurfaceVariant,
            )
        }

        LazyColumn(modifier = Modifier.fillMaxSize()) {
            items(peers, key = { it.addr }) { peer ->
                Row(
                    modifier = Modifier
                        .fillMaxWidth()
                        .padding(horizontal = 12.dp, vertical = 10.dp),
                    verticalAlignment = Alignment.CenterVertically,
                ) {
                    Column(modifier = Modifier.weight(1f)) {
                        Text(
                            text = peer.nick.ifEmpty { peer.addr },
                            fontWeight = FontWeight.Bold,
                            color = colorFor(peer.addr),
                        )
                        Text(
                            text = peer.addr,
                            style = MaterialTheme.typography.bodySmall,
                            fontFamily = FontFamily.Monospace,
                            color = MaterialTheme.colorScheme.onSurfaceVariant,
                        )
                    }
                    val age = (System.currentTimeMillis() - peer.lastSeenMs) / 1000
                    Text(
                        text = "seen ${formatUptime(age)} ago",
                        style = MaterialTheme.typography.labelSmall,
                        color = MaterialTheme.colorScheme.outline,
                    )
                }
                HorizontalDivider()
            }
            item(key = "members") { MembersCard(node, members) }
            if (members.managed) item(key = "joining") { JoiningCard(node, members) }
            if (members.managed) item(key = "rules") { RulesCard(node, members) }
            if (members.managed) item(key = "readers") { ReadersCard(node, members) }
        }
    }
}

@Composable
internal fun RadioChoice(text: String, selected: Boolean, pick: () -> Unit) {
    Row(modifier = Modifier.fillMaxWidth().clickable(onClick = pick), verticalAlignment = Alignment.CenterVertically) {
        RadioButton(selected = selected, onClick = pick)
        Text(text)
    }
}

/** Which members may change which keys, and on an administrator's node the say over it. */
@Composable
private fun RulesCard(node: NodeEngine, o: MemberOverview) {
    val scope = rememberCoroutineScope()
    var prefix by rememberSaveable { mutableStateOf("") }
    var mode by rememberSaveable { mutableStateOf(MODE_MEMBERS) }
    var chosen by remember { mutableStateOf(emptySet<String>()) }
    var notice by remember { mutableStateOf("") }
    // What is asked about before it is sent: the prefix, the writers, and whether the rule goes away.
    var asking by remember { mutableStateOf<Triple<String, List<String>, Boolean>?>(null) }
    val writers = o.members.filter { it.role == Role.WRITER }

    asking?.let { (at, who, off) ->
        val keys = RuleView.describePrefix(at)
        AlertDialog(
            onDismissRequest = { asking = null },
            title = { Text(if (off) "Remove the rule for $keys?" else "Set a rule for $keys?") },
            text = {
                Text(if (off) "The next shorter rule that fits holds then, or every writer may change them."
                    else "Every node goes by it within seconds. Values that are there already are kept.")
            },
            confirmButton = {
                TextButton(onClick = {
                    asking = null
                    // It is sent to every node at once, which Android refuses from the UI thread.
                    scope.launch(Dispatchers.IO) {
                        notice = try {
                            node.setRule(at, who, off).describe().replaceFirstChar { it.uppercase() }.ifEmpty { "Done" }
                        } catch (e: Exception) {
                            "Nothing was changed: ${e.message}"
                        }
                    }
                }) { Text(if (off) "Remove" else "Set the rule") }
            },
            dismissButton = { TextButton(onClick = { asking = null }) { Text("Cancel") } },
        )
    }

    Card(modifier = Modifier.fillMaxWidth().padding(12.dp)) {
        Column(modifier = Modifier.padding(12.dp)) {
            Text("Who may change what", fontWeight = FontWeight.Bold)
            Text("The rule with the longest beginning that fits a key holds for it. Everybody can still read them.",
                style = MaterialTheme.typography.bodySmall, color = MaterialTheme.colorScheme.onSurfaceVariant)
            if (o.rules.isEmpty()) {
                Text("There are no rules: every writer may change every key.", style = MaterialTheme.typography.bodySmall)
            }
            o.rules.forEach { r ->
                Column(modifier = Modifier.padding(top = 10.dp)) {
                    Text(r.prefix.ifEmpty { "(every key)" }, fontFamily = FontFamily.Monospace)
                    Text(r.who, style = MaterialTheme.typography.bodySmall)
                    if (o.admin) TextButton(onClick = { asking = Triple(r.prefix, emptyList(), true) }) { Text("Remove") }
                }
            }
            if (notice.isNotEmpty()) Text(notice, style = MaterialTheme.typography.bodySmall)
            if (o.admin) {
                OutlinedTextField(
                    value = prefix, onValueChange = { prefix = it }, label = { Text("Keys that start with") },
                    supportingText = { Text("Leave it empty for every key.") }, singleLine = true, modifier = Modifier.fillMaxWidth(),
                )
                Text("May be changed by", modifier = Modifier.padding(top = 8.dp))
                RadioChoice("these members", mode == MODE_MEMBERS) { mode = MODE_MEMBERS }
                if (mode == MODE_MEMBERS) {
                    if (writers.isEmpty()) Text("There is no member with the right to write.", style = MaterialTheme.typography.bodySmall)
                    writers.forEach { m ->
                        val toggle = { chosen = if (m.member in chosen) chosen - m.member else chosen + m.member }
                        Row(modifier = Modifier.fillMaxWidth().padding(start = 24.dp).clickable(onClick = toggle), verticalAlignment = Alignment.CenterVertically) {
                            Checkbox(checked = m.member in chosen, onCheckedChange = { toggle() })
                            Text("${m.nick.ifEmpty { "(no name)" }}  ·  ${m.member.take(8)}")
                        }
                    }
                }
                RadioChoice("administrators only", mode == MODE_ADMINS) { mode = MODE_ADMINS }
                RadioChoice("every writer", mode == MODE_ANYONE) { mode = MODE_ANYONE }
                TextButton(onClick = {
                    val who = when (mode) {
                        MODE_ANYONE -> listOf(WriteRule.ANY_WRITER)
                        MODE_ADMINS -> emptyList()
                        else -> writers.map { it.member }.filter { it in chosen }
                    }
                    if (mode == MODE_MEMBERS && who.isEmpty()) notice = "Choose at least one member."
                    else asking = Triple(prefix, who, false)
                }) { Text("Set the rule") }
            }
        }
    }
}

private const val MODE_MEMBERS = "members"
private const val MODE_ADMINS = "admins"
private const val MODE_ANYONE = "anyone"

/** Who can read which values, and on an administrator's node the say over it. */
@Composable
private fun ReadersCard(node: NodeEngine, o: MemberOverview) {
    val scope = rememberCoroutineScope()
    var prefix by rememberSaveable { mutableStateOf("") }
    var chosen by remember { mutableStateOf(emptySet<String>()) }
    var notice by remember { mutableStateOf("") }
    // What is asked about before it is done: the prefix, the readers, and whether it is made readable for all.
    var asking by remember { mutableStateOf<Triple<String, List<String>, Boolean>?>(null) }
    val others = o.members.filter { it.role == Role.WRITER || it.role == Role.READER }

    asking?.let { (at, who, off) ->
        val keys = RuleView.describePrefix(at)
        AlertDialog(
            onDismissRequest = { asking = null },
            title = { Text(if (off) "Let everybody read $keys?" else "Make $keys private?") },
            text = {
                Text(if (off) "The values are decrypted on every node."
                    else "Only administrators${if (who.isEmpty()) "" else " and the ${who.size} member(s) you chose"} can then read the values. " +
                        "The other nodes keep them encrypted. Names of keys stay visible, and what somebody has read already cannot be taken back.")
            },
            confirmButton = {
                TextButton(onClick = {
                    asking = null
                    // It is sent to every node at once, which Android refuses from the UI thread.
                    scope.launch(Dispatchers.IO) {
                        notice = try {
                            node.setReaders(at, who, off).describe()
                        } catch (e: Exception) {
                            "Nothing was changed: ${e.message}"
                        }
                    }
                }) { Text(if (off) "Decrypt" else "Make private") }
            },
            dismissButton = { TextButton(onClick = { asking = null }) { Text("Cancel") } },
        )
    }

    Card(modifier = Modifier.fillMaxWidth().padding(12.dp)) {
        Column(modifier = Modifier.padding(12.dp)) {
            Text("Who can read what", fontWeight = FontWeight.Bold)
            Text("Values are encrypted where the beginning of the key says so; the longest that fits holds. Whoever may write there " +
                "can do so without being able to read.",
                style = MaterialTheme.typography.bodySmall, color = MaterialTheme.colorScheme.onSurfaceVariant)
            if (o.privates.isEmpty()) Text("Nothing is private: every member can read every value.", style = MaterialTheme.typography.bodySmall)
            o.privates.forEach { r ->
                Column(modifier = Modifier.padding(top = 10.dp)) {
                    Text(r.prefix.ifEmpty { "(every key)" }, fontFamily = FontFamily.Monospace)
                    Text(r.who, style = MaterialTheme.typography.bodySmall)
                    if (o.admin) TextButton(onClick = { asking = Triple(r.prefix, emptyList(), true) }) { Text("End") }
                }
            }
            if (notice.isNotEmpty()) Text(notice, style = MaterialTheme.typography.bodySmall)
            if (o.admin) {
                OutlinedTextField(
                    value = prefix, onValueChange = { prefix = it }, label = { Text("Keys that start with") },
                    supportingText = { Text("Leave it empty for every key.") }, singleLine = true, modifier = Modifier.fillMaxWidth(),
                )
                Text("Can be read by administrators and", modifier = Modifier.padding(top = 8.dp))
                if (others.isEmpty()) Text("nobody else: there is no other member yet.", style = MaterialTheme.typography.bodySmall)
                others.forEach { m ->
                    val toggle = { chosen = if (m.member in chosen) chosen - m.member else chosen + m.member }
                    Row(modifier = Modifier.fillMaxWidth().clickable(onClick = toggle), verticalAlignment = Alignment.CenterVertically) {
                        Checkbox(checked = m.member in chosen, onCheckedChange = { toggle() })
                        Text("${m.nick.ifEmpty { "(no name)" }}  ·  ${m.member.take(8)}")
                    }
                }
                TextButton(onClick = { asking = Triple(prefix, others.map { it.member }.filter { it in chosen }, false) }) { Text("Make private") }
            }
        }
    }
}

/** Who belongs to the cluster, and on an administrator's node the say over it. */
@Composable
private fun MembersCard(node: NodeEngine, o: MemberOverview) {
    val scope = rememberCoroutineScope()
    val clipboard = LocalClipboardManager.current
    var notice by remember { mutableStateOf("") }
    var removing by remember { mutableStateOf<String?>(null) }
    var changeKey by remember { mutableStateOf(true) }
    var vouching by remember { mutableStateOf(false) }

    // It is sent to every node at once, which Android refuses from the UI thread.
    fun decide(member: String, role: String, newKey: Boolean = false) {
        scope.launch(Dispatchers.IO) {
            notice = try {
                val r = if (newKey) node.removeMember(member, true) else node.setMember(member, role)
                "${r.nick.ifEmpty { "Member" }} is now: ${r.role}" + if (newKey) ". The key was changed" else ""
            } catch (e: Exception) {
                "Nothing was changed: ${e.message}"
            }
        }
    }

    removing?.let { member ->
        val name = o.members.firstOrNull { it.member == member }?.nick.orEmpty().ifEmpty { member }
        AlertDialog(
            onDismissRequest = { removing = null },
            title = { Text("Remove $name?") },
            text = {
                Column {
                    Text("The other nodes stop talking to it. It keeps what it has stored. It knows the pre-shared key, and could read " +
                        "traffic it captures until that is changed. The other members get a new key by themselves.")
                    Row(modifier = Modifier.clickable { changeKey = !changeKey }, verticalAlignment = Alignment.CenterVertically) {
                        Checkbox(checked = changeKey, onCheckedChange = { changeKey = it })
                        Text("Also change the pre-shared key")
                    }
                }
            },
            confirmButton = {
                TextButton(onClick = {
                    removing = null
                    decide(member, Role.REMOVED, changeKey)
                }) { Text("Remove") }
            },
            dismissButton = { TextButton(onClick = { removing = null }) { Text("Cancel") } },
        )
    }

    if (vouching) {
        AlertDialog(
            onDismissRequest = { vouching = false },
            title = { Text("Sign ${o.unproven} key(s)?") },
            text = {
                Text("They become this node's own values, and every other node takes them. Do this only if you believe " +
                    "they are right: nobody can tell any more who wrote them. The Diagnostics screen names some of them.")
            },
            confirmButton = {
                TextButton(onClick = {
                    vouching = false
                    scope.launch(Dispatchers.IO) {
                        notice = try {
                            node.vouch().describe().replaceFirstChar { it.uppercase() }
                        } catch (e: Exception) {
                            "Nothing was signed: ${e.message}"
                        }
                    }
                }) { Text("Sign them") }
            },
            dismissButton = { TextButton(onClick = { vouching = false }) { Text("Cancel") } },
        )
    }

    @Composable
    fun Member(member: String, nick: String, role: String, addr: String, actions: List<Pair<String, () -> Unit>>) {
        Column(modifier = Modifier.padding(top = 10.dp)) {
            Text("${nick.ifEmpty { "(no name)" }}  ·  $role" + if (addr.isEmpty()) "" else "  ·  $addr")
            Text(member, style = MaterialTheme.typography.bodySmall, fontFamily = FontFamily.Monospace)
            if (o.admin && actions.isNotEmpty()) Row {
                actions.forEach { (label, act) -> TextButton(onClick = act) { Text(label) } }
            }
        }
    }

    Card(modifier = Modifier.fillMaxWidth().padding(12.dp)) {
        Column(modifier = Modifier.padding(12.dp)) {
            Text("Members", fontWeight = FontWeight.Bold)
            Text("This node: ${o.self}", style = MaterialTheme.typography.bodySmall, fontFamily = FontFamily.Monospace)
            Text(o.describe(), style = MaterialTheme.typography.bodySmall, color = MaterialTheme.colorScheme.onSurfaceVariant)
            TextButton(onClick = {
                clipboard.setText(AnnotatedString(o.self))
                notice = "Member id copied"
            }) { Text("Copy member id") }
            if (notice.isNotEmpty()) Text(notice, style = MaterialTheme.typography.bodySmall)
            if (o.unproven > 0) {
                Text("${o.unproven} stored key(s) are not signed by a member, so other nodes do not get them from here.",
                    style = MaterialTheme.typography.bodySmall)
                TextButton(onClick = { vouching = true }) { Text("Sign them") }
            }
            if (o.managed) {
                o.waiting.forEach { w ->
                    Member(w.member, w.nick, "waiting", w.addr, if (w.rendezvous) listOf(
                        "Approve" to { decide(w.member, Role.RENDEZVOUS) },
                    ) else listOf(
                        "Approve" to { decide(w.member, Role.WRITER) },
                        "Read-only" to { decide(w.member, Role.READER) },
                    ))
                }
                o.members.forEach { m ->
                    Member(m.member, m.nick, m.role, m.addr, if (m.role == Role.ADMIN) emptyList() else listOfNotNull(
                        ("Allow writing" to { decide(m.member, Role.WRITER) }).takeIf { m.role != Role.WRITER && m.role != Role.RENDEZVOUS },
                        ("Read-only" to { decide(m.member, Role.READER) }).takeIf { m.role != Role.READER && m.role != Role.RENDEZVOUS },
                        ("Remove" to { removing = m.member; changeKey = true }).takeIf { m.role != Role.REMOVED },
                    ))
                }
            }
        }
    }
}
