package com.nexusriot.rezoagwe.core

import com.nexusriot.rezoagwe.proto.CAP_PRIVATE
import com.nexusriot.rezoagwe.proto.CAP_RULES
import com.nexusriot.rezoagwe.proto.Hello
import com.nexusriot.rezoagwe.proto.Identity
import com.nexusriot.rezoagwe.proto.Join
import com.nexusriot.rezoagwe.proto.Joined
import com.nexusriot.rezoagwe.proto.MemberRecord
import com.nexusriot.rezoagwe.proto.Members
import com.nexusriot.rezoagwe.proto.PrivateRule
import com.nexusriot.rezoagwe.proto.Role
import com.nexusriot.rezoagwe.proto.WireJson
import com.nexusriot.rezoagwe.proto.WriteRule
import com.nexusriot.rezoagwe.proto.WriteRule.Companion.ANY_WRITER
import com.nexusriot.rezoagwe.proto.compareWireStrings
import java.io.File
import java.io.FileOutputStream
import java.io.IOException
import java.security.MessageDigest
import kotlinx.serialization.SerialName
import kotlinx.serialization.Serializable
import kotlinx.serialization.decodeFromString
import kotlinx.serialization.encodeToString

/** Somebody who asked to join, and whom nobody decided about. */
data class Waiting(
    val member: String, val nick: String = "", val node: String = "", val addr: String = "", val seen: Long = 0,
    val rendezvous: Boolean = false,
)

/** A member as the screens show them. */
data class MemberView(
    val member: String, val role: String, val nick: String = "", val node: String = "", val since: Long = 0,
    val addr: String = "",
)

/** A write rule as the screens show it: [who] names those it lets write. */
data class RuleView(val prefix: String, val writers: List<String>, val who: String) {
    fun keys(): String = describePrefix(prefix)

    companion object {
        fun describePrefix(prefix: String) = if (prefix.isEmpty()) "every key" else "keys that start with \"$prefix\""
    }
}

data class MemberOverview(
    val managed: Boolean = false,
    val self: String = "",
    val role: String = "",
    val admin: Boolean = false,
    val members: List<MemberView> = emptyList(),
    val waiting: List<Waiting> = emptyList(),
    val invited: String = "",
    val loadError: String = "",
    val saveError: String = "",
    /** How many stored keys no member signed. */
    val unproven: Int = 0,
    val rules: List<RuleView> = emptyList(),
    val privates: List<PrivateView> = emptyList(),
    val invites: List<Invite> = emptyList(),
    val key: KeyStatus = KeyStatus(),
) {
    /** What the peers screen says about membership. */
    fun describe(): String = when {
        !managed && invited.isNotEmpty() ->
            "Other nodes only talk to members that an administrator approved. If $invited is one you trust, enter it " +
                "under Administrators in Settings."
        !managed ->
            "No administrator is set, so everybody with the pre-shared key belongs. To approve nodes one by one, enter " +
                "an administrator’s member id in the settings of every node, or \"self\" on that node."
        role == Role.ADMIN ->
            "This node is an administrator. Compare a member id with what that node shows before you approve it."
        role == Role.WRITER -> "This node is a member."
        role == Role.READER -> "This node is a read-only member: it can read and chat."
        role == Role.REMOVED -> "An administrator removed this node."
        role == Role.RENDEZVOUS -> "An administrator approved this node as a rendezvous, so nothing is sent to it."
        else -> "This node is waiting to be approved. Give an administrator its member id."
    }
}

/**
 * Who belongs to a cluster, the twin of Go's pkg/members: this node's own key,
 * what the administrators decided about the others, and which node ids and
 * addresses go with which member.
 *
 * Without administrators it checks nobody, and everybody who has the pre-shared
 * key belongs.
 */
class MemberList(
    private val file: File? = null,
    private val vault: Vault = Vault(),
    cluster: String = "",
    admins: List<String> = emptyList(),
    /** This node's id, which nobody else may use. */
    private val node: String = "",
    private val nick: String = "",
    now: () -> Long = System::currentTimeMillis,
    /** The pre-shared key this node is started with. */
    psk: String = "",
) : PrivateValues(cluster, psk, now) {
    @Serializable
    private data class Stored(
        val key: String, val members: List<MemberRecord> = emptyList(), val rules: List<WriteRule> = emptyList(),
        val ring: KeyRing? = null, val joined: SetUp? = null, val invites: List<Invite> = emptyList(),
        @SerialName("private") val privates: List<PrivateRule> = emptyList(), val publics: Map<String, String> = emptyMap(),
    )
    private class KeptRule(val rule: WriteRule, val admin: String)
    private class Kept(val record: MemberRecord, val admin: String)
    private class Heard(val member: String, val at: Long)
    private class Offered(val hash: String, val at: Long)

    /** Why an earlier file could not be used. This node then has a new key, and has to be approved again. */
    var loadError: String = ""
        private set

    /** An administrator other nodes go by while this one names none. */
    private var invited = ""
    private val records = HashMap<String, Kept>()
    private val rules = HashMap<String, KeptRule>()
    private var inForce: Map<String, WriteRule> = emptyMap()

    /** How long the prefixes in force are, longest first. */
    private var ruleLens: List<Int> = emptyList()
    private var rulesHashed = ""
    private val nodes = HashMap<String, String>()
    private val addrs = HashMap<String, Heard>()
    private val waiting = HashMap<String, Waiting>()
    private val offered = HashMap<String, Offered>()
    private var listed: Map<String, MemberRecord> = emptyMap()
    private var hashed = ""
    override lateinit var self: Identity
        private set

    init {
        var save = load()
        save = settle() || save
        this.admins = admins.ifEmpty { joined?.admins.orEmpty() }.map {
            if (it == SELF) self.member
            else requireNotNull(Identity.parseMember(it)) { "administrator \"$it\": a member id is 32 hexadecimal digits" }
        }.toSet()
        index()
        indexRules()
        indexPrivate()
        // Their own record is how administrators' node ids become known as theirs.
        if (isAdmin && record(self.member)?.node != node) {
            put(self.member, Role.ADMIN, nick, node)
            save = true
        }
        if (save) flush(true) // a full disk is no reason not to run
    }

    /** Whether the file has to be written: there was none, or it is stored another way now. */
    private fun load(): Boolean {
        val data = file?.takeIf { it.exists() }?.readBytes()
        if (data != null) {
            try {
                val opened = vault.open(Vault.MEMBERS, data)
                val stored = WireJson.decodeFromString<Stored>(String(opened.plain, Charsets.UTF_8))
                self = Identity.of(stored.key)
                for (r in stored.members) {
                    val admin = Identity.recordAdmin(cluster, r)
                    if (admin.isNotEmpty()) records[r.member] = Kept(r, admin)
                }
                for (r in stored.rules) {
                    val admin = if (r.fault().isEmpty()) Identity.ruleAdmin(cluster, r) else ""
                    if (admin.isNotEmpty()) rules[r.prefix] = KeptRule(r, admin)
                }
                loadPrivate(stored.privates, stored.publics)
                loadJoining(stored.ring, stored.joined, stored.invites)
                return !opened.current
            } catch (e: LockedException) {
                throw LockedException("${file.path}: ${e.message}")
            } catch (e: Exception) {
                loadError = e.message ?: e.javaClass.simpleName
                if (!file.renameTo(File("${file.path}.corrupt-${System.currentTimeMillis()}"))) {
                    throw IOException("${file.path} is damaged and could not be renamed")
                }
            }
        }
        self = Identity.new()
        return true
    }

    /** Replaces the file, synced: losing the key means having to be approved again. */
    override fun save() {
        if (file == null) return
        try {
            write(file)
            saveError = ""
        } catch (e: Exception) {
            saveError = e.message ?: e.javaClass.simpleName
            throw e
        }
    }

    /** Tries a save that failed again; true if that settled it. */
    fun flush(): Boolean = flush(synchronized(this) { saveError.isNotEmpty() })

    @Synchronized override fun flush(owed: Boolean): Boolean =
        owed && runCatching { save() }.isSuccess

    private fun write(file: File) {
        val stored = Stored(self.secret, sorted(all = true), sortedRules(all = true), ring.takeIf { it.isSet }, joined, storedInvites(),
            sortedPrivate(all = true), knownPublics(),
        )
        val data = vault.seal(Vault.MEMBERS, WireJson.encodeToString(stored).toByteArray())
        file.absoluteFile.parentFile?.mkdirs()
        val tmp = File("${file.path}.tmp")
        FileOutputStream(tmp).use { it.write(data); it.fd.sync() }
        if (!tmp.renameTo(file)) throw IOException("${file.path} could not be replaced")
    }

    /** The records that count, or all that are kept, as they are passed on. */
    private fun sorted(all: Boolean = false): List<MemberRecord> =
        records.values.filter { all || it.admin in admins }.map { it.record }.sortedBy { it.member }

    @Synchronized fun list(): List<MemberRecord> = sorted()

    /**
     * The decision that holds about a member. One by somebody who is no
     * administrator any more is kept, in case they are again, but does not hold.
     */
    override fun record(member: String): MemberRecord? = records[member]?.takeIf { it.admin in admins }?.record

    /** Works out what is asked for on every packet, after every change of the records. */
    private fun index() {
        val md = MessageDigest.getInstance("SHA-256")
        val byNode = HashMap<String, MemberRecord>()
        for (r in sorted()) {
            md.update("${r.sig}\n".toByteArray())
            // A node that lost its key keeps its node id and is approved a second time.
            val other = byNode[r.node]
            if (r.node.isNotEmpty() && (other == null || r.at > other.at)) byNode[r.node] = r
        }
        listed = byNode
        hashed = md.digest().hex(0, 16)
    }

    /** Whether there are administrators, and so whether anybody is checked. */
    override val managed: Boolean get() = admins.isNotEmpty()

    /** A member's role, or "" while nobody decided. */
    @Synchronized override fun role(member: String): String {
        if (member in admins) return Role.ADMIN
        val role = record(member)?.role.orEmpty()
        return if (role == Role.ADMIN) "" else role // a role only the settings give
    }

    val selfRole: String get() = role(self.member)

    /** Whether a member is talked to. */
    override fun belongs(member: String): Boolean = role(member).let { it.isNotEmpty() && it != Role.REMOVED && it != Role.RENDEZVOUS }

    /** Whether what a member sends into the store is taken. */
    fun mayWrite(member: String): Boolean = role(member).let { it == Role.ADMIN || it == Role.WRITER }

    /** Whether this node may write. */
    val writable: Boolean get() = !managed || mayWrite(self.member)

    /** The member a node id belongs to, if that is known. */
    override fun owner(id: String): String? = listed[id]?.member ?: if (id == node) self.member else nodes[id]

    /**
     * Whether a member can have signed a value with this node id in its version,
     * or "" for one that names no author. Values outlive memberships, so those of
     * somebody who was removed since still count.
     */
    @Synchronized fun wrote(id: String, member: String): Boolean {
        if (member.isEmpty() || (role(member).isEmpty() && member != self.member)) return false
        // Approved a second time, with another key, the id is on both records.
        if (id.isEmpty() || record(member)?.node == id) return true
        val owner = owner(id)
        return owner == null || owner == member
    }

    /** The name a member was approved or asked to join under, or "". */
    @Synchronized fun nickOf(member: String): String = record(member)?.nick ?: waiting[member]?.nick.orEmpty()

    /** Whether a member may use a node id, which is then theirs. */
    @Synchronized fun claim(id: String, member: String): Boolean {
        if (id.isEmpty()) return true
        val owner = owner(id)
        if (owner != null) return owner == member
        if (nodes.size >= MAX_ADDRS) nodes.clear()
        nodes[id] = member
        return true
    }

    /** Records that a member was heard at an address; false when another one was only just heard there. */
    @Synchronized fun at(addr: String, member: String): Boolean {
        val held = memberAt(addr)
        if (held.isNotEmpty() && held != member) return false
        val now = now()
        if (addrs.size >= MAX_ADDRS && addr !in addrs) {
            addrs.values.removeAll { now - it.at >= ADDR_MEMORY_MS }
            if (addrs.size >= MAX_ADDRS) addrs.clear()
        }
        addrs[addr] = Heard(member, now)
        return true
    }

    /** The member lately heard at an address, or "". */
    @Synchronized fun memberAt(addr: String): String =
        addrs[addr]?.takeIf { now() - it.at < ADDR_MEMORY_MS }?.member.orEmpty()

    /** Whether what the cluster holds may be sent to an address. */
    fun trusted(addr: String): Boolean = !managed || belongs(memberAt(addr))

    /** Lists somebody nobody decided about; true if they are new. */
    @Synchronized fun wait(w: Waiting): Boolean {
        val known = w.member in waiting
        if (!known && waiting.size >= MAX_WAITING) waiting.remove(waiting.values.minByOrNull { it.seen }!!.member)
        waiting[w.member] = w.copy(seen = now() / 1000)
        return !known
    }

    /** Names the list as it stands, so that two nodes can tell whether theirs is the same. */
    @get:Synchronized val hash: String get() = if (managed) hashed else ""

    /**
     * The list and the rules for a peer that has others, going by the hashes in
     * its hello; null if it has the same or was sent these a moment ago.
     */
    @Synchronized fun offer(addr: String, h: Hello): Members? {
        // One that does not know a kind of rule would never have the same.
        if (!managed || (h.members == hashed && (h.rules == rulesHashed || CAP_RULES !in h.caps) &&
                (h.privates == privateHash || CAP_PRIVATE !in h.caps))) return null
        val ours = hashed + rulesHashed + privateHash
        val before = offered[addr]
        if (before != null && before.hash == ours && now() - before.at < OFFER_EVERY_MS) return null
        if (offered.size >= MAX_ADDRS) offered.clear()
        offered[addr] = Offered(ours, now())
        val member = memberAt(addr)
        return if (member.isNotEmpty() && role(member) == Role.REMOVED) Members(records = only(member)) else passedOn()
    }

    /** What somebody who was removed is told: that, and nothing about others. */
    @Synchronized fun only(member: String): List<MemberRecord> = sorted().filter { it.member == member }

    /** The list and the rules as they are passed on. */
    @Synchronized fun passedOn() = Members(records = sorted(), rules = sortedRules(), privates = sortedPrivate())

    // ---- write rules: Go's pkg/members/rules.go --------------------------

    private fun sortedRules(all: Boolean = false): List<WriteRule> =
        rules.values.filter { all || it.admin in admins }.map { it.rule }.sortedWith { a, b -> compareWireStrings(a.prefix, b.prefix) }

    private fun indexRules() {
        val all = sortedRules()
        inForce = all.filterNot { it.off }.associateBy { it.prefix }
        ruleLens = inForce.keys.map { it.length }.distinct().sortedDescending()
        rulesHashed = if (all.isEmpty()) "" else {
            MessageDigest.getInstance("SHA-256").digest(all.map { it.sig }.sorted().joinToString("\n").toByteArray()).hex(0, 16)
        }
    }

    /** Names the rules as they stand; "" when there never was one. */
    @get:Synchronized val ruleHash: String get() = rulesHashed

    /** Whether any rule holds. */
    @get:Synchronized val ruled: Boolean get() = inForce.isNotEmpty()

    /** The rule that holds for a key, the one with the longest prefix, or null. */
    @Synchronized fun ruleFor(key: String): WriteRule? =
        ruleLens.firstNotNullOfOrNull { n -> if (n <= key.length) inForce[key.substring(0, n)] else null }

    /** Whether the rules let a member write a key. Whether they may write at all is a question of their role. */
    fun mayChange(key: String, member: String): Boolean {
        val r = ruleFor(key) ?: return true
        return ANY_WRITER in r.writers || (member.isNotEmpty() && (member in admins || member in r.writers))
    }

    /** Those a rule lets write, in words. */
    fun writersOf(r: WriteRule): String {
        return if (ANY_WRITER in r.writers) "every writer" else namedAll(r.writers)
    }

    override fun named(member: String): String =
        nickOf(member).let { if (it.isEmpty()) member.take(8) else "\"$it\" (${member.take(8)})" }

    /** Takes in the rules a peer passed on; true if anything changed. Throws if that could not be saved. */
    @Synchronized fun mergeRules(list: List<WriteRule>): Boolean {
        if (!managed) return false
        var changed = false
        for (r in list) {
            val old = rules[r.prefix]
            if (if (old != null) old.admin in admins && !r.newerThan(old.rule) else rules.size >= WriteRule.MAX_RULES) continue
            val admin = if (r.fault().isEmpty()) Identity.ruleAdmin(cluster, r) else ""
            if (admin !in admins) continue
            rules[r.prefix] = KeptRule(r, admin)
            changed = true
        }
        if (changed) {
            indexRules()
            save()
        }
        return changed
    }

    /**
     * Decides who may change the keys that start with a prefix, as this node's
     * administrator. Writers are member ids or the starts of known ones, or
     * [ANY_WRITER] alone; with none only administrators may. [off] takes the rule
     * away.
     */
    @Synchronized fun setRule(prefix: String, writers: List<String>, off: Boolean = false): WriteRule {
        check(isAdmin) { NOT_ADMIN }
        val ids = writers.map { if (it == ANY_WRITER) it else find(it) }.distinct().sorted()
        val before = rules[prefix]
        val bare = WriteRule(prefix, ids, off, seq = (before?.rule?.seq ?: 0) + 1, at = now() / 1000)
        bare.fault().let { require(it.isEmpty()) { it } }
        require(!off || (before != null && !before.rule.off && before.admin in admins)) { "there is no rule for \"$prefix\"" }
        require(before != null || rules.size < WriteRule.MAX_RULES) { "a cluster can have rules for ${WriteRule.MAX_RULES} prefixes" }
        val unsaved = saveError
        val r = self.signRule(cluster, bare)
        rules[prefix] = KeptRule(r, self.member)
        indexRules()
        try {
            save()
        } catch (e: Exception) {
            // Nobody was told yet, so nothing was decided.
            if (before != null) rules[prefix] = before else rules.remove(prefix)
            indexRules()
            saveError = unsaved
            throw e
        }
        return r
    }

    /** Takes in what a peer passed on; true if anything changed. Throws if that could not be saved. */
    @Synchronized fun merge(list: List<MemberRecord>): Boolean {
        var changed = false
        for (r in list) {
            val old = record(r.member)
            if (old != null && !r.newerThan(old)) continue
            if (Identity.parseMember(r.member) != r.member || r.role !in Role.ALL) continue
            if (!managed) {
                // Worth knowing, but not worth believing: anybody can sign a list.
                if (invited.isEmpty()) invited = Identity.recordAdmin(cluster, r)
                continue
            }
            val admin = Identity.recordAdmin(cluster, r)
            if (admin !in admins) continue
            records[r.member] = Kept(r, admin)
            waiting.remove(r.member)
            changed = true
        }
        if (changed) {
            index()
            save()
        }
        return changed
    }

    /** Gives a member a role, as this node's administrator. [member] may be the start of a known id. */
    @Synchronized fun decide(member: String, role: String): MemberRecord {
        check(isAdmin) { NOT_ADMIN }
        require(role in Role.ALL && role != Role.ADMIN) { "a role is writer, reader, rendezvous or removed" }
        val id = find(member)
        require(id !in admins) { "an administrator's role is set in the settings of the nodes" }
        val before = records[id]
        val asked = waiting[id]
        val unsaved = saveError
        val known = record(id)
        val given = if (asked?.rendezvous == true && role in setOf(Role.WRITER, Role.READER)) Role.RENDEZVOUS else role // that is what was approved
        val r = put(id, given, asked?.nick ?: known?.nick.orEmpty(), asked?.node ?: known?.node.orEmpty())
        try {
            save()
        } catch (e: Exception) {
            // Nobody was told yet, so nothing was decided.
            if (before != null) records[id] = before else records.remove(id)
            index()
            saveError = unsaved // the file has what there was
            throw e
        }
        waiting.remove(id)
        return r
    }

    override fun admitting(member: String, role: String, join: Join, keep: () -> Unit): MemberRecord {
        val before = records[member]
        val r = put(member, role, join.nick, join.node)
        try {
            keep()
        } catch (e: Exception) {
            if (before != null) records[member] = before else records.remove(member)
            index()
            throw e
        }
        waiting.remove(member)
        return r
    }

    @Synchronized override fun answer(role: String): Joined =
        Joined(role = role, admins = admins.sorted(), records = sorted(), rules = sortedRules(), privates = sortedPrivate()).withKeys()

    override fun takeOver(j: Joined) {
        for (r in j.records) {
            val by = Identity.recordAdmin(cluster, r)
            if (by in admins && r.role in Role.ALL) records[r.member] = Kept(r, by)
        }
        for (r in j.rules) {
            val by = if (r.fault().isEmpty()) Identity.ruleAdmin(cluster, r) else ""
            if (by in admins) rules[r.prefix] = KeptRule(r, by)
        }
        index()
        indexRules()
        takePrivate(j.privates.filter { Identity.privateAdmin(cluster, it) in admins })
    }

    override fun put(member: String, role: String, nick: String, node: String): MemberRecord {
        val seq = (records[member]?.record?.seq ?: 0) + 1
        val r = self.signMember(
            cluster, MemberRecord(member = member, role = role, nick = nick, node = node, seq = seq, at = now() / 1000),
        )
        records[member] = Kept(r, self.member)
        index()
        return r
    }

    override fun find(s: String): String {
        Identity.parseMember(s)?.let { return it }
        val prefix = s.replace("-", "").lowercase()
        require(prefix.length >= MIN_PREFIX) { "give at least the first $MIN_PREFIX digits of a member id" }
        val found = (records.keys + waiting.keys).filter { it.startsWith(prefix) }
        require(found.size <= 1) { "more than one member id starts with $prefix" }
        require(found.isNotEmpty()) { "no such member: $prefix" }
        return found[0]
    }

    /** Everything a person needs to see. */
    @Synchronized fun overview(): MemberOverview {
        val at = HashMap<String, String>()
        for (addr in addrs.keys) at[memberAt(addr)] = addr
        val cutoff = now() / 1000 - WAITING_MEMORY_SEC
        waiting.values.removeAll { it.seen < cutoff }
        val decided = sorted().filter { role(it.member).isNotEmpty() }
            .map { MemberView(it.member, role(it.member), it.nick, it.node, it.at) }
        val unheard = admins.filter { record(it) == null }.map { MemberView(it, Role.ADMIN) }
        return MemberOverview(
            managed = managed,
            self = self.member,
            role = selfRole,
            admin = isAdmin,
            members = (decided + unheard).map { it.copy(addr = at[it.member].orEmpty()) }.sortedBy { it.member },
            waiting = waiting.values.sortedBy { it.member },
            rules = sortedRules().filterNot { it.off }.map { RuleView(it.prefix, it.writers, writersOf(it)) },
            privates = listPrivate(),
            invites = listInvites(),
            invited = invited,
            loadError = loadError,
            saveError = saveError,
        )
    }

    companion object {
        /** Stands for this node's own id among the administrators. */
        const val SELF = "self"
        internal const val ADDR_MEMORY_MS = 30_000L
        internal const val MAX_WAITING = 128
        private const val WAITING_MEMORY_SEC = 600L
        private const val MAX_ADDRS = 4096
        private const val OFFER_EVERY_MS = 30_000L
        private const val MIN_PREFIX = 6

        /**
         * Reads whom a rule lets write as a person says it: member ids, or one
         * word: anyone that may write at all, admins alone, or off for no rule.
         * Gives the writers and whether it is off; null if nobody is named.
         */
        fun parseWriters(words: List<String>): Pair<List<String>, Boolean>? = when (words.singleOrNull()?.lowercase()) {
            "anyone", ANY_WRITER -> listOf(ANY_WRITER) to false
            "admins" -> emptyList<String>() to false
            "off" -> emptyList<String>() to true
            else -> if (words.isEmpty()) null else words to false
        }

        fun fileFor(stateFile: File) = File("${stateFile.path}.members")

        /** The administrators as typed, or null if one of them is not a member id. */
        fun parseAdmins(text: String): List<String>? {
            val ids = text.split(',').map { it.trim() }.filter { it.isNotEmpty() }
                .map { if (it.lowercase() == SELF) SELF else Identity.parseMember(it) }
            return if (null in ids) null else ids.filterNotNull()
        }
    }
}
