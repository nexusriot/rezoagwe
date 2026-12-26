'use strict';
const fs = require('node:fs');
const path = require('node:path');
const { createHash } = require('node:crypto');
const { Vault, Kind, isSealed } = require('./vault');

// Only cluster names select profiles. Key rotation within a cluster keeps identity.
function profileDir(dataDir, cluster) {
  return path.join(dataDir, 'profiles', createHash('sha256').update(cluster, 'utf8').digest('hex'));
}
function initializeProfiles(dataDir, cluster) {
  fs.mkdirSync(dataDir, { recursive: true });
  const marker = path.join(dataDir, 'legacy-profile.json');
  if (!fs.existsSync(marker)) fs.writeFileSync(marker, JSON.stringify({ cluster }), { flag: 'wx' });
  const owner = JSON.parse(fs.readFileSync(marker, 'utf8')).cluster;
  const dir = profileDir(dataDir, cluster);
  fs.mkdirSync(dir, { recursive: true });
  const migrated = path.join(dir, 'legacy-migrated');
  if (owner === cluster && !fs.existsSync(migrated)) {
    for (const name of ['node.json', 'node.json.wal', 'bootstrap.json']) {
      const from = path.join(dataDir, name), to = path.join(dir, name);
      if (fs.existsSync(from) && !fs.existsSync(to)) fs.copyFileSync(from, to, fs.constants.COPYFILE_EXCL);
    }
  }
  fs.writeFileSync(migrated, 'done');
  return dir;
}
function previewProfile(dataDir, from, destination, currentEntries, vault = new Vault()) {
  const file = path.join(profileDir(dataDir, destination), 'node.json');
  let stored = null;
  let locked = false;
  if (fs.existsSync(file)) {
    try {
      stored = JSON.parse(vault.open(Kind.STATE, fs.readFileSync(file)).plain.toString('utf8'));
    } catch {
      locked = true; // or damaged; loading it says which
    }
  }
  return { from, destination, currentEntries, destinationEntries: locked || fs.existsSync(file+'.wal') ? null : Object.keys(stored?.entries || {}).length,
    existing: !!stored || locked, policy: 'Keep source data and identity in its profile. Load the destination profile, or start a new identity. No data is copied; use Export and Import explicitly to migrate.' };
}

/** Whether a file has something in it that is not encrypted, as a whole or line by line. */
function isPlain(file) {
  try {
    if (!fs.statSync(file).isFile()) return false;
    const fd = fs.openSync(file, 'r');
    try {
      const head = Buffer.alloc(12);
      const n = fs.readSync(fd, head, 0, head.length, 0);
      return n > 0 && !isSealed(head.subarray(0, n)) && !head.toString('latin1').startsWith('UlpHV0VOQz'); // magic, in base64
    } finally {
      fs.closeSync(fd);
    }
  } catch {
    return false;
  }
}

/** Files nothing uses any more that anybody can still read: see Go's PlainLeftovers. */
function plainLeftovers(stateFile) {
  const dir = path.dirname(stateFile);
  const name = path.basename(stateFile);
  const root = path.dirname(path.dirname(dir));
  let names = [];
  try { names = fs.readdirSync(dir); } catch { /* nothing there */ }
  const found = names.filter((n) => n.startsWith(`${name}.corrupt-`) || n.startsWith(`${name}.members.corrupt-`) || n.startsWith(`${name}.chat.corrupt-`)).map((n) => path.join(dir, n));
  if (path.basename(path.dirname(dir)) === 'profiles') {
    for (const n of ['node.json', 'node.json.wal', 'bootstrap.json']) found.push(path.join(root, n));
  }
  return found.filter(isPlain).sort();
}

/** Renames what could not be opened out of the way, and returns the new names. */
function setAsideLocked(dir, stamp = Date.now()) {
  const moved = [];
  for (const name of ['node.json', 'node.json.wal', 'node.json.writer', 'node.json.members', 'node.json.chat', 'bootstrap.json']) {
    const file = path.join(dir, name);
    if (!fs.existsSync(file)) continue;
    fs.renameSync(file, `${file}.locked-${stamp}`);
    moved.push(`${file}.locked-${stamp}`);
  }
  return moved;
}

module.exports = { profileDir, initializeProfiles, previewProfile, plainLeftovers, setAsideLocked };
