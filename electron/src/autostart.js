'use strict';

const fs = require('node:fs');
const os = require('node:os');
const path = require('node:path');

/*
 * Starting with the desktop session. macOS and Windows have a list that Electron can
 * change; on Linux it is a file in the autostart folder, which every desktop reads.
 */

/** Tells the app that nobody asked for its window. */
const HIDDEN = '--hidden';
const MARK = 'X-Rezoagwe-Autostart=true';

/** An argument in a desktop entry's Exec line, which is quoted once for the line and once for the file. */
const quoted = (arg) => `"${arg.replace(/["`$\\]/g, '\\$&').replace(/\\/g, '\\\\').replace(/%/g, '%%')}"`;

const entryPath = (env = process.env, home = os.homedir()) => path.join(env.XDG_CONFIG_HOME || path.join(home, '.config'), 'autostart', 'rezoagwe-desktop.desktop');

const desktopEntry = (command) => `${[
  '[Desktop Entry]', 'Type=Application', 'Name=Rezoagwe', 'Comment=Join a rezoagwe cluster in the background',
  `Exec=${command.map(quoted).join(' ')}`, 'Terminal=false', 'X-GNOME-Autostart-enabled=true', MARK,
].join('\n')}\n`;

/** How to start this very app: an AppImage runs from a mount that is gone by then, and a checkout needs its folder. */
function ownCommand(app, env = process.env) {
  return [env.APPIMAGE || process.execPath, ...(app.isPackaged ? [] : [app.getAppPath()]), HIDDEN];
}

/** Has the app start at login, or not any more. Throws when that cannot be done. */
function setAutoStart(enabled, { app, platform = process.platform, env = process.env, home } = {}) {
  const command = ownCommand(app, env);
  if (platform !== 'linux') {
    app.setLoginItemSettings({ openAtLogin: enabled, openAsHidden: true, path: command[0], args: command.slice(1) });
    return;
  }
  const file = entryPath(env, home);
  let held = null;
  try {
    held = fs.readFileSync(file, 'utf8');
  } catch (e) {
    if (e.code !== 'ENOENT') throw e;
  }
  if (!enabled) {
    if (held !== null && held.includes(MARK)) fs.unlinkSync(file); // any other is somebody's own
    return;
  }
  const entry = desktopEntry(command);
  if (held === entry) return;
  if (held !== null && !held.includes(MARK)) throw new Error(`${file} is there already and was not made by this app`);
  fs.mkdirSync(path.dirname(file), { recursive: true });
  fs.writeFileSync(file, entry);
}

/** Whether this start is one of those. */
const startedHidden = (app, argv = process.argv) => argv.includes(HIDDEN)
  || (process.platform === 'darwin' && !!app.getLoginItemSettings().wasOpenedAtLogin);

module.exports = { setAutoStart, startedHidden, entryPath, HIDDEN };
