'use strict';

const test = require('node:test');
const assert = require('node:assert/strict');
const os = require('node:os');
const path = require('node:path');
const fs = require('node:fs');
const { spawn, spawnSync } = require('node:child_process');

const { NodeEngine } = require('../src/core/node-engine');
const { fromBytes } = require('../src/proto/value');

/**
 * The only test that proves this client can actually join a rezoagwe cluster.
 *
 * Everything else here asserts against a second copy of the same rules; this
 * builds the real Go binaries, runs a real rendezvous and a real peer on real
 * sockets, and drives them through the Go node's own HTTP gateway. If the
 * framing, the field names or the last-write-wins tiebreak had drifted, this is
 * where it shows.
 *
 * Off by default because it compiles Go: run it with
 *   REZOAGWE_GO_INTEROP=1 npm run test:interop
 */

const ENABLED = process.env.REZOAGWE_GO_INTEROP === '1';
const REPO = path.join(__dirname, '..', '..');
const PSK = 'interop-secret';
const CLUSTER = 'interop';

const sleep = (ms) => new Promise((r) => setTimeout(r, ms));

/**
 * A port nothing is listening on, asked of the kernel rather than picked.
 *
 * Fixed ports made this test lie once already: another service on the machine
 * held the gateway port, the Go node exited without one, and the run failed
 * several steps later with "no peer" — after a health check that had happily
 * passed against the stranger's own /health.
 */
function freePort() {
  // listen() binds asynchronously, so the address is only there once it has
  // fired: reading it a line later hands back null, and the port becomes the
  // string "undefined" on a command line.
  return new Promise((resolve, reject) => {
    const server = require('node:net').createServer();
    server.once('error', reject);
    server.listen(0, '127.0.0.1', () => {
      const { port } = server.address();
      server.close(() => resolve(port));
    });
  });
}

/** Confirms the gateway on this port is a rezoagwe node, not whatever else answered. */
async function ourGateway(httpAddr, cluster) {
  const res = await fetch(`http://${httpAddr}/health`);
  if (res.status !== 200) return false;
  const status = await res.json();
  return status.cluster === cluster && typeof status.node_id === 'string';
}

async function waitFor(what, check, timeoutMs = 20_000) {
  const deadline = Date.now() + timeoutMs;
  let last;
  while (Date.now() < deadline) {
    try {
      if (await check()) return;
    } catch (e) {
      last = e;
    }
    await sleep(200);
  }
  throw new Error(`timed out waiting for ${what}${last ? `: ${last.message}` : ''}`);
}

test('the Electron client joins a real Go cluster and replicates both ways', { skip: !ENABLED }, async (t) => {
  const BOOTSTRAP_PORT = await freePort();
  const goNodePort = await freePort();
  const GO_NODE = `127.0.0.1:${goNodePort}`;
  const GO_HTTP = `127.0.0.1:${await freePort()}`;
  const JS_PORT = await freePort();
  const http = async (method, urlPath, body, headers) => {
    const res = await fetch(`http://${GO_HTTP}${urlPath}`, { method, body, headers });
    return { status: res.status, text: await res.text() };
  };

  const goBin = fs.mkdtempSync(path.join(os.tmpdir(), 'rezoagwe-go-'));
  const build = (pkg, out) => {
    const result = spawnSync('go', ['build', '-o', path.join(goBin, out), pkg], { cwd: REPO, encoding: 'utf8' });
    assert.equal(result.status, 0, `go build ${pkg} failed: ${result.stderr}`);
  };
  build('./cmd/bootstrap', 'bootstrap');
  build('./cmd/discovery', 'discovery');

  const processes = [];
  const run = (bin, args) => {
    const child = spawn(path.join(goBin, bin), args, { stdio: ['ignore', 'pipe', 'pipe'] });
    child.stdout.on('data', () => {});
    child.stderr.on('data', () => {});
    processes.push(child);
    return child;
  };

  run('bootstrap', [
    '-headless', `-port=${BOOTSTRAP_PORT}`, `-psk=${PSK}`, `-cluster=${CLUSTER}`, '-data=-',
  ]);
  run('discovery', [
    '-headless', `-node=${GO_NODE}`, `-bootstrap=127.0.0.1:${BOOTSTRAP_PORT}`, `-psk=${PSK}`,
    `-cluster=${CLUSTER}`, '-nick=golang', `-http=${GO_HTTP}`, '-data=-',
  ]);

  const engine = new NodeEngine({
    advertiseHost: '127.0.0.1',
    port: JS_PORT,
    nick: 'electron',
    seeds: [`127.0.0.1:${BOOTSTRAP_PORT}`],
    psk: PSK,
    cluster: CLUSTER,
    gossipIntervalMs: 1000,
    heartbeatIntervalMs: 1000,
  }, null);

  t.after(async () => {
    await engine.stop().catch(() => {});
    for (const child of processes) child.kill('SIGTERM');
    await sleep(300);
    fs.rmSync(goBin, { recursive: true, force: true });
  });

  await waitFor('the Go node’s own gateway', () => ourGateway(GO_HTTP, CLUSTER));

  await engine.start();
  await engine.joining;

  // 1. The rendezvous handshake: each side has to end up knowing the other.
  await waitFor('the Go node to appear as a peer here', async () => engine.peerAddrs().includes(GO_NODE));
  await waitFor('this client to appear in the Go node’s peer list', async () => {
    const { text } = await http('GET', '/peers');
    return text.includes(`127.0.0.1:${JS_PORT}`);
  });

  // 2. A write made here has to reach a store nobody replayed it to by hand.
  await engine.set('from-electron', 'hello-go', 0);
  await waitFor('the write to reach the Go node', async () => {
    const { status, text } = await http('GET', '/kv/from-electron');
    return status === 200 && text === 'hello-go';
  });

  // 3. And the reverse: a write on the Go side has to land here.
  await http('PUT', '/kv/from-go', 'hello-electron');
  await waitFor('the Go write to reach this client', async () => engine.store.get('from-go') === 'hello-electron');

  // 4. A delete is a versioned tombstone on both sides, not a local disappearance.
  await http('DELETE', '/kv/from-go');
  await waitFor('the delete to replicate', async () => engine.store.get('from-go') === undefined);

  // 5. A TTL is applied deterministically by each replica with nothing on the wire.
  await engine.set('short-lived', 'value', 2);
  await waitFor('the TTL key to reach Go', async () => (await http('GET', '/kv/short-lived')).status === 200);
  await waitFor('both replicas to expire it on their own', async () => {
    const gone = (await http('GET', '/kv/short-lived')).status === 404;
    engine.store.sweepExpired();
    return gone && engine.store.get('short-lived') === undefined;
  });

  // 6. Chat shares one vocabulary across every front end.
  // A value that cannot cross the wire unchanged has to be refused by *both*
  // implementations, or one of them creates a split the other cannot see.
  //
  // Found on a three-node cluster of real hardware: this client accepted a
  // value holding an unpaired surrogate, the Go node stored U+FFFD and the
  // Android node stored "?" — three values at one version, which anti-entropy
  // compares and is right to call agreement. Worse, this client hashed the
  // normalised form, so the consistency check reported agreement with a peer
  // holding something else.
  const lone = `lone-${String.fromCharCode(0xd800)}-end`;
  assert.equal(await engine.set('corner/lone', lone, 0).then(() => 'accepted', () => 'refused'), 'refused',
    'this client accepted a value that cannot reach a peer intact');
  assert.equal(engine.store.get('corner/lone'), undefined, 'a refused value was stored anyway');

  // Bytes that are not text do travel, as base64 beside a marker, and stay the
  // same bytes on the way there and back.
  const bytes = Buffer.from([0x00, 0xff, 0xed, 0xa0, 0x80, 0x31]);
  assert.equal((await http('PUT', '/kv/corner/bytes', bytes)).status, 204);
  await waitFor('the binary value to reach this client', async () => engine.store.get('corner/bytes') === fromBytes(bytes));
  await engine.seedPlain({ key: 'corner/back', value: fromBytes(bytes), expiresAt: 0 }, 0);
  await waitFor('a binary value to reach the Go node', async () => {
    const res = await fetch(`http://${GO_HTTP}/kv/corner/back`);
    return res.status === 200 && Buffer.from(await res.arrayBuffer()).equals(bytes);
  });

  // Everything that *can* cross the wire still must, byte for byte: the
  // refusal is about bytes that cannot arrive as they left, not unusual ones.
  for (const [key, value] of Object.entries({
    'corner/emoji': '🙂 ünïcödé 日本語',
    'corner/control': '\u0000\u0001\u0002',
    'corner/quotes': '"q" \\b\\',
    'corner/newlines': 'one\ntwo\r\nthree',
    'corner/replacement': '\ufffd',
  })) {
    await engine.set(key, value, 0);
    // eslint-disable-next-line no-await-in-loop
    await waitFor(`${key} to reach the Go node unchanged`, async () => {
      const { status, text } = await http('GET', `/kv/${encodeURIComponent(key).replace(/%2F/g, '/')}`);
      return status === 200 && text === value;
    });
  }

  await engine.submit('hello from the desktop client');
  await waitFor('the chat line to reach Go', async () => {
    const { text } = await http('GET', '/chat');
    return text.includes('hello from the desktop client');
  });

  // 6b. …and the sequence it carries survives the hop. A port that dropped
  // the field would still deliver the line, so "it arrived" proves nothing on
  // its own: the evidence is that Go counted no gap and no duplicate, which it
  // could only do by reading this node's seq and node id.
  const chatMetrics = (await http('GET', '/metrics')).text;
  const chatCounter = (name) => {
    const m = new RegExp(`^${name} (\\d+)$`, 'm').exec(chatMetrics);
    assert.ok(m, `${name} is not exposed`);
    return Number(m[1]);
  };
  assert.equal(chatCounter('rezoagwe_chat_gaps_total'), 0,
    'Go claims a gap in a conversation that lost nothing');
  assert.equal(chatCounter('rezoagwe_chat_duplicates_total'), 0,
    'Go counted a duplicate with nothing re-sending anything');

  // 7. Anti-entropy: a write made while this node is deaf still converges.
  const realHandle = engine.handlePacket.bind(engine);
  engine.handlePacket = () => {};
  await http('PUT', '/kv/while-deaf', 'repaired');
  await sleep(1500);
  assert.equal(engine.store.get('while-deaf'), undefined, 'the write really was missed');
  engine.handlePacket = realHandle;
  await waitFor('a digest exchange to repair the miss', async () => {
    await engine.gossipTo(GO_NODE);
    await sleep(400);
    return engine.store.get('while-deaf') === 'repaired';
  });

  // 7b. Counters and sets, changed on both sides at once. Each side is deaf to
  // the other while it happens, so what brings them together is the tree
  // exchange and the merge, not a write that was simply delivered.
  await waitFor('each side to know the other understands the tree', async () => engine.peerTrees.has(GO_NODE));
  engine.handlePacket = () => {};
  const realSend = engine.send.bind(engine);
  engine.send = async () => {};
  await engine.increment('visits', 2);
  await engine.addElement('tags', 'électron 😀');
  await http('POST', '/counter/visits?by=5');
  await http('POST', '/set/tags?op=add', '<go> & "co"');
  await sleep(300);
  engine.handlePacket = realHandle;
  engine.send = realSend;
  await waitFor('both counters to hold every increment and both sets every element', async () => {
    await engine.antiEntropyRound(GO_NODE);
    await sleep(300);
    const wanted = '["<go> & \\"co\\"","électron 😀"]';
    return engine.store.get('visits') === '7' && (await http('GET', '/kv/visits')).text === '7'
      && engine.store.get('tags') === wanted && (await http('GET', '/kv/tags')).text === wanted;
  });

  // 7c. A state request says what this client already holds, and the Go node
  // sends only the rest: of two equal stores, nothing.
  await waitFor('equal stores', async () => (await engine.checkConsistency()).converged);
  const repeated = engine.metrics.kvRejectedStale;
  await engine.requestStateFrom(GO_NODE);
  assert.equal(engine.metrics.kvRejectedStale, repeated, 'the Go node sent entries this client holds');

  // 8. A value too large for a datagram, both ways, over real sockets.
  //
  // The datagram is refused on size, so the frame has to travel as a stream
  // and arrive whole, framed by one implementation and parsed by the other.
  // Four megabytes rather than a few hundred kilobytes so the frame outgrows
  // the socket buffer and is written in several passes.
  //
  // What this does and does not prove is worth being exact about. It proves
  // the two implementations agree on the wire for a value no packet can
  // carry. It does not isolate either of the bugs that lived here — a sender
  // that dropped the frame, and one that destroyed the socket before it had
  // flushed — because the cluster has more than one way to deliver a missing
  // key, and anti-entropy or a state sync repairs what the write path lost.
  // That is the system working; it is also why a test at this level cannot
  // tell you which path carried it. The deterministic guards are the
  // in-process ones: cluster.test.js for the flush, and the Go suite for the
  // fallback and the deadline.
  const big = 'o'.repeat(4 * 1024 * 1024);
  await engine.set('big-from-electron', big, 0);
  await waitFor('the oversized value to reach the Go node whole', async () => {
    const { status, text } = await http('GET', '/kv/big-from-electron');
    return status === 200 && text.length === big.length && text === big;
  });

  const bigFromGo = 'g'.repeat(4 * 1024 * 1024);
  await http('PUT', '/kv/big-from-go', bigFromGo);
  await waitFor('the Go node’s oversized value to arrive whole', async () =>
    engine.store.get('big-from-go') === bigFromGo);

  // And carrying it cost neither side a send error: the counter climbing was
  // the only evidence the first time, and it is still the only evidence that
  // the datagram path is being retried for a frame that cannot fit it.
  assert.equal(engine.metrics.sendErrors, 0,
    'this client counted a send error while replicating an oversized value');
  const { text: metrics } = await http('GET', '/metrics');
  const goSendErrors = Number(/^rezoagwe_send_errors_total (\d+)/m.exec(metrics)?.[1] ?? 0);
  assert.equal(goSendErrors, 0, 'the Go node counted a send error while replicating an oversized value');

  // 9. A clean shutdown is announced rather than timed out.
  await engine.stop();
  await waitFor('the Go node to drop this client on goodbye', async () => {
    const { text } = await http('GET', '/peers');
    return !text.includes(`127.0.0.1:${JS_PORT}`);
  }, 10_000);
});

test('a client on another cluster cannot read this one', { skip: !ENABLED }, async (t) => {
  // The same network, the same rendezvous address, a different cluster name:
  // the only thing between a stranger and the data.
  const bootstrapPort = await freePort();
  const goNodePort = await freePort();
  const goHttp = `127.0.0.1:${await freePort()}`;
  const strangerPort = await freePort();

  const goBin = fs.mkdtempSync(path.join(os.tmpdir(), 'rezoagwe-go-'));
  const build = (pkg, out) => spawnSync('go', ['build', '-o', path.join(goBin, out), pkg], { cwd: REPO });
  build('./cmd/bootstrap', 'bootstrap');
  build('./cmd/discovery', 'discovery');

  const processes = [];
  const run = (bin, args) => {
    const child = spawn(path.join(goBin, bin), args, { stdio: 'ignore' });
    processes.push(child);
  };
  run('bootstrap', ['-headless', `-port=${bootstrapPort}`, `-psk=${PSK}`, `-cluster=${CLUSTER}`, '-data=-']);
  run('discovery', [
    '-headless', `-node=127.0.0.1:${goNodePort}`, `-bootstrap=127.0.0.1:${bootstrapPort}`, `-psk=${PSK}`,
    `-cluster=${CLUSTER}`, `-http=${goHttp}`, '-data=-',
  ]);

  const stranger = new NodeEngine({
    advertiseHost: '127.0.0.1',
    port: strangerPort,
    nick: 'stranger',
    seeds: [`127.0.0.1:${bootstrapPort}`],
    psk: PSK,
    cluster: 'not-the-same-cluster',
    heartbeatIntervalMs: 1000,
  }, null);

  t.after(async () => {
    await stranger.stop().catch(() => {});
    for (const child of processes) child.kill('SIGTERM');
    await sleep(300);
    fs.rmSync(goBin, { recursive: true, force: true });
  });

  await waitFor('the second Go node’s own gateway', () => ourGateway(goHttp, CLUSTER));
  await fetch(`http://${goHttp}/kv/secret`, { method: 'PUT', body: 'do-not-share' });

  await stranger.start();
  await stranger.joining;
  await sleep(3000);

  assert.equal(stranger.store.get('secret'), undefined, 'a foreign cluster name must not decode the data');
  assert.equal(stranger.peerAddrs().length, 0, 'and the roster reply must not authenticate either');
});

test('Go and this client go by each other\u2019s administrators', { skip: !ENABLED }, async (t) => {
  const goBin = fs.mkdtempSync(path.join(os.tmpdir(), 'rezoagwe-go-'));
  const built = spawnSync('go', ['build', '-o', path.join(goBin, 'discovery'), './cmd/discovery'], { cwd: REPO, encoding: 'utf8' });
  assert.equal(built.status, 0, built.stderr);
  const processes = [];
  const engines = [];
  t.after(async () => {
    for (const e of engines) await e.stop().catch(() => {});
    for (const child of processes) child.kill('SIGTERM');
    await sleep(300);
    fs.rmSync(goBin, { recursive: true, force: true });
  });
  const golang = async (cluster, admin) => {
    const addr = `127.0.0.1:${await freePort()}`;
    const http = `127.0.0.1:${await freePort()}`;
    processes.push(spawn(path.join(goBin, 'discovery'), ['-headless', `-node=${addr}`, '-bootstrap=', `-psk=${PSK}`,
      `-cluster=${cluster}`, '-nick=golang', `-http=${http}`, '-data=-', `-admin=${admin}`], { stdio: 'ignore' }));
    await waitFor('the Go gateway', () => ourGateway(http, cluster));
    const call = async (method, urlPath, body) => {
      const res = await fetch(`http://${http}${urlPath}`, { method, body });
      return { status: res.status, text: await res.text() };
    };
    return { addr, http, call, members: async () => JSON.parse((await call('GET', '/members')).text) };
  };
  const js = async (cluster, admin) => {
    const e = new NodeEngine({
      advertiseHost: '127.0.0.1', port: await freePort(), nick: 'electron', psk: PSK, cluster, admins: [admin],
      gossipIntervalMs: 500, heartbeatIntervalMs: 500,
    }, null);
    engines.push(e);
    await e.start();
    return e;
  };

  // The administrator is a Go node.
  const go = await golang('go-admin', 'self');
  const goId = (await go.members()).self;
  await go.call('PUT', '/kv/secret', 's');
  const engine = await js('go-admin', goId);
  const me = engine.members.self.member;
  engine.addPeer(go.addr);
  await waitFor('the request to join', async () => (await go.members()).waiting.some((w) => w.member === me));
  assert.equal(engine.store.get('secret'), undefined);
  assert.equal((await go.call('POST', `/members/${me.slice(0, 8)}`, '{"role":"writer"}')).status, 200);
  await waitFor('the store', () => engine.store.get('secret') === 's');
  await engine.set('from-js', 'v');
  await engine.sendChat('signed here');
  await waitFor('the write', async () => (await go.call('GET', '/kv/from-js')).text === 'v');
  await waitFor('the line', async () => (await go.call('GET', '/chat')).text.includes('signed here'));
  await go.call('POST', '/chat', 'signed there');
  await waitFor('the Go line', () => engine.chat().some((e) => e.text === 'signed there'));
  // Each side judges what the other one signed.
  const signedBy = async (key) => JSON.parse((await go.call('GET', `/signature/${key}`)).text);
  assert.deepEqual([(await signedBy('from-js')).member, (await signedBy('from-js')).proven], [me, true]);
  assert.deepEqual([engine.signature('secret').member, engine.signature('secret').proven], [goId, true]);
  await engine.increment('n', 2);
  await go.call('POST', '/counter/n?by=3');
  await waitFor('the sum', async () => engine.store.get('n') === '5' && (await go.call('GET', '/kv/n')).text === '5');
  await go.call('PUT', '/kv/gone', 'x');
  await waitFor('a key to delete', () => engine.store.get('gone') === 'x');
  await engine.delete('gone');
  await waitFor('the delete', async () => (await go.call('GET', '/kv/gone')).status === 404);
  assert.ok((await signedBy('n')).proven && engine.signature('n').proven && (await signedBy('gone')).proven);
  assert.equal(engine.metrics.kvUnproven, 0);

  // Write rules of a Go administrator, and temporary keys both ways.
  const ruling = JSON.parse((await go.call('POST', '/rules', '{"prefix":"","writers":["*"]}')).text);
  assert.equal(ruling.adopted, 0);
  const held = JSON.parse((await go.call('POST', '/rules', '{"prefix":"from-","writers":[]}')).text);
  assert.equal(held.adopted, 1, 'what this client wrote there is signed anew');
  await waitFor('the rules', () => engine.members.inForce.size === 2 && engine.signature('from-js').member === goId);
  await assert.rejects(engine.set('from-js', 'mine'), /only administrators may change/);
  await go.call('PUT', '/kv/from-js', 'theirs');
  await waitFor('the administrator\u2019s value', () => engine.store.get('from-js') === 'theirs');
  await go.call('POST', '/rules', JSON.stringify({ prefix: 'from-', writers: [me] }));
  await waitFor('the changed rule', () => engine.members.ruleFor('from-js')?.writers.length === 1);
  await engine.set('from-js', 'mine');
  await waitFor('the write a rule allows', async () => (await go.call('GET', '/kv/from-js')).text === 'mine');
  assert.deepEqual(engine.codec.linkStates().map((l) => l.temporary), [true]);
  const { snapshot: seen } = JSON.parse((await go.call('GET', '/diagnostics')).text);
  assert.deepEqual([seen.links.map((l) => l.temporary), seen.barred ?? [], seen.unruled ?? []], [[true], [], []]);

  // Values only some can read, with a Go administrator's rule, both ways.
  const secrecy = (key) => { const e = engine.store.entry(key); return e && [e.value, e.private]; };
  await go.call('PUT', '/kv/secret/a', 'from go');
  await waitFor('the value', () => engine.store.get('secret/a') === 'from go');
  assert.equal(JSON.parse((await go.call('POST', '/private', '{"prefix":"secret/","readers":[]}')).text).rewritten, 1);
  await waitFor('the value to be locked', () => secrecy('secret/a')[1] === 'locked');
  await engine.set('secret/b', 'from js');
  await waitFor('a write by one who cannot read', async () => (await go.call('GET', '/kv/secret/b')).text === 'from js');
  assert.deepEqual(secrecy('secret/b'), ['', 'locked']);
  await go.call('POST', '/private', JSON.stringify({ prefix: 'secret/', readers: [me] }));
  await waitFor('the values to open', () => engine.store.get('secret/a') === 'from go' && engine.store.get('secret/b') === 'from js');

  await go.call('POST', `/members/${me}`, '{"role":"reader"}');
  await waitFor('the demotion', () => engine.members.selfRole === 'reader');
  await assert.rejects(engine.set('k', 'v'), /read-only/);
  await go.call('PUT', '/kv/more', 'm');
  await waitFor('reading on', () => engine.store.get('more') === 'm');
  await go.call('POST', `/members/${me}`, '{"role":"removed"}');
  await waitFor('the removal', () => engine.members.selfRole === 'removed');
  await go.call('PUT', '/kv/after', 'x');
  await sleep(1500);
  assert.equal(engine.store.get('after'), undefined);

  // The administrator is this client.
  const admin = await js('js-admin', 'self');
  const member = await golang('js-admin', admin.members.self.member);
  assert.equal((await member.call('PUT', '/kv/k', 'v')).status, 403);
  admin.addPeer(member.addr);
  const memberId = (await member.members()).self;
  await waitFor('the Go node to ask', () => admin.members.waiting.has(memberId));
  await admin.setMember(memberId, 'writer');
  await waitFor('the approval', async () => (await member.call('PUT', '/kv/k', 'v')).status < 300);
  await waitFor('its write', () => admin.store.get('k') === 'v');
  assert.equal((await admin.setRule('k', [])).adopted, 1);
  await waitFor('the rule', async () => (await member.call('PUT', '/kv/k', 'w')).status === 403);
  assert.equal((await member.call('PUT', '/kv/other', 'w')).status, 204);
  await waitFor('the value signed anew', async () => JSON.parse((await member.call('GET', '/signature/k')).text).member === admin.members.self.member);

  // This client's rule, kept by a Go node.
  const shown = async (key) => { const r = await fetch(`http://${member.http}/kv/${key}`); return [await r.text(), r.headers.get('x-rezoagwe-private')]; };
  await admin.set('secret/a', 'v');
  await admin.setReaders('secret/', []);
  await waitFor('the value to be locked', async () => (await shown('secret/a'))[1] === 'locked');
  assert.equal((await member.call('PUT', '/kv/secret/b', 'from go')).status, 204);
  await waitFor('a write by one who cannot read', () => admin.store.get('secret/b') === 'from go');
  await admin.setReaders('secret/', [memberId]);
  for (const [key, value] of [['secret/a', 'v'], ['secret/b', 'from go']]) {
    await waitFor(`${key} to open`, async () => String(await shown(key)) === `${value},open`);
  }
  assert.equal(admin.metrics.memberImpostors, 0);
});

test('Go and this client confirm writes, share maps, long chats and stores sent in parts', { skip: !ENABLED }, async (t) => {
  const goBin = fs.mkdtempSync(path.join(os.tmpdir(), 'rezoagwe-go-'));
  const built = spawnSync('go', ['build', '-o', path.join(goBin, 'discovery'), './cmd/discovery'], { cwd: REPO, encoding: 'utf8' });
  assert.equal(built.status, 0, built.stderr);
  const addr = `127.0.0.1:${await freePort()}`;
  const http = `127.0.0.1:${await freePort()}`;
  const child = spawn(path.join(goBin, 'discovery'), ['-headless', `-node=${addr}`, '-bootstrap=', `-psk=${PSK}`, '-cluster=suite',
    '-nick=golang', `-http=${http}`, `-data=${path.join(goBin, 'node.json')}`, '-durability=journal-sync'], { stdio: 'ignore' });
  const engines = [];
  t.after(async () => {
    for (const e of engines) await e.stop().catch(() => {});
    child.kill('SIGTERM');
    await sleep(300);
    fs.rmSync(goBin, { recursive: true, force: true });
  });
  await waitFor('the Go gateway', () => ourGateway(http, 'suite'));
  const call = async (method, urlPath, body) => {
    const res = await fetch(`http://${http}${urlPath}`, { method, body });
    return { status: res.status, text: await res.text() };
  };
  const js = async (name) => {
    const e = new NodeEngine({
      advertiseHost: '127.0.0.1', port: await freePort(), nick: name, psk: PSK, cluster: 'suite', chatHistory: 5000,
      durability: 'journal', gossipIntervalMs: 500, heartbeatIntervalMs: 500,
    }, path.join(goBin, `${name}.json`));
    engines.push(e);
    await e.start();
    e.addPeer(addr);
    return e;
  };

  // More keys than one part holds, and more chat than the recent lines.
  const a = await js('one');
  await waitFor('each other', async () => a.peerCaps.has(addr) && (await call('GET', '/peers')).text.includes(a.addr));
  for (let i = 0; i < 2500; i++) a.store.write(`bulk/${String(i).padStart(4, '0')}`, `v${i}`);
  for (let i = 0; i < 600; i++) await a.sendChat(`line ${i}`);
  await waitFor('the store on the Go side', async () => JSON.parse((await call('GET', '/health')).text).keys === 2500, 30_000);

  // Confirmed, both ways.
  await a.set('mine', 'v');
  const mine = await a.confirmKey('mine', { copies: 1, synced: true });
  assert.deepEqual([mine.ok, mine.peers[0].state], [true, 'synced']);
  assert.equal((await call('PUT', '/kv/theirs', 'v')).status < 300, true);
  const theirs = await call('POST', '/confirm/theirs?copies=1');
  assert.deepEqual([theirs.status, JSON.parse(theirs.text).peers[0].state], [200, 'saved'], theirs.text);
  const strict = await call('POST', '/confirm/theirs?copies=1&synced=true&timeout=1s');
  assert.equal(strict.status, 503, 'this client does not sync, and must not say so');

  // Two people change two fields at once.
  await Promise.all([a.setField('map', '10', 'js'), call('POST', '/map/map?field=9', 'go')]);
  await waitFor('one map', async () => a.store.get('map') === '{"10":"js","9":"go"}' && (await call('GET', '/kv/map')).text === '{"10":"js","9":"go"}');
  await call('POST', '/map/map?field=10&op=remove');
  await waitFor('the removal', () => a.store.get('map') === '{"9":"go"}');

  // With its author gone, a newcomer gets all of it from the Go node.
  await waitFor('the last line', async () => (await call('GET', '/chat?limit=1')).text.includes('line 599'), 60_000);
  await a.stop();
  const b = await js('two');
  await waitFor('the store in parts', () => b.store.keys().length === 2503, 60_000);
  await waitFor('the long chat', () => b.chatPage({ query: 'line ', limit: 1000 }).lines.length === 600, 60_000);
  const { lines } = b.chatPage({ query: 'line ', limit: 1000 });
  assert.deepEqual(lines.map((l) => l.text), Array.from({ length: 600 }, (_, i) => `line ${i}`));
  assert.equal(b.metrics.malformedDrops + b.metrics.streamErrors, 0);
});

/**
 * A real Go node joining *this* client's rendezvous.
 *
 * Every other case here points the JavaScript at a Go rendezvous. This is the
 * direction that was broken: the Go service reported the address it observed
 * and this one did not, so a Go node run with `-advertise auto` against the
 * desktop client resolved to the wildcard and published `0.0.0.0:<port>` to the
 * whole cluster — an address no peer can dial. Nothing failed anywhere: Go
 * simply found no address to adopt and said so on stderr while carrying on.
 *
 * `-doctor` is the whole exchange in one process: it starts a node, waits out
 * two heartbeats, prints the report and exits.
 */
test('a Go node learns from this client’s rendezvous where it is seen from', { skip: !ENABLED }, async (t) => {
  const bootstrapPort = await freePort();
  const goNodePort = await freePort();

  const goBin = fs.mkdtempSync(path.join(os.tmpdir(), 'rezoagwe-go-'));
  const build = spawnSync('go', ['build', '-o', path.join(goBin, 'discovery'), './cmd/discovery'], {
    cwd: REPO, encoding: 'utf8',
  });
  assert.equal(build.status, 0, `go build failed: ${build.stderr}`);

  const { BootstrapServer } = require('../src/core/bootstrap-server');
  const rendezvous = new BootstrapServer(
    { port: bootstrapPort, psk: PSK, cluster: CLUSTER, nodeTimeoutMs: 3_600_000 }, null, {},
  );
  t.after(async () => {
    await rendezvous.stop().catch(() => {});
    fs.rmSync(goBin, { recursive: true, force: true });
  });
  await rendezvous.start();

  // Bound to a wildcard and told to ask: a node in this state knows every
  // address its machine has and not which one its packets leave by.
  //
  // spawn, never spawnSync: the rendezvous being tested runs in *this* process,
  // and spawnSync blocks the event loop for as long as the child lives. The
  // kernel still completes the TCP handshake into the backlog, so Go sees a
  // connected socket, writes its request and times out reading — which looks
  // exactly like a service that accepted the stream and refused to answer.
  const report = await new Promise((resolve, reject) => {
    const child = spawn(path.join(goBin, 'discovery'), [
      '-headless', `-node=0.0.0.0:${goNodePort}`, '-advertise=auto',
      `-bootstrap=127.0.0.1:${bootstrapPort}`, `-psk=${PSK}`, `-cluster=${CLUSTER}`,
      '-nick=golang', '-data=-', '-doctor',
    ], { stdio: ['ignore', 'pipe', 'pipe'] });
    let out = '';
    child.stdout.on('data', (d) => { out += d; });
    child.stderr.on('data', (d) => { out += d; });
    child.once('error', reject);
    child.once('close', () => resolve(out));
    const kill = setTimeout(() => child.kill('SIGKILL'), 40_000);
    child.once('close', () => clearTimeout(kill));
  });
  assert.doesNotMatch(
    report, /no seed reported an address/,
    'this rendezvous has to answer with the address it saw',
  );
  assert.match(
    report, /advertising 127\.0\.0\.1:\d+ \(-advertise\)/,
    'and `auto` has to resolve to that host with the port the node binds, not to the wildcard',
  );
  assert.doesNotMatch(report, /advertising 0\.0\.0\.0/, 'the wildcard is an address no peer can dial');
});

test('Go and this client join each other with a code, and hand each other a changed key', { skip: !ENABLED }, async (t) => {
  const { parseInvitation } = require('../src/proto/invite');
  const { BootstrapServer } = require('../src/core/bootstrap-server');
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), 'rezoagwe-go-'));
  const built = spawnSync('go', ['build', '-o', dir, './cmd/discovery', './cmd/bootstrap'], { cwd: REPO, encoding: 'utf8' });
  assert.equal(built.status, 0, built.stderr);
  const processes = [];
  const parts = [];
  t.after(async () => {
    for (const p of parts) await p.stop().catch(() => {});
    for (const child of processes) child.kill('SIGTERM');
    await sleep(300);
    fs.rmSync(dir, { recursive: true, force: true });
  });
  const run = (bin, args) => processes.push(spawn(path.join(dir, bin), ['-headless', ...args], { stdio: 'ignore' }));
  const golang = async (cluster, name, args) => {
    const addr = `127.0.0.1:${await freePort()}`;
    const http = `127.0.0.1:${await freePort()}`;
    run('discovery', [`-node=${addr}`, `-nick=${name}`, `-http=${http}`, `-data=${path.join(dir, `${name}.json`)}`, ...args]);
    await waitFor('the Go gateway', () => ourGateway(http, cluster));
    const call = async (method, urlPath, body) => {
      const res = await fetch(`http://${http}${urlPath}`, { method, body });
      assert.ok(res.ok, `${method} ${urlPath}: ${res.status}`);
      const text = await res.text();
      return text.startsWith('{') ? JSON.parse(text) : text;
    };
    return { addr, call };
  };
  const js = async (config) => {
    const port = await freePort();
    const e = new NodeEngine({ advertiseHost: '127.0.0.1', port, nick: 'electron', gossipIntervalMs: 500, heartbeatIntervalMs: 500, ...config },
      path.join(dir, `js-${port}.json`));
    parts.push(e);
    return e;
  };

  // A Go administrator, a Go rendezvous that joins with a code, and this client.
  const boot = `127.0.0.1:${await freePort()}`;
  const go = await golang('a', 'go-admin', [`-psk=${PSK}`, '-cluster=a', '-admin=self', `-bootstrap=${boot}`]);
  await go.call('PUT', '/kv/k', 'v');
  run('bootstrap', [`-port=${boot.split(':')[1]}`, `-data=${path.join(dir, 'roster.json')}`,
    `-join=${(await go.call('POST', '/invites', '{"role":"rendezvous"}')).code}`]);
  await waitFor('the rendezvous to join', async () => (await go.call('GET', '/members')).members.some((m) => m.role === 'rendezvous'));
  const guest = await js({ cluster: 'a' });
  await guest.useInvitation(parseInvitation((await go.call('POST', '/invites', '{}')).code));
  assert.deepEqual(guest.config.seeds, [boot]);
  await guest.start();
  await waitFor('the store', () => guest.store.get('k') === 'v');
  let key = await go.call('POST', '/key', '{}');
  await waitFor('the changed key', () => guest.codec.fingerprint === key.id);
  await waitFor('everybody to have it', async () => {
    const k = await go.call('GET', '/key');
    return !k.behind.length && !k.away.length;
  });
  await guest.set('back', '1');
  await waitFor('a write under it', async () => (await go.call('GET', '/kv/back')) === 1 || String(await go.call('GET', '/kv/back')) === '1');
  await go.call('POST', `/members/${guest.members.self.member}`, '{"role":"removed","change_key":true}');
  await waitFor('the removal', () => guest.members.selfRole === 'removed');
  await sleep(1500);
  assert.equal(guest.codec.fingerprint, key.id, 'a removed member was given the next key');

  // An administrator here, with the rendezvous of this app, and a Go node.
  const port = await freePort();
  const admin = await js({ cluster: 'b', psk: PSK, admins: ['self'], seeds: [`127.0.0.1:${port}`] });
  await admin.start();
  const server = new BootstrapServer({ port, psk: PSK, cluster: 'b', membersOnly: true, admins: [admin.members.self.member] }, null);
  parts.push(server);
  await server.start();
  await waitFor('the rendezvous to ask', () => admin.members.overview().waiting.length === 1);
  await admin.setMember(server.members.self.member, 'rendezvous');
  const member = await golang('b', 'go-guest', [`-join=${admin.invite().code}`]);
  await waitFor('the Go member', () => admin.peers.has(member.addr));
  key = await admin.changeKey();
  await waitFor('the Go member to have the key', async () => (await member.call('GET', '/key')).id === key.id);
  await waitFor('everybody to have it', () => {
    const k = admin.keyStatus();
    return !k.behind.length && !k.away.length;
  });
  await member.call('PUT', '/kv/from-go', 'x');
  await waitFor('a write under it', () => admin.store.get('from-go') === 'x');
  assert.deepEqual([server.members.keys.seq, server.nodes.size], [1, 2]);
});
