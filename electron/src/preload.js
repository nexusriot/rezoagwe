'use strict';

const { contextBridge, ipcRenderer } = require('electron');

// A thin, explicit bridge. The renderer only ever sees these methods; it never
// gets ipcRenderer or any node API directly (contextIsolation is on and the
// renderer is sandboxed).

const invoke = (channel, ...args) => ipcRenderer.invoke(channel, ...args);

/** Subscribes to a main-process event, returning the unsubscribe function. */
const on = (channel, fn) => {
  const listener = (_event, payload) => fn(payload);
  ipcRenderer.on(channel, listener);
  return () => ipcRenderer.removeListener(channel, listener);
};

contextBridge.exposeInMainWorld('rezoagwe', {
  app: {
    snapshot: () => invoke('app:snapshot'),
    settings: () => invoke('app:settings'),
    previewCluster: (cluster) => invoke('app:previewCluster', cluster),
    previewLimits: (partial) => invoke('app:previewLimits', partial),
    applySettings: (partial) => invoke('app:applySettings', partial),
  },
  node: {
    start: () => invoke('node:start'),
    stop: () => invoke('node:stop'),
    submit: (text) => invoke('node:submit', text),
    history: (key) => invoke('node:history', key),
    chatPage: (req) => invoke('node:chatPage', req),
  },
  kv: {
    list: (req) => invoke('kv:list', req),
    get: (key) => invoke('kv:get', key),
    signature: (key) => invoke('kv:signature', key),
    set: (req) => invoke('kv:set', req),
    remove: (req) => invoke('kv:delete', req),
    operate: (req) => invoke('kv:operate', req),
    confirm: (req) => invoke('kv:confirm', req),
    pickFile: () => invoke('kv:pickFile'),
    setFile: (req) => invoke('kv:setFile', req),
    saveFile: (key) => invoke('kv:saveFile', key),
  },
  peer: {
    sync: (addr) => invoke('peer:sync', addr),
    add: (addr) => invoke('peer:add', addr),
    forget: (addr) => invoke('peer:forget', addr),
    gossip: (addr) => invoke('peer:gossip', addr),
  },
  member: {
    set: (member, role) => invoke('member:set', member, role),
    remove: (member, changeKey) => invoke('member:remove', member, changeKey),
    invite: (req) => invoke('member:invite', req),
    uninvite: (id) => invoke('member:uninvite', id),
    changeKey: () => invoke('member:changeKey'),
    previewJoin: (code) => invoke('member:previewJoin', code),
    join: (code) => invoke('member:join', code),
    copyId: () => invoke('member:copyId'),
    vouch: () => invoke('member:vouch'),
    rule: (prefix, writers, off) => invoke('member:rule', prefix, writers, off),
    readers: (prefix, readers, off) => invoke('member:readers', prefix, readers, off),
  },
  bootstrap: {
    start: () => invoke('bootstrap:start'),
    stop: () => invoke('bootstrap:stop'),
  },
  diag: {
    snapshot: () => invoke('diag:snapshot'),
    consistency: () => invoke('diag:consistency'),
    copyReport: () => invoke('diag:copyReport'),
  },
  restore: {open:(options,password)=>invoke('restore:open',options,password),page:(id,offset)=>invoke('restore:page',id,offset),detail:(id,key)=>invoke('restore:detail',id,key),
    start: (id, keys) => invoke('restore:start', id, keys),
    latest: () => invoke('restore:latest'),
    job: (id, page) => invoke('restore:job', id, page),
    cancel: (id) => invoke('restore:cancel', id),
    save: (id) => invoke('restore:save', id),
  },
  store: {
    export: (password) => invoke('store:export', password),
    import: (asLocalWrites, password) => invoke('store:import', asLocalWrites, password),
  },
  storage: {
    status: () => invoke('storage:status'),
    unlock: (key) => invoke('storage:unlock', key),
    setAside: () => invoke('storage:setAside'),
    copyKey: () => invoke('storage:copyKey'),
  },
  events: {
    onEntries: (fn) => on('node:entries', fn),
    onPeers: (fn) => on('node:peers', fn),
    onChat: (fn) => on('node:chat', fn),
    onActivity: (fn) => on('node:activity', fn),
    onStatus: (fn) => on('node:status', fn),
    onMetrics: (fn) => on('node:metrics', fn),
    onMembers: (fn) => on('node:members', fn),
    onSettings: (fn) => on('app:settings', fn),
    onTopology: (fn) => on('node:topology', fn),
    onBootstrapRoster: (fn) => on('bootstrap:roster', fn),
    onBootstrapStatus: (fn) => on('bootstrap:status', fn),
    onToast: (fn) => on('toast', fn),
    onAsk: (fn) => on('store:ask', fn),
    onShow: (fn) => on('app:show', fn),
  },
});
