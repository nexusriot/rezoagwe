'use strict';

const fs = require('node:fs');
const { randomBytes } = require('node:crypto');

/*
 * A counter merges by taking, for each writer, the highest number seen. That is
 * right only while a writer never uses a number twice, and a node that comes
 * back with older state than it had published would: its next increments repeat
 * numbers its peers already hold, and vanish into them.
 *
 * Versions have the same weakness. A node that issues one twice, for different
 * values, splits the cluster on that key: neither value is newer, so neither
 * replica gives way.
 *
 * So has chat: peers drop a line whose number they have already seen.
 *
 * So a node has to tell whether anything was lost. A clean shutdown leaves
 * <state file>.writer with the clock and the chat number that were saved, and the
 * next start takes it away before relying on it. After a crash the file is not
 * there, and after an older state is put back one of the two differs, since every
 * local change and every line raises one. Either way the node counts under a new
 * writer id — it has one of its own rather than its node id for that reason — and
 * numbers its versions and its chat from a fresh start.
 */

/** What every fresh start is a multiple of. A receiver of chat relies on it to tell where a run began. */
const RUN_ALIGN = 2 ** 10;

/** How far a fresh start is past the numbers known when the wall clock is of no use. */
const MIN_SKIP = 2 ** 24;

/**
 * A number past any this node can have used, given the last one it knows of. It
 * follows the wall clock, because the numbers issued after one loss can be lost
 * too, and a fixed distance would then lead to them again.
 */
function freshStart(after, nowMs) {
  const byClock = Math.floor(nowMs) * RUN_ALIGN;
  const start = Math.max(after - (after % RUN_ALIGN) + MIN_SKIP, byClock < Number.MAX_SAFE_INTEGER ? byClock : 0);
  return start < Number.MAX_SAFE_INTEGER ? start : after; // or no room left to skip in
}

const newWriterId = () => randomBytes(8).toString('hex');

/** The id a clean shutdown left for this exact state, or ''. The file is gone, durably, on return. */
function take(stateFile, saved) {
  const file = `${stateFile}.writer`;
  try {
    const raw = fs.readFileSync(file, 'utf8');
    // Emptied and synced first: not every system can sync a removal, and one
    // that a power cut undid would hand out the id a second time.
    const fd = fs.openSync(file, 'w');
    try { fs.fsyncSync(fd); } finally { fs.closeSync(fd); }
    fs.unlinkSync(file);
    const w = JSON.parse(raw);
    const same = saved && w.node_id === saved.node_id && w.clock === (Number(saved.clock) || 0)
      && w.chat_seq === (Number(saved.chat_seq) || 0);
    return same && typeof w.writer === 'string' ? w.writer : '';
  } catch {
    return '';
  }
}

/** Vouches for the state to the next start, after a last save that succeeded. */
function leave(stateFile, record) {
  fs.writeFileSync(`${stateFile}.writer`, JSON.stringify(record), { mode: 0o600 });
}

module.exports = { RUN_ALIGN, freshStart, newWriterId, take, leave };
