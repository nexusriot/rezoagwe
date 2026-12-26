'use strict';

const test = require('node:test');
const assert = require('node:assert/strict');
const fs = require('node:fs');
const os = require('node:os');
const path = require('node:path');

const { Notices, GATHER_MS, QUIET_MS } = require('../src/core/notices');
const { setAutoStart, startedHidden, entryPath } = require('../src/autostart');
const { sanitize, DEFAULTS } = require('../src/core/settings');
const { KvStore } = require('../src/core/kvstore');
const { cluster, id, managed } = require('./member-cluster');
const { settle } = require('./settle');

function rig(settings = {}) {
  const r = { at: 0, timers: [], shown: [], front: false, settings: { ...DEFAULTS, ...settings } };
  r.notices = new Notices({
    show: (n) => r.shown.push(n), settings: () => r.settings, watching: () => r.front, now: () => r.at,
    later: (fn, ms) => { const t = { fn, at: r.at + ms }; r.timers.push(t); return t; },
    cancel: (t) => { r.timers = r.timers.filter((x) => x !== t); },
  });
  r.pass = (ms) => {
    r.at += ms;
    const due = r.timers.filter((t) => t.at <= r.at);
    r.timers = r.timers.filter((t) => t.at > r.at);
    for (const t of due) t.fn();
  };
  return r;
}
const key = (k, more = {}) => ({ kind: 'key', key: k, deleted: false, by: 'anna', ...more });

test('changes of chosen keys are gathered into one notice', () => {
  const r = rig({ notifyKeys: 'door/, lamp' });
  for (const k of ['door/front', 'other', 'lamp', 'door/front', 'xdoor/']) r.notices.take(key(k));
  r.notices.take(key('door/back', { deleted: true, by: 'bert' }));
  assert.deepEqual(r.shown, []);
  r.pass(GATHER_MS);
  assert.deepEqual(r.shown, [{ group: 'key', screen: 'keys', title: '3 keys changed', body: 'door/back (deleted), lamp, door/front' }]);
  // A busy key is no alarm.
  for (let i = 0; i < 20; i++) { r.notices.take(key('lamp')); r.pass(500); }
  assert.equal(r.shown.length, 1);
  r.pass(QUIET_MS);
  assert.deepEqual(r.shown.slice(1), [{ group: 'key', screen: 'keys', title: 'Key changed', body: 'lamp, by anna' }]);
  r.notices.take(key('lamp'));
  r.notices.reset();
  r.pass(10 * QUIET_MS);
  assert.equal(r.shown.length, 2);
});

test('nobody is told what they see, or did not ask for', () => {
  const r = rig();
  r.notices.take(key('lamp'));
  r.front = true;
  r.notices.take({ kind: 'message', sender: 'a:1', nick: 'anna', text: 'hi' });
  r.front = false;
  r.pass(QUIET_MS);
  r.notices.take({ kind: 'message', sender: 'a:1', nick: 'anna', text: 'hi' });
  r.front = true; // looked in time
  r.pass(QUIET_MS);
  assert.deepEqual(r.shown, []);
  Object.assign(r, { front: false, settings: { ...DEFAULTS, notifyMessages: false, notifyJoins: false, notifyKeys: '*' } });
  r.notices.take({ kind: 'message', sender: 'a:1', nick: 'anna', text: 'hi' });
  r.notices.take({ kind: 'join', nick: 'x', member: 'a'.repeat(32) });
  r.notices.take(key('any'));
  r.pass(QUIET_MS);
  assert.deepEqual(r.shown.map((n) => n.title), ['Key changed']);
});

test('notices say who, and cannot be made to look like something else', () => {
  const r = rig();
  r.notices.take({ kind: 'message', sender: 'a:1', nick: 'an\u202ena', text: `one\ntwo ${'x'.repeat(500)}` });
  r.notices.take({ kind: 'message', sender: 'b:1', nick: '', text: 'yo' });
  r.notices.take({ kind: 'join', nick: 'phone', member: 'a'.repeat(32) });
  r.notices.take({ kind: 'join', nick: 'phone', member: 'a'.repeat(32) });
  r.pass(GATHER_MS);
  const [anna, b, join] = r.shown;
  assert.equal(anna.title, 'Message from an na');
  assert.match(anna.body, /^one two x+…$/);
  assert.equal([...anna.body].length, 200);
  assert.equal(b.title, 'Message from b:1');
  assert.deepEqual([join.title, join.screen], ['A device asks to join', 'peers']);
  assert.match(join.body, /^phone \(aaaaaaaa\)\. Compare/);
});

test('a node reports what others do, and never a value', async (t) => {
  const { make, admin, b } = await managed(t);
  const seen = new Map([admin, b].map((n) => [n, []]));
  for (const [n, list] of seen) n.on('notice', (x) => list.push(x));
  await admin.set('lamp', 'on');
  await b.set('door', 'shut');
  await b.delete('door');
  await b.sendDirect(admin.addr, 'psst');
  await b.sendChat('to all');
  await settle();
  assert.deepEqual(seen.get(b).map((x) => [x.kind, x.key]), [['key', 'lamp']]);
  assert.deepEqual(seen.get(admin), [
    { kind: 'key', key: 'door', deleted: false, by: 'bob' }, { kind: 'key', key: 'door', deleted: true, by: 'bob' },
    { kind: 'message', sender: b.addr, nick: 'bob', text: 'psst' },
  ]);
  seen.get(admin).length = 0;
  seen.get(b).length = 0;
  const d = await make('dave', [id(admin)]);
  d.addPeer(admin.addr);
  d.addPeer(b.addr);
  await d.helloAllPeers();
  await settle();
  assert.deepEqual(seen.get(admin), [{ kind: 'join', nick: 'dave', member: id(d) }]);
  assert.deepEqual(seen.get(b), [], 'it could not approve anybody');
});

test('what happened while a node was away is news, and a first sync is not', async (t) => {
  const make = cluster(t);
  const a = await make('a');
  const b = await make('b');
  await a.set('lamp', 'on');
  const heard = [];
  b.on('notice', (x) => heard.push(x.key));
  b.addPeer(a.addr);
  await b.requestStateFrom(a.addr);
  assert.ok(b.store instanceof KvStore && b.store.get('lamp') === 'on');
  assert.deepEqual(heard, []);
  await b.stop();
  await a.set('lamp', 'off');
  b.newcomer = false; // as after a restart with a state file
  await b.start();
  b.addPeer(a.addr);
  await b.requestStateFrom(a.addr);
  assert.deepEqual(heard, ['lamp']);
});

test('starting at login on Linux is one file, which is only ever its own', (t) => {
  const home = fs.mkdtempSync(path.join(os.tmpdir(), 'rezoagwe-login-'));
  t.after(() => fs.rmSync(home, { recursive: true, force: true }));
  const app = { isPackaged: true, getAppPath: () => '/src/app' };
  const how = { app, platform: 'linux', env: { APPIMAGE: '/opt/My "Apps"/100% $x.AppImage' }, home };
  const file = entryPath(how.env, home);
  setAutoStart(false, how);
  assert.ok(!fs.existsSync(path.dirname(file)));
  setAutoStart(true, how);
  assert.match(fs.readFileSync(file, 'utf8'), /^Exec="\/opt\/My \\\\"Apps\\\\"\/100%% \\\\\$x\.AppImage" "--hidden"$/m);
  setAutoStart(true, { ...how, env: {}, app: { ...app, isPackaged: false } }); // it moved
  assert.ok(fs.readFileSync(file, 'utf8').includes(`Exec="${process.execPath}" "/src/app" "--hidden"`));
  setAutoStart(false, how);
  assert.ok(!fs.existsSync(file));
  fs.writeFileSync(file, '[Desktop Entry]\nExec=mine\n');
  assert.throws(() => setAutoStart(true, how), /not made by this app/);
  setAutoStart(false, how);
  assert.ok(fs.existsSync(file));
  assert.equal(entryPath({ XDG_CONFIG_HOME: '/x' }, home), '/x/autostart/rezoagwe-desktop.desktop');
  const calls = [];
  setAutoStart(true, { ...how, platform: 'win32', app: { ...app, setLoginItemSettings: (x) => calls.push(x) } });
  assert.deepEqual([calls[0].openAtLogin, calls[0].args], [true, ['--hidden']]);
  assert.deepEqual([startedHidden(app, ['a', '--hidden'])], [true]);
});

test('the settings about notices are kept as they were typed', () => {
  const s = sanitize({ ...DEFAULTS, notifyKeys: ' a/,b ', notifyJoins: false, startAtLogin: true });
  assert.deepEqual([s.notifyKeys, s.notifyMessages, s.notifyJoins, s.startAtLogin], ['a/,b', true, false, true]);
  assert.equal(sanitize({}).startAtLogin, false);
});
