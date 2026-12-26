package com.nexusriot.rezoagwe.core

import com.nexusriot.rezoagwe.proto.BoxKey
import com.nexusriot.rezoagwe.proto.Identity
import com.nexusriot.rezoagwe.proto.PrivateReader
import com.nexusriot.rezoagwe.proto.PrivateRule
import com.nexusriot.rezoagwe.proto.PrivateSender
import com.nexusriot.rezoagwe.proto.compareWireStrings
import com.nexusriot.rezoagwe.proto.privateKeyOf
import java.security.MessageDigest
import java.util.Base64

/** A private prefix as the screens show it: [who] names those that can read its values. */
data class PrivateView(
    val prefix: String, val readers: List<String>, val who: String,
    /** Whether this node is one of them. */
    val readable: Boolean,
    /** Administrators that have not got the key. */
    val without: List<String> = emptyList(),
) {
    fun keys(): String = RuleView.describePrefix(prefix)
}

/**
 * Who can read the values under which prefixes: the part of the member list that Go
 * has in pkg/members/private.go. The rules are kept, passed on and believed like
 * write rules. A member that is no reader does not have the key, so unlike those
 * they need no honesty from other nodes.
 */
abstract class PrivateValues internal constructor(cluster: String, psk: String, now: () -> Long) :
    Invitations(cluster, psk, now), Privacy {
    private class Kept(val rule: PrivateRule, val admin: String)
    private class Holds(val rule: PrivateRule, val id: String)
    private class Sender(val sender: PrivateSender, val until: Long)

    private val privates = HashMap<String, Kept>()
    private var holds: Map<String, Holds> = emptyMap()

    /** How long the prefixes in force are, longest first. */
    private var lens: List<Int> = emptyList()
    private var hashed = ""
    private var reader = PrivateReader()

    /** Keys that were read before, by their private half: working out the public half takes a while. */
    private var loaded: Map<String, BoxKey> = emptyMap()
    private val senders = HashMap<String, Sender>()

    /** Public keys of members that were heard, in base64: it takes one to encrypt for them. */
    private val publics = HashMap<String, String>()
    private val box by lazy { BoxKey(self) }

    abstract val managed: Boolean
    abstract fun belongs(member: String): Boolean

    /** The id of a member as it was typed, which may be the start of a known one. */
    protected abstract fun find(s: String): String

    /** A member in words. */
    protected abstract fun named(member: String): String

    protected fun loadPrivate(rules: List<PrivateRule>, publics: Map<String, String>) {
        rules.forEach(::believe)
        this.publics.putAll(publics)
    }

    private fun believe(r: PrivateRule) {
        val admin = if (r.fault().isEmpty()) Identity.privateAdmin(cluster, r) else ""
        if (admin.isNotEmpty()) privates[r.prefix] = Kept(r, admin)
    }

    /** Takes the rules an invitation came with. */
    protected fun takePrivate(rules: List<PrivateRule>) {
        rules.forEach(::believe)
        indexPrivate()
    }

    protected fun knownPublics(): Map<String, String> = publics.filterKeys(::belongs)

    /** The rules that count, or all that are kept, those that are off included. */
    @Synchronized internal fun sortedPrivate(all: Boolean = false): List<PrivateRule> =
        privates.values.filter { all || it.admin in admins }.map { it.rule }.sortedWith { a, b -> compareWireStrings(a.prefix, b.prefix) }

    /** Works out what is asked for on every read and write. */
    protected fun indexPrivate() {
        val all = sortedPrivate()
        val used = HashMap<String, BoxKey>()
        reader = PrivateReader(all.flatMap { keysOf(it, used) })
        loaded = used
        holds = all.filterNot { it.off }.associate { it.prefix to Holds(it, it.keyId()) }
        lens = holds.keys.map { it.length }.distinct().sortedDescending()
        hashed = if (all.isEmpty()) "" else MessageDigest.getInstance("SHA-256")
            .digest(all.map { it.sig }.sorted().joinToString("\n").toByteArray()).copyOf(16).joinToString("") { "%02x".format(it) }
    }

    /** The keys of a rule, newest first, or none if this node is no reader. */
    private fun keysOf(r: PrivateRule, used: MutableMap<String, BoxKey> = HashMap()): List<BoxKey> = r.keys(cluster, box) { scalar ->
        val name = Base64.getEncoder().encodeToString(scalar)
        (loaded[name] ?: BoxKey.of(scalar))?.also { used[name] = it }
    }

    /** Names the rules as they stand; "" when there never was one. */
    @get:Synchronized val privateHash: String get() = hashed

    /** Whether anything is private. */
    @get:Synchronized val secretive: Boolean get() = holds.isNotEmpty()

    /** Callers hold the lock. */
    private fun holding(key: String): Holds? =
        lens.firstNotNullOfOrNull { n -> if (n <= key.length) holds[key.substring(0, n)] else null }

    /** The rule that makes the values of a key private, the one with the longest prefix, or null. */
    @Synchronized fun privateFor(key: String): PrivateRule? = holding(key)?.rule

    override fun isPrivate(key: String): Boolean = privateFor(key) != null

    /**
     * What is encrypted already, in a backup for instance, stays that way unless this
     * node can do it the way the rules want it now.
     */
    @Synchronized override fun sealValue(key: String, value: String): String {
        val r = holding(key)
        val id = privateKeyOf(value)
        if (id.isNotEmpty() && id == r?.id) return value
        val plain = if (id.isEmpty()) value else reader.open(cluster, key, value) ?: return value
        if (r == null) return plain
        var s = senders[r.rule.public]
        if (s == null || now() >= s.until) {
            if (senders.size >= PrivateRule.MAX_RULES) senders.clear()
            s = Sender(PrivateSender(r.rule.public), now() + SENDER_LIFE_MS)
            senders[r.rule.public] = s
        }
        return s.sender.seal(cluster, key, plain)
    }

    @Synchronized override fun openValue(key: String, stored: String): String? = reader.open(cluster, key, stored)

    @Synchronized override fun sealedRight(key: String, stored: String): Boolean = privateKeyOf(stored) == holding(key)?.id.orEmpty()

    /** Keeps the public key of a member. */
    @Synchronized fun learn(member: String, public: ByteArray?) {
        if (member.isEmpty() || public == null) return
        val text = Base64.getEncoder().encodeToString(public)
        if (publics[member] == text) return
        if (publics.size >= MAX_PUBLICS) publics.clear()
        publics[member] = text
        if (isAdmin && belongs(member)) flush(true) // it may be away when it is needed
    }

    private fun publicOf(member: String): String? = if (member == self.member) box.publicText else publics[member]

    /**
     * Takes in what a peer passed on; true if anything changed. Throws if that could
     * not be saved.
     *
     * Two administrators can change one prefix at the same time, and then the rule of
     * one of them loses. Values were encrypted with its key for a moment. So that node
     * puts the key into the rule that won.
     */
    @Synchronized fun mergePrivate(rules: List<PrivateRule>): Boolean {
        if (!managed) return false
        val lost = ArrayList<PrivateRule>()
        var changed = false
        for (r in rules) {
            val old = privates[r.prefix]
            val counts = old != null && old.admin in admins
            if (if (old != null) counts && !r.newerThan(old.rule) else privates.size >= PrivateRule.MAX_RULES) continue
            val admin = if (r.fault().isEmpty()) Identity.privateAdmin(cluster, r) else ""
            if (admin !in admins) continue
            privates[r.prefix] = Kept(r, admin)
            changed = true
            if (counts && old.admin == self.member) lost += old.rule
        }
        if (!changed) return false
        lost.forEach(::keepLost)
        indexPrivate()
        save()
        return true
    }

    private fun keepLost(old: PrivateRule) {
        val now = privates.getValue(old.prefix).rule
        val have = keysOf(now)
        val mine = keysOf(old).firstOrNull()
        if (have.isEmpty() || mine == null || have.any { it.id == mine.id }) return
        // Without all of them, the next change of the rule will have to do.
        val to = now.boxes.associate { it.member to (publicOf(it.member) ?: return) }
        val filled = runCatching {
            now.copy(seq = now.seq + 1, at = nowSec()).filled(cluster, listOf(have[0], mine) + have.drop(1), to)
        }.getOrNull() ?: return // the rule that won holds as it is
        privates[old.prefix] = Kept(self.signPrivate(cluster, filled), self.member)
    }

    /**
     * Decides who can read the values under a prefix, as this node's administrator.
     * Readers are member ids or the starts of known ones; administrators read too.
     * [off] ends it. Somebody who is no reader any more keeps the key they have, so
     * there is a new one for what is written from then on.
     */
    @Synchronized fun setReaders(prefix: String, readers: List<String>, off: Boolean = false): PrivateRule {
        check(isAdmin) { NOT_ADMIN }
        val ids = readers.map(::find).distinct().filter { it !in admins }.sorted()
        for (id in ids) require(belongs(id)) { "$id is no member that could read" }
        return keepReaders(prefix, ids, off)
    }

    private fun keepReaders(prefix: String, readers: List<String>, off: Boolean): PrivateRule {
        val before = privates[prefix]
        val held = before?.rule?.takeIf { before.admin in admins }
        require(!off || held != null) { "there is no rule for \"$prefix\"" }
        if (off && held!!.off) return held // the caller decrypts what came in since
        require(before != null || privates.size < PrivateRule.MAX_RULES) { "a cluster can have ${PrivateRule.MAX_RULES} private prefixes" }
        val to = HashMap<String, String>()
        for (m in readers) {
            to[m] = requireNotNull(publicOf(m)) {
                "${named(m)} was not heard by this node yet, so it has no key to encrypt for; try again when it is connected"
            }
        }
        fun add(m: String) = publicOf(m)?.let { to[m] = it }
        admins.forEach(::add)
        var keys = held?.let { keysOf(it) }.orEmpty()
        check(held == null || keys.isNotEmpty()) {
            "this node is not one of the readers for \"$prefix\": another administrator, who is, has to change it"
        }
        if (off) held!!.boxes.forEach { add(it.member) } // whoever could read what is left still can
        if (held == null || held.boxes.any { it.member !in to }) keys = listOf(BoxKey()) + keys
        val filled = PrivateRule(prefix, readers, off, seq = (before?.rule?.seq ?: 0) + 1, at = nowSec()).filled(cluster, keys, to)
        filled.fault().let { require(it.isEmpty()) { it } }
        val r = self.signPrivate(cluster, filled)
        val unsaved = saveError
        privates[prefix] = Kept(r, self.member)
        indexPrivate()
        try {
            save()
        } catch (e: Exception) {
            // Nobody was told yet, so nothing was decided.
            if (before != null) privates[prefix] = before else privates.remove(prefix)
            indexPrivate()
            saveError = unsaved
            throw e
        }
        return r
    }

    /** What taking somebody out of every rule did: the prefixes whose rule changed, and the first thing that went wrong, or "". */
    data class Dropped(val prefixes: List<String>, val error: String)

    @Synchronized fun readersWithout(member: String): Dropped {
        val changed = ArrayList<String>()
        var error = ""
        for (r in sortedPrivate()) {
            if (r.off || member !in r.readers) continue
            try {
                keepReaders(r.prefix, r.readers - member, off = false)
                changed += r.prefix
            } catch (e: Exception) {
                if (error.isEmpty()) error = e.message ?: e.javaClass.simpleName
            }
        }
        return Dropped(changed, error)
    }

    /** Those a rule lets read, in words. */
    fun readersOf(r: PrivateRule): String = namedAll(r.readers)

    /** Members in words, the first few of them, and administrators. */
    protected fun namedAll(members: List<String>): String {
        val who = members.take(MAX_NAMED).map(::named) + listOfNotNull("${members.size - MAX_NAMED} more".takeIf { members.size > MAX_NAMED })
        return if (who.isEmpty()) "administrators" else "${who.joinToString(", ")} and administrators"
    }

    /** The prefixes whose values are private. */
    @Synchronized fun listPrivate(): List<PrivateView> = sortedPrivate().filterNot { it.off }.map { r ->
        val has = r.boxes.map { it.member }.toSet()
        PrivateView(r.prefix, r.readers, readersOf(r), self.member in has, admins.filter { it !in has }.sorted())
    }

    companion object {
        /** How long a node encrypts with the same temporary key pair. */
        private const val SENDER_LIFE_MS = 3_600_000L
        private const val MAX_PUBLICS = 4096

        /** How many members of a rule are named before the rest is only counted. */
        private const val MAX_NAMED = 4

        /**
         * Reads who can read a prefix as a person says it: member ids, or one word:
         * admins, or off. Gives the readers and whether it is off; null if nobody is named.
         */
        fun parseReaders(words: List<String>): Pair<List<String>, Boolean>? = when (words.singleOrNull()?.lowercase()) {
            "admins" -> emptyList<String>() to false
            "off" -> emptyList<String>() to true
            else -> if (words.isEmpty()) null else words to false
        }
    }
}
