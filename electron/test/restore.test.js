'use strict';

const test = require('node:test');
const assert = require('node:assert/strict');
const { NodeEngine } = require('../src/core/node-engine');
const { RestorePlans } = require('../src/core/restore');

test('restore preview selects keys and refuses concurrent additions',async()=>{
 const e=new NodeEngine({cluster:'test'},null);e.store.write('old','current');e.store.write('extra','keep');
 const plans=new RestorePlans(),p=plans.preview(e,{cluster:'test',entries:[{key:'old',value:'backup',action:'set'},{key:'new',value:'new',action:'set'}]},{deleteMissing:true});assert.equal(p.total,3);assert.equal(e.store.get('old'),'current');
 e.store.write('new','concurrent');const report=await plans.apply(e,p.id,['old','new']);assert.equal(report.restored,1);assert.equal(report.changed,1);assert.equal(e.store.get('new'),'concurrent');assert.equal(e.store.get('extra'),'keep');assert.throws(()=>plans.preview(e,{cluster:'other',entries:[]}));
});

const settle = () => new Promise((r) => { setImmediate(r); });
const backup = (keys) => ({ cluster: 'test', entries: Array.from({ length: keys }, (_, i) => ({ key: `k${String(i).padStart(5, '0')}`, value: 's3cret', action: 'set' })) });
async function writing(job) { while (!job.processed) await settle(); }

test('a restore job has no 500 key limit, and keeps a concurrent write', async () => {
  const e = new NodeEngine({ cluster: 'test' }, null);
  const plans = new RestorePlans();
  const p = plans.preview(e, backup(700));
  e.store.write('k00003', 'concurrent');
  await assert.rejects(plans.apply(e, p.id, backup(700).entries.map((x) => x.key)), /1–500/);
  const job = plans.start(e, p.id, null);
  assert.equal(job.view().state, 'running');
  assert.throws(() => plans.start(e, p.id, null), /Another restore/);
  assert.throws(() => job.results(), /still running/);
  await job.finished;
  const v = job.view({ offset: 600 });
  assert.deepEqual([v.state, v.restored, v.changed, v.processed, v.applied, v.converged], ['done', 699, 1, 700, false, true]);
  assert.equal(v.items.length, 100);
  assert.equal(v.next, -1);
  assert.deepEqual(job.view({ status: 'changed' }).items.map((i) => i.key), ['k00003']);
  assert.equal(e.store.get('k00003'), 'concurrent');
  assert.equal(e.store.get('k00699'), 's3cret');
  const saved = JSON.stringify(job.results());
  assert.ok(!saved.includes('s3cret'), 'saved results hold values');
  assert.equal(job.results().items.length, 700);
});

test('cancelling a restore job reports exactly what was written', async () => {
  const e = new NodeEngine({ cluster: 'test' }, null);
  const plans = new RestorePlans();
  const job = plans.start(e, plans.preview(e, backup(5000)).id, null);
  await writing(job);
  job.cancel();
  await job.finished;
  const v = job.view({ status: 'not-attempted' });
  assert.equal(v.state, 'cancelled');
  assert.ok(v.restored > 0 && v.notAttempted > 0);
  assert.equal(v.restored + v.notAttempted, 5000);
  assert.equal(v.matched, v.notAttempted);
  assert.equal(e.store.updates().length, v.restored);
  assert.equal(v.applied, false);
  assert.equal(plans.preview(e, backup(5000)).total, v.notAttempted);
});

test('a refused key says why, and an engine failure still reports the rest', async () => {
  const e = new NodeEngine({ cluster: 'test', limits: { maxValueBytes: 3, maxKeys: 0 } }, null);
  const plans = new RestorePlans();
  let job = plans.start(e, plans.preview(e, backup(1)).id, null);
  await job.finished;
  assert.equal(job.view().items[0].status, 'refused');
  assert.match(job.view().items[0].error, /limit/);
  const f = new NodeEngine({ cluster: 'test' }, null);
  let calls = 0;
  f.replicate = async () => { if (++calls === 3) throw new Error('socket gone'); };
  job = plans.start(f, plans.preview(f, backup(10)).id, null);
  await job.finished;
  assert.equal(job.view().state, 'failed');
  assert.match(job.view().error, /socket gone/);
});

test('a job belongs to its profile', async () => {
  const a = new NodeEngine({ cluster: 'test' }, null);
  const b = new NodeEngine({ cluster: 'test' }, null);
  const plans = new RestorePlans();
  const p = plans.preview(a, backup(1));
  assert.throws(() => plans.start(b, p.id, null), /profile changed/);
  assert.throws(() => plans.start(a, p.id, ['other']), /outside/);
  assert.throws(() => plans.start(a, p.id, []), /at least one/);
  const job = plans.start(a, p.id, ['k00000']);
  await job.finished;
  assert.equal(plans.latest(a), job);
  assert.equal(plans.latest(b), null);
  assert.throws(() => plans.job(b, job.id), /No such/);
});
