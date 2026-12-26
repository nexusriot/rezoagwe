'use strict';

const {
  app, BrowserWindow, ipcMain, Menu, shell, clipboard, dialog, Tray, nativeImage, safeStorage, Notification,
} = require('electron');
const path = require('node:path');
const fs = require('node:fs');

const { Runtime } = require('./core/runtime');
const restorePlans = new (require('./core/restore').RestorePlans)();
const { healthChecks, asReport } = require('./core/diagnostics');
const { StoreRefusal } = require('./core/refusal');
const { importMessage } = require('./core/settings');
const { systemSecrets } = require('./core/secrets');
const { Vault, Kind: FileKind, openBackup } = require('./core/vault');
const { version, versionZero } = require('./proto/wire');
const { isBinary, describeValue } = require('./proto/value');
const files = require('./core/files');
const { confirm } = require('./core/confirm');
const { TrayMode } = require('./tray');
const { Notices } = require('./core/notices');
const { setAutoStart, startedHidden } = require('./autostart');

let runtime;
let win;
let quitting = false;

const trayMode = new TrayMode({ Tray, Menu, nativeImage }, {
  show: () => showWindow(),
  startNode: () => runtime.startNode(),
  stopNode: () => runtime.stopNode(),
  quit: () => app.quit(),
});

function applyTrayMode() {
  try {
    trayMode.setEnabled(runtime.settings.closeToTray);
    trayMode.update(runtime.engine.status());
  } catch (e) {
    send('toast', { kind: 'warn', text: `This desktop has no tray (${e.message}); closing the window will quit` });
  }
}

/** Notifications on the screen, by group: a new one takes the place of the last. */
const shownNotices = new Map();

const notices = new Notices({
  settings: () => runtime.settings,
  watching: () => !!win && !win.isDestroyed() && win.isFocused(),
  show: ({ group, title, body, screen }) => {
    if (!Notification.isSupported()) return;
    if (shownNotices.has(group)) shownNotices.get(group).close();
    const n = new Notification({ title, body });
    // Held on to, or it could be collected before it is clicked.
    shownNotices.set(group, n);
    n.on('click', () => {
      showWindow();
      if (win.webContents.isLoading()) win.webContents.once('did-finish-load', () => send('app:show', screen));
      else send('app:show', screen);
    });
    n.on('close', () => { if (shownNotices.get(group) === n) shownNotices.delete(group); });
    n.show();
  },
});

function applyAutoStart() {
  try {
    setAutoStart(runtime.settings.startAtLogin, { app });
  } catch (e) {
    send('toast', { kind: 'warn', text: `Starting at login could not be changed: ${e.message}` });
  }
}

/** Brings the window back, whether it was hidden, minimised or closed. */
function showWindow() {
  if (!win || win.isDestroyed()) {
    createWindow();
    return;
  }
  if (win.isMinimized()) win.restore();
  win.show();
  win.focus();
}

function send(channel, payload) {
  if (win && !win.isDestroyed()) win.webContents.send(channel, payload);
}

function createWindow() {
  const ws = runtime.settings.windowState;
  win = new BrowserWindow({
    width: ws.width || 1280,
    height: ws.height || 860,
    ...(Number.isInteger(ws.x) && Number.isInteger(ws.y) ? { x: ws.x, y: ws.y } : {}),
    minWidth: 860,
    minHeight: 560,
    title: 'Rezoagwe',
    backgroundColor: '#0b1015',
    webPreferences: {
      preload: path.join(__dirname, 'preload.js'),
      contextIsolation: true,
      nodeIntegration: false,
      // The preload needs only contextBridge and ipcRenderer, both available to a
      // sandboxed preload, so there is nothing to gain from leaving the renderer
      // un-sandboxed.
      sandbox: true,
      webviewTag: false,
      spellcheck: false,
    },
  });
  if (ws.maximized) win.maximize();

  // The renderer is one local page whose only outward links go through
  // shell.openExternal. Anything else is a bug or an injection, so refuse it.
  win.webContents.setWindowOpenHandler(({ url }) => {
    if (/^https?:\/\//i.test(url)) shell.openExternal(url);
    return { action: 'deny' };
  });
  win.webContents.on('will-navigate', (event, url) => {
    if (url !== win.webContents.getURL()) event.preventDefault();
  });

  win.loadFile(path.join(__dirname, '..', 'renderer', 'index.html'));
  if (process.argv.includes('--dev')) win.webContents.openDevTools({ mode: 'detach' });
  if (process.argv.includes('--selftest')) runSelfTest();
  const shots = process.argv.indexOf('--screenshot');
  if (shots >= 0) captureScreens(process.argv[shots + 1] || '.');

  // getNormalBounds reports the pre-maximise size, so restoring an un-maximised
  // window does not snap to full screen.
  win.on('close', (event) => {
    const bounds = win.getNormalBounds ? win.getNormalBounds() : win.getBounds();
    runtime.settingsStore.save({
      windowState: {
        width: bounds.width, height: bounds.height, x: bounds.x, y: bounds.y, maximized: win.isMaximized(),
      },
    });
    if (trayMode.hidesOnClose(quitting)) {
      event.preventDefault();
      win.hide();
    }
  });
}

function buildMenu() {
  const template = [
    {
      label: 'Node',
      submenu: [
        { label: 'Start node', click: () => runtime.startNode() },
        { label: 'Stop node', click: () => runtime.stopNode() },
        { type: 'separator' },
        { label: 'Start bootstrap', click: () => runtime.startBootstrap() },
        { label: 'Stop bootstrap', click: () => runtime.stopBootstrap() },
        { type: 'separator' },
        { role: 'quit' },
      ],
    },
    {
      label: 'Store',
      submenu: [
        { label: 'Export…', click: () => ask('export') },
        { label: 'Import (merge by version)…', click: () => ask('import') },
        { label: 'Import (seed as local writes)…', click: () => ask('seed') },
        { type: 'separator' },
        { label: 'Copy diagnostics report', click: () => copyReport() },
      ],
    },
    {
      label: 'View',
      submenu: [
        { role: 'reload' },
        { role: 'toggleDevTools' },
        { type: 'separator' },
        { role: 'resetZoom' },
        { role: 'zoomIn' },
        { role: 'zoomOut' },
        { type: 'separator' },
        { role: 'togglefullscreen' },
      ],
    },
    {
      label: 'Help',
      submenu: [
        {
          label: 'Protocol notes (DESIGN.md)',
          click: () => shell.openExternal('https://github.com/nexusriot/rezoagwe/blob/main/DESIGN.md'),
        },
      ],
    },
  ];
  Menu.setApplicationMenu(Menu.buildFromTemplate(template));
}

/** The window asks for the password, so a menu item has it carry out the whole thing. */
function ask(what) {
  showWindow();
  send('store:ask', what);
}

/** The backup chosen last, while its password is being asked for. */
let pendingBackup = '';

/** Picks and reads a backup: { text }, { needsPassword, wrong }, or null when cancelled. */
async function readBackup(title, password) {
  if (password === undefined || !pendingBackup) {
    const { canceled, filePaths } = await dialog.showOpenDialog(win, {
      title, properties: ['openFile'], filters: [{ name: 'JSON', extensions: ['json'] }],
    });
    if (canceled || !filePaths.length) return null;
    [pendingBackup] = filePaths;
  }
  if (fs.statSync(pendingBackup).size > 64 * 1024 * 1024) throw new Error('Backup exceeds 64 MiB; split the backup for larger exports');
  const result = openBackup(fs.readFileSync(pendingBackup), password, runtime.settingsStore.storageKey);
  if (!result.needsPassword) pendingBackup = '';
  return result;
}

async function exportStore(password) {
  const { canceled, filePath } = await dialog.showSaveDialog(win, {
    title: 'Export the store',
    defaultPath: `rezoagwe-${runtime.settings.cluster}-${Date.now()}.json`,
    filters: [{ name: 'JSON', extensions: ['json'] }],
  });
  if (canceled || !filePath) return;
  try {
    fs.writeFileSync(filePath, new Vault(password || '').seal(FileKind.EXPORT, Buffer.from(runtime.engine.export())), { mode: 0o600 });
    send('toast', { kind: 'ok', text: `Exported to ${filePath}${password ? ', encrypted' : ''}` });
  } catch (e) {
    send('toast', { kind: 'error', text: `Export failed: ${e.message}` });
  }
}

async function importStore(asLocalWrites, password) {
  try {
    const backup = await readBackup(asLocalWrites ? 'Seed the store from a file' : 'Merge a file into the store', password);
    if (!backup || backup.needsPassword) return backup;
    const { text } = backup;
    // Under withProfile, so a cluster switch cannot retire the engine halfway.
    const result = await runtime.withProfile((engine) => engine.importEntries(text, asLocalWrites));
    send('toast', {
      kind: result.refused > 0 ? 'warn' : 'ok',
      text: importMessage(result.applied, JSON.parse(text).cluster, runtime.settings.cluster, result),
    });
  } catch (e) {
    send('toast', { kind: 'error', text: `Import failed: ${e.message}` });
  }
  return null;
}

function copyReport() {
  clipboard.writeText(asReport(runtime.engine.diagnostics(), Date.now()));
  send('toast', { kind: 'ok', text: 'Diagnostics copied to the clipboard' });
}

function registerIpc() {
  const handle = (channel, fn) => ipcMain.handle(channel, (_event, ...args) => fn(...args));

  handle('app:snapshot', () => ({ ...runtime.snapshot(), version: app.getVersion() }));
  handle('app:settings', () => runtime.settings);
  handle('app:previewCluster', (cluster) => runtime.previewCluster(cluster));
  handle('app:previewLimits', (partial) => runtime.previewLimits(partial));
  handle('app:applySettings', async (partial) => {
    const applied = await runtime.applySettings(partial);
    applyTrayMode();
    applyAutoStart();
    return applied;
  });

  handle('node:start', () => runtime.startNode());
  handle('node:stop', () => runtime.stopNode());
  handle('node:submit', (text) => runtime.engine.submit(text).then(() => ({ ok: true })));
  handle('node:history', (key) => runtime.engine.history(key).map((h) => ({
    version: h.version, value: h.private === 'locked' ? '(private: this node is not one of its readers)' : describeValue(h.value), deleted: h.deleted, local: h.local, at: h.at,
    writer: runtime.engine.writerName(h.version.node),
  })));

  handle('kv:signature', (key) => runtime.engine.signature(key));
  handle('node:chatPage', (req) => runtime.engine.chatPage(req || {}));
  handle('kv:list', (req) => runtime.engine.store.pageAfter(req || {}));
  handle('kv:get', (key) => {
    const e = runtime.engine.store.entry(key);
    return e && isBinary(e.value) ? { ...e, value: describeValue(e.value), binary: true } : e;
  });
  // With copies, the answer also says whether that many other nodes saved it.
  const writeKey = async ({ key, value, ttlSeconds, guard, expect, copies }) => {
    // A guarded write is a compare-and-swap against the version the form was
    // opened with; a guard on a new key means "only if absent", which is the
    // zero version.
    //
    // A store refusal is not the same as a lost swap and must not be reported
    // as one: "a peer changed it" is the wrong thing to tell someone whose
    // value was simply too big, and for a while it was not reported at all.
    try {
      const { engine } = runtime;
      const expected = expect && !versionZero(expect) ? expect : version(0, '');
      const written = guard
        ? await engine.compareAndSet(key, value, ttlSeconds || 0, expected)
        : await engine.set(key, value, ttlSeconds || 0);
      if (guard && !written) return { ok: false, refused: true };
      return copies > 0 && written ? { ok: true, confirmation: await confirm(engine, written, { copies }) } : { ok: true };
    } catch (e) {
      if (e instanceof StoreRefusal) return { ok: false, rejected: true, reason: e.message };
      throw e;
    }
  };
  handle('kv:set', writeKey);
  handle('kv:confirm', ({ key, copies, synced }) => runtime.engine.confirmKey(key, { copies: copies || 0, synced: !!synced }));

  let pickedFile = '';
  handle('kv:pickFile', async () => {
    const { canceled, filePaths } = await dialog.showOpenDialog(win, { title: 'Choose a file to store', properties: ['openFile'] });
    if (canceled || !filePaths.length) return null;
    [pickedFile] = filePaths;
    return files.describeFile(pickedFile);
  });
  handle('kv:setFile', async ({ large, ...req }) => {
    let value;
    try {
      if (!pickedFile) throw new Error('no file is chosen');
      value = files.readValue(pickedFile, { large });
    } catch (e) {
      return { ok: false, rejected: true, reason: e.message };
    }
    return writeKey({ ...req, value });
  });
  handle('kv:saveFile', async (key) => {
    const { canceled, filePath } = await dialog.showSaveDialog(win, { title: 'Save the value', defaultPath: files.fileNameFor(key) });
    if (canceled || !filePath) return null;
    const e = runtime.engine.store.entry(key); // as it is once the dialog closes
    if (!e) throw new Error('This key was deleted meanwhile');
    if (e.private === 'locked') throw new Error('This value is private, and this node is not one of its readers');
    files.writeValue(filePath, e.value);
    return filePath;
  });

  handle('kv:operate', async ({ key, op, arg, field }) => {
    const { engine } = runtime;
    try {
      if (op === 'add') await engine.addElement(key, arg);
      else if (op === 'remove') await engine.removeElement(key, arg);
      else if (op === 'hset') await engine.setField(key, field, arg);
      else if (op === 'hdel') await engine.removeField(key, field);
      else await engine.increment(key, arg);
      return { ok: true };
    } catch (e) {
      if (e instanceof StoreRefusal || e instanceof RangeError) return { ok: false, rejected: true, reason: e.message };
      throw e;
    }
  });

  handle('kv:delete', async ({ key, guard, expect }) => {
    try {
      if (!guard) {
        await runtime.engine.delete(key);
        return { ok: true };
      }
      const removed = await runtime.engine.compareAndDelete(key, expect || version(0, ''));
      return removed ? { ok: true } : { ok: false, refused: true };
    } catch (e) {
      if (e instanceof StoreRefusal) return { ok: false, rejected: true, reason: e.message };
      throw e;
    }
  });

  handle('peer:sync', (addr) => runtime.engine.requestStateFrom(addr).then(() => ({ ok: true })));
  handle('peer:add', (addr) => ({ ok: runtime.engine.addPeer(addr) }));
  handle('peer:forget', (addr) => ({ ok: runtime.engine.forgetPeer(addr) }));
  handle('peer:gossip', (addr) => runtime.engine.gossipTo(addr).then(() => ({ ok: true })));

  handle('member:set', async (member, role) => ({ ...(await runtime.engine.setMember(member, role)) }));
  handle('member:remove', async (member, changeKey) => ({ ...(await runtime.engine.removeMember(member, !!changeKey)) }));
  handle('member:invite', ({ role, seconds, addr } = {}) => runtime.engine.invite({
    role: String(role || ''), seconds: Number(seconds) || 0, addrs: String(addr || '').split(',').map((a) => a.trim()).filter(Boolean),
  }));
  handle('member:uninvite', (id) => runtime.engine.cancelInvite(String(id)));
  handle('member:changeKey', () => runtime.engine.changeKey());
  handle('member:previewJoin', (code) => runtime.previewInvitation(code));
  handle('member:join', (code) => runtime.useInvitation(code));
  handle('member:rule', (prefix, writers, off) => runtime.engine.setRule(String(prefix), Array.isArray(writers) ? writers.map(String) : [], !!off)
    .then(({ adopted }) => ({ adopted })));
  handle('member:readers', (prefix, readers, off) => runtime.engine.setReaders(String(prefix), Array.isArray(readers) ? readers.map(String) : [], !!off)
    .then(({ rule, ...report }) => report));
  handle('member:vouch', () => runtime.engine.vouch());
  handle('member:copyId', () => {
    clipboard.writeText(runtime.engine.members.self.member);
    return { ok: true };
  });

  handle('bootstrap:start', () => runtime.startBootstrap());
  handle('bootstrap:stop', () => runtime.stopBootstrap());

  handle('diag:snapshot', () => {
    // The engine knows it is not running; only the runtime knows whether that
    // is because nobody started it or because starting it failed.
    const d = { ...runtime.engine.diagnostics(), lastError: runtime.lastError || '' };
    return { diagnostics: d, checks: healthChecks(d, Date.now()), bootstrap: runtime.bootstrap.status() };
  });
  handle('diag:consistency', () => runtime.engine.checkConsistency());
  handle('diag:copyReport', () => {
    copyReport();
    return { ok: true };
  });

  handle('store:export', (password) => exportStore(password).then(() => ({ ok: true })));
  handle('restore:open', async (options, password) => {
    const backup = await readBackup('Preview backup restore', password);
    if (!backup || backup.needsPassword) return backup;
    return restorePlans.preview(runtime.engine, JSON.parse(backup.text), options || {});
  });
  handle('restore:page', (id,offset)=>restorePlans.page(runtime.engine,id,offset));
  handle('restore:detail',(id,key)=>restorePlans.detail(runtime.engine,id,key));
  handle('restore:start', async (id, keys) => (await runtime.startRestore(restorePlans, id, keys)).view());
  handle('restore:latest', () => {
    const job = restorePlans.latest(runtime.engine);
    return job && job.view();
  });
  handle('restore:job', (id, page) => restorePlans.job(runtime.engine, id).view(page || {}));
  handle('restore:cancel', (id) => {
    const job = restorePlans.job(runtime.engine, id);
    job.cancel();
    return job.view();
  });
  handle('restore:save', async (id) => {
    const results = restorePlans.job(runtime.engine, id).results();
    const { canceled, filePath } = await dialog.showSaveDialog(win, {
      title: 'Save restore results', defaultPath: `rezoagwe-restore-${id.slice(0, 8)}.json`,
      filters: [{ name: 'JSON', extensions: ['json'] }],
    });
    if (canceled || !filePath) return null;
    // Key names can be sensitive too, so a new file is private.
    fs.writeFileSync(filePath, `${JSON.stringify(results, null, 2)}\n`, { mode: 0o600 });
    return filePath;
  });
  handle('store:import', (asLocalWrites, password) => importStore(asLocalWrites, password));

  handle('storage:status', () => runtime.storageStatus());
  handle('storage:unlock', (key) => runtime.unlock(key));
  handle('storage:setAside', () => runtime.setAsideLocked());
  handle('storage:copyKey', () => {
    const key = runtime.settingsStore.storageKey;
    if (key) clipboard.writeText(key);
    return { ok: !!key };
  });
}

function forwardEvents() {
  for (const event of ['entries', 'peers', 'chat', 'activity', 'status', 'metrics', 'topology', 'members']) {
    runtime.on(event, (payload) => send(`node:${event}`, payload));
  }
  runtime.on('notice', (n) => notices.take(n));
  runtime.on('settings', (payload) => send('app:settings', payload));
  runtime.on('bootstrap-roster', (payload) => send('bootstrap:roster', payload));
  runtime.on('bootstrap-status', (payload) => send('bootstrap:status', payload));
  runtime.on('error-message', (text) => send('toast', { kind: 'error', text }));
  runtime.on('warning', (text) => send('toast', { kind: 'warn', text }));
}

// One instance per profile. A second launch used to start a second engine on
// the same profile: it bound the same UDP port and took every datagram, ran
// the same node id with an independent clock (equal versions holding different
// values — a permanent split), and renamed the same state file. The lock is
// held per userData directory, so --user-data-dir still allows separate runs.
const primaryInstance = app.requestSingleInstanceLock();
if (!primaryInstance) {
  app.quit();
} else {
  app.on('second-instance', () => {
    if (runtime) showWindow();
  });
}

app.whenReady().then(async () => {
  if (!primaryInstance) return;
  runtime = new Runtime(app.getPath('userData'), { secrets: systemSecrets(safeStorage) });
  registerIpc();
  forwardEvents();
  buildMenu();
  const hidden = startedHidden(app);
  if (!hidden) createWindow();
  applyTrayMode();
  if (hidden && !runtime.settings.closeToTray) createWindow(); // or there would be nothing to see of it
  if (runtime.settings.startAtLogin) applyAutoStart(); // the app may have moved
  runtime.on('status', (status) => trayMode.update(status));

  const s = runtime.settings;
  if (s.autoStartBootstrap) await runtime.startBootstrap();
  if (s.autoStartNode) await runtime.startNode();
}).catch((e) => {
  // An exception here (a corrupt profile file, say) used to be an unhandled
  // rejection: no window, no message, a process that just sat there.
  console.error('startup failed:', e);
  dialog.showErrorBox('Rezoagwe could not start', String(e && e.stack || e));
  app.exit(1);
});

app.on('window-all-closed', () => {
  if (process.platform !== 'darwin') app.quit();
});

app.on('activate', () => {
  if (runtime) showWindow();
});

// Ctrl+C and a normal quit both have to reach stop(), or peers wait out the
// eviction timeout instead of being told this node left.
app.on('before-quit', (event) => {
  if (quitting || !runtime) return;
  quitting = true;
  event.preventDefault();
  runtime.shutdown().finally(() => app.exit(0));
});

for (const signal of ['SIGINT', 'SIGTERM']) {
  process.on(signal, () => app.quit());
}

/**
 * `electron . --selftest` boots the real window, drives the renderer through
 * every screen, and exits non-zero on anything it cannot prove.
 *
 * It catches what unit tests structurally cannot: a preload broken by a sandbox
 * change, a CSP that blocks the scripts, a renderer that throws before its first
 * paint, a graph that draws nothing.
 */
function runSelfTest() {
  const finish = (ok, report) => {
    console.log((ok ? 'SELFTEST PASS ' : 'SELFTEST FAIL ') + JSON.stringify(report, null, 2));
    app.exit(ok ? 0 : 1);
  };
  const timeout = setTimeout(() => finish(false, { error: 'renderer did not report within 40s' }), 40_000);

  win.webContents.once('did-finish-load', async () => {
    // The first paint is async (boot awaits the snapshot), so give it a moment.
    await new Promise((r) => setTimeout(r, 1500));
    try {
      // Prove the engine really replicates before asking the UI about it: a
      // green screen over a dead node is the failure this is here to catch.
      await runtime.engine.set('selftest-key', 'selftest-value', 0);
      await new Promise((r) => setTimeout(r, 300));

      const raw = await win.webContents.executeJavaScript(`(async () => {
        const r = { errors: window.__errors || [] };
        r.bridge = typeof window.rezoagwe;
        r.bridgeGroups = window.rezoagwe ? Object.keys(window.rezoagwe).length : 0;
        r.status = document.querySelector('#status-addr') ? document.querySelector('#status-addr').textContent : null;
        // Element.append renders a null child as the word "null"; a conditional
        // chip that is not showing must leave nothing behind, not print itself.
        const textOf = (sel) => (document.querySelector(sel) || {}).textContent || '';
        r.strayNullText = ['#status-chips', '#topbar'].filter((sel) => /\bnull\b/.test(textOf(sel)));
        const visit = async (name) => {
          window.__test.show(name);
          await new Promise((res) => setTimeout(res, 250));
          const view = document.querySelector('#pane-main .pane-body');
          return view ? view.childElementCount : 0;
        };
        r.panes = {};
        for (const name of ['keys', 'chat', 'peers', 'graph', 'activity', 'diag', 'bootstrap', 'settings']) {
          r.panes[name] = await visit(name);
        }
        window.__test.show('keys');
        await new Promise((res) => setTimeout(res, 250));
        r.keyRows = document.querySelectorAll('#pane-main .kv-row').length;
        r.selftestKeyOnScreen = [...document.querySelectorAll('#pane-main .kv-key')]
          .some((el) => el.textContent === 'selftest-key');

        window.__test.show('graph');
        await new Promise((res) => setTimeout(res, 350));
        const svg = document.querySelector('#pane-main svg.graph');
        r.graphNodes = svg ? svg.querySelectorAll('.graph-node').length : 0;
        r.graphDrawn = !!svg;

        window.__test.show('diag');
        await new Promise((res) => setTimeout(res, 600));
        r.checkRows = document.querySelectorAll('#pane-main .check').length;

        // The split view is the layout claim worth checking: two panes, two
        // different screens, and a working collapse back to one.
        window.__test.setSplit(true);
        await new Promise((res) => setTimeout(res, 300));
        r.splitPanes = document.querySelectorAll('.pane').length;
        r.splitDistinct = document.querySelector('#pane-main').dataset.screen
          !== document.querySelector('#pane-side') ?.dataset.screen;
        window.__test.setSplit(false);
        await new Promise((res) => setTimeout(res, 200));
        r.collapsedPanes = document.querySelectorAll('.pane').length;

        window.__test.show('chat');
        await new Promise((res) => setTimeout(res, 200));
        await window.__test.submit('/help');
        await new Promise((res) => setTimeout(res, 400));
        r.chatLines = document.querySelectorAll('#pane-main .chat-line').length;
        r.helpEchoed = [...document.querySelectorAll('#pane-main .chat-line')]
          .some((el) => el.textContent.includes('/nick'));
        return r;
      })()`);

      // Exercise the large-key workflow through the real renderer and IPC.
      for (let i=0;i<201;i++) runtime.engine.store.write(`verify-${String(i).padStart(3,'0')}`, 'x'.repeat(2000));
      runtime.engine.publishEntries();
      raw.browsing = await win.webContents.executeJavaScript(`(async () => {
        window.__test.show('keys');
        await new Promise(r=>setTimeout(r,200));
        const filter=document.querySelector('#pane-main .toolbar input');
        filter.value='verify-';filter.dispatchEvent(new Event('input',{bubbles:true}));
        await new Promise(r=>setTimeout(r,350));
        const rows=document.querySelectorAll('#pane-main .kv-row').length;
        [...document.querySelectorAll('#pane-main .kv-row button')].find(b=>b.textContent==='Edit').click();
        await new Promise(r=>setTimeout(r,150));
        const fullLength=document.querySelector('#modal-root textarea').value.length;
        [...document.querySelectorAll('#modal-root button')].find(b=>b.textContent==='Cancel').click();
        [...document.querySelectorAll('#pane-main button')].find(b=>b.textContent==='Next').click();
        await new Promise(r=>setTimeout(r,200));
        return {rows,fullLength,lastPage:document.querySelector('#pane-main .kv-key')?.textContent};
      })()`);
      runtime.engine.store.remove('verify-200');runtime.engine.publishEntries();
      raw.pageAfterDelete = await win.webContents.executeJavaScript(`(async () => {
        await new Promise(r=>setTimeout(r,250));
        const key=document.querySelector('#pane-main .kv-key')?.textContent;
        [...document.querySelectorAll('#pane-main .kv-row button')].find(b=>b.textContent==='Delete').click();
        return key;
      })()`);
      runtime.engine.store.write('verify-000','peer-newer');runtime.engine.publishEntries();
      raw.deleteRefusal = await win.webContents.executeJavaScript(`(async () => {
        [...document.querySelectorAll('#modal-root button')].find(b=>b.textContent==='Delete').click();
        await new Promise(r=>setTimeout(r,250));
        return document.querySelector('#pane-main .notice')?.textContent;
      })()`);
      const problems = [];
      if(raw.browsing.rows>30 || raw.browsing.rows<1)problems.push('key rows are not virtualized');
      if(raw.browsing.fullLength!==2000)problems.push('Edit did not fetch the full value');
      if(raw.browsing.lastPage!=='verify-200'||raw.pageAfterDelete!=='verify-000')problems.push('key page recovery failed');
      if(!raw.deleteRefusal?.includes('Delete refused')||runtime.engine.store.get('verify-000')!=='peer-newer')problems.push('guarded delete lost a concurrent write or hid the refusal');
      if (raw.bridge !== 'object') problems.push('preload bridge missing');
      if (!raw.status) problems.push('status header did not render');
      for (const [name, count] of Object.entries(raw.panes)) {
        if (count === 0) problems.push(`${name} pane rendered nothing`);
      }
      if (!raw.selftestKeyOnScreen) problems.push('a written key did not reach the keys pane');
      if (!raw.graphDrawn || raw.graphNodes < 1) problems.push('cluster graph drew no nodes');
      if (raw.checkRows < 1) problems.push('diagnostics produced no health checks');
      if (raw.splitPanes !== 2) problems.push(`split view showed ${raw.splitPanes} panes, expected 2`);
      if (!raw.splitDistinct) problems.push('both panes showed the same screen');
      if (raw.collapsedPanes !== 1) problems.push('collapsing the split did not return to one pane');
      if (!raw.helpEchoed) problems.push('/help produced no command list');
      if (raw.strayNullText && raw.strayNullText.length) {
        problems.push(`the word "null" is on screen in ${raw.strayNullText.join(', ')}`);
      }
      if (raw.errors.length) problems.push(`renderer errors: ${raw.errors.join(' | ')}`);

      clearTimeout(timeout);
      finish(problems.length === 0, { ...raw, problems });
    } catch (e) {
      clearTimeout(timeout);
      finish(false, { error: e.message });
    }
  });
}

/**
 * `electron . --screenshot <dir>` walks every screen and writes a PNG of each.
 *
 * capturePage renders through the window's own compositor, so it works on a
 * machine whose screen is locked or has no desktop at all — which is the only
 * way a change to this UI can be looked at from a terminal.
 */
function captureScreens(dir) {
  const { SCREENS } = require('../renderer/shared');
  win.webContents.once('did-finish-load', async () => {
    await new Promise((r) => setTimeout(r, 1500));
    fs.mkdirSync(dir, { recursive: true });
    const written = [];
    try {
      // Something to look at: an empty store makes for a screenshot that proves
      // only that the page painted.
      await runtime.engine.set('colour', 'blue');
      await runtime.engine.set('session/token', 'abc123', 3600);
      await runtime.engine.set('leader', 'node-a');
      await runtime.engine.submit('/help');
      await new Promise((r) => setTimeout(r, 400));

      for (const screen of SCREENS) {
        await win.webContents.executeJavaScript(`window.__test.show(${JSON.stringify(screen.id)})`);
        await new Promise((r) => setTimeout(r, screen.id === 'diag' ? 2400 : 700));
        const image = await win.webContents.capturePage();
        const file = path.join(dir, `${screen.id}.png`);
        fs.writeFileSync(file, image.toPNG());
        written.push(file);
      }
      await win.webContents.executeJavaScript('window.__test.setSplit(true)');
      await new Promise((r) => setTimeout(r, 900));
      const split = path.join(dir, 'split.png');
      fs.writeFileSync(split, (await win.webContents.capturePage()).toPNG());
      written.push(split);
      console.log(`SHOTS ${written.length}\n${written.join('\n')}`);
      app.exit(0);
    } catch (e) {
      console.error('screenshot failed:', e.message);
      app.exit(1);
    }
  });
}
