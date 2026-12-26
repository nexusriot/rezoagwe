'use strict';

// Everything shown here is other people's text: it only ever becomes text nodes
// and field values, never markup.

const $ = (id) => document.getElementById(id);
const LARGE = 8 << 20; // pb.LargeFileBytes: every node keeps a copy
const SHOWN = 1 << 20; // longer texts are for a file, not for a text field

function h(tag, props = {}, ...children) {
  const e = document.createElement(tag);
  for (const [k, v] of Object.entries(props)) {
    if (k.startsWith('on')) e.addEventListener(k.slice(2), v);
    else if (k === 'class') e.className = v;
    else if (k in e && k !== 'list') e[k] = v;
    else if (v !== false && v != null) e.setAttribute(k, v === true ? '' : v);
  }
  e.append(...children.flat().filter((c) => c != null && c !== false));
  return e;
}

// ---- the gateway ----

let token = sessionStorage.getItem('rezoagwe-token') || '';
let session = null;

class Refused extends Error {
  constructor(status, message, confirmation) {
    super(message);
    this.status = status;
    this.confirmation = confirmation;
  }
}

async function api(method, path, { body, headers = {}, signal } = {}) {
  let res;
  try {
    res = await fetch(path, { method, body, signal, cache: 'no-store', headers: { ...headers, 'X-Rezoagwe-Token': token } });
  } catch (err) {
    if (err.name === 'AbortError') throw err;
    throw new Refused(0, 'the node cannot be reached');
  }
  if (res.ok || res.status === 304) return res;
  const text = await res.text();
  let answer = {};
  try { answer = JSON.parse(text); } catch { /* plain text */ }
  // A consistency report comes with 409 when replicas differ.
  if (res.status === 409 && answer.peers) return new Response(text);
  if (res.status === 401) signOut('This token is not the right one.');
  throw new Refused(res.status, answer.error || text || res.statusText, answer.confirmation);
}

const json = async (method, path, opt) => (await api(method, path, opt)).json();
const q = encodeURIComponent;

// A browser takes these for a way up, however they are written.
function at(route, key) {
  if (key === '.' || key === '..') throw new Refused(0, `a browser cannot name the key "${key}"; use rezoagwectl`);
  return `/${route}/${q(key)}`;
}

// ---- small things ----

function toast(text, bad = false) {
  const t = h('div', { class: bad ? 'bad' : '' }, text);
  $('toasts').append(t);
  setTimeout(() => t.remove(), bad ? 12000 : 5000);
}

// run reports what goes wrong, and keeps a button from being pressed twice.
async function run(button, work) {
  if (button) button.disabled = true;
  try {
    return await work();
  } catch (err) {
    if (err.name !== 'AbortError' && err.status !== 401) toast(err.message, true);
  } finally {
    if (button) button.disabled = false;
  }
}

const act = (label, work, props = {}) => h('button', { type: 'button', ...props, onclick: (e) => run(e.currentTarget, work) }, label);

function ask(title, detail, yes, danger = true) {
  return new Promise((resolve) => {
    const d = $('ask');
    d.replaceChildren(h('h2', {}, title), h('p', {}, detail), h('div', { class: 'row' },
      h('button', { type: 'button', class: danger ? 'danger' : 'primary', onclick: () => d.close('yes') }, yes),
      h('button', { type: 'button', onclick: () => d.close('') }, 'Cancel')));
    d.returnValue = '';
    d.onclose = () => resolve(d.returnValue === 'yes');
    d.showModal();
  });
}

const when = (secs) => (secs ? new Date(secs * 1000).toLocaleString() : '');
const size = (n) => (n < 1024 ? `${n} bytes` : n < 1 << 20 ? `${(n / 1024).toFixed(1)} KiB` : `${(n / (1 << 20)).toFixed(1)} MiB`);
const writable = () => !session.read_only;
const table = (heads, rows, cls = '') => h('div', { class: 'wide' }, h('table', { class: cls },
  h('thead', {}, h('tr', {}, heads.map((x) => h('th', { scope: 'col' }, x)))), h('tbody', {}, rows)));
const cells = (...values) => h('tr', {}, values.map((v) => h('td', {}, v)));

// qrCode draws lines of # and . with the margin a reader needs.
function qrCode(rows) {
  if (!rows?.length) return null;
  const margin = 4;
  const scale = 5;
  const side = (rows.length + 2 * margin) * scale;
  const c = h('canvas', { width: side, height: side, role: 'img', 'aria-label': 'Invitation as a QR code' });
  const g = c.getContext('2d');
  g.fillStyle = '#fff';
  g.fillRect(0, 0, side, side);
  g.fillStyle = '#000';
  rows.forEach((row, y) => [...row].forEach((x, i) => { if (x === '#') g.fillRect((i + margin) * scale, (y + margin) * scale, scale, scale); }));
  return c;
}

function save(bytes, name) {
  const url = URL.createObjectURL(new Blob([bytes]));
  const a = h('a', { href: url, download: name });
  a.click();
  setTimeout(() => URL.revokeObjectURL(url), 60000);
}

function saidBy(c) {
  const who = c.peers.map((p) => `${p.nick || p.addr}: ${p.reason || p.state || 'no answer'}`).join('; ');
  return `${c.confirmed} other node(s) saved it${who ? ` (${who})` : ''}`;
}

// shownValue is the start of a value in a list.
const shownValue = (e, most) => (e.private === 'locked' ? '(not readable here)' : e.enc ? 'not text' : (e.value || '').slice(0, most));

// ---- keys ----

const keys = {
  what: ['kv'], search: '', pages: 1, open: null, // {key, version, type, bytes, expires} or {fresh}
  dirty: false, copies: '',

  render(root) {
    this.listEl = h('ul', { class: 'list' });
    this.moreEl = h('div', { class: 'row' });
    this.detailEl = h('section', { class: 'panel', 'aria-label': 'Value' });
    const search = h('input', { type: 'search', class: 'grow', placeholder: 'Find keys', 'aria-label': 'Find keys', value: this.search });
    let wait;
    search.addEventListener('input', () => {
      clearTimeout(wait);
      wait = setTimeout(() => { this.search = search.value; this.pages = 1; run(null, () => this.list()); }, 200);
    });
    const file = h('input', { type: 'file', hidden: true, onchange: () => run(null, () => this.upload(file)) });
    this.frame = h('div', { class: 'keys' },
      h('section', { class: 'panel', 'aria-label': 'Keys' },
        h('div', { class: 'row' }, search),
        writable() && h('div', { class: 'row' },
          act('New key', () => this.create()), act('Store a file', () => file.click()), file),
        this.listEl, this.moreEl),
      this.detailEl);
    root.append(this.frame);
    this.show();
  },

  async refresh() {
    await this.list();
    if (this.open && !this.open.fresh) await this.load(this.open.key, true);
  },

  async list() {
    const search = this.search;
    const entries = [];
    let after = '';
    for (let i = 0; i < this.pages; i++) {
      const page = await json('GET', `/kv?limit=100&preview=true&contains=${q(search)}&after=${q(after)}`);
      entries.push(...page.entries);
      after = page.next;
      if (!after) break;
    }
    if (search !== this.search) return; // typed on meanwhile
    this.listEl.replaceChildren(...entries.map((e) => h('li', {}, h('button', {
      type: 'button', 'aria-current': this.open?.key === e.key ? 'true' : null,
      onclick: (ev) => run(ev.currentTarget, () => this.pick(e.key)),
    }, h('span', {}, e.key || '(empty key)'),
    h('span', { class: 'muted mono' }, e.type && `${e.type} `, e.private && 'private ', shownValue(e, 200) || '(empty)', e.expires_at && ' ⏳')))));
    this.moreEl.replaceChildren(after
      ? act('Show more', () => { this.pages++; return this.list(); })
      : h('span', { class: 'muted' }, entries.length ? `${entries.length} key(s)` : search ? 'No key has this in its name.' : 'There are no keys yet.'));
  },

  async leave() {
    return !this.dirty || ask('Discard your changes?', 'The value you edited has not been saved.', 'Discard');
  },

  async pick(key) {
    if (!await this.leave()) return;
    this.dirty = false;
    await this.load(key);
    await this.list();
  },

  async create() {
    if (!await this.leave()) return;
    this.dirty = false;
    this.open = { fresh: true };
    this.show();
  },

  async load(key, quiet = false) {
    const had = quiet ? this.open : null;
    let res;
    try {
      res = await api('GET', at('kv', key), { headers: had ? { 'If-None-Match': had.etag || '' } : {} });
    } catch (err) {
      if (err.status === 403) {
        if (had !== this.open && quiet) return;
        if (this.dirty) return this.changed('This value is private now, and this node is not one of its readers.');
        this.open = { key, locked: true };
        this.show();
        return;
      }
      if (err.status !== 404) throw err;
      if (had !== this.open && quiet) return;
      if (this.dirty) return this.changed('Somebody deleted this key while you were editing it.');
      this.open = null;
      this.show();
      if (!quiet) throw err;
      return;
    }
    if (res.status === 304 || (quiet && this.open !== had)) return;
    const etag = res.headers.get('ETag');
    const next = {
      key, etag, version: etag.replaceAll('"', ''), type: res.headers.get('X-Rezoagwe-Type') || '',
      expires: Number(res.headers.get('X-Rezoagwe-Expires')) || 0,
      binary: (res.headers.get('Content-Type') || '').startsWith('application/octet-stream'),
      bytes: new Uint8Array(await res.arrayBuffer()),
    };
    if (quiet && this.open !== had) return;
    if (quiet && this.dirty) return this.changed('Somebody changed this value while you were editing it.');
    this.open = next;
    this.show();
  },

  // changed keeps what is being typed, and says that it is about an older value.
  changed(text) {
    this.noteEl.replaceChildren(h('p', { class: 'error', role: 'alert' }, text), h('div', { class: 'row' },
      act('Drop mine and show theirs', () => { this.dirty = false; return this.load(this.open.key); })));
  },

  show() {
    const o = this.open;
    this.frame.classList.toggle('open', Boolean(o));
    this.noteEl = h('div');
    const back = act('← Keys', async () => {
      if (await this.leave()) { this.dirty = false; this.open = null; this.show(); }
    }, { class: 'back' });
    if (!o) {
      this.detailEl.replaceChildren(h('p', { class: 'muted' }, 'Choose a key to see its value.'));
      return;
    }
    this.detailEl.replaceChildren(back, this.noteEl, ...(o.fresh ? this.freshForm() : o.locked ? this.lockedForm(o) : this.valueForm(o)));
  },

  confirmField() {
    const pick = h('select', { onchange: () => { this.copies = pick.value; } },
      [['', 'do not wait'], ['1', 'wait for 1 other node'], ['2', 'wait for 2 other nodes'], ['all', 'wait for all other nodes']]
        .map(([value, text]) => h('option', { value, selected: value === this.copies }, text)));
    return h('label', { class: 'row' }, 'After saving:', pick);
  },

  // write sends a change. What it answers is about the confirmation, if one was
  // asked for: the write itself is there either way.
  async write(method, path, body, headers = {}) {
    if (this.copies) headers['X-Rezoagwe-Confirm'] = this.copies;
    try {
      const res = await api(method, path, { body, headers });
      const n = res.headers.get('X-Rezoagwe-Confirmed');
      if (n !== null) toast((res.headers.get('Content-Type') || '').startsWith('application/json') ? `Saved. ${saidBy(await res.json())}` : `Saved. ${n} other node(s) saved it`);
      else toast('Saved');
    } catch (err) {
      if (!err.confirmation) throw err;
      toast(`Saved on this node, but not confirmed: ${saidBy(err.confirmation)}`, true);
    }
  },

  freshForm() {
    const key = h('input', { class: 'grow', 'aria-label': 'Key', oninput: () => { this.dirty = true; } });
    const kind = h('select', { 'aria-label': 'Kind', onchange: () => { body.hidden = kind.value !== ''; } },
      [['', 'text'], ['counter', 'counter'], ['set', 'set'], ['map', 'map']].map(([value, text]) => h('option', { value }, text)));
    const text = h('textarea', { 'aria-label': 'Value', oninput: () => { this.dirty = true; } });
    const ttl = h('input', { type: 'number', min: 1, 'aria-label': 'Expires after, in seconds', placeholder: 'never' });
    const elem = h('input', { class: 'grow', 'aria-label': 'First element or field', placeholder: 'first element, or field=value' });
    const body = h('div', {}, text, h('label', { class: 'row' }, 'Expires after, in seconds:', ttl));
    kind.addEventListener('change', () => { elem.hidden = kind.value !== 'set' && kind.value !== 'map'; });
    elem.hidden = true;
    return [h('h2', {}, 'New key'), h('div', { class: 'row' }, key, kind), body, elem, this.confirmField(),
      h('div', { class: 'row' }, act('Save', async () => {
        const k = key.value;
        if (!k) throw new Refused(0, 'Give the key a name.');
        if (kind.value === 'counter') await this.write('POST', `${at('counter', k)}?by=0`);
        else if (kind.value === 'set') await this.write('POST', at('set', k), elem.value);
        else if (kind.value === 'map') {
          const cut = elem.value.indexOf('=');
          if (cut < 1) throw new Refused(0, 'Give the first field as field=value.');
          await this.write('POST', `${at('map', k)}?field=${q(elem.value.slice(0, cut))}`, elem.value.slice(cut + 1));
        } else {
          try {
            await this.write('PUT', at('kv', k), text.value, { 'If-Match': '*', ...(ttl.value && { 'X-Rezoagwe-TTL': ttl.value }) });
          } catch (err) {
            throw err.status === 412 ? new Refused(412, `There is a key "${k}" already.`) : err;
          }
        }
        this.dirty = false;
        await this.load(k);
        await this.list();
      }, { class: 'primary' }))];
  },

  // A member may write what it cannot read.
  lockedForm(o) {
    const text = h('textarea', { 'aria-label': 'New value', oninput: () => { this.dirty = true; } });
    const extra = h('div');
    return [h('h2', {}, o.key || '(empty key)'), h('p', {}, 'This value is private, and this node is not one of its readers.'),
      writable() && h('div', {}, h('p', { class: 'muted' }, 'You can still replace it. Its readers will see the new value, and you will not.'), text, this.confirmField(),
        h('div', { class: 'row' }, act('Replace', async () => {
          if (!await ask(`Replace ${o.key}?`, 'You cannot see what is there now.', 'Replace')) return;
          await this.write('PUT', at('kv', o.key), text.value);
          this.dirty = false;
          await this.load(o.key);
          await this.list();
        }, { class: 'primary' }))),
      h('div', { class: 'row' }, act('Who wrote this', () => this.history(o.key, extra))), extra].filter(Boolean);
  },

  valueForm(o) {
    const edit = writable();
    const text = o.binary ? '' : new TextDecoder('utf-8', { ignoreBOM: true }).decode(o.bytes);
    const parts = [h('h2', {}, o.key || '(empty key)'),
      h('p', { class: 'muted' }, o.type && [h('span', { class: 'tag' }, o.type), ' '], `version ${o.version.split('+')[0]} · ${size(o.bytes.length)}`,
        o.expires ? ` · expires ${when(o.expires)}` : '')];
    const reload = async () => { this.dirty = false; await this.load(o.key); await this.list(); };
    const change = (path, body) => this.write('POST', path, body).then(reload);
    if (o.type === 'counter') {
      const by = h('input', { type: 'number', step: 1, value: 1, 'aria-label': 'Amount' });
      parts.push(h('h1', {}, text), edit && h('div', { class: 'row' }, by,
        act('Add', () => change(`${at('counter', o.key)}?by=${q(by.value)}`), { class: 'primary' }),
        act('Subtract', () => change(`${at('counter', o.key)}?by=${q(-Number(by.value))}`))), edit && this.confirmField());
    } else if (o.type === 'set') {
      const elem = h('input', { class: 'grow', 'aria-label': 'Element' });
      parts.push(table(['Element', ''], JSON.parse(text).map((x) => cells(x, edit && act('Remove', () => change(`${at('set', o.key)}?op=remove`, x)))), 'values'),
        edit && h('div', { class: 'row' }, elem, act('Add', () => change(at('set', o.key), elem.value), { class: 'primary' })), edit && this.confirmField());
    } else if (o.type === 'map') {
      const fields = Object.entries(JSON.parse(text));
      const field = h('input', { 'aria-label': 'Field', placeholder: 'field' });
      const value = h('input', { class: 'grow', 'aria-label': 'Value of the field', placeholder: 'value' });
      parts.push(table(['Field', 'Value', ''], fields.map(([k, v]) => cells(k, v, edit && [
        act('Edit', () => { field.value = k; value.value = v; value.focus(); }), ' ',
        act('Remove', () => change(`${at('map', o.key)}?op=remove&field=${q(k)}`))])), 'values'),
      edit && h('div', { class: 'row' }, field, value, act('Set field', () => change(`${at('map', o.key)}?field=${q(field.value)}`, value.value), { class: 'primary' })),
      edit && this.confirmField());
    } else if (o.binary || o.bytes.length > SHOWN) {
      parts.push(h('p', {}, o.binary ? 'This is not text. Save it as a file to look at it.' : 'This is too long to edit here. Save it as a file.'));
      if (edit) parts.push(h('p', { class: 'hint' }, '“Store a file” with this key as its name replaces it.'));
    } else {
      const area = h('textarea', { value: text, readOnly: !edit, 'aria-label': 'Value', oninput: () => { this.dirty = true; } });
      const ttl = h('input', { type: 'number', min: 1, 'aria-label': 'Expires after, in seconds', placeholder: 'never',
        value: o.expires ? Math.max(1, o.expires - Math.floor(Date.now() / 1000)) : '' });
      // A text field turns every line ending into \n.
      const crlf = text.includes('\r') && !/\r(?!\n)|(?<!\r)\n/.test(text);
      if (text.includes('\r') && !crlf) parts.push(h('p', { class: 'hint' }, 'This text mixes line endings; saving it here makes them all alike.'));
      const put = async (guard) => {
        const headers = guard ? { 'If-Match': o.etag } : {};
        if (ttl.value) headers['X-Rezoagwe-TTL'] = ttl.value;
        try {
          await this.write('PUT', at('kv', o.key), crlf ? area.value.replaceAll('\n', '\r\n') : area.value, headers);
        } catch (err) {
          if (err.status !== 412) throw err;
          this.changed('Somebody changed this value since it was shown here, so yours was not saved.');
          this.noteEl.lastChild.append(act('Save mine over it', () => put(false)));
          return;
        }
        await reload();
      };
      parts.push(area, edit && h('label', { class: 'row' }, 'Expires after, in seconds:', ttl), edit && this.confirmField(),
        edit && h('div', { class: 'row' }, act('Save', () => put(true), { class: 'primary' })));
    }
    const extra = h('div');
    parts.push(h('div', { class: 'row' },
      act('Save as a file', () => save(o.bytes, o.key.split('/').pop() || 'value')),
      act('Who wrote this', () => this.history(o.key, extra)),
      act('Do the others have it?', async () => {
        try {
          toast(saidBy(await json('POST', at('confirm', o.key))));
        } catch (err) {
          if (!err.confirmation) throw err;
          toast(saidBy(err.confirmation), true);
        }
      }, { title: 'Has every other node save this value, and shows which did', hidden: !edit }),
      edit && act('Delete', async () => {
        if (!await ask(`Delete ${o.key}?`, 'It is deleted on every node.', 'Delete')) return;
        await this.write('DELETE', at('kv', o.key));
        this.dirty = false;
        this.open = null;
        this.show();
        await this.list();
      }, { class: 'danger' })), extra);
    return parts.filter(Boolean);
  },

  async history(key, into) {
    const [sig, versions] = await Promise.all([json('GET', at('signature', key)), json('GET', at('history', key))]);
    const by = !sig.member ? 'The current value is not signed.'
      : `The current value is signed by ${sig.nick ? `${sig.nick}, ` : ''}member ${sig.member}${sig.barred ? ', who may not change this key' : sig.proven ? '' : ', who is not a known member'}.`;
    into.replaceChildren(h('h3', {}, 'History'), h('p', {}, by), sig.writers ? h('p', {}, `Only ${sig.writers} may change this key.`) : '',
      sig.readers ? h('p', {}, `Only ${sig.readers} can read its values.`) : '',
      table(['When', 'Version and writer', 'Value'], versions.reverse().map((v) => cells(when(v.at), v.version,
        v.deleted ? '(deleted)' : shownValue(v, 300))), 'values'));
  },

  async upload(input) {
    const file = input.files[0];
    input.value = '';
    if (!file || !await this.leave()) return;
    if (file.size >= LARGE && !await ask(`Store ${size(file.size)}?`, 'Every node of the cluster keeps a copy of it.', 'Store it', false)) return;
    const name = h('input', { class: 'grow', value: file.name, 'aria-label': 'Key' });
    this.dirty = false;
    this.open = { fresh: true };
    this.show();
    this.detailEl.replaceChildren(h('h2', {}, `Store ${file.name}`), h('p', { class: 'muted' }, size(file.size)),
      h('label', { class: 'row' }, 'As the key', name), this.confirmField(), h('div', { class: 'row' },
        act('Store', async () => {
          let guard = { 'If-Match': '*' };
          for (;;) {
            try {
              await this.write('PUT', at('kv', name.value), file, guard);
              break;
            } catch (err) {
              if (err.status !== 412) throw err;
              if (!await ask(`Replace ${name.value}?`, 'There is a value under this key already.', 'Replace')) return;
              guard = {};
            }
          }
          await this.load(name.value);
          await this.list();
        }, { class: 'primary' }), act('Cancel', () => { this.open = null; this.show(); })));
  },
};

// ---- the other sections ----

const peers = {
  what: ['peers'],
  render(root) { root.append(this.el = h('section', { class: 'panel' })); },
  async refresh() {
    const list = await json('GET', '/peers');
    this.el.replaceChildren(h('h2', {}, 'Peers'), list.length ? table(['Name', 'Address', 'Last heard'],
      list.map((p) => cells(p.nick || '', p.addr, p.last_seen ? `${p.age_sec} s ago` : 'not yet')))
      : h('p', { class: 'muted' }, 'This node knows no other node.'));
  },
};

const members = {
  what: ['peers'],
  render(root) { this.form = this.invite = this.readForm = null; root.append(this.el = h('div')); },
  async refresh() {
    const [o, key] = await Promise.all([json('GET', '/members'), json('GET', '/key')]);
    const can = o.admin && writable();
    const remove = async (m) => {
      const and = h('input', { type: 'checkbox', checked: true });
      if (!await ask(`Remove ${m.nick || 'member'} ${m.member}?`, h('span', {}, 'Nobody talks to this member from now on. What it has stored stays there. ',
        h('label', {}, and, ' Also change the pre-shared key, which it knows. The other members get the new one by themselves.')), 'Remove')) return;
      await api('POST', at('members', m.member), { body: JSON.stringify({ role: 'removed', change_key: and.checked }) });
      await this.refresh();
    };
    const set = async (m, role) => {
      const what = { writer: 'may read everything that is not private, and change what no rule keeps from it,', reader: 'may read, but not change anything', rendezvous: 'is given the member list and the pre-shared key, and nothing the cluster holds,' }[role];
      if (!await ask(`${m.nick || 'Member'} ${m.member}`, `This member ${what} from now on. Compare the member id with the one shown on that device.`,
        'Approve', false)) return;
      await api('POST', at('members', m.member), { body: JSON.stringify({ role }) });
      await this.refresh();
    };
    const row = (m, waiting) => cells(m.nick || '', h('span', { class: 'mono' }, m.member), waiting ? 'asks to join' : m.role, m.addr || '',
      can && m.role !== 'admin' && m.member !== o.self && h('span', { class: 'row' },
        (m.rendezvous || m.role === 'rendezvous') ? waiting && act('Approve', () => set(m, 'rendezvous'))
          : [m.role !== 'writer' && act('Approve', () => set(m, 'writer')), m.role !== 'reader' && act('Read only', () => set(m, 'reader'))],
        !waiting && m.role !== 'removed' && act('Remove', () => remove(m), { class: 'danger' })));
    const typing = this.el.contains(document.activeElement) && document.activeElement;
    this.el.replaceChildren(h('section', { class: 'panel' }, h('h2', {}, 'Members'),
      h('p', {}, 'This node is member ', h('span', { class: 'mono' }, o.self), o.role ? ` (${o.role})` : '', '.'),
      !o.managed && h('p', { class: 'muted' }, 'No administrator is set, so everybody with the pre-shared key belongs.'),
      [o.load_error, o.save_error].filter(Boolean).map((e) => h('p', { class: 'error' }, e)),
      o.managed && !o.admin && h('p', { class: 'muted' }, 'Only an administrator’s node can approve or remove members.'),
      table(['Name', 'Member', 'Rights', 'Address', ''], [...(o.waiting || []).map((m) => row(m, true)), ...(o.members || []).map((m) => row(m, false))])),
    o.admin && this.invitations(o, can), o.managed && this.key(o, can, key), o.managed && this.rules(o, can), o.managed && this.readers(o, can));
    if (typing?.isConnected) typing.focus();
  },

  // The code of an invitation is shown once, so it stays until it is put away.
  invitations(o, can) {
    const make = (role, days, addr) => async () => {
      const made = await json('POST', '/invites', { body: JSON.stringify({
        role: role.value, seconds: days.value * 86400, addrs: addr.value.split(',').map((a) => a.trim()).filter(Boolean) }) });
      this.invite.made = made;
      await this.refresh();
    };
    if (!this.invite) {
      const role = h('select', { 'aria-label': 'What the device may do' },
        [['writer', 'read and write'], ['reader', 'read only'], ['rendezvous', 'a rendezvous']].map(([v, t]) => h('option', { value: v }, t)));
      const days = h('select', { 'aria-label': 'How long it can be used' }, [[1, 'a day'], [7, 'a week'], [30, '30 days']].map(([v, t]) => h('option', { value: v }, t)));
      const addr = h('input', { class: 'grow', placeholder: 'address of this node, if the usual one does not work', 'aria-label': 'Address of this node' });
      this.invite = { made: null, el: h('div', { class: 'row' }, h('label', {}, 'Good for '), days, role, addr, act('Invite a device', make(role, days, addr), { class: 'primary' })) };
    }
    const made = this.invite.made;
    const state = (i) => (i.used ? `used by ${i.nick || i.member}` : i.expires * 1000 < Date.now() ? 'expired' : `open until ${when(i.expires)}`);
    return h('section', { class: 'panel' }, h('h2', {}, 'Invitations'),
      h('p', { class: 'muted' }, 'An invitation lets one device in, once, without a key to type. This node has to be running when it is used.'),
      made && h('div', { class: 'invitation' }, qrCode(made.qr),
        h('div', {}, h('p', {}, 'Scan this with a phone, or paste the code under Join in the app. It is shown only now. Whoever has it can use it.'),
          h('textarea', { readonly: true, rows: 4, class: 'mono', 'aria-label': 'Invitation code' }, made.code),
          h('p', { class: 'muted' }, `The device looks for this node at ${made.addrs.join(' or ')}.`),
          act('Done', async () => { this.invite.made = null; await this.refresh(); }))),
      can && !made && this.invite.el,
      o.invites.length > 0 && table(['Invitation', 'For', 'State', ''], o.invites.map((i) => cells(h('span', { class: 'mono' }, i.id), i.role, state(i),
        can && act(i.used || i.expires * 1000 < Date.now() ? 'Clear' : 'Cancel', async () => {
          await api('DELETE', at('invites', i.id));
          if (this.invite.made?.id === i.id) this.invite.made = null;
          await this.refresh();
        }, { class: 'danger' })))));
  },

  key(o, can, k) {
    const behind = (b) => `${b.nick || b.addr}: ${b.rendezvous ? 'a rendezvous that has not said that it has it' : b.old ? 'its version cannot take it; upgrade it' : 'not yet'}`;
    return h('section', { class: 'panel' }, h('h2', {}, 'Pre-shared key'),
      h('p', {}, k.seq ? `Changed ${k.seq} time(s), last on ${when(k.at)}. ` : 'It was never changed here. ', 'Fingerprint ', h('span', { class: 'mono' }, k.id), '.'),
      k.behind.length > 0 && h('p', {}, `Without the new key: ${k.behind.map(behind).join('; ')}.`),
      k.away.length > 0 && h('p', { class: 'muted' }, `Not here, and given the key when they return: ${k.away.join(', ')}.`),
      can && h('div', { class: 'row' }, act('Change the key', async () => {
        if (!await ask('Change the pre-shared key?', 'Every member that is here gets the new one within seconds, and the others when they return. Nobody else does.', 'Change it', false)) return;
        await json('POST', '/key', { body: '{}' });
        await this.refresh();
      })));
  },

  // The form outlives a refresh, or whoever fills it in would lose it when
  // somebody joins the cluster.
  rules(o, can) {
    const writers = JSON.stringify(o.members.filter((m) => m.role === 'writer'));
    if (this.form?.writers !== writers) this.form = { writers, el: null };
    const nick = (id) => (o.members.find((m) => m.member === id) || {}).nick || id.slice(0, 8);
    const who = (r) => (r.writers.includes('*') ? 'every writer' : r.writers.length ? `${r.writers.map(nick).join(', ')} and administrators` : 'administrators');
    const post = async (rule) => {
      const done = await json('POST', '/rules', { body: JSON.stringify(rule) });
      this.form = null;
      if (done.adopted) toast(`${done.adopted} value(s) that others wrote there were signed as this node’s, so that they still count.`);
      await this.refresh();
    };
    const prefix = h('input', { class: 'grow', placeholder: 'config/', 'aria-label': 'Keys that start with' });
    const mode = h('select', { 'aria-label': 'Who may change them', onchange: () => { picks.hidden = mode.value !== 'some'; } },
      [['some', 'these members'], ['admins', 'administrators only'], ['anyone', 'every writer']].map(([v, t]) => h('option', { value: v }, t)));
    const boxes = o.members.filter((m) => m.role === 'writer').map((m) => [m.member, h('input', { type: 'checkbox' }), m.nick]);
    const picks = h('div', { class: 'row' }, boxes.length ? boxes.map(([id, box, name]) => h('label', {}, box, ` ${name || ''} `, h('span', { class: 'mono' }, id.slice(0, 8))))
      : 'There is no member with the right to write.');
    const add = async () => {
      const chosen = mode.value === 'anyone' ? ['*'] : mode.value === 'admins' ? [] : boxes.filter(([, box]) => box.checked).map(([id]) => id);
      if (mode.value === 'some' && !chosen.length) throw new Refused(0, 'Choose at least one member.');
      const keys = prefix.value ? `keys that start with “${prefix.value}”` : 'every key';
      if (!await ask('Set this rule?', `On every node, ${keys} can then be changed by ${who({ writers: chosen })}${mode.value === 'anyone' ? '' : ', and nobody else'}.`, 'Set the rule', false)) return;
      await post({ prefix: prefix.value, writers: chosen });
    };
    return h('section', { class: 'panel' }, h('h2', {}, 'Who may change what'),
      h('p', { class: 'muted' }, 'The rule with the longest beginning that fits a key holds for it. This is about changing: who can read is below.'),
      o.rules.length ? table(['Keys that start with', 'May be changed by', ''], o.rules.map((r) => cells(h('span', { class: 'mono' }, r.prefix || '(every key)'), who(r),
        can && act('Remove', async () => {
          if (await ask(`Remove the rule for “${r.prefix}”?`, 'The next shorter rule that fits holds then, or every writer may change these keys.', 'Remove')) await post({ prefix: r.prefix, off: true });
        }, { class: 'danger' }))))
        : h('p', {}, 'There are no rules: every writer may change every key.'),
      can && (this.form.el ||= h('div', {}, h('div', { class: 'row' }, h('label', {}, 'Keys that start with '), prefix, mode), picks,
        h('div', { class: 'row' }, act('Set the rule', add, { class: 'primary' })))));
  },

  readers(o, can) {
    const candidates = o.members.filter((m) => m.role === 'writer' || m.role === 'reader');
    const known = JSON.stringify(candidates);
    if (this.readForm?.known !== known) this.readForm = { known, el: null };
    const nick = (id) => (o.members.find((m) => m.member === id) || {}).nick || id.slice(0, 8);
    const who = (ids) => (ids.length ? `${ids.map(nick).join(', ')} and administrators` : 'administrators');
    const post = async (rule) => {
      const done = await json('POST', '/private', { body: JSON.stringify(rule) });
      this.readForm = null;
      const parts = [`${done.rewritten} value(s) ${rule.off ? 'decrypted' : 'encrypted'}.`];
      if (done.typed) parts.push(`${done.typed} counter(s), sets or maps there stay readable for everybody.`);
      if (done.failed) parts.push(`${done.failed} value(s) stay as they were: ${done.failure}`);
      toast(parts.join(' '), done.failed > 0);
      await this.refresh();
    };
    const prefix = h('input', { class: 'grow', placeholder: 'secret/', 'aria-label': 'Private keys start with' });
    const boxes = candidates.map((m) => [m.member, h('input', { type: 'checkbox' }), m.nick]);
    const add = async () => {
      const chosen = boxes.filter(([, box]) => box.checked).map(([id]) => id);
      const keys = prefix.value ? `keys that start with “${prefix.value}”` : 'every key';
      if (!await ask('Make this private?', `Only ${who(chosen)} can then read the values of ${keys}. The other nodes keep them encrypted. Names of keys stay visible, and what somebody has read already cannot be taken back.`, 'Make it private', false)) return;
      await post({ prefix: prefix.value, readers: chosen });
    };
    return h('section', { class: 'panel' }, h('h2', {}, 'Who can read what'),
      h('p', { class: 'muted' }, 'Values are encrypted where the beginning of the key says so; the longest that fits holds. Whoever may write there can do so without being able to read.'),
      o.private.length ? table(['Keys that start with', 'Can be read by', ''], o.private.map((r) => cells(h('span', { class: 'mono' }, r.prefix || '(every key)'), who(r.readers),
        can && act('End', async () => {
          if (await ask(`Let everybody read “${r.prefix}”?`, 'The values are decrypted on every node.', 'Decrypt')) await post({ prefix: r.prefix, off: true });
        }, { class: 'danger' }))))
        : h('p', {}, 'Nothing is private: every member can read every value.'),
      can && (this.readForm.el ||= h('div', {}, h('div', { class: 'row' }, h('label', {}, 'Keys that start with '), prefix),
        h('div', { class: 'row' }, boxes.length ? boxes.map(([id, box, name]) => h('label', {}, box, ` ${name || ''} `, h('span', { class: 'mono' }, id.slice(0, 8)))) : 'Only administrators: there is no other member yet.'),
        h('div', { class: 'row' }, act('Make private', add, { class: 'primary' })))));
  },
};

const chat = {
  what: ['chat'], search: '', wanted: 100,
  render(root) {
    this.wanted = 100;
    const search = h('input', { type: 'search', placeholder: 'Search the chat', 'aria-label': 'Search the chat', value: this.search });
    let wait;
    search.addEventListener('input', () => {
      clearTimeout(wait);
      wait = setTimeout(() => { this.search = search.value; this.wanted = 100; run(null, () => this.refresh(true)); }, 250);
    });
    this.olderEl = h('div', { class: 'row' });
    this.linesEl = h('div', { id: 'lines', tabIndex: 0, 'aria-label': 'Chat' });
    const text = h('input', { class: 'grow', placeholder: 'Say something, or /help', 'aria-label': 'Message', autocomplete: 'off' });
    root.append(h('section', { class: 'panel chat' }, h('div', { class: 'row' }, h('h2', {}, 'Chat'), search), this.olderEl, this.linesEl,
      writable() && h('form', { class: 'row', onsubmit: (e) => {
        e.preventDefault();
        run(e.submitter, async () => {
          if (!text.value.trim()) return;
          await api('POST', '/chat', { body: text.value });
          text.value = '';
          await this.refresh(true);
        });
      } }, text, h('button', { class: 'primary' }, 'Send'))));
    this.first = true;
  },
  async refresh(toEnd = false) {
    const search = this.search;
    let lines = [];
    let before = '';
    do {
      const page = await json('GET', `/chat?limit=${Math.min(500, this.wanted - lines.length)}&q=${q(search)}&before=${q(before)}`);
      lines = [...page.lines, ...lines];
      before = page.next;
    } while (before && lines.length < this.wanted);
    if (search !== this.search) return;
    const el = this.linesEl;
    const atEnd = toEnd || this.first || el.scrollHeight - el.scrollTop - el.clientHeight < 40;
    const fromEnd = el.scrollHeight - el.scrollTop;
    this.first = false;
    el.replaceChildren(...lines.map((e) => {
      const name = e.nick || e.sender || '';
      const time = h('span', { class: 'muted' }, `${when(e.ts)} `);
      if (e.kind === 'system') return h('p', { class: 'system' }, time, e.text);
      if (e.kind === 'action') return h('p', {}, time, h('strong', {}, `* ${name} `), e.text);
      return h('p', {}, time, h('strong', {}, `${name}${e.kind === 'dm' ? ` → ${e.to || 'you'}` : ''}: `), e.text);
    }));
    if (!lines.length) el.append(h('p', { class: 'muted' }, search ? 'No line has this in it.' : 'Nobody has said anything yet.'));
    el.scrollTop = atEnd ? el.scrollHeight : el.scrollHeight - fromEnd;
    this.olderEl.replaceChildren(before ? act('Show older lines', () => { this.wanted += 200; return this.refresh(); }) : '');
  },
};

const health = {
  what: ['activity', 'peers'],
  render(root) {
    this.checksEl = h('div');
    this.compareEl = h('div');
    this.feedEl = h('div', { class: 'mono' });
    root.append(h('section', { class: 'panel' }, h('h2', {}, 'Diagnostics'), this.checksEl,
      h('div', { class: 'row' }, act('Compare with the other nodes', () => this.compare()),
        act('Save the report', async () => save(await (await api('GET', '/diagnostics?format=text')).text(), 'rezoagwe-report.txt')))),
    h('section', { class: 'panel', hidden: true }, this.compareEl), h('section', { class: 'panel' }, h('h2', {}, 'Activity'), this.feedEl));
  },
  async refresh() {
    const [d, feed] = await Promise.all([json('GET', '/diagnostics'), json('GET', '/activity')]);
    this.checksEl.replaceChildren(table(['', 'Finding', 'Detail'], d.checks.map((c) => cells(h('strong', { class: `sev-${c.severity}` }, c.severity), c.title, c.detail))));
    this.feedEl.replaceChildren(...(feed || []).slice(-200).reverse().map((l) => h('div', {}, l)));
  },
  async compare() {
    const r = await json('GET', '/consistency');
    this.compareEl.parentElement.hidden = false;
    this.compareEl.replaceChildren(h('h2', {}, r.converged ? 'All nodes that answered hold the same' : 'Not all nodes hold the same'),
      table(['Node', 'Answer', 'Keys that differ'], r.peers.map((p) => cells(p.nick || p.addr,
        !p.reachable ? `no answer: ${p.error || ''}` : !p.comparable ? 'cannot be compared' : p.agrees ? 'the same' : 'differs',
        (p.differences || []).map((x) => x.key).join(', ') + (p.more_differences ? ` and ${p.more_differences} more` : '')))));
  },
};

// ---- frame ----

const sections = { Keys: keys, Peers: peers, Members: members, Chat: chat, Diagnostics: health };
let current = null;

async function go(name) {
  if (current === keys && !await keys.leave()) return;
  keys.dirty = false;
  current = sections[name];
  $('tabs').replaceChildren(...Object.keys(sections).map((n) => h('button', { type: 'button', 'aria-current': n === name ? 'page' : null, onclick: () => go(n) }, n)));
  $('view').replaceChildren();
  current.render($('view'));
  await update();
}

// update runs one refresh at a time, and another one if something changed during it.
let updating = false;
let again = false;
async function update() {
  if (updating) { again = true; return; }
  updating = true;
  do {
    again = false;
    await run(null, () => current.refresh());
  } while (again);
  updating = false;
}

async function status() {
  session = await json('GET', '/session');
  const s = session.status;
  $('who').textContent = s.nick || s.addr;
  $('facts').textContent = `${s.cluster} · ${s.peers} peer(s) · ${s.keys} key(s)${session.read_only ? ' · read only' : ''}`;
  document.title = `${s.nick || s.addr} · Rezoagwe`;
}

let stream = null;
async function follow() {
  stream?.abort();
  const mine = stream = new AbortController();
  let wait = 500;
  while (!mine.signal.aborted) {
    try {
      const reader = (await api('GET', '/events', { signal: mine.signal })).body.pipeThrough(new TextDecoderStream()).getReader();
      $('live').className = 'dot on';
      $('live').title = 'live';
      wait = 500;
      for (let text = ''; ;) {
        const { value, done } = await reader.read();
        if (done) break;
        const events = (text += value).split('\n\n');
        text = events.pop();
        for (const e of events) {
          const data = e.split('\n').find((l) => l.startsWith('data: '));
          if (!data) continue;
          const what = JSON.parse(data.slice(6));
          if (what.includes('kv') || what.includes('peers')) run(null, status);
          if (current?.what.some((w) => what.includes(w))) update();
        }
      }
    } catch (err) {
      if (mine.signal.aborted || err.status === 401) return;
    }
    $('live').className = 'dot off';
    $('live').title = 'the node cannot be reached; trying again';
    await new Promise((r) => setTimeout(r, wait));
    wait = Math.min(wait * 2, 15000);
  }
}

function signOut(why = '') {
  stream?.abort();
  token = '';
  session = null;
  sessionStorage.removeItem('rezoagwe-token');
  keys.open = null;
  keys.dirty = false;
  $('view').replaceChildren();
  $('app').hidden = true;
  $('login').hidden = false;
  $('login-error').textContent = why;
  $('token').value = '';
  $('token').focus();
}

async function signIn() {
  await status();
  sessionStorage.setItem('rezoagwe-token', token);
  $('login').hidden = true;
  $('app').hidden = false;
  await go('Keys');
  follow();
}

$('login').addEventListener('submit', async (e) => {
  e.preventDefault();
  token = $('token').value.trim();
  if (/[^\x20-\x7e]/.test(token)) return signOut('This token is not the right one.'); // no header can carry it
  try {
    await signIn();
  } catch (err) {
    if (err.status !== 401) $('login-error').textContent = err.message;
  }
});
$('sign-out').addEventListener('click', async () => { if (await keys.leave()) signOut(); });
window.addEventListener('beforeunload', (e) => { if (keys.dirty) e.preventDefault(); });

if (token) signIn().catch((err) => { if (err.status !== 401) signOut(err.message); });
else signOut();
