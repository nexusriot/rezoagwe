'use strict';
const {randomUUID}=require('node:crypto');
const W=require('../proto/wire');
const {representable}=require('./kvstore');
const V=require('../proto/value');
const {StoreRefusal}=require('./refusal');
const {normalizeTyped}=require('../proto/typed');
/** What a reader sees is compared: the same private value is never encrypted the same way twice, and an older backup may have it in plain. */
function sameValue(store, a, b) {
  if (a.value === b.value) return true;
  if (a.type) return false;
  const [x, y] = [a, b].map((u) => store.reveal(u.key, '', u.value));
  return x.private !== 'locked' && y.private !== 'locked' && x.value === y.value;
}

function shownValue(store, u) {
  const { value, private: state } = u.type ? { value: u.value } : store.reveal(u.key, '', u.value || '');
  return state === 'locked' ? '(private)' : V.describeValue(value || '');
}

class RestorePlans {
  constructor(){this.plans=new Map();this.jobs=[];}
  preview(engine,backup,{deleteMissing=false,allowCrossCluster=false}={}){
    if(!backup||!Array.isArray(backup.entries))throw new Error('Backup must contain an entries array');
    if(backup.cluster!==engine.config.cluster&&!allowCrossCluster)throw new Error(`Backup cluster ${backup.cluster} differs from ${engine.config.cluster}; allow cross-cluster restore explicitly`);
    const desired=new Map();
    for(const raw of backup.entries){
      if(!raw||!['set','delete'].includes(raw.action)||typeof raw.key!=='string'||!representable(raw.key)||(raw.value!==undefined&&typeof raw.value!=='string')||(raw.enc===undefined&&!representable(raw.value||''))||(raw.expires_at!==undefined&&(!Number.isSafeInteger(raw.expires_at)||raw.expires_at<0)))throw new Error('Invalid backup entry');
      if(desired.has(raw.key))throw new Error(`Duplicate key: ${raw.key}`);
      let u;try{u=W.decodeKVUpdate(raw);}catch{throw new Error('Invalid backup entry');}
      if(u.type&&u.action==='set'){try{u.value=normalizeTyped(u.type,u.value);}catch{throw new Error('Invalid backup entry');}}
      if(u.action==='set'&&u.expiresAt&&u.expiresAt<=Math.floor(engine.now()/1000)){u.action='delete';u.value='';u.expiresAt=0;}
      desired.set(u.key,u);
    }
    const current=new Map(engine.store.updates().map(u=>[u.key,u]));
    if(deleteMissing)for(const key of current.keys())if(!desired.has(key))desired.set(key,{key,action:'delete',value:'',expiresAt:0});
    const items=[];
    for(const [key,to] of desired){
      const from=current.get(key)||null;
      if(from&&from.action===to.action&&(to.action==='delete'||((from.type||'')===(to.type||'')&&sameValue(engine.store,from,to)&&from.expiresAt===to.expiresAt)))continue;
      items.push({key,current:from,desired:to,change:to.action==='delete'?'delete':from?'overwrite':'add'});
    }
    items.sort((a,b)=>W.compareWireStrings(a.key,b.key));
    const plan={id:randomUUID(),nodeId:engine.nodeId,cluster:engine.config.cluster,source:backup.node,sourceCluster:backup.cluster,created:Date.now(),items};
    while(this.plans.size>=4)this.plans.delete(this.plans.keys().next().value);
    this.plans.set(plan.id,plan);return this.page(engine,plan.id,0);
  }
  plan(engine,id){const p=this.plans.get(id);if(!p||Date.now()-p.created>600000||p.nodeId!==engine.nodeId||p.cluster!==engine.config.cluster)throw new Error('Restore preview expired or profile changed; preview again');return p;}
  page(engine,id,offset=0){const p=this.plan(engine,id);offset=Math.max(0,Math.floor(Number(offset)||0));
    const preview=u=>{if(!u)return null;const value=shownValue(engine.store,u);return {...u,value:value.slice(0,512),truncated:value.length>512};};
    return {id,source:p.source,sourceCluster:p.sourceCluster,total:p.items.length,offset,next:offset+100<p.items.length?offset+100:-1,
      items:p.items.slice(offset,offset+100).map(i=>({...i,current:preview(i.current),desired:preview(i.desired)}))};
  }
  detail(engine,id,key){const item=this.plan(engine,id).items.find(i=>i.key===key);if(!item)throw new Error('Unknown preview key');const shown=u=>u&&{...u,value:shownValue(engine.store,u)};return {...item,current:shown(item.current),desired:shown(item.desired)};}
  select(engine, id, keys) {
    const p = this.plan(engine, id);
    if (keys === null) return p.items;
    const selected = new Set(keys);
    const items = p.items.filter((i) => selected.has(i.key));
    if (items.length !== selected.size) throw new Error('Key outside preview');
    return items;
  }

  /** Applies up to 500 selected keys, and resolves when they are done. */
  async apply(engine, id, keys) {
    const items = this.select(engine, id, keys);
    if (!items.length || items.length > 500) throw new Error('Select 1–500 keys');
    const floor = await repairFloor(engine, items.length);
    const report = { restored: 0, changed: 0, refused: 0, items: [] };
    for (const item of items) {
      const { status } = await applyItem(engine, item, floor);
      const name = status === STATUS.REWRITTEN ? 'restored' : status;
      report[name]++;
      report.items.push({ key: item.key, status: name });
    }
    engine.publishEntries();
    report.after = await engine.checkConsistency();
    return report;
  }

  /**
   * Applies the given keys of a preview, or every one when keys is null, in the
   * background. One job runs at a time.
   */
  start(engine, id, keys = null) {
    engine.requireWriter();
    const items = this.select(engine, id, keys);
    if (!items.length) throw new Error('Select at least one key to restore');
    if (this.running()) throw new Error('Another restore is running; wait for it or cancel it');
    const job = new RestoreJob(engine, this.plan(engine, id), items);
    this.jobs.push(job);
    if (this.jobs.length > KEPT_JOBS) this.jobs.shift();
    job.begin();
    return job;
  }

  running() {
    return this.jobs.find((j) => j.state === 'running') || null;
  }

  /** The newest job of this profile, or null. */
  latest(engine) {
    return this.jobs.filter((j) => j.nodeId === engine.nodeId).pop() || null;
  }

  job(engine, id) {
    const job = this.jobs.find((j) => j.id === id && j.nodeId === engine.nodeId);
    if (!job) throw new Error('No such restore job in this profile');
    return job;
  }
}

/** The names Go uses, so saved results read the same from either. */
const STATUS = {
  REWRITTEN: 'rewritten', CHANGED: 'changed', REFUSED: 'refused', PENDING: 'pending', NOT_ATTEMPTED: 'not-attempted',
};
const KEPT_JOBS = 4;
const PAGE = 100;
// Each write is a datagram to every peer. Unpaced, a large restore overruns
// their socket buffers and leaves most of the work to anti-entropy; it would
// also hold up everything else this process does.
const BURST = 50;
const PAUSE_MS = 10;

/** The counter a restored version must exceed for reachable peers to take it. */
async function repairFloor(engine, writes) {
  const before = await engine.checkConsistency();
  // A peer's clock is its own claim; one at the protocol maximum would leave no
  // version to write.
  const clocks = before.peers.filter((p) => p.reachable && p.clock < Number.MAX_SAFE_INTEGER).map((p) => p.clock);
  const floor = clocks.reduce((a, b) => Math.max(a, b), engine.store.clock);
  if (!Number.isSafeInteger(floor) || floor + writes > Number.MAX_SAFE_INTEGER) throw new Error('Version counter exhausted');
  return floor;
}

/** Writes one key, if it still reads as it did in the preview, and replicates it. */
async function applyItem(engine, item, floor) {
  engine.requireWriter(); // the role can change while a restore runs
  const { store } = engine;
  try {
    engine.requireWriter(item.key);
  } catch (e) {
    return { key: item.key, status: STATUS.REFUSED, error: e.message }; // a write rule, which holds for this key alone
  }
  const now = store.updatesFor([item.key])[0] || null;
  if (JSON.stringify(now) !== JSON.stringify(item.current)) {
    return { key: item.key, status: STATUS.CHANGED, error: 'the key changed since the preview' };
  }
  store.clock = Math.max(store.clock, floor);
  const to = item.desired;
  const update = to.action === 'delete' ? store.remove(item.key)
    : store.write(item.key, to.value, { expiresAt: to.expiresAt, type: to.type, replace: true });
  if (!update) {
    const why = to.action === 'delete' ? null : store.admitWrite(item.key, to.value);
    return { key: item.key, status: STATUS.REFUSED, error: why ? StoreRefusal.explain(why) : 'the store refused it' };
  }
  engine.metrics.kvLocalWrites++;
  await engine.replicate(update);
  return { key: item.key, status: STATUS.REWRITTEN, version: `${update.version.counter}.${update.version.node}` };
}

/**
 * A restore of any size. Cancelling takes effect between keys, and what was
 * already written stays written.
 */
class RestoreJob {
  constructor(engine, plan, items) {
    Object.assign(this, {
      id: randomUUID(), planId: plan.id, nodeId: engine.nodeId, cluster: engine.config.cluster,
      source: plan.source, sourceCluster: plan.sourceCluster,
      state: 'running', phase: 'preparing', startedAt: Date.now(), finishedAt: 0,
      total: items.length, processed: 0, restored: 0, changed: 0, refused: 0, notAttempted: 0,
      applied: false, converged: false, peers: 0, error: '',
      outcomes: items.map((i) => ({ key: i.key, status: STATUS.PENDING })),
    });
    this.engine = engine;
    this.items = items;
    this.cancelled = false;
  }

  begin() {
    /** Settles once nothing more will be written. */
    this.written = this.write();
    /** Settles once the job has ended, replica comparison included. */
    this.finished = this.written.then(() => this.compare());
  }

  cancel() { this.cancelled = true; }

  async write() {
    try {
      const floor = await repairFloor(this.engine, this.total);
      this.phase = 'writing';
      for (const item of this.items) {
        if (this.cancelled) break;
        if (this.processed && this.processed % BURST === 0) {
          await new Promise((r) => { setTimeout(r, PAUSE_MS); });
          if (this.cancelled) break;
        }
        const outcome = await applyItem(this.engine, item, floor);
        this.outcomes[this.processed++] = outcome;
        if (outcome.status === STATUS.REWRITTEN) this.restored++;
        else if (outcome.status === STATUS.CHANGED) this.changed++;
        else this.refused++;
      }
    } catch (e) {
      // Reported with the job: what was written before it still has to be known.
      this.error = e.message;
    }
    this.applied = this.restored === this.total;
    this.items = null; // the values are no longer needed
    this.engine.publishEntries();
    if (this.processed < this.total) {
      this.notAttempted = this.total - this.processed;
      for (let i = this.processed; i < this.total; i++) this.outcomes[i].status = STATUS.NOT_ATTEMPTED;
      this.end(this.error ? 'failed' : 'cancelled');
    }
  }

  async compare() {
    if (this.state !== 'running') return;
    this.phase = 'comparing';
    try {
      const after = await this.engine.checkConsistency();
      this.peers = after.peers.length;
      this.converged = after.converged && after.peers.every((p) => p.reachable);
    } catch (e) {
      this.error = `replicas not compared: ${e.message}`;
    }
    this.end('done');
  }

  end(state) {
    this.state = state;
    this.phase = '';
    this.finishedAt = Date.now();
    const what = state === 'done' ? 'restored' : `restore ${state} after writing`;
    this.engine.logActivity(`${what} ${this.restored} of ${this.total} key(s) from a backup `
      + `(${this.changed} changed since the preview, ${this.refused} refused)`);
    this.engine = null;
  }

  /** The job with one page of its results, only those with a status if one is given. */
  view({ offset = 0, status = '' } = {}) {
    const matching = status ? this.outcomes.filter((o) => o.status === status) : this.outcomes;
    const from = Math.max(0, Math.floor(Number(offset) || 0));
    return {
      id: this.id, source: this.source, sourceCluster: this.sourceCluster, cluster: this.cluster,
      state: this.state, phase: this.phase, startedAt: this.startedAt, finishedAt: this.finishedAt, error: this.error,
      total: this.total, processed: this.processed, restored: this.restored, changed: this.changed,
      refused: this.refused, notAttempted: this.notAttempted,
      applied: this.applied, converged: this.converged, peers: this.peers,
      status, matched: matching.length, offset: from, next: from + PAGE < matching.length ? from + PAGE : -1,
      items: matching.slice(from, from + PAGE),
    };
  }

  /** Every result under Go's field names. It names keys but holds no values. */
  results() {
    if (this.state === 'running') throw new Error('The restore is still running; save its results once it ends');
    return {
      id: this.id, plan_id: this.planId, cluster: this.cluster, node_id: this.nodeId,
      source_cluster: this.sourceCluster, source_node: this.source, state: this.state, error: this.error || undefined,
      started_at: Math.floor(this.startedAt / 1000), finished_at: Math.floor(this.finishedAt / 1000),
      total: this.total, processed: this.processed, restored: this.restored, changed: this.changed,
      refused: this.refused, not_attempted: this.notAttempted, applied: this.applied, converged: this.converged,
      items: this.outcomes,
    };
  }
}

module.exports = { RestorePlans };
