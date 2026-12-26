package com.nexusriot.rezoagwe.core

import com.nexusriot.rezoagwe.net.dialStream
import com.nexusriot.rezoagwe.net.readFrame
import com.nexusriot.rezoagwe.net.writeFrame
import com.nexusriot.rezoagwe.proto.Codec
import com.nexusriot.rezoagwe.proto.Identity
import com.nexusriot.rezoagwe.proto.Invitation
import com.nexusriot.rezoagwe.proto.Join
import com.nexusriot.rezoagwe.proto.Joined
import com.nexusriot.rezoagwe.proto.KeyRecord
import com.nexusriot.rezoagwe.proto.Kind
import com.nexusriot.rezoagwe.proto.MemberRecord
import com.nexusriot.rezoagwe.proto.Role
import com.nexusriot.rezoagwe.proto.WireJson
import java.io.IOException
import java.security.MessageDigest
import java.security.SecureRandom
import java.text.DateFormat
import java.util.Base64
import java.util.Date
import kotlinx.serialization.Serializable
import kotlinx.serialization.decodeFromString

/** An invitation as the screens show it, without what its code is made of. */
@Serializable
data class Invite(
    val id: String, val role: String, val made: Long = 0, val expires: Long = 0,
    val used: Long = 0, val member: String = "", val nick: String = "",
    /** What its frames are sealed with. */
    internal val key: String = "",
) {
    fun describe(nowMs: Long = System.currentTimeMillis()): String = when {
        used > 0 -> "used by ${nick.ifEmpty { member }}"
        isOpen(nowMs) -> "for a $role, open until ${moment(expires)}"
        else -> "expired"
    }

    fun isOpen(nowMs: Long = System.currentTimeMillis()): Boolean = used == 0L && expires * 1000 > nowMs
}

/** A new invitation. [code] is only given now: the node keeps no copy. */
data class Invited(
    val id: String, val role: String, val expires: Long, val code: String, val addrs: List<String>,
    /** The code as a QR code, line by line with # for dark; null if it is too long for one. */
    val qr: List<String>?,
)

/** The pre-shared keys to use: [older] are those that [current] replaced, newest first. */
data class KeySet(val current: String = "", val older: List<String> = emptyList(), val seq: Long = 0, val at: Long = 0)

/** A node that is here and has not got a changed key. */
data class KeyBehind(val addr: String, val nick: String = "", val old: Boolean = false, val rendezvous: Boolean = false) {
    fun why(): String = when {
        rendezvous -> "it has not said that it has this key. It only gets it if it checks members and was approved"
        old -> "its version cannot take a new key, so it is talked to with the old one. Upgrade it"
        else -> "it does not have this key yet"
    }
}

/** How far a change of the pre-shared key has come. */
data class KeyStatus(
    val id: String = "", val seq: Long = 0, val at: Long = 0,
    val behind: List<KeyBehind> = emptyList(),
    /** The names of the members that are not here. */
    val away: List<String> = emptyList(),
) {
    fun describe(): List<String> = if (seq == 0L) listOf("key $id: it was never changed here") else buildList {
        add("key $id: change $seq, made ${moment(at)}")
        behind.forEach { add("${it.nick.ifEmpty { it.addr }}: ${it.why()}") }
        if (away.isNotEmpty()) add("not here, and given the key when they return: ${away.joinToString(", ")}")
        if (behind.isEmpty() && away.isEmpty()) add("every member has it")
    }
}

internal fun moment(sec: Long): String =
    DateFormat.getDateTimeInstance(DateFormat.MEDIUM, DateFormat.SHORT).format(Date(sec * 1000))

/** The key from before any change ([bare] if there was none), the changes, newest first, and the key this node was started with then. */
@Serializable
internal data class KeyRing(
    val first: String = "", val bare: Boolean = false, val changes: List<KeyRecord> = emptyList(), val given: String = "",
) {
    val isSet: Boolean get() = first.isNotEmpty() || bare || changes.isNotEmpty()
    val keys: List<String> get() = changes.map { it.key } + listOfNotNull(first.takeIf { it.isNotEmpty() || bare })
}

/** How an invitation set this node up. [invite] is its id, and [contacts] are where nodes of the cluster were last. */
@Serializable
internal data class SetUp(
    val admins: List<String> = emptyList(), val seeds: List<String> = emptyList(), val invite: String = "",
    val contacts: List<String> = emptyList(),
)

/** What an answer to a [Join] does. [joined] is the record of somebody who did not belong before. */
internal class Answered(val answer: ByteArray, val joined: MemberRecord?)

/**
 * How members come in with an invitation, and how the pre-shared key changes for
 * those who stay: the parts of the member list that Go has in
 * pkg/members/invites.go, join.go and keyring.go.
 */
abstract class Invitations internal constructor(
    protected val cluster: String,
    /** The pre-shared key this node is started with. */
    private val psk: String,
    protected val now: () -> Long,
) {
    abstract val self: Identity

    /** Whose decisions count. It is replaced and never changed. */
    @Volatile var admins: Set<String> = emptySet()
        protected set

    /** Why the file is not up to date, or "". [flush] tries again. */
    protected var saveError = ""

    internal var ring = KeyRing()
        private set
    internal var joined: SetUp? = null
        private set
    private var invites: List<Invite> = emptyList()

    protected abstract fun save()
    abstract fun flush(owed: Boolean): Boolean
    abstract fun role(member: String): String
    protected abstract fun record(member: String): MemberRecord?
    protected abstract fun put(member: String, role: String, nick: String, node: String): MemberRecord
    protected abstract fun owner(id: String): String?

    /** Lets a member in and runs [keep]. If that throws, nothing was decided. */
    protected abstract fun admitting(member: String, role: String, join: Join, keep: () -> Unit): MemberRecord
    protected abstract fun takeOver(j: Joined)
    protected abstract fun answer(role: String): Joined

    internal fun loadJoining(ring: KeyRing?, joined: SetUp?, invites: List<Invite>) {
        this.ring = ring ?: KeyRing()
        this.joined = joined
        this.invites = invites
    }

    internal fun storedInvites(): List<Invite> = invites

    val isAdmin: Boolean get() = self.member in admins

    protected fun nowSec(): Long = now() / 1000

    // ---- the pre-shared key ----------------------------------------------

    /**
     * Compares the stored keys with the one the node is started with; true if the
     * file has to be written. One that is neither the same as before nor known here
     * was changed by hand, and holds.
     */
    protected fun settle(): Boolean {
        if (!ring.isSet || psk.isEmpty() || psk == ring.given) return false
        ring = if (psk in ring.keys) ring.copy(given = psk) else KeyRing()
        return true
    }

    @get:Synchronized val keys: KeySet get() {
        val all = if (ring.isSet) ring.keys else listOf(psk)
        val last = ring.changes.firstOrNull()
        return KeySet(all.first(), all.drop(1), last?.seq ?: 0, last?.at ?: 0)
    }

    private fun setChanges(all: List<KeyRecord>): Boolean {
        var changes = all.sortedWith { a, b -> if (a.newerThan(b)) -1 else if (b.newerThan(a)) 1 else 0 }
        var base = if (ring.isSet) ring else KeyRing(psk, psk.isEmpty(), given = psk)
        if (changes.size > MAX_OLDER_KEYS) {
            changes = changes.take(MAX_OLDER_KEYS + 1)
            base = base.copy(first = "", bare = false)
        }
        if (changes == ring.changes) return false
        ring = base.copy(changes = changes)
        return true
    }

    private fun takeKeys(records: List<KeyRecord>): Boolean {
        val changes = ring.changes.toMutableList()
        for (r in records) {
            if (r.key.isEmpty() || Identity.keyAdmin(cluster, r) !in admins || changes.any { it.sig == r.sig }) continue
            if (changes.size >= MAX_OLDER_KEYS && !r.newerThan(changes.last())) continue
            changes += r
        }
        return setChanges(changes)
    }

    /** Takes in what a member handed over; true if anything changed. Throws if that could not be saved, and uses it all the same. */
    @Synchronized fun mergeKeys(records: List<KeyRecord>): Boolean {
        if (!takeKeys(records)) return false
        save()
        return true
    }

    /** Makes a new pre-shared key, as this node's administrator. */
    @Synchronized fun changeKey(): KeySet {
        check(isAdmin) { NOT_ADMIN }
        val before = ring
        val unsaved = saveError
        val key = Base64.getEncoder().encodeToString(ByteArray(32).also(SecureRandom()::nextBytes))
        setChanges(ring.changes + self.signKey(cluster, KeyRecord(seq = keys.seq + 1, key = key, at = nowSec())))
        try {
            save()
        } catch (e: Exception) {
            ring = before // nobody was told yet
            saveError = unsaved
            throw e
        }
        return keys
    }

    /** Where to look for the cluster when no rendezvous knows. */
    @get:Synchronized val contacts: List<String> get() = joined?.contacts.orEmpty()

    /** Remembers them, for a node that joined with an invitation. */
    @Synchronized fun keepContacts(addrs: List<String>) {
        val at = addrs.take(MAX_CONTACTS)
        val before = joined ?: return
        if (at.isEmpty() || at == before.contacts) return
        joined = before.copy(contacts = at)
        flush(true)
    }

    // ---- invitations -----------------------------------------------------
    //
    // One is kept by the administrator's node that made it and by no other. So that
    // node has to be there when it is used, and sees to it that this happens once.

    @Synchronized fun listInvites(): List<Invite> {
        val cutoff = nowSec() - INVITE_MEMORY_SEC
        invites = invites.filter { (if (it.used > 0) it.used else it.expires) >= cutoff }
        return invites.map { it.copy(key = "") }.reversed()
    }

    private fun keepInvites(list: List<Invite>) {
        val before = invites
        val unsaved = saveError
        invites = list
        try {
            save()
        } catch (e: Exception) {
            invites = before
            saveError = unsaved
            throw e
        }
    }

    /** Makes an invitation for one device, as this node's administrator, and gives the secret for its code. */
    @Synchronized fun invite(role: String = Role.WRITER, lifeSec: Long = DEFAULT_INVITE_SEC): Pair<Invite, ByteArray> {
        check(isAdmin) { NOT_ADMIN }
        require(role in setOf(Role.WRITER, Role.READER, Role.RENDEZVOUS)) { "an invitation is for a writer, a reader or a rendezvous" }
        require(lifeSec in 1..MAX_INVITE_SEC) { "an invitation is good for at most 30 days" }
        listInvites()
        check(invites.size < MAX_INVITES) { "there are $MAX_INVITES invitations already; cancel some" }
        val secret = ByteArray(Invitation.SECRET_LEN).also(SecureRandom()::nextBytes)
        val key = Invitation(cluster, "", emptyList(), secret, 0).key()
        val id = idOf(key)
        check(invites.none { it.id == id }) { "try again" } // 32 bits, by chance
        val i = Invite(id, role, nowSec(), nowSec() + lifeSec, key = Base64.getEncoder().encodeToString(key))
        keepInvites(invites + i)
        return i.copy(key = "") to secret
    }

    /** Takes an invitation back. */
    @Synchronized fun cancelInvite(id: String) {
        val rest = invites.filter { it.id != id }
        require(rest.size < invites.size) { "there is no invitation $id" }
        keepInvites(rest)
    }

    /**
     * Lets in the member who proved that it has an invitation. Asking again, as
     * after an answer that got lost, gives the same; anybody else is refused.
     */
    @Synchronized internal fun redeem(id: String, member: String, join: Join): MemberRecord {
        val i = invites.find { it.id == id }
        check(i != null && isAdmin && member.isNotEmpty()) { "the invitation was cancelled" }
        val old = record(member)
        check(i.used == 0L || i.member == member) { "the invitation was used already, by another device" }
        check(nowSec() < i.expires) { "the invitation has expired" }
        if (i.used > 0) return old?.takeIf { it.role != Role.REMOVED } ?: error("the invitation was used already")
        // One they still had must not undo that.
        check(old == null || old.role != Role.REMOVED || old.at <= i.made) { "this device was removed after the invitation was made" }
        check((i.role == Role.RENDEZVOUS) == join.rendezvous) { "the invitation is for a ${i.role}" }
        check(member !in admins) { "this device is an administrator" }
        val owner = if (join.node.isEmpty()) null else owner(join.node)
        check(owner == null || owner == member) { "another member uses this device's node id" }
        return admitting(member, i.role, join) {
            keepInvites(invites.map { if (it.id == id) it.copy(used = nowSec(), member = member, nick = join.nick) else it })
        }
    }

    /** Answers a frame sealed for an invitation; null when it is no such thing. Throws when it cannot be opened. */
    internal fun answerInvitation(raw: ByteArray, seeds: List<String>, peers: List<String>): Answered? {
        val id = Codec.frameKey(raw)
        val i = synchronized(this) { invites.find { it.id == id } } ?: return null
        val codec = Codec("", cluster, now = now, identity = self, alwaysSign = true, key = Base64.getDecoder().decode(i.key))
        val f = codec.decode(raw)
        val ask = WireJson.decodeFromString<Join>(String(f.body))
        codec.answerTo(f, ask.session)
        // Without it the answer could be read by whoever finds the code later.
        require(f.kind == Kind.JOIN && f.session != null) { "not a request to join" }
        val before = role(f.member)
        var joined: MemberRecord? = null
        val out = try {
            val r = redeem(i.id, f.member, ask)
            if (before.isEmpty() || before == Role.REMOVED) joined = r
            answer(r.role).copy(seeds = seeds, peers = peers)
        } catch (e: Exception) {
            Joined(refused = e.message ?: e.javaClass.simpleName)
        }
        return Answered(codec.message(Kind.JOINED, out).reply(f), joined)
    }

    /** What a new member needs to know of the keys. */
    protected fun Joined.withKeys(): Joined =
        (if (ring.isSet) ring else KeyRing(psk, psk.isEmpty())).let { copy(first = it.first, bare = it.bare, keys = it.changes) }

    /**
     * Asks the administrator's node that an invitation names to let this one in, and
     * keeps what it answers. Does nothing if this node has joined with it already.
     */
    internal fun useInvitation(v: Invitation, ask: Join) {
        val id = idOf(v.key())
        if (joined?.invite == id) return
        require(v.cluster == cluster) { "the invitation is for the cluster \"${v.cluster}\"" }
        check(nowSec() < v.expires) { "the invitation has expired" }
        val failed = ArrayList<String>()
        for (addr in v.addrs) {
            val answer = try {
                askToJoin(v, addr, ask)
            } catch (e: Exception) {
                failed += "$addr: ${e.message ?: e.javaClass.simpleName}"
                continue
            }
            check(answer.refused.isEmpty()) { answer.refused }
            join(v.admin, id, answer.copy(peers = listOf(addr) + answer.peers))
            return
        }
        throw IOException(failed.joinToString("; "))
    }

    private fun askToJoin(v: Invitation, addr: String, ask: Join): Joined {
        val codec = Codec("", v.cluster, now = now, identity = self, alwaysSign = true, key = v.key())
        val conn = dialStream(addr) ?: throw IOException("the administrator's node cannot be reached")
        val f = conn.use {
            writeFrame(it.getOutputStream(), codec.message(Kind.JOIN, ask.copy(session = codec.sessionKey())).proven)
            val raw = try {
                readFrame(it.getInputStream())
            } catch (_: IOException) {
                throw IOException("the administrator's node gave no answer: it does not know this invitation any more, or the " +
                    "clocks of the two devices differ by more than half a minute")
            }
            codec.decode(raw)
        }
        check(f.kind == Kind.JOINED && f.member == v.admin) { "the answer is not from the administrator who made the invitation" }
        return WireJson.decodeFromString(String(f.body))
    }

    /** Takes over what an administrator answered. */
    @Synchronized private fun join(admin: String, invite: String, j: Joined) {
        val named = (listOf(admin) + j.admins.mapNotNull { Identity.parseMember(it) }).distinct()
        joined = SetUp(named, j.seeds, invite, j.peers.distinct().take(MAX_CONTACTS))
        admins = admins + named
        ring = KeyRing(j.first, j.bare, given = psk)
        takeKeys(j.keys)
        takeOver(j)
        save()
    }

    companion object {
        internal const val NOT_ADMIN = "this node is not an administrator of the cluster"
        private const val DAY_SEC = 24 * 3600L

        /** How long an invitation is good for unless told otherwise, and at most. */
        const val DEFAULT_INVITE_SEC = DAY_SEC
        const val MAX_INVITE_SEC = 30 * DAY_SEC

        /** How long one that was used or expired stays listed. */
        private const val INVITE_MEMORY_SEC = 7 * DAY_SEC
        private const val MAX_INVITES = 256

        /** How many replaced keys a node goes on opening frames of. */
        private const val MAX_OLDER_KEYS = 4
        private const val MAX_CONTACTS = 8

        /** What an invitation is listed as: the fingerprint of the key its frames are sealed with. */
        private fun idOf(key: ByteArray) =
            MessageDigest.getInstance("SHA-256").digest(key).copyOf(4).joinToString("") { "%02x".format(it) }
    }
}
