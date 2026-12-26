'use strict';

const { Kind, Confirm, CAP_CONFIRM, encodeConfirm, decodeConfirmed } = require('../proto/wire');
const { StoreRefusal } = require('./refusal');

/*
 * A write is done as soon as this node has it, and reaches the others a moment
 * later. Whoever wants to know that it would survive this node asks its peers to
 * save it and to say so. That is no vote: two parts of a cluster that do not see
 * each other can each confirm another value. Go's pkg/discovery/node/confirm.go.
 */

const DEFAULT_TIMEOUT_MS = 5000;
const MAX_TIMEOUT_MS = 60_000;
/** The pause before a peer that could not be reached is asked again. */
const RETRY_MS = 500;

const versionText = (v) => `${v.counter}.${v.node}`;

/**
 * Has peers save an update. Resolves once enough of them did, all have answered,
 * or the time is up: { key, version, wanted, confirmed, ok, synced, superseded,
 * peers: [{ addr, nick, state, reason }] }.
 *
 * copies is how many other nodes have to save it, 0 for all that there are.
 * synced asks for copies that survive a power cut.
 */
function confirm(engine, u, { copies = 0, synced = false, timeoutMs = DEFAULT_TIMEOUT_MS } = {}) {
  const deadline = Date.now() + Math.min(timeoutMs > 0 ? timeoutMs : DEFAULT_TIMEOUT_MS, MAX_TIMEOUT_MS);
  const out = {
    key: u.key, version: versionText(u.version), wanted: copies, confirmed: 0, ok: false, synced, superseded: false,
    peers: engine.peerAddrs().sort().map((addr) => ({ addr, nick: engine.nickOf(addr), state: '', reason: 'no answer in time' })),
  };
  const counted = new Set([engine.nodeId]);
  return new Promise((resolve) => {
    let waiting = out.peers.length;
    let over = false;
    const finish = () => {
      if (over) return;
      over = true;
      clearTimeout(timer);
      out.ok = copies > 0 ? out.confirmed >= copies : out.peers.length > 0 && out.confirmed === out.peers.length;
      if (out.ok) engine.metrics.confirmOk++;
      else engine.metrics.confirmFailed++;
      resolve(out);
    };
    const timer = setTimeout(finish, deadline - Date.now());
    if (!waiting) finish();
    for (const peer of out.peers) {
      askPeer(engine, peer.addr, u, deadline, () => over).then((answer) => {
        if (over) return;
        const { id, ...said } = answer;
        const saved = said.state === Confirm.SYNCED || (said.state === Confirm.SAVED && !synced);
        if (saved && counted.has(id)) said.reason = 'the same node under another address';
        else if (saved) {
          counted.add(id);
          out.confirmed++;
        } else if (said.state === Confirm.SAVED) said.reason = 'saved, but it would not survive a power cut there';
        else if (said.state === Confirm.MEMORY) said.reason = 'it keeps nothing on disk';
        else if (said.state === Confirm.SUPERSEDED) {
          said.reason = 'it has a newer value for the key';
          out.superseded = true;
        }
        Object.assign(peer, { state: '', reason: '' }, said);
        if (--waiting === 0 || (copies > 0 && out.confirmed >= copies)) finish();
      });
    }
  });
}

async function askPeer(engine, addr, u, deadline, over) {
  const caps = engine.peerCaps.get(addr);
  if (caps && !caps.has(CAP_CONFIRM)) return { reason: 'its version cannot confirm' };
  if (!engine.maySend(addr, Kind.CONFIRM)) return { reason: 'no approved member is known there' };
  for (;;) {
    let why = 'no answer';
    const frame = await engine.roundTrip(addr, Kind.CONFIRM, encodeConfirm({ from: engine.addr, update: u }), {
      timeoutMs: Math.max(1, deadline - Date.now()), failed: (e) => { why = e.message; },
    });
    if (frame && frame.kind === Kind.CONFIRMED) {
      const r = decodeConfirmed(frame.body);
      return {
        state: r.state,
        reason: r.state === Confirm.REFUSED ? `it refused: ${r.reason.slice(0, 200)}` : '',
        id: engine.members.managed ? frame.member : r.id, // the first of which it cannot make up
      };
    }
    if (frame) why = 'the answer is not from a member';
    if (!engine.isRunning || over() || Date.now() + RETRY_MS >= deadline) return { reason: `not reached: ${why}` };
    await new Promise((r) => { setTimeout(r, RETRY_MS); });
  }
}

/** Takes an update for a peer and saves it. */
async function confirmFor(engine, req, member) {
  const answer = (state, reason = '') => ({ from: engine.addr, id: engine.nodeId, state, reason });
  engine.touchPeer(req.from);
  engine.metrics.confirmServed++;
  if (!engine.members.writable) {
    return answer(Confirm.REFUSED, 'it is read-only, so nobody could get the value back from it');
  }
  const u = req.update;
  if (engine.store.wants(u)) {
    if (engine.members.managed && !engine.members.mayWrite(member)) return answer(Confirm.REFUSED, 'the sender is read-only');
    if (engine.applyRemote(u)) engine.publishEntries();
  }
  const held = engine.store.holds(u);
  if (held === 'other') return answer(Confirm.SUPERSEDED);
  if (held === 'not') {
    const { refusal } = engine.merge(u);
    return answer(Confirm.REFUSED, refusal ? StoreRefusal.explain(refusal) : 'it holds another value under the same version');
  }
  if (!engine.persister) return answer(Confirm.MEMORY);
  try {
    await engine.saveNow();
  } catch (e) {
    return answer(Confirm.REFUSED, `it could not save it: ${e.message}`);
  }
  return answer(engine.persister.syncs ? Confirm.SYNCED : Confirm.SAVED);
}

/** What a confirmation says, for a person. */
function describe(c) {
  const count = c.wanted > 0 && !c.ok ? `${c.confirmed} of ${c.wanted}` : `${c.confirmed}`;
  return [`${count} other node(s) saved it`, ...c.peers.map((p) => `${p.nick || p.addr}: ${p.reason || p.state}`)].join('; ');
}

module.exports = { confirm, confirmFor, describe, DEFAULT_TIMEOUT_MS, MAX_TIMEOUT_MS };
