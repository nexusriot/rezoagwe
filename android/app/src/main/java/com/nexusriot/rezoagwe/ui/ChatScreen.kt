package com.nexusriot.rezoagwe.ui

import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.fillMaxSize
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.lazy.LazyColumn
import androidx.compose.foundation.lazy.items
import androidx.compose.foundation.lazy.rememberLazyListState
import androidx.compose.foundation.text.KeyboardActions
import androidx.compose.foundation.text.KeyboardOptions
import androidx.compose.material.icons.Icons
import androidx.compose.material.icons.automirrored.filled.Send
import androidx.compose.material.icons.filled.History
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
import androidx.compose.ui.text.font.FontFamily
import androidx.compose.ui.text.font.FontWeight
import androidx.compose.ui.text.input.ImeAction
import androidx.compose.ui.unit.dp
import com.nexusriot.rezoagwe.core.NodeEngine
import com.nexusriot.rezoagwe.proto.ChatEntry
import com.nexusriot.rezoagwe.proto.ChatKind
import java.text.SimpleDateFormat
import java.util.Date
import java.util.Locale
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.launch
import kotlinx.coroutines.withContext

private val TIME = SimpleDateFormat("HH:mm:ss", Locale.US)
private val DATE_TIME = SimpleDateFormat("yyyy-MM-dd HH:mm:ss", Locale.US)
private const val HISTORY_PAGE = 100

@Composable
fun ChatScreen(node: NodeEngine) {
    val messages by node.chat.collectAsState()
    val status by node.status.collectAsState()
    // Saveable, not merely remembered: a rotation emptied the composer and the
    // line being typed was simply gone, with nothing to say so. A tablet is the
    // device that gets rotated mid-sentence.
    var draft by rememberSaveable { mutableStateOf("") }
    val listState = rememberLazyListState()
    val scope = rememberCoroutineScope()
    var browsing by rememberSaveable { mutableStateOf(false) }
    if (browsing) return HistoryPane(node, status.addr) { browsing = false }

    LaunchedEffect(messages.size) {
        if (messages.isNotEmpty()) listState.animateScrollToItem(messages.size - 1)
    }

    // One definition of "send", so the keyboard's send key and the button can
    // never drift apart.
    val send: () -> Unit = {
        val text = draft
        if (text.isNotBlank()) {
            draft = ""
            // Off the main thread: sending dials peers, and an unreachable
            // one must never stall the UI.
            scope.launch(Dispatchers.IO) { node.submit(text) }
        }
    }

    Column(modifier = Modifier.fillMaxSize()) {
        LazyColumn(
            state = listState,
            modifier = Modifier
                .weight(1f)
                .fillMaxWidth(),
        ) {
            items(messages) { entry -> ChatLine(entry, status.addr, node.nodeId) }
        }
        Row(
            modifier = Modifier
                .fillMaxWidth()
                .padding(8.dp),
            verticalAlignment = Alignment.CenterVertically,
        ) {
            OutlinedTextField(
                value = draft,
                onValueChange = { draft = it },
                modifier = Modifier.weight(1f),
                placeholder = { Text("Message, or /help for commands") },
                singleLine = true,
                // Without these the keyboard offers a generic Done key that does
                // nothing, and the only way to say anything is to aim for the
                // arrow — while every other front end sends on Enter.
                keyboardOptions = KeyboardOptions(imeAction = ImeAction.Send),
                keyboardActions = KeyboardActions(onSend = { send() }),
            )
            IconButton(onClick = { browsing = true }) {
                Icon(Icons.Filled.History, contentDescription = "Older messages")
            }
            IconButton(
                enabled = draft.isNotBlank(),
                onClick = send,
            ) {
                Icon(Icons.AutoMirrored.Filled.Send, contentDescription = "Send")
            }
        }
    }
}

/**
 * What was said before, a page at a time, and searched. It stands still while new
 * lines arrive; the live conversation is behind it.
 */
@Composable
private fun HistoryPane(node: NodeEngine, selfAddr: String, onClose: () -> Unit) {
    var typed by rememberSaveable { mutableStateOf("") }
    var query by rememberSaveable { mutableStateOf("") }
    // Not saved: a history has no room in saved state. It is read again.
    var lines by remember { mutableStateOf<List<ChatEntry>>(emptyList()) }
    var next by remember { mutableStateOf("") }
    var loading by remember { mutableStateOf(true) }
    val listState = rememberLazyListState()
    val scope = rememberCoroutineScope()
    val search = { query = typed.trim() }

    androidx.activity.compose.BackHandler(onBack = onClose)
    LaunchedEffect(node, query) {
        loading = true
        val page = withContext(Dispatchers.IO) { node.chatPage(query = query, limit = HISTORY_PAGE) }
        lines = page.lines
        next = page.next
        loading = false
        if (lines.isNotEmpty()) listState.scrollToItem(lines.size) // the button above them counts
    }
    Column(modifier = Modifier.fillMaxSize()) {
        Row(modifier = Modifier.fillMaxWidth().padding(8.dp), verticalAlignment = Alignment.CenterVertically) {
            OutlinedTextField(
                value = typed,
                onValueChange = { typed = it },
                modifier = Modifier.weight(1f),
                label = { Text("Search the conversation") },
                singleLine = true,
                keyboardOptions = KeyboardOptions(imeAction = ImeAction.Search),
                keyboardActions = KeyboardActions(onSearch = { search() }),
            )
            TextButton(onClick = search) { Text("Search") }
            TextButton(onClick = onClose) { Text("Back to now") }
        }
        LazyColumn(state = listState, modifier = Modifier.weight(1f).fillMaxWidth()) {
            item {
                if (next.isNotEmpty()) {
                    TextButton(enabled = !loading, onClick = {
                        loading = true
                        val asked = query
                        scope.launch {
                            val page = withContext(Dispatchers.IO) { node.chatPage(next, asked, HISTORY_PAGE) }
                            if (asked == query) { // else another search has replaced this one
                                lines = page.lines + lines
                                next = page.next
                                // What was on top stays where it was.
                                listState.scrollToItem(page.lines.size + 1)
                            }
                            loading = false
                        }
                    }) { Text("Show older lines") }
                } else {
                    Text(
                        text = when {
                            loading -> "Reading…"
                            lines.isEmpty() && query.isNotEmpty() -> "Nothing here holds “$query”."
                            else -> "This is the oldest line kept here."
                        },
                        style = MaterialTheme.typography.bodySmall,
                        color = MaterialTheme.colorScheme.outline,
                        modifier = Modifier.padding(12.dp),
                    )
                }
            }
            items(lines) { entry -> ChatLine(entry, selfAddr, node.nodeId, DATE_TIME) }
        }
    }
}

@Composable
private fun ChatLine(entry: ChatEntry, selfAddr: String, selfId: String, time: SimpleDateFormat = TIME) {
    val stamp = time.format(Date(entry.ts * 1000))
    // By id, not address: this node's address is recomputed from the current
    // interface, so a line written while Wi-Fi was down — when the node
    // advertises loopback — would come back attributed to a stranger with this
    // node's own nickname.
    val own = entry.node == selfId || (entry.node.isEmpty() && entry.sender == selfAddr)
    val name = when {
        own -> "you"
        entry.nick.isNotEmpty() -> entry.nick
        entry.sender.isNotEmpty() -> entry.sender
        else -> "?"
    }

    Row(modifier = Modifier.padding(horizontal = 12.dp, vertical = 2.dp)) {
        Text(
            text = stamp,
            style = MaterialTheme.typography.labelSmall,
            fontFamily = FontFamily.Monospace,
            color = MaterialTheme.colorScheme.outline,
            modifier = Modifier.padding(end = 6.dp),
        )
        when (entry.kind) {
            ChatKind.SYSTEM -> Text(
                text = "» ${entry.text}",
                style = MaterialTheme.typography.bodySmall,
                color = MaterialTheme.colorScheme.outline,
            )
            ChatKind.ACTION -> Text(
                text = "* $name ${entry.text}",
                style = MaterialTheme.typography.bodyMedium,
                color = colorFor(entry.sender),
            )
            ChatKind.DIRECT -> Column {
                Text(
                    text = if (own) "dm → ${entry.to}" else "dm ← $name",
                    style = MaterialTheme.typography.labelSmall,
                    fontWeight = FontWeight.Bold,
                    color = MaterialTheme.colorScheme.secondary,
                )
                Text(entry.text, style = MaterialTheme.typography.bodyMedium)
            }
            else -> Column {
                Text(
                    text = name,
                    style = MaterialTheme.typography.labelSmall,
                    fontWeight = FontWeight.Bold,
                    color = if (own) MaterialTheme.colorScheme.primary else colorFor(entry.sender),
                )
                Text(entry.text, style = MaterialTheme.typography.bodyMedium)
            }
        }
    }
}
