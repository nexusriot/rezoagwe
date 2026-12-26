package com.nexusriot.rezoagwe.core

/**
 * What a person is told while they look at something else: messages to them, devices
 * that ask to join, and changes of keys they chose. This decides when and in what
 * words; the service puts it on the screen. Values never appear: a notice can be seen
 * by whoever walks past, and stays in the system's history. The twin of the desktop
 * client's notices.js.
 */
sealed interface Notice {
    data class Message(val sender: String, val nick: String, val text: String) : Notice
    data class Join(val nick: String, val member: String) : Notice
    data class Key(val key: String, val deleted: Boolean, val by: String) : Notice
}

/** What somebody wants to be told. [keys] are beginnings of keys, or * for every key. */
data class NoticeChoice(val messages: Boolean = true, val joins: Boolean = true, val keys: List<String> = emptyList()) {
    fun wants(n: Notice): Boolean = when (n) {
        is Notice.Message -> messages
        is Notice.Join -> joins
        is Notice.Key -> keys.any { it == "*" || n.key.startsWith(it) }
    }

    companion object {
        /** Reads a list of beginnings of keys, comma separated. */
        fun parseKeys(text: String): List<String> = text.split(',').map { it.trim() }.filter { it.isNotEmpty() }.distinct()
    }
}

/** One notice as it is shown, in place of the last of its [group]. */
data class ShownNotice(val group: String, val screen: String, val title: String, val body: String)

/**
 * Gathers notices so that a busy key is no alarm. [watching] says whether the person
 * is looking at the app, and [later] runs something after that many milliseconds and
 * gives a way to cancel it. It is used from one thread at a time.
 */
class Notices(
    private val show: (ShownNotice) -> Unit,
    private val choice: () -> NoticeChoice,
    private val watching: () -> Boolean,
    private val now: () -> Long,
    private val later: (Long, () -> Unit) -> () -> Unit,
) {
    private class Group(val items: ArrayDeque<Notice> = ArrayDeque(), var cancel: (() -> Unit)? = null, var shownAt: Long? = null)

    private val groups = HashMap<String, Group>()

    @Synchronized fun take(n: Notice) {
        if (!choice().wants(n) || watching()) return
        val name = when (n) {
            is Notice.Message -> "message ${n.sender}"
            is Notice.Join -> "join"
            is Notice.Key -> "key"
        }
        if (groups.size >= MAX_GROUPS && name !in groups) reset()
        val g = groups.getOrPut(name) { Group() }
        g.items += n
        if (g.items.size > MAX_ITEMS) g.items.removeFirst()
        if (g.cancel == null) {
            g.cancel = later(maxOf(GATHER_MS, (g.shownAt?.let { it + QUIET_MS - now() } ?: 0))) { flush(name, g) }
        }
    }

    @Synchronized private fun flush(name: String, g: Group) {
        if (groups[name] !== g) return // forgotten meanwhile
        g.cancel = null
        val items = g.items.filter(choice()::wants)
        g.items.clear()
        if (items.isEmpty() || watching()) return // seen meanwhile
        g.shownAt = now()
        show(describe(name, items))
    }

    /** Forgets what waits, as when another profile is opened. */
    @Synchronized fun reset() {
        groups.values.forEach { it.cancel?.invoke() }
        groups.clear()
    }

    companion object {
        /** How long to wait for more of the same before showing it. */
        const val GATHER_MS = 700L

        /** The shortest time between two notices of one group. */
        const val QUIET_MS = 15_000L
        private const val MAX_GROUPS = 256
        private const val MAX_ITEMS = 1000
        private const val MAX_TEXT = 200

        private val UNSEEN = Regex("[\\u0000-\\u001f\\u007f-\\u009f\\u200e\\u200f\\u202a-\\u202e\\u2066-\\u2069]+")

        private fun plain(s: String, most: Int = MAX_TEXT): String {
            val text = s.replace(UNSEEN, " ").trim()
            if (text.codePointCount(0, text.length) <= most) return text
            return text.substring(0, text.offsetByCodePoints(0, most - 1)) + "…"
        }

        /** Notices of one group in words. */
        fun describe(group: String, items: List<Notice>): ShownNotice = when (val last = items.last()) {
            is Notice.Message -> {
                val from = plain(last.nick, 60).ifEmpty { last.sender }
                ShownNotice(group, "chat", if (items.size > 1) "${items.size} messages from $from" else "Message from $from", plain(last.text))
            }
            is Notice.Join -> {
                val who = items.filterIsInstance<Notice.Join>().map { "${plain(it.nick, 40).ifEmpty { "unnamed" }} (${it.member.take(8)})" }.distinct()
                ShownNotice(
                    group, "peers", if (who.size > 1) "${who.size} devices ask to join" else "A device asks to join",
                    plain("${who.joinToString(", ")}. Compare the member id before you approve."),
                )
            }
            is Notice.Key -> {
                // The last thing that happened to each key.
                val keys = items.filterIsInstance<Notice.Key>().associateBy { it.key }.values.reversed()
                val names = keys.take(3).map { plain(it.key, 60).ifEmpty { "(empty key)" } + if (it.deleted) " (deleted)" else "" } +
                    listOfNotNull("${keys.size - 3} more".takeIf { keys.size > 3 })
                val by = keys.map { it.by }.distinct().singleOrNull()?.let { ", by ${plain(it, 40)}" }.orEmpty()
                val title = if (keys.size > 1) "${keys.size} keys changed" else "Key ${if (keys[0].deleted) "deleted" else "changed"}"
                ShownNotice(group, "keys", title, names.joinToString(", ") + by)
            }
        }
    }
}
