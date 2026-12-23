'use strict';

// Wire protocol v2, field-for-field with the Go structs in pkg/proto/wire.go.
//
// Every packet is kind(1) | nonce(8) | timestamp(8, big endian) | HMAC-SHA256(32) | JSON body.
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
  BOOTSTRAP_REGISTER: 20,
  BOOTSTRAP_DISCOVER: 21,
  BOOTSTRAP_ROSTER: 22,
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

// ---- message bodies ----------------------------------------------------------

function encodeKVUpdate(u) {
  return withOmitEmpty({
    action: u.action,
    key: u.key,
    value: u.value || '',
    version: { counter: u.version.counter, node: u.version.node },
    expires_at: u.expiresAt || 0,
    deleted_at: u.deletedAt || 0,
    ...encodeTyped(u),
  }, ['value', 'expires_at', 'deleted_at']);
}

function decodeKVUpdate(o) {
  if (!o || typeof o !== 'object' || typeof o.key !== 'string') throw new TypeError('bad kv update');
  const action = o.action === KVAction.DELETE ? KVAction.DELETE : KVAction.SET;
  return {
    action,
    key: o.key,
    value: str(o.value),
    version: decodeVersion(o.version),
    expiresAt: num(o.expires_at),
    deletedAt: num(o.deleted_at),
    ...decodeTyped(o),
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
  }, ['action', 'to', 'seq', 'node']);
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
  };
}

/** Asks an author to re-send its own broadcasts by sequence number. */
function encodeChatPull(p) {
  return { from: p.from, seqs: (p.seqs || []).map((s) => Number(s)) };
}

function decodeChatPull(o) {
  if (!o || typeof o !== 'object') throw new TypeError('bad chat pull');
  return { from: str(o.from), seqs: (Array.isArray(o.seqs) ? o.seqs : []).map(num) };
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
  }, ['messages', 'unavailable']);
}

function decodeChatBacklog(o) {
  if (!o || typeof o !== 'object') throw new TypeError('bad chat backlog');
  return {
    from: str(o.from),
    messages: (Array.isArray(o.messages) ? o.messages : []).map(decodeChatMessage),
    unavailable: (Array.isArray(o.unavailable) ? o.unavailable : []).map(num),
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
  }, ['sender', 'nick', 'kind', 'to', 'seq', 'node']);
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
  return { from: r.from };
}

function decodeStateRequest(o) {
  return { from: str(o && o.from) };
}

function encodeStateResponse(r) {
  return withOmitEmpty({
    kv: r.kv.map(encodeKVUpdate),
    chat: (r.chat || []).length ? r.chat.map(encodeChatEntry) : null,
    typed: (r.typed || []).length ? r.typed.map(encodeKVUpdate) : null,
  }, ['chat', 'typed']);
}

function decodeStateResponse(o) {
  return {
    kv: list(o && o.kv).map(decodeKVUpdate),
    chat: list(o && o.chat).map(decodeChatEntry),
    typed: list(o && o.typed).map(decodeKVUpdate),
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

function encodeHello(h) {
  return withOmitEmpty({ from: h.from, nick: h.nick || '', id: h.id || '', chat_seq: h.chatSeq || 0, ...(h.limits ? {limits:h.limits} : {}), caps: (h.caps || []).length ? h.caps : null },
    ['nick', 'id', 'chat_seq', 'caps']);
}

// A port that omits zero-valued fields (the Kotlin encoder does) sends
// `"limits":{}` for "no limits"; both fields are read with their zero default so
// that compares equal to a node that spelled the zeros out.
function decodeStoreLimits(l) {
  return { max_value_bytes: num(l.max_value_bytes), max_keys: num(l.max_keys) };
}

function decodeHello(o) {
  return { from: str(o && o.from), nick: str(o && o.nick), id: str(o && o.id), chatSeq: num(o && o.chat_seq), caps: list(o && o.caps).filter((c) => typeof c === 'string'), ...(o && o.limits && typeof o.limits === 'object' ? { limits: decodeStoreLimits(o.limits) } : {}) };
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
  return withOmitEmpty({ from: r.from, nick: r.nick || '' }, ['nick']);
}

function decodeBootstrapRegister(o) {
  return { from: str(o && o.from), nick: str(o && o.nick) };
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
  return withOmitEmpty({ peers: r.peers.map(encodeBootstrapPeer), seen_at: r.seenAt || '' }, ['seen_at']);
}

function decodeBootstrapRoster(o) {
  return { peers: list(o && o.peers).map(decodeBootstrapPeer), seenAt: str(o && o.seen_at) };
}

module.exports = {
  CAP_TREE,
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
