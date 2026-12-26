'use strict';

// testdata/vectors.json is run by all three implementations; the Go runner
// (pkg/discovery/model/vectors_test.go) is the one that writes it.

const test = require('node:test');
const assert = require('node:assert');
const fs = require('node:fs');
const path = require('node:path');

const T = require('../src/proto/typed');
const W = require('../src/proto/wire');
const { describeValue } = require('../src/proto/value');
const { KvStore } = require('../src/core/kvstore');

const vectors = JSON.parse(fs.readFileSync(path.join(__dirname, '../../testdata/vectors.json'), 'utf8'));

function runTyped(v) {
  switch (v.op) {
    case 'normalize': return T.normalizeTyped(v.type, v.a);
    case 'merge': return T.mergeTyped(v.type, v.a, v.b || '');
    case 'incr': return T.incrementCounter(v.a, v.node, v.by || 0);
    case 'add': return T.addToSet(v.a, v.node, v.arg || '');
    // The Go function returns the state unchanged when the element is absent.
    case 'remove': return T.removeFromSet(v.a, v.arg || '') ?? v.a;
    case 'hset': return T.setField(v.a, v.node, v.arg || '', v.to || '');
    case 'hdel': return T.removeField(v.a, v.node, v.arg || '') ?? v.a;
    default: throw new Error(`unknown op ${v.op}`);
  }
}

for (const [i, v] of vectors.typed.entries()) {
  test(`typed vector ${i}: ${v.op} ${v.type}`, () => {
    if (v.error) {
      assert.throws(() => runTyped(v), (e) => e instanceof T.BadTypedState || e instanceof T.CountOverflow);
      return;
    }
    const out = runTyped(v);
    assert.strictEqual(out, v.out);
    assert.strictEqual(T.renderTyped(v.type, out), v.view);
  });
}

function runStep(kv, st) {
  const landed = ({ update, refusal }) => [!!update, refusal];
  const u = st.update && W.decodeKVUpdate(st.update);
  let r;
  switch (st.op) {
    case 'set': {
      const refusal = kv.admit(st.key, st.value || '') || (kv.wrongType(st.key) ? 'wrong-type' : null);
      r = [!!kv.write(st.key, st.value || ''), refusal];
      break;
    }
    case 'delete': r = [!!kv.remove(st.key), null]; break;
    case 'incr': r = landed(kv.increment(st.key, st.by || 0)); break;
    case 'add': r = landed(kv.addElement(st.key, st.value || '')); break;
    case 'remove': r = landed(kv.removeElement(st.key, st.value || '')); break;
    case 'hset': r = landed(kv.setField(st.key, st.value || '', st.to || '')); break;
    case 'hdel': r = landed(kv.removeField(st.key, st.value || '')); break;
    case 'apply': { const o = kv.applyWithReason(u); r = [o.applied, o.refusal]; break; }
    case 'sweep': r = [kv.sweepExpired() > 0, null]; break;
    default: throw new Error(`unknown op ${st.op}`);
  }
  return r[1] ? r[1].replaceAll('-', '_') : r[0] ? 'applied' : 'stale';
}

for (const s of vectors.scenarios) {
  test(`scenario: ${s.name}`, () => {
    const limits = s.limits ? { maxValueBytes: s.limits.max_value_bytes || 0, maxKeys: s.limits.max_keys || 0 } : {};
    const kv = new KvStore('self', { nowSec: () => 1_800_000_000, limits });
    kv.tree(); // so that what is compared below was maintained, not built at the end
    assert.deepStrictEqual(s.steps.map((st) => runStep(kv, st)), s.steps.map((st) => st.result));
    assert.strictEqual(kv.clock, s.expect.clock);
    assert.deepStrictEqual(kv.updates().map(W.encodeKVUpdate), s.expect.entries);
    assert.deepStrictEqual(Object.fromEntries(kv.entries().map((e) => [e.key, describeValue(e.value)])), s.expect.views);
    assert.deepStrictEqual(kv.fingerprint(16, 2).buckets, s.expect.fingerprint);

    const walk = (prefix) => {
      const n = kv.treeNode(prefix);
      if (n.keys === 0) return [];
      return [n, ...(prefix.length < W.TREE_DEPTH ? [...'0123456789abcdef'].flatMap((d) => walk(prefix + d)) : [])];
    };
    assert.deepStrictEqual(walk(''), s.expect.tree.map((n) => ({ prefix: '', ...n })));

    assert.equal(kv.tree().summary(), s.expect.summary);
    assert.deepStrictEqual(kv.updates(s.expect.summary), []);

    const reloaded = new KvStore('self', { nowSec: () => 1_800_000_000 });
    const saved = JSON.parse(JSON.stringify(kv.snapshotState()));
    reloaded.loadState(saved.clock, saved.entries);
    assert.deepStrictEqual(reloaded.updates(), kv.updates());
    assert.deepStrictEqual(reloaded.treeNode(''), kv.treeNode(''));
  });
}
