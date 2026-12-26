'use strict';

const fs = require('node:fs');
const path = require('node:path');
const { EventEmitter } = require('node:events');

const { NodeEngine } = require('./node-engine');
const { BootstrapServer } = require('./bootstrap-server');
const { initializeProfiles, previewProfile, setAsideLocked } = require('./profiles');
const { Vault } = require('./vault');
const { parseInvitation } = require('../proto/invite');
const { opensFile } = require('./persistence');
const {
  SettingsStore, newStorageKey, toNodeConfig, toBootstrapConfig, nodeNeedsRestart,
  refusals, bootstrapNeedsRestart, limitsOf, sanitize } = require('./settings');

/**
 * Owns both roles for the whole process.
 *
 * The engine is replaced rather than reconfigured when the port, cluster or key
 * changes: those are baked into a bound socket and a derived framing key, so
 * changing them means a restart. Doing it here rather than silently ignoring the
 * change is what keeps a settings screen trustworthy.
 *
 * It re-emits every engine event under a stable name, so the main process can
 * forward to the renderer without rewiring after a rebuild.
 */
class Runtime extends EventEmitter {
  constructor(dataDir, opts = {}) {
    super();
    this.dataDir = dataDir;
    this.opts = opts;
    this.settingsStore = new SettingsStore(path.join(dataDir, 'settings.json'), opts.secrets || null);
    this.engine = null;
    this.bootstrap = null;
    this.lastError = null;
    this.build();
  }

  get settings() {
    return this.settingsStore.get();
  }

  build() {
    this.openVault();
    this.engine = this.newEngine();
    this.bootstrap = this.newBootstrap();
    this.wire();
  }

  /** Data encrypted earlier can be read, and is decrypted, after encryption is turned off. */
  openVault() {
    const key = this.settingsStore.storageKey;
    if (!this.settings.encryptStorage) this.vault = new Vault('', [key]);
    else this.vault = new Vault(key, [], !key);
  }

  profile(name) {
    return path.join(initializeProfiles(this.dataDir, this.settings.cluster), name);
  }

  newEngine() {
    return new NodeEngine(toNodeConfig(this.settings), this.profile('node.json'), { ...this.opts, vault: this.vault });
  }

  newBootstrap() {
    return new BootstrapServer(this.bootstrapConfig(), this.profile('bootstrap.json'), { ...this.opts, vault: this.vault });
  }

  /** The rendezvous goes by this node's administrators, and by its keys as long as nobody hands it any. */
  bootstrapConfig() {
    const { admins, keys, cfg } = this.engine.members;
    const older = cfg.cluster === this.settings.cluster ? keys.older : [];
    return { ...toBootstrapConfig(this.settings), admins: [...admins], older };
  }

  /** Has the settings say the pre-shared key that holds, which an administrator may have changed. */
  async keepKey({ current, older }) {
    const { psk } = this.settings;
    if (current === psk || current.trim() !== current || this.settingsStore.unreadable.has('psk') || this.engine.locked) return;
    this.settingsStore.save({ psk: current });
    this.emit('settings', this.settings);
    await this.bootstrap.adoptKeys({ current, older });
  }

  /** What an invitation says, for the person who is about to use it. */
  previewInvitation(code) {
    const { cluster, admin, addrs, expires } = parseInvitation(code);
    return { cluster, admin, addrs, expires, from: this.settings.cluster };
  }

  /**
   * Joins the cluster of an invitation: asks the administrator's node, and once that
   * said yes has the settings say what it answered. If it did not, all is as before.
   */
  useInvitation(code) {
    const v = parseInvitation(code);
    if (this.restoreJob && this.restoreJob.state === 'running') {
      return Promise.reject(new Error('A restore is running. Cancel it or let it finish, then join.'));
    }
    return this.withProfile(async () => {
      if (this.vault.lost) throw new Error(`Stored data is locked: ${this.storageStatus().locked}`);
      const running = [this.engine.isRunning, this.bootstrap.isRunning];
      await this.engine.stop();
      await this.bootstrap.stop();
      const restart = async () => {
        if (running[0]) await this.startNode();
        if (running[1]) await this.startBootstrap();
      };
      try {
        const file = path.join(initializeProfiles(this.dataDir, v.cluster), 'node.json');
        const engine = new NodeEngine({ ...toNodeConfig({ ...this.settings, cluster: v.cluster, psk: '', admins: '' }) }, file,
          { ...this.opts, vault: this.vault });
        await engine.useInvitation(v);
        const { joined, keys } = engine.members;
        // For the next start of the node; it goes by what is beside its data anyway.
        const psk = keys.current.trim() === keys.current ? keys.current : '';
        this.settingsStore.save({
          cluster: v.cluster, psk, pskAccept: '', admins: joined.admins.join(', '), seeds: joined.seeds.join(', '), allowUnencrypted: false,
        });
      } catch (e) {
        await restart();
        throw e;
      }
      this.rebuild();
      this.emit('settings', this.settings);
      running[0] = true;
      await restart();
      return this.settings;
    });
  }

  /** Replaces both roles, neither of which may be running, after a key became available. */
  rebuild() {
    this.engine.removeAllListeners();
    this.bootstrap.removeAllListeners();
    this.build();
    this.publishAll();
    this.bootstrap.publish();
  }

  publishAll() {
    this.engine.publishEntries();
    this.engine.publishPeers();
    this.engine.publishChat();
    this.engine.publishMetrics();
    this.engine.publishMembers();
  }

  // ---- stored data ------------------------------------------------------

  storageStatus() {
    const store = this.settingsStore;
    return {
      available: !!store.secrets,
      encrypted: this.vault.seals,
      hasKey: !!store.storageKey,
      locked: this.engine.locked || this.bootstrap.locked
        || (this.vault.lost ? "the storage key is in this system's secret storage, which could not be read" : ''),
      unreadablePsk: store.unreadable.has('psk'),
    };
  }

  /**
   * Refuses to start without a key that could not be read. Without the storage
   * key a node would start empty; without the pre-shared one it would talk to
   * whoever has none.
   */
  requireKeys() {
    if (this.settingsStore.unreadable.size && !this.engine.isRunning && !this.bootstrap.isRunning) {
      if (this.settingsStore.retry()) this.rebuild();
    }
    if (this.vault.lost) throw new Error(`Stored data is locked: ${this.storageStatus().locked}`);
    if (this.settingsStore.unreadable.has('psk')) {
      throw new Error("The pre-shared key is in this system's secret storage, which could not be read. Unlock it and "
        + 'start again, or type the key in Settings');
    }
  }

  requireLocked() {
    if (this.engine.isRunning || this.bootstrap.isRunning) throw new Error('Stop the node and the rendezvous service first');
    if (!this.storageStatus().locked) throw new Error('Nothing is locked');
  }

  /** Opens locked data with the key somebody kept. */
  unlock(key) {
    return this.withProfile(() => {
      this.requireLocked();
      const store = this.settingsStore;
      const text = String(key || '').trim();
      if (!text) throw new Error('Enter the recovery key');
      if (!this.openWith(text)) throw new Error('This key does not open the stored data');
      store.setStorageKey(text);
      this.rebuild();
      return this.storageStatus();
    });
  }

  /** Whether a key opens everything in the current profile, without changing any of it. */
  openWith(key) {
    const vault = new Vault('', [key]);
    return opensFile(this.profile('node.json'), vault) && opensFile(this.profile('bootstrap.json'), vault);
  }

  /** Gives up on locked data: it is renamed, not deleted, and the node starts as a new one. */
  setAsideLocked() {
    return this.withProfile(() => {
      this.requireLocked();
      const moved = setAsideLocked(path.dirname(this.profile('node.json')));
      if (this.settingsStore.unreadable.has('storageKey')) {
        // Kept, since the secret storage may become readable after all.
        const file = path.join(this.dataDir, 'settings.json');
        fs.copyFileSync(file, `${file}.locked-${Date.now()}`);
        if (this.settingsStore.secrets) this.settingsStore.setStorageKey(newStorageKey());
        else this.settingsStore.forgetStorageKey();
      }
      this.rebuild();
      return { moved, ...this.storageStatus() };
    });
  }

  wire() {
    for (const event of ['entries', 'peers', 'chat', 'activity', 'status', 'metrics', 'topology', 'members', 'notice']) {
      this.engine.on(event, (payload) => this.emit(event, payload));
    }
    this.engine.on('keys', (keys) => this.keepKey(keys).catch((e) => this.emit('warning', e.message)));
    this.bootstrap.on('roster', (payload) => this.emit('bootstrap-roster', payload));
    this.bootstrap.on('status', (payload) => this.emit('bootstrap-status', payload));
    this.bootstrap.on('warning', (text) => this.emit('warning', text));
  }

  /**
   * Runs an operation that touches a socket, reporting the failure rather than
   * letting it escape. Binding a port is the one thing a user can plausibly get
   * wrong, and an unhandled rejection there would take the window with it.
   */
  async guard(fn) {
    try {
      await fn();
      this.lastError = '';
      return { ok: true };
    } catch (e) {
      this.lastError = e.message || String(e);
      this.emit('error-message', this.lastError);
      return { ok: false, error: this.lastError };
    }
  }

  startNode() {
    return this.guard(() => {
      this.requireKeys();
      return this.engine.start();
    });
  }

  async stopNode() {
    await this.endRestore();
    return this.guard(() => this.engine.stop());
  }

  startBootstrap() {
    return this.guard(() => {
      this.requireKeys();
      return this.bootstrap.start();
    });
  }

  stopBootstrap() {
    return this.guard(() => this.bootstrap.stop());
  }

  /** Applies new settings, restarting whichever role they affect and preserving what was running. */
  previewCluster(cluster) {
    const destination = String(cluster || '').trim() || this.settings.cluster;
    return previewProfile(this.dataDir, this.settings.cluster, destination, this.engine.store.updates().length, this.vault);
  }

  /**
   * What applying these limits would mean, before it is done: entries already
   * here that they would refuse, and peers that advertise other limits — which
   * is a cluster that cannot fully converge.
   */
  previewLimits(partial) {
    const limits = limitsOf(sanitize({ ...this.settings, ...partial }, this.settings));
    const peers = [];
    const unknown = [];
    for (const { addr, nick } of this.engine.peerList()) {
      const theirs = this.engine.peerLimits.get(addr);
      if (!theirs) unknown.push(nick || addr);
      else if (theirs.max_value_bytes !== limits.maxValueBytes || theirs.max_keys !== limits.maxKeys) {
        peers.push({ name: nick || addr, maxValueBytes: theirs.max_value_bytes, maxKeys: theirs.max_keys });
      }
    }
    return { ...limits, ...this.engine.store.exceeding(limits), peers, unknown };
  }

  // A multi-key operation must finish before a profile's engine is retired.
  // Otherwise a delayed continuation can save through the old persister after
  // the new engine has opened the same file.
  withProfile(operation) {
    const work = (this.settingsWork || Promise.resolve()).then(() => operation(this.engine));
    this.settingsWork = work.catch(() => {});
    return work;
  }

  /**
   * Starts a restore job and returns it once it is running. It holds the
   * profile until it ends, as any multi-key operation does.
   */
  startRestore(plans, id, keys) {
    return new Promise((resolve, reject) => {
      this.withProfile((engine) => {
        this.restoreJob = plans.start(engine, id, keys);
        resolve(this.restoreJob);
        return this.restoreJob.finished;
      }).catch(reject);
    });
  }

  applySettings(partial) {
    // Queued behind a long restore, the form would sit there without a word.
    if (this.restoreJob && this.restoreJob.state === 'running') {
      return Promise.reject(new Error('A restore is running. Cancel it or let it finish, then apply the settings.'));
    }
    return this.withProfile(() => this.applySettingsNow(partial));
  }

  async applySettingsNow(partial) {
    const previous = this.settings;
    // A refused value is reported before anything else happens. The form
    // repaints from what comes back, so an unusable port simply snaps back to
    // the old one while the screen says "Settings applied" — which reads as
    // the field not working rather than as the value being wrong.
    for (const why of refusals(partial, previous)) this.emit('warning', `Settings: ${why}`);
    const change = { ...partial };
    if (change.encryptStorage && !previous.encryptStorage) {
      if (!this.settingsStore.secrets) {
        change.encryptStorage = false;
        this.emit('warning', 'Settings: stored data was not encrypted, since this system has no secret storage to keep the key in');
      } else if (this.settingsStore.unreadable.has('storageKey')) {
        throw new Error("The storage key is in this system's secret storage, which could not be read");
      } else if (!this.settingsStore.storageKey) {
        this.settingsStore.setStorageKey(newStorageKey());
      }
    }
    const updated = this.settingsStore.save(change);

    if (nodeNeedsRestart(previous, updated)) {
      const wasRunning = this.engine.isRunning;
      const stopped = await this.guard(() => this.engine.stop());
      if (!stopped.ok || (!this.engine.locked && !this.vault.lost && this.engine.persister && this.engine.persister.health.pending && this.engine.persister.health.error)) {
        this.settingsStore.save(previous);
        throw new Error(stopped.error || `Profile not switched: ${this.engine.persister.health.error}`);
      }
      this.engine.removeAllListeners();
      this.openVault();
      this.engine = this.newEngine();
      this.bootstrap.removeAllListeners();
      this.wire();
      this.publishAll();
      if (wasRunning) await this.startNode();
    } else {
      if (previous.nick !== updated.nick) await this.guard(() => this.engine.renameSelf(updated.nick));
      if (previous.maxValueBytes !== updated.maxValueBytes || previous.maxKeys !== updated.maxKeys) {
        await this.guard(() => this.engine.setLimits(limitsOf(updated)));
      }
      if (previous.repairRate !== updated.repairRate) this.engine.setRepairRate(updated.repairRate);
    }

    if (bootstrapNeedsRestart(previous, updated)) {
      const wasRunning = this.bootstrap.isRunning;
      await this.guard(() => this.bootstrap.stop());
      if (previous.cluster !== updated.cluster || previous.encryptStorage !== updated.encryptStorage) {
        if (this.bootstrap.persister) await this.bootstrap.persister.flush();
        this.bootstrap.removeAllListeners();
        this.engine.removeAllListeners();
        this.bootstrap = this.newBootstrap();
        this.wire();
      } else this.bootstrap.config = { ...this.bootstrap.config, ...this.bootstrapConfig() };
      if (wasRunning) await this.startBootstrap();
      this.bootstrap.publish();
    }
    return updated;
  }

  /**
   * The full current state, for a renderer that has just connected or reloaded.
   *
   * `lastError` is in here because autostart runs before the window has
   * finished loading: the toast `guard()` emits for a failed bind is sent to a
   * renderer that does not exist yet and is dropped. The app then opened on
   * "STOPPED" with no reason anywhere, which is exactly the case — a port
   * already taken — a user is most likely to hit and least able to guess.
   */
  snapshot() {
    return {
      lastError: this.lastError || '',
      settings: this.settings,
      storage: this.storageStatus(),
      status: this.engine.status(),
      entries: this.engine.store.page().entries,
      peers: this.engine.peerList(),
      members: this.engine.membersOverview(),
      chat: this.engine.chat(),
      activity: this.engine.activity(),
      metrics: this.engine.metrics.snapshot(),
      topology: this.engine.topology(),
      bootstrapStatus: this.bootstrap.status(),
      bootstrapRoster: this.bootstrap.roster(),
    };
  }

  /** Ends a running restore before its engine stops, and waits for its last write. */
  async endRestore() {
    if (!this.restoreJob) return;
    this.restoreJob.cancel();
    await this.restoreJob.written;
  }

  async shutdown() {
    await this.endRestore();
    await this.guard(() => this.engine.stop());
    await this.guard(() => this.bootstrap.stop());
  }
}

module.exports = { Runtime };
