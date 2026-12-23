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
│   │   ├── typed.go                 counters and sets: parse, merge, render
│   │   └── codec.go                 framing, HMAC authentication, replay guard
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
│   │
│   ├── bootstrap/
│   │   ├── model/model.go           roster + persistence + stale eviction
│   │   ├── server/server.go         REGISTER/DISCOVER over datagrams and streams
│   │   ├── view/view.go             nodes list + status bar
│   │   └── controller/controller.go TUI over the server
│   │
│   └── discovery/
│       ├── model/kvstore.go         versioned store: LWW, typed merge, CAS, TTL, digest, GC
│       ├── model/tree.go            the comparison tree over hashed key names
│       ├── model/model.go           peers, nicks, ids, chat ring, identity
│       ├── model/persist.go         atomic, generation-guarded state file
│       ├── model/journal.go         journal / journal-sync delta records + checkpoints
│       ├── model/disklog.go         disk / disk-sync: values in an append-only log
│       ├── model/profiles.go        per-cluster state/identity profile paths
│       ├── node/node.go             engine lifecycle and loops
│       ├── node/handlers.go         packet dispatch
│       ├── node/antientropy.go      digest exchange and repair
│       ├── node/statesync.go        stream state sync + bootstrap handshake
│       ├── node/chat.go             chat, direct messages, slash commands
│       ├── node/chatseq.go          per-author sequencing and gap repair
│       ├── node/chatrelay.go        forwarding to peers the author could not reach
│       ├── node/watch.go            live subscriptions to store mutations
│       ├── node/snapshot.go         periodic exports with rotation
│       ├── node/mdnsjoin.go         LAN discovery wired into the peer table
│       ├── node/consistency.go      fingerprint exchange: are the replicas equal?
│       ├── node/repair.go           guarded repair: re-stamp and replicate named keys
│       ├── node/restore.go          restore preview + apply from a backup
│       ├── node/reflexive.go        the address the rendezvous saw us arrive from
│       ├── node/diagnose.go         assembles the diagnostics snapshot
│       ├── node/api.go              public operations (Set/CAS/Import/…)
│       ├── mdns/                    minimal multicast DNS / DNS-SD
│       ├── topology/topology.go     the cluster graph, from gossiped peer lists
│       ├── diagnostics/diagnostics.go  counters → causes, as pure rules
│       ├── httpapi/httpapi.go       REST gateway (token, TLS, read-only)
│       ├── view/view.go             keys / details / nodes / feed / input
│       └── controller/controller.go TUI glue implementing node.Events
│
├── android/                         Kotlin port: node + bootstrap + Compose UI
├── electron/                        JS port: node + bootstrap + desktop UI
├── e2e/                             containerised cluster + the suite that drives it
├── scripts/                         e2e.sh, render-chart.sh, shell helpers
├── testdata/                        cross-port fixtures: vectors.json, boundaries.json, journal.json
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

## 3. Wire protocol (v2)

One protocol, one framing, for every packet — node-to-node *and*
node-to-bootstrap. Wire v1 had bootstrap speaking raw protobuf on its own
unauthenticated path, which meant two codecs, two framings, and no way to
authenticate a REGISTER. Protobuf is gone; every body is JSON.

### 3.1 Frame

```
byte[0]      MessageKind
byte[1..8]   nonce
byte[9..16]  unix timestamp, big endian
byte[17..48] HMAC-SHA256 tag
byte[49..]   body (JSON)

tag = HMAC-SHA256(key, kind || nonce || timestamp || body)
key = HMAC-SHA256(psk, "rezoagwe/wire/v2" || 0x00 || cluster)
```

Every packet is authenticated: there is no unauthenticated path to keep
tested. With no `-psk` the key is derived from the cluster name alone,
which still keeps two clusters on one LAN apart but — the name being
public — provides no secrecy.

A frame is rejected, and counted, when the tag does not verify, when the
timestamp sits outside ±30 s, or when the nonce has been seen before. The
replay cache is pruned past twice the skew, since such a nonce can never
be accepted again on timestamp grounds anyway.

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

a hash *of* the framing key, never a prefix of it. Both matter, and they are
the same requirement seen twice. A prefix would be four bytes of live key
material on screen and on the clipboard, which is the opposite of what the
fingerprint is for; and the value has to be identical in all three ports, or
the one check whose entire job is to be believed tells two correctly
configured nodes that they disagree. The Android and desktop ports printed
`key[0..4]` while Go printed the digest, so a phone and a Go node sharing a
key reported a mismatch — found on hardware, and now pinned to the same fixed
vectors in all three suites.

### 3.2 Message kinds

| Kind | Name                 | Purpose                                          |
|------|----------------------|--------------------------------------------------|
| 0    | `KV`                 | versioned set / delete (LWW)                     |
| 1    | `Chat`               | chat broadcast                                   |
| 2    | `StateRequest`       | "send me your store"                             |
| 3    | `StateResponse`      | versioned entries + recent chat; typed values in a field of their own |
| 4    | `PeerGossip`         | "here are the peers I know"                      |
| 5    | `Hello`              | "hi, I am `addr`, id `uuid`" + chat position + store limits + `caps` |
| 6    | `Goodbye`            | "I am shutting down" (clean leave)               |
| 7    | `Digest`             | anti-entropy: what I hold for a key range        |
| 8    | `PullRequest`        | anti-entropy: "(re)send me these keys"           |
| 9    | `KVBatch`            | several updates in one packet (repair traffic)   |
| 10   | `DirectMessage`      | chat to one peer only                            |
| 11   | `Fingerprint`        | "summarise your whole store" (optionally `digest_version: 2`) |
| 12   | `FingerprintReply`   | bucket digests, and the keys in the buckets asked for |
| 13   | `ChatPull`           | "re-send these of your own chat lines"           |
| 14   | `ChatBacklog`        | the lines asked for, and the ones gone for good  |
| 15   | `Typed`              | counters and sets, in the body of a `KVBatch` (§5.10) |
| 16   | `Tree`               | anti-entropy: nodes and leaves of the comparison tree (§5.11) |
| 20   | `BootstrapRegister`  | "I exist at `addr`"                              |
| 21   | `BootstrapDiscover`  | "who is in the cluster?"                         |
| 22   | `BootstrapRoster`    | the roster, with nicknames, and where the asker was seen from |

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
4. **State sync**: ask up to three random peers for their stores, at the same
   time, and merge every answer. One peer's store carries that peer's gaps;
   what three hold between them carries far fewer. A peer that does not answer
   costs only its own timeout. Over a stream this is
   the whole store; the datagram fallback is bounded to what fits. The
   joiner *merges* by version rather than overwriting, so a local edit made
   before the reply arrives is not clobbered. Recent chat history rides
   along — minus direct messages, which are never handed to a joiner.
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
  cut off. Damage anywhere else blocks saving and keeps the files.
* Switching modes migrates in either direction on the next start. What is
  superseded is renamed (`.migrated-…`, `.retired-…`), never deleted.

Export, state sync and the consistency check still visit every entry, and an
export or a state sync still assembles the whole answer in memory.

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

Neither guard is a security boundary — the frame is authenticated, and §11
notes that one shared psk means any member can impersonate any other. They are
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

Three things this deliberately is not. It is not ordering: lines from
different authors are still interleaved by arrival. It is not a guarantee —
a line is recoverable only while the author still holds it in its ring, and
`ChatBacklog.Unavailable` is how a receiver finds out it never will be. And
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

### 5.9 What the wire cannot carry

Bodies are JSON, and every JSON encoder replaces a byte that is not valid
UTF-8 with `U+FFFD`. Silently: there is no error to notice.

A value of arbitrary bytes was therefore held intact by the node that wrote it
and mangled on every replica — at the **same version**. Anti-entropy compares
versions, finds them equal and is right to do nothing, which makes this the one
kind of divergence no repair path can reach. The consistency check does see it,
because the fingerprint folds a hash of the value (§14), and then has nothing
to offer. `Persister` marshals the same way, so a restart destroyed the last
intact copy. Measured: five bytes in, eleven bytes out.

A key is worse. It is mangled the same way and the result is a *different key*:
the entry exists under one name here and another everywhere else, and a later
delete tombstones only one of them.

So a write whose key or value is not valid UTF-8 is refused —
`ErrNotRepresentable`, `Refusal.NOT_REPRESENTABLE`, `REFUSAL.NOT_REPRESENTABLE`,
`422` at the gateway — for exactly the reason `ErrUnshippable` refuses a value
too large to replicate (§8.1): storing it, reporting success and leaving the
cluster permanently split is the alternative. The check runs on every path,
including deletes, because a delete carries a key; and on remote updates too,
although a JSON decoder cannot produce an invalid string, so that the invariant
belongs to the store rather than to whoever remembered to call it.

**All three implementations refuse it, and they have to.** A hardware round
with a Go node, an Android tablet and the desktop client found that only Go did:
a value holding an unpaired surrogate, written in the desktop client's own UI,
reached the Go node as `U+FFFD` and the Android node as `"?"`. Three
implementations, three different values, one version — which anti-entropy
compares and is right to call agreement.

What each language can express differs, so each port checks what it can hold. A
Go string is arbitrary bytes, so it tests `utf8.ValidString`. A Kotlin or
JavaScript string is UTF-16, where the only unrepresentable form is an unpaired
surrogate, so those test for one. The three agree on every string any of them
can hold, which is what the interop suite pins.

The desktop client had a second bug behind the first: `valueHash` hashed
`value` re-encoded as UTF-8, and that substitutes `U+FFFD` for an unpaired
surrogate. So a node holding one reported the hash of a value it did not hold,
and the consistency check — the one tool built to find divergence — called it
agreement with the peer that actually held `U+FFFD`. It now hashes the WTF-8
bytes, which are identical to UTF-8 for every well-formed string (so the three
ports stay pinned byte for byte) and differ only for the surrogate, which is the
truth about what it holds.

Chat crosses the wire the same way and the gateway refuses an invalid message
for the same reason. It is the only chat path that can carry arbitrary bytes:
every other front end feeds chat from a keyboard.

Nothing here refuses a value for looking unusual. Control characters, quotes,
newlines, combining marks and emoji are all valid UTF-8, all cross the wire
byte for byte, and all are tested doing so. What is refused is what cannot
arrive as it left.

The fix that would carry bytes rather than refuse them is an encoding tag on
`KVUpdate` (`"enc":"b64"`). That is a wire v3 bump across three
implementations and belongs with the AEAD work, not ahead of it.

### 5.10 Typed values

Last-write-wins discards one of two concurrent writes by design. For a count or
a collection that is the wrong answer, so an entry may carry a `type`, and its
replicas are then **merged** instead of compared:

* `counter` — each node keeps its own running totals of what it added and
  subtracted; the value is the sum. Concurrent increments all count.
* `set` — each add carries a mark unique to it, and a remove removes the marks
  it has seen. An add another node made at the same time survives the remove.

The state travels in `value` as JSON, in one canonical form, because replicas
compare hashes of it:

```
counter   [["node", added, removed], …]
set       [[["node", seen], …], [["element", [["node", mark], …]], …]]
```

Lists are sorted by code point and numbers are plain digits up to 2^53−1. A
receiver puts a state into that form itself, and refuses one that breaks the
rules before it can move the clock. An unknown type is refused the same way.

An entry also carries the **base** it was created over (`base_counter`,
`base_node`): the version of the tombstone it replaced, or zero. Two entries for
one key are ordered by, in turn:

1. epoch — a typed value's base, or an ordinary entry's version; newer wins;
2. type — ordinary, then counter, then set;
3. and if both are the same typed value, neither wins: they are joined, under
   the newer of the two versions.

Two total orders followed by a join, so replicas agree whatever order the
entries arrive in. The base is what makes a delete work: it outranks every state
created before it, and an increment that has seen the delete starts again from
zero, on top of it.

The rules that follow from this:

* A typed value never expires.
* A plain write over a live counter or set is refused (`409`), since it would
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

**What it costs.** A counter grows with the number of nodes that ever changed it,
and a set with its elements. A node that loses recent state — restarted from an
old state file, or a crash before a save — and then increments again reuses
numbers that other replicas have already counted, so those increments are lost.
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
  seconds, and two strangers run as containers on a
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
* The Android port carries the Go implementation's own vectors: a frame
  produced by the Go codec is decoded by the Kotlin one, and the derived
  keys are compared against fixed values. A live interop test (opt-in via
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

---

## 8. HTTP gateway

`-http :8080` exposes the store, which is what makes it scriptable — and
what makes a cluster testable end to end without a terminal.

The gateway is a full read/write control surface on a cluster that
authenticates every packet on the wire, so it has its own guards:
`-http-token` requires a bearer token on **every** route (there is no
exemption for `/health` or `/metrics` — an unauthenticated route is one
somebody eventually hangs something else off), `-http-tls-cert` and
`-http-tls-key` serve HTTPS, and `-http-readonly` refuses every mutating
method. Without a token, anything that can reach the port can rewrite the
whole cluster through `POST /import?mode=seed`, so the startup line (and the
TUI's details pane) says so out loud.

Browsers are refused outright. No client of the gateway is a web page, and a
page the user merely visits can reach `127.0.0.1`: a cross-origin `text/plain`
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
| `GET`    | `/kv`            | listing; `prefix` filters; `limit`/`offset` page; `preview=true` truncates paged values; `watch=1` opens SSE (§16) |
| `GET`    | `/kv/{key}`      | value as text; `ETag` carries the version          |
| `PUT`    | `/kv/{key}`      | body is the value; `If-Match` makes it a CAS (`*` or an empty value mean "must be absent"), `X-Rezoagwe-TTL` sets an expiry |
| `DELETE` | `/kv/{key}`      | `If-Match` supported                               |
| `POST`   | `/counter/{key}` | add `?by=` (default 1, may be negative) to a counter, creating it; answers the new total (§5.10) |
| `POST`   | `/set/{key}`     | `?op=add` or `?op=remove` the element in the body; answers the elements as a JSON array |
| `GET`    | `/history/{key}` | recorded versions with their writers               |
| `GET`    | `/peers`         | known peers                                        |
| `GET`    | `/chat`          | chat log; `POST` sends (slash commands included)   |
| `GET`    | `/activity`      | replication activity feed                          |
| `GET`    | `/export`        | whole store, versions included                     |
| `POST`   | `/import`        | merge by version; `?mode=seed` re-stamps as local, any other mode is a 400. Answers `applied`, `refused` and, when anything was, a `refusal` explaining the first |
| `GET`    | `/health`        | status                                             |
| `GET`    | `/metrics`       | Prometheus exposition, counters and gauges         |
| `GET`    | `/topology`      | the cluster graph (§12)                            |
| `GET`    | `/diagnostics`   | health findings; `?format=text` for a report (§13) |
| `GET`    | `/consistency`   | asks every peer what it holds; `409` if they differ (§14) |
| `POST`   | `/snapshot`      | write a snapshot now; `409` without `-snapshot-dir` (§18) |
| `POST`   | `/restore/preview` | preview a backup diff; explicit cross-cluster and delete-missing options |
| `POST`   | `/restore/apply` | apply selected keys from a guarded restore preview |
| `POST`   | `/repair/preview` | read-only repair page: source, values, versions, and continuation offset |
| `POST`   | `/repair/apply` | apply a preview with atomic local change guards and a post-repair consistency report |
| `POST`   | `/repair`        | make this node's copy of the named keys win everywhere; `?divergent=true` takes the keys from its own consistency check (§14.2) |

A write the store will not take is refused, not reported as a write. The
result of `Set` was discarded here once, so a value over `-max-value-bytes`,
and every key past `-max-keys`, came back `204` with an ETag of the zero
version: the client was told it had succeeded and had no way to learn
otherwise. The three cases need different answers, and now get them —
`413` for a value too large (for this node's limit, or for any node: see
below), `507` when the store is at its key limit, `412` for a
compare-and-swap that lost its race, and `422` for a key or value that cannot
cross the wire unchanged (§5.9). An operation on a key that holds another type,
a plain `PUT` over a counter or a set included, answers `409`; a counter at the
largest value the protocol carries answers `422`.

`GET /kv/{key}` answers a counter's total or a set's elements, and names the type
in `X-Rezoagwe-Type`; listings carry it as `type`.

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
frame, and a state sync builds that same frame. Accepting one means storing
it here, reporting success, and leaving it on one replica forever with
nothing able to repair it, so the write is refused instead.

It is measured as the value will be written, not as it sits in memory. A
byte that is not valid UTF-8 becomes `U+FFFD` — six bytes once escaped —
so a raw length check would wave a binary blob through to strand itself.
Each implementation measures against its own encoder, whose escape sets
differ; what they share is the byte ceiling. All three pin their counter to
their encoder for every ASCII byte and for thousands of random inputs,
because a size check that is merely close is a guess.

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
  restart rebuilds a node rather than an empty process.
* `MainActivity.kt` — starts that service whenever a role is wanted and not
  up. The service cannot restore itself after a force-stop or a reboot,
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
* `src/core/node-engine.js` — membership, replication, chat, anti-entropy and
  stream state sync, exposed to the UI as events rather than polling.
* `src/core/bootstrap-server.js` — the rendezvous role.
* `src/core/topology.js` — the cluster graph, derived from the peer lists gossip
  already carries, with the layout computed once so a report and a drawing
  cannot disagree about where a node sits.
* `src/core/diagnostics.js` — the same counters-to-causes rules as the Go
  package (§13), written as pure functions over a snapshot for the same reason,
  and `src/core/metrics.js` behind them.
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
| Data model       | An ordinary value is an LWW string, so concurrent writes to it lose data by design. Counters and sets merge (§5.10), but they cannot expire, there is no typed map or text, and a node restored from an old state file can lose its own later increments | More types; a fresh node id after a restore |
| Binary values    | A value that is not valid UTF-8 cannot cross a JSON wire intact, so all three implementations refuse it rather than mangle it (§5.9). Callers with bytes to store must encode them. A node that already holds one — from a state file written before the refusal — keeps it, and reports it honestly rather than silently | An encoding tag on `KVUpdate`, with the wire v3 bump |
| Liveness         | Heartbeat is best-effort; no quorum membership view                | Acked ping with a suspicion phase             |
| Security         | The frame is authenticated but the body is plaintext, and one psk means any member can impersonate any other | AEAD payloads; per-node keys |
| Bootstrap        | Seeds are static, and `-mdns` only covers one LAN: multicast does not cross subnets and is commonly blocked on guest Wi-Fi | A rendezvous reachable from every subnet, which is what bootstrap already is |
| State sync       | Pulls the whole store from up to three peers, so a joiner receives it up to three times | Compare trees first and pull only differences |
| Anti-entropy     | The tree has a fixed 4096 leaves, so past a few hundred thousand keys each differing leaf lists hundreds of entries. Peers without it still get the flat digest | A deeper tree, negotiated like this one |
| Persistence | Default snapshot mode coalesces writes and does not fsync. Optional journal-sync provides local durability after successful flush. Only the Go node's disk modes keep values out of memory, and keys stay in memory there too; the desktop and Android hold everything | Disk-backed storage in the ports, and measured load/power-loss validation; see [operating manual](MANUAL.md#14-persistence-watches-and-restore) |
| Store limits | Limits are advertised in Hello; mismatches are diagnosed and repair skips values known to exceed the receiver limit. Key-count limits can still prevent convergence | Default sizing policy and admission feedback for ordinary writes |
| Very large values | The protocol ceiling (§8.1) is what a frame can carry, not what a node can comfortably hold. Measured on a tablet: a store of ~100 MB delayed the gossip loop past the 15 s eviction window, so the phone flapped in and out of the cluster until the large keys were deleted. The diagnostics now name this — gossip lateness is timed and compared against the eviction threshold (§13) — but it is still a report after the fact, and `-max-value-bytes` is the lever and is off by default | A default value limit, and shedding gossip work when the loop is already behind |
| Desktop renderer | Keys use bounded previews, pagination and virtual rows; full values load on demand. Sorting still scans the in-memory keyspace | Indexed browsing and measured million-key performance |
| Tombstones       | GC is age-based and off by default                                 | Track cluster-wide acknowledgement            |
| Chat             | A dropped line is named and asked for (§5.7), but only the **author** can answer it, and only while the line is still in that node's ring — so a line lost while its author is away for longer than the ring is gone for good, and reported as such. Relaying (§5.8) closes the window where the author never knew a node existed, but only where gossip has already shown the asymmetry. No history beyond that ring, and no attachments | Persist chat beyond the ring; paged history |
| Watch | Cursors replay bounded process-local history; an expired cursor or node restart requires resnapshot (§16) | Persisted event history and automatic client reconnect policies |
| Android          | Runs on hardware; the battery cost of the 10 s gossip tick is still unmeasured. The foreground service is `dataSync`, which Android 15 caps at 6 h per 24 h: the service now stops cleanly (goodbyes sent) when the cap is reached instead of crashing, and has to be restarted from the app | Measure the battery cost over a night; move to a foreground-service type without the cap |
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

Neither is a security boundary — a shared PSK means any member can claim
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
| `-psk`              | none                 | pre-shared key authenticating every packet (§3.1)       |
| `-cluster`          | `rezoagwe`           | cluster name; nodes only talk to their own              |
| `-http`             | off                  | serve the HTTP gateway here, e.g. `:8080` (§8)          |
| `-http-token`       | none                 | require this bearer token on **every** gateway route    |
| `-http-tls-cert`    | none                 | serve the gateway over TLS with this certificate        |
| `-http-tls-key`     | none                 | private key for `-http-tls-cert`                        |
| `-http-readonly`    | `false`              | refuse every mutating gateway request                   |
| `-max-value-bytes`  | `0` (unbounded)      | refuse values longer than this, from a peer or a writer |
| `-max-keys`         | `0` (unbounded)      | refuse writes that would exceed this many live keys     |
| `-durability` | `snapshot` | persistence mode: snapshot, journal, journal-sync, disk, or disk-sync (§4.4) |
| `-tombstone-ttl`    | `0` (GC off)         | reclaim tombstones older than this (§5.5)               |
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
not a rejected login but a packet that never authenticates. `-doctor` prints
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
| `-ttl`       | `0` (never expires)              | expiry for `put`, e.g. `60s` (§5.2)                         |
| `-if-match`  | none                             | make `put`/`del` a compare-and-swap; `*` means "only if absent" (§5.3) |
| `-durable` | `false` | require an fsync acknowledgement for put |
| `-delete-missing` | `false` | include local-only keys as restore deletions |
| `-cross-cluster` | `false` | allow a restore preview from a different cluster |
| `-seed`      | `false`                          | with `import`: make the file win over what the cluster holds |
| `-preview` | `false` | with repair or restore: preview without mutation |
| `-apply-plan` | empty | apply saved preview JSON, skipping concurrent changes |
| `-plan` | empty | fetch a stable preview page, or apply selected restore keys |
| `-offset` | `0` | existing repair/restore preview page offset |
| `-limit` | `100` | repair/existing restore preview page size, maximum 500 |
| `-divergent` | `false`                          | with `repair`: take the keys from this node's check (§14.2) |
| `-json`      | `false`                          | machine-readable output where there is a choice             |
| `-timeout`   | `30s`                            | per-request timeout                                         |

Flags may come before or after the verb, so `rezoagwectl put k v -ttl 60s` and
`rezoagwectl -ttl 60s put k v` are the same command — a client driven from a
shell script gets this wrong otherwise, and silently, because `flag` stops at
the first positional argument.

Exit codes carry the result so a script need not parse the output: `0` ok,
`1` error, `2` no such key, `3` version mismatch (a refused compare-and-swap),
`4` replicas disagree (from `check`). `incr <key> [amount]`, `sadd <key>
<element>` and `srem <key> <element>` change counters and sets and print what they
left. A cron job can branch on `rezoagwectl
check` without reading the report.

---

## 16. Watch

`GET /kv?watch=1` streams every mutation as server-sent events. `?prefix=`
scopes it. Without `Last-Event-ID`, the stream opens with a `snapshot`, then
sends `kv` events. A valid cursor replays retained events followed by `ready`.
Cursors are process/prefix-bound and history is limited to 2,048 events and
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
`-snapshot-keep` of them; `POST /snapshot` takes one immediately.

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
