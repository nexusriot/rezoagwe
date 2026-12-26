'use strict';

const { compareWireStrings } = require('../proto/wire');

/**
 * Every key of the store in order, tombstones included; Go's model/keyindex.go.
 * Changes are noted as they come and folded in when somebody next reads it, so a
 * burst of writes costs one pass over the keys and a page of a listing no sort.
 */
class KeyIndex {
  constructor(keys = []) {
    this.sorted = [...keys].sort(compareWireStrings); // never changed in place: readers keep it
    this.added = new Set();
    this.gone = new Set();
  }

  /** A key that was not there before. */
  put(key) {
    if (!this.gone.delete(key)) this.added.add(key);
  }

  drop(key) {
    if (!this.added.delete(key)) this.gone.add(key);
  }

  keys() {
    if (!this.added.size && !this.gone.size) return this.sorted;
    const added = [...this.added].sort(compareWireStrings);
    const out = [];
    let i = 0;
    for (const k of this.sorted) {
      while (i < added.length && compareWireStrings(added[i], k) < 0) out.push(added[i++]);
      if (!this.gone.has(k)) out.push(k);
    }
    while (i < added.length) out.push(added[i++]);
    this.sorted = out;
    this.added.clear();
    this.gone.clear();
    return out;
  }
}

/** The position of the first key that sorts after one. */
function firstAfter(keys, key) {
  let lo = 0;
  let hi = keys.length;
  while (lo < hi) {
    const mid = (lo + hi) >>> 1;
    if (compareWireStrings(keys[mid], key) <= 0) lo = mid + 1;
    else hi = mid;
  }
  return lo;
}

module.exports = { KeyIndex, firstAfter };
