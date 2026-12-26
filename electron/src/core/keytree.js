'use strict';

const { createHash } = require('node:crypto');
const { TREE_DEPTH } = require('../proto/wire');

const HASH_BYTES = 16;
/** Index of each level's first node: 1 + 16 + 256 + 4096 nodes in all. */
const LEVEL_START = [0, 1, 17, 273];
const NODES = 273 + 4096;

/** The first three hex digits of the hash of a key's name. */
function leafOf(key) {
  const h = createHash('sha256').update(key, 'utf8').digest();
  return (h[0] << 4) | (h[1] >> 4);
}

/** A hex prefix as {level, pos}, or null when no such node exists. */
function locate(prefix) {
  if (!/^[0-9a-f]*$/.test(prefix) || prefix.length > TREE_DEPTH) return null;
  return { level: prefix.length, pos: prefix === '' ? 0 : parseInt(prefix, 16) };
}

/**
 * A fixed three-level tree over the hash of the key name, the twin of Go's
 * keyTree. Each node folds, by XOR, the hashes of the entries beneath it, so it
 * does not depend on the order they were learned in and is updated in place:
 * comparing two stores costs what differs between them, not what they hold.
 */
class KeyTree {
  constructor() {
    this.hashes = Buffer.alloc(NODES * HASH_BYTES);
    this.counts = new Int32Array(NODES);
    /** leaf → Map key → the hash folded in for it. */
    this.leaves = new Map();
  }

  fold(leaf, hash, delta) {
    for (let level = 0; level <= TREE_DEPTH; level++) {
      const i = LEVEL_START[level] + (leaf >> (4 * (TREE_DEPTH - level)));
      for (let b = 0; b < HASH_BYTES; b++) this.hashes[i * HASH_BYTES + b] ^= hash[b];
      this.counts[i] += delta;
    }
  }

  put(key, hash) {
    const leaf = leafOf(key);
    let keys = this.leaves.get(leaf);
    if (!keys) this.leaves.set(leaf, keys = new Map());
    const old = keys.get(key);
    if (old) this.fold(leaf, old, -1);
    keys.set(key, hash);
    this.fold(leaf, hash, 1);
  }

  drop(key) {
    const leaf = leafOf(key);
    const keys = this.leaves.get(leaf);
    const old = keys && keys.get(key);
    if (!old) return;
    keys.delete(key);
    this.fold(leaf, old, -1);
  }

  /** {prefix, hash, keys}, or null for a prefix this tree does not have. */
  node(prefix) {
    const at = locate(prefix);
    if (!at) return null;
    const i = LEVEL_START[at.level] + at.pos;
    return {
      prefix,
      hash: this.hashes.toString('hex', i * HASH_BYTES, (i + 1) * HASH_BYTES),
      keys: this.counts[i],
    };
  }

  /**
   * One level of the tree, for a state request: the hashes of its nodes in
   * order, in base64. It takes the shallowest level with a node per key, and is
   * empty when there is nothing to summarise.
   */
  summary(maxDepth = TREE_DEPTH) {
    if (this.counts[0] === 0) return '';
    let depth = 1;
    while (depth < maxDepth && 16 ** depth < this.counts[0]) depth++;
    const from = LEVEL_START[depth] * HASH_BYTES;
    return this.hashes.toString('base64', from, from + 16 ** depth * HASH_BYTES);
  }

  /** Every key where this tree differs from a summary of another; null when it is not a summary. */
  keysBeyond(summary) {
    const theirs = Buffer.from(summary, 'base64');
    for (let depth = 1; depth <= TREE_DEPTH; depth++) {
      if (theirs.length !== 16 ** depth * HASH_BYTES) continue;
      const out = [];
      for (let pos = 0; pos < 16 ** depth; pos++) {
        const at = (LEVEL_START[depth] + pos) * HASH_BYTES;
        if (theirs.compare(this.hashes, at, at + HASH_BYTES, pos * HASH_BYTES, (pos + 1) * HASH_BYTES) === 0) continue;
        for (const k of this.keysUnder(pos.toString(16).padStart(depth, '0'))) out.push(k);
      }
      return out;
    }
    return null;
  }

  /** Every key under a prefix, unordered. */
  keysUnder(prefix) {
    const at = locate(prefix);
    if (!at) return [];
    const shift = 4 * (TREE_DEPTH - at.level);
    const out = [];
    for (let leaf = at.pos << shift; leaf < (at.pos + 1) << shift; leaf++) {
      const keys = this.leaves.get(leaf);
      if (keys) out.push(...keys.keys());
    }
    return out;
  }
}

module.exports = { KeyTree, HASH_BYTES };
