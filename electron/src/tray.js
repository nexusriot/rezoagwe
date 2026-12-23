'use strict';

/**
 * Tray mode: closing the window hides it and leaves the node running, with an
 * icon to bring it back or quit for real.
 *
 * Off by default. A desktop with no tray (GNOME without an extension) accepts
 * the icon without an error and shows nothing, so nobody should meet a window
 * that vanishes on close without having asked for it. Launching the app again
 * brings the window back in every case.
 */
class TrayMode {
  /** electron is { Tray, Menu, nativeImage }; actions are { show, startNode, stopNode, quit }. */
  constructor(electron, actions) {
    this.electron = electron;
    this.actions = actions;
    this.tray = null;
    this.shown = '';
  }

  /** Shows or removes the icon. Throws when this desktop refuses one, leaving tray mode off. */
  setEnabled(enabled) {
    if (enabled === !!this.tray) return;
    if (!enabled) {
      this.tray.destroy();
      this.tray = null;
      return;
    }
    const { Tray, nativeImage } = this.electron;
    this.tray = new Tray(nativeImage.createFromBitmap(iconPixels(ICON_SIZE), { width: ICON_SIZE, height: ICON_SIZE }));
    this.tray.on('click', this.actions.show);
    this.shown = '';
    this.update({ running: false, peers: 0 });
  }

  /** Whether closing the window should hide it rather than end the app. */
  hidesOnClose(quitting) {
    return !!this.tray && !quitting;
  }

  /** Follows the node's status. The menu is replaced only when it would read differently. */
  update({ running, peers }) {
    if (!this.tray) return;
    const label = running ? `running, ${peers} peer${peers === 1 ? '' : 's'}` : 'stopped';
    if (label === this.shown) return;
    this.shown = label;
    this.tray.setToolTip(`Rezoagwe — ${label}`);
    this.tray.setContextMenu(this.electron.Menu.buildFromTemplate([
      { label: `Node ${label}`, enabled: false },
      { type: 'separator' },
      { label: 'Show window', click: this.actions.show },
      running
        ? { label: 'Stop node', click: this.actions.stopNode }
        : { label: 'Start node', click: this.actions.startNode },
      { type: 'separator' },
      { label: 'Quit', click: this.actions.quit },
    ]));
  }
}

const ICON_SIZE = 32;

/**
 * The app icon at tray size, as the BGRA pixels nativeImage takes: this node
 * with peers around it. Drawn here because the packaged app ships no image; the
 * launcher icon is generated at build time by scripts/make-icon.mjs.
 */
function iconPixels(size) {
  const out = Buffer.alloc(size * size * 4);
  const disc = (cx, cy, r, [red, green, blue]) => {
    for (let y = 0; y < size; y++) {
      for (let x = 0; x < size; x++) {
        if (Math.hypot(x + 0.5 - cx * size, y + 0.5 - cy * size) <= r * size) {
          out.set([blue, green, red, 255], (y * size + x) * 4);
        }
      }
    }
  };
  disc(0.5, 0.5, 0.2, [0, 179, 126]);
  disc(0.5, 0.14, 0.12, [79, 195, 247]);
  disc(0.16, 0.76, 0.12, [255, 176, 32]);
  disc(0.84, 0.76, 0.12, [129, 199, 132]);
  return out;
}

module.exports = { TrayMode, iconPixels, ICON_SIZE };
