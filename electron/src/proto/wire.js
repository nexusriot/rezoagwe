'use strict';

// Message bodies, field-for-field with the Go structs in pkg/proto/wire.go. How
// one becomes a packet is in codec.js.
//
// The property names below are the Go struct tags: they are the contract, and
// renaming one here silently stops this app from talking to a cluster.
//
// Two asymmetries of Go's encoding/json matter here and are handled in one
// place each:
//   * fields tagged `omitempty` are not written when empty, so the encoders
//     below drop them rather than sending "" / 0 / false;
//   * a nil slice is marshalled as `null` for any field *without* omitempty, so
//     an empty Go node's digest arrives as {"from":"…","entries":null}. The
//     decoders coerce those to [] instead of throwing on a frame that already
//     authenticated.

const { encodeValue, decodeValue } = require('./value');

const Kind = Object.freeze({
  KV: 0,
  CHAT: 1,
  STATE_REQUEST: 2,
  STATE_RESPONSE: 3,
  PEER_GOSSIP: 4,
  HELLO: 5,
  GOODBYE: 6,
  DIGEST: 7,
  PULL_REQUEST: 8,
  KV_BATCH: 9,
  DIRECT_MESSAGE: 10,
  FINGERPRINT: 11,
  FINGERPRINT_REPLY: 12,
  CHAT_PULL: 13,
  CHAT_BACKLOG: 14,
  // A KVBatch of typed values. A kind of its own, so that a peer too old to
  // merge them drops the packet instead of storing states as ordinary values.
  TYPED: 15,
  TREE: 16,
  /** What administrators decided about members. */
  MEMBERS: 17,
  /** Asks a peer to save something and say so, and the answer. Only ever over a stream. */
  CONFIRM: 18,
  CONFIRMED: 19,
  BOOTSTRAP_REGISTER: 20,
  BOOTSTRAP_DISCOVER: 21,
  BOOTSTRAP_ROSTER: 22,
  /** Hands a member the pre-shared keys it does not have yet. */
  KEYS: 23,
  /** Redeems an invitation, over a stream, and the answer. */
  JOIN: 24,
  JOINED: 25,
  /** What a rendezvous that checks members says about itself. */
  RENDEZVOUS: 26,
});

const KIND_NAMES = {
  0: 'kv',
  1: 'chat',
  2: 'state_request',
  3: 'state_response',
  4: 'peer_gossip',
  5: 'hello',
  6: 'goodbye',
  7: 'digest',
  8: 'pull_request',
  9: 'kv_batch',
  10: 'direct_message',
  11: 'fingerprint',
  12: 'fingerprint_reply',
  13: 'chat_pull',
  14: 'chat_backlog',
  15: 'typed',
  16: 'tree',
  17: 'members',
  18: 'confirm',
  19: 'confirmed',
  20: 'bootstrap_register',
  21: 'bootstrap_discover',
  22: 'bootstrap_roster',
};

function kindName(kind) {
  return KIND_NAMES[kind] || 'unknown';
}

const KVAction = Object.freeze({ SET: 'set', DELETE: 'delete' });

const ChatKind = Object.freeze({
  MESSAGE: '',
  SYSTEM: 'system',
  ACTION: 'action',
  DIRECT: 'dm',
});

// ---- versions ---------------------------------------------------------------

/** A per-key logical clock: Lamport counter + the writer's node id as tiebreak. */
function version(counter, node) {
  return { counter: Number(counter) || 0, node: node || '' };
}

/** True when a should win over b. Equal is *not* newer, so re-delivery is idempotent. */
function versionNewer(a, b) {
  if (a.counter !== b.counter) return a.counter > b.counter;
  return compareWireStrings(a.node, b.node) > 0;
}

function compareWireStrings(a, b) { return Buffer.compare(Buffer.from(a, 'utf8'), Buffer.from(b, 'utf8')); }

function versionEqual(a, b) {
  return a.counter === b.counter && a.node === b.node;
}

/** The unset version, which compare-and-swap reads as "this key must not exist". */
function versionZero(v) {
  return !v || (v.counter === 0 && (v.node === '' || v.node === undefined));
}

// ---- helpers -----------------------------------------------------------------

const str = (v) => (typeof v === 'string' ? v : v == null ? '' : String(v));
const num = (v) => (typeof v === 'number' && Number.isFinite(v) ? v : Number(v) || 0);
const list = (v) => (Array.isArray(v) ? v : []);

function decodeVersion(v) {
  if (!v || typeof v !== 'object') return version(0, '');
  return version(v.counter, v.node);
}

/** Writes a Go struct with omitempty on the named fields: those are dropped when empty. */
function withOmitEmpty(obj, omitEmptyFields) {
  const out = {};
  for (const [k, v] of Object.entries(obj)) {
    if (omitEmptyFields.includes(k) && (v === '' || v === 0 || v === false || v == null)) continue;
    out[k] = v;
  }
  return out;
}

/** Advertised in hello by a node that understands Kind.TREE. */
const CAP_TREE = 'tree';
/** Opens sealed frames, which every version that has them says. */
const CAP_SEALED = 'sealed';
/** Opens frames that say which member sent them. */
const CAP_SIGNED = 'signed';
/** Passes on chat lines of others, with their signatures. */
const CAP_HISTORY = 'history';
/** Answers Kind.CONFIRM. */
const CAP_CONFIRM = 'confirm';
/** Has values of type map. */
const CAP_MAPS = 'maps';
/** Knows write rules and enforces them. */
const CAP_RULES = 'rules';
/** Encrypts the values that a rule makes private. */
const CAP_PRIVATE = 'private';
/** Takes a new pre-shared key from the others. */
const CAP_KEYS = 'keys';

/** How many hex digits of a key's hash the comparison tree distinguishes. */
const TREE_DEPTH = 3;

/** How many keys two replicas may hold between them under a node before it is cheaper to descend than to list them. */
const TREE_LEAF_KEYS = 64;

/**
 * The type and base of a typed value (see typed.js), present only when there is
 * one: an ordinary entry must encode exactly as it always has.
 */
function encodeTyped(e) {
  if (!e.type) return {};
  return {
    type: e.type,
    ...(e.baseCounter ? { base_counter: e.baseCounter } : {}),
    ...(e.baseNode ? { base_node: e.baseNode } : {}),
  };
}

function decodeTyped(o) {
  return o.type ? { type: str(o.type), baseCounter: num(o.base_counter), baseNode: str(o.base_node) } : {};
}

/** What proves who an entry is from (see identity.js), present only when there is something. */
function proofOf(e) {
  return { ...(e.by ? { by: e.by } : {}), ...(e.sig ? { sig: e.sig } : {}), ...(e.was ? { was: e.was } : {}) };
}

const decodeProof = (o) => proofOf({ by: str(o.by), sig: str(o.sig), was: str(o.was) });

// ---- message bodies ----------------------------------------------------------

function encodeKVUpdate(u) {
  return withOmitEmpty({
    action: u.action,
    key: u.key,
    ...encodeValue(u.value || ''),
    version: { counter: u.version.counter, node: u.version.node },
    expires_at: u.expiresAt || 0,
    deleted_at: u.deletedAt || 0,
    ...encodeTyped(u),
    ...proofOf(u),
  }, ['value', 'expires_at', 'deleted_at']);
}

function decodeKVUpdate(o) {
  if (!o || typeof o !== 'object' || typeof o.key !== 'string') throw new TypeError('bad kv update');
  const action = o.action === KVAction.DELETE ? KVAction.DELETE : KVAction.SET;
  return {
    action,
    key: o.key,
    value: decodeValue(str(o.value), o.enc),
    version: decodeVersion(o.version),
    expiresAt: num(o.expires_at),
    deletedAt: num(o.deleted_at),
    ...decodeTyped(o),
    ...decodeProof(o),
  };
}

const kvDeleted = (u) => u.action === KVAction.DELETE;

function encodeKVBatch(b) {
  return { updates: b.updates.map(encodeKVUpdate) };
}

function decodeKVBatch(o) {
  return { updates: list(o && o.updates).map(decodeKVUpdate) };
}

function encodeChatMessage(m) {
  return withOmitEmpty({
    sender: m.sender,
    nick: m.nick || '',
    text: m.text,
    ts: m.ts,
    action: !!m.action,
    to: m.to || '',
    seq: m.seq || 0,
    node: m.node || '',
    key: m.key || '',
    sig: m.sig || '',
  }, ['action', 'to', 'seq', 'node', 'key', 'sig']);
}

function decodeChatMessage(o) {
  if (!o || typeof o !== 'object') throw new TypeError('bad chat message');
  return {
    sender: str(o.sender),
    nick: str(o.nick),
    text: str(o.text),
    ts: num(o.ts),
    action: o.action === true,
    to: str(o.to),
    seq: num(o.seq),
    node: str(o.node),
    key: str(o.key),
    sig: str(o.sig),
  };
}

/** Asks an author to re-send its broadcasts by sequence number, or, naming the author, somebody else with CAP_HISTORY. */
function encodeChatPull(p) {
  return withOmitEmpty({ from: p.from, seqs: (p.seqs || []).map((s) => Number(s)), author: p.author || '' }, ['author']);
}

function decodeChatPull(o) {
  if (!o || typeof o !== 'object') throw new TypeError('bad chat pull');
  return { from: str(o.from), seqs: (Array.isArray(o.seqs) ? o.seqs : []).map(num), author: str(o.author) };
}

/** Answers a chat pull. */
function encodeChatBacklog(b) {
  // Empty collections become null so withOmitEmpty drops them, which is what
  // Go's omitempty does. An answer of "nothing to send" has to be the same
  // bytes from every port, or a byte-for-byte comparison of two encoders
  // reports a difference that is not one.
  return withOmitEmpty({
    from: b.from,
    messages: (b.messages || []).length ? b.messages.map(encodeChatMessage) : null,
    unavailable: (b.unavailable || []).length ? b.unavailable.map((x) => Number(x)) : null,
    author: b.author || '',
  }, ['messages', 'unavailable', 'author']);
}

function decodeChatBacklog(o) {
  if (!o || typeof o !== 'object') throw new TypeError('bad chat backlog');
  return {
    from: str(o.from),
    messages: (Array.isArray(o.messages) ? o.messages : []).map(decodeChatMessage),
    unavailable: (Array.isArray(o.unavailable) ? o.unavailable : []).map(num),
    author: str(o.author),
  };
}

function encodeChatEntry(e) {
  return withOmitEmpty({
    ts: e.ts || 0,
    sender: e.sender || '',
    nick: e.nick || '',
    text: e.text || '',
    kind: e.kind || '',
    to: e.to || '',
    seq: e.seq || 0,
    node: e.node || '',
    key: e.key || '',
    sig: e.sig || '',
  }, ['sender', 'nick', 'kind', 'to', 'seq', 'node', 'key', 'sig']);
}

function decodeChatEntry(o) {
  // Wire v1 stored chat as pre-rendered strings; read those as system lines
  // rather than failing to parse the whole state file.
  if (typeof o === 'string') return { ts: 0, sender: '', nick: '', text: stripMarkup(o), kind: ChatKind.SYSTEM, to: '', seq: 0, node: '' };
  if (!o || typeof o !== 'object') throw new TypeError('bad chat entry');
  return {
    ts: num(o.ts),
    sender: str(o.sender),
    nick: str(o.nick),
    text: str(o.text),
    kind: str(o.kind),
    to: str(o.to),
    seq: num(o.seq),
    node: str(o.node),
    ...(o.sig ? { key: str(o.key), sig: str(o.sig) } : {}),
  };
}

/** Removes tview colour tags from a legacy pre-rendered chat line. */
function stripMarkup(s) {
  let out = '';
  let depth = 0;
  for (const ch of s) {
    if (ch === '[') depth++;
    else if (ch === ']' && depth > 0) depth--;
    else if (depth === 0) out += ch;
  }
  return out;
}

function encodeStateRequest(r) {
  return withOmitEmpty({
    from: r.from, have: r.have || '', chunks: r.chunks || false, chat_lines: r.chatLines || 0, chat_since: r.chatSince || 0,
    session: r.session || '',
  }, ['have', 'chunks', 'chat_lines', 'chat_since', 'session']);
}

/**
 * have summarises what the joiner already holds; see KeyTree.summary. chunks says
 * that it reads an answer in several frames, all but the last with more; chatLines
 * and chatSince, how much chat it keeps and from when on it wants it; session is the
 * temporary key to seal the answer with, as the two may never have met.
 */
function decodeStateRequest(o) {
  return {
    from: str(o && o.from), have: str(o && o.have), chunks: !!o && o.chunks === true,
    chatLines: num(o && o.chat_lines), chatSince: num(o && o.chat_since),
    session: str(o && o.session),
  };
}

function encodeStateResponse(r) {
  return withOmitEmpty({
    kv: r.kv.map(encodeKVUpdate),
    chat: (r.chat || []).length ? r.chat.map(encodeChatEntry) : null,
    typed: (r.typed || []).length ? r.typed.map(encodeKVUpdate) : null,
    more: r.more || false,
  }, ['chat', 'typed', 'more']);
}

/** What a peer did with a Confirm. */
const Confirm = Object.freeze({
  SAVED: 'saved', SYNCED: 'synced', MEMORY: 'memory', SUPERSEDED: 'superseded', REFUSED: 'refused',
});

function encodeConfirm(c) {
  return { from: c.from, update: encodeKVUpdate(c.update) };
}

function decodeConfirm(o) {
  return { from: str(o && o.from), update: decodeKVUpdate(o && o.update) };
}

function encodeConfirmed(c) {
  return withOmitEmpty({ from: c.from, id: c.id, state: c.state, reason: c.reason || '' }, ['reason']);
}

function decodeConfirmed(o) {
  return { from: str(o && o.from), id: str(o && o.id), state: str(o && o.state), reason: str(o && o.reason) };
}

function decodeStateResponse(o) {
  return {
    kv: list(o && o.kv).map(decodeKVUpdate),
    chat: list(o && o.chat).map(decodeChatEntry),
    typed: list(o && o.typed).map(decodeKVUpdate),
    more: !!o && o.more === true,
  };
}

function encodePeerGossip(g) {
  return withOmitEmpty({
    from: g.from,
    nick: g.nick || '',
    id: g.id || '',
    peers: g.peers,
  }, ['nick', 'id']);
}

function decodePeerGossip(o) {
  return {
    from: str(o && o.from),
    nick: str(o && o.nick),
    id: str(o && o.id),
    peers: list(o && o.peers).filter((p) => typeof p === 'string'),
  };
}

/** A pre-shared key's number and fingerprint, or null: { seq, id }. */
const decodeKeyState = (o) => (o && typeof o === 'object' ? { seq: num(o.seq), id: str(o.id) } : null);

const decodeKeyRecord = (r) => ({ seq: num(r && r.seq), key: str(r && r.key), at: num(r && r.at), by: str(r && r.by), sig: str(r && r.sig) });

const encodeKeys = (k) => ({ from: k.from, records: k.records });
const decodeKeys = (o) => ({ from: str(o && o.from), records: list(o && o.records).map(decodeKeyRecord) });

const encodeJoin = (j) => withOmitEmpty({ nick: j.nick || '', node: j.node || '', rendezvous: !!j.rendezvous, session: j.session }, ['nick', 'node', 'rendezvous']);
const decodeJoin = (o) => ({ nick: str(o && o.nick), node: str(o && o.node), rendezvous: !!(o && o.rendezvous), session: str(o && o.session) });

function encodeJoined(j) {
  if (j.refused) return { refused: j.refused };
  const { records, rules, private: secret } = encodeMembers({ from: '', records: j.records, rules: j.rules, private: j.private });
  return { role: j.role, first: j.first, bare: !!j.bare, keys: j.keys, admins: j.admins, seeds: j.seeds, peers: j.peers, records, rules: rules || [], ...(secret ? { private: secret } : {}) };
}

function decodeJoined(o) {
  const strings = (l) => list(l).filter((s) => typeof s === 'string');
  const { records, rules, private: secret } = decodeMembers(o);
  return {
    refused: str(o && o.refused), role: str(o && o.role), first: str(o && o.first), bare: !!(o && o.bare),
    keys: list(o && o.keys).map(decodeKeyRecord), admins: strings(o && o.admins), seeds: strings(o && o.seeds), peers: strings(o && o.peers), records, rules, private: secret,
  };
}

const encodeRendezvous = (r) => withOmitEmpty({ seed: r.seed || '', members: r.members || '', key: r.key || null, session: r.session }, ['seed', 'members', 'key']);
const decodeRendezvous = (o) => ({ seed: str(o && o.seed), members: str(o && o.members), key: decodeKeyState(o && o.key), session: str(o && o.session) });

function encodeHello(h) {
  return withOmitEmpty({ from: h.from, nick: h.nick || '', id: h.id || '', chat_seq: h.chatSeq || 0, ...(h.limits ? {limits:h.limits} : {}), caps: (h.caps || []).length ? h.caps : null, members: h.members || '', rules: h.rules || '', private: h.private || '', session: h.session || '', key: h.key || null },
    ['key', 'nick', 'id', 'chat_seq', 'caps', 'members', 'rules', 'private', 'session']);
}

// A port that omits zero-valued fields (the Kotlin encoder does) sends
// `"limits":{}` for "no limits"; both fields are read with their zero default so
// that compares equal to a node that spelled the zeros out.
function decodeStoreLimits(l) {
  return { max_value_bytes: num(l.max_value_bytes), max_keys: num(l.max_keys) };
}

function decodeHello(o) {
  return { from: str(o && o.from), nick: str(o && o.nick), id: str(o && o.id), chatSeq: num(o && o.chat_seq), caps: list(o && o.caps).filter((c) => typeof c === 'string'), members: str(o && o.members), rules: str(o && o.rules), private: str(o && o.private), session: str(o && o.session), key: decodeKeyState(o && o.key), ...(o && o.limits && typeof o.limits === 'object' ? { limits: decodeStoreLimits(o.limits) } : {}) };
}

/** A write rule as it is sent and stored. */
function encodeRule(r) {
  return withOmitEmpty({
    prefix: r.prefix, writers: r.writers, off: r.off || false, seq: r.seq, at: r.at, by: r.by, sig: r.sig,
  }, ['off']);
}

function decodeRule(r) {
  return {
    prefix: str(r && r.prefix), writers: list(r && r.writers).map(str), off: !!r && r.off === true,
    seq: num(r && r.seq), at: num(r && r.at), by: str(r && r.by), sig: str(r && r.sig),
  };
}

/** Who can read the values under a prefix (private.js), as it is sent and stored. */
function encodePrivate(r) {
  return withOmitEmpty({
    prefix: r.prefix, readers: r.readers, off: r.off || false, public: r.public, boxes: r.boxes, older: r.older || '',
    seq: r.seq, at: r.at, by: r.by, sig: r.sig,
  }, ['off', 'older']);
}

function decodePrivate(r) {
  return {
    prefix: str(r && r.prefix), readers: list(r && r.readers).map(str), off: !!r && r.off === true, public: str(r && r.public),
    boxes: list(r && r.boxes).map((b) => ({ member: str(b && b.member), box: str(b && b.box) })), older: str(r && r.older),
    seq: num(r && r.seq), at: num(r && r.at), by: str(r && r.by), sig: str(r && r.sig),
  };
}

function encodeMembers(m) {
  return {
    from: m.from,
    records: m.records.map((r) => withOmitEmpty({
      member: r.member, role: r.role, nick: r.nick || '', node: r.node || '', seq: r.seq, at: r.at, by: r.by, sig: r.sig,
    }, ['nick', 'node'])),
    ...((m.rules || []).length ? { rules: m.rules.map(encodeRule) } : {}),
    ...((m.private || []).length ? { private: m.private.map(encodePrivate) } : {}),
  };
}

function decodeMembers(o) {
  return {
    from: str(o && o.from),
    records: list(o && o.records).map((r) => ({
      member: str(r && r.member), role: str(r && r.role), nick: str(r && r.nick), node: str(r && r.node),
      seq: num(r && r.seq), at: num(r && r.at), by: str(r && r.by), sig: str(r && r.sig),
    })),
    rules: list(o && o.rules).map(decodeRule),
    private: list(o && o.private).map(decodePrivate),
  };
}

function encodeGoodbye(g) {
  return withOmitEmpty({ from: g.from, nick: g.nick || '' }, ['nick']);
}

function decodeGoodbye(o) {
  return { from: str(o && o.from), nick: str(o && o.nick) };
}

function encodeKeyVersion(kv) {
  // vhash is omitted when empty, which keeps it off the anti-entropy digests
  // that share this shape: they compare versions and never set one, so adding
  // 64 characters per entry there would shrink what fits in a datagram for no
  // gain. The consistency check sets it, and needs it: without it two replicas
  // holding different values at one version read as agreement.
  return withOmitEmpty({
    key: kv.key,
    version: { counter: kv.version.counter, node: kv.version.node },
    deleted: !!kv.deleted,
    vhash: kv.vhash || '',
    expires_at: kv.expiresAt || 0,
    ...encodeTyped(kv),
  }, ['deleted', 'vhash', 'expires_at']);
}

function decodeKeyVersion(o) {
  if (!o || typeof o.key !== 'string') throw new TypeError('bad key version');
  return {
    key: o.key,
    version: decodeVersion(o.version),
    deleted: o.deleted === true,
    vhash: typeof o.vhash === 'string' ? o.vhash : '',
    ...(o.expires_at ? { expiresAt: num(o.expires_at) } : {}),
    ...decodeTyped(o),
  };
}

/**
 * One step of comparing two stores: nodes of the sender's key tree, and
 * complete listings ("leaves") of what it holds under some of them.
 */
function encodeTreeDigest(d) {
  const nodes = (d.nodes || []).map((n) => withOmitEmpty(
    { prefix: n.prefix, hash: n.hash, keys: n.keys }, ['prefix', 'keys'],
  ));
  const leaves = (d.leaves || []).map((l) => withOmitEmpty(
    { prefix: l.prefix, entries: l.entries.length ? l.entries.map(encodeKeyVersion) : null }, ['prefix', 'entries'],
  ));
  return withOmitEmpty({
    from: d.from, nodes: nodes.length ? nodes : null, leaves: leaves.length ? leaves : null,
  }, ['nodes', 'leaves']);
}

function decodeTreeDigest(o) {
  return {
    from: str(o && o.from),
    nodes: list(o && o.nodes).map((n) => ({ prefix: str(n.prefix), hash: str(n.hash), keys: num(n.keys) })),
    leaves: list(o && o.leaves).map((l) => ({ prefix: str(l.prefix), entries: list(l.entries).map(decodeKeyVersion) })),
  };
}

function encodeDigest(d) {
  return withOmitEmpty({
    from: d.from,
    lo: d.lo || '',
    hi: d.hi || '',
    entries: d.entries.map(encodeKeyVersion),
  }, ['lo', 'hi']);
}

function decodeDigest(o) {
  return {
    from: str(o && o.from),
    lo: str(o && o.lo),
    hi: str(o && o.hi),
    entries: list(o && o.entries).map(decodeKeyVersion),
  };
}

function encodePullRequest(p) {
  return { from: p.from, keys: p.keys };
}

function decodePullRequest(o) {
  return { from: str(o && o.from), keys: list(o && o.keys).filter((k) => typeof k === 'string') };
}

/**
 * The largest frame a stream will carry, and so the hard ceiling on anything
 * that has to replicate. The same number as transport.MaxFrameSize in Go and
 * MAX_FRAME_SIZE in framing.js; a test pins them together.
 */
const MAX_FRAME_BYTES = 64 << 20;

/** Room for the key, the version, the expiry, and the envelope around them. */
const FRAME_RESERVE = 64 << 10;

/**
 * The largest a value may be, measured as it will be written on the wire
 * rather than as it sits in memory, and still fit in a frame. Plain text costs
 * its own length, so this is also the plain answer to "how big can a value
 * be"; anything the encoder has to escape costs more.
 *
 * A value past this is not merely large, it is unreplicable: the datagram path
 * refuses it on size, the stream path refuses the frame, and a state sync
 * builds that same frame — so it would be accepted locally, reported as
 * written, and then sit on one replica forever with nothing able to repair it.
 * Refusing the write is the only honest answer, and it is a property of the
 * protocol rather than a tuning knob.
 */
const MAX_REPLICABLE_VALUE_BYTES = MAX_FRAME_BYTES - FRAME_RESERVE;

/** Bounds how many sequence numbers one chat pull may name. */
const MAX_CHAT_PULL = 64;

/** The most lines of chat a node can keep. */
const MAX_CHAT_HISTORY = 100_000;

/** A state answer in chunks has at most this much in each frame. */
const STATE_CHUNK_ENTRIES = 1000;
const STATE_CHUNK_BYTES = 1 << 20;

/** The size from which a file is only stored as a value when somebody confirms it: every node keeps a copy. */
const LARGE_FILE_BYTES = 8 << 20;

/**
 * What each code unit below 0x80 costs inside a JSON string, derived from the
 * encoder rather than from memory. A test re-derives the whole table and fails
 * if a runtime ever disagrees.
 *
 * Note this is JSON.stringify, not Go's encoder: JavaScript does not escape
 * `<`, `>` or `&`. Each implementation measures its own encoder, because the
 * ceiling they share is a number of bytes on the wire, not a rule about
 * characters.
 */
const ASCII_ESCAPE_LEN = (() => {
  const t = new Uint8Array(0x80);
  for (let c = 0; c < 0x80; c++) {
    if (c === 0x08 || c === 0x09 || c === 0x0a || c === 0x0c || c === 0x0d || c === 0x22 || c === 0x5c) {
      t[c] = 2;
    } else if (c < 0x20) {
      t[c] = 6; // \u00xx
    } else {
      t[c] = 1;
    }
  }
  return t;
})();

/**
 * How many bytes s occupies once encoded as a JSON string, counted without
 * building it — the point is to measure values far too big to want a second
 * copy of.
 *
 * Counted in UTF-8 bytes, since that is what goes on the wire. An unpaired
 * surrogate is escaped as \udXXX, six characters, which is the case a naive
 * length check misses.
 */
function escapedLen(s) {
  let n = 2; // the surrounding quotes
  for (let i = 0; i < s.length; i++) {
    const c = s.charCodeAt(i);
    if (c < 0x80) {
      n += ASCII_ESCAPE_LEN[c];
    } else if (c < 0x800) {
      n += 2;
    } else if (c >= 0xd800 && c <= 0xdbff && i + 1 < s.length
      && s.charCodeAt(i + 1) >= 0xdc00 && s.charCodeAt(i + 1) <= 0xdfff) {
      n += 4; // a well-formed pair is one four-byte code point
      i++;
    } else if (c >= 0xd800 && c <= 0xdfff) {
      n += 6; // a lone surrogate is written \udXXX
    } else {
      n += 3;
    }
  }
  return n;
}

/** How finely a store is summarised for a consistency check. Must match Go. */
const FINGERPRINT_BUCKETS = 16;

function encodeFingerprint(f) {
  // buckets, when set, also asks for the (key, version) pairs held in those
  // buckets. A checker fills it on a second request, once the digests have
  // said which buckets disagree — which turns "you differ somewhere in this
  // sixteenth of the keyspace" into the names of the keys. Omitted when empty,
  // so this is byte for byte the old request.
  return withOmitEmpty({ from: f.from, buckets: f.buckets || [], digest_version: f.digestVersion || 0 }, ['buckets', 'digest_version']);
}

function decodeFingerprint(o) {
  return {
    from: str(o && o.from),
    ...(o && o.digest_version ? { digestVersion: num(o.digest_version) } : {}),
    buckets: list(o && o.buckets).filter((b) => Number.isInteger(b)),
  };
}

function encodeFingerprintReply(r) {
  return withOmitEmpty({
    from: r.from,
    nick: r.nick || '',
    keys: r.keys || 0,
    tombstones: r.tombstones || 0,
    clock: r.clock || 0,
    buckets: r.buckets || [],
    entries: (r.entries || []).map(encodeKeyVersion),
    digest_version: r.digestVersion || 0,
    capabilities: r.capabilities || null,
  }, ['nick', 'entries', 'digest_version', 'capabilities']);
}

function decodeFingerprintReply(o) {
  return {
    from: str(o && o.from),
    nick: str(o && o.nick),
    keys: num(o && o.keys),
    tombstones: num(o && o.tombstones),
    clock: num(o && o.clock),
    // Go marshals a nil slice as null, which has already dropped one packet
    // in this project's history.
    buckets: list(o && o.buckets).filter((b) => typeof b === 'string'),
    entries: list(o && o.entries).map(decodeKeyVersion),
    ...(o && o.digest_version ? { digestVersion: num(o.digest_version) } : {}),
    ...(o && o.capabilities ? { capabilities: list(o.capabilities) } : {}),
  };
}

function encodeBootstrapRegister(r) {
  return withOmitEmpty({ from: r.from, nick: r.nick || '', members: r.members || '', key: r.key || null, seed: r.seed || '' }, ['nick', 'members', 'key', 'seed']);
}

function decodeBootstrapRegister(o) {
  return { from: str(o && o.from), nick: str(o && o.nick), members: str(o && o.members), key: decodeKeyState(o && o.key), seed: str(o && o.seed) };
}

function encodeBootstrapDiscover(r) {
  return { from: r.from };
}

function decodeBootstrapDiscover(o) {
  return { from: str(o && o.from) };
}

function encodeBootstrapPeer(p) {
  return withOmitEmpty({ addr: p.addr, nick: p.nick || '', last_seen: p.lastSeen || 0 }, ['nick', 'last_seen']);
}

function decodeBootstrapPeer(o) {
  return { addr: str(o && o.addr), nick: str(o && o.nick), lastSeen: num(o && o.last_seen) };
}

// seen_at is the source address the rendezvous service observed the request
// arriving from — the asker's own address as the network sees it rather than as
// the asker believes it. It is the one thing a node cannot work out for itself:
// bound to a wildcard it knows every address its machine has and not which one
// its packets leave by. Only the host is dependable, because a stream is
// dialled from an ephemeral source port.
function encodeBootstrapRoster(r) {
  return withOmitEmpty({ peers: r.peers.map(encodeBootstrapPeer), seen_at: r.seenAt || '', refused: r.refused || '' }, ['seen_at', 'refused']);
}

function decodeBootstrapRoster(o) {
  return { peers: list(o && o.peers).map(decodeBootstrapPeer), seenAt: str(o && o.seen_at), refused: str(o && o.refused) };
}

module.exports = {
  CAP_TREE,
  CAP_SEALED,
  CAP_SIGNED,
  CAP_HISTORY,
  CAP_CONFIRM,
  CAP_MAPS,
  CAP_RULES,
  CAP_PRIVATE,
  CAP_KEYS,
  Confirm,
  encodeConfirm,
  decodeConfirm,
  encodeConfirmed,
  decodeConfirmed,
  MAX_CHAT_HISTORY,
  STATE_CHUNK_ENTRIES,
  STATE_CHUNK_BYTES,
  LARGE_FILE_BYTES,
  encodeRule,
  encodePrivate,
  decodePrivate,
  decodeRule,
  encodeMembers,
  decodeMembers,
  TREE_DEPTH,
  TREE_LEAF_KEYS,
  encodeTreeDigest,
  decodeTreeDigest,
  compareWireStrings,
  Kind,
  kindName,
  FINGERPRINT_BUCKETS,
  MAX_FRAME_BYTES,
  MAX_REPLICABLE_VALUE_BYTES,
  escapedLen,
  encodeFingerprint,
  decodeFingerprint,
  encodeFingerprintReply,
  decodeFingerprintReply,
  KVAction,
  ChatKind,
  version,
  versionNewer,
  versionEqual,
  versionZero,
  kvDeleted,
  withOmitEmpty,
  stripMarkup,
  encodeKVUpdate,
  decodeKVUpdate,
  encodeKVBatch,
  decodeKVBatch,
  encodeKeyVersion,
  decodeKeyVersion,
  encodeChatMessage,
  decodeChatMessage,
  encodeChatPull,
  decodeChatPull,
  encodeChatBacklog,
  decodeChatBacklog,
  MAX_CHAT_PULL,
  encodeChatEntry,
  decodeChatEntry,
  encodeStateRequest,
  decodeStateRequest,
  encodeStateResponse,
  decodeStateResponse,
  encodePeerGossip,
  decodePeerGossip,
  encodeKeys,
  decodeKeys,
  encodeJoin,
  decodeJoin,
  encodeJoined,
  decodeJoined,
  encodeRendezvous,
  decodeRendezvous,
  decodeKeyRecord,
  encodeHello,
  decodeHello,
  encodeGoodbye,
  decodeGoodbye,
  encodeKeyVersion,
  decodeKeyVersion,
  encodeDigest,
  decodeDigest,
  encodePullRequest,
  decodePullRequest,
  encodeBootstrapRegister,
  decodeBootstrapRegister,
  encodeBootstrapDiscover,
  decodeBootstrapDiscover,
  encodeBootstrapPeer,
  decodeBootstrapPeer,
  encodeBootstrapRoster,
  decodeBootstrapRoster,
};
