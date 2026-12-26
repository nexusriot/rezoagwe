/* eslint-env browser */
'use strict';

/**
 * The window onto a running node.
 *
 * Screens are mounted once and patched afterwards rather than rebuilt on every
 * event: a node emits on every gossip tick, and rebuilding would take the focus
 * out of the chat composer and the settings form roughly twice a second.
 */

const api = window.rezoagwe;
const S = window.Shared;
const G = window.Graph;

window.__errors = [];
window.addEventListener('error', (e) => window.__errors.push(String(e.message)));
window.addEventListener('unhandledrejection', (e) => window.__errors.push(String(e.reason)));

const state = {
  settings: null,
  status: { running: false, peers: 0, keys: 0, tombstones: 0, uptimeSec: 0, addr: '', nick: '', cluster: '' },
  entries: [],
  peers: [],
  members: null,
  chat: [],
  activity: [],
  metrics: null,
  topology: { nodes: [], links: [] },
  bootstrapStatus: { running: false, port: 0, nodes: 0, uptimeSec: 0 },
  bootstrapRoster: [],
  diag: null,
  version: '',
};

const ui = {
  screen: 'keys',
  split: false,
  splitAvailable: false,
  filter: '',
  notice: null,
  graph: { scale: 1, panX: 0, panY: 0, selected: null },
  chatDraft: '',
};

const nowSec = () => Math.floor(Date.now() / 1000);

// ---- tiny DOM helper --------------------------------------------------------

function h(tag, attrs, ...children) {
  const el = document.createElement(tag);
  for (const [k, v] of Object.entries(attrs || {})) {
    if (v === null || v === undefined || v === false) continue;
    if (k === 'class') el.className = v;
    else if (k === 'text') el.textContent = v;
    else if (k === 'html') throw new Error('refusing to set innerHTML');
    else if (k.startsWith('on') && typeof v === 'function') el.addEventListener(k.slice(2), v);
    else if (k === 'color') el.style.color = v;
    else if (k === 'value') el.value = v;
    else if (k === 'checked') el.checked = !!v;
    else el.setAttribute(k, String(v));
  }
  for (const child of children.flat()) {
    if (child === null || child === undefined || child === false) continue;
    el.append(typeof child === 'string' || typeof child === 'number' ? String(child) : child);
  }
  return el;
}

const clear = (el) => {
  while (el.firstChild) el.removeChild(el.firstChild);
  return el;
};

/**
 * Appends children, skipping the absent ones.
 *
 * Element.append turns a null into the text "null", so a conditional child has
 * to be filtered rather than passed through — the header printed the word for
 * every chip it was not showing.
 */
const add = (parent, ...children) => {
  for (const child of children.flat()) {
    if (child === null || child === undefined || child === false) continue;
    parent.append(child);
  }
  return parent;
};

function toast(kind, text) {
  const box = document.getElementById('toasts');
  const node = h('div', { class: `toast ${kind}`, text });
  box.append(node);
  setTimeout(() => node.remove(), 6000);
}

// ---- modal ------------------------------------------------------------------

function openModal(build) {
  const root = document.getElementById('modal-root');
  clear(root);
  const close = () => clear(root);
  const backdrop = h('div', {
    class: 'modal-backdrop',
    onclick: (e) => {
      if (e.target === backdrop) close();
    },
  });
  const modal = h('div', { class: 'modal' });
  backdrop.append(modal);
  root.append(backdrop);
  build(modal, close);
  // Escape closes: a dialog that can only be dismissed by hitting the right
  // button is a trap when the button is off screen.
  const onKey = (e) => {
    if (e.key === 'Escape') {
      close();
      document.removeEventListener('keydown', onKey);
    }
  };
  document.addEventListener('keydown', onKey);
  const first = modal.querySelector('input, textarea, button');
  if (first) first.focus();
  return close;
}

// ---- backups ----------------------------------------------------------------

const passwordField = (label) => {
  const input = h('input', { type: 'password' });
  return { input, field: h('label', { class: 'field' }, h('span', { text: label }), input) };
};

function exportDialog() {
  openModal((modal, close) => {
    const first = passwordField('Password (blank = not encrypted)');
    const again = passwordField('Password again');
    const problem = h('div', { class: 'hint' });
    modal.append(h('h2', { text: 'Export the store' }), first.field, again.field,
      h('div', { class: 'hint', text: 'Without this password the file cannot be opened, by anyone. The Android app and '
        + 'rezoagwectl open it with the same one.' }), problem,
      h('div', { class: 'actions' },
        h('button', { class: 'btn', type: 'button', text: 'Cancel', onclick: close }),
        h('button', {
          class: 'btn primary', type: 'button', text: 'Export',
          onclick: () => {
            if (first.input.value !== again.input.value) {
              problem.textContent = 'The passwords differ.';
              return;
            }
            close();
            api.store.export(first.input.value);
          },
        })));
  });
}

async function importBackup(asLocalWrites, password) {
  const result = await api.store.import(asLocalWrites, password);
  if (!result || !result.needsPassword) return;
  openModal((modal, close) => {
    const { input, field } = passwordField('Password');
    modal.append(h('h2', { text: 'This file is encrypted' }), field,
      h('div', { class: 'hint', text: result.wrong ? 'That is not its password.' : S.BACKUP_PASSWORD_HINT }),
      h('div', { class: 'actions' },
        h('button', { class: 'btn', type: 'button', text: 'Cancel', onclick: close }),
        h('button', {
          class: 'btn primary', type: 'button', text: 'Open',
          onclick: () => {
            close();
            importBackup(asLocalWrites, input.value);
          },
        })));
  });
}

// ---- key dialog -------------------------------------------------------------

function keyDialog({ title, entry, keyEditable, guardHint, onSave }) {
  openModal((modal, close) => {
    const keyInput = h('input', { type: 'text', value: entry ? entry.key : '', disabled: !keyEditable });
    const valueInput = h('textarea', { rows: 4 }, entry ? entry.value : '');
    const remaining = entry && entry.expiresAt ? Math.max(0, entry.expiresAt - nowSec()) : 0;
    const ttlInput = h('input', { type: 'number', min: '0', value: remaining ? String(remaining) : '' });
    const guardInput = h('input', { type: 'checkbox' });
    const copiesInput = h('input', { type: 'number', min: '0', value: '' });

    modal.append(
      h('h2', { text: title }),
      h('label', { class: 'field' }, h('span', { text: 'Key' }), keyInput),
      h('label', { class: 'field' }, h('span', { text: 'Value' }), valueInput),
      h('label', { class: 'field' },
        h('span', { text: 'TTL in seconds (blank = never expires)' }), ttlInput),
      h('label', { class: 'field' },
        h('span', { text: 'Wait until this many other nodes saved it (blank = do not wait)' }), copiesInput),
      h('label', { class: 'check' }, guardInput, guardHint),
      h('div', { class: 'hint', text: entry && entry.version
        ? `Guarding compares against v${entry.version.counter}, the version shown when this opened.`
        : 'Guarding refuses the write if the key already exists.' }),
      h('div', { class: 'actions' },
        h('button', { class: 'btn', type: 'button', onclick: close, text: 'Cancel' }),
        h('button', {
          class: 'btn primary',
          type: 'button',
          text: 'Save',
          onclick: async () => {
            const key = keyInput.value.trim();
            if (!key) return;
            close();
            await onSave({
              key,
              value: valueInput.value,
              ttlSeconds: Number(ttlInput.value) || 0,
              guard: guardInput.checked,
              copies: Math.floor(Number(copiesInput.value)) || 0,
            });
          },
        })),
    );
  });
}

/** Stores a file as a value, after saying how large it is. */
async function fileDialog(onSave) {
  const file = await api.kv.pickFile();
  if (!file) return;
  openModal((modal, close) => {
    const keyInput = h('input', { type: 'text', value: file.name });
    const copiesInput = h('input', { type: 'number', min: '0', value: '' });
    const large = h('input', { type: 'checkbox' });
    const store = h('button', {
      class: 'btn primary', type: 'button', text: 'Store', disabled: file.large,
      onclick: async () => {
        const key = keyInput.value.trim();
        if (!key) return;
        close();
        await onSave({ key, large: large.checked, copies: Math.floor(Number(copiesInput.value)) || 0 });
      },
    });
    large.addEventListener('change', () => { store.disabled = !large.checked; });
    modal.append(
      h('h2', { text: `Store ${file.name}` }),
      h('div', { class: 'kv-meta my8', text: `${S.formatBytes(file.size)}. Replaces what the key holds now.` }),
      h('label', { class: 'field' }, h('span', { text: 'Key' }), keyInput),
      h('label', { class: 'field' },
        h('span', { text: 'Wait until this many other nodes saved it (blank = do not wait)' }), copiesInput));
    if (file.large) modal.append(h('label', { class: 'check' }, large, S.LARGE_FILE_HINT));
    modal.append(h('div', { class: 'actions' },
      h('button', { class: 'btn', type: 'button', onclick: close, text: 'Cancel' }), store));
    keyInput.focus();
  });
}

/** Asks every peer to save a value, and lists what each of them said. */
function savedWhereDialog(key) {
  openModal((modal, close) => {
    const synced = h('input', { type: 'checkbox' });
    const body = h('div', { class: 'my8' });
    const ask = async () => {
      clear(body).append(h('div', { class: 'empty', text: 'Asking every node…' }));
      let lines;
      try {
        lines = S.describeConfirmation(await api.kv.confirm({ key, synced: synced.checked }));
      } catch (e) {
        lines = [e.message || String(e)];
      }
      clear(body).append(...lines.map((text) => h('div', { class: 'history-entry', text })));
    };
    synced.addEventListener('change', ask);
    modal.append(h('h2', { text: `Who has saved ${S.displayKey(key)}` }),
      h('label', { class: 'check' }, synced, 'Count only copies that survive a power cut'), body,
      h('div', { class: 'hint', text: 'Nodes that lack the value are sent it. This is no vote: while the cluster is split, each '
        + 'side can save another value for the key.' }),
      h('div', { class: 'actions' }, h('button', { class: 'btn', type: 'button', onclick: close, text: 'Close' })));
    ask();
  });
}

/** Changes a map field by field; without an entry it makes a new one. */
function mapDialog(entry, onDone) {
  openModal((modal, close) => {
    const keyInput = h('input', { type: 'text', value: entry ? entry.key : '', disabled: !!entry });
    const name = h('input', { type: 'text' });
    const value = h('textarea', { rows: 3 });
    const run = (op, field, arg) => async () => {
      const key = entry ? entry.key : keyInput.value.trim();
      if (!key || !field()) return;
      close();
      await onDone(await api.kv.operate({ key, op, field: field(), arg: arg ? arg() : undefined }), key);
    };
    modal.append(h('h2', { text: entry ? `Change ${entry.key}` : 'New map' }));
    if (!entry) modal.append(h('label', { class: 'field' }, h('span', { text: 'Key' }), keyInput));
    for (const [field, held] of entry ? Object.entries(JSON.parse(entry.value)) : []) {
      modal.append(h('div', { class: 'map-field' },
        h('div', { class: 'grow' }, h('div', { class: 'kv-key', text: S.displayKey(field) }), h('div', { class: 'kv-value', text: S.displayValue(held) })),
        h('button', {
          class: 'btn tiny', type: 'button', text: 'Edit',
          onclick: () => { name.value = field; value.value = held; value.focus(); },
        }),
        h('button', { class: 'btn tiny danger', type: 'button', text: 'Remove', onclick: run('hdel', () => field) })));
    }
    modal.append(
      h('label', { class: 'field' }, h('span', { text: 'Field' }), name),
      h('label', { class: 'field' }, h('span', { text: 'Value' }), value),
      h('div', { class: 'hint', text: 'Other fields changed elsewhere at the same time are kept; of two values for one field the later wins.' }),
      h('div', { class: 'actions' },
        h('button', { class: 'btn', type: 'button', onclick: close, text: 'Cancel' }),
        h('button', { class: 'btn primary', type: 'button', text: 'Set field', onclick: run('hset', () => name.value, () => value.value) })));
    (entry ? name : keyInput).focus();
  });
}

/** A counter or a set is changed by an operation, which merges with everyone else's, not by a new value. */
function operateDialog(entry, onDone) {
  openModal((modal, close) => {
    const counter = entry.type === 'counter';
    const input = h('input', { type: counter ? 'number' : 'text', value: counter ? '1' : '' });
    const run = (op) => async () => {
      if (!input.value) return;
      close();
      await onDone(await api.kv.operate({ key: entry.key, op, arg: counter ? Number(input.value) : input.value }));
    };
    modal.append(
      h('h2', { text: `Change ${entry.key}` }),
      h('div', { class: 'kv-value', text: S.displayValue(entry.value) }),
      h('label', { class: 'field' },
        h('span', { text: counter ? 'Add this amount (negative to subtract)' : 'Element' }), input),
      h('div', { class: 'hint', text: 'Changes made on other nodes at the same time are kept too.' }),
      h('div', { class: 'actions' },
        h('button', { class: 'btn', type: 'button', onclick: close, text: 'Cancel' }),
        counter ? null : h('button', { class: 'btn', type: 'button', onclick: run('remove'), text: 'Remove' }),
        h('button', { class: 'btn primary', type: 'button', onclick: run(counter ? 'incr' : 'add'), text: 'Add' })),
    );
  });
}

function historyDialog(key) {
  openModal(async (modal, close) => {
    modal.append(h('h2', { text: `History of ${key}` }));
    const body = h('div', {}, h('div', { class: 'empty', text: 'Loading…' }));
    modal.append(body, h('div', { class: 'actions' },
      h('button', { class: 'btn', type: 'button', onclick: close, text: 'Close' })));
    const [history, signature] = await Promise.all([api.node.history(key), api.kv.signature(key)]);
    clear(body);
    if (signature) body.append(h('div', { class: 'kv-meta my8', text: S.describeSignature(signature) }));
    if (!history.length) {
      body.append(h('div', { class: 'empty', text: 'No recorded versions.' }));
      return;
    }
    // Newest first: the last thing that happened is what you came for.
    for (const entry of [...history].reverse()) {
      body.append(h('div', { class: 'history-entry' },
        h('div', {
          class: 'head',
          text: `v${entry.version.counter} ${entry.deleted ? 'delete' : 'set'} by ${entry.writer}`
            + ` ${entry.local ? '(local)' : '(remote)'}`,
        }),
        entry.deleted ? null : h('div', { class: 'val', text: entry.value.slice(0, 400) })));
    }
  });
}

function confirmDialog({ title, body, extra, confirmLabel, danger, onConfirm }) {
  openModal((modal, close) => {
    modal.append(
      h('h2', { text: title }),
      h('div', { text: body }), ...(extra ? [extra] : []),
      h('div', { class: 'actions' },
        h('button', { class: 'btn', type: 'button', onclick: close, text: 'Cancel' }),
        h('button', {
          class: `btn ${danger ? 'danger' : 'primary'}`,
          type: 'button',
          text: confirmLabel,
          onclick: () => {
            close();
            onConfirm();
          },
        })),
    );
  });
}

// ---- screens ----------------------------------------------------------------

const screens = {};

/** Keys: the store itself, with TTL, version and a guarded save. */
screens.keys = () => {
  const rows=h('div',{class:'rows'}), noticeBar=h('div',{});
  const viewport=h('div',{class:'key-viewport'},rows);
  const spacer=height=>{const el=h('div');el.style.height=`${height}px`;return el;};
  // A page starts behind a key, not at a number: other writes then cannot make
  // Next skip a key or show one twice. trail holds the starts of the pages before.
  let page={entries:[],total:0,offset:0,next:''},after='',trail=[],request=0,lastEntries=null,query=ui.filter||'';
  const pageLabel=h('span',{});
  const first=()=>{after='';trail=[];viewport.scrollTop=0;};
  const save=async(req,entry,write=api.kv.set)=>{
    if(req.copies)ui.notice=`Waiting for ${req.copies} other node(s) to save ${req.key}…`;
    draw();
    const result=await write({...req,expect:entry?entry.version:null}).catch(e=>({rejected:true,reason:e.message||String(e)}));
    ui.notice=result&&result.confirmation?S.describeConfirmation(result.confirmation).join('; '):'';
    if(result&&result.rejected)ui.notice=`${req.key} was not written: ${result.reason}`;
    else if(result&&result.refused)ui.notice=`Guarded write to ${req.key} refused: a peer changed it since the form opened.`;
    await load();
  };
  const changed=key=>async(result,made)=>{ui.notice=result.rejected?`${made||key} was not changed: ${result.reason}`:'';await load();};
  const saveFile=async(entry)=>{
    try{const file=await api.kv.saveFile(entry.key);if(file)toast('ok',`Saved to ${file}`);}
    catch(e){toast('error',e.message||String(e));}
  };
  const remove=async(entry)=>{
    try {
      const result=await api.kv.remove({key:entry.key,guard:true,expect:entry.version});
      ui.notice=result?.rejected ? `Not deleted: ${result.reason}` : result?.refused ? `Delete refused: ${entry.key} changed since this version was displayed.` : '';
    } catch(e) { ui.notice=e.message||String(e); }
    await load();
  };
  const draw=()=>{
    clear(rows);clear(noticeBar);
    if(ui.notice)noticeBar.append(h('div',{class:'notice',text:ui.notice}));
    pageLabel.textContent=`${page.entries.length ? page.offset+1 : 0}–${page.offset+page.entries.length} of ${page.total}`;
    // Fixed row height plus spacer rows keeps the DOM bounded while scrolling.
    const height=112,start=Math.max(0,Math.floor(viewport.scrollTop/height)-3);
    const end=Math.min(page.entries.length,start+Math.ceil((viewport.clientHeight||600)/height)+6);
    if(!page.entries.length){rows.append(h('div',{class:'empty',text:'No matching keys.'}));return;}
    rows.append(spacer(start*height));
    for(const entry of page.entries.slice(start,end)){
      const ttl=S.ttlRemaining(entry.expiresAt,nowSec());
      rows.append(h('div',{class:'kv-row virtual-key-row'},
        h('div',{class:'kv-main'},h('div',{class:'kv-key',text:S.displayKey(entry.key)}),
          h('div',{class:'kv-value',text:S.entryValue(entry)}),
          h('div',{class:'kv-meta',text:`v${entry.version.counter} · ${entry.private==='locked'?'private':`${entry.valueLength} ${entry.binary?'bytes':'characters'}${entry.private?' · private':''}`}${ttl===null?'':` · expires in ${S.formatUptime(ttl)}`}${entry.type?` · ${entry.type}`:''}`})),
        h('div',{class:'kv-actions'},
          entry.binary?null:h('button',{class:'btn tiny',text:'Edit',onclick:async()=>{
            const full=await api.kv.get(entry.key);
            if(!full){ui.notice='This key was deleted; refresh the list.';await load();return;}
            if(full.binary){ui.notice='This value is binary now, so it cannot be edited here.';await load();return;}
            if(full.type){(full.type==='map'?mapDialog:operateDialog)(full,changed(full.key));return;}
            keyDialog({title:full.private==='locked'?`Replace ${full.key}: it is private, and this node cannot read it`:`Edit ${full.key}`,entry:full,keyEditable:false,guardHint:'Guard: refuse if a peer changed it meanwhile',onSave:req=>save(req,full)});
          }}),
          h('button',{class:'btn tiny',text:'History',onclick:()=>historyDialog(entry.key)}),
          h('button',{class:'btn tiny',text:'Copies',title:'Who has saved it',onclick:()=>savedWhereDialog(entry.key)}),
          h('button',{class:'btn tiny',text:'Save as…',onclick:()=>saveFile(entry)}),
          h('button',{class:'btn tiny danger',text:'Delete',onclick:()=>confirmDialog({title:`Delete ${entry.key}?`,body:'Delete this version and replicate its tombstone.',confirmLabel:'Delete',danger:true,onConfirm:()=>remove(entry)})}))));
    }
    rows.append(spacer((page.entries.length-end)*height));
  };
  const load=async()=>{
    const ticket=++request;
    try {
      const result=await api.kv.list({query,after,limit:200});
      if(ticket!==request)return;
      if(!result.entries.length&&after){after=trail.pop()||'';await load();return;} // the last page was deleted
      page=result;draw();
    }
    catch(e){ui.notice=e.message||String(e);draw();}
  };
  viewport.addEventListener('scroll',draw);
  let debounce;
  const filterInput=h('input',{type:'text',placeholder:'Filter keys',value:query,oninput:e=>{
    query=e.target.value;ui.filter=query;first();
    clearTimeout(debounce);debounce=setTimeout(load,150);
  }});
  const root=h('div',{class:'pane-body-inner'},h('div',{class:'toolbar'},
    h('button',{class:'btn primary',text:'New key',onclick:()=>keyDialog({title:'New key',entry:null,keyEditable:true,guardHint:'Guard: only write if the key does not exist',onSave:req=>save(req,null)})}),
    h('button',{class:'btn',text:'New map',onclick:()=>mapDialog(null,changed(''))}),
    h('button',{class:'btn',text:'Store a file',onclick:()=>fileDialog(req=>save(req,null,api.kv.setFile)).catch(e=>toast('error',e.message||String(e)))}),
    filterInput,h('span',{class:'spacer'}),
    h('button',{class:'btn ghost',text:'Restore backup',onclick:restoreDialog}),
    h('button',{class:'btn ghost',text:'Export',onclick:exportDialog}),
    h('button',{class:'btn ghost',text:'Import',onclick:()=>importBackup(false)}),
    h('button',{class:'btn ghost',text:'Seed',onclick:()=>importBackup(true)})),
    noticeBar,viewport,h('div',{class:'toolbar'},
      h('button',{class:'btn',text:'Previous',onclick:()=>{if(after){after=trail.pop()||'';viewport.scrollTop=0;load();}}}),
      pageLabel,h('button',{class:'btn',text:'Next',onclick:()=>{if(page.next){trail.push(after);after=page.next;viewport.scrollTop=0;load();}}})));
  const update=()=>{if(lastEntries!==state.entries){lastEntries=state.entries;load();}};
  return {root,update};
};

/** Preview a backup, choose keys, and restore them as a job that outlives the dialog. */
function restoreDialog() {
  openModal((modal, close) => {
    let page = null;
    let job = null;
    let all = false;
    let status = '';
    const chosen = new Set();
    const missing = h('input', { type: 'checkbox' });
    const cross = h('input', { type: 'checkbox' });
    const body = h('div', {});
    const message = h('div', { class: 'notice' });
    const actions = h('div', { class: 'actions' });
    const attempt = (fn) => async () => {
      try {
        message.textContent = '';
        await fn();
      } catch (e) { message.textContent = e.message; }
    };
    const button = (text, fn, cls = 'btn', disabled = false) => h('button', { class: cls, text, disabled, onclick: attempt(fn) });

    const drawPreview = () => {
      clear(body);
      if (!page) return;
      body.append(h('div', { text: `Backup: ${page.sourceCluster} / ${page.source || 'unknown'} · ${page.total} changed keys` }));
      if (page.total) {
        body.append(h('label', {}, h('input', {
          type: 'checkbox', checked: all, onchange: (e) => { all = e.target.checked; drawPreview(); },
        }), ` Select all ${page.total} keys`));
      }
      for (const item of page.items) {
        const box = h('input', {
          type: 'checkbox', checked: all || chosen.has(item.key), disabled: all,
          onchange: (e) => { if (e.target.checked) chosen.add(item.key); else chosen.delete(item.key); },
        });
        body.append(h('div', { class: 'history-entry' },
          h('label', {}, box, ` ${item.change}: ${S.displayKey(item.key)}`),
          h('div', { text: `Current: ${S.describeRestoreSide(item.current)}` }),
          h('div', { text: `Backup: ${S.describeRestoreSide(item.desired)}` }),
          button('Compare full values', async () => {
            const full = await api.restore.detail(page.id, item.key);
            const detail = h('textarea', { class: 'restore-detail', readOnly: true, value: JSON.stringify(full, null, 2) });
            body.append(detail);
            detail.focus();
          }, 'btn tiny')));
      }
      const turn = async (offset) => { page = await api.restore.page(page.id, offset); drawPreview(); };
      body.append(button('Previous', () => turn(Math.max(0, page.offset - 100)), 'btn', page.offset === 0),
        button('Next', () => turn(page.next), 'btn', page.next < 0));
    };

    const drawJob = () => {
      clear(body);
      const { state } = job;
      body.append(h('div', { text: `Backup: ${job.sourceCluster} / ${job.source || 'unknown'}` }),
        h('progress', { class: 'restore-progress', max: job.total, value: job.processed }),
        h('div', { text: S.describeRestoreJob(job) }));
      if (state === 'running') return;
      const filter = h('select', { onchange: attempt(async () => { status = filter.value; await show(0); }) },
        ...[['', 'All results'], ['rewritten', 'Written'], ['changed', 'Changed since preview'], ['refused', 'Refused'], ['not-attempted', 'Not attempted']]
          .map(([value, text]) => h('option', { value, text, selected: value === status })));
      body.append(filter);
      for (const item of job.items) {
        body.append(h('div', { class: 'history-entry', text: `${S.RESTORE_STATUS[item.status]}: ${S.displayKey(item.key)}${item.error ? ` — ${item.error}` : ''}` }));
      }
      if (!job.items.length) body.append(h('div', { class: 'hint', text: 'No such results.' }));
      body.append(button('Previous', () => show(Math.max(0, job.offset - 100)), 'btn', job.offset === 0),
        button('Next', () => show(job.next), 'btn', job.next < 0));
    };

    const drawActions = () => {
      clear(actions);
      if (!job) {
        actions.append(button('Close', close), button('Restore selected keys', async () => {
          if (!page) throw new Error('Choose a backup to preview first.');
          if (!all && !chosen.size) throw new Error('Select at least one key to restore.');
          job = await api.restore.start(page.id, all ? null : [...chosen]);
          follow();
        }, 'btn primary'));
      } else if (job.state === 'running') {
        actions.append(button('Close and keep restoring', close), button('Cancel restore', async () => {
          await api.restore.cancel(job.id);
          message.textContent = 'Cancelling. Keys already written stay.';
        }, 'btn', job.phase === 'comparing'));
      } else {
        actions.append(button('Save results', async () => {
          const file = await api.restore.save(job.id);
          if (file) message.textContent = `Saved to ${file}. It lists key names, not values.`;
        }), button('New restore', async () => {
          job = null; page = null; all = false; status = ''; chosen.clear();
          options.hidden = false;
          drawPreview(); drawActions();
        }), button('Close', close, 'btn primary'));
      }
    };

    const show = async (offset) => {
      job = await api.restore.job(job.id, { offset, status });
      drawJob();
    };
    const poll = async () => {
      if (!modal.isConnected) return; // the job goes on without the dialog
      const { state, phase } = job;
      try {
        job = await api.restore.job(job.id);
      } catch (e) {
        message.textContent = e.message;
        return;
      }
      drawJob();
      // Only when they differ: redrawn four times a second, they lose clicks.
      if (job.state !== state || job.phase !== phase) drawActions();
      if (job.state === 'running') setTimeout(poll, 250);
      else message.textContent = '';
    };
    const follow = () => {
      options.hidden = true;
      drawJob();
      drawActions();
      setTimeout(poll, 250);
    };

    const password = passwordField('Password');
    const unlock = button('Open with this password', async () => {
      preview(await api.restore.open({ deleteMissing: missing.checked, allowCrossCluster: cross.checked }, password.input.value));
    });
    password.field.hidden = true;
    unlock.hidden = true;
    const options = h('div', {},
      h('label', {}, missing, ' Delete local keys absent from backup'),
      h('label', {}, cross, ' Allow a backup from another cluster'),
      button('Choose backup and preview', async () => {
        const opened = await api.restore.open({ deleteMissing: missing.checked, allowCrossCluster: cross.checked });
        preview(opened);
      }), password.field, unlock);
    const preview = (opened) => {
      const locked = !!(opened && opened.needsPassword);
      password.field.hidden = !locked;
      unlock.hidden = !locked;
      if (locked) message.textContent = opened.wrong ? 'That is not its password.' : `This backup is encrypted. ${S.BACKUP_PASSWORD_HINT}`;
      if (!opened || locked) return;
      password.input.value = '';
      page = opened; all = false; chosen.clear();
      drawPreview();
    };
    modal.append(h('h2', { text: 'Restore from a backup' }), options, message, body, actions);
    drawActions();
    // A restore started earlier may still be running, or have ended unseen.
    attempt(async () => {
      const latest = await api.restore.latest();
      if (latest && !job && !page && latest.state === 'running') { job = latest; follow(); }
    })();
  });
}

/** Chat: messages, emotes, direct messages and the slash commands the TUI has. */
screens.chat = () => {
  const log = h('div', { class: 'chat-log' });
  const input = h('input', {
    type: 'text',
    placeholder: 'Message, or /help for commands',
    value: ui.chatDraft,
    oninput: (e) => {
      ui.chatDraft = e.target.value;
    },
    onkeydown: (e) => {
      if (e.key === 'Enter') submitChat();
    },
  });

  async function submitChat() {
    const text = input.value.trim();
    if (!text) return;
    input.value = '';
    ui.chatDraft = '';
    await api.node.submit(text);
  }

  // The conversation as it goes on, or, when browsing, a stretch of the history
  // that stays put: lines, the cursor for older ones, and the text searched for.
  let browsing = null;
  let request = 0;
  const search = h('input', { type: 'text', placeholder: 'Search the history' });
  const back = h('button', { class: 'btn', type: 'button', text: 'Back to now', onclick: () => { search.value = ''; browsing = null; request++; update(true); } });
  const browse = async (query, before = '') => {
    const ticket = ++request;
    try {
      const { lines, next } = await api.node.chatPage({ query, before, limit: 200 });
      if (ticket !== request) return;
      const held = before && browsing ? browsing.lines : [];
      const from = log.scrollHeight - log.scrollTop;
      browsing = { query, next, lines: [...lines, ...held] };
      update(!before);
      if (before) log.scrollTop = log.scrollHeight - from; // what was read stays where it is
    } catch (e) {
      toast('error', e.message || String(e));
    }
  };
  let debounce;
  search.addEventListener('input', () => {
    clearTimeout(debounce);
    debounce = setTimeout(() => (search.value.trim() || browsing ? browse(search.value.trim()) : null), 200);
  });

  const root = h('div', { class: 'pane-body-inner' },
    h('div', { class: 'toolbar' }, search,
      h('button', { class: 'btn', type: 'button', text: 'History', onclick: () => browse(search.value.trim()) }), back),
    log,
    h('div', { class: 'composer' },
      input,
      h('button', { class: 'btn primary', type: 'button', text: 'Send', onclick: submitChat })));

  const update = (toEnd = false) => {
    back.hidden = !browsing;
    if (browsing && !toEnd && log.dataset.shown === String(browsing.lines.length)) return; // new lines do not concern it
    log.dataset.shown = browsing ? String(browsing.lines.length) : '';
    const lines = browsing ? browsing.lines : state.chat;
    // Only stick to the bottom when the reader is already there; yanking the log
    // down while someone scrolls back through history is worse than a missed line.
    const atBottom = toEnd || (!browsing && log.scrollHeight - log.scrollTop - log.clientHeight < 40);
    clear(log);
    if (browsing && browsing.next) {
      log.append(h('button', { class: 'btn', type: 'button', text: 'Show older lines', onclick: () => browse(browsing.query, browsing.next) }));
    }
    if (!lines.length) {
      log.append(h('div', { class: 'empty', text: browsing ? 'Nothing here holds that.' : 'Nothing said yet. Try /help.' }));
      return;
    }
    for (const entry of lines) {
      // By id, not address: a node whose address moved would otherwise see its
      // own earlier lines attributed to a stranger wearing its nickname.
      const own = entry.node
        ? entry.node === state.status.nodeId
        : Boolean(entry.sender) && entry.sender === state.status.addr;
      const who = own ? 'you' : entry.nick || entry.sender || '?';
      const kind = entry.kind || '';
      let body;
      if (kind === 'system') {
        body = h('span', { class: 'text', text: `» ${entry.text}` });
      } else if (kind === 'action') {
        body = h('span', { class: 'text', text: `* ${who} ${entry.text}` });
      } else if (kind === 'dm') {
        body = h('span', { class: 'text', text: entry.text });
      } else {
        body = h('span', { class: 'text', text: entry.text });
      }
      const line = h('div', { class: `chat-line ${kind || 'msg'}` },
        h('span', { class: 'ts', text: browsing ? S.formatDateTime(entry.ts) : S.formatTime(entry.ts) }),
        kind === 'system' || kind === 'action' ? null : h('span', {
          class: 'who',
          color: own ? 'var(--ok)' : S.colorFor(entry.sender),
          text: kind === 'dm' ? (own ? `dm → ${entry.to}` : `dm ← ${who}`) : who,
        }),
        body);
      log.append(line);
    }
    if (atBottom) log.scrollTop = log.scrollHeight;
  };

  return { root, update, focus: () => input.focus() };
};

/** What is being filled in for a new write rule, which outlives a redraw. */
const newRule = { prefix: '', mode: 'some', chosen: new Set() };

/** Who may change which keys, with what an administrator can do about it. */
function drawRules(o) {
  const send = async (prefix, writers, off) => {
    try {
      const { adopted } = await api.member.rule(prefix, writers, off);
      Object.assign(newRule, { prefix: '', mode: 'some', chosen: new Set() });
      toast('ok', adopted ? `Done. ${adopted} value(s) that others wrote there were signed as this node's, so that they still count.` : 'Done');
    } catch (e) { toast('error', e.message || String(e)); }
  };
  const rows = o.rules.map((r) => h('div', { class: 'peer-row' },
    h('div', { class: 'grow' },
      h('div', { class: 'peer-name', text: r.prefix || '(every key)' }),
      h('div', { class: 'peer-addr', text: r.who })),
    ...(o.admin ? [h('button', {
      class: 'btn tiny danger', type: 'button', text: 'Remove',
      onclick: () => confirmDialog({
        title: `Remove the rule for ${S.describePrefix(r.prefix)}?`,
        body: 'The next shorter rule that fits holds then, or every writer may change them.',
        confirmLabel: 'Remove', danger: true, onConfirm: () => send(r.prefix, [], true),
      }),
    })] : [])));
  const out = [h('h3', { text: 'Who may change what' }),
    h('div', { class: 'kv-meta my8', text: 'The rule with the longest beginning that fits a key holds for it. This is about changing; who can read is below.' }),
    ...(rows.length ? rows : [h('div', { class: 'kv-meta my8', text: 'There are no rules: every writer may change every key.' })])];
  if (!o.admin) return out;

  const writers = o.members.filter((m) => m.role === 'writer');
  const picks = h('div', { class: 'my8' }, ...(writers.length ? writers.map((m) => h('label', { class: 'peer-row' },
    h('input', {
      type: 'checkbox', checked: newRule.chosen.has(m.member),
      onchange: (e) => newRule.chosen[e.target.checked ? 'add' : 'delete'](m.member),
    }), h('span', { class: 'grow', text: `${m.nick || 'unnamed'} · ${m.member.slice(0, 8)}` })))
    : [h('div', { class: 'kv-meta', text: 'There is no member with the right to write.' })]));
  picks.hidden = newRule.mode !== 'some';
  const mode = h('select', { onchange: () => { newRule.mode = mode.value; picks.hidden = mode.value !== 'some'; } },
    ...[['some', 'these members'], ['admins', 'administrators only'], ['anyone', 'every writer']].map(([value, text]) => h('option', { value, text })));
  mode.value = newRule.mode;
  const prefix = h('input', { type: 'text', value: newRule.prefix, placeholder: 'config/', oninput: () => { newRule.prefix = prefix.value; } });
  return [...out,
    h('label', { class: 'field' }, h('span', { text: 'Keys that start with' }), prefix),
    h('label', { class: 'field' }, h('span', { text: 'May be changed by' }), mode),
    picks,
    h('div', { class: 'btn-row' }, h('button', {
      class: 'btn tiny', type: 'button', text: 'Set the rule',
      onclick: () => {
        const known = new Set(writers.map((m) => m.member));
        const rule = S.ruleOf(newRule.mode, [...newRule.chosen].filter((m) => known.has(m)));
        if (rule.error) { toast('error', rule.error); return; }
        const at = newRule.prefix;
        confirmDialog({
          title: `Set a rule for ${S.describePrefix(at)}?`,
          body: 'Every node goes by it within seconds. Values that are there already are kept.',
          confirmLabel: 'Set the rule',
          onConfirm: () => send(at, rule.writers, false),
        });
      },
    }))];
}

/** What is being filled in for a new private prefix, which outlives a redraw. */
const newReaders = { prefix: '', chosen: new Set() };

/** Who can read which values, with what an administrator can do about it. */
function drawReaders(o) {
  const send = async (prefix, readers, off) => {
    try {
      const r = await api.member.readers(prefix, readers, off);
      Object.assign(newReaders, { prefix: '', chosen: new Set() });
      toast(r.failed ? 'warn' : 'ok', S.describeReaders(off, r));
    } catch (e) { toast('error', e.message || String(e)); }
  };
  const rows = o.private.map((r) => h('div', { class: 'peer-row' },
    h('div', { class: 'grow' },
      h('div', { class: 'peer-name', text: r.prefix || '(every key)' }),
      h('div', { class: 'peer-addr', text: r.who })),
    ...(o.admin ? [h('button', {
      class: 'btn tiny danger', type: 'button', text: 'End',
      onclick: () => confirmDialog({
        title: `Let everybody read ${S.describePrefix(r.prefix)}?`, body: 'The values are decrypted on every node.',
        confirmLabel: 'Decrypt', danger: true, onConfirm: () => send(r.prefix, [], true),
      }),
    })] : [])));
  const out = [h('h3', { text: 'Who can read what' }),
    h('div', { class: 'kv-meta my8', text: 'Values are encrypted where the beginning of the key says so; the longest that fits holds. '
      + 'Whoever may write there can do so without being able to read.' }),
    ...(rows.length ? rows : [h('div', { class: 'kv-meta my8', text: 'Nothing is private: every member can read every value.' })])];
  if (!o.admin) return out;

  const members = o.members.filter((m) => m.role === 'writer' || m.role === 'reader');
  const prefix = h('input', { type: 'text', value: newReaders.prefix, placeholder: 'secret/', oninput: () => { newReaders.prefix = prefix.value; } });
  return [...out,
    h('label', { class: 'field' }, h('span', { text: 'Keys that start with' }), prefix),
    h('div', { class: 'my8' }, ...(members.length ? members.map((m) => h('label', { class: 'peer-row' },
      h('input', {
        type: 'checkbox', checked: newReaders.chosen.has(m.member),
        onchange: (e) => newReaders.chosen[e.target.checked ? 'add' : 'delete'](m.member),
      }), h('span', { class: 'grow', text: `${m.nick || 'unnamed'} · ${m.member.slice(0, 8)}` })))
      : [h('div', { class: 'kv-meta', text: 'Only administrators: there is no other member yet.' })])),
    h('div', { class: 'btn-row' }, h('button', {
      class: 'btn tiny', type: 'button', text: 'Make private',
      onclick: () => {
        const known = new Set(members.map((m) => m.member));
        const [at, chosen] = [newReaders.prefix, [...newReaders.chosen].filter((m) => known.has(m))];
        confirmDialog({
          title: `Make ${S.describePrefix(at)} private?`,
          body: `Only administrators${chosen.length ? ` and the ${chosen.length} member(s) you chose` : ''} can then read the values. The other nodes keep `
            + 'them encrypted. Names of keys stay visible, and what somebody has read already cannot be taken back.',
          confirmLabel: 'Make private', onConfirm: () => send(at, chosen, false),
        });
      },
    }))];
}

/** Peers: who is in the cluster, and the control for the node itself. */
/** Who belongs to the cluster and who asks to, with what an administrator can do about it. */
function drawMembers(box) {
  clear(box);
  const o = state.members;
  if (!o) return;
  const give = async (m, role) => {
    try {
      const r = await api.member.set(m.member, role);
      toast('ok', `${r.nick || 'Member'} is now: ${r.role}`);
    } catch (e) { toast('error', e.message || String(e)); }
  };
  const act = (text, m, role, danger) => h('button', {
    class: danger ? 'btn tiny danger' : 'btn tiny', type: 'button', text, onclick: () => give(m, role),
  });
  const row = (m, role, ...buttons) => h('div', { class: 'peer-row' },
    h('div', { class: 'grow' },
      h('div', { class: 'peer-name', text: `${m.nick || m.addr || 'unnamed'} · ${role}` }),
      h('div', { class: 'peer-addr', text: m.member })),
    ...(o.admin ? buttons : []));
  box.append(h('h3', { text: 'Members' }),
    h('div', { class: 'line' }, h('span', { class: 'k', text: 'this node' }), h('span', { class: 'v', text: o.self })),
    ...S.describeMembers(o).map((text) => h('div', { class: 'kv-meta my8', text })),
    h('div', { class: 'btn-row' }, h('button', {
      class: 'btn tiny', type: 'button', text: 'Copy member id',
      onclick: () => api.member.copyId().then(() => toast('ok', 'Member id copied')),
    })),
    ...(o.unproven ? [h('div', { class: 'peer-row' },
      h('div', { class: 'grow kv-meta', text: `${o.unproven} stored key(s) are not signed by a member, so other nodes do not get them from here.` }),
      h('button', {
        class: 'btn tiny',
        type: 'button',
        text: 'Sign them',
        onclick: () => confirmDialog({
          title: `Sign ${o.unproven} key(s)?`,
          body: 'They become this node\'s own values, and every other node takes them. Do this only if you believe they '
            + 'are right: nobody can tell any more who wrote them. The Diagnostics screen names some of them.',
          confirmLabel: 'Sign them',
          onConfirm: async () => {
            try {
              const r = await api.member.vouch();
              toast(r.refused ? 'error' : 'ok', `Signed ${r.signed} key(s)${r.refused ? `, ${r.refused} refused` : ''}`);
            } catch (e) { toast('error', e.message || String(e)); }
          },
        }),
      }))] : []),
    ...o.waiting.map((w) => (w.rendezvous ? row(w, 'a rendezvous, asks to serve only members', act('Approve', w, 'rendezvous'))
      : row(w, 'asks to join', act('Approve', w, 'writer'), act('Approve read-only', w, 'reader')))),
    ...(o.managed ? o.members : []).map((m) => row(m, m.role, ...(m.role === 'admin' ? [] : [
      ['writer', 'rendezvous'].includes(m.role) ? null : act('Allow writing', m, 'writer'),
      ['reader', 'rendezvous'].includes(m.role) ? null : act('Read-only', m, 'reader'),
      m.role === 'removed' ? null : h('button', {
        class: 'btn tiny danger', type: 'button', text: 'Remove',
        onclick: () => {
          const change = h('input', { type: 'checkbox', checked: true });
          confirmDialog({
            title: `Remove ${m.nick || m.member}?`,
            body: 'Other nodes stop talking to it within seconds. It knows the pre-shared key, and could read traffic it '
              + 'captures until that is changed. The other members get a new key by themselves.',
            extra: h('label', { class: 'check mb10' }, change, 'Also change the pre-shared key'),
            confirmLabel: 'Remove',
            danger: true,
            onConfirm: async () => {
              try {
                await api.member.remove(m.member, change.checked);
                toast('ok', change.checked ? 'Removed, and the key was changed' : 'Removed');
              } catch (e) { toast('error', e.message || String(e)); }
            },
          });
        },
      }),
    ].filter(Boolean)))));
}

/** A code drawn from lines of # and ., with the margin a reader needs. */
function qrCode(lines) {
  const [margin, scale] = [4, 5];
  const side = (lines.length + 2 * margin) * scale;
  const c = h('canvas', { width: side, height: side, role: 'img', 'aria-label': 'Invitation as a QR code' });
  const g = c.getContext('2d');
  g.fillStyle = '#fff';
  g.fillRect(0, 0, side, side);
  g.fillStyle = '#000';
  lines.forEach((l, y) => [...l].forEach((m, x) => { if (m === '#') g.fillRect((x + margin) * scale, (y + margin) * scale, scale, scale); }));
  return c;
}

function showInvitation(i) {
  openModal((modal, close) => {
    const code = h('textarea', { rows: 4, readonly: true, 'aria-label': 'Invitation code' });
    code.value = i.code;
    modal.append(
      h('h2', { text: 'Invitation' }),
      h('div', { text: `It lets in one ${i.role}, once, until ${new Date(i.expires * 1000).toLocaleString()}. Scan it with a phone, or paste `
        + 'the code under Join a cluster in the app. It is shown only now, and whoever has it can use it.' }),
      ...(i.qr ? [qrCode(i.qr)] : []), code,
      h('div', { class: 'kv-meta my8', text: `The device looks for this node at ${i.addrs.join(' or ')}, and this node has to be running then.` }),
      h('div', { class: 'actions' },
        h('button', { class: 'btn', type: 'button', text: 'Copy code', onclick: async () => {
          await navigator.clipboard.writeText(i.code);
          toast('ok', 'Code copied');
        } }),
        h('button', { class: 'btn primary', type: 'button', text: 'Done', onclick: close })));
  });
}

/** What an administrator does about invitations, and everybody sees about the key. The form is made once, so that nothing takes what was typed. */
function inviteForm() {
  const pick = (label, options) => h('select', { 'aria-label': label }, ...options.map(([value, text]) => h('option', { value, text })));
  const role = pick('What the device may do', [['writer', 'read and write'], ['reader', 'read only'], ['rendezvous', 'a rendezvous']]);
  const days = pick('How long it can be used', [['1', 'good for a day'], ['7', 'good for a week'], ['30', 'good for 30 days']]);
  const addr = h('input', { type: 'text', class: 'grow', placeholder: 'address of this node, if the usual one does not work', 'aria-label': 'Address of this node' });
  return h('div', { class: 'btn-row' }, role, days, addr, h('button', {
    class: 'btn primary', type: 'button', text: 'Invite a device',
    onclick: async () => {
      try {
        showInvitation(await api.member.invite({ role: role.value, seconds: Number(days.value) * 86400, addr: addr.value }));
      } catch (e) { toast('error', e.message || String(e)); }
    },
  }));
}

function drawJoining(box, form) {
  clear(box);
  const o = state.members;
  box.hidden = !o || !o.managed;
  if (box.hidden) return;
  if (o.admin) {
    box.append(h('h3', { text: 'Invitations' }),
      ...o.invites.map((i) => h('div', { class: 'peer-row' },
        h('div', { class: 'grow' }, h('div', { class: 'peer-name', text: i.id }), h('div', { class: 'peer-addr', text: S.describeInvite(i, Date.now()) })),
        h('button', { class: 'btn tiny', type: 'button', text: S.describeInvite(i, Date.now()).includes('open') ? 'Cancel' : 'Clear',
          onclick: () => api.member.uninvite(i.id).catch((e) => toast('error', e.message || String(e))) }))),
      form);
  }
  box.append(h('h3', { class: o.admin ? 'h3-gap' : '', text: 'Pre-shared key' }),
    ...S.describeKey(o.key).map((text) => h('div', { class: 'kv-meta my8', text })));
  if (o.admin) {
    box.append(h('button', {
      class: 'btn tiny', type: 'button', text: 'Change the key',
      onclick: () => confirmDialog({
        title: 'Change the pre-shared key?',
        body: 'Every member that is here gets the new one within seconds, and the others when they return. Nobody else does.',
        confirmLabel: 'Change it',
        onConfirm: () => api.member.changeKey().then(() => toast('ok', 'The key was changed'), (e) => toast('error', e.message || String(e))),
      }),
    }));
  }
}

/** Joining another cluster with an invitation. */
function joinCard() {
  const code = h('textarea', { rows: 3, 'aria-label': 'Invitation code', placeholder: 'rezoagwe:…' });
  return h('div', { class: 'card form' }, h('h3', { text: 'Join a cluster' }),
    h('div', { class: 'kv-meta my8', text: 'Paste the code of an invitation. An administrator makes one on their Peers screen.' }), code,
    h('div', { class: 'btn-row' }, h('button', {
      class: 'btn primary', type: 'button', text: 'Join',
      onclick: async () => {
        try {
          const v = await api.member.previewJoin(code.value);
          confirmDialog({
            title: `Join the cluster "${v.cluster}"?`,
            body: `The invitation is from administrator ${v.admin}, whose node is at ${v.addrs.join(' or ')}. The cluster, pre-shared key, `
              + `administrators and seeds in the settings are replaced. What this node holds of "${v.from}" stays stored under that name.`,
            confirmLabel: 'Join',
            onConfirm: async () => {
              try {
                state.settings = await api.member.join(code.value);
                toast('ok', `Joined ${v.cluster}`);
                show('peers');
              } catch (e) { toast('error', e.message || String(e)); }
            },
          });
        } catch (e) { toast('error', e.message || String(e)); }
      },
    })));
}

screens.peers = () => {
  const card = h('div', { class: 'card' });
  const rows = h('div', { class: 'rows' });
  const members = h('div', { class: 'card' });
  const rules = h('div', { class: 'card' });
  const readers = h('div', { class: 'card' });
  const joining = h('div', { class: 'card' });
  const form = inviteForm();
  const root = h('div', { class: 'pane-body-inner' }, card, rows, members, joining, rules, readers);
  let drawn = '';
  let read = '';
  let joined = '';

  const update = () => {
    drawMembers(members);
    const o = state.members;
    const says = o ? JSON.stringify([o.managed, o.admin, o.invites, o.key]) : '';
    if (says !== joined || !o) {
      joined = says;
      drawJoining(joining, form);
    }
    rules.hidden = !o || !o.managed;
    // Only when it says something else: whoever is typing a prefix would lose the field.
    const shows = rules.hidden ? '' : JSON.stringify([o.admin, o.rules, o.members.map((m) => [m.member, m.nick, m.role])]);
    if (shows !== drawn) {
      drawn = shows;
      clear(rules);
      if (shows) rules.append(...drawRules(o));
    }
    readers.hidden = rules.hidden;
    const secret = rules.hidden ? '' : JSON.stringify([o.admin, o.private, o.members.map((m) => [m.member, m.nick, m.role])]);
    if (secret !== read) {
      read = secret;
      clear(readers);
      if (secret) readers.append(...drawReaders(o));
    }
    clear(card);
    const s = state.status;
    card.append(
      h('h3', { text: 'This node' }),
      h('div', { class: 'line' }, h('span', { class: 'k', text: 'address' }),
        h('span', { class: 'v', text: s.addr || '(not bound)' })),
      h('div', { class: 'line' }, h('span', { class: 'k', text: 'identity' }),
        h('span', { class: 'v', text: `${s.nick} · ${(s.nodeId || '').slice(0, 8)} · cluster ${s.cluster}` })),
      h('div', { class: 'line' }, h('span', { class: 'k', text: 'seeds' }),
        h('span', { class: 'v', text: (state.settings && state.settings.seeds) || '(none)' })),
      h('div', { class: 'btn-row' }));

    clear(rows);
    if (!state.peers.length) {
      rows.append(h('div', {
        class: 'empty',
        text: s.running
          ? 'No peers yet. Check that a bootstrap seed is reachable, or that another node is on this network.'
          : 'The node is stopped.',
      }));
      return;
    }
    const now = Date.now();
    for (const peer of state.peers) {
      rows.append(h('div', { class: 'peer-row' },
        h('div', { class: 'grow' },
          h('div', { class: 'peer-name', color: S.colorFor(peer.addr), text: peer.nick || peer.addr }),
          h('div', { class: 'peer-addr', text: peer.addr })),
        h('span', {
          class: 'peer-age',
          text: peer.lastSeenMs ? `seen ${S.formatUptime((now - peer.lastSeenMs) / 1000)} ago` : 'never heard from',
        }),
        h('button', {
          class: 'btn tiny', type: 'button', text: 'Sync', title: 'Pull this peer’s store',
          onclick: () => api.peer.sync(peer.addr),
        }),
        h('button', {
          class: 'btn tiny',
          type: 'button',
          text: 'Gossip',
          title: 'Send this peer our membership view and a digest now',
          onclick: () => api.peer.gossip(peer.addr),
        }),
        h('button', {
          class: 'btn tiny danger',
          type: 'button',
          text: 'Forget',
          title: 'Drop the link on purpose and watch the cluster heal',
          onclick: () => api.peer.forget(peer.addr),
        })));
    }
  };

  return { root, update };
};

/** Graph: the cluster drawn from the peer lists gossip already carries. */
screens.graph = () => {
  const summary = h('div', { class: 'summary' });
  const svg = document.createElementNS(G.SVG_NS, 'svg');
  svg.setAttribute('class', 'graph');
  const detail = h('div', {});
  const wrap = h('div', { class: 'graph-wrap' }, svg,
    h('div', { class: 'legend' },
      h('span', {}, h('i', { class: 'sw sw-self' }), 'this node'),
      h('span', {}, h('i', { class: 'sw sw-peer' }), 'peer'),
      h('span', {}, h('i', { class: 'sw sw-indirect' }), 'heard of only'),
      h('span', {}, 'dashed link = one end only')),
    detail);
  const root = h('div', { class: 'pane-body-inner' },
    summary,
    wrap,
    h('div', { class: 'toolbar' },
      h('button', {
        class: 'btn tiny',
        type: 'button',
        text: 'Reset view',
        onclick: () => {
          ui.graph.scale = 1;
          ui.graph.panX = 0;
          ui.graph.panY = 0;
          update();
        },
      }),
      h('span', { class: 'chip', text: 'scroll to zoom · drag to pan · click a node for detail' })));

  const size = () => ({
    width: Math.max(200, wrap.clientWidth || 600),
    height: Math.max(160, wrap.clientHeight || 400),
  });

  svg.addEventListener('wheel', (e) => {
    e.preventDefault();
    const factor = e.deltaY < 0 ? 1.12 : 1 / 1.12;
    ui.graph.scale = Math.min(4, Math.max(0.4, ui.graph.scale * factor));
    update();
  }, { passive: false });

  let dragging = null;
  svg.addEventListener('mousedown', (e) => {
    dragging = { x: e.clientX, y: e.clientY, panX: ui.graph.panX, panY: ui.graph.panY, moved: false };
    svg.classList.add('dragging');
  });
  window.addEventListener('mousemove', (e) => {
    if (!dragging) return;
    const dx = e.clientX - dragging.x;
    const dy = e.clientY - dragging.y;
    if (Math.abs(dx) + Math.abs(dy) > 3) dragging.moved = true;
    ui.graph.panX = dragging.panX + dx;
    ui.graph.panY = dragging.panY + dy;
    update();
  });
  window.addEventListener('mouseup', () => {
    if (dragging) svg.classList.remove('dragging');
    dragging = null;
  });
  svg.addEventListener('click', (e) => {
    // A click that ended a drag is not a selection.
    if (dragging && dragging.moved) return;
    const rect = svg.getBoundingClientRect();
    const point = { x: e.clientX - rect.left, y: e.clientY - rect.top };
    const node = G.nodeAt(point, state.topology.nodes, size(), ui.graph);
    ui.graph.selected = node ? node.addr : null;
    update();
  });

  const update = () => {
    const topology = state.topology;
    const direct = topology.nodes.filter((n) => n.role === 'direct').length;
    const indirect = topology.nodes.filter((n) => n.role === 'indirect').length;
    const groups = componentsOf(topology);

    clear(summary);
    add(summary,
      h('span', { text: `${topology.nodes.length} nodes` }),
      h('span', { text: `${topology.links.length} links` }),
      h('span', { text: `${direct} direct` }),
      indirect ? h('span', { text: `${indirect} via gossip` }) : null,
      groups.length > 1
        ? h('span', { class: 'bad', text: `partitioned: ${groups.length} groups that cannot reach each other` })
        : null,
      topology.nodes.length <= 1
        ? h('span', { text: 'this node alone — peers appear here as they are learned' })
        : null);

    G.draw(svg, topology, {
      size: size(),
      view: ui.graph,
      selected: ui.graph.selected,
      nowMs: Date.now(),
      colorFor: (seed) => (seed === 'self-node' ? '#00b37e' : S.colorFor(seed)),
      isStale: S.isStale,
    });

    clear(detail);
    const selected = topology.nodes.find((n) => n.addr === ui.graph.selected);
    if (!selected) return;
    const neighbours = topology.links
      .map((l) => (l.a === selected.addr ? l.b : l.b === selected.addr ? l.a : null))
      .filter(Boolean);
    const roleText = selected.role === 'self'
      ? 'This machine.'
      : selected.role === 'direct'
        ? 'A peer of this node.'
        : 'Known only from gossip: no packets exchanged with it.';
    detail.append(h('div', { class: 'graph-detail' },
      h('div', { class: 'detail-title', color: S.colorFor(selected.addr), text: selected.label }),
      h('div', { class: 'peer-addr', text: selected.addr }),
      h('div', { class: 'detail-note', text: roleText }),
      h('div', { class: 'kv-meta mt4', text: `links ${selected.degree}`
        + (selected.advertised >= 0 ? ` · advertises ${selected.advertised} peers` : '')
        + (selected.lastSeenMs
          ? ` · heard ${S.formatUptime((Date.now() - selected.lastSeenMs) / 1000)} ago`
          : '') }),
      neighbours.length
        ? h('div', { class: 'kv-meta mt4', text: `talks to ${neighbours.join(', ')}` })
        : null,
      h('div', { class: 'btn-row' },
        selected.role === 'direct' ? h('button', {
          class: 'btn tiny', type: 'button', text: 'Sync from', onclick: () => api.peer.sync(selected.addr),
        }) : null,
        selected.role === 'direct' ? h('button', {
          class: 'btn tiny danger', type: 'button', text: 'Forget', onclick: () => api.peer.forget(selected.addr),
        }) : null,
        selected.role === 'indirect' ? h('button', {
          class: 'btn tiny', type: 'button', text: 'Add as peer', onclick: () => api.peer.add(selected.addr),
        }) : null,
        h('button', {
          class: 'btn tiny ghost',
          type: 'button',
          text: 'Close',
          onclick: () => {
            ui.graph.selected = null;
            update();
          },
        }))));
  };

  return { root, update };
};

/** The connected groups of the graph, so a split cluster is visible rather than implied. */
function componentsOf(topology) {
  const remaining = new Set(topology.nodes.map((n) => n.addr));
  const adjacency = new Map();
  for (const link of topology.links) {
    if (!adjacency.has(link.a)) adjacency.set(link.a, new Set());
    if (!adjacency.has(link.b)) adjacency.set(link.b, new Set());
    adjacency.get(link.a).add(link.b);
    adjacency.get(link.b).add(link.a);
  }
  const groups = [];
  while (remaining.size) {
    const seed = remaining.values().next().value;
    remaining.delete(seed);
    const group = [];
    const queue = [seed];
    while (queue.length) {
      const current = queue.shift();
      group.push(current);
      for (const next of adjacency.get(current) || []) if (remaining.delete(next)) queue.push(next);
    }
    groups.push(group);
  }
  return groups;
}

/** Activity: replication as it happens, alongside the counters. */
screens.activity = () => {
  const card = h('div', { class: 'card' });
  const log = h('div', { class: 'log' });
  const root = h('div', { class: 'pane-body-inner' }, card,
    h('div', { class: 'toolbar' }, h('span', { class: 'chip', text: 'newest first' })), log);

  const metric = (label, value) => h('div', { class: 'metric-row' },
    h('span', { class: 'k', text: label }), h('span', { class: 'v', text: String(value) }));

  const update = () => {
    const m = state.metrics;
    clear(card);
    if (m) {
      card.append(
        h('h3', { text: 'Counters' }),
        h('div', { class: 'grid2' },
          h('div', {},
            h('div', { class: 'kv-meta', text: 'REPLICATION' }),
            metric('local writes', m.kvLocalWrites),
            metric('remote applied', m.kvApplied),
            metric('stale rejected', m.kvRejectedStale),
            metric('refused by limits', m.kvRefused),
            metric('guarded writes refused', m.kvCasFailures),
            metric('expired', m.kvExpired),
            metric('tombstones reclaimed', m.kvGced),
            h('div', { class: 'kv-meta', text: 'CHAT DELIVERY' }),
            metric('gaps found', m.chatGapsFound),
            metric('recovered', m.chatRecovered),
            metric('lost', m.chatLost),
            metric('duplicates dropped', m.chatDuplicates),
            metric('unasked-for, refused', m.chatUnsolicited),
            metric('claimed to be ours', m.chatSelfAttributed)),
          h('div', {},
            h('div', { class: 'kv-meta', text: 'ANTI-ENTROPY' }),
            metric('digests sent', m.aeRounds),
            metric('entries pushed', m.aePushed),
            metric('entries pulled', m.aePulled),
            metric('entries deferred', m.aeDeferred),
            metric('snapshots served', m.stateSyncOut),
            metric('snapshots received', m.stateSyncIn)),
          h('div', {},
            h('div', { class: 'kv-meta', text: 'TRAFFIC' }),
            metric('packets sent', m.packetsSent),
            metric('packets received', m.packetsReceived),
            metric('bytes', `${S.formatBytes(m.bytesSent)} / ${S.formatBytes(m.bytesReceived)}`),
            metric('send errors', m.sendErrors),
            metric('stream errors', m.streamErrors)),
          h('div', {},
            h('div', { class: 'kv-meta', text: 'DROPPED' }),
            metric('failed authentication', m.authFailures),
            metric('replays', m.replayDrops),
            metric('clock skew', m.skewDrops),
            metric('malformed', m.malformedDrops),
            metric('unencrypted', m.unencryptedDrops || 0))));
    }

    clear(log);
    if (!state.activity.length) {
      log.append(h('div', { class: 'empty', text: 'Nothing replicated yet.' }));
      return;
    }
    for (const line of [...state.activity].reverse()) log.append(h('div', { class: 'log-line', text: line }));
  };

  return { root, update };
};

/** Diagnostics: the whole node in one screen, starting with what is wrong. */
screens.diag = () => {
  const body = h('div', {});

  // Anti-entropy repairs divergence but never reports it, so a cluster can sit
  // split for as long as nobody looks. The terminal client and the Android app
  // both have this; the desktop could ask in its engine but gave the user no
  // way to.
  let verdict = null;
  let verifying = false;
  const verifyButton = h('button', {
    class: 'btn', type: 'button', text: 'Verify replicas',
    onclick: async () => {
      if (verifying) return;
      verifying = true;
      verifyButton.textContent = 'Verifying…';
      verifyButton.disabled = true;
      try {
        verdict = await api.diag.consistency();
      } finally {
        verifying = false;
        verifyButton.textContent = 'Verify replicas';
        verifyButton.disabled = false;
        paint();
      }
    },
  });
  const root = h('div', { class: 'pane-body-inner' },
    h('div', { class: 'toolbar' },
      h('button', {
        class: 'btn', type: 'button', text: 'Copy report', onclick: () => api.diag.copyReport(),
      }),
      h('button', { class: 'btn ghost', type: 'button', text: 'Refresh', onclick: () => refresh() }),
      verifyButton,
      h('span', { class: 'chip', text: 'refreshed every 2s' })),
    body);

  const line = (k, v) => h('div', { class: 'line' },
    h('span', { class: 'k', text: k }), h('span', { class: 'v', text: v }));

  const section = (title, ...rows) => h('div', { class: 'card' }, h('h3', { text: title }), ...rows.flat());

  let timer = null;

  async function refresh() {
    const result = await api.diag.snapshot();
    state.diag = result;
    paint();
  }

  function paint() {
    clear(body);
    if (!state.diag) {
      body.append(h('div', { class: 'empty', text: 'Collecting…' }));
      return;
    }
    const { diagnostics: d, checks, bootstrap } = state.diag;
    const now = Date.now();

    body.append(section('Health', checks.map((c) => h('div', { class: `check ${c.severity}` },
      h('div', { class: 'title', text: `${symbolFor(c.severity)} ${c.title}` }),
      h('div', { class: 'detail', text: c.detail })))));

    body.append(section('Identity',
      line('address', d.addr),
      line('nickname', d.nick),
      line('node id', d.nodeId),
      line('cluster', d.cluster),
      line('key fingerprint', `${d.keyFingerprint}${d.pskSet ? ' (psk set)' : ' (no psk)'}`),
      line('encryption', d.allowUnencrypted ? 'not required while upgrading' : 'required'),
      (d.acceptedKeys || []).length ? line('also accepting', d.acceptedKeys.join(', ')) : null,
      h('div', { class: 'kv-meta mt6', text:
        'Two nodes talk only when this fingerprint matches. Compare it with another machine before '
        + 'suspecting the network.' })));

    body.append(section('Sockets',
      line('state', d.running ? `running, up ${S.formatUptime(d.uptimeSec)}` : 'stopped'),
      line('port', `configured ${d.configuredPort}, bound ${d.boundPort}`),
      line('stream listener', d.streamListener ? 'yes' : 'no'),
      line('advertising', d.advertiseHost || `${d.localIpv4} (auto)`),
      line('seeds', d.seeds.join(', ') || '(none)'),
      line('intervals', `gossip ${d.gossipIntervalMs / 1000}s · heartbeat ${d.heartbeatIntervalMs / 1000}s · `
        + `evict ${d.evictThresholdMs / 1000}s · sweep ${d.sweepIntervalMs / 1000}s`),
      line('bootstrap role', bootstrap.running
        ? `listening on ${bootstrap.port}, ${bootstrap.nodes} registered`
        : 'stopped'),
      line('state file', d.dataFile || '(none)')));

    const m = d.metrics;
    body.append(section('Traffic',
      line('packets', `${m.packetsSent} sent · ${m.packetsReceived} received`),
      line('bytes', `${S.formatBytes(m.bytesSent)} sent · ${S.formatBytes(m.bytesReceived)} received`),
      line('rate', `${m.rates.packetsSent.toFixed(1)}/s out · ${m.rates.packetsReceived.toFixed(1)}/s in`),
      line('errors', `${m.sendErrors} send · ${m.streamErrors} stream`),
      line('dropped', `${m.authFailures} auth · ${m.replayDrops} replay · ${m.skewDrops} skew · `
        + `${m.malformedDrops} malformed · ${m.unencryptedDrops || 0} unencrypted`),
      line('anti-entropy', `${m.aeRounds} rounds · ${m.aePushed} pushed · ${m.aePulled} pulled`),
      ...(d.repairs || []).filter((r) => r.queued || r.failed || r.deferred).map((r) => line(`repairs to ${r.addr}`,
        `${r.queued} queued · oldest ${r.oldestSec}s · ${r.bytesPerSec} B/s · ${r.deferred} deferred · ${r.failed} failed`)),
      line('state sync', `${m.stateSyncOut} served · ${m.stateSyncIn} received`),
      m.kinds.map((k) => line(k.kind, `${k.sent} sent · ${k.received} received`))));

    body.append(section('Store',
      line('keys', String(d.store.keys)),
      line('tombstones', `${d.store.tombstones}${d.tombstoneTtlSec > 0
        ? `, GC after ${d.tombstoneTtlSec}s` : ', kept forever'}`),
      line('value bytes', S.formatBytes(d.store.valueBytes)),
      line('lamport clock', String(d.store.clock)),
      line('keys with history', String(d.store.historyKeys)),
      d.store.largestKey
        ? line('largest value', `${d.store.largestKey} (${S.formatBytes(d.store.largestValueBytes)})`)
        : null,
      line('digest cursor', d.store.digestCursor || '(start of keyspace)'),
      line('buffers', `${d.chatLines} chat lines · ${d.activityLines} activity lines`)));

    body.append(section(`Peers (${d.peers.length})`,
      d.peers.length ? d.peers.map((p) => h('div', { class: 'check' },
        h('div', { class: 'title', color: S.colorFor(p.addr), text: p.nick || p.addr }),
        h('div', { class: 'kv-meta', text: `${p.addr} · in ${p.packetsIn} pkt / ${S.formatBytes(p.bytesIn)}`
          + ` · out ${p.packetsOut} pkt / ${S.formatBytes(p.bytesOut)}`
          + (p.rejected ? ` · ${p.rejected} rejected` : '')
          + (p.sendErrors ? ` · ${p.sendErrors} send errors` : '') }),
        h('div', { class: 'kv-meta', text:
          (p.lastSeenMs ? `seen ${S.formatUptime((now - p.lastSeenMs) / 1000)} ago` : 'never heard from')
          + (p.advertisedPeers >= 0 ? ` · advertises ${p.advertisedPeers} peers` : ' · never gossiped') })))
        : h('div', { class: 'kv-meta', text: 'No peers. Nothing replicates until one is learned.' })));

    if (d.strangers.length) {
      body.append(section(`Unknown sources (${d.strangers.length})`,
        h('div', { class: 'kv-meta', text:
          'These addresses sent packets without being peers — the sign of a node whose advertised address '
          + 'is not the one it sends from.' }),
        d.strangers.map((p) => line(p.addr, `in ${p.packetsIn} pkt / ${S.formatBytes(p.bytesIn)}`
          + ` · rejected ${p.rejected}`))));
    }

    const groups = componentsOf(d.topology);
    body.append(section('Topology',
      line('nodes', String(d.topology.nodes.length)),
      line('links', String(d.topology.links.length)),
      line('groups', String(groups.length)),
      groups.map((g, i) => line(`group ${i + 1}`, `${g.length}: ${g.join(', ')}`)),
      d.topology.links.filter((l) => l.kind === 'observed').map((l) => line('unconfirmed', `${l.a} → ${l.b}`))));

    if (verdict) body.append(consistencyCard(verdict));
  }

  return {
    root,
    update: paint,
    mounted: () => {
      refresh();
      timer = setInterval(refresh, 2000);
    },
    unmounted: () => clearInterval(timer),
  };
};

/**
 * What the replicas actually hold right now, by name.
 *
 * A bucket index localises a disagreement to a sixteenth of the keyspace,
 * which on a few hundred keys is still a list to read by hand. The check knows
 * the key; this is where it says so.
 */
function consistencyCard(r) {
  const rows = [];
  const line = (k, v) => h('div', { class: 'line' },
    h('span', { class: 'k', text: k }), h('span', { class: 'v', text: v }));

  rows.push(line('this node', `${r.keys} keys, ${r.tombstones} tombstones, clock ${r.clock}`));
  if (!r.peers.length) rows.push(h('div', { class: 'kv-meta mt6', text: 'No peers to compare against.' }));

  for (const p of r.peers) {
    const name = p.nick ? `${p.nick} (${p.addr})` : p.addr;
    if (!p.reachable) {
      rows.push(line(name, `did not answer: ${p.error || 'no reply'}`));
      continue;
    }
    if (p.error) { rows.push(line(name, `comparison unavailable: ${p.error}`)); continue; }
    rows.push(line(name, p.agrees
      ? `agrees — ${p.keys} keys, clock ${p.clock}`
      : `disagrees — ${p.keys} keys, clock ${p.clock}`));
    if (p.agrees) continue;
    if (!p.differences.length) {
      // No names means the peer could not be asked for them — an older node,
      // or a second round that failed. The ranges are all there is to say.
      rows.push(h('div', { class: 'kv-meta mt6',
        text: `differs in ${p.differingBuckets.length} of ${S.FINGERPRINT_BUCKETS} key ranges` }));
      continue;
    }
    for (const d of p.differences) {
      rows.push(h('div', { class: 'line' },
        h('span', { class: 'k', text: d.key }),
        h('span', { class: 'v', text: `here ${describeSide(d.local, d.localDeleted)}  ·  there ${describeSide(d.remote, d.remoteDeleted)}` })));
    }
    if (p.moreDifferences) {
      rows.push(h('div', { class: 'kv-meta mt6', text: `and ${p.moreDifferences} more` }));
    }
  }

  if (r.unreachable) {
    rows.push(h('div', { class: 'kv-meta mt6', text:
      `${r.unreachable} peer(s) did not answer; a silent peer says nothing about whether it agrees.` }));
  }
  if (!r.converged) {
    rows.push(h('div', { class: 'kv-meta mt6', text:
      'Anti-entropy repairs this on its own. A disagreement that persists across several checks is '
      + 'the one worth chasing.' }));
  }
  return h('div', { class: 'card' },
    h('h3', { text: r.converged ? 'Replicas agree' : 'Replicas disagree' }), ...rows);
}

/**
 * One side of a difference, in the terms that decide what to do about it: a
 * key missing on one side is a write that never arrived, two versions is a
 * race anti-entropy will settle, and a tombstone against a value is a delete
 * still travelling.
 */
function describeSide(version, deleted) {
  if (!version) return 'absent';
  return deleted ? `deleted ${version}` : version;
}

function symbolFor(severity) {
  if (severity === 'ok') return '✓';
  if (severity === 'warn') return '!';
  if (severity === 'error') return '✗';
  return '·';
}

/** Bootstrap: the rendezvous role, so this machine can be the meeting point. */
screens.bootstrap = () => {
  const card = h('div', { class: 'card' });
  const rows = h('div', { class: 'rows' });
  const root = h('div', { class: 'pane-body-inner' }, card, rows);

  const update = () => {
    const s = state.bootstrapStatus;
    clear(card);
    card.append(
      h('h3', { text: 'Rendezvous service' }),
      h('div', { class: 'line' }, h('span', { class: 'k', text: 'state' }),
        h('span', {
          class: 'v',
          text: s.running
            ? `listening on udp+tcp :${s.boundPort || s.port} · ${s.nodes} nodes · up ${S.formatUptime(s.uptimeSec)}`
            : `stopped · port ${s.port}`,
        })),
      h('div', { class: 'line' }, h('span', { class: 'k', text: 'cluster' }),
        h('span', { class: 'v', text: s.cluster || (state.settings ? state.settings.cluster : '') })),
      h('div', { class: 'kv-meta mt6', text:
        'It knows the set of node addresses and nothing else: never KV data, never chat. Point other nodes '
        + `at this machine's address on port ${s.port}.` }),
      s.member ? h('div', { class: 'kv-meta mt6', text: s.role === 'rendezvous' ? 'Only for members.'
        : `Only for members. An administrator has to approve it: ${s.member}` }) : null,
      h('div', { class: 'btn-row' },
        s.running
          ? h('button', { class: 'btn', type: 'button', text: 'Stop', onclick: () => api.bootstrap.stop() })
          : h('button', {
            class: 'btn primary', type: 'button', text: 'Start', onclick: () => api.bootstrap.start(),
          })));

    clear(rows);
    if (!state.bootstrapRoster.length) {
      rows.append(h('div', { class: 'empty', text: 'No nodes registered.' }));
      return;
    }
    const now = nowSec();
    for (const entry of state.bootstrapRoster) {
      rows.append(h('div', { class: 'peer-row' },
        h('div', { class: 'grow' },
          h('div', { class: 'peer-name', text: entry.nick || entry.addr }),
          h('div', { class: 'peer-addr', text: entry.addr })),
        // A frozen "seen 0s ago" under a stopped service reads as a live roster:
        // nothing is checking in, so nothing is ageing either.
        h('span', {
          class: 'peer-age',
          text: s.running ? `seen ${S.formatUptime(now - entry.lastSeen)} ago` : 'registered',
        })));
    }
  };

  return { root, update };
};

/** What protects the stored data and the keys, and the way back in when they are locked. */
function storageCard() {
  const box = h('div', {});
  const draw = (status) => {
    clear(box);
    for (const line of S.describeStorage(status)) box.append(h('div', { class: 'kv-meta my8', text: line }));
    const act = (text, fn) => h('button', {
      class: 'btn', type: 'button', text,
      onclick: async () => {
        try { await fn(); } catch (e) { toast('error', e.message || String(e)); }
      },
    });
    if (status.hasKey) {
      box.append(act('Copy recovery key', async () => {
        await api.storage.copyKey();
        toast('ok', 'Recovery key copied. Keep it somewhere safe, then clear the clipboard.');
      }));
    }
    if (!status.locked) return;
    const key = passwordField('Recovery key');
    box.append(key.field, h('div', { class: 'btn-row' },
      act('Unlock', async () => {
        draw(await api.storage.unlock(key.input.value));
        toast('ok', 'The stored data is open. Start the node again.');
      }),
      act('Set locked data aside', async () => {
        if (!window.confirm('Start again without the locked data?\n\nThe files are renamed, not deleted, and only their '
          + 'recovery key opens them. This node starts empty with a new identity and fills up from other nodes.')) return;
        draw(await api.storage.setAside());
        toast('ok', 'Locked data set aside. Start the node again.');
      })));
  };
  api.storage.status().then(draw).catch((e) => toast('error', e.message || String(e)));
  return box;
}

/** Settings: everything the two roles are configured with. */
screens.settings = () => {
  const s = state.settings || {};
  const fields = {};
  const field = (name, label, opts = {}) => {
    const input = h('input', {
      type: opts.type || 'text',
      value: s[name] === undefined ? '' : String(s[name]),
    });
    fields[name] = input;
    return h('label', { class: 'field' }, h('span', { text: label }), input);
  };
  const check = (name, label) => {
    const input = h('input', { type: 'checkbox', checked: !!s[name] });
    fields[name] = input;
    return h('label', { class: 'check mb10' }, input, label);
  };

  const form = h('div', { class: 'card form' },
    h('h3', { text: 'Node' }),
    field('nick', 'Nickname'),
    field('port', 'Node port', { type: 'number' }),
    field('advertiseHost', 'Advertise host (blank = this machine’s LAN address)'),
    field('seeds', 'Bootstrap seeds, comma separated'),
    field('cluster', 'Cluster name'),
    field('durability', 'Persistence: snapshot, journal, journal-sync'),
    field('psk', 'Pre-shared key', { type: 'password' }),
    field('pskAccept', 'Another key to accept (only while changing the key)', { type: 'password' }),
    check('allowUnencrypted', 'Allow nodes that do not encrypt yet (only while upgrading)'),
    field('admins', 'Administrators: member ids, comma separated, or self (blank = everybody with the key belongs)'),
    h('div', { class: 'kv-meta my8', text:
      'With administrators, only members they approve are talked to; the Peers screen lists them and shows this '
      + 'node’s member id. Enter the same ones on every node.' }),
    field('tombstoneTtlSec', 'Tombstone GC after (seconds, 0 = never)', { type: 'number' }),
    h('h3', { class: 'h3-gap', text: 'Storage limits' }),
    field('maxValueBytes', 'Largest value accepted, in bytes (0 = no limit)', { type: 'number' }),
    field('maxKeys', 'Most keys accepted (0 = no limit)', { type: 'number' }),
    h('div', { class: 'kv-meta my8', text:
      'Applied to local writes and to what peers send. Nothing already stored is deleted. Use the same limits on '
      + 'every node: a key one node refuses and another holds never converges.' }),
    h('h3', { class: 'h3-gap', text: 'Stored data' }),
    check('encryptStorage', 'Encrypt stored data'),
    storageCard(),
    h('h3', { class: 'h3-gap', text: 'Chat' }),
    field('chatHistory', 'Lines of chat to keep (0 = only the recent ones)', { type: 'number' }),
    h('div', { class: 'kv-meta my8', text:
      'Older lines are dropped, here only. What a node lacks it gets from any other that still has it.' }),
    h('h3', { class: 'h3-gap', text: 'Repairs' }),
    field('repairRate', 'Most bytes a second sent to repair other nodes (0 = no limit)', { type: 'number' }),
    h('div', { class: 'kv-meta my8', text:
      'For slow connections. Shared fairly between the nodes that need repairs; new writes and chat are not slowed.' }),
    h('h3', { class: 'h3-gap', text: 'Rendezvous' }),
    field('bootstrapPort', 'Bootstrap port', { type: 'number' }),
    check('bootstrapMembersOnly', 'Only for members: with administrators, nobody else gets the addresses of the nodes. Every node has to be of this version'),
    h('h3', { class: 'h3-gap', text: 'On launch' }),
    check('autoStartNode', 'Start the node automatically'),
    check('autoStartBootstrap', 'Start the rendezvous service automatically'),
    check('startAtLogin', 'Start this app when you log in'),
    h('div', { class: 'kv-meta my8', text: 'With “Keep running in the system tray” it then starts without its window.' }),
    h('h3', { class: 'h3-gap', text: 'Notifications' }),
    check('notifyMessages', 'Messages to you'),
    check('notifyJoins', 'Devices that ask to join, on an administrator’s node'),
    field('notifyKeys', 'Changes of keys that start with (comma separated, * for all, blank for none)'),
    h('div', { class: 'kv-meta my8', text: 'Only while this window is not in front, and only for what other nodes do. They name keys and never show values.' }),
    h('h3', { class: 'h3-gap', text: 'On closing the window' }),
    check('closeToTray', 'Keep running in the system tray'),
    h('div', { class: 'kv-meta my8', text:
      'Quit from the tray icon or the Node menu. If your desktop shows no tray icon (GNOME needs an extension), '
      + 'start the app again to get the window back.' }),
    h('div', { class: 'kv-meta my8', text:
      'Every packet is encrypted. Without a pre-shared key the key comes from the cluster name alone, which '
      + 'keeps two clusters on one network apart but provides no secrecy. Nodes only talk to peers with the same '
      + 'key and cluster; spaces around either are trimmed, since a pasted key that brings one along would '
      + 'otherwise cut this node off with nothing on screen to show it.' }),
    h('div', { class: 'kv-meta my8', text:
      'With administrators, change the key on an administrator’s Peers screen: the members get it by themselves. Without: '
      + 'accept the new key on every node, then use it on every node and accept the old one, then stop accepting the old one.' }),
    h('div', { class: 'btn-row' },
      h('button', {
        class: 'btn primary',
        type: 'button',
        text: 'Apply',
        onclick: async () => {
          const partial = {
            nick: fields.nick.value,
            port: Number(fields.port.value),
            advertiseHost: fields.advertiseHost.value,
            seeds: fields.seeds.value,
            cluster: fields.cluster.value,
            durability: fields.durability.value,
            psk: fields.psk.value,
            pskAccept: fields.pskAccept.value,
            allowUnencrypted: fields.allowUnencrypted.checked,
            admins: fields.admins.value,
            encryptStorage: fields.encryptStorage.checked,
            tombstoneTtlSec: Number(fields.tombstoneTtlSec.value),
            bootstrapPort: Number(fields.bootstrapPort.value),
            maxValueBytes: fields.maxValueBytes.value.trim() === '' ? 0 : Number(fields.maxValueBytes.value),
            maxKeys: fields.maxKeys.value.trim() === '' ? 0 : Number(fields.maxKeys.value),
            repairRate: fields.repairRate.value.trim() === '' ? 0 : Number(fields.repairRate.value),
            chatHistory: fields.chatHistory.value.trim() === '' ? 0 : Number(fields.chatHistory.value),
            bootstrapMembersOnly: fields.bootstrapMembersOnly.checked,
            autoStartNode: fields.autoStartNode.checked,
            autoStartBootstrap: fields.autoStartBootstrap.checked,
            closeToTray: fields.closeToTray.checked,
            startAtLogin: fields.startAtLogin.checked,
            notifyMessages: fields.notifyMessages.checked,
            notifyJoins: fields.notifyJoins.checked,
            notifyKeys: fields.notifyKeys.value,
          };
          try {
          if (partial.cluster.trim() && partial.cluster.trim() !== state.settings.cluster) {
            const preview = await api.app.previewCluster(partial.cluster);
            if (!window.confirm(`Switch from ${preview.from} to ${preview.destination}?\nCurrent profile: ${preview.currentEntries} entries retained.\nDestination: ${preview.destinationEntries === null ? "entry count not known until it is loaded" : `${preview.destinationEntries} entries`}.\n${preview.policy}`)) return;
          }
          if (partial.maxValueBytes !== state.settings.maxValueBytes || partial.maxKeys !== state.settings.maxKeys) {
            const warning = S.describeLimits(await api.app.previewLimits(partial));
            if (warning && !window.confirm(`Apply these storage limits?\n\n${warning}`)) return;
          }
          state.settings = await api.app.applySettings(partial);
          // What the store refused is put back the way it is in effect; the
          // runtime has already raised a warning saying why, which an "applied"
          // toast beside it would contradict.
          const notKept = S.settingsNotKept(partial, state.settings);
          for (const name of notKept) fields[name].value = String(state.settings[name] ?? '');
          fields.encryptStorage.checked = state.settings.encryptStorage;
          if (notKept.length === 0 && partial.encryptStorage === state.settings.encryptStorage) toast('ok', 'Settings applied');
          render();
          } catch (e) { toast('error', e.message || String(e)); }
        },
      })),
    h('div', { class: 'kv-meta mt8', text:
      'Changing the port, cluster or key restarts whichever role is running: those are baked into the '
      + 'socket and the codec.' }));

  // The form is deliberately not repainted on engine events: it would take the
  // cursor out of a half-typed key twice a second.
  // The key alone can change by itself, and is put in unless somebody is editing it.
  let shown = s.psk;
  return { root: h('div', { class: 'pane-body-inner' }, joinCard(), form), update: () => {
    if (state.settings.psk !== shown && fields.psk.value === shown) fields.psk.value = state.settings.psk;
    shown = state.settings.psk;
  } };
};

// ---- shell ------------------------------------------------------------------

const mounted = new Map();

function paneFor(id) {
  return document.getElementById(id);
}

function mountScreen(paneId, name) {
  const pane = paneFor(paneId);
  if (!pane) return;
  const current = mounted.get(paneId);
  if (current && current.name === name) {
    current.screen.update();
    return;
  }
  if (current && current.screen.unmounted) current.screen.unmounted();
  const screen = screens[name]();
  const body = pane.querySelector('.pane-body');
  clear(body);
  body.append(screen.root);
  pane.dataset.screen = name;
  const caption = pane.querySelector('.caption-title');
  if (caption) caption.textContent = (S.SCREENS.find((s) => s.id === name) || {}).title || name;
  mounted.set(paneId, { name, screen });
  screen.update();
  if (screen.mounted) screen.mounted();
}

function buildRail() {
  const rail = document.getElementById('rail');
  clear(rail);
  for (const entry of S.SCREENS) {
    rail.append(h('button', {
      class: 'rail-item',
      type: 'button',
      'data-screen': entry.id,
      onclick: () => show(entry.id),
    }, h('span', { class: 'glyph', text: entry.icon }), h('span', { text: entry.title })));
  }
}

function ensureSidePane() {
  const panes = document.getElementById('panes');
  let side = document.getElementById('pane-side');
  if (ui.split && ui.splitAvailable) {
    if (!side) {
      side = h('section', { class: 'pane', id: 'pane-side' },
        h('div', { class: 'pane-caption' },
          h('span', { class: 'caption-title' }),
          h('button', {
            class: 'btn tiny ghost',
            type: 'button',
            title: 'Show this screen in the main pane',
            text: '←',
            onclick: () => show(companion()),
          }),
          h('button', {
            class: 'btn tiny ghost',
            type: 'button',
            title: 'Close the second pane',
            text: '✕',
            onclick: () => setSplit(false),
          })),
        h('div', { class: 'pane-body' }));
      panes.append(side);
    }
  } else if (side) {
    const current = mounted.get('pane-side');
    if (current && current.screen.unmounted) current.screen.unmounted();
    mounted.delete('pane-side');
    side.remove();
  }
  document.body.classList.toggle('split', !!(ui.split && ui.splitAvailable));
}

const companion = () => S.companionOf(ui.screen);

function show(name) {
  ui.screen = name;
  render();
  const current = mounted.get('pane-main');
  if (current && current.screen.focus) current.screen.focus();
}

function setSplit(on) {
  ui.split = on;
  render();
}

function renderTopbar() {
  const s = state.status;
  const { label, tone } = S.statusLabel(s);
  const dot = document.getElementById('status-dot');
  dot.className = `dot ${tone}`;
  const labelEl = document.getElementById('status-label');
  labelEl.textContent = label;
  labelEl.className = `status-label ${tone}`;
  document.getElementById('status-addr').textContent = s.addr || '';

  const chips = document.getElementById('status-chips');
  clear(chips);
  const chip = (name, value, alert) => h('span', { class: `chip${alert ? ' alert' : ''}` },
    name, ' ', h('b', { text: String(value) }));
  // Filtered, not passed straight in: Element.append turns a null into the text
  // "null", so an absent chip would print the word.
  chips.append(...[
    chip('peers', s.peers, s.running && s.peers === 0),
    chip('keys', s.keys),
    s.tombstones ? chip('tombs', s.tombstones) : null,
    chip('up', S.formatUptime(s.uptimeSec)),
    state.bootstrapStatus.running ? chip('rendezvous', `${state.bootstrapStatus.nodes} nodes`) : null,
  ].filter(Boolean));

  const nodeBtn = document.getElementById('btn-node');
  nodeBtn.textContent = s.running ? 'Stop node' : 'Start node';
  nodeBtn.className = s.running ? 'btn' : 'btn primary';

  const splitBtn = document.getElementById('btn-split');
  splitBtn.disabled = !ui.splitAvailable;
  splitBtn.className = `btn ghost${ui.split && ui.splitAvailable ? ' on' : ''}`;
  splitBtn.title = ui.splitAvailable
    ? 'Show a second screen beside this one'
    : 'The window is too narrow for two panes';
}

function render() {
  ui.splitAvailable = S.splitFits(window.innerWidth, window.innerHeight);
  renderTopbar();
  ensureSidePane();
  mountScreen('pane-main', ui.screen);
  if (ui.split && ui.splitAvailable) mountScreen('pane-side', companion());
  for (const item of document.querySelectorAll('.rail-item')) {
    const name = item.dataset.screen;
    item.classList.toggle('active', name === ui.screen);
    item.classList.toggle('companion', ui.split && ui.splitAvailable && name === companion());
  }
}

/** Repaints only the screens that care about the change, so typing survives an event. */
function updateScreens(...names) {
  for (const [, entry] of mounted) {
    if (names.length === 0 || names.includes(entry.name)) entry.screen.update();
  }
}

async function boot() {
  buildRail();

  document.getElementById('btn-node').addEventListener('click', async () => {
    if (state.status.running) await api.node.stop();
    else await api.node.start();
  });
  document.getElementById('btn-split').addEventListener('click', () => setSplit(!ui.split));

  window.addEventListener('resize', () => {
    const available = S.splitFits(window.innerWidth, window.innerHeight);
    const changed = available !== ui.splitAvailable;
    ui.splitAvailable = available;
    if (changed) render();
    else updateScreens('graph');
  });

  api.events.onStatus((status) => {
    state.status = status;
    renderTopbar();
    updateScreens('peers', 'diag');
  });
  api.events.onEntries((entries) => {
    state.entries = entries;
    updateScreens('keys');
  });
  api.events.onPeers((peers) => {
    state.peers = peers;
    updateScreens('peers');
  });
  api.events.onMembers((members) => {
    state.members = members;
    updateScreens('peers');
  });
  api.events.onSettings((settings) => {
    state.settings = settings;
    updateScreens('settings', 'peers');
  });
  api.events.onChat((chat) => {
    state.chat = chat;
    updateScreens('chat');
  });
  api.events.onActivity((activity) => {
    state.activity = activity;
    updateScreens('activity');
  });
  api.events.onMetrics((metrics) => {
    state.metrics = metrics;
    updateScreens('activity');
  });
  api.events.onTopology((topology) => {
    state.topology = topology;
    updateScreens('graph');
  });
  api.events.onBootstrapRoster((roster) => {
    state.bootstrapRoster = roster;
    updateScreens('bootstrap');
  });
  api.events.onBootstrapStatus((status) => {
    state.bootstrapStatus = status;
    renderTopbar();
    updateScreens('bootstrap');
  });
  api.events.onAsk((what) => (what === 'export' ? exportDialog() : importBackup(what === 'seed')));
  api.events.onShow((name) => show(name));
  api.events.onToast(({ kind, text }) => toast(kind, text));

  const snapshot = await api.app.snapshot();
  Object.assign(state, snapshot);
  ui.split = S.splitFits(window.innerWidth, window.innerHeight);
  render();

  // Autostart happens before this renderer exists, so the toast for a failed
  // bind was sent to nobody. The snapshot carries the error across that gap.
  if (snapshot.lastError) toast('error', snapshot.lastError);

  // Ages are only true for an instant; without a tick the peer list shows how
  // stale a peer was when the screen opened.
  setInterval(() => {
    renderTopbar();
    updateScreens('peers', 'keys', 'bootstrap', 'graph');
  }, 1000);
}

// Test hooks for `electron . --selftest`: driving the real UI is the only way to
// catch a preload the sandbox broke or a screen that throws before its first paint.
window.__test = {
  show,
  setSplit,
  state,
  ui,
  submit: (text) => api.node.submit(text),
};

boot().catch((e) => {
  window.__errors.push(String(e && e.message));
  document.body.append(h('div', { class: 'empty', text: `Failed to start: ${e.message}` }));
});
