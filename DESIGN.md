# Rezoagwe — Design & Architecture

This document describes how `rezoagwe` is put together: what each package
does, how the binaries cooperate at runtime, and the rationale behind
the main design choices. It is aimed at contributors and at users who
want to understand the tool deeply enough to extend it.

For end-user documentation see [README.md](README.md).

---

## 1. High-level overview

`rezoagwe` is a **distributed key-value store with an embedded chat**. It
consists of three binaries plus two applications:

* **bootstrap** — a rendezvous service that helps new nodes find the
  existing cluster. It only knows about the *set of node addresses*; it
  never sees the KV data or the chat.
* **discovery** — a full peer node. It owns a local copy of the KV store,
  participates in chat, gossips peer membership, reconciles divergence
  with anti-entropy, and replicates writes to every peer it knows about.
* **ctl** (`rezoagwectl`) — a client, not a peer. It drives a running node
  through that node's HTTP gateway (§8); it holds no replica, joins no
  cluster and appears in nobody's peer list. Looking at a cluster should
  not mean becoming a member of it.
* **android/** — a Kotlin port of both roles with a Compose UI (§9).
* **electron/** — a JavaScript port of both roles with a desktop UI (§10).

```
        ┌───────────┐   node.Events    ┌──────────────┐
        │ Controller│ ◄─────────────── │  node.Node   │ ── transport ─► peers
        │   (TUI)   │ ───────────────► │   (engine)   │                 bootstrap
        └───────────┘   Set/Delete/…   └──────┬───────┘
        ┌───────────┐                         │
        │  httpapi  │ ────────────────────────┘
        └───────────┘
```

The engine (`pkg/discovery/node`) owns the protocol: membership,
replication, chat, anti-entropy and state sync. It knows nothing about
tview. The TUI, the HTTP gateway and the multi-node tests are three front
ends onto the same engine — which is what makes convergence testable
without driving a terminal.

Inside the engine, the **model** owns the KV store, the peer set, the chat
ring and the node's identity; the **view** owns the tview widgets and knows
nothing about the network; the **controller** wires keyboard events to
engine calls and repaints on engine events.

---

## 2. Repository layout

```
rezoagwe/
├── cmd/
│   ├── bootstrap/bootstrap.go       -port/-psk/-cluster/-headless → Controller
│   ├── discovery/discovery.go       -bootstrap/-node/-advertise/-http/-doctor → Controller
│   └── ctl/ctl.go                   rezoagwectl: a client, not a peer
│
├── pkg/
│   ├── proto/
│   │   ├── wire.go                  message kinds and bodies (all JSON)
│   │   ├── typed.go                 counters, sets and maps: parse, merge, render
│   │   ├── value.go                 values that are not text, as base64
│   │   ├── seal.go                  keys, and XAES-256-GCM
│   │   ├── identity.go              member keys and signatures (§3.3)
│   │   ├── signed.go                what the signature of a value covers (§3.4)
│   │   ├── session.go               temporary keys between two nodes (§3.1)
│   │   ├── rule.go                  what the signature of a write rule covers (§3.5)
│   │   ├── keys.go                  a changed pre-shared key, signed (§3.7)
│   │   ├── invite.go                invitation codes (§3.6)
│   │   ├── private.go               private values and the rules about them (§3.9)
│   │   └── codec.go                 framing, encryption, key change and upgrade, replay guard
│   │
│   ├── transport/
│   │   ├── transport.go             Transport interface + stream framing
│   │   ├── udp.go                   one shared socket for datagrams + TCP streams
│   │   └── mem.go                   in-process network with loss/dup/delay/partitions
│   │
│   ├── metrics/
│   │   ├── metrics.go               counters, per-peer traffic, gauges, Prometheus
│   │   └── histogram.go             timings: gossip rounds, lateness, stream exchanges
│   │
│   ├── client/client.go             Go client for the gateway, incl. the watch stream
│   ├── members/members.go           this node's key, and who belongs (§3.3)
│   ├── members/rules.go             who may change which keys (§3.5)
│   ├── members/private.go           who can read which values (§3.9)
│   ├── members/invites.go, join.go  invitations, made and used (§3.6)
│   ├── members/keyring.go           the pre-shared keys since the first one (§3.7)
│   ├── hooks/hooks.go               commands and web addresses run when keys change (§16.2)
│   ├── qr/qr.go                     a text as a QR code
│   ├── vault/vault.go               what is stored, encrypted: files, records, exports (§4.5)
│   ├── secret/secret.go             keys and tokens from files and the environment
│   │
│   ├── bootstrap/
│   │   ├── model/model.go           roster + persistence + stale eviction
│   │   ├── server/server.go         REGISTER/DISCOVER over datagrams and streams
│   │   ├── view/view.go             nodes list + status bar
│   │   └── controller/controller.go TUI over the server
│   │
│   └── discovery/
│       ├── model/kvstore.go         versioned store: LWW, typed merge, CAS, TTL, digest, GC
│       ├── model/barred.go          values a write rule no longer covers (§3.5)
│       ├── model/private.go         where values are encrypted and decrypted (§3.9)
│       ├── model/tree.go            the comparison tree over hashed key names
│       ├── model/keyindex.go        the keys in order: pages, and the parts of a sync
│       ├── model/chathistory.go     chat beyond the recent lines: file, pages, search
│       ├── model/model.go           peers, nicks, ids, chat ring, identity
│       ├── model/persist.go         atomic, generation-guarded state file
│       ├── model/journal.go         journal / journal-sync delta records + checkpoints
│       ├── model/disklog.go         disk / disk-sync: values in an append-only log
│       ├── model/inspect.go         reading and recovering a stopped node's state
│       ├── model/writer.go          noticing lost state: the writer id and the version skip
│       ├── model/profiles.go        per-cluster state/identity profile paths
│       ├── node/node.go             engine lifecycle and loops
│       ├── node/handlers.go         packet dispatch
│       ├── node/antientropy.go      digest exchange and repair
│       ├── node/members.go          what a sender may do, joining and the member list
│       ├── node/proof.go            who a value is from, and vouching (§3.4)
│       ├── node/rules.go            setting a rule, and signing what it covers (§3.5)
│       ├── node/private.go          choosing readers, and encrypting what is there (§3.9)
│       ├── node/joining.go          invitations and changing the key (§3.6, §3.7)
│       ├── node/statesync.go        stream state sync + bootstrap handshake
│       ├── node/chat.go             chat, direct messages, slash commands
│       ├── node/chatseq.go          per-author sequencing and gap repair
│       ├── node/confirm.go          having peers save a value, and hearing who did (§5.15)
│       ├── node/fields.go           fields of a map (§5.10)
│       ├── node/changes.go          what changed, for a web page that shows it
│       ├── node/chatrelay.go        forwarding to peers the author could not reach
│       ├── node/watch.go            live subscriptions to store mutations
│       ├── node/watchfile.go        what watchers and hooks go on from after a restart (§16.1)
│       ├── node/snapshot.go         periodic exports with rotation
│       ├── node/mdnsjoin.go         LAN discovery wired into the peer table
│       ├── node/consistency.go      fingerprint exchange: are the replicas equal?
│       ├── node/repairqueue.go      per-peer repair queues and the rate they share
│       ├── node/repair.go           guarded repair: re-stamp and replicate named keys
│       ├── node/restore.go          restore preview + apply from a backup
│       ├── node/restorejob.go       restores of any size, in the background
│       ├── node/reflexive.go        the address the rendezvous saw us arrive from
│       ├── node/diagnose.go         assembles the diagnostics snapshot
│       ├── node/api.go              public operations (Set/CAS/Import/…)
│       ├── mdns/                    minimal multicast DNS / DNS-SD
│       ├── topology/topology.go     the cluster graph, from gossiped peer lists
│       ├── diagnostics/diagnostics.go  counters → causes, as pure rules
│       ├── httpapi/httpapi.go       REST gateway (token, TLS, read-only)
│       ├── httpapi/selfcert.go      a certificate of the gateway's own (§8.3)
│       ├── httpapi/web.go, ui/      the web page and what it may do (§8.2)
│       ├── view/view.go             keys / details / nodes / feed / input
│       └── controller/controller.go TUI glue implementing node.Events
│
├── android/                         Kotlin port: node + bootstrap + Compose UI
├── electron/                        JS port: node + bootstrap + desktop UI
├── e2e/                             containerised cluster + the suite that drives it
├── scripts/                         e2e.sh, render-chart.sh, shell helpers
├── testdata/                        cross-port fixtures: vectors, wire, members, joining, private values, values, vault, boundaries, journal
├── packaging/                       systemd units, /etc/default files, layout.sh
├── DEBIAN/                          Debian packaging metadata + maintainer scripts
├── .github/workflows/ci.yml         Go, cross-build, desktop, Android, e2e
├── Makefile                         cross-build + deb + android + electron targets
├── rezo_agwe.drawio                 the README's picture; `make chart` exports it
├── README.md
├── ROADMAP.md                       the prioritized backlog
└── DESIGN.md                        this document
```

---

## 3. Wire protocol (v3)

One protocol, one framing, for every packet — node-to-node *and*
node-to-bootstrap. Wire v1 had bootstrap speaking raw protobuf on its own
unauthenticated path, which meant two codecs, two framings, and no way to
authenticate a REGISTER. Wire v2 made every body JSON and authenticated every
packet, and left the body readable to anyone on the network. v3 encrypts it.

### 3.1 Frame

```
byte[0]      0xE3
byte[1..4]   key id: the fingerprint of the key it is sealed with
byte[5..28]  nonce, random
byte[29..]   XAES-256-GCM(key, nonce, kind || unix seconds, 8 bytes big endian || body)
             authenticating byte[0..4]; the last 16 bytes are the tag

salt = "rezoagwe/wire/v3" || 0x00 || cluster
key  = PBKDF2-HMAC-SHA256(hex(sha256(psk)), salt, 600000 rounds, 32 bytes)
key  = HMAC-SHA256("", salt)                    with no -psk
```

An encrypted packet shows its length, its key id and its addresses, and nothing
else: the kind and the time are sealed with the body. It costs 54 bytes.

* **XAES-256-GCM** derives a key per packet from the first half of a 24-byte
  nonce. Plain AES-GCM allows a 12-byte one, and random nonces that short are
  only safe for so many packets under a key that every node shares and nobody
  counts. It is built from AES and GCM alone, which every platform here has.
* **PBKDF2** is what a passphrase needs: one packet is enough to try guesses
  against, so each guess has to be expensive. A node pays for it once, at start.
  A long random `-psk` is still worth more than any number of rounds.
* With no `-psk` the key comes from the cluster name alone, which keeps two
  clusters on one LAN apart but — the name being public — hides nothing. The
  diagnostics say so (*No pre-shared key*).
* The key of the cluster alone would let whoever records packets and learns it later read
  them. Between two nodes that have met, temporary keys prevent that (below).

A frame is rejected, and counted, when it does not open, when the timestamp sits
outside ±30 s, or when the nonce has been seen before. The replay cache is pruned
past twice the skew, since such a nonce can never be accepted again on timestamp
grounds anyway.

**Temporary keys.** Each node keeps a second P-256 key pair in memory only, makes a new one
every hour and forgets the old one two minutes later. The public half travels in `Hello` and
`StateRequest` as `session`. Whoever has the key of the other side sends it this frame:

```
0xE5 || start of sha256(receiver's public key), 4 bytes || nonce(24) || sender's public key(64) ||
  XAES-256-GCM(form || kind || time || [member key(64) || signature(64)] || body)

key = HMAC-SHA256(cluster key, "rezoagwe/session/v1" || 0x00 || ECDH x(32) || sender's || receiver's)
```

authenticating the first five bytes. `form` is 1 for a frame signed by a member (§3.3) and
0 otherwise. Reading it later takes the cluster's key *and* a private half that nobody has
any more, about an hour after it was sent. Frames to an address use its key for 90 seconds after
that address last named it. A new key is answered with a `Hello` at once, and a `Goodbye` makes
the others forget it, so a node that restarts is not sent what it cannot open; the
few packets that still are get counted (`old_session_drops_total`) and come again with the
next repair.

These stay under the cluster's key alone: `Hello`, `Goodbye`, `Members`, `StateRequest`, all
to and from the rendezvous, and whatever goes to a node that has named no key, as before its
first `Hello` or in an older version. Without administrators, somebody who has the
cluster's key *and* can change traffic on its way can put in a key of their own. With them
`Hello` is signed, and they cannot. `testdata/session.json` pins the frames.

**Changing the key.** `-psk-accept` names a further key whose packets are opened
too; what a node sends is sealed with `-psk` alone. So a key changes one node at
a time, in three passes: everyone accepts the new key, everyone sends with it
while accepting the old, everyone drops the old
([manual](MANUAL.md#15-encryption-and-changing-the-key)). An answer on a stream
is sealed with the node's own key, which the asker accepts for the same reason.
The key id says which key a packet needs, so a wrong one costs no decryption, and
the diagnostics can say how many nodes still use the other key, and when none does.

**Nodes from before encryption.** They speak v2, whose frame is

```
kind(1) || nonce(8) || unix seconds(8) || HMAC-SHA256 tag(32) || body
key = HMAC-SHA256(psk, "rezoagwe/wire/v2" || 0x00 || cluster)
```

and drop anything else. By default the two do not mix: a v2 packet is refused,
counted (`unencrypted_drops_total`) and its sender named, whatever it says.
`-allow-unencrypted` is the exception for the length of an upgrade. With it a node

* opens v2 packets, and answers each request in the form it was asked in;
* sends a peer the form it was heard in during the last 30 s; `Hello` lists
  `sealed` among its `caps`, so two upgraded nodes stop writing readable packets
  as soon as they have met;
* sends **both** forms to an address it has not heard from. They share the first
  8 bytes of the nonce, so a node that reads both takes the message once.

While it is set anyone recording the network can read what goes to an old node or
to an address not heard from yet, so it is a setting to take out again, and the
diagnostics say when nothing needs it any more.

`testdata/wire.json` holds keys, frames and values that all three implementations
have to produce byte for byte.

Streams (TCP) carry exactly the same frames with a 4-byte length prefix,
so a payload larger than a datagram needs no separate chunking protocol.

Any frame may travel either way. A transport refuses a payload over
65507 bytes itself rather than letting the kernel reject it — the errno
differs per platform, and the caller has to recognise the case — and the
sender then puts the same frame on a stream, which the receiver
dispatches exactly as it would a datagram. Without that fallback a value
too big for a packet was accepted locally and never replicated: every
gossip tick retried a send that could not succeed, so anti-entropy, whose
whole job is to repair divergence, was the thing generating it, and the
cluster stayed split for as long as the key lived with nothing but a
send-error counter to say so.

**The key fingerprint** — what every front end prints so two machines that
cannot talk can tell "the key differs" from "the network drops packets" — is

```
fingerprint = hex(sha256(key)[0..4])
```

a hash *of* the sealing key, never a prefix of it. Both matter, and they are
the same requirement seen twice. A prefix would be four bytes of live key
material on screen and on the clipboard, which is the opposite of what the
fingerprint is for; and the value has to be identical in all three ports, or
the one check whose entire job is to be believed tells two correctly
configured nodes that they disagree. The Android and desktop ports printed
`key[0..4]` while Go printed the digest, so a phone and a Go node sharing a
key reported a mismatch — found on hardware, and now pinned to the same fixed
vectors in all three suites. Wire v3 derives a different key, so every cluster's
fingerprint changed with it: a node from before encryption shows another one
although its settings are the same.

### 3.2 Message kinds

| Kind | Name                 | Purpose                                          |
|------|----------------------|--------------------------------------------------|
| 0    | `KV`                 | versioned set / delete (LWW)                     |
| 1    | `Chat`               | chat broadcast                                   |
| 2    | `StateRequest`       | "send me your store", and optionally a summary of what I have, that I read parts, and how much chat I keep (§4.1) |
| 3    | `StateResponse`      | versioned entries + recent chat; typed values in a field of their own; `more` when another part follows |
| 4    | `PeerGossip`         | "here are the peers I know"                      |
| 5    | `Hello`              | "hi, I am `addr`, id `uuid`" + chat position + store limits + `caps`, and the temporary key (§3.1) |
| 6    | `Goodbye`            | "I am shutting down" (clean leave)               |
| 7    | `Digest`             | anti-entropy: what I hold for a key range        |
| 8    | `PullRequest`        | anti-entropy: "(re)send me these keys"           |
| 9    | `KVBatch`            | several updates in one packet (repair traffic)   |
| 10   | `DirectMessage`      | chat to one peer only                            |
| 11   | `Fingerprint`        | "summarise your whole store" (optionally `digest_version: 2`) |
| 12   | `FingerprintReply`   | bucket digests, and the keys in the buckets asked for |
| 13   | `ChatPull`           | "re-send these of your own chat lines", or with `author` those of somebody else (§5.7) |
| 14   | `ChatBacklog`        | the lines asked for, and the ones gone for good  |
| 15   | `Typed`              | counters, sets and maps, in the body of a `KVBatch` (§5.10) |
| 16   | `Tree`               | anti-entropy: nodes and leaves of the comparison tree (§5.11) |
| 17   | `Members`            | the administrators' decisions about who belongs (§3.3), who may change what (§3.5) and who can read what (§3.9) |
| 18   | `Confirm`            | "save this update, and tell me when you have" (§5.15); streams only |
| 19   | `Confirmed`          | the answer: `saved`, `synced`, `memory`, `superseded` or `refused` |
| 20   | `BootstrapRegister`  | "I exist at `addr`"                              |
| 21   | `BootstrapDiscover`  | "who is in the cluster?"                         |
| 22   | `BootstrapRoster`    | the roster, with nicknames, and where the asker was seen from; `refused` when the rendezvous only serves members (§3.8) |
| 23   | `Keys`               | the changes of the pre-shared key, for a member that lacks them (§3.7) |
| 24   | `Join`               | "I have an invitation" (§3.6); streams only      |
| 25   | `Joined`             | the answer: the keys, administrators, seeds and member list, or why not |
| 26   | `Rendezvous`         | which member a rendezvous is, and which list and key it goes by (§3.8) |

### 3.3 Members

The pre-shared key says that a packet comes from the cluster, and cannot say from
whom: everybody has it. So each node also has a key pair of its own.

**Keys.** ECDSA over P-256 with SHA-256, which Go, Node and Android all have. A
public key is its two coordinates, a signature is `r` and `s`: 64 bytes each. The
**member id**, what a person compares, is the first 32 hex digits of the SHA-256 of
the public key. A signature covers

```
sha256(domain || 0x00 || for each part: length, 4 bytes big endian || part)
```

with a domain per use (`rezoagwe/frame/v1`, `rezoagwe/chat/v1`,
`rezoagwe/member/v1`, `rezoagwe/value/v1`, `rezoagwe/rule/v1`, `rezoagwe/key/v1`), so none can pass for another.
`testdata/members.json` and `testdata/values.json` hold keys, signatures, records and
values, good and bad, that all three implementations have to agree on.

**A signed frame** differs from a sealed one (§3.1) in its first byte and in what is
sealed:

```
0xE4 || key id || nonce || XAES-256-GCM(kind || time || public key(64) || signature(64) || body)
```

It is 128 bytes longer. The signature covers the cluster name, nonce, kind, time and
body. The key travels inside, so somebody without the pre-shared key does not learn who
is talking. A node offers `signed` among its `caps` and, without administrators, sends
signed frames only to peers that did, so nodes from before this keep working. What goes
to a rendezvous is signed only where administrators are set, since it may be older.

**Who decides.** `-admin` names one or more member ids, or `self`, and it is
configuration on every node: nothing received can make an administrator. Without it
nobody is checked and the cluster is as open as before. With it a node signs
everything, and a **member record** says what an administrator decided:

```
{ member, role: writer | reader | rendezvous | removed, nick, node, seq, at, by, sig }
```

Higher `seq` wins. The records replicate as `Members`; `Hello` carries a hash of the
list, and two nodes whose hashes differ exchange the lists, which each checks record by
record. So a decision reaches a node that was away as soon as it meets anybody.

| | Talked to | Its writes | Its chat |
|---|---|---|---|
| administrator, `writer` | yes | taken | taken |
| `reader` | yes | refused, on every node | taken |
| `rendezvous` (§3.8) | gets the member list and the key | refused | refused |
| not decided | gets the member list and a greeting | refused | refused |
| `removed` | gets the record that says so | refused | refused |

A node applies the same rules to itself: local writes, imports and restores are refused
at once (`403` over HTTP) rather than kept where nobody else would take them.

**What a member says about itself has to be its own**: the address and the node id it
names, the node id in the version of a write, and the author of a chat line, which is
signed by itself since lines travel through others (§3.4). A node id belongs to the member it
was approved with, or else to the first heard using it. An address belongs to the member
last heard there, for 30 seconds. Violations are counted (`member_impostors_total`),
and what goes out follows the same rule: data only leaves for an address at which a
member was heard.

**The key and the list** are kept in `<state file>.members`, encrypted with the storage
key if there is one, readable by the owner only and synced. If it cannot be read it is set
aside as `.corrupt-…` and the node gets a new key, so it has to be approved again; a
missing storage key stops the start instead (§4.5). A save that fails is tried again on
every heartbeat; a *decision* that cannot be saved is not made.

**What it does not do:**

* **A writer can write anything, in its own name**, unless a rule says otherwise (§3.5).
  What it cannot do is write in another's (§3.4).
* A **removed device keeps the pre-shared key**. It gets nothing any more, but can read
  packets somebody captures. Changing the key with it (§3.7) ends that.
* A node **without `-admin` checks nobody** and may pass data on in both directions.
  The diagnostics on the others name it.
* A **rendezvous** lists the address of whoever has the pre-shared key, unless it is told
  to serve only members (§3.8).
* A new node believes the first list it gets, which may be an older one, until it meets
  somebody with a newer one.
* What a node wrote just before it became read-only and had not sent stays with it.

### 3.4 Signed values

Most of what a node holds reached it through others: repairs, state sync, imports. A
signed frame says who passed an entry on, not who wrote it. So every entry is signed by
itself, with these optional fields of an update, a stored entry and an export:

| Field | |
|---|---|
| `by`  | the signer's public key, base64 |
| `sig` | the signature, base64 |
| `was` | on a tombstone that an expiry left: the SHA-256 of the value, in hex |

It covers, in domain `rezoagwe/value/v1`: cluster, key, action, SHA-256 of the value in
hex (empty for an empty value), version counter, version node, `expires_at`,
`deleted_at`, type, base counter, base node. Numbers are signed as decimal text. Peers from before this ignore the
fields, and pass entries on without them.

**Every node signs, and only one with administrators checks.** So a cluster that names
an administrator later finds most of its values signed already. An entry is taken if the
signature is good, the signer is a member or was one before being removed, and, for an
ordinary value or a delete, the signer owns the node id in the version (§3.3). The check
comes before anything else changes, the Lamport clock included: a forged counter would
otherwise use up the versions. An entry that would change nothing is not checked. What
is refused is counted in `kv_unproven_total`, apart from `kv_refused_total`.

**Expiry** turns a value into a tombstone on every node by itself, so there is nobody to
sign it. Such a tombstone (a delete with `expires_at`) keeps the signature of the value it
was, whose hash is in `was`. It is refused if the time has not come, give or take a minute
of clock difference: saying it early would be a way to delete.

**Counters and sets** are merged from what many nodes wrote (§5.10). The whole state is
signed by the author of the last operation, or by a node whose merge gave a state that
nobody had before, and that only if both parts were signed. The signer therefore vouches
for all of it, and need not own the version's node id. It has to be in the canonical form,
since that is what is stored.

**Chat history** in a state response carries the author's `key` and `sig` of the original
line. With administrators, lines that are not by their author are left out, and so are
notices such as *joined*.

**What no member signed** stays readable where it is and is not passed on: entries from
before this version, of a member who was never approved, or of a lone administrator that
was replaced. The diagnostics count them. *Vouching* (`POST /vouch`, `rezoagwectl vouch`,
`/vouch`, *Sign them* in the apps) signs them as this node's, each under a new version,
which any writer may do. A counter keeps its base, so what others add meanwhile still
counts. As with a repair (§14.2), the new version can outrank a write this node had not
seen yet. A merging import refuses such entries as well; `-seed` and restores write
everything anew.

**What it costs**: about 190 bytes per entry in memory, on disk and on the wire, and for each
entry that is new to a node one verification, 0.07 ms in Go and 0.1 ms in the
desktop app on a current PC. A first sync of 100,000 keys takes some 7 seconds more in
Go. The digests and the comparison tree leave signatures out, so two nodes that hold the
same entry with different signatures agree.

**What it does not show**: who made each addition to a counter or a set, only who signed
the state; that a value is *right*; and that nothing is held back. A node id that no record names
belongs to whoever is first heard using it.

### 3.5 Write rules

With administrators, a **rule** says who may change the keys that start with a prefix:

```
{ prefix, writers: [member id, …] | ["*"], off, seq, at, by, sig }
```

Of all rules that fit a key only the one with the **longest prefix** holds; the empty prefix
fits every key. `writers` is sorted, `*` is every writer and an empty list means
administrators only. Administrators may always write, and a rule never lets a read-only
member write. Changing or ending (`off`) a rule is a new record for the same prefix; the
higher `seq` wins, then the greater signature. The signature is an administrator's, in domain
`rezoagwe/rule/v1`, over cluster, prefix, `off`, writers joined by commas, `seq` and `at`.
There can be 1024 rules with 256 writers each, and a prefix has at most 512 bytes.
`testdata/rules.json` pins all of it.

Rules are kept and travel with the member list. `Hello` has a hash of them of its own,
`rules`, from nodes with the cap `rules`, so a difference is noticed at the next heartbeat.

**Every node applies them** to its own writes (`403` over HTTP), and to each entry it
receives, by who *signed* it and not by who passed it on. So a refused write gets nowhere by
a detour through a repair, a state sync or an import.

**What was there before a rule.** Setting one, the administrator's node signs the values it
holds under the prefix that would no longer count, as if it had vouched for them (§3.4),
and says how many. A value some node has under a rule that its signer does not satisfy is
*barred*: it can still be read there, but counts as absent between nodes, so it is not
passed on, and what a permitted member signed replaces it whatever the versions are. It is
judged again when the rules change. `kv_barred_total` counts refused updates, and the
diagnostics name nodes from before rules and keys that are barred.

**What rules do not do:** they hide nothing, as every node holds every key; §3.9 does that for values. A node from before
them neither obeys nor passes them on. It cannot make the others take a forbidden
write, but shows it itself, and so do other old nodes. A node that was away may accept a
write until it hears of the rule, and then bars it. A counter or a set is judged by who
signed its whole state (§3.4), so one forbidden addition is refused with the state it is in.

### 3.6 Invitations

An administrator's node makes a code that lets one device in, once:

```
"rezoagwe:" || base64url(1 || expires(4) || secret(16) || administrator(16)
                         || len cluster || count || (len address)... || sha256(all before)[:4])
```

As a link it opens the phone app, which is what a camera does with the QR code of it. The
code holds a secret **and not the pre-shared key**, so one that was used or has expired is
worth nothing.

The new device opens a stream to the administrator's address and sends `Join`, sealed with
`HMAC-SHA256(secret, "rezoagwe/invite/v1" || 0x00 || cluster)` in place of the cluster's key
and signed with its own. The node knows the invitation by the key id of the frame, makes
the member record, and answers `Joined`: keys, administrators, seeds, a few addresses, the
member list and the rules. That goes to the temporary key in the request, so somebody who
finds the code later cannot read a recorded answer, and is signed by the administrator the
code names, so nobody else who has the code can answer.

* The node that made it keeps it, and no other. That node has to run when the code is
  used, and is what makes *once* true. The same device asking again gets the same answer.
* It is good for a day unless told otherwise, 30 at most, for a `writer`, a `reader` or a
  `rendezvous`. Someone removed after it was made cannot come back with it.
* What was learned is kept in `<state file>.members`, so later starts need no key,
  administrator or seed, only the name of the cluster; the Go node refuses to start under
  another. The addresses of up to eight nodes that were there last stand in
  for a rendezvous.
* The code is shown once and is never put into the chat, which other nodes are given.

### 3.7 Changing the pre-shared key

With administrators the key changes in one step. An administrator's node makes 32 random
bytes and signs `{ seq, key, at }`; the highest `seq` holds.

* **Who gets it.** Greetings say which key a node goes by, as `{ seq, id }`, `id` being its
  fingerprint. A node that has a newer one sends `Keys`, only to a member or an approved
  rendezvous, and only under the temporary key that came with that very greeting. So
  neither a removed device nor somebody who has the old key can read it on its way.
* **Meanwhile** a node uses, for each peer, the newest key that both have, and accepts
  the four before it. Nothing is interrupted, and a peer that is too old to take a new key
  goes on with the old one, which the diagnostics report.
* **Who was away** still has the old key. A greeting to somebody not heard for 30 seconds
  goes out under each key, so the two meet, and the member proves itself with its own key.
  After more than four changes while it was away it needs a new invitation.
* **An old key is no introduction**: whoever is no member and only has a replaced one is
  not put on the waiting list.

The changes are kept beside the state file, with the key the node was started with then.
Started with the same or none, the stored ones hold; started with one that is not among
them, that one does.

Without administrators there is nobody to believe, and the key is changed by hand (§3.1).

### 3.8 A rendezvous that knows the members

With `-admin`, or `-join` and an invitation for one, a rendezvous has a member key too. It
asks to be approved through the nodes that register, and gets the role `rendezvous`: the
member list and the changed keys, and no data. It then answers only members. Others get an
empty roster with `refused`:

| `refused` | Who | Gets |
|---|---|---|
| `unsigned` | a node without administrators, or from before this | nothing |
| `waiting` | one that nobody approved | the administrators' addresses, to ask there; nothing if it used a replaced key |
| `removed` | one that was removed | nothing |

One without `-admin` works as before and does not learn a changed key. Until it is
restarted with the new one it is talked to with the old.

### 3.9 Private values

With administrators, a **private rule** says who can *read* the values of the keys that start
with a prefix. Every node still stores them and passes them on, encrypted. Unlike a write
rule it needs no honesty: a node that is no reader does not have the key.

```
{ prefix, readers: [member id, …], off, public, boxes: [{member, box}, …], older, seq, at, by, sig }
```

* The prefix has a P-256 key pair of its own. Whoever writes encrypts for `public`, and so needs
  not be able to read. The private half is in `boxes`, encrypted for each reader **and every
  administrator**. `older` has the private halves this one replaced, up to 8, for whoever has the newest.
* The longest prefix that fits holds, alone. The higher `seq` wins, then the greater signature,
  which is an administrator's, in domain `rezoagwe/private/v1`. There can be 256 rules with
  128 readers each, administrators included.
* Rules travel with the member list and write rules; `Hello` has a hash of them in `private`, from
  nodes with the cap `private`.

**Encryption.** A box is made with a temporary key pair, used for an hour at most:

```
box = sender public(64) nonce(24) XAES-256-GCM(key, nonce, plaintext)
key = HMAC-SHA256(ECDH(sender, receiver), "rezoagwe/box/v1" 0x00 sender public, receiver public)
```

It authenticates the cluster and the key of the value, or the prefix and the member, so neither passes for
another. A value is stored as `rezoagwe:private:<key id>:<box in base64>`, where the id is the
first 8 hex digits of the SHA-256 of `public`. `testdata/private.json` pins all of it.

**Where it happens.** A value is encrypted where a local write enters the store and decrypted where
somebody is shown it. Signatures, digests, journals, repairs, exports and snapshots see only
the stored form and need to know nothing. A node that cannot read a value shows none, and says why.

**Changing the readers.** The administrator's node sends the rule, then encrypts the values it holds
that are not yet stored as it says, or decrypts them (`off`). A new reader gets the key there
is, and so can read what is there already. When somebody is no longer to read, there is a new key,
and the values are encrypted again. Removing a member does that for each prefix they could read. **It protects
what is written from then on**: nobody can take back what a device has read or kept, and it still has the old key.

If two administrators change one prefix at once, one rule wins. The node whose rule lost then
puts its key into the one that won, so that no value is lost with it.

**What it does not hide:** names of keys, sizes, times, expiry, who wrote a value and who can read it.
Counters, sets and maps cannot be private, since nodes that cannot read them could not merge them: a new one is
refused (`409`), and one that was there stays readable. A member's own key opens every value it can read, those recorded
earlier too; temporary keys (§3.1) do not help there. A reader has to have been heard by the administrator's
node once, as it takes their public key. A node from before private values stores
its own writes readable for all; the diagnostics name such nodes and such values, and choosing the readers again encrypts them.
If every administrator and reader loses their key, the values are gone.

---

## 4. Cluster lifecycle

### 4.1 Discovery node startup

`./rezoagwe-discovery -bootstrap :9999 -node :3137 -nick alice`:

1. **Start serving**: bind the datagram socket and the stream listener,
   start the gossip, heartbeat, eviction and sweep loops.
2. **Join** (on its own goroutine, since it dials hosts that may be down):
   REGISTER with every seed, then DISCOVER the roster — over a stream when
   possible, falling back to datagrams whose reply arrives asynchronously.
3. **Hello-storm**: greet every peer learned, so existing nodes learn the
   new node back without bootstrap having to push anything.
4. **State sync**: ask up to three random peers for their stores and merge
   every answer. One peer's store carries that peer's gaps; what three hold
   between them carries far fewer. A request says what the joiner already holds
   (`have`: one level of its comparison tree, §5.11, as the 16-byte hashes in
   order in base64; the length gives the level, the shallowest with a node per
   key). The answer leaves out every key under a node that matches. So the peers
   are asked in turn: the first sends the store, the others what it lacked, and
   a restarted node gets only what changed meanwhile. A peer that has not
   answered within two seconds no longer holds up the next. One that predates
   `have` ignores it and sends everything. Over a stream the answer is complete;
   the datagram fallback is bounded to what fits.

   A joiner that says `chunks` gets the answer **in parts** on the one stream, each
   of up to 1000 entries or 1 MiB (or one entry, if that is larger), with `more`
   set on all but the last. Each part is merged as it comes, so neither side holds
   the whole answer in one piece, a store may be larger than a frame, and what a
   broken transfer brought is kept: the next request's `have` says so. The two
   seconds count from the last part, not from the start. A part that is empty and
   not the last ends the exchange, or a peer could keep it up for ever. A joiner
   that does not say `chunks` gets one frame, as before. The
   joiner *merges* by version rather than overwriting, so a local edit made
   before the reply arrives is not clobbered. Chat history comes last — up to
   what the joiner keeps (`chat_lines`), and for one that has had it all before only
   from an hour before its newest line (`chat_since`) — minus direct messages and
   notices, which are never handed to a joiner.
5. **Run** until `Ctrl+Q` (or a signal, under `-headless`).

Splitting "start serving" from "join" is deliberate: it is what lets a test
wire a cluster by hand, and it means an unreachable bootstrap can never
stall startup.

### 4.2 Steady state

* **KV writes** stamp a per-key version (Lamport counter + this node's
  persistent id) and broadcast a `KVUpdate`. Peers apply it only if the
  version is newer, so concurrent writes converge everywhere; a delete is a
  versioned tombstone, so a stale set cannot resurrect the key.
* **Anti-entropy** rides the gossip tick: the node compares its store with one
  random peer's. Peers that both understand the comparison tree use it (§5.11).
  With an older peer the node falls back to advertising a `Digest` of
  a contiguous slice of its sorted keyspace to one random peer: versions,
  not values, so a round is cheap. The receiver answers with a `KVBatch`
  of anything it holds newer (or that the sender is missing entirely) and a
  `PullRequest` for anything it lacks. A cursor walks the keyspace so a
  store larger than one digest is still covered completely — **one cursor
  per peer**, since a shared one divided the ranges among whichever peers
  the random target happened to pick, so covering the whole store against
  any single peer took as many wraps as there were peers.

  The digest is never wider than the repair budget (`DigestBatch` is
  clamped to `min(MaxPush, MaxPull)`). It used to be twice it: a 256-key
  digest, a 128-entry repair cap, and a cursor that advanced by the whole
  digest — so the second half of every badly-diverged range was stranded
  until the cursor wrapped the entire keyspace. On a large store that is
  not a delay, it is a divergence that outlives the process.
* **Chat** is a `ChatMessage` broadcast; entries are stored structurally
  (sender, nick, text, kind) rather than pre-rendered, so the TUI, the HTTP
  gateway and the Android app each format them their own way.
* **Peer membership**: PeerGossip every 10 s; Hello on any newly learned
  address; a peer with no traffic for 15 s is evicted locally. `Hello` and
  `PeerGossip` carry the sender's nickname *and* node id, which is what lets
  a version be attributed to a name rather than a UUID.

  **Every way of learning a peer announces it**, the bootstrap roster
  included. Eviction always announces a departure, so a path that adopted a
  peer in silence produced a `left` for a node nobody had seen join — which
  reads, in the one log a user actually watches, as a node leaving twice. It
  shows up when a node drops to zero peers, re-asks its seeds (the only time
  it re-discovers) and adopts an address bootstrap has not yet aged out.

  **Gossip passes on only what the sender has heard first-hand.** A
  `PeerGossip` lists the peers from which a packet carrying their own address
  as sender arrived within the eviction window — not every address the node
  holds. A peer adopted from someone else's gossip is hearsay until it speaks.
  Repeating hearsay is how a dead address outlived its owner: each node evicted
  it after 15 s, but taught it to the others first, so it circulated for as
  long as the cluster ran. It was found when a tablet moved from IPv6 to IPv4:
  its old address stayed on every graph, joined and left the chat every few
  seconds, and every send to it failed, minutes after the move. All three
  implementations apply the rule; each has a test that fails without it.
* **TTL sweep** turns expired entries into tombstones, keeping each entry's
  existing version (§5.2), and — when `-tombstone-ttl` is set — reclaims
  tombstones older than that.

### 4.3 Failure model

* **Bootstrap dies after startup**: the cluster keeps working — bootstrap
  is only used at join. Nodes REGISTER every 5 s so bootstrap forgets dead
  clients, and its roster is persisted, so a restart keeps serving the
  cluster it knew instead of making everyone wait out a re-registration.
* **Bootstrap unreachable at join**: nothing blocks. The datagram reply
  arrives asynchronously or not at all; while a node knows no peers, the
  heartbeat loop keeps re-DISCOVERing, so it joins once bootstrap appears.
* **A node dies**: peers evict it after 15 s of silence.
* **A node exits cleanly**: it broadcasts `Goodbye` first, so peers drop it
  and post the "left" line at once.
* **Packet loss**: a lost write is repaired by the next digest exchange
  with any peer that has it — this is the guarantee anti-entropy adds, and
  it is what the lossy-transport tests assert. Lost gossip is resent next
  tick. A lost state-sync reply leaves the joiner on its persisted store
  until anti-entropy fills it in.
* **A hostile packet**: dropped at the codec and counted as an
  authentication failure, before any handler sees it.

### 4.4 Persistence

Each node persists identity, Lamport clock, every entry (tombstones
included) and the chat ring to a JSON file (`-data`, default
`<config dir>/rezoagwe/profiles/<cluster hash>/<node>.json`). The file is rewritten atomically
(temp file + rename), gated on a monotonically increasing generation so a
slow, out-of-order write can never regress the on-disk copy.

The default `snapshot` mode behaves as described below. Optional `journal` and
`journal-sync` modes append checksummed deltas and periodically checkpoint; the
latter fsyncs records and checkpoint files/directories. The Go node also has
`disk` and `disk-sync`, which keep values out of memory (below). See
[operating manual](MANUAL.md#14-persistence-watches-and-restore) for recovery and acknowledgement semantics.

Writes are **coalesced**: a mutation marks the state dirty and a flush loop
rewrites the file at most once every 250 ms, with a synchronous flush on a
clean shutdown. It used to be synchronous on every mutation, which meant a
single `PUT` serialised the entire store — and a 128-entry anti-entropy
repair serialised it 128 times, once per applied entry. The trade is up to
normally one 250 ms debounce interval of unflushed work in default mode; slow
I/O or save failures can leave more work unsaved. A successful clean-stop
flush saves pending work; disk errors are surfaced in persistence health.
Anti-entropy can recover lost writes only when another peer received them.
The file is compact rather than indented for the same reason: it is read by
the node, not by a person.

**A failed save is retried**, after one second and then at twice the interval
each time up to a minute, until one lands. It used to wait for the next
mutation, so a node whose disk filled up and was then cleared stayed unsaved for
as long as nobody wrote to it. All three implementations retry. Saves blocked to
protect a damaged journal or log are not: writing is what would destroy the
evidence.

**Disk-backed storage** (`-durability disk` or `disk-sync`, Go only) replaces the
state file with an append-only log in `<state file without .json>.db/`:

* Keys, versions and value hashes stay in memory, and so do values up to 64
  bytes. A longer value is read from the log when somebody asks for it, against
  a checksum. Memory follows the number of keys, not the size of the data.
* A flush appends what changed instead of rewriting everything. For one changed
  key in a large store, on one machine: 290 ms in `snapshot`, 28 ms in
  `journal`, 0.03 ms in `disk` (`BenchmarkFlushOneChange`).
* Segments are 64 MB. The oldest is rewritten and removed once most of the log
  is superseded, so the directory may hold more than twice the live data for a
  while.
* An unfinished record at the end of the log, which is what a crash leaves, is
  cut off. If intact records follow it, it was not a crash: the node copies the
  log to `<name>.db.damaged-…`, removes only the damaged part, loads the rest and
  says so in its diagnostics. If it cannot make the copy, it changes nothing and
  saves nothing. Damage of any other kind blocks saving and keeps the files.
* Switching modes migrates in either direction on the next start. What is
  superseded is renamed (`.migrated-…`, `.retired-…`), never deleted.

Export, state sync and the consistency check still visit every entry, and an
export still assembles the whole answer in memory. A state sync sends parts (§4.1).

**Chat history** (`-chat-history`, 5000 lines unless set; 0 keeps the recent 500 only)
is a file of its own, `<state file>.chat`, one JSON line each, appended to as lines
come and rewritten once it holds a good deal more than is kept. It is encrypted under the storage
key like the rest (§4.5). A line that cannot be read is left out, the file as it was is kept as
`.corrupt-…`, and the diagnostics say that some older chat could not be read; the
store and the identity are not affected. Turning the history off removes the file.
The desktop and Android do the same.

The ports coalesce too. Kotlin debounces the same 250 ms on a background
coroutine and flushes synchronously in `stop()` and for a newly minted
identity; it used to rewrite the whole file on every change, on the UDP reader
thread, so a state sync of N entries cost N full rewrites while heartbeats
queued behind them and peers evicted the phone. JavaScript writes
asynchronously and keeps only the newest pending state, so a burst becomes at
most one write in flight and one queued.

Identity is persisted rather than derived from the listen address: a node
that moves to a different port is still the same writer, and its version
tiebreak has to stay stable or its old and new writes sort oddly against
each other.

The file also reads the wire-v1 format, where chat history was a list of
pre-rendered strings — otherwise upgrading a node would fail to parse its
own data file and discard the KV store along with the chat.

### 4.5 Encrypted storage

With a **storage key**, what a node or a rendezvous keeps on disk is encrypted:
the state file, journal, disk log, roster and snapshots. It is a separate key from
the pre-shared one, so that a cluster can change that without rewriting files, and
each node may have its own. Exports use the same format with a password. All three
implementations read and write it (`testdata/vault.json`):

```
sealed = header(32) nonce(24) box
header = "RZGWENC1" salt(16) check(8)
key    = PBKDF2-HMAC-SHA256(hex(sha256(passphrase)), "rezoagwe/file/v1\0" salt, 600000)
check  = the first 8 bytes of sha256(key)
box    = XAES-256-GCM(key, nonce, plaintext; header and kind authenticated)
```

`kind` is `state`, `journal`, `segment`, `roster`, `events` or `export`, so a file of one
kind does not pass for another. A journal has one sealed record per line, in
base64. A disk segment starts with the header, and each of its records has a nonce
and a box of its own, so that a value is still read without its neighbours. A
node's files share one salt, which makes a start cost one key derivation.

**A missing key is not damage.** Damaged state is set aside and the node starts
over (§4.4). Doing that for want of a key would throw away a good state, so the
check tells the two apart, and a node that has the wrong key, or none, **refuses to
start and changes nothing**. The first 32 bytes of a file are the exception: damage
there reads as another key.

**Turning it on, changing the key and turning it off** all happen at the next
start. Whatever was read in another form is written again at once, before the node
serves: a snapshot or journal by a full checkpoint, a disk log by compacting every
segment that is not under the current key.

Files are created readable by their owner only, encrypted or not.

What it does not do:

* Older **readable copies** stay: files set aside, the original of a state that
  moved into a profile, earlier snapshots. The diagnostics list them and nothing
  deletes them. Deleting does not wipe an SSD either.
* Somebody who can write to the disk can put an **older encrypted file** back
  without being noticed as an attacker; the node notices it as lost state (§5.12).
* File sizes and times are visible, and so is `<state file>.writer`, which holds
  ids and counters. Logs are written as before.
* A running node has its key and values in memory.

Where the keys are kept:

| | Pre-shared key | Storage key |
|---|---|---|
| Go | a flag, a file (`-psk-file`) or `$REZOAGWE_PSK` | a file (`-storage-key-file`) or `$REZOAGWE_STORAGE_KEY`; there is no flag for the key itself, since the process list shows those |
| Desktop | the system's secret storage (Electron `safeStorage`) | the same; random, made when *Encrypt stored data* is turned on |
| Android | encrypted by a key in the Android Keystore | the same |

Where an app finds no secret storage (on Linux, no keyring) it keeps the pre-shared
key readable in its settings, says so, and does not offer encrypted storage: a key
beside the data protects nothing. When a key that was stored cannot be read, neither
role starts. Without the storage key a node would start empty, and without the
pre-shared one it would talk to whoever has none. Settings then takes the recovery
key, or renames the locked files and starts a new node.

Losing the storage key makes that node's files unreadable for good. Other nodes
refill a new one; what only this node held is gone.

---

## 5. Replication rules

These are protocol, not implementation detail: the Go, Kotlin and JavaScript
stores must agree on every one of them or two replicas silently disagree —
and disagree quietly, since nothing on the wire reports a divergence.

A key is **arbitrary UTF-8**. A newline, a tab or a control character in one is
legal, the store never rewrites it, and nothing bounds its length — so every
surface that draws a key has to escape it, exactly as it already escapes a
value. All three front ends escaped the value and none escaped the key: on a
phone a key holding a newline drew across two lines and read as two keys next
to a delete button, on the desktop CSS collapsed it so two different keys drew
identically, and in the terminal it went into a one-line list item raw. The same
gap ran through the activity feed in every port. Two corollaries: a label is
**not** an identifier — the terminal client read the selected key back out of
the row it had drawn, which a key ending in the expiry marker resolved wrongly —
and a length cap counts **runes**, since slicing UTF-8 by byte cuts a character
in half.

### 5.1 Last-write-wins

A version is `{counter, node}`. Higher counter wins; ties break on node id.
Equal is *not* newer, so re-delivery is idempotent. Applying a remote
version advances the local Lamport clock past it.

Counters are capped at **2^53−1** (`MaxVersionCounter` in Go,
`MAX_VERSION_COUNTER` in JavaScript, `MAX_VERSION_COUNTER` in Kotlin) — the
largest integer the JavaScript port holds exactly. A remote update past it is
refused before it can move the clock, and a node whose clock reaches it stops
issuing writes instead of wrapping. Without the ceiling, one update carrying
`MaxUint64` (even one then refused for size) exhausted the clock: every later
local write failed, the clock was persisted, and anti-entropy spread the entry
to every replica. JavaScript also refuses a non-integer `expires_at` or
`deleted_at`, which Go and Kotlin cannot parse at all.

### 5.2 Expiry keeps the version

TTL expiry converts an entry into a tombstone **without bumping the
Lamport clock**. Bumping it would let a sweep outrank a concurrent
legitimate write to the same key, and every replica sweeps independently.
Since expiry is deterministic, replicas reach the same state without
exchanging a message.

### 5.3 Compare-and-swap

A write may carry an expected version; it lands only if the current
version matches. A zero expected version means "the key must be absent",
where missing, tombstoned and expired all count as absent. CAS is evaluated
against **local state only**. Two partitioned replicas can both accept an
absent-key claim; after healing, last-write-wins selects one value but does
not undo work performed by either claimant. This cannot provide a distributed
exclusive lock, fencing token, or leader election. Use an external consensus
service for those requirements. The partition regression test demonstrates
this boundary.

### 5.4 Digest ranges

A digest covers `(lo, hi)`, both bounds exclusive. The range is what lets
the receiver tell "the sender has nothing for this key" from "that key was
outside this batch" — without it, keys the sender is missing entirely
would never be repaired.

This is the exchange for peers that do not understand the tree (§5.11). Those
are also the peers that would store a typed value as an ordinary one, so typed
keys are left out of it on both sides.

### 5.5 Tombstone GC

GC is the one operation that can resurrect a key: a peer that never saw the
delete and still holds the value will push it back once the tombstone is
gone. Anti-entropy makes that unlikely rather than impossible, so GC is off
by default and its age must exceed the longest partition expected to heal.

### 5.6 Admission, and why a refusal is not staleness

Store limits (§8, `-max-value-bytes` / `-max-keys`, and the ceiling in
§8.1) are enforced against a **peer's** update as well as a local writer's:
a limit that only the node it protects is unable to fill is not a limit.

That makes "this update did not land" two different events, and they need
opposite responses:

* **Stale** — the store already holds something newer. Last-write-wins
  working; nothing is wrong and nothing needs repairing.
* **Refused** — the store will not hold this entry at all. The peer that
  sent it stays divergent from this node *permanently*: the next
  anti-entropy round will offer the same entry, and be refused again, for
  as long as the node runs. Only an operator can clear it, by raising a
  limit or freeing a key.

`Apply` returning a bare bool for both is what made the second invisible.
The store exposes `ApplyWithReason` (Go) / `applyWithReason` (Kotlin,
JavaScript) so the caller can tell them apart, and each port keeps
`kv_refused_total` separate from `kv_rejected_stale_total`, names the limit
that refused each entry in the activity feed, and raises a diagnostics
**error** (§13) — because this is the one condition in the whole system
that waiting does not fix.

Staleness is decided first. An update that lost the race would not have been
stored whatever its size, so checking the limits before the version reported a
divergence that did not exist, for as long as a peer kept offering the old copy.

A node whose limits are turning a peer away used to count every refusal as
a stale rejection, narrate `ignored stale set for <key>` for keys it had
never held, and report itself healthy while the consistency check said it
disagreed with every peer in nine of sixteen buckets.

---

### 5.7 Chat delivery, and the gap that used to be invisible

A chat broadcast is one datagram per peer and nothing re-sends it. The KV
store is repaired because every entry carries a version a digest can
compare; a chat line carried nothing, so a dropped one was not merely
unrecoverable — it was **undetectable**. The author's log said sent, every
receiver's log simply never had it, and no counter at either end moved. A
hardware run lost exactly one line this way and the only reason anyone
noticed was that a human was reading both screens.

Every broadcast now carries `Seq`, the author's own counter from 1, and
`Node`, the author's persistent id. Keying the sequence on the id rather
than the address is the same choice a KV version makes: a node that moves
ports is still one author, and a node that restarts with no state file
gets a fresh id and reads as a new one rather than appearing to rewind its
whole conversation.

That gives a receiver three outcomes instead of one:

* **next in sequence** — append it;
* **ahead of the sequence** — the lines in between are missing. They are
  recorded, not reported: most gaps are a reordering that closes within
  milliseconds, so the ask rides the next gossip tick;
* **at or below the high-water mark** — either a gap being filled, or a
  line already held. A duplicate is **dropped**, which matters more than it
  did: re-delivering a line is exactly what the repair path does, so
  without this the cure would put a second copy of every recovered line on
  screen.

Repair is `ChatPull` / `ChatBacklog` (§3.2), addressed **to the author**.
Only the author can be sure what its own `Seq 7` was; asking a third party
would propagate whatever that node happened to hold, including nothing. The
answer carries both the lines it still has and the ones it does not —
saying so is the point, because it turns "still waiting" into "gone", and a
receiver that is never told keeps asking forever. An author that does not
answer at all is given up on after a bounded number of attempts.

**Which lines are "its own" is decided by node id, never by address.** The id
is what the numbering belongs to, and it outlives both a restart and a change
of address; the advertised address does not. A phone that loses Wi-Fi keeps
its node running and falls back to advertising loopback, so every line it
says there is stamped with that address — and a node matching on the address
disowns exactly those lines the moment Wi-Fi returns. It then answers the
pull for its own `Seq 7` with "gone for good" while that line is on its own
screen, and the asker files it as lost: the one outcome this whole mechanism
exists to prevent, produced by the mechanism itself. Measured on a tablet
against a Go node: gaps 2, recovered 0, lost 2. Address remains the fallback
for entries written before a chat entry carried an id, and only then — an
entry naming a *different* author is hearsay whatever address it arrived
under.

A recovered line is inserted at its place in the conversation rather than
appended. It is by definition older than everything that followed it, and
appending it would answer "which line did I miss?" by putting the answer
after the lines that came next.

**Where a baseline comes from.** Three places, and the difference between
them is the whole of this.

A line *heard* advances it. The stored log at startup and a state-sync
snapshot on join **seed** it, because both put lines into the log without
them arriving one at a time and would otherwise go straight past the
tracker. And every `Hello` **announces** the sender's own position.

Seeding matters most at a restart, which is precisely when a line is most
likely to have been missed: a node holding alice's lines 1–5 restarts,
alice says 6 while it is down, and a blank tracker reads 7 as the first
line it has ever seen from her — line 6 lost in silence. Each stored entry
therefore records its author's id beside its sequence, the same way a KV
entry records its writer, or the log could not say whose numbering a
stored line belonged to.

Announcing covers what seeding cannot: an author nobody has heard speak.
Setting the baseline from the first line an author is *heard* to say
conflates a node that was not there when the earlier lines were said, which
has nothing to report, with one that was there the whole time and simply
did not hear them, which has lost them. Measured on a real cluster before
the heartbeat carried it — a peer that had never spoken said three lines
while one node was off the air, and that node reported nothing.

Neither seeding nor the first announcement ever *invents* a gap. A snapshot
is a bounded slice of someone else's ring, so what it omits is not evidence
of loss; and a first announcement only sets the mark, `0` included, so
meeting a peer claims nothing about the conversation it was never part of.
Both only close gaps and raise the high-water mark.

**A node's own counter is persisted too**, for the opposite reason. If a
restarted node began numbering again at 1, its peers — which still hold its
earlier lines under the same node id — would read its first lines as
duplicates they already have and **drop them**. The mechanism built to stop
chat going missing would be the thing making it go missing, silently, on
every restart. `TestARestartedNodeContinuesItsChatSequence` is that case,
and it fails by the line simply never arriving.

**A repair repairs; it never introduces.** A `ChatBacklog` is accepted only
for a gap this node is already waiting for, from the author that answered.
Without that guard one datagram carrying a line attributed to someone else,
numbered far ahead, raised that author's high-water mark so far that every
genuine line they sent afterwards sorted below it and was dropped as a
duplicate — silencing them at that node permanently, through the mechanism
built to stop chat going missing. Measured, then fixed, then re-measured.

**Nothing claiming to be ours is taken.** A node appends its own lines on
send and no peer echoes them back, so an inbound line attributed to this node
is a bug or a forgery. Taking one put it in *our* log, which is what every
state snapshot is built from, so one bad line spread to every node that synced
and silenced us across the cluster. `chat_self_attributed_total` counts them.

Neither guard is a security boundary — the frame is encrypted, and §11
notes that without administrators any member can impersonate any other. They are
there because a repair channel that can introduce state is a worse failure than
the loss it repairs, and because a buggy peer needs no malice to cause it.

**What it accumulates is bounded, in both directions.** The gaps waited on
per author are capped, and so is the number of authors followed — the second
was the one that mattered, because an author entry is created by every
heartbeat, not only by a line, and a node restarted without a state file comes
back with a new id. Cluster churn therefore added entries that nothing
removed. The least recently active author is dropped, which is safe: one heard
from again is simply met anew, and meeting claims nothing. Eviction on the
fifteen-second timeout deliberately does *not* drop the bookkeeping — a peer
that falls quiet and comes back is exactly the one whose outstanding gaps are
still worth asking for — but the explicit *forget this peer* action does.

**When the author cannot answer, somebody else may.** If the author has left, or
says that it no longer has the line, the receiver asks a peer that announced
`history` in its `caps`, naming the `author` whose lines it wants. Such a line
is taken only if it was asked for and proves itself: it has to carry the
author's signature, made by a member who writes under that node id or, where
no administrator says who belongs, by the key that author's lines were signed with before. A
line that nobody signed is not passed on. Up to 64 lines are asked for in a gossip
round. A line that nobody has is given up on and counted as lost.

Three things this deliberately is not. It is not ordering: lines from
different authors are still interleaved by arrival. It is not a guarantee —
a line is recoverable only while some node still keeps it, and
`ChatBacklog.Unavailable` is how a receiver finds out that its author does not. And
it is not retroactive: a peer that predates the field sends `Seq 0`, which
is never gap-checked, because claiming a gap against a sender that does not
number its lines would invent losses on every hop.

### 5.8 Relaying, and the node the author never knew about

The sequence in §5.7 lets a receiver notice a gap and ask the author to fill
it. It cannot help a node the author has never heard of: that node does not
know the author exists, so it has nothing to find a gap in.

That is not a hypothetical. A broadcast goes to exactly the peers its author
knew when it was sent, and peer tables are routinely asymmetric — §12's graph
reports links only one end claims, which is this condition seen from outside.
The store survives it because anti-entropy repairs whatever gossip missed.
Chat has no digest behind it.

So a node that accepts a broadcast forwards it to the peers of its own that
the author's gossiped peer list shows the author could not reach. `Hops`
counts the forwards and `MaxChatHops` caps them, but the cap is a backstop:
what actually stops a line circulating is that a duplicate is recognised by
`(author, Seq)` and dropped before it can be forwarded again.

Two rules make it affordable and safe.

**Forwarding needs evidence of asymmetry, not the absence of evidence of
symmetry.** An author this node has heard no gossip from is left alone. The
first version treated silence as "reaches nobody", which is the safe direction
for delivery and a disaster for traffic: measured on the end-to-end cluster,
one line in a four-node mesh produced ten duplicate deliveries, every one of
them correctly dropped on arrival. Waiting for a view costs a window, not a
line — a node the author has not met still learns of it through gossip, Hello
tells it where that author's numbering stands, and the §5.7 repair asks for
what it missed.

**Only an original broadcast is relayed, never a repaired one.** The repair
channel may only ever fill a gap that was asked for; forwarding out of it would
make it the one path in the system that *introduces* chat into the cluster,
which is the failure §5.7 was built to rule out.

### 5.9 Values that are not text

Bodies are JSON, and every JSON encoder replaces a byte that is not valid
UTF-8 with `U+FFFD`. Silently: there is no error to notice.

A value of arbitrary bytes was therefore held intact by the node that wrote it
and mangled on every replica — at the **same version**. Anti-entropy compares
versions, finds them equal and is right to do nothing, which makes this the one
kind of divergence no repair path can reach. Then such a value was refused. Now
it travels as what it is:

```
{"key":"icon","value":"AP/+gEE=","enc":"b64","version":{…}}
```

`enc` appears only on a value that is not valid UTF-8, so text looks as it always
did — on the wire, in state files, in exports and in listings. What belongs to the
value belongs to its **bytes**: the hash the consistency check folds, and the
length `-max-value-bytes` counts. The ceiling of §8.1 counts the base64, which is
what has to fit a frame.

The encoding is strict, because two spellings of one value would be two values
here and one there: `enc` is `b64` or absent, the base64 is canonical, and base64
of text is read as that text. An entry with an `enc` a node does not know fails to
decode rather than being stored as something else.

Go holds a value as bytes. A Kotlin or JavaScript string cannot, so those two hold
a binary value as its base64 behind an unpaired surrogate, which no text can begin
with; `value.js` and `Value.kt` are the only places that know. None of the three
offers to edit one in its screens; they show `(binary, N bytes)`.

**While nodes from before this are allowed** (`-allow-unencrypted`, §3.1) a local
write of a binary value is refused — `409`, `ErrBinaryNotYet` — since those nodes
would take the base64 for the value. One that arrives from a peer is kept, and left
out of whatever is sent to an old node.

**Keys, elements of a set and chat stay text.** They name things, or are read by
people, and a mangled key is a *different key*: the entry exists under one name
here and another everywhere else. So these are refused — `ErrNotRepresentable`,
`Refusal.NOT_REPRESENTABLE`, `REFUSAL.NOT_REPRESENTABLE`, `422` at the gateway. The
check runs on every path, deletes included, and on remote updates too, so that the
invariant belongs to the store rather than to whoever remembered to call it.

What each language can express differs, so each port checks what it can hold. A Go
string is arbitrary bytes, so it tests `utf8.ValidString`. A Kotlin or JavaScript
string is UTF-16, where the only unrepresentable form is an unpaired surrogate, so
those test for one, in a value as well: typed into a screen it is a mistake, not
bytes. A hardware round found that only Go checked, and three implementations held
three different values at one version.

Nothing here refuses a value for looking unusual. Control characters, quotes,
newlines, combining marks and emoji are all valid UTF-8, all cross the wire byte
for byte, and all are tested doing so.

---

### 5.10 Typed values

Last-write-wins discards one of two concurrent writes by design. For a count or
a collection that is the wrong answer, so an entry may carry a `type`, and its
replicas are then **merged** instead of compared:

* `counter` — each writer keeps its own running totals of what it added and
  subtracted; the value is the sum. Concurrent increments all count.
* `set` — each add carries a mark unique to it, and a remove removes the marks
  it has seen. An add another node made at the same time survives the remove.
* `map` — each field is last-write-wins on its own, so two people who change
  different fields both keep their edit. Of two values for *one* field, the one with the
  higher count wins, then the higher node, then a value over a removal. The count is one
  more than the highest in the map, so an edit wins over all that its writer had seen.

The state travels in `value` as JSON, in one canonical form, because replicas
compare hashes of it:

```
counter   [["node", added, removed], …]
set       [[["node", seen], …], [["element", [["node", mark], …]], …]]
map       [["field", count, "node", "value"], …]      null for a removed field
```

**Who a node counts as.** The `"node"` in a state is a *writer id*, not the node
id. A writer must never use a number twice: a node that came back with older
state than it had published, after a crash or from a backup, would repeat
numbers its peers already hold, and they would take its next increments for old
ones. So a node keeps its writer id across a restart only when it can tell that
nothing was lost (§5.12), and otherwise takes a new random one. It also takes one
when a peer sends back more under its writer id than it holds itself.

Lists are sorted by code point and numbers are plain digits up to 2^53−1. A
receiver puts a state into that form itself, and refuses one that breaks the
rules before it can move the clock. An unknown type is refused the same way.

An entry also carries the **base** it was created over (`base_counter`,
`base_node`): the version of the tombstone it replaced, or zero. Two entries for
one key are ordered by, in turn:

1. epoch — a typed value's base, or an ordinary entry's version; newer wins;
2. type — ordinary, then counter, then map, then set;
3. and if both are the same typed value, neither wins: they are joined, under
   the newer of the two versions.

Two total orders followed by a join, so replicas agree whatever order the
entries arrive in. The base is what makes a delete work: it outranks every state
created before it, and an increment that has seen the delete starts again from
zero, on top of it.

The rules that follow from this:

* A typed value never expires.
* A plain write over a live counter, set or map is refused (`409`), since it would
  discard what every other replica has added. Delete the key first.
* A restore, a seeding import and a repair install a state **whole**: they base
  it on a version nothing else has, so it replaces what the cluster holds
  instead of merging with it.
* `If-Match` compares versions. The gateway's ETag for a typed value also covers
  its contents, so a poller sees a merge that did not raise the version.
* Two states of one value at one version are an unfinished merge, not the
  permanent split that §14 reports for ordinary values.

**Peers older than this** cannot merge, and would store the state as an ordinary
string. Typed values therefore travel only under `Typed` and in
`StateResponse.typed`, which such a peer ignores: it does not have the key, and a
consistency check against it says so until it is upgraded. An export taken from a
newer node must not be imported into an older one: `type` is a field it
does not know.

A peer that knows counters but not maps would refuse one for ever, so a node says
`maps` in its `caps`, and a field cannot be set while a known peer has said what it
can do and has not named maps.

**What it costs.** A removed field leaves a marker in the map until the whole key is
deleted. A counter grows with the number of nodes that ever changed it,
and by one more entry each time such a node changes it again after a crash; a set
grows with its elements. Increments that no peer had received when a node crashed
unsaved are still lost.
Tombstone GC has the hazard of §5.5 here too.

### 5.11 The comparison tree

A flat digest (§5.4) costs the same whether two stores differ in one key or in
all of them, and has to walk the keyspace to find each slice. The tree finds the
differences instead.

Every key belongs to a leaf by the first three hex digits of the SHA-256 of its
name, so there are 4096 leaves under 256, 16 and one. The hash of a node is the
XOR of the hashes of the entries under it — key, version, deleted, value hash,
expiry, and type and base when it has them — cut to 16 bytes. XOR makes it
independent of order and cheap to maintain: a write updates four nodes.

A round is a conversation of `Tree` messages. The first carries the root alone.
Whoever receives nodes answers, for each that differs from its own, with the
sixteen beneath it — or with the entries themselves, when the node is a leaf or
the two sides hold at most 64 keys there between them. Whoever receives entries
sends what is newer here with `KVBatch` or `Typed`, and asks for the rest with
`PullRequest`. One answer carries at most 512 nodes and about 1024 entries. The
nodes compared are shuffled first, so what falls past that is reached on a later
round.

On one machine, per call:

| | 100 keys | 10k | 100k |
|---|---|---|---|
| Flat digest, one 128-key slice | 29 µs | 1.5 ms | 25 ms |
| Tree, equal stores | 0.1 µs | 0.1 µs | 0.1 µs |
| Tree, one difference, all steps on both sides | 10 µs | 9 µs | 20 µs |

A node says it understands the tree with `"caps": ["tree"]` in its `Hello`. The
tree is built the first time it is needed and kept up to date from then on.

### 5.12 Coming back with older state

A node that crashed before a save, or was started from an older state file, has
published versions and chat lines it no longer knows of. Issuing a version again,
for another value, would split the cluster on that key: neither value is newer, so
neither replica gives way (§14). A chat line with a number already heard is
dropped as a duplicate (§5.7).

* **Noticing.** A clean shutdown leaves `<state file>.writer`: the node id, the
  writer id of §5.10, and the clock and chat number that were saved. The next
  start removes it, durably, before relying on it. No file means a crash. Another
  clock or chat number means another state file, since every local change raises
  the one and every line said the other.
* **A fresh start.** The next version and the next chat number follow
  `max(milliseconds since 1970 × 1024, last known, rounded down to 1024, + 2^24)`.
  The wall clock is there because what is issued after one loss can be lost too,
  and a fixed distance would lead to the same numbers again; the other term serves
  a node whose clock is wrong. Both stay below 2^53 until the year 2248. The node
  does not wait for a peer, so it works offline too. What it writes now is newer
  than what was lost, and than anything peers wrote to the same keys meanwhile.
* **When.** Versions move with the first write. Chat moves at startup, so that
  heartbeats give the peers the new start and its first line can be missed.
* **Until it has written something**, a shutdown leaves no file: the node is still
  behind the next time.
* **State and `.writer` put back together** look like a clean restart. The first
  of its own lost writes or lines to come back from a peer gives it away, and the
  node makes its fresh start then — once per run, or two nodes sharing an identity
  (§14.1) would drive each other through the numbers. A write made before any peer
  has answered can still collide, which `/consistency` reports and `/repair`
  settles, and a line said that early can be dropped.

**A receiver takes a jump of 2^16 or more in an author's chat numbers for a fresh
start**, not for missing lines. Only lines of the new run can then be missing: those
after the jump's target rounded down to 1024. A receiver older than this rule
shows the new lines too, but counts the numbers skipped as lost.

---

### 5.13 Following a node across disconnects

`client.Follow` keeps a watch going. It hands events to a function one at a time,
and its position moves only once that function has returned, so an event cut
short is delivered again.

* **Reconnecting.** It waits half a second, doubling to 30 seconds, with jitter,
  and starts over once a connection outlives the wait. Cancelling ends a wait at
  once. A 4xx answer that will not change, such as a refused token, ends it.
* **Silence.** The gateway writes a ping every 20 seconds. A connection silent for
  a minute counts as dead; otherwise one whose other end vanished never ends. Only
  time spent waiting for the node counts, not time spent in the function.
* **Holes.** When the node cannot replay what was missed (it crashed, its history
  has moved on, or the consumer fell behind), the next event is a snapshot marked
  `Resnapshot`. It replaces everything built so far. What happened in between is
  not known, and that is what the mark says.

### 5.14 Sending repairs

What anti-entropy finds a peer to lack waits in a queue of that peer's own. All
three ports send from each queue independently, one frame at a time, so a peer that
stalls delays nobody but itself. It used to be two transfers at once for everyone,
which two stalled peers could occupy.

* **Queues hold keys.** The entry is read from the store when its turn comes. A key
  that is already waiting, or being sent, is not added again. At most 1024 keys wait
  per peer; the rest are counted (`anti_entropy_deferred_total`) and found again by a
  later round.
* **A shared rate.** `-repair-rate`, or the setting in the apps, limits the bytes a
  second of all queues together. Of the queues waiting, the one that has been granted
  the fewest bytes sends next, so peers share by bytes and not by frames. A frame
  larger than the limit still goes, and is paid off by waiting afterwards. Only
  repairs are limited: heartbeats, digests, new writes, chat and state sync are not.
  Without a limit, repairs on a slow uplink fill its buffer and heartbeats wait
  behind them.
* **Peers that take no connection.** An entry too large for a datagram needs one.
  After a refusal such entries are skipped for that peer for 30 seconds, since every
  attempt can cost the dial timeout, and the small ones keep going.
* **Cancelling.** A peer's departure, its eviction and stopping the node empty the
  queue and cut off the transfer in progress. A transfer also ends by itself: in Go
  after a time that depends on its size, in the apps once nothing has moved for a
  while.

Diagnostics list each queue: entries waiting, how long the next one has waited, bytes
sent and their rate, entries deferred and failed. One waiting for a minute is a
warning.

### 5.15 Having a write confirmed

A write is done once this node has it. The rest hear of it a moment later, and if the
node is lost in between, so is the write. Whoever needs more asks for it: `Confirm`
sends the update to every known peer over a stream, and each merges it, **saves its
state** and only then answers. The writer returns when enough have, when all have
answered, or when the time is up (5 s unless said otherwise, at most a minute), with what each said:

| Answer | Counts |
|--------|--------|
| `synced` | yes: saved, and synced to the disk (`journal-sync`, `disk-sync`) |
| `saved` | yes, unless only synced copies were asked for |
| `memory` | no: it keeps nothing on disk |
| `superseded` | no: it already has something newer for the key |
| `refused` | no: over its limits, not signed, read-only, disk full, … with the reason |

For a counter, set or map a copy counts if everything the update says is in it,
whatever others added since. One node counts once: two addresses with one node id, or among
members one signature, are one copy. A read-only node refuses, since nobody would
take the value back from it (§3.3). A peer that does not name `confirm` in its `caps`
is not asked.

**This is not a vote.** It says how many copies there are, not that no other value
exists: two halves of a split cluster can each confirm a different value, and when they meet
one of them loses (§5.1). A write that was not confirmed is not undone either. It is on this node and
travels on as usual.

---

## 6. Concurrency model

* `KVStore` is guarded by a `sync.RWMutex`; every mutation notifies a
  change callback — and, for watchers, a mutation callback — *after*
  releasing the lock, so persistence I/O and a slow subscriber never
  blocks a writer.
* Peers, nicknames and id mappings live in `sync.Map`s.
* Each inbound datagram is handled on the transport's read goroutine;
  each inbound stream gets its own goroutine.
* The TUI never blocks the engine: `node.Events` callbacks do a
  non-blocking send on a capacity-1 channel, and a single refresh goroutine
  drains those and calls `QueueUpdateDraw`. A direct call would deadlock —
  `QueueUpdateDraw` waits for the tview event loop, and `Ctrl+Q` runs the
  engine shutdown *on* that loop.

---

## 7. Testing

* `pkg/transport` provides an in-process network with configurable loss,
  duplication, delay and partitions. Convergence is asserted, not hoped
  for: a whole cluster reconciles under 30 % packet loss, a dropped write
  is repaired by a digest exchange, and a delete is not resurrected by the
  peer that still holds the value.
* The TUI is driven headlessly through a `tcell` simulation screen.
* `make e2e` is the other half of that: the in-process tests cannot see anything
  that goes wrong *between* processes, so a rendezvous, three peers, a late
  joiner, a leaver, a restarting node, a node configured tighter than its peers,
  a node alone in its own cluster, a disk-backed node that is killed every few
  seconds, a node that puts an older copy of its state back, two nodes on different keys of
  one key change, a node that still allows unencrypted packets, a cluster of its own whose
  administrator approves, restricts and removes members, sets write rules and makes values
  private while values
  prove who they are from, a gateway with a certificate of its own, and two strangers run as containers on a
  private network while a Go suite drives them through the HTTP gateway. It
  asserts what only exists between nodes — a write reaching a node it was never
  sent to, a stale compare-and-swap refused everywhere rather than locally, a
  departure *announced* rather than merely timed out, and a value too large for
  a datagram arriving whole rather than being retried forever as one. That last
  is the shape of the failure this level exists for: the store merged it
  correctly in every in-process test, and the frame never left the process.
  The same argument added a case for §5.6: a write *refused* by a replica's
  limits can only arrive over the wire, because a local write reports its
  refusal to the caller instead, so no in-process test could tell the two
  outcomes apart.
* `testdata/wire.json` does the same for the bytes on the wire: keys, frames,
  binary values and message bodies, written by Go (`go test ./pkg/proto -run TestWireVectors -update`)
  and reproduced exactly by the other two.
* A live interop test (opt-in via
  `REZOAGWE_GO_BOOTSTRAP`) joins a running Go cluster and replicates
  through it in both directions. Two of its suites assert source rather than
  behaviour, because the behaviour needs a device: `UiThreadingTest` fails the
  build on a datagram sent from a Compose callback, and `RoleRestoreTest` on an
  activity that stops consulting the persisted "the user wants this role
  running" intent (§9).
* The documentation is checked too: `electron/test/docs.test.js` asserts that
  every command the docs offer exists, and that the tables a reader trusts
  instead of the source — §3.2's message kinds, §8's routes, §15's flags, the
  README's chat commands and hotkeys — still describe the code. Prose rots
  quietly, and this repository has watched it happen. It works: the three routes
  and two message kinds added for §12–§14 all failed this suite before they were
  documented.
* The picture is checked too, which is newer and was overdue: `rezo_agwe.png` is
  exported from `rezo_agwe.drawio` by `make chart`, and the suite asserts the
  drawing names every message kind, makes the claims about the protocol that are
  the reason for having it, makes none of the ones it outgrew, and agrees with
  the prose on how many implementations there are. An image is the one document
  that rots invisibly — the previous export said "protobuf", "no auth" and "no
  anti-entropy" for four releases after all three stopped being true, because
  re-exporting it meant opening a GUI. The count check came later and found the
  next one the same day it was written: the picture said "four implementations"
  twice while drawing three, and its own footer said "all three".
* `testdata/vectors.json` is one set of cases that all three implementations run:
  operations on counters and sets, and whole scenarios — writes, remote updates,
  deletes, expiry, limits — with the clock, the entries as they travel, the
  fingerprint and the tree expected at the end. Go writes it
  (`go test ./pkg/discovery/model -run TestVectors -update`), so a change to a
  rule shows up as a diff in the fixture and as failures in the two ports that
  have not followed.
* `.github/workflows/ci.yml` runs five jobs on every push: the Go suite under
  the race detector with `gofmt` and `go vet`, every cross-build target and
  every `.deb`, the desktop suite, the Android unit tests and APK, and the
  containerised end-to-end run in a job of its own. Three implementations of one
  protocol went a long time with nothing running any of it, and the two worst
  bugs the project has had — a Go nil slice the Kotlin decoder refused, and a
  UDP send Android silently dropped — were both drift between ports, found by
  hand, months apart.
* The desktop port carries the same vectors, plus a multi-node suite of its own:
  a cluster runs inside the test process over an in-memory network, so the
  partition and packet-loss cases are deterministic there too. Its interop test
  (opt-in via `REZOAGWE_GO_INTEROP`) builds the Go binaries itself.

### 7.1 Large stores and slow peers, measured

`REZOAGWE_SCALE=100000 go test ./pkg/discovery/node -run TestScale -v` measures the Go
node with that many keys, each with a value of some 45 bytes, on real sockets. One run on
a laptop (i7-10875H), all nodes in one process, so the network costs nothing
unless it is slowed down on purpose:

| With 100,000 keys | |
|---|---|
| A page of 100 keys, while keys are written | 0.03 ms, at worst 5 ms |
| The last page by `offset`, for comparison | 10 ms |
| First sync | 0.8 s in 100 parts; 1.0 s in one frame |
| First sync at 4 MB/s, 50 ms away | 10.3 s, a part every 0.1 s |
| A comparison of two equal stores | 276 bytes |
| Finding and repairing 10 changed keys | 6 ms, 72 kB |

| With one of three peers accepting connections and never answering | |
|---|---|
| A write | 0.08 ms; 0.06 ms with all well |
| A write of 200 KB | 14 ms |
| A write confirmed as synced by one other node | 0.11 s; the first one 1.5 s |
| A node joining, whoever it asks first | 1.2 s, at worst 3.1 s |

With 1,000,000 keys a page takes 0.04 ms, and 0.1 s when it comes right after a write
that added a key; the last page by `offset` takes 0.17 s. They take 0.7 GB of memory, and
writing them took 42 s. Not measured: the desktop and
Android at this size, real networks, and runs of hours.

---

## 8. HTTP gateway

`-http :8080` exposes the store, which is what makes it scriptable — and
what makes a cluster testable end to end without a terminal.

The gateway is a full read/write control surface on a cluster that
encrypts every packet on the wire, so it has its own guards:
`-http-token` requires a bearer token on **every** route (there is no
exemption for `/health` or `/metrics` — an unauthenticated route is one
somebody eventually hangs something else off), `-http-tls-cert` and
`-http-tls-key` serve HTTPS, and `-http-readonly` refuses every mutating
method. Without a token, anything that can reach the port can rewrite the
whole cluster through `POST /import?mode=seed`, so the startup line (and the
TUI's details pane) says so out loud.

Browsers are refused outright, unless `-web` serves the page of §8.2, and then all
but that page. A page the user merely visits can reach `127.0.0.1`: a cross-origin `text/plain`
POST needs no CORS preflight, so it could rewrite the cluster through `/chat`,
`/import` or `/repair` without reading a reply, and DNS rebinding makes the
request same-origin and lets it read `/export`. So any request carrying an
`Origin` header, or a `Sec-Fetch-Site` other than `none`, gets `403`; and on a
loopback-only listener the `Host` header must name a loopback address or
`localhost` (`421` otherwise), which is what defeats rebinding. A gateway bound
to a LAN address cannot know every name it is reached by, so there only the
first rule applies — use `-http-token`. `-http :8080` binds every interface.

`GET /kv/{key}` honours `If-None-Match` against the same version it puts in
the `ETag`, so a poller asks "has this changed?" instead of re-fetching a
value it holds.

| Method   | Path             | Notes                                              |
|----------|------------------|----------------------------------------------------|
| `GET`    | `/kv`            | listing; `prefix` filters; `after=` (empty for the first page) with `limit` and `contains` pages by key: `{entries, next}`, and no write in between hides or repeats a key; `limit`/`offset` pages by position; `preview=true` truncates paged values; `watch=1` opens SSE (§16) |
| `GET`    | `/kv/{key}`      | the value, as its bytes: `text/plain`, or `application/octet-stream` for one that is not text; `ETag` carries the version |
| `PUT`    | `/kv/{key}`      | body is the value; `If-Match` makes it a CAS (`*` or an empty value mean "must be absent"), `X-Rezoagwe-TTL` sets an expiry |
| `DELETE` | `/kv/{key}`      | `If-Match` supported                               |
| `POST`   | `/counter/{key}` | add `?by=` (default 1, may be negative) to a counter, creating it; answers the new total (§5.10) |
| `POST`   | `/set/{key}`     | `?op=add` or `?op=remove` the element in the body; answers the elements as a JSON array |
| `POST`   | `/map/{key}`     | `?field=` gets the value in the body; `&op=remove` removes it; answers the map as a JSON object |
| `POST`   | `/confirm/{key}` | has other nodes save the current value, `?copies=N` or `all`, `synced=true`, `timeout=5s`; `503` if too few did (§5.15) |
| `GET`    | `/history/{key}` | recorded versions with their writers               |
| `GET`    | `/signature/{key}` | the member who signed the current version, and whether that proves it (§3.4) |
| `POST`   | `/vouch`         | sign what no member signed as this node's: `{"keys":[…]}`, or all of it with an empty body |
| `GET`    | `/peers`         | known peers                                        |
| `GET`    | `/members`       | this node's member id and role, who belongs, who asks to join (§3.3), and the invitations this node made, without their codes (§3.6) |
| `POST`   | `/members/{member}` | `{"role":"writer"}`, `"reader"`, `"rendezvous"` or `"removed"`; the start of the id is enough. With `"removed"`, `"change_key":true` changes the pre-shared key too. `403` unless this node is an administrator |
| `POST`   | `/invites`       | an invitation (§3.6): `{"role":"writer","seconds":86400,"addrs":["192.168.1.5:3137"]}`, all optional. The answer has `code` and `qr`, this once |
| `DELETE` | `/invites/{id}`  | take one back |
| `GET`    | `/key`           | the fingerprint of the pre-shared key, how often it was changed, and who does not have it yet (§3.7) |
| `POST`   | `/key`           | change it; answers the same. `403` unless this node is an administrator |
| `GET`    | `/rules`         | the write rules in force (§3.5) |
| `POST`   | `/rules`         | `{"prefix":"config/","writers":["3f0c81"]}`; `[]` is administrators only, `["*"]` everybody who may write; `{"prefix":"config/","off":true}` ends it. Answers the rule and how many values were signed anew. `403` unless this node is an administrator |
| `GET`    | `/private`       | the prefixes whose values are private, who can read them, and whether this node can (§3.9) |
| `POST`   | `/private`       | `{"prefix":"hr/","readers":["3f0c81"]}`; `[]` is administrators only; `{"prefix":"hr/","off":true}` ends it. Answers how many values were encrypted or decrypted. `403` unless this node is an administrator |
| `GET`    | `/hooks`         | the hooks of this node: runs, failures, the last error and what waits (§16.2) |
| `GET`    | `/chat`          | recent chat; `?before=&q=&limit=` pages back through the history and searches it: `{lines, next}`; `POST` sends (slash commands included) |
| `GET`    | `/activity`      | replication activity feed                          |
| `GET`    | `/export`        | whole store, versions included                     |
| `POST`   | `/import`        | merge by version; `?mode=seed` re-stamps as local, any other mode is a 400. Answers `applied`, `refused` and, when anything was, a `refusal` explaining the first |
| `GET`    | `/health`        | status                                             |
| `GET`    | `/session`       | what the web page needs to know first: version, status, read-only or not |
| `GET`    | `/events`        | SSE: which of `kv`, `peers`, `chat` and `activity` changed, without the contents; at most a few a second |
| `GET`    | `/ui/`           | the web page, with `-web` (§8.2); `/` redirects there |
| `GET`    | `/metrics`       | Prometheus exposition, counters and gauges         |
| `GET`    | `/topology`      | the cluster graph (§12)                            |
| `GET`    | `/diagnostics`   | health findings; `?format=text` for a report (§13) |
| `GET`    | `/consistency`   | asks every peer what it holds; `409` if they differ (§14) |
| `POST`   | `/snapshot`      | write a snapshot now; `409` without `-snapshot-dir` (§18) |
| `POST`   | `/restore/preview` | preview a backup diff, of this node's own encrypted snapshots too; explicit cross-cluster and delete-missing options |
| `POST`   | `/restore/apply` | apply selected keys from a guarded restore preview |
| `POST`   | `/restore/jobs`  | start applying selected keys, or all, in the background; `202`, or `409` while another job runs (§14.5) |
| `GET`    | `/restore/jobs`  | the last four jobs, without results                |
| `GET`    | `/restore/jobs/{id}` | progress and a page of per-key results; `offset`, `limit`, `status` |
| `POST`   | `/restore/jobs/{id}/cancel` | stop before the next key; what is written stays |
| `POST`   | `/repair/preview` | read-only repair page: source, values, versions, and continuation offset |
| `POST`   | `/repair/apply` | apply a preview with atomic local change guards and a post-repair consistency report |
| `POST`   | `/repair`        | make this node's copy of the named keys win everywhere; `?divergent=true` takes the keys from its own consistency check (§14.2) |

`PUT`, `DELETE`, `/counter`, `/set` and `/map` take `X-Rezoagwe-Confirm: N` (or `all`) and
`X-Rezoagwe-Confirm-Timeout`, and then answer only once that many other nodes saved the
write (§5.15), or `503` with who did and who did not. `X-Rezoagwe-Confirmed` is how
many. With `X-Rezoagwe-Durability: durable` only synced copies count.

A write the store will not take is refused, not reported as a write. The
result of `Set` was discarded here once, so a value over `-max-value-bytes`,
and every key past `-max-keys`, came back `204` with an ETag of the zero
version: the client was told it had succeeded and had no way to learn
otherwise. The three cases need different answers, and now get them —
`413` for a value too large (for this node's limit, or for any node: see
below), `507` when the store is at its key limit, `412` for a
compare-and-swap that lost its race, and `422` for a key that is not text (§5.9).
A node that may not write, or not this key, answers `403` (§3.3, §3.5).
A value that is not text answers `409` while `-allow-unencrypted` is set. An operation on a key that holds another type,
a plain `PUT` over a counter or a set included, answers `409`; a counter at the
largest value the protocol carries answers `422`.

`GET /kv/{key}` answers a counter's total or a set's elements, and names the type
in `X-Rezoagwe-Type`; listings carry it as `type`. A private value (§3.9) has `X-Rezoagwe-Private`, and `private`
in listings: `open` or `locked`. A locked value, which this node is not one of the readers of, is empty in a
listing, and asking for it alone answers `403`, as an empty value would be a wrong one. In JSON — listings, history,
exports — a value that is not text is base64, and says so with `"enc":"b64"`.

A `DELETE` is held to the same standard, for the same reason: a delete the
store will not take is a delete that did not happen, and `204` says otherwise.

A request body is bounded at 32 MB and a body over it is refused rather
than truncated. `io.LimitReader` stops at the limit and reports no error,
so a `PUT` one byte over used to store the first 32 MB and answer `204` —
the cluster then replicating a prefix of what the client sent.

### 8.1 The ceiling no setting can raise

`-max-value-bytes` is policy. Above it sits a bound that is not: a value
whose encoded form will not fit a 64 MB stream frame cannot be replicated
by *any* path — the datagram refuses it on size, the stream refuses the
frame, and a part of a state sync is such a frame. Accepting one means storing
it here, reporting success, and leaving it on one replica forever with
nothing able to repair it, so the write is refused instead. Below it there is a softer
one: `rezoagwectl` and both apps ask before they store a file of 8 MiB or more, since every
node keeps a copy.

It is measured as the value will be written, not as it sits in memory: escaped,
or in base64 when it is not text (§5.9).
Each implementation measures against its own encoder, whose escape sets
differ; what they share is the byte ceiling. All three pin their counter to
their encoder for every ASCII byte and for thousands of random inputs,
because a size check that is merely close is a guess.

---

### 8.2 The web page

`-web` serves a page at `/ui/` that shows and changes what the TUI does: keys with
search and paging, values and files, maps, history and who signed what, peers, members and
approvals, chat with its history, activity and diagnostics. It is plain HTML, CSS
and JavaScript inside the binary, with no build step and nothing loaded from elsewhere.

It needs a gateway with a token, and the node refuses to start without one. The
page itself is served to anybody, as it holds nothing secret; it asks for the
token and sends it as a header with every request, like any other client. There
is no cookie, so another site has nothing to ride on. The token is kept for the browser
tab only. A browser's request is taken only from the page itself: `Sec-Fetch-Site` has
to be `same-origin`, and an `Origin` has to name the host the request went to. The page's
content policy allows its own files only, and it cannot be framed. Over plain `http` the token and
all values travel in the clear, so on anything but this computer use `-http-tls-cert`.

The page listens to `/events` and fetches again what it shows when that changed. It reads the
stream with `fetch`, not `EventSource`, which could not send the token except in the
address. Keys named `.` and `..` cannot be opened in it, as a browser
rewrites such an address before it sends it.

### 8.3 A certificate of its own

`-http-tls-cert auto` has the node make a certificate, for two years and signed by itself, with the
names and addresses it knows for this computer. It is kept with its key in
`<state file>.tls`, readable by the owner only and encrypted with the storage key if there
is one, and renewed in its last 30 days under the same key. With `-data -` it is a new one at every
start. Nothing vouches for such a certificate, so the node prints what to compare: the
fingerprint a browser shows, and a **pin**, the SHA-256 of the public key. `rezoagwectl
-tls-pin` accepts exactly the server with that key, whatever its name or date, and so
survives a renewal. The browser warns once; clicking past it without comparing gives
encryption, but no proof of who is at the other end.

---

## 9. Android app

`android/` is a Kotlin port of both roles, so a phone can be a peer, the
rendezvous service, or both at once. It shares no code with the Go
implementation — only the protocol — so the wire rules in §3 and §5 are
duplicated deliberately and pinned by parity tests (§7).

* `proto/` — the frame codec and message bodies, field-for-field with the
  Go structs, and `Typed.kt`, the counters and sets of §5.10.
* `core/KvStore.kt` — the same versioned store: LWW, CAS, TTL, digests,
  reconciliation, history, tombstone GC, store limits, and the store
  fingerprint (§14), whose digests are pinned to Go's byte for byte.
* `core/KeyTree.kt` — the comparison tree of §5.11.
* `core/Writer.kt` — noticing lost state, §5.12.
* `core/KeyIndex.kt`, `core/ChatHistory.kt`, `core/Confirm.kt` — the keys in order,
  chat beyond the recent lines, and confirmed writes (§5.15). `core/Files.kt` — a
  value from a file, and back.
* `core/NodeEngine.kt` — membership, replication, chat, anti-entropy,
  stream state sync, exposed to Compose as `StateFlow`s.
* `core/BootstrapServer.kt` — the rendezvous role.
* `core/Topology.kt` — the cluster graph, derived from the peer lists gossip
  already carries: self/peer/heard-of-only roles, links one end claims against
  links both confirm, and the connected components that make a partition
  visible.
* `core/Diagnostics.kt` + `core/DeviceInfo.kt` — one snapshot of the node and
  the health checks over it, plus the phone's own networking and power state,
  since Doze is a cause of "the cluster forgot me" that no protocol counter
  can explain.
* `core/Metrics.kt` — counters, per-address traffic and sampled rates.
* `core/Vault.kt` and `core/Secrets.kt` — encrypted storage and exports, and the keys
  kept by the Android Keystore (§4.5).
* `proto/Private.kt` and `core/PrivateValues.kt` — private values (§3.9).
* `core/Notices.kt` — which messages, requests to join and changes of keys become a
  notification, and in what words; `service/NoticePoster.kt` puts them up. Names of keys only, never
  values; not while the app is on the screen, and at most one of a kind in 15 seconds.
* `core/Persistence.kt` — the same atomic, generation-guarded state file, and
  `core/Runtime.kt`, the process-wide holder both roles and the settings live
  in, since a foreground service and an Activity have to reach one node.
* `net/Transport.kt` — datagrams and streams on one socket. Android refuses a
  socket write on the main thread and the engine counts the refusal rather than
  raising it, so every UI call that reaches this is wrapped in
  `launch(Dispatchers.IO)` at the call site and `UiThreadingTest` fails the
  build if one is not — see the end of this section for what that cost once.
* `service/NodeService.kt` — a foreground service: a gossip node that only
  runs while its screen is open is not participating in a cluster, since
  peers evict it seconds after the phone sleeps. It restores whichever roles
  the user left running, from the intent `Runtime` persists, so a sticky
  restart rebuilds a node rather than an empty process. Its type is `specialUse`:
  Android 15 ends a `dataSync` service after six hours a day and lets none start at boot.
* `service/BootReceiver.kt` — starts it when the phone starts, if *Start the node again
  when the phone starts* is on and a role was left running.
* `MainActivity.kt` — starts that service whenever a role is wanted and not
  up. The service cannot restore itself after a force-stop, or a reboot without that setting,
  because those are exactly the cases where no service is left to restart:
  the activity is the one component Android is certain to create, so it is
  where the persisted intent has to be read. Without it the app opened on a
  stopped node offering *Start node* while storage still recorded that the
  user wanted it running.
* `ui/` — the Compose screens, one per tab, plus `Layout.kt`, which is where
  the window-size tiers below are decided.

The UI adapts to the window rather than the device: tabs under 600dp, a
navigation rail above it or in a short landscape window, and two captioned
panes at 880dp when there is also height for them.

Running it on hardware is what proved the port: see `android/README.md` for
what that verified, and for the main-thread send bug it found — every UDP
write issued from a Compose callback was being refused by Android and counted
rather than surfaced, so a UI write reached peers only on the next
anti-entropy round.

---

## 10. Desktop app

`electron/` is a JavaScript port of both roles, so a workstation can be a peer,
the rendezvous service, or both. Like the Android app it shares no code with the
Go implementation — only the protocol — so the wire rules in §3 and the
replication rules in §5 are duplicated deliberately and pinned by parity tests
(§7).

* `src/proto/` — the frame codec and message bodies, field-for-field with the Go
  structs. Go's `omitempty` and its habit of marshalling a nil slice as `null`
  are both handled in one place each, since either one silently drops a packet
  that has already authenticated. `typed.js` holds the counters and sets of §5.10.
* `src/core/kvstore.js` — the same versioned store: LWW, CAS, TTL, digests,
  reconciliation, history, tombstone GC, and the store fingerprint (§14), whose
  digests are pinned to Go's byte for byte.
* `src/core/keytree.js` — the comparison tree of §5.11.
* `src/core/writer.js` — noticing lost state, §5.12.
* `src/core/keyindex.js`, `src/core/chathistory.js`, `src/core/confirm.js` — the keys
  in order, chat beyond the recent lines, and confirmed writes (§5.15).
  `src/core/files.js` — a value from a file, and back.
* `src/core/node-engine.js` — membership, replication, chat, anti-entropy and
  stream state sync, exposed to the UI as events rather than polling.
* `src/core/bootstrap-server.js` — the rendezvous role.
* `src/core/topology.js` — the cluster graph, derived from the peer lists gossip
  already carries, with the layout computed once so a report and a drawing
  cannot disagree about where a node sits.
* `src/core/diagnostics.js` — the same counters-to-causes rules as the Go
  package (§13), written as pure functions over a snapshot for the same reason,
  and `src/core/metrics.js` behind them.
* `src/proto/identity.js` and `src/core/members.js` — member keys and the list of who
  belongs (§3.3).
* `src/proto/private.js` and `src/core/private.js` — private values (§3.9).
* `src/core/notices.js` — which messages, requests to join and changes of keys become a
  notification, and in what words. Names of keys only, never values; not while the window has the
  focus, and at most one of a kind in 15 seconds.
* `src/autostart.js` — starting at login, by the system's own way on macOS and Windows and by a
  file in `~/.config/autostart` on Linux.
* `src/core/vault.js` and `src/core/secrets.js` — encrypted storage and exports, and
  the system's secret storage (§4.5).
* `src/core/persistence.js`, `src/core/settings.js` and `src/core/runtime.js` —
  the state file, what the user can configure (and what needs a restart to take
  effect), and the holder that owns both roles for the process.
* `src/net/udp.js` and `src/net/framing.js` — datagrams and length-prefixed
  streams on one socket; `src/net/mem.js` — an in-process network with loss,
  delay and partitions, which is what lets the test suite run a whole cluster in
  one process and assert convergence rather than hope for it.
* `src/main.js` and `src/preload.js` — the window, the menu and the IPC, and
  the one explicit bridge that is the whole renderer-visible API.
* `src/tray.js` — the tray icon and close-to-tray, off by default. Where the
  desktop refuses a tray icon, closing the window keeps its usual meaning.
* `renderer/` — the UI: no build step, no framework, a strict CSP, and a
  sandboxed renderer that reaches the engine only through that bridge.

Packaging has two paths on purpose. `make -C electron deb` uses
electron-builder, which wants `fpm` and can cross-build for arm64 and armhf;
`make -C electron deb-manual` lays an unpacked build out by hand and packs it
with `dpkg-deb`, which needs neither a network nor fpm. From the repository root
`make electron-deb` reaches the first of them. Both write the same package — `rezoagwe-desktop` under
`/opt/Rezoagwe`, separate from the `rezoagwe` package that carries the two Go
binaries — and a test asserts the two descriptions agree, because the failure
mode of a drift is a half-removed installation rather than a build error.

The engine half depends on nothing from Electron. That is what makes the
multi-node tests possible, and it means the same code could drive a headless
desktop node if one were ever wanted.

Two verification paths exist beyond the unit tests: `--selftest` boots the real
window and drives every screen (catching a preload broken by a sandbox change, a
CSP that blocks the scripts, a screen that throws before its first paint), and
`REZOAGWE_GO_INTEROP=1 npm run test:interop` builds the real Go binaries and
replicates through them in both directions.

---

## 11. Known limitations & next steps

| Area             | Limitation                                                        | Possible fix                                  |
|------------------|-------------------------------------------------------------------|-----------------------------------------------|
| Consistency      | Last-write-wins by wall-order, not consensus; CAS is checked locally | Raft/Paxos for a real linearizable store    |
| Repair           | `POST /repair` (§14.2) cures a same-version divergence by making one node's copy win, but *which* node is a judgement about the data that nothing in the protocol can make. Run against the wrong replica it spreads the wrong value | Nothing automatic; the decision is the operator's |
| Data model       | An ordinary value is an LWW string, so concurrent writes to it lose data by design. Counters, sets and maps merge (§5.10), but they cannot expire, there is no text that merges, and of two values for one field of a map one is lost | More types |
| Confirmed writes | A count of copies, not agreement: both halves of a split cluster can confirm different values (§5.15) | As above |
| Binary values    | Replicated as their bytes (§5.9), and stored from and saved to a file rather than edited. Keys, set elements, map fields and chat are text only. Every node holds a file whole, in memory unless it uses a disk mode | Large values in pieces |
| Liveness         | Heartbeat is best-effort; no quorum membership view                | Acked ping with a suspicion phase             |
| Joining          | Only the node that made an invitation can take it, so it has to run then | Share open invitations among administrators |
| Security         | Without `-admin` any member can impersonate any other. With it, a writer can store anything in its own name where no rule forbids it (§3.4), and write rules hide nothing (§3.5). Private values hide neither names nor sizes, and a reader who is removed keeps what they had (§3.9). Temporary keys do not cover greetings, the member list, or nodes from before them (§3.1). Encrypted storage is optional and does not hide sizes or notice an older file put back (§4.5) | Hidden key names |
| Bootstrap        | Seeds are static, and `-mdns` only covers one LAN: multicast does not cross subnets and is commonly blocked on guest Wi-Fi | A rendezvous reachable from every subnet, which is what bootstrap already is |
| State sync       | A peer from which nothing comes for two seconds is overlapped by the next, which may repeat what it sends. A peer from before parts still gets one frame, so it cannot sync a store larger than 64 MB. Past a few thousand keys each differing leaf brings its unchanged neighbours along | A deeper summary |
| Anti-entropy     | The tree has a fixed 4096 leaves, so past a few hundred thousand keys each differing leaf lists hundreds of entries. Peers without it still get the flat digest | A deeper tree, negotiated like this one |
| Persistence | Default snapshot mode coalesces writes and does not fsync. Optional journal-sync provides local durability after successful flush. Only the Go node's disk modes keep values out of memory, and keys stay in memory there too; the desktop and Android hold everything | Disk-backed storage in the ports, and measured load/power-loss validation; see [operating manual](MANUAL.md#14-persistence-watches-and-restore) |
| Store limits | Limits are advertised in Hello; mismatches are diagnosed and repair skips values known to exceed the receiver limit. Key-count limits can still prevent convergence | Default sizing policy and admission feedback for ordinary writes |
| Very large values | The protocol ceiling (§8.1) is what a frame can carry, not what a node can comfortably hold. Measured on a tablet: a store of ~100 MB delayed the gossip loop past the 15 s eviction window, so the phone flapped in and out of the cluster until the large keys were deleted. The diagnostics now name this — gossip lateness is timed and compared against the eviction threshold (§13) — but it is still a report after the fact, and `-max-value-bytes` is the lever and is off by default | A default value limit, and shedding gossip work when the loop is already behind |
| Desktop renderer | Keys use bounded previews, pagination and virtual rows; full values load on demand. A search still looks at every key | A search index |
| Tombstones       | GC is age-based and off by default                                 | Track cluster-wide acknowledgement            |
| Chat             | A missed line comes from its author or from any node that keeps it (§5.7), at most 64 in a gossip round, so catching up on thousands takes a while. A line that no node keeps is gone for good, and reported as such. Relaying (§5.8) closes the window where the author never knew a node existed, but only where gossip has already shown the asymmetry. No attachments | Larger requests |
| Web page         | Without `-http-tls-cert` the token travels in the clear, and a certificate the node makes itself has to be compared once (§8.3). Go node only (§8.2) | — |
| Watch | Cursors replay bounded history, which survives a clean stop and no crash (§16.1). Hooks are at-least-once and run on the Go node only (§16.2) | An event log |
| Android          | Runs on hardware; the battery cost of the 10 s gossip tick is still unmeasured. Notifications, starting at boot and the `specialUse` service type have not been run on a device, and a store such as Google Play asks for a reason for that type | Measure the battery cost over a night |
| Desktop          | Close-to-tray needs a desktop that shows tray icons; some Linux ones need an extension for it. Without one, closing the window stops the node | A headless background service |

For a prioritized version of this list — with effort estimates and what has
already shipped — see [ROADMAP.md](ROADMAP.md).

---

## 12. Topology

`pkg/discovery/topology` assembles the cluster graph from state the node
already holds: its own peer table, and the peer lists its peers have
gossiped (`Model.RecordPeerView`). No extra protocol — the picture is
exactly as complete as gossip has made it, which is itself the diagnostic.

Two distinctions carry all the value:

* **Role** — `self`, `direct` (a peer we exchange packets with) or
  `indirect` (a node only ever mentioned by someone else).
* **Link kind** — `direct` (touches this node, so observed first-hand),
  `mutual` (both ends claim it) or `observed` (one end only). A gossip
  packet carries the sender's own peer list, so a link only one end reports
  is a link one end cannot see. Telling that apart from an agreed one is
  what makes a half-open cluster visible instead of looking healthy.

`Components` groups nodes reachable through known links. More than one
group is a partition: each half converges internally and diverges from the
other, and nothing in the KV protocol reports that. Placement is
deterministic — self in the middle, peers on the first shell, hearsay
further out, ordered by sorted address — so the drawing does not reshuffle
between refreshes.

The Android and desktop ports have had this since they were written. The Go
node, which is the one most likely to be running headless on a server,
could only list its peers; a list cannot show a partition.

## 13. Diagnostics

`pkg/discovery/diagnostics` turns the counters into the short list of
things actually wrong. Every rule is a claim about the protocol — "auth
failures mean a key mismatch", "one-way traffic is a firewall, not loss" —
and a claim like that is worth a test, which is why `Checks` is a pure
function of a `Snapshot` rather than something the engine does to itself.
`node.Diagnostics()` assembles the snapshot; the package never reaches into
a live node.

What it needed that the engine did not have:

* **Per-peer traffic.** A global counter cannot tell a quiet peer from an
  unreachable one. `metrics` now counts packets and bytes per address in
  both directions, plus per-address send errors and authentication
  rejections, and keeps the last send error whole — "12 send errors" is not
  actionable, "no route to 10.0.0.4:3137" is.
* **The source address.** `handlePacket` takes the address the transport
  saw, not just the body. A node whose advertised address differs from
  where its packets come from is a NAT or a wrong `-advertise`, and it is
  invisible unless unknown sources are recorded (`Node.Strangers`).
* **A key fingerprint.** Two nodes that cannot talk usually differ in the
  psk or the cluster name, and neither is printable. `Codec.KeyFingerprint`
  is comparable at a glance and gives nothing away.
* **What is not encrypted, or uses another key.** The codec remembers how each
  address was last heard, so the findings can count the nodes that still need
  `-allow-unencrypted` or `-psk-accept`, name the ones a strict node refuses, and
  say when a setting is no longer needed (§3.1).
* **Who is let in.** With administrators: members that wait for a decision, this node
  waiting for its own, peers that check nobody, packets that claimed to be from another
  member, and a member key that could not be read or saved (§3.3). Also keys here that
  no member signed, and updates refused for it (§3.4), and what write rules refused or bar,
  with the nodes that do not know rules (§3.5). And values that should be private and are not, prefixes an
  administrator has no key for, and nodes that do not encrypt (§3.9).
* **A refusal counter.** Every rule here reads a counter, so a counter that
  conflates two causes makes the matching rule unwritable. `KVRefused` is
  kept apart from `KVRejectedStale` (§5.6) precisely so there can be a rule
  about it: stale rejections are normal and alert on nothing, a refusal
  means this replica can never converge. It is the only finding here that
  no amount of waiting clears.
* **A clock on the transient findings.** A counter only climbs, so on its own
  it cannot say whether anything is wrong *now* — and most of what reaches
  these rules is weather. Wi-Fi power saving and roaming between access points
  make a datagram fail to leave the device; a peer evicted a moment before its
  last gossip landed sends one packet from an address that is no longer a peer.
  Keyed on the totals, both findings latched: a tablet replicating happily in a
  four-node cluster warned about failures minutes old and reported the
  rendezvous it had been told to use as an unknown source, while the Go and
  desktop nodes beside it called the same cluster healthy. A warning that
  cannot clear is one the reader learns to scroll past, which costs the real
  ones their only chance of being read. So the last send error carries a
  timestamp and drops to informational once it is older than
  `SendErrorRecentWindow`, and an unknown source leaves the list after
  `StrangerQuietWindow` of silence. Neither hides anything a misconfiguration
  would do, because a misconfigured node keeps failing and keeps talking — it
  stays. The totals remain on the traffic counters, which is where a number
  that only climbs belongs.
* **A rendezvous is not a stranger.** The source-address rule above asks
  whether a packet came from an address that is a peer; the rendezvous service
  answers with a roster and is *by design* never a peer, so it matched. It only
  showed when the roster came back by datagram — the fallback taken whenever
  the stream exchange cannot be made, which on a phone is most joins — which is
  why the Go and desktop nodes looked clean and the tablet beside them did not. A roster is
  recorded against the address it actually arrived from rather than matched
  against the configured seed string, so a seed written as a hostname, whose
  packets arrive from a resolved IP, is covered too.
* **A timing, not a total.** Every other input here is a counter, and a
  counter cannot express the failure measured on a tablet: a node whose
  gossip loop runs so far behind that its peers evict it while it is doing
  all the right work. `metrics.Histogram` times the gossip round and, more
  usefully, how late each tick fired against when it was *due* — a ticker
  drops ticks rather than queueing them, so comparing consecutive arrivals
  hides exactly the overrun this exists to catch. The rule compares the
  worst lateness against `-evict` and says which is which: past half the
  budget is a warning, past the whole of it is the reason the peer list
  keeps emptying for no visible cause.
* **The address the cluster actually sees.** A node bound to a wildcard knows
  every address its machine has and not which one its packets leave by, so
  until now the rule for a wrong `-advertise` was a loopback heuristic: it
  could say an address looked wrong and never which one was right. The
  rendezvous service is the one component that sees the truth — it had the
  source address all along and used it only to pick a reply path — so the
  roster now carries it back as `SeenAt`. The rule compares *hosts*: a
  datagram arrives from the node's own bound socket, but a stream is dialled
  from an ephemeral port, and warning about a port the node never claimed
  would be worse than silence. A hostname that resolves to the observed
  address is not a mismatch either. When this fires it outranks both
  heuristics, and it names the flag value to use. `-advertise auto` adopts it
  outright, before the node is built — `cfg.AdvertiseAddr` is read without a
  lock by every loop and is the node's identity in its own peer table, so it
  has to be settled while nothing is running.

  All three rendezvous services report it, and all three nodes consume it.
  This shipped in the Go service alone, and nothing failed: both ports ignore
  an unknown field and keep talking, so every suite stayed green while a node
  that joined through the phone or the desktop silently fell back to the
  loopback guess and `-advertise auto` against one resolved to the *wildcard*
  — an address no peer can dial, published to the whole cluster. A field only
  one implementation writes is a protocol fork nothing else can see, which is
  why `docs.test.js` now holds the three services and the three rules together
  rather than leaving it to the suites, none of which can observe a port that
  merely says less.
* **Whether discovery is on.** "No peers and no seeds" is sound advice to a
  node that has none and useless to one running `-mdns`, which has taken
  that advice and found nothing. The two have different causes — no other
  node, a `-cluster`/`-psk` mismatch, or a network that does not carry
  multicast — so the snapshot carries `MDNS` and the rule says the right
  one.

Findings are available three ways: `GET /diagnostics` (JSON, or
`?format=text` for something pasteable), `D` in the TUI, and
`rezoagwe-discovery -doctor`, which starts a node, waits out two heartbeats
and prints the report. The waiting matters: a node seconds old has not
failed to do anything yet, and flagging it turns the first moments of every
start into a red screen.

## 14. Consistency checking

Anti-entropy repairs divergence but never reports it, so a cluster can sit
split for as long as nobody looks. `KindFingerprint` /
`KindFingerprintReply` (§3.2) is the looking.

A peer that *refuses* what it is sent is the other half, and it is now
reported at the node that refuses rather than only inferred from here: see
§5.6.

A reply summarises the whole store as 16 bucket digests. A key's bucket
comes from the hash of its **name alone**; what is folded into that bucket
is the hash of the whole entry (key, version, deleted, and a hash of the
value). Both halves are load-bearing:

* Bucketing on the name keeps a key in one bucket however its value
  changes, so a differing bucket names a stable region of the keyspace —
  the only thing that makes "they differ in bucket 7" more useful than
  "they differ". Bucketing on the whole entry, as the first implementation
  did, relocates a key on every write: one stale value then lights up two
  buckets and neither corresponds to anything you could go and inspect.
* Folding with XOR keeps a bucket independent of the order entries arrived
  in. Two converged replicas that took the same writes by different routes
  must produce identical buckets or the check is worthless.

Tombstones are included: two replicas that disagree about whether a key is
deleted have diverged just as much as two that disagree about its value.

The **value** is included for the same reason, and it was not always. A
digest over the version alone assumes that equal versions imply equal
values, which holds only while every node has its own id — and two nodes
started from a copied state file do not. Their writes to one key are
stamped with the same counter *and* the same id, so neither is newer,
neither replica ever accepts the other, and the two stay split for good:
the one divergence anti-entropy cannot repair. Measured on a six-node
cluster before this was fixed: 45 seconds of anti-entropy, both sides still
holding different values, and the check reporting `converged: true` with
every peer agreeing. The folded value is `sha256(value)`, and it is **empty
for a tombstone**, because `Apply` stores whatever value rides along with a
remote delete and nothing on the wire guarantees that field is cleared;
what a tombstone means is carried by `deleted`. Two nodes sharing an
identity are also reported directly — see §14.1.

The digests are byte-for-byte identical across the Go, Kotlin and
JavaScript stores, pinned by the same fixed vectors in all three suites
(`TestFingerprintMatchesThePublishedVectors`, `the store fingerprint
matches the Go vectors byte for byte` in both ports) — an implementation
that folded differently would report two converged replicas as divergent,
which is the loudest possible false alarm from the one feature whose entire
job is to be believed.

Because they are a protocol constant, changing what is folded is a breaking
change for *reporting*: a node on the old fold and one on the new disagree
on every bucket and each reports the other as divergent, while replication
itself carries on correctly. Observed during the upgrade that added the
value to the fold — a tablet still on the previous build reported
`agrees: false` against every rebuilt node until it was upgraded. Roll the
fold out to every node before trusting a report that spans them.

`Node.CheckConsistency` asks every peer in parallel and compares. It goes
over **streams, not datagrams**: a dropped answer would read as a peer that
disagrees, which is exactly the wrong conclusion to draw from packet loss.
A peer that does not answer is reported as unreachable and counted
separately — a silent peer says nothing about whether it agrees.

A bucket localises a disagreement to a sixteenth of the keyspace, which on
a store of a few hundred keys is still a list to read by hand. So a peer
that disagrees is asked a second time, with `Fingerprint.buckets` naming
the buckets that differed, and answers with the `(key, version, value hash)`
triples it holds in them. Diffing those against the local ones turns
"bucket 7" into the key, both versions, and which side holds a tombstone —
including the keys only the peer has, which a walk over the local store
cannot find and which are the ones that mean a write never arrived. A key
both sides hold at the *identical* version but with different values is
reported too, flagged `same_version`: it is the only difference in the
report that replication will never repair on its own, and it always means
two nodes are writing under one id. (Two states of one counter or set are the
exception: they merge, so they are listed as a difference but not flagged.) A
peer too old to send a value hash
sends an empty one, which reads as "cannot compare" rather than as a
difference.

The second round is skipped for peers that agree, bounded to the buckets
that differed, and capped at 50 named keys per peer: a report is something
a person reads, and two replicas sharing nothing would otherwise print the
whole keyspace. A peer too old to understand `buckets` answers with no
entries and the report falls back to the bucket indices — worse than a key
name, much better than an error.

`GET /consistency` answers `200` when every peer that replied agreed and
`409` when any did not, so a script can branch on the status alone. `v` in
the TUI runs the same check off the event loop, since dialling an
unreachable peer must never freeze the terminal.

All three implementations answer, over the stream path and the datagram
one, and all three initiate: `Node.CheckConsistency` in Go,
`checkConsistency()` in the Kotlin and JavaScript engines. Their bucket
digests are pinned to each other by fixed vectors in all three suites, and
the pairing was exercised on hardware — a Kotlin fold and a Go fold agreeing
byte for byte across a Wi-Fi LAN.

### 14.1 Two nodes under one identity

A node id is generated once and persisted. Every version is stamped with
it, so the id is what makes two writers' versions comparable — and copying
a state file, cloning an image or restoring a backup produces two nodes
that are *not* comparable while looking as though they are. The damage is
described in §14; this is the detection, and it is cheap enough that all
three ports do it in `SetNodeID` / `setNodeId` as ids are learned from
gossip and heartbeats.

Two signals, because they have different false-positive profiles:

* **A peer announcing this node's own id.** Unambiguous — no address
  change explains it, and a node never hears its own id from anyone else.
  Reported as an error naming the peer.
* **One id claimed by two addresses.** Ambiguous on its own, because a
  node that changes address rebinds its id legitimately. The discriminator
  is *how often*: a move rebinds once and stays, while two live nodes
  rebind on every heartbeat either one sends. The binding counts flips and
  the rule fires at three. Measured on a live cluster, the twins reached 58
  flips while a genuine move stays at 1.

Neither is a security boundary — without administrators (§3.3) any member can claim
any id — and neither repairs anything. They exist because the failure is
otherwise silent, permanent, and invisible to the one tool built to find
it. The remedy is in the message: stop one node and delete its state file
so it starts with a fresh identity.

### 14.2 Repair, the cure the check never had

Everything above diagnoses. For a long time nothing could act: the check named
the keys replicas disagreed on and stopped, and the only remedy was a manual
delete and rewrite, key by key.

`POST /repair` — `rezoagwectl repair` — makes this node's copy of the named
keys authoritative. Each key is re-stamped with a fresh version from this
node's Lamport clock and replicated, so last-write-wins carries it everywhere.
A live value is rewritten as itself, expiry included; a tombstone is rewritten
as a fresh tombstone, because a disagreement over whether a key was deleted is
one worth repairing. The source of the rewrite is the replication view
(`UpdatesFor`) rather than the read view, which is the only one that contains
tombstones at all.

Two keys are named in the design rather than inferred:

* **A key this node does not hold is reported, not deleted everywhere.**
  Deleting it would be a destructive guess about which replica was right.
* **The keys must be named, or derived explicitly.** `?divergent=true` runs
  the consistency check and repairs what it names, which means "make my copy
  win wherever we disagree". That is the right move on the replica an operator
  trusts and a way to overwrite a whole cluster with stale data on any other,
  so it is a separate request and never the default.

It is deliberately an operator action and not something anti-entropy does on
its own. Nothing in the protocol can tell which replica was right — both hold
the same version, which is what made the divergence unrepairable in the first
place. That is a judgement about the data, and it needs a person.

The end-to-end suite runs it against the twins of §14.1: two processes started
from copies of one state file, split on a key at the identical version, which
the suite first asserts no amount of anti-entropy resolves.

### 14.3 Digest negotiation and persistence diagnostics

All three ports understand an optional `digest_version: 2` fingerprint request.
Replies advertise `digest-v2`, `empty-value-hash`, and `expiry-metadata` capabilities.
A v2 reply sets `digest_version: 2`; requests without it retain the legacy bucket
algorithm, so old checkers can continue to read upgraded nodes.

Version 2 folds the existing entry summary plus NUL and the decimal absolute
expiry into each bucket. Named entries carry `expires_at`. The version itself
makes an empty value hash meaningful, distinct from an old peer that never
supplied hashes. Same-version empty/nonempty and expiry-only differences are
therefore named and repairable. Tombstone value bytes remain irrelevant.

New checkers request v2. An old peer that cannot answer v2 is **unsupported**,
not evidence of agreement. Reports expose the peer's `digest_version`,
`capabilities`, `comparable`, and error; the report includes `unsupported` and
`complete`. Desktop, Android, and the Go TUI show comparison-unavailable errors.
An unsupported peer prevents a verified-complete report. Ordinary replication
is unaffected, and no global wire-frame version was changed.

Persistence diagnostics expose enabled/pending state, save errors, last success,
recovery-file paths and durability status. Corrupt snapshots are retained under
`.corrupt-*` names before a fresh state is written. Complete corrupt journal
records or a missing checkpoint block saving. Profile replacement refuses to
abandon unsaved state after a persistence failure.

`testdata/boundaries.json` pins cross-language UTF-8 ordering, version counters,
expiry-aware digests and encoder byte lengths. `testdata/vectors.json` pins the
store's behaviour (§7). `testdata/journal.json` checks
recovery of Go/Electron journal records in all three ports. These fixtures do
not establish physical power-loss guarantees.

See the [operating manual](MANUAL.md#14-persistence-watches-and-restore) for
journal modes, watch cursors, paging, repair limits and guarded restore, and
[the roadmap](ROADMAP.md) for unfinished capabilities.

---

### 14.4 Reading a damaged state

`model.InspectState` and `model.RecoverState` (`rezoagwectl inspect`, `recover`)
read the files of a stopped node without starting it. Starting is not harmless: a
node cuts off an unfinished last record, renames a state file it cannot read, and
converts between formats. These two write to nothing they read.

What survives depends on the format:

| Format | Damage shows as | What is read |
|---|---|---|
| state file | JSON that breaks; there is no checksum | the entries before the break |
| journal | a checksum per record | every other record; a delta holds whole entries, so later ones are still right |
| disk log | a checksum per record, and a gap in segment numbers | every other record; the next one is found by searching, as the damaged length cannot be trusted |

Encrypted files need their key, and what is recovered from them is encrypted again
(§4.5). An encrypted state file is sealed as a whole, so damage anywhere in it loses
all of it; journals and disk logs lose only the damaged record.

A key in a lost record is as an older record has it, or missing. A journal without
its state file yields only the keys changed since that file was written, and the
report says so rather than pass it off as a store.

The report names what a node would do with the files: `loads`, `repairs` (in the
last disk segment, damage that looks like a write cut short; see §4.4), `set-aside`
or `blocked`.

Recovery writes a new state file, never over an existing one, with the same
identity. No `.writer` file vouches for it, so a node started from it makes a fresh
start (§5.12) and cannot repeat a version the original had issued.

### 14.5 Restore jobs

Applying a preview is a sequence of guarded local writes, one per key. A job runs
that sequence in the background, for a preview of any size, in all three
implementations. The rules are the same as for a single repair:

* A key is written only if it still reads **exactly** as in the preview — value,
  version, expiry, type, or absence. Otherwise it is reported as `changed`.
* Versions start above every clock a reachable peer reported when the job began.
  A peer claiming the protocol's maximum clock is ignored, as in a repair.
* Writes are paced, 50 keys and then 10 ms, so that a large restore does not overrun
  the peers' socket buffers.

A job is `running` (`preparing`, `writing`, then `comparing`), `done` or `cancelled`;
the apps also have `failed`, for an error between keys. **Cancelling** takes effect
between keys and promises no rollback: written keys stay, the rest are
`not-attempted`, and a new preview of the same file offers exactly those. Once a job
is comparing, everything is written and cancelling changes nothing.

`applied` says every selected key was written **here**; `converged` says every peer
was reached afterwards and agrees. They are separate because either can hold
without the other.

One job runs at a time. A job belongs to the node and profile whose preview it came
from, and previews expire after ten minutes. Stopping the node cancels a Go or
Android job before the state is saved. The apps refuse new settings while one runs.
Jobs are kept in memory only: a restart forgets them, and a new preview shows what is
left.

Results, saved ones included, name keys, statuses, versions and reasons, but **no
values**. A preview does hold values.

## 15. Command-line reference

Every flag all three binaries accept. The README shows the ones a first run needs;
this is the whole surface, because a flag documented nowhere is a flag nobody
finds — `-timeout` and `-version` existed for several releases with no mention
in any document, and a test now fails if that happens again (§7).

### `rezoagwe-discovery`

| Flag                | Default              | What it does                                            |
|---------------------|----------------------|---------------------------------------------------------|
| `-bootstrap`        | `:9999`              | rendezvous address, or a comma-separated list of seeds  |
| `-node`             | `:3137`              | address the sockets bind                                |
| `-advertise`        | `-node`              | address peers are told to use — set this on a LAN (§13); `auto` asks a seed where it sees this node from (§13) |
| `-nick`             | `anon`               | chat nickname                                           |
| `-data`             | `<config dir>/rezoagwe/profiles/<cluster hash>/<node>.json` | state file; `-` disables persistence     |
| `-psk`              | none                 | pre-shared key encrypting every packet (§3.1)           |
| `-psk-file`         | `$REZOAGWE_PSK`      | read `-psk` from this file, so that the process list does not show it (§4.5) |
| `-psk-accept`       | none                 | a further key to accept, never used to send; may be repeated. For changing the key (§3.1) |
| `-psk-accept-file`  | `$REZOAGWE_PSK_ACCEPT` | read a `-psk-accept` from this file; may be repeated  |
| `-storage-key-file` | `$REZOAGWE_STORAGE_KEY` | encrypt what is stored with the key in this file (§4.5) |
| `-storage-key-old-file` | `$REZOAGWE_STORAGE_KEY_OLD` | the key stored data was encrypted with before; without a new one it is decrypted |
| `-allow-unencrypted` | `false`             | also work with nodes from before encryption, during an upgrade (§3.1) |
| `-join`             | none                 | join the cluster of this invitation code the first time; later starts need no more than `-cluster` (§3.6) |
| `-join-file`        | `$REZOAGWE_JOIN`     | read the code from this file                            |
| `-admin`            | none                 | member id of an administrator, or `self`; repeated or comma separated, the same on every node. Only members they approve are talked to (§3.3). Excludes `-allow-unencrypted` |
| `-cluster`          | `rezoagwe`           | cluster name; nodes only talk to their own              |
| `-http`             | off                  | serve the HTTP gateway here, e.g. `:8080` (§8)          |
| `-http-token`       | none                 | require this bearer token on **every** gateway route    |
| `-http-token-file`  | `$REZOAGWE_HTTP_TOKEN` | read `-http-token` from this file                    |
| `-http-tls-cert`    | none                 | serve the gateway over TLS with this certificate; `auto` makes one (§8.3) |
| `-http-tls-key`     | none                 | private key for `-http-tls-cert`                        |
| `-http-readonly`    | `false`              | refuse every mutating gateway request                   |
| `-web`              | `false`              | serve the web page at `/ui/`; needs `-http` and a token (§8.2) |
| `-chat-history`     | `5000`               | lines of chat to keep, at most 100000; `0` keeps only the recent 500 (§4.4) |
| `-max-value-bytes`  | `0` (unbounded)      | refuse values longer than this, from a peer or a writer |
| `-max-keys`         | `0` (unbounded)      | refuse writes that would exceed this many live keys     |
| `-repair-rate`      | `0` (unbounded)      | most bytes a second anti-entropy may send, all peers together (§5.14) |
| `-durability` | `snapshot` | persistence mode: snapshot, journal, journal-sync, disk, or disk-sync (§4.4) |
| `-tombstone-ttl`    | `0` (GC off)         | reclaim tombstones older than this (§5.5)               |
| `-hooks`            | none                 | run commands or call web addresses when keys change, as this JSON file says (§16.2) |
| `-mdns`             | `false`              | find peers on the LAN with no seeds configured (§17)    |
| `-snapshot-dir`     | off                  | write periodic store exports here (§18)                 |
| `-snapshot-interval`| `1h`                 | how often to write a snapshot                           |
| `-snapshot-keep`    | `24`                 | how many snapshots to retain; older ones are removed    |
| `-doctor`           | `false`              | join, wait out two heartbeats, print diagnostics, exit  |
| `-headless`         | `false`              | run without the TUI; pair with `-http` to drive it      |
| `-debug`            | `false`              | debug logging — needs `-logfile`                        |
| `-logfile`          | none                 | write logs here instead of discarding them              |
| `-version`          | `false`              | print the version and exit                              |

### `rezoagwe-bootstrap`

| Flag         | Default                                        | What it does                                       |
|--------------|------------------------------------------------|----------------------------------------------------|
| `-port`      | `9999`                                         | listen port, UDP and TCP                           |
| `-timeout`   | `30s`                                          | drop a node that has not registered within this    |
| `-data`      | `<config dir>/rezoagwe/bootstrap-<port>.json`  | roster file; `-` disables persistence              |
| `-psk`       | none                                           | pre-shared key; must match the nodes               |
| `-psk-file`  | `$REZOAGWE_PSK`                                | read `-psk` from this file                         |
| `-psk-accept` | none                                          | a further key to accept, as for a node; may be repeated |
| `-psk-accept-file` | `$REZOAGWE_PSK_ACCEPT`                   | read a `-psk-accept` from this file; may be repeated |
| `-storage-key-file` | `$REZOAGWE_STORAGE_KEY`                 | encrypt the roster with the key in this file (§4.5) |
| `-storage-key-old-file` | `$REZOAGWE_STORAGE_KEY_OLD`         | the key it was encrypted with before               |
| `-allow-unencrypted` | `false`                                | also answer nodes from before encryption           |
| `-admin`     | none                                           | member id of an administrator; may be repeated. Only members they approve get the list of nodes (§3.8) |
| `-join`      | none                                           | join with the code of an invitation for a rendezvous the first time; later starts need no more than `-cluster` |
| `-join-file` | `$REZOAGWE_JOIN`                               | read the code from this file                       |
| `-cluster`   | `rezoagwe`                                     | cluster name; must match the nodes                 |
| `-headless`  | `false`                                        | run without the TUI                                |
| `-debug`     | `false`                                        | debug logging — needs `-logfile`                   |
| `-logfile`   | none                                           | write logs here instead of discarding them         |
| `-version`   | `false`                                        | print the version and exit                         |

`-timeout` is how long the roster keeps a node that has stopped registering;
the sweep that applies it runs every `-timeout`/2. Nodes REGISTER on their own
heartbeat (5 s, §4.2) rather than at a rate derived from this, so the default
30 s tolerates several lost REGISTERs before a live node is dropped. Lowering it
below the heartbeat evicts every node in the cluster on a regular cycle.

`-psk` and `-cluster` have to agree on every process in a cluster, bootstrap
included — they are both folded into the framing key (§3.1), so a mismatch is
not a rejected login but a packet that never opens. `-doctor` prints
the key fingerprint precisely so the two ends can be compared without either
printing the key.

### `rezoagwectl`

The client speaks HTTP to a node's gateway (§8), not the wire protocol, so it
takes none of the cluster flags above: no `-psk`, no `-cluster`, no port to
bind. It joins nothing, which is the point — every other front end here looks
at a cluster by becoming a member of it.

| Flag         | Default                          | What it does                                               |
|--------------|----------------------------------|------------------------------------------------------------|
| `-server`    | `http://127.0.0.1:8080`          | gateway address; `$REZOAGWE_SERVER` overrides the default   |
| `-token`     | `$REZOAGWE_TOKEN`                | bearer token, for a gateway started with `-http-token`      |
| `-tls-pin`   | `$REZOAGWE_TLS_PIN`              | trust exactly the gateway with this key, which a node with `-http-tls-cert auto` prints (§8.3) |
| `-ttl`       | `0` (never expires)              | expiry for `put`, e.g. `60s` (§5.2)                         |
| `-if-match`  | none                             | make `put`/`del` a compare-and-swap; `*` means "only if absent" (§5.3) |
| `-durable` | `false` | require an fsync acknowledgement for put |
| `-delete-missing` | `false` | include local-only keys as restore deletions |
| `-cross-cluster` | `false` | allow a restore preview from a different cluster |
| `-confirm`   | none                             | with a write or `confirm`: wait until this many other nodes, or `all`, have saved it; with `-durable`, only synced copies count (§5.15) |
| `-confirm-timeout` | `5s`                       | how long they get, at most `1m`                             |
| `-file`      | none                             | with `put`: store this file; with `get`: write the value to it |
| `-large`     | `false`                          | with `put -file`: allow 8 MiB or more; every node keeps a copy |
| `-contains`  | none                             | with `list`: only keys that contain this                    |
| `-search`    | none                             | with `chat`: only lines whose text or nickname contains this |
| `-before`    | none                             | with `chat`: lines older than this cursor, which the page before printed |
| `-seed`      | `false`                          | with `import`: make the file win over what the cluster holds |
| `-preview` | `false` | with repair or restore: preview without mutation |
| `-apply-plan` | empty | apply saved preview JSON, skipping concurrent changes |
| `-plan` | empty | fetch a stable preview page, or apply selected restore keys |
| `-all` | `false` | with `restore -plan`: restore every difference, as a job (§14.5) |
| `-detach` | `false` | with `restore -plan`: start the job and return at once |
| `-jobs` | `false` | with `restore`: list the node's recent jobs |
| `-job` | empty | with `restore`: show a job and a page of its results |
| `-status` | empty | with `-job`: only results with this status |
| `-cancel` | `false` | with `-job`: stop it before its next key |
| `-results` | empty | with `-job`: save every per-key result to this file |
| `-offset` | `0` | repair/restore preview or job result page offset |
| `-limit` | `100` | repair/restore preview or job result page size, maximum 500 |
| `-divergent` | `false`                          | with `repair`: take the keys from this node's check (§14.2) |
| `-reconnect` | `false`                          | with `watch`: carry on after a disconnect (§5.13)           |
| `-records`   | `false`                          | with `inspect`: list every intact record (§14.4)            |
| `-password-file` | `$REZOAGWE_EXPORT_PASSWORD`  | with `export`: encrypt the file with this password; with `import` and `restore -preview`: open one that is (§4.5) |
| `-storage-key-file` | `$REZOAGWE_STORAGE_KEY`  | with `inspect` and `recover`: the key of an encrypted state (§4.5) |
| `-read-only` | `false`                          | with `approve` and `invite`: the member may read and chat, not write (§3.3) |
| `-rendezvous` | `false`                         | with `invite`: it is for a `rezoagwe-bootstrap` (§3.8)      |
| `-valid`     | `24h`                            | with `invite`: how long the code can be used, at most `720h` |
| `-address`   | what the node advertises         | with `invite`: where the new device reaches this node; several with commas |
| `-change-key` | `false`                         | with `remove`: change the pre-shared key as well (§3.7)     |
| `-json`      | `false`                          | machine-readable output where there is a choice             |
| `-timeout`   | `30s`                            | per-request timeout                                         |

Flags may come before or after the verb, so `rezoagwectl put k v -ttl 60s` and
`rezoagwectl -ttl 60s put k v` are the same command — a client driven from a
shell script gets this wrong otherwise, and silently, because `flag` stops at
the first positional argument.

Exit codes carry the result so a script need not parse the output: `0` ok,
`1` error, `2` no such key, `3` version mismatch (a refused compare-and-swap),
`4` replicas disagree (from `check`), or a restore left keys unwritten or replicas
not in agreement, `5` a damaged or incomplete state (from `inspect` and
`recover`), `6` written here but not confirmed by as many nodes as asked for.
`incr <key> [amount]`, `sadd <key> <element>`, `srem <key> <element>`, `hset <key>
<field> [value]` and `hdel <key> <field>` change counters, sets and maps and print what they
left. A cron job can branch on `rezoagwectl
check` without reading the report.

---

## 16. Watch

`GET /kv?watch=1` streams every mutation as server-sent events. `?prefix=`
scopes it. Without `Last-Event-ID`, the stream opens with a `snapshot`, then
sends `kv` events. A valid cursor replays retained events followed by `ready`.
Cursors are bound to the node and prefix, and history is limited to 2,048 events and
approximately 8 MiB. An invalid or expired cursor returns HTTP 409
`resnapshot_required`. An overflowing live subscription receives `dropped`,
then `resnapshot`, and closes; the client must replace its baseline.

Three decisions carry the whole design.

**The events come from the store, not from the call sites.** `KVStore` raises
them through `SetOnMutate`, which is reached by local writes, by updates merged
from peers and by TTL expiry — everything in `kvstore.go` that changes an
entry. A watch assembled by remembering to publish at each of the six mutation
sites is a watch that is complete until somebody adds a seventh. Expiry matters
most here: it replicates nothing, because every replica applies it
independently, so a subscriber watching messages rather than mutations would
never learn a key had gone.

Tombstone GC deliberately raises nothing. It reclaims a key that has already
been invisible for the whole configured age, so an event for it would tell a
subscriber a key was "deleted" long after the delete it is still holding.

**The subscription opens before the baseline is read.** A write that lands
between the two is delivered rather than lost. That can re-send an entry the
snapshot already carried, and every event names its version, so a client
discards the duplicate with a comparison it has to make anyway. The other
order drops the write silently — which is the bug this route exists to stop
people writing by hand against a poll.

**A slow subscriber loses events and is told so.** The queue is bounded and
publishing happens on whichever goroutine performed the mutation, which is a
replication path: a watch that could block would let one stalled HTTP client
stop a node converging. Overruns are counted per subscriber, raised on the
stream as a `dropped` event, followed by `resnapshot` and closure, and exported as
`rezoagwe_watch_dropped_total`. Reconnect using `Last-Event-ID` while its bounded
history is retained; HTTP 409 `resnapshot_required` means a fresh baseline is needed.
A watch with a silent hole in it is worse than no watch, because it is trusted.

`rezoagwe_watchers` is the open subscription count, which is what makes one
leaked by a client visible before it is a memory problem.

### 16.1 After a restart

A node that is stopped cleanly writes its recent events to `<state file>.events`, readable by the
owner only and encrypted with the storage key if there is one. The next start reads that file, removes
it, and goes on with the same cursors if the store holds exactly what it held then. So a
watcher that reconnects misses nothing. After a crash there is no file, and after a restore from an
older copy it does not match: cursors are then answered `409`, as ever. A replay
that might have a hole in it is never given for a whole one.

### 16.2 Hooks

`-hooks <file>` has the node run a command or call a web address when keys change:

```json
[{"name": "reload", "prefix": "config/", "run": ["systemctl", "reload", "nginx"]},
 {"name": "tell", "prefix": "orders/", "on": ["set"], "from": "others",
  "post": "https://example.org/changed", "headers": {"Authorization": "Bearer …"}, "timeout": "10s"}]
```

They come from the same place as watch events, so they see local writes, those of others, and expiry.
The file is read at the start, and a mistake in it keeps the node from starting. It cannot be changed over the
network: somebody who may write keys must not get to choose commands.

* **No shell** reads `run`. The value goes to standard input, and the rest into `REZOAGWE_HOOK`, `_KEY`, `_ACTION`
  (`set`, `delete`, `expire`), `_VERSION`, `_TYPE`, `_SOURCE`, `_NODE` and `_PRIVATE`. Other variables that start
  with `REZOAGWE_`, which can hold keys, are not passed on. `post` sends the same as JSON and follows no redirect,
  as the headers may hold a secret.
* **The latest state counts.** One run at a time per hook; changes of one key while it runs become one, with the value
  as it is then.
* **At least once.** A failure is tried five times, the wait doubling from one second. What was not
  done when the node stopped is done after the next start. After a crash the node cannot know what was missed: a hook with
  `"catch_up": true` then runs for every key there is, others go on from there.
* A private value this node cannot read comes empty, with `REZOAGWE_PRIVATE=locked`.

`GET /hooks` and `rezoagwectl hooks` say how they are doing, and a hook that fails is in the activity feed.

---

## 17. LAN discovery

`-mdns` advertises the node over multicast DNS as `_rezoagwe._udp.local.` and
adopts the peers that answer in the same cluster. Seeds are the setup step most
likely to defeat a new user, and on one LAN the network can answer the question
the seed exists to answer.

`pkg/discovery/mdns` implements the protocol rather than importing it: what
this needs is one service type, four record types and no caching, while every
mDNS library carries a resolver, a cache and conflict resolution. Name
compression is decoded but never written — a receiver must accept the
uncompressed form, and a pointer that goes forward or points at itself is
refused, because a parser that trusts them loops forever on one datagram from
anywhere on the network.

Two rules keep it honest.

**Only instances under our own service type are collected.** A LAN carries mDNS
for printers, phones and media players. Taking any SRV record that arrived put
a stranger's address into the peer table — observed on a real network, where a
phone advertising a nearby-presence service was collected as a rezoagwe node.
A record without a `cluster=` TXT is not a match either: every rezoagwe node
publishes one, and treating "unknown" as "probably ours" is the same bug.

**`-mdns` resolves a wildcard `-advertise`.** A node that will publish a real
address to the LAN must tell its peers the same one, or it is known by two
names and gossip hands it its own address back as a peer it does not recognise
— observed as a two-node cluster in which both nodes listed themselves. An
explicit `-advertise` is a decision and is left alone.

The cluster name in a published record is a hint, not an authentication: a node
that lies about it still has to produce a valid MAC before anything it says is
believed (§3.1). Filtering on it only avoids talking to nodes that would
certainly refuse us. Multicast does not cross subnets and is commonly blocked
on guest Wi-Fi, so a cluster spanning networks still needs a rendezvous — and
when discovery finds nobody, the diagnostics say that rather than recommending
the seed the operator has already decided against (§13).

---

## 18. Snapshots

`-snapshot-dir` writes a timestamped export on a timer and keeps the newest
`-snapshot-keep` of them; `POST /snapshot` takes one immediately. With a storage key
they are encrypted with it (§4.5): the node itself, or `-password-file` with that
key, opens them.

The state file and optional journal represent the current replica, not a backup.
Successful saves preserve accidental deletions and bad imports too. Use a
separate export for recovery; copying a live checkpoint alone omits WAL updates. `GET /export` existed, but
only as a pull — a node that lost its disk took whatever only it held with it
unless somebody had remembered to call it.

A snapshot is an export, so it carries versions: restoring one through
`POST /import` merges it under last-write-wins rather than forcing stale data
back over what the cluster has moved on to. `?mode=seed` is the other choice
and it wins. Each file is written beside its target and renamed, so a reader
never sees a half-written snapshot. Rotation only ever considers files matching
the `rezoagwe-<stamp>.json` form, so a directory shared with anything else
loses nothing; the stamp is fixed-width, so name order is time order and the
oldest is found without stat-ing anything.

A failed snapshot is logged and raised in the activity feed. A backup that
quietly stops happening is the one you find out about when you need it.

---

## 19. Why "rezoagwe"?

[Agwé](https://en.wikipedia.org/wiki/Agw%C3%A9) is the Haitian Vodou
lwa of the sea — a fitting name for a protocol whose packets drift
through the network with no guarantee of arrival. *Rezo* is Haitian
Creole for "network". The PoC is the small boat; production hardening
would be the larger ship.
