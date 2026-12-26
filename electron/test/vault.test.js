'use strict';

const test = require('node:test');
const assert = require('node:assert/strict');
const fs = require('node:fs');
const os = require('node:os');
const path = require('node:path');
const { Vault, LockedError, isSealed, openBackup, Kind } = require('../src/core/vault');
const { systemSecrets } = require('../src/core/secrets');
const { SettingsStore } = require('../src/core/settings');
const { Runtime } = require('../src/core/runtime');
const { healthChecks, asReport } = require('../src/core/diagnostics');

function temp(t) {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), 'rezoagwe-vault-'));
  t.after(() => fs.rmSync(dir, { recursive: true, force: true }));
  return dir;
}

/** A secret storage that can be locked. */
const keyring = () => ({
  locked: false,
  encrypt: (text) => Buffer.from(`!${text}`).reverse().toString('base64'),
  decrypt(sealed) {
    if (this.locked) throw new Error('locked');
    return Buffer.from(sealed, 'base64').reverse().toString().slice(1);
  },
});

/** Every file under dir that shows the test's data, encoded or not. */
function readable(dir) {
  return fs.readdirSync(dir, { recursive: true }).map((n) => path.join(dir, n)).filter((f) => fs.statSync(f).isFile()
    && fs.readFileSync(f, 'latin1').split('\n').some((l) => l.includes('visible') || Buffer.from(l, 'base64').includes('visible')));
}

const profileOf = (runtime) => path.dirname(runtime.engine.dataFile);
const settle = async (runtime) => { await runtime.engine.persister.flush(); await runtime.bootstrap.persister.flush(); };

test('files are sealed the way the Go programs do it', () => {
  const hex = (s) => Buffer.from(s, 'hex');
  for (const v of JSON.parse(fs.readFileSync(path.join(__dirname, '../../testdata/vault.json'), 'utf8'))) {
    const vault = new Vault(v.passphrase);
    const { plain, current } = vault.open(v.kind, hex(v.sealed));
    assert.equal(plain.toString('hex'), v.plain);
    assert.ok(current);
    // Having opened one, the vault goes on with its salt.
    assert.equal(vault.seal(v.kind, hex(v.plain), hex(v.nonce)).toString('hex'), v.sealed);
  }
});

test('a missing or wrong key is told from damage', () => {
  const sealed = new Vault('k').seal(Kind.STATE, 'data');
  const damaged = Buffer.from(sealed);
  damaged[damaged.length - 1] ^= 1;
  assert.throws(() => new Vault().open(Kind.STATE, sealed), LockedError);
  assert.throws(() => new Vault('x', ['y']).open(Kind.STATE, sealed), LockedError);
  for (const [kind, data] of [[Kind.STATE, damaged], [Kind.STATE, sealed.subarray(0, 40)], [Kind.ROSTER, sealed]]) {
    assert.throws(() => new Vault('k').open(kind, data), (e) => !(e instanceof LockedError) && /damaged/.test(e.message));
  }
  assert.equal(new Vault('new', ['k']).open(Kind.STATE, sealed).current, false);
});

test('a backup asks for its password, and a snapshot of this key does not', () => {
  const sealed = new Vault('pw').seal(Kind.EXPORT, '{}');
  assert.deepEqual(openBackup(sealed, undefined, 'own'), { needsPassword: true, wrong: false });
  assert.deepEqual(openBackup(sealed, 'no', 'own'), { needsPassword: true, wrong: true });
  assert.deepEqual(openBackup(sealed, 'pw', 'own'), { text: '{}' });
  assert.deepEqual(openBackup(sealed, undefined, 'pw'), { text: '{}' });
  assert.deepEqual(openBackup(Buffer.from('{}'), undefined, ''), { text: '{}' });
});

test('a secret storage with a password everybody knows is not one', () => {
  const storage = (backend, available = true) => ({
    isEncryptionAvailable: () => available, getSelectedStorageBackend: () => backend,
    encryptString: (s) => Buffer.from(s), decryptString: (b) => b.toString(),
  });
  assert.equal(systemSecrets(storage('basic_text'), 'linux'), null);
  assert.equal(systemSecrets(storage('gnome_libsecret', false), 'linux'), null);
  assert.equal(systemSecrets(null, 'linux'), null);
  const s = systemSecrets(storage('gnome_libsecret'), 'linux');
  assert.equal(s.decrypt(s.encrypt('ключ')), 'ключ');
});

test('keys move into the secret storage, and survive it being locked', (t) => {
  const file = path.join(temp(t), 'settings.json');
  const saved = () => fs.readFileSync(file, 'utf8');
  new SettingsStore(file).save({ psk: 'visible-psk', nick: 'me' });
  assert.match(saved(), /visible-psk/);

  const secrets = keyring();
  assert.equal(new SettingsStore(file, secrets).get().psk, 'visible-psk');
  assert.doesNotMatch(saved(), /visible-psk/);
  assert.equal(fs.statSync(file).mode & 0o777, 0o600);

  secrets.locked = true;
  const store = new SettingsStore(file, secrets);
  assert.ok(store.unreadable.has('psk'));
  store.save({ nick: 'other', psk: '' });
  secrets.locked = false;
  assert.ok(store.retry());
  assert.equal(store.get().psk, 'visible-psk', 'another change must not have dropped the key');
  assert.equal(new SettingsStore(file, secrets).get().nick, 'other');
});

for (const durability of ['snapshot', 'journal']) {
  test(`stored data is encrypted and decrypted again (${durability})`, async (t) => {
    const dir = temp(t);
    const secrets = keyring();
    let runtime = new Runtime(dir, { secrets });
    await runtime.applySettings({ durability, nick: 'n' });
    const id = runtime.engine.nodeId;
    runtime.engine.store.write('visible-key', 'visible');
    runtime.bootstrap.register('10.0.0.1:1', 'visible-nick');
    await settle(runtime);
    assert.ok(readable(dir).length >= 2);

    for (const [encryptStorage, restart] of [[true, false], [true, true], [false, false], [true, false], [false, true]]) {
      if (restart) {
        await runtime.shutdown();
        runtime = new Runtime(dir, { secrets });
      }
      await runtime.applySettings({ encryptStorage });
      await settle(runtime);
      assert.equal(readable(dir).length === 0, encryptStorage, `${encryptStorage}, ${restart}: ${readable(dir)}`);
      assert.equal(runtime.engine.nodeId, id);
      assert.equal(runtime.engine.store.get('visible-key'), 'visible');
      assert.equal(runtime.bootstrap.roster().length, 1);
      assert.equal(runtime.engine.store.behind, false, 'a clean stop was not recognised');
      assert.match(asReport(runtime.engine.diagnostics(), Date.now()), encryptStorage ? /stored data +encrypted\n/ : /not encrypted/);
      runtime.engine.store.write('visible-late', 'visible');
      await settle(runtime);
      assert.equal(readable(dir).length === 0, encryptStorage);
      runtime.engine.store.remove('visible-late');
    }
    assert.doesNotMatch(JSON.stringify(runtime.snapshot()), new RegExp(runtime.settingsStore.storageKey), 'the window is not given the key');
    await runtime.shutdown();
  });
}

async function lockedRuntime(t) {
  const dir = temp(t);
  const secrets = keyring();
  const first = new Runtime(dir, { secrets });
  await first.applySettings({ encryptStorage: true, port: 0 });
  first.engine.store.write('visible-key', 'visible');
  const id = first.engine.nodeId;
  const key = first.settingsStore.storageKey;
  await first.shutdown();
  secrets.locked = true;
  const before = fs.readFileSync(first.engine.dataFile);
  const runtime = new Runtime(dir, { secrets, listen: async () => { throw new Error('bound'); } });
  return { dir, secrets, runtime, id, key, before };
}

test('a node whose key cannot be read does not start or touch its files', async (t) => {
  const { secrets, runtime, id, before } = await lockedRuntime(t);
  const file = runtime.engine.dataFile;
  assert.match((await runtime.startNode()).error, /locked/);
  runtime.engine.store.write('typed', 'meanwhile');
  await settle(runtime);
  await runtime.shutdown();
  assert.ok(fs.readFileSync(file).equals(before));
  assert.ok(fs.existsSync(`${file}.writer`), 'the word that nothing is missing was used up');
  const d = runtime.engine.diagnostics();
  assert.ok(healthChecks(d, Date.now()).some((c) => c.title === 'The stored data is locked'));

  // Another cluster has no files yet, and they must not be plain ones.
  await runtime.applySettings({ cluster: 'visible-other' });
  runtime.engine.store.write('visible-key', 'visible');
  await settle(runtime);
  assert.deepEqual(readable(profileOf(runtime)), []);
  await runtime.applySettings({ cluster: 'rezoagwe' });

  secrets.locked = false;
  assert.equal((await runtime.startNode()).error, 'bound', 'it gets as far as its socket');
  assert.equal(runtime.engine.nodeId, id);
  assert.equal(runtime.engine.store.get('visible-key'), 'visible');
});

test('locked data opens with the recovery key', async (t) => {
  const { runtime, id, key } = await lockedRuntime(t);
  await assert.rejects(runtime.unlock('wrong'), /does not open/);
  await assert.rejects(runtime.unlock(' '), /Enter/);
  assert.equal((await runtime.unlock(` ${key}\n`)).locked, '');
  assert.equal(runtime.engine.nodeId, id);
  await assert.rejects(runtime.unlock(key), /Nothing is locked/);
});

test('locked data can be set aside, with nothing deleted', async (t) => {
  const { dir, secrets, runtime, id, key, before } = await lockedRuntime(t);
  const { moved, locked } = await runtime.setAsideLocked();
  assert.equal(locked, '');
  assert.notEqual(runtime.engine.nodeId, id);
  assert.ok(fs.readFileSync(moved.find((f) => f.includes('node.json.locked-'))).equals(before));
  const kept = fs.readdirSync(dir).find((n) => n.startsWith('settings.json.locked-'));
  secrets.locked = false;
  assert.equal(new SettingsStore(path.join(dir, kept), secrets).storageKey, key);
  runtime.engine.store.write('visible-key', 'visible');
  await settle(runtime);
  assert.deepEqual(readable(dir), []);
});

test('without a pre-shared key that could not be read, nothing is started', async (t) => {
  const dir = temp(t);
  const secrets = keyring();
  await new Runtime(dir, { secrets }).applySettings({ psk: 'visible-psk' });
  secrets.locked = true;
  const runtime = new Runtime(dir, { secrets, listen: async () => { throw new Error('bound'); } });
  assert.match((await runtime.startNode()).error, /pre-shared key/);
  assert.match((await runtime.startBootstrap()).error, /pre-shared key/);
  await runtime.applySettings({ psk: 'typed again' });
  assert.equal((await runtime.startNode()).error, 'bound');
});

test('with no secret storage nothing is encrypted, and that is said', async (t) => {
  const runtime = new Runtime(temp(t));
  const warnings = [];
  runtime.on('warning', (w) => warnings.push(w));
  assert.equal((await runtime.applySettings({ encryptStorage: true })).encryptStorage, false);
  assert.match(warnings.join(), /no secret storage/);
  assert.equal(runtime.storageStatus().available, false);
});

test('older readable copies are named once data is encrypted', async (t) => {
  const dir = temp(t);
  fs.writeFileSync(path.join(dir, 'node.json'), '{"node_id":"a","clock":1,"entries":{}}');
  const runtime = new Runtime(dir, { secrets: keyring() });
  fs.writeFileSync(`${runtime.engine.dataFile}.corrupt-1`, 'old');
  await runtime.applySettings({ encryptStorage: true });
  await settle(runtime);
  assert.deepEqual(runtime.engine.diagnostics().plainFiles, [path.join(dir, 'node.json'), `${runtime.engine.dataFile}.corrupt-1`].sort());
});
