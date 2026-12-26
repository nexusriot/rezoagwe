'use strict';

/** Enough for any exchange the tests wait out: each hop takes a turn or two. */
const TURNS = 25;

/**
 * Lets an in-memory cluster deliver what is in flight: at least ms, and at
 * least TURNS turns of the event loop. Time alone is not enough. On a busy
 * machine a timer can already be due before a single packet has been handed on.
 */
async function settle(ms) {
  const end = Date.now() + ms;
  for (let turn = 0; turn < TURNS || Date.now() < end; turn++) {
    await new Promise((r) => { setTimeout(r, 1); });
  }
}

module.exports = { settle };
