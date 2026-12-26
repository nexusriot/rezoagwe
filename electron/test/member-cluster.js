'use strict';

const assert = require('node:assert/strict');

const { NodeEngine } = require('../src/core/node-engine');
const { SELF } = require('../src/core/members');
const { MemNetwork } = require('../src/net/mem');
const { Role } = require('../src/proto/identity');
const { settle } = require('./settle');

const QUIET = { gossipIntervalMs: 3_600_000, heartbeatIntervalMs: 3_600_000, evictThresholdMs: 3_600_000, sweepIntervalMs: 3_600_000 };

function cluster(t) {
  const net = new MemNetwork();
  const nodes = [];
  t.after(async () => { for (const n of nodes) await n.stop(); });
  return async (nick, admins = [], config = {}) => {
    const port = 3100 + nodes.length;
    const n = new NodeEngine({ advertiseHost: '127.0.0.1', port, nick, psk: 'k', cluster: 'test', admins, ...QUIET, ...config },
      null, { listen: async () => net.attach(`127.0.0.1:${port}`) });
    await n.start();
    await n.joining;
    nodes.push(n);
    return n;
  };
}

const id = (n) => n.members.self.member;

/** Greets everybody, a few times over: what one node says can decide what the next may answer. */
async function greet(...nodes) {
  for (const a of nodes) for (const b of nodes) if (a !== b) a.addPeer(b.addr);
  for (let i = 0; i < 3; i++) {
    for (const n of nodes) await n.helloAllPeers();
    await settle(20);
  }
}

async function managed(t) {
  const make = cluster(t);
  const admin = await make('admin', [SELF]);
  const b = await make('bob', [id(admin)]);
  const c = await make('carol', [id(admin)]);
  await greet(admin, b, c);
  await admin.setMember(id(b), Role.WRITER);
  await admin.setMember(id(c), Role.WRITER);
  await greet(admin, b, c);
  assert.deepEqual([b, c].map((n) => n.members.selfRole), [Role.WRITER, Role.WRITER]);
  assert.equal(b.members.hash, admin.members.hash);
  return { make, admin, b, c };
}

module.exports = { cluster, greet, id, managed };
