package com.nexusriot.rezoagwe.core

import android.content.Context
import com.nexusriot.rezoagwe.proto.Codec
import com.nexusriot.rezoagwe.proto.Invitation
import com.nexusriot.rezoagwe.proto.MAX_CHAT_HISTORY
import kotlinx.coroutines.launch
import java.io.File
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.SupervisorJob
import kotlinx.coroutines.flow.MutableStateFlow
import kotlinx.coroutines.flow.StateFlow
import kotlinx.coroutines.flow.asStateFlow

/** Everything the user can configure, persisted in shared preferences. */
data class Settings(
    val nick: String = "phone",
    val port: Int = 3137,
    val advertiseHost: String = "",
    val seeds: String = "",
    val psk: String = "",
    val cluster: String = Codec.DEFAULT_CLUSTER,
    val bootstrapPort: Int = 9999,
    val tombstoneTtlSec: Long = 0,
    val durability: String = "snapshot",
    /** Storage limits, 0 for none. */
    val maxValueBytes: Int = 0,
    val maxKeys: Int = 0,
    /** The most bytes a second sent to repair other nodes, 0 for no limit. */
    val repairRate: Int = 0,
    /** Another key whose packets are accepted, while the cluster changes to a new one. */
    val pskAccept: String = "",
    /** Also talks to nodes from before encryption. */
    val allowUnencrypted: Boolean = false,
    val encryptStorage: Boolean = false,
    /** Member ids of the administrators, or "self", comma separated. Without any, whoever has the key belongs. */
    val admins: String = "",
    /** Lines of chat to keep, 0 for only the recent ones. */
    val chatHistory: Int = 5000,
    /** With administrators, the rendezvous only gives members the addresses of the nodes. */
    val bootstrapMembersOnly: Boolean = false,
    /** Brings back what was running when the phone was turned off. */
    val startAtBoot: Boolean = false,
    /** What to be told of while the app is not on the screen; [notifyKeys] are beginnings of keys, comma separated, or * for all. */
    val notifyMessages: Boolean = true,
    val notifyJoins: Boolean = true,
    val notifyKeys: String = "",
) {
    private fun acceptPsks() = listOf(pskAccept).filter { it.isNotEmpty() }

    fun seedList(): List<String> =
        seeds.split(',').map { it.trim() }.filter { it.isNotEmpty() }

    /**
     * The values as they should be stored: surrounding whitespace off every text
     * field, and blanks replaced from [fallback].
     *
     * The cluster name and the key feed the framing key, so a stray space is not
     * cosmetic — it changes the key and the node stops talking to every peer,
     * with nothing on screen to show why. A soft keyboard supplies exactly that:
     * it appends a space after a word it thinks it has completed, so typing
     * "e2e" into the cluster field stores "e2e ". Trimming here rather than at
     * each call site is the point — the seeds and the advertised host were
     * already trimmed, and the two fields that mattered most were not.
     *
     * A port outside 1..65535 is refused the same way, in favour of the value
     * the user already had. The field accepts digits, so "99999" is reachable
     * by one keystroke, and neither end of the range fails usefully: binding
     * 99999 throws and leaves the node stopped, while 0 binds an *ephemeral*
     * port and the node then advertises ":0" — an address no peer can dial. It
     * still gossips outward, so its own screen reports CONNECTED with a full
     * peer list while every other node has dropped it, and the ":0" it
     * registers is handed to each new joiner by bootstrap. Refusing the value
     * is the only answer that cannot be misread.
     */
    fun sanitized(fallback: Settings = Settings()): Settings = copy(
        durability = durability.takeIf { it in listOf("snapshot","journal","journal-sync") } ?: fallback.durability,
        nick = nick.trim().ifBlank { fallback.nick },
        port = port.takeIf { it in VALID_PORTS } ?: fallback.port,
        advertiseHost = advertiseHost.trim(),
        notifyKeys = notifyKeys.trim(),
        seeds = seeds.trim(),
        psk = psk.trim(),
        pskAccept = pskAccept.trim(),
        // A typo must not turn the checks off.
        admins = MemberList.parseAdmins(admins)?.joinToString(", ") ?: fallback.admins,
        cluster = cluster.trim().ifBlank { fallback.cluster },
        bootstrapPort = bootstrapPort.takeIf { it in VALID_PORTS } ?: fallback.bootstrapPort,
        maxValueBytes = maxValueBytes.takeIf { it >= 0 } ?: fallback.maxValueBytes,
        maxKeys = maxKeys.takeIf { it >= 0 } ?: fallback.maxKeys,
        repairRate = repairRate.takeIf { it >= 0 } ?: fallback.repairRate,
        chatHistory = chatHistory.takeIf { it in 0..MAX_CHAT_HISTORY } ?: fallback.chatHistory,
    )

    /**
     * What [sanitized] would not keep, phrased for the person who typed it.
     *
     * Refusing a value is only half an answer. The settings form is seeded from
     * storage, so a refusal that changes nothing else leaves the refused text
     * sitting in the field with the node still on its old port: the user is
     * looking at a number that is not in effect and nothing says so. Worse, the
     * form only re-seeds when the stored settings actually change, so editing
     * *just* the bad field is exactly the case with no feedback at all.
     *
     * Trimming is deliberately not reported. It is documented on the screen, it
     * is what the user wanted, and naming it on every paste would bury the two
     * messages that matter.
     */
    fun refusals(fallback: Settings = Settings()): List<String> {
        val out = mutableListOf<String>()
        if (durability !in listOf("snapshot","journal","journal-sync")) out += "Durability must be snapshot, journal, or journal-sync."
        if (port !in VALID_PORTS) {
            out += "Node port $port is not a usable port; keeping ${fallback.port}."
        }
        if (bootstrapPort !in VALID_PORTS) {
            out += "Bootstrap port $bootstrapPort is not a usable port; keeping ${fallback.bootstrapPort}."
        }
        if (maxValueBytes < 0) out += "The largest value must be a whole number up to ${Int.MAX_VALUE}, 0 for no limit; keeping ${fallback.maxValueBytes}."
        if (maxKeys < 0) out += "The most keys must be a whole number up to ${Int.MAX_VALUE}, 0 for no limit; keeping ${fallback.maxKeys}."
        if (repairRate < 0) out += "The repair rate must be a whole number up to ${Int.MAX_VALUE}, 0 for no limit; keeping ${fallback.repairRate}."
        if (chatHistory !in 0..MAX_CHAT_HISTORY) out += "Lines of chat to keep must be a whole number up to $MAX_CHAT_HISTORY; keeping ${fallback.chatHistory}."
        if (MemberList.parseAdmins(admins) == null) {
            out += "Administrators are member ids of 32 digits, or \"self\"; keeping ${fallback.admins.ifEmpty { "none" }}."
        }
        if (nick.isBlank()) out += "Nickname cannot be blank; keeping ${fallback.nick}."
        if (cluster.isBlank()) out += "Cluster name cannot be blank; keeping ${fallback.cluster}."
        return out
    }

    fun limits() = Limits(maxValueBytes, maxKeys)

    /** Whether a running role would go on using other keys. */
    fun codecDiffers(o: Settings) = psk != o.psk || cluster != o.cluster || pskAccept != o.pskAccept ||
        allowUnencrypted != o.allowUnencrypted

    fun toNodeConfig() = NodeConfig(
        advertiseHost = advertiseHost,
        port = port,
        nick = nick,
        seeds = seedList(),
        psk = psk,
        cluster = cluster,
        tombstoneTtlSec = tombstoneTtlSec,
        durability = durability,
        limits = limits(),
        repairRate = repairRate,
        chatHistory = chatHistory,
        acceptPsks = acceptPsks(),
        allowUnencrypted = allowUnencrypted,
        admins = MemberList.parseAdmins(admins).orEmpty(),
    )

    fun toBootstrapConfig() = BootstrapConfig(
        port = bootstrapPort,
        psk = psk,
        cluster = cluster,
        acceptPsks = acceptPsks(),
        allowUnencrypted = allowUnencrypted,
        membersOnly = bootstrapMembersOnly,
    )

    companion object {
        /** What a socket can actually bind. Port 0 is excluded: see [sanitized]. */
        val VALID_PORTS = 1..65535
    }
}

private const val PREFS = "rezoagwe"

/**
 * Which roles the user last asked for, kept apart from [Settings] because it is
 * intent rather than configuration — nothing on the settings screen edits it.
 *
 * START_STICKY brings the service back after the system reclaims the process,
 * but the process comes back empty: a freshly built engine is stopped, the
 * watcher sees nothing running and stops the service again, and the node the
 * user started never returns. Observed on a tablet — the activity closed, the
 * service restarted, and twelve seconds later Android logged
 * "Stop FGS timeout" and froze the process, with the node gone from the
 * cluster and nothing on screen to say so. Remembering the intent is what
 * makes the sticky restart mean anything.
 */
private const val KEY_NODE_WANTED = "nodeWanted"
private const val KEY_BOOTSTRAP_WANTED = "bootstrapWanted"
private const val KEY_START_AT_BOOT = "startAtBoot"

object SettingsStore {
    /**
     * Preferences written by an older build — or by a build that did not yet
     * range-check the port — are repaired on the way in rather than trusted,
     * so a value that can never bind cannot outlive the version that stored it.
     */
    internal fun load(context: Context, secrets: SecretSettings): Settings {
        val p = context.getSharedPreferences(PREFS, Context.MODE_PRIVATE)
        val defaults = Settings()
        return Settings(
            durability = p.getString("durability", defaults.durability)!!,
            nick = p.getString("nick", defaults.nick)!!,
            port = p.getInt("port", defaults.port),
            advertiseHost = p.getString("advertiseHost", defaults.advertiseHost)!!,
            seeds = p.getString("seeds", defaults.seeds)!!,
            psk = secrets.psk,
            cluster = p.getString("cluster", defaults.cluster)!!,
            bootstrapPort = p.getInt("bootstrapPort", defaults.bootstrapPort),
            tombstoneTtlSec = p.getLong("tombstoneTtlSec", defaults.tombstoneTtlSec),
            maxValueBytes = p.getInt("maxValueBytes", defaults.maxValueBytes),
            maxKeys = p.getInt("maxKeys", defaults.maxKeys),
            repairRate = p.getInt("repairRate", defaults.repairRate),
            chatHistory = p.getInt("chatHistory", defaults.chatHistory),
            pskAccept = secrets.pskAccept,
            encryptStorage = p.getBoolean("encryptStorage", defaults.encryptStorage),
            allowUnencrypted = p.getBoolean("allowUnencrypted", defaults.allowUnencrypted),
            admins = p.getString("admins", defaults.admins)!!,
            bootstrapMembersOnly = p.getBoolean("bootstrapMembersOnly", defaults.bootstrapMembersOnly),
            startAtBoot = p.getBoolean(KEY_START_AT_BOOT, defaults.startAtBoot),
            notifyMessages = p.getBoolean("notifyMessages", defaults.notifyMessages),
            notifyJoins = p.getBoolean("notifyJoins", defaults.notifyJoins),
            notifyKeys = p.getString("notifyKeys", defaults.notifyKeys)!!,
        ).sanitized()
    }

    internal fun save(context: Context, s: Settings, secrets: SecretSettings) {
        secrets.setKeys(s.psk, s.pskAccept)
        context.getSharedPreferences(PREFS, Context.MODE_PRIVATE).edit()
            .putString("durability", s.durability)
            .putString("nick", s.nick)
            .putInt("port", s.port)
            .putString("advertiseHost", s.advertiseHost)
            .putString("seeds", s.seeds)
            .putString("cluster", s.cluster)
            .putInt("bootstrapPort", s.bootstrapPort)
            .putLong("tombstoneTtlSec", s.tombstoneTtlSec)
            .putInt("maxValueBytes", s.maxValueBytes)
            .putInt("maxKeys", s.maxKeys)
            .putInt("repairRate", s.repairRate)
            .putInt("chatHistory", s.chatHistory)
            .putBoolean("encryptStorage", s.encryptStorage)
            .putBoolean("allowUnencrypted", s.allowUnencrypted)
            .putString("admins", s.admins)
            .putBoolean("bootstrapMembersOnly", s.bootstrapMembersOnly)
            .putBoolean(KEY_START_AT_BOOT, s.startAtBoot)
            .putBoolean("notifyMessages", s.notifyMessages)
            .putBoolean("notifyJoins", s.notifyJoins)
            .putString("notifyKeys", s.notifyKeys)
            .apply()
    }
}

/** Joins the cluster of an invitation with a node whose data is in [file], and gives the settings for it. */
internal fun joinWith(before: Settings, v: Invitation, file: File, scope: CoroutineScope, vault: Vault): Settings {
    val bare = before.copy(cluster = v.cluster, psk = "", pskAccept = "", admins = "", allowUnencrypted = false)
    val list = NodeEngine(bare.toNodeConfig(), file, scope, vault).run {
        useInvitation(v)
        members
    }
    val joined = list.joined!!
    return bare.copy(
        // For the next start of the node; it goes by what is beside its data anyway.
        psk = list.keys.current.takeIf { it.trim() == it }.orEmpty(),
        admins = joined.admins.joinToString(", "), seeds = joined.seeds.joinToString(", "),
    )
}

/**
 * Owns the node and the rendezvous service for the whole process.
 *
 * Both roles are singletons rather than per-screen objects: they hold sockets and
 * survive the UI, which is the entire point of running them behind a foreground
 * service.
 */
object Runtime {
    private val scope = CoroutineScope(SupervisorJob() + Dispatchers.IO)

    // The engine is a flow, not a field: changing the port or the key rebuilds it,
    // and the UI has to follow the new instance rather than keep rendering a
    // stopped one.
    private val _engine = MutableStateFlow<NodeEngine?>(null)
    val engineFlow: StateFlow<NodeEngine?> = _engine.asStateFlow()

    private val _bootstrap = MutableStateFlow<BootstrapServer?>(null)
    val bootstrapFlow: StateFlow<BootstrapServer?> = _bootstrap.asStateFlow()

    private var engineRef: NodeEngine?
        get() = _engine.value
        set(value) {
            _engine.value = value
        }

    private var bootstrapRef: BootstrapServer?
        get() = _bootstrap.value
        set(value) {
            _bootstrap.value = value
        }

    private val _settings = MutableStateFlow(Settings())
    val settings: StateFlow<Settings> = _settings.asStateFlow()

    /** The backup being restored, if any. It outlives the screen that shows it. */
    val restore = RestoreSession(scope)

    private val _lastError = MutableStateFlow<String?>(null)
    val lastError: StateFlow<String?> = _lastError.asStateFlow()

    @Synchronized fun init(context: Context) {
        if (engineRef != null) return
        secrets = SecretSettings(PreferencesStore(context.getSharedPreferences(PREFS, Context.MODE_PRIVATE)), KeystoreBox.open())
        _settings.value = SettingsStore.load(context, secrets)
        build(context)
        // Stretching the key takes a while, and a screen may be the first to need it.
        scope.launch { engineRef!!.prepareKeys() }
    }

    private lateinit var secrets: SecretSettings
    private var vault = Vault()

    private val _storage = MutableStateFlow(StorageStatus())
    /** What protects the stored data, for the settings screen. */
    val storage: StateFlow<StorageStatus> = _storage.asStateFlow()

    /** The key of the stored data, to be written down. Empty when there is none. */
    val recoveryKey: String get() = if (engineRef == null) "" else secrets.storageKey

    private fun build(context: Context) {
        openVault()
        engineRef = newEngine(context)
        bootstrapRef = newBootstrap(context)
        publishStorage()
    }

    /** Data encrypted earlier can be read, and is decrypted, after encryption is turned off. */
    private fun openVault() {
        val key = secrets.storageKey
        vault = if (_settings.value.encryptStorage) Vault(key, lost = key.isEmpty(), cache = secrets)
        else Vault(older = listOf(key), cache = secrets)
    }

    private fun newEngine(context: Context) = NodeEngine(_settings.value.toNodeConfig(), stateFile(context), scope, vault).also { e ->
        e.onKeys = { keepKey(context, e, it) }
    }
    private fun newBootstrap(context: Context) = BootstrapServer(bootstrapConfig(), rosterFile(context), scope, vault)

    /** The rendezvous goes by the node's administrators, and by its keys as long as nobody hands it any. */
    private fun bootstrapConfig(): BootstrapConfig {
        val list = engineRef!!.members
        return _settings.value.toBootstrapConfig().copy(admins = list.admins.toList(), older = list.keys.older)
    }

    /** Has the settings say the pre-shared key that holds, which an administrator may have changed. */
    @Synchronized private fun keepKey(context: Context, engine: NodeEngine, keys: KeySet) {
        if (engine !== engineRef || keys.current == _settings.value.psk || keys.current.trim() != keys.current) return
        val updated = _settings.value.copy(psk = keys.current)
        try {
            SettingsStore.save(context, updated, secrets)
        } catch (e: Exception) {
            // The node goes by what is beside its data, so nothing is lost.
            _lastError.value = "The new pre-shared key is not in the settings: ${e.message}"
        }
        _settings.value = updated
        bootstrapRef?.adoptKeys(keys)
    }

    // ---- joining with an invitation ----------------------------------------

    private val _invitation = MutableStateFlow<String?>(null)
    /** A code that was scanned or pasted, until somebody has decided about it. */
    val invitation: StateFlow<String?> = _invitation.asStateFlow()
    private val _joining = MutableStateFlow(false)
    val joining: StateFlow<Boolean> = _joining.asStateFlow()
    private val _joinError = MutableStateFlow("")
    val joinError: StateFlow<String> = _joinError.asStateFlow()

    /** Has the app ask whether to use a code; null puts the question away. */
    fun offerInvitation(code: String?) {
        if (_joining.value) return
        _joinError.value = ""
        _invitation.value = code
    }

    fun previewInvitation(code: String): Invitation = Invitation.parse(code)

    /** Joins in the background. [then] runs when the node is up in its new cluster. */
    fun join(context: Context, code: String, then: () -> Unit) {
        if (!_joining.compareAndSet(expect = false, update = true)) return
        _joinError.value = ""
        scope.launch {
            try {
                useInvitation(context, code)
                _invitation.value = null
                then()
            } catch (e: Exception) {
                _joinError.value = e.message ?: e.javaClass.simpleName
            } finally {
                _joining.value = false
            }
        }
    }

    /**
     * Joins the cluster of an invitation: asks the administrator's node, and once that
     * said yes has the settings say what it answered. If it did not, all is as before.
     */
    @Synchronized internal fun useInvitation(context: Context, code: String) {
        val v = Invitation.parse(code)
        init(context)
        check(!restore.isRunning) { "A restore is running. Cancel it or let it finish, then join." }
        check(!vault.lost) { "Stored data is locked: ${_storage.value.locked}" }
        val engine = engineRef!!
        val bootstrap = bootstrapRef!!
        val nodeRan = engine.isRunning
        val bootstrapRan = bootstrap.isRunning
        engine.stop()
        bootstrap.stop()
        try {
            val health = engine.persistenceHealth()
            check(!health.pending || health.error.isEmpty() || engine.locked.isNotEmpty()) { "Profile not switched: ${health.error}" }
            val file = File(Profiles.initialize(context.filesDir, v.cluster), "node.json")
            val updated = joinWith(_settings.value, v, file, scope, vault)
            SettingsStore.save(context, updated, secrets)
            _settings.value = updated
        } catch (e: Exception) {
            if (nodeRan) startNode(context)
            if (bootstrapRan) startBootstrap(context)
            throw e
        }
        restore.clear()
        build(context)
        startNode(context)
        if (bootstrapRan) startBootstrap(context)
    }

    private fun publishStorage() {
        _storage.value = StorageStatus(
            available = secrets.available,
            encrypted = vault.seals,
            hasKey = secrets.storageKey.isNotEmpty(),
            locked = engineRef!!.locked.ifEmpty { bootstrapRef!!.locked }
                .ifEmpty { if (vault.lost) "the storage key could not be read from this device's Keystore" else "" },
            unreadablePsk = SecretSettings.PSK in secrets.unreadable,
        )
    }

    /**
     * Refuses to start without a key that could not be read. Without the storage
     * key a node would start empty; without the pre-shared one it would talk to
     * whoever has none.
     */
    @Synchronized private fun requireKeys(context: Context) {
        init(context)
        if (secrets.unreadable.isNotEmpty() && !engineRef!!.isRunning && !bootstrapRef!!.isRunning && secrets.retry()) {
            _settings.value = SettingsStore.load(context, secrets)
            build(context)
        }
        if (vault.lost) error("Stored data is locked: ${_storage.value.locked}")
        check(SecretSettings.PSK !in secrets.unreadable) {
            "The pre-shared key could not be read from this device's Keystore. Type it again in Settings."
        }
    }

    private fun requireLocked() {
        check(!engineRef!!.isRunning && !bootstrapRef!!.isRunning) { "Stop the node and the rendezvous service first." }
        check(_storage.value.locked.isNotEmpty()) { "Nothing is locked." }
    }

    /** Opens locked data with the key somebody kept. True if that worked. */
    @Synchronized fun unlock(context: Context, key: String): Boolean = guard {
        init(context)
        requireLocked()
        val text = key.trim()
        check(text.isNotEmpty()) { "Enter the recovery key." }
        check(Profiles.opens(stateFile(context).parentFile!!, Vault(older = listOf(text)))) { "This key does not open the stored data." }
        secrets.setStorageKey(text)
        build(context)
    }

    /** Gives up on locked data: it is renamed, not deleted, and the node starts as a new one. */
    @Synchronized fun setAsideLocked(context: Context): Boolean = guard {
        init(context)
        requireLocked()
        val now = System.currentTimeMillis()
        Profiles.setAsideLocked(stateFile(context).parentFile!!, now)
        if (SecretSettings.STORAGE_KEY in secrets.unreadable || vault.lost) {
            secrets.retireStorageKey(now)
            if (secrets.available) secrets.setStorageKey(Vault.newKey())
            else {
                _settings.value = _settings.value.copy(encryptStorage = false)
                SettingsStore.save(context, _settings.value, secrets)
            }
        }
        build(context)
    }

    fun engine(context: Context): NodeEngine {
        init(context)
        return engineRef!!
    }

    fun bootstrap(context: Context): BootstrapServer {
        init(context)
        return bootstrapRef!!
    }

    /**
     * Applies new settings, rebuilding whichever role they affect.
     *
     * The port, cluster and key are baked into a running socket and codec, so a
     * change means a restart — done here rather than silently ignored, which is
     * the failure mode that makes settings screens untrustworthy.
     */
    @Synchronized fun applySettings(context: Context, wanted: Settings) {
        init(context)
        // Its remaining writes would land in a profile that is being replaced.
        if (restore.isRunning) {
            _lastError.value = "A restore is running. Cancel it or let it finish, then apply the settings."
            return
        }
        val previous = _settings.value
        var updated = wanted
        if (wanted.encryptStorage && !previous.encryptStorage) {
            try {
                check(SecretSettings.STORAGE_KEY !in secrets.unreadable) { "the storage key could not be read from the Keystore" }
                if (secrets.storageKey.isEmpty()) secrets.setStorageKey(Vault.newKey())
            } catch (e: Exception) {
                updated = wanted.copy(encryptStorage = false)
                _lastError.value = "Stored data was not encrypted: ${e.message}"
            }
        }
        try {
            SettingsStore.save(context, updated, secrets)
        } catch (e: Exception) {
            _lastError.value = "Settings not saved, since the keys could not be encrypted: ${e.message}"
            return
        }
        _settings.value = updated

        val engine = engineRef!!
        val nodeChanged = previous.durability != updated.durability || previous.port != updated.port ||
            previous.codecDiffers(updated) || previous.encryptStorage != updated.encryptStorage ||
            previous.advertiseHost != updated.advertiseHost || previous.admins != updated.admins ||
            previous.seeds != updated.seeds || previous.chatHistory != updated.chatHistory ||
            previous.tombstoneTtlSec != updated.tombstoneTtlSec
        if (nodeChanged) {
            val wasRunning = engine.isRunning
            engine.stop()
            val health = engine.persistenceHealth()
            if (health.pending && health.error.isNotEmpty() && engine.locked.isEmpty() && !vault.lost) {
                SettingsStore.save(context, previous, secrets)
                _settings.value = previous
                _lastError.value = "Profile not switched: ${health.error}"
                return
            }
            openVault()
            engineRef = newEngine(context)
            restore.clear()
            if (wasRunning) startNode(context)
        } else {
            if (previous.nick != updated.nick) engine.renameSelf(updated.nick)
            if (previous.limits() != updated.limits()) engine.setLimits(updated.limits())
            if (previous.repairRate != updated.repairRate) engine.setRepairRate(updated.repairRate)
        }

        val bootstrap = bootstrapRef!!
        if (previous.bootstrapPort != updated.bootstrapPort || previous.codecDiffers(updated) ||
            previous.encryptStorage != updated.encryptStorage || previous.bootstrapMembersOnly != updated.bootstrapMembersOnly ||
            (updated.bootstrapMembersOnly && previous.admins != updated.admins)
        ) {
            val wasRunning = bootstrap.isRunning
            bootstrap.stop()
            if (previous.cluster != updated.cluster || previous.encryptStorage != updated.encryptStorage) {
                bootstrapRef = newBootstrap(context)
            } else bootstrap.config = bootstrapConfig()
            if (wasRunning) startBootstrap(context)
        }
        publishStorage()
    }

    fun startNode(context: Context) = guard {
        wantRole(context, KEY_NODE_WANTED, true)
        requireKeys(context)
        engine(context).start()
    }

    fun stopNode(context: Context) = guard {
        wantRole(context, KEY_NODE_WANTED, false)
        restore.finishBeforeStop()
        engine(context).stop()
    }

    fun startBootstrap(context: Context) = guard {
        wantRole(context, KEY_BOOTSTRAP_WANTED, true)
        requireKeys(context)
        bootstrap(context).start()
    }

    fun stopBootstrap(context: Context) = guard {
        wantRole(context, KEY_BOOTSTRAP_WANTED, false)
        bootstrap(context).stop()
    }

    /** Whether the user has asked for a role that is not currently up. */
    fun anyRoleWanted(context: Context): Boolean {
        val p = context.getSharedPreferences(PREFS, Context.MODE_PRIVATE)
        return p.getBoolean(KEY_NODE_WANTED, false) || p.getBoolean(KEY_BOOTSTRAP_WANTED, false)
    }

    /** Whether a role is to be brought back after the phone was started. */
    fun startsAtBoot(context: Context): Boolean =
        context.getSharedPreferences(PREFS, Context.MODE_PRIVATE).getBoolean(KEY_START_AT_BOOT, false) && anyRoleWanted(context)

    /** Whether somebody is looking at the app, and so needs no notices. */
    @Volatile var watched = false

    private val _screenAsked = MutableStateFlow<String?>(null)
    /** The screen a notice was tapped for, until it is shown. */
    val screenAsked: StateFlow<String?> = _screenAsked.asStateFlow()

    fun askForScreen(name: String?) {
        _screenAsked.value = name
    }

    /**
     * Brings back the roles the user had running, after the system reclaimed
     * the process and START_STICKY rebuilt the service around an empty one.
     *
     * Binds sockets, so callers must be off the main thread.
     */
    fun restoreWantedRoles(context: Context) {
        init(context)
        val p = context.getSharedPreferences(PREFS, Context.MODE_PRIVATE)
        if (p.getBoolean(KEY_NODE_WANTED, false) && !engine(context).isRunning) startNode(context)
        if (p.getBoolean(KEY_BOOTSTRAP_WANTED, false) && !bootstrap(context).isRunning) startBootstrap(context)
    }

    private fun wantRole(context: Context, key: String, wanted: Boolean) {
        context.getSharedPreferences(PREFS, Context.MODE_PRIVATE).edit().putBoolean(key, wanted).apply()
    }

    fun clearError() {
        _lastError.value = null
    }

    /** Binding a port is the one operation a user can plausibly get wrong; surface it instead of crashing. */
    private inline fun guard(block: () -> Unit): Boolean = try {
        block()
        true
    } catch (e: Exception) {
        _lastError.value = e.message ?: e.toString()
        false
    }

    private fun stateFile(context: Context) = File(Profiles.initialize(context.filesDir, _settings.value.cluster), "node.json")

    private fun rosterFile(context: Context) = File(Profiles.initialize(context.filesDir, _settings.value.cluster), "bootstrap.json")
}
