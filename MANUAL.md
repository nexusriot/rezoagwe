# Rezoagwe — a step-by-step manual

Everything here was run against **0.5.0** on a real LAN: two Go nodes and a Go
rendezvous on a laptop, the Electron desktop client beside them, and the Android
app on a tablet, all in one cluster. Where a step has a trap in it, the trap is
written down next to the step rather than left for you to find.

For *why* any of it works the way it does, see [DESIGN.md](DESIGN.md). This file
is only about using it.

---

## 0. The one-minute version

A rezoagwe cluster is a set of **nodes** that each hold a full copy of the same
key-value store and the same chat log. There is no leader and no server: every
node is a replica, and they reconcile continuously. One extra process, the
**rendezvous service**, exists only so nodes can find each other on first
contact — it never sees the data.

Three things have to match on every node or they will not talk at all:

| Must match | Why |
|---|---|
| **cluster name** | feeds the key every packet is authenticated with |
| **pre-shared key** | same |
| the network | they have to be able to reach each other |

If two nodes disagree on either of the first two, they are simply deaf to each
other — no error, no half-join. Every screen shows a **key fingerprint**; if two
nodes show different fingerprints, that is the problem, and nothing else is.

---

## 1. Build what you need

From the repository root:

```bash
make x86_64
```

That produces three binaries in `dist/`, each stamped with the version and the
platform: `rezoagwe-bootstrap-<version>-linux-amd64` (the rendezvous service),
`rezoagwe-discovery-<version>-linux-amd64` (a node) and
`rezoagwectl-<version>-linux-amd64` (a command-line client). `make all`
cross-builds every supported target instead.

The commands below use short names for readability. Either symlink them once —

```bash
V=$(sed -n 's/^VERSION *?= *//p' Makefile)
for b in rezoagwe-bootstrap rezoagwe-discovery rezoagwectl; do
  ln -sf "$b-$V-linux-amd64" "dist/$b"
done
```

— or run `go run ./cmd/discovery` and friends straight from the source tree.

The Android app:

```bash
make android
```

→ `dist/rezoagwe-<version>-android-debug.apk`.

The desktop client:

```bash
make electron
```

Packaged builds — `.deb`, AppImage, cross-compiled binaries — are in
[README.md](README.md); they are not needed to follow this manual.

---

## 2. Start a cluster on one machine

Three terminals. Pick a cluster name and a key and use the same ones everywhere.

**Terminal 1 — the rendezvous service.**

```bash
./dist/rezoagwe-bootstrap -port 9999 -cluster demo -psk s3cret
```

**Terminal 2 — the first node.**

```bash
./dist/rezoagwe-discovery -node :3137 -bootstrap 127.0.0.1:9999 -cluster demo -psk s3cret -nick alice
```

**Terminal 3 — a second node.**

```bash
./dist/rezoagwe-discovery -node :3138 -bootstrap 127.0.0.1:9999 -cluster demo -psk s3cret -nick bob
```

Both nodes open a terminal UI. Within about five seconds each should list the
other under **Nodes**. Press `c` in either one, type a key and a value, and
watch it appear in the other.

> **Each node needs its own port.** Two nodes on one machine cannot share 3137.
> If a port is taken the node says so and stops; nothing silently half-starts.

> **Each node also needs its own state file.** The default path is derived from
> the bind address, so two nodes on different ports already get different files.
> If you pass `-data` explicitly, give each node a different path — two nodes
> started from *copies of one state file* share an identity, and that is the one
> way to make a cluster diverge permanently. They will each report the other
> under **Diag**, but prevention is easier than the cure.

---

## 3. Across a real network

Exactly the same, except every node has to advertise an address its peers can
actually dial. A node bound to a wildcard (`:3137`, `0.0.0.0:3137`) knows every
address its machine has and not which one its packets leave by, so by default it
advertises the wildcard — which no peer can reach.

Three ways to get it right, best first:

```bash
# 1. Ask the rendezvous service where it sees you from. It is the only
#    component that can see this, and all three implementations now report it.
./dist/rezoagwe-discovery -node :3137 -advertise auto \
    -bootstrap 192.168.1.10:9999 -cluster demo -psk s3cret

# 2. Say it yourself.
./dist/rezoagwe-discovery -node :3137 -advertise 192.168.1.23:3137 \
    -bootstrap 192.168.1.10:9999 -cluster demo -psk s3cret

# 3. Bind the specific address, which then is what gets advertised.
./dist/rezoagwe-discovery -node 192.168.1.23:3137 \
    -bootstrap 192.168.1.10:9999 -cluster demo -psk s3cret
```

If you get it wrong, you do not have to guess: **Diag** (`D` in the TUI,
`-doctor`, or `GET /diagnostics`) says

> Advertising an address the cluster does not see this node at — Peers are told
> to reach this node at 0.0.0.0:3137, and the rendezvous service received its
> packets from 192.168.1.23:48812. … Pass `-advertise 192.168.1.23:3137`.

It names the value to use, because the rendezvous saw it.

> **IPv6.** The Go node and the Android app work over IPv6; write the literal in
> brackets wherever a port follows it (`-advertise [2a00:db8::23]:3137`,
> `-bootstrap [2a00:db8::10]:9999`). On Android, type the advertise host bare —
> the app adds the brackets. The **desktop client is IPv4 only**: its sockets
> are `udp4`, and its Settings refuse an IPv6 advertise host with a message
> rather than publish an address it does not listen on. If the host uses IPv6
> privacy addresses (`use_tempaddr=2`, the default on most desktops), bind
> `-node` to the address you advertise, not to `[::]`: from a wildcard the
> kernel answers from a *temporary* address, so peers never see packets from
> the advertised one and report this node as "never answered" while
> replication works.

> **On a LAN with no rendezvous at all**, `-mdns` finds peers over multicast
> DNS. It does not work across subnets and is commonly blocked on guest Wi-Fi;
> a `-bootstrap` seed works where multicast does not.

---

## 4. The terminal UI

| Key | Action |
|---|---|
| `c` | Create a key (value, TTL, optional guard) |
| `e` / `Enter` | Edit the key under the cursor |
| `d` | Delete the key under the cursor |
| `h` | Version history of the key under the cursor |
| `/` | Focus the filter; type to filter keys and values |
| `Enter` in the filter | Back to the list, filter kept |
| `Esc` in the filter | Clear the filter and go back |
| `a` | Switch the feed between chat and activity |
| `m` | Replication metrics |
| `g` | Cluster graph: peers, links, partitions |
| `D` | Diagnostics — what is actually wrong |
| `v` | Verify every replica holds the same store |
| `x` / `i` | Export / import the store |
| `?` | Help |
| `Tab` | Cycle focus: Keys → Nodes → Feed → Message |
| `Enter` in chat | Send |
| `Ctrl+Q` | Quit, announcing departure to peers |

**Guard** in the edit form makes the save a compare-and-swap against the version
that was on screen: if a peer changed the key meanwhile, the save is refused
rather than silently overwriting their write.

Chat accepts commands:

```
/nick <name>   /me <text>   /msg <peer> <text>   /peers   /keys
/get <key>     /set <key> <value>   /setttl <key> <seconds> <value>   /del <key>
/incr <key> [amount]   /sadd <key> <element>   /srem <key> <element>
```

`/msg` is a direct message: it goes to one peer only, and deliberately does not
consume a broadcast sequence number.

---

## 5. Headless, and the HTTP gateway

A node with no terminal, driven over HTTP:

```bash
./dist/rezoagwe-discovery -headless -node :3137 -http 127.0.0.1:8137 \
    -bootstrap 127.0.0.1:9999 -cluster demo -psk s3cret -nick api
```

| Route | Method | What it does |
|---|---|---|
| `/health` | GET | this node's own status |
| `/metrics` | GET | Prometheus exposition text |
| `/peers` | GET | who this node can see |
| `/activity` | GET | the activity feed |
| `/kv` | GET | list keys; `prefix`, `limit`, `offset`, `preview`; `watch=1` opens SSE |
| `/kv/{key}` | GET PUT DELETE | read, write, delete one key |
| `/counter/{key}` | POST | add `?by=` to a counter (default 1), creating it |
| `/set/{key}` | POST | `?op=add` or `?op=remove` the element in the body |
| `/history/{key}` | GET | the recorded versions of a key |
| `/chat` | GET POST | read the conversation, say a line (the POST body is the line itself, as plain text) |
| `/export` `/import` | GET POST | the whole store out and back |
| `/snapshot` | POST | write a snapshot now |
| `/repair` | POST | make this node's copy of named keys win |
| `/repair/preview` | POST | inspect a stable repair/restore preview page without changing keys |
| `/repair/apply` | POST | apply a saved repair page with local change guards |
| `/restore/preview` | POST | compare a backup with current data without changing keys |
| `/restore/apply` | POST | apply explicitly selected keys from a restore preview |
| `/topology` | GET | the cluster as a graph |
| `/diagnostics` | GET | what is wrong, in JSON or `?format=text` |
| `/consistency` | GET | ask every replica whether they agree |

```bash
curl -X PUT  localhost:8137/kv/greeting -d 'hello'
curl         localhost:8137/kv/greeting
curl -X DELETE localhost:8137/kv/greeting
```

### Counters and sets

An ordinary value is replaced by the newest write, so two nodes adding one to it
at the same time lose one of the additions. A counter and a set keep both:

```bash
curl -X POST 'localhost:8137/counter/visits'                    # 1
curl -X POST 'localhost:8137/counter/visits?by=5'               # 6
curl -X POST 'localhost:8137/set/tags?op=add' -d 'urgent'       # ["urgent"]
curl -X POST 'localhost:8137/set/tags?op=remove' -d 'urgent'    # []
curl         'localhost:8137/kv/visits'                         # 6
```

The first operation creates the key. After that:

- `PUT` over a counter or a set is refused with `409`: it would throw away what
  other nodes have added. Delete the key first.
- They cannot have a TTL.
- Removing an element removes the adds this node has seen. One made elsewhere at
  the same moment survives.
- Upgrade every node before using them. An older node does not receive these
  keys, and a consistency check against it reports them as missing. Do not
  import an export that contains them into an older node.

The same operations are chat commands (`/incr`, `/sadd`, `/srem`) everywhere, and
`rezoagwectl incr`, `sadd` and `srem`. In the desktop and Android apps, opening
such a key offers *Add* and *Remove* instead of a value to edit.

### Expiry and conditional writes

TTL is a **header**, not a query parameter:

```bash
curl -X PUT localhost:8137/kv/session -H 'X-Rezoagwe-TTL: 300' -d 'token'
```

> `?ttl=300` is silently ignored, as any unknown query parameter is. You get a
> `204` and a key that never expires. Use the header.

Compare-and-swap uses `If-Match` with the ETag a `GET` returns:

```bash
# tr -d '\r' first: HTTP header lines end CRLF, and a $-anchored sed pattern
# will not match with the CR still on the end. Get that wrong and ETAG is
# empty — which, by the curl trap below, turns the next line into an
# unconditional write that happily returns 204.
ETAG=$(curl -sD- -o/dev/null localhost:8137/kv/counter | tr -d '\r' | sed -n 's/^Etag: "\(.*\)"$/\1/p')
curl -X PUT localhost:8137/kv/counter -H "If-Match: $ETAG" -d '2'   # 204, or 412 if a peer got there first
```

An **empty** `If-Match` means *"only if the key does not exist"* — a create-only
write.

> **curl trap.** `-H 'If-Match: '` with a trailing space makes curl *drop* the
> header, turning a conditional write into an unconditional one that returns
> `204`. To send the header empty you must write `-H 'If-Match;'` with a
> semicolon. This is curl's behaviour, not the gateway's, and it is very easy to
> mistake for a bug in the conditional write.

### Watching for changes

```bash
curl -N 'localhost:8137/kv?watch=1&prefix=app/'
```

Without a cursor, the stream starts with a `snapshot`, then sends `kv` events
filtered to the prefix. Reconnect with the last processed SSE ID in
`Last-Event-ID` to replay retained events and receive a `ready` marker. HTTP 409
with `resnapshot_required` means reconnect without a cursor and replace the
baseline. A slow consumer receives `dropped`, then `resnapshot`, before closure.
A watch is a GET, so a read-only gateway still serves it. That gateway rejects
all POST requests, including non-mutating repair and restore previews.

### Locking the gateway down

```bash
-http-token s3cret     # every request needs it, /health and /metrics included
-http-readonly         # refuse every mutating request (403); reads and watches still work
-http-tls-cert / -http-tls-key   # serve it over TLS
```

The token goes in `Authorization: Bearer <token>` or `X-Rezoagwe-Token`. There is
deliberately no exemption for health checks.

Requests from a browser are always refused: anything carrying an `Origin`
header (or a cross-site `Sec-Fetch-Site`) gets `403`, and a gateway bound to a
loopback address also refuses a `Host` that is not `localhost` or a loopback IP
(`421`). That keeps a web page from driving an open gateway on your machine.
`curl`, `rezoagwectl` and Prometheus are unaffected. Note that `-http :8080`
listens on every interface; use `-http 127.0.0.1:8080` unless the gateway is
meant to be reached from elsewhere, and set a token if it is.

---

## 6. `rezoagwectl`

```bash
export REZOAGWE_SERVER=http://127.0.0.1:8137   # not -url; the flag is -server
```

```bash
rezoagwectl put config/mode fast
rezoagwectl get config/mode
echo 'a long value' | rezoagwectl put config/notes    # reads stdin when the value is omitted
rezoagwectl -ttl 60s put session/x tok
rezoagwectl -if-match '*' put config/mode slow        # only if absent
rezoagwectl ls app/
rezoagwectl watch app/
rezoagwectl history config/mode
rezoagwectl del config/mode
rezoagwectl incr visits           # a counter; `incr visits -- -2` subtracts
rezoagwectl sadd tags urgent      # a set
rezoagwectl srem tags urgent

rezoagwectl peers | health | topology | doctor | check
rezoagwectl export backup.json
rezoagwectl import backup.json
rezoagwectl say 'deploying now'
rezoagwectl chat
```

Exit codes are meant to be branched on: `0` ok, `1` error, `2` no such key,
`3` version mismatch, `4` replicas disagree. An error is never reported
with `0` — a failed write of the output (an `export` to a full disk, say)
exits `1`. `export <file>` writes a temporary file and renames it, so a failed
export leaves the previous backup intact.

`-ttl` is sent in whole seconds, rounded **up**: `-ttl 500ms` expires after one
second rather than never. A negative `-ttl` is an error. `rezoagwectl activity`
prints the node's replication feed.

> `ls` prints `key<TAB>value`, not just keys — piping `ls` with a 2 MB value in
> the store will print the 2 MB. Use a prefix.

---

## 7. The desktop client

```bash
make electron
```

**Settings** first: nickname, node port, advertise host, bootstrap seeds,
cluster name, pre-shared key — then **Apply**. The node restarts whenever the
port, cluster, key, advertise host or seeds change, because those are baked into
the socket and the codec.

- Leave **advertise host** blank on a normal LAN; fill it in behind a port
  forward, or when Diag tells you which one to use.
- **Seeds** is a comma-separated list. A node whose first seed is dead joins
  through the second.
- A value the form cannot keep — a port outside 1–65535, a blank nickname or
  cluster — is refused, the field snaps back to what is actually in effect, and
  a warning says which value was dropped. Spaces around the key and cluster name
  are trimmed silently and on purpose: a pasted key that brings a newline along
  would otherwise cut the node off from every peer with nothing on screen to
  show why.

- **Largest value accepted** and **Most keys accepted** limit what this node stores (0 = no limit).
  They apply without a restart. If something would be affected — values already
  over the limit, a store already at it, peers with other limits — *Apply* lists
  it and asks first. Nothing stored is ever deleted by a limit.
- **Keep running in the system tray** makes closing the window hide it instead of
  stopping the node. Click the tray icon to bring it back; its menu quits. It is
  off by default, and needs a desktop that shows tray icons.

The screens: **Keys**, **Chat**, **Peers**, **Graph**, **Activity**, **Diag**,
**Bootstrap**, **Settings**. The desktop can run the rendezvous service itself —
turn it on under **Bootstrap** or tick *Start the rendezvous service
automatically* — which is enough for a small LAN with no server.

![The desktop client's Keys screen beside the replication counters](docs/screenshots/desktop-keys.png)

**Split** (top right) shows two screens at once. The pairing below — the graph
beside Diag — is the one to use when a cluster is not forming: the graph says
who this node can see, and Diag says why the rest are missing.

![The desktop client showing the cluster graph beside the diagnostics screen](docs/screenshots/desktop-graph.png)

**Verify replicas**, on Diag, asks every peer to summarise its whole store and
reports who disagrees. Anti-entropy repairs divergence but never reports it, so
a cluster can sit split for as long as nobody looks.

---

## 8. The Android app

Install:

```bash
adb install -r dist/rezoagwe-<version>-android-debug.apk
```

Accept the notification permission when asked: the node runs as a foreground
service and that is the notification it needs.

**Settings** → nickname, node port, advertise host, bootstrap seeds, cluster
name, pre-shared key → **Apply** (the button is below the fold; scroll).

Then **Peers** → **Start node**. The status bar turns `CONNECTED` and shows the
peer, key and tombstone counts.

What to know:

- **Leave *advertise host* blank.** The app fills in the device's own Wi-Fi
  address, and re-detects it when the network changes.
- **The node keeps running when you leave the app** — it is a foreground
  service. It survives backgrounding, a recents swipe and deep Doze. It also
  restarts by itself after a force-stop or a reboot, because the app remembers
  that you asked for it to be up.
- **Stop node** announces the departure, so peers drop it in a few seconds
  rather than waiting for the eviction timer.
- The app can be the rendezvous service too: **Bootstrap** → **Start**. Other
  nodes then point at `<phone-ip>:9999`.
- Rotating the device keeps what you have typed — an open key dialog, a chat
  draft, unsaved settings. Navigating *away* from Settings before pressing Apply
  still discards the edit.
- **Largest value accepted** and **Most keys accepted**, in Settings, limit what
  this node stores (0 = no limit). They work as on the desktop: no restart, a
  list of what would be affected before they apply, and nothing deleted.
- **Diag** is the screen to open when something is wrong. With Wi-Fi off it says
  so first and explains that the send errors and missing peers below follow from
  that, rather than sending you to check the bootstrap and the key.

On a tablet the app puts two screens side by side; on a phone the same screens
are tabs. Keys, with versions and the expiry marker on a key that has a TTL:

![The Android app's Keys screen beside the replication counters](docs/screenshots/android-keys.png)

Chat and the peer list. `/me` renders as an emote, and each sender keeps a
colour:

![The Android app's Chat screen beside the peer list](docs/screenshots/android-chat.png)

Diag names the device and its interfaces as well as the node, because on a
phone the answer is usually the network rather than the cluster — and further
down, a battery-optimisation line, because Doze freezes the gossip timers and
peers evict a node 15s after its last packet. The node below is healthy while
still carrying seventeen send failures: on Wi-Fi that is the radio, and once
they stop the finding says so instead of staying a warning:

![The Android app's diagnostics screen beside the cluster graph](docs/screenshots/android-diagnostics.png)

---

## 9. When something is wrong

Ask the node, in this order.

**1. Do the two nodes even share a key?** Compare the **key fingerprint** on
both — TUI `D`, desktop and Android **Diag**, or `GET /diagnostics`. Different
fingerprints means a different cluster name or pre-shared key, and nothing else
needs investigating until they match.

**2. What does the node itself say?**

```bash
./dist/rezoagwe-discovery -doctor -bootstrap … -cluster … -psk …
curl localhost:8137/diagnostics?format=text
rezoagwectl doctor
```

`-doctor` starts a node, waits out two heartbeats, prints a full report and
exits. The waiting matters: a node seconds old has not failed to do anything
yet.

Findings are written as what to do about them, not as counters. The ones worth
knowing in advance:

| Finding | What it actually means |
|---|---|
| *Advertising an address the cluster does not see this node at* | the rendezvous saw you elsewhere; it names the address to use |
| *Advertising a loopback address* | usually: you are not on a network. Reconnect |
| *This device has no network* (Android) | everything below it follows from that |
| *N packet(s) failed authentication* | something nearby frames packets with a different key |
| *N remote update(s) refused by this node's limits* | `-max-keys` / `-max-value-bytes` are too small for what the cluster holds; this node can never converge on those keys, and waiting will not fix it |
| *State file could not be read* | the node started empty **and with a new identity**, and has already rewritten the file; its old writes are outranked and its old chat lines now read as another author's |
| *N peer(s) never answered* | one-way UDP — a firewall or a wrong advertised port, not packet loss |
| *N send error(s)* | datagrams are failing to leave this machine **now**. On Wi-Fi this is usually the link rather than the cluster |
| *N send error(s), none recent* | they stopped. The count is history — nothing to chase |
| *N address(es) sent packets without being a peer* | something is talking to this node that never introduced itself. A seed is not one of these, and an address that goes quiet drops off the list |
| *N tombstone(s) kept forever* | informational, unless deletes are frequent |

Two of those findings are deliberately time-limited, because a counter that
only climbs cannot say whether anything is wrong *now*. A send that failed
while Wi-Fi roamed, or one packet from a peer evicted a moment before its last
gossip landed, used to leave a node warning for as long as it ran — and a
warning that cannot clear is one you learn to scroll past. Send errors drop to
informational after two quiet minutes; an unknown source drops off the list
after five. The totals stay on the traffic counters either way.

**3. Do the replicas actually agree?**

```bash
curl localhost:8137/consistency        # or `v` in the TUI, *Verify replicas* on Android
```

Each peer is asked for a fold of its own store and the answers are compared
bucket by bucket. `agrees: false` names the keys that differ. This is the check
to trust over "it looks fine" — it folds the values, not just the versions, so
two replicas holding different data at the same version are caught.

**4. If a replica is genuinely wrong**, make a known-good node's copy win:

```bash
rezoagwectl repair app/config app/secret
rezoagwectl repair -divergent          # every key this node's own check calls divergent
```

> This overwrites those keys on **every** replica. The keys have to be named, or
> derived from this node's consistency check, because "repair everything" run on
> the wrong node overwrites a cluster with stale data and nothing in the protocol
> can tell which side was right.

---

## 10. Backups

```bash
rezoagwectl export backup.json          # or GET /export
rezoagwectl import backup.json          # merge: normal last-write-wins rules
rezoagwectl -seed import backup.json    # seed: the import wins outright
```

Entries the node will not store, because of `-max-value-bytes` or `-max-keys`
for example, are counted and the first is explained; the rest still go in, and
`rezoagwectl` exits 1.

Merge is the safe default and the only one you want on a running cluster. Seed
exists for restoring into an empty one.

For unattended backups, have the node write them itself:

```bash
-snapshot-dir /var/backups/rezoagwe -snapshot-interval 1h -snapshot-keep 24
```

> The state file is a **replica, not a backup**: it is rewritten continuously, so
> it follows a mistake as fast as everything else. Snapshots and exports are the
> backup.

---

## 11. Things that will surprise you

Every one of these was observed on real hardware.

**A deleted key can come back if you enable tombstone GC.** A delete replicates
as a tombstone. `-tombstone-ttl` reclaims old ones — and a node that was offline
longer than that still holds the value, and pushes it back once the tombstone is
gone, undoing the delete on every replica. If you set a GC age, it has to exceed
the longest outage you expect a node to return from. With GC off (the default)
this cannot happen.

Measured, not theorised: with an eight-second age the delete came back on both
nodes and `/consistency` reported the cluster converged — because it had, on the
resurrected value. **Nothing reports this after the fact**, and nothing can: a
node that reclaimed a tombstone and then accepted a write for that key cannot
tell a resurrection from someone simply writing it again. What you get instead
is a finding naming the exposure for as long as GC is configured, and the
`rezoagwe_kv_gc_total` counter, which rises each time a tombstone is reclaimed.

**A node restarted without its state file is a new node.** Identity lives in the
state file. Delete it, or point `-data` somewhere new, and the node comes back
with a new id: a new chat author, and writes that sort differently against its
own older ones. `-data -` disables persistence entirely, which is right for a
throwaway node and wrong for anything else.

**A node restored from an old state file can lose its own increments.** Each node
numbers its changes to a counter or a set. Started from an older copy, it uses
the same numbers again, and peers that have already seen them ignore the new
changes. Start from a deleted state file instead and let peers fill the store.

**Two nodes must never start from copies of one state file.** They share an
identity, so their writes land at identical versions, neither is newer, and
neither replica ever accepts the other. They diverge permanently. Both report it
under Diag, and the fix is to stop one and delete its state file.

**A node whose store limits are too small never converges.** `-max-keys` and
`-max-value-bytes`, and the same limits in the apps' Settings, refuse a peer's update, which is a deliberate divergence, not
a transient one. The node counts it apart from staleness and raises an error
saying waiting will not help.

**A chat line is recoverable only while its author still holds it.** Chat is
sequenced per author and gaps are repaired by asking the author. If the line has
rotated out of their ring, it is reported lost by name rather than silently
missing — every line is either delivered or named.

**Values must be valid UTF-8.** Bodies are JSON on the wire, and an invalid byte
would be silently replaced, making two replicas differ at the same version
forever. A write like that is refused with `422` at the door. Keys and values are
otherwise arbitrary: newlines, tabs, emoji, 2 MB values and 4 KB keys all
replicate and fold identically across the Go, Kotlin and JavaScript
implementations.

**Clocks matter.** Packets carry a timestamp and are refused outside a ±30 s
window. A node whose clock is badly wrong is deaf, and Diag names clock skew
separately from a wrong key.

**The pre-shared key separates clusters; it does not make you anonymous.**
Anyone with the key can impersonate any node. See DESIGN.md §11.

---

## 12. Quick reference

### `rezoagwe-discovery`

| Flag | Default | Meaning |
|---|---|---|
| `-node` | `:3137` | address to bind |
| `-advertise` | `-node` | address peers should use; `auto` asks the rendezvous |
| `-bootstrap` | `:9999` | rendezvous address, or a comma-separated list of seeds |
| `-cluster` | `rezoagwe` | cluster name; nodes only talk to their own |
| `-psk` | — | pre-shared key authenticating every packet |
| `-nick` | `anon` | chat nickname |
| `-data` | config dir | state file; `-` disables persistence |
| `-durability` | `snapshot` | `snapshot`, `journal`, `journal-sync`, `disk`, or `disk-sync`; see [durability usage](#journal-durability) |
| `-http` | — | serve the HTTP gateway here, e.g. `:8080` |
| `-http-token` | — | require this bearer token on every request |
| `-http-readonly` | `false` | refuse every mutating request |
| `-http-tls-cert` / `-http-tls-key` | — | serve the gateway over TLS |
| `-max-value-bytes` | `0` | refuse values longer than this (0 = no limit) |
| `-max-keys` | `0` | refuse writes past this many live keys (0 = no limit) |
| `-tombstone-ttl` | `0` | reclaim tombstones older than this (0 = never) |
| `-snapshot-dir` | — | write periodic store exports here |
| `-snapshot-interval` | `1h` | how often |
| `-snapshot-keep` | `24` | how many to retain |
| `-mdns` | `false` | find peers on the LAN with no seeds configured |
| `-headless` | `false` | no TUI; pair with `-http` |
| `-doctor` | `false` | start, join, print a diagnostics report, exit |
| `-logfile` | — | write logs here instead of discarding them |
| `-debug` | `false` | debug logging (needs `-logfile`) |
| `-version` | — | print the version and exit |

### `rezoagwe-bootstrap`

| Flag | Default | Meaning |
|---|---|---|
| `-port` | `9999` | listen port (UDP and TCP) |
| `-timeout` | `30s` | drop a node that has not registered within this window |
| `-data` | config dir | roster file; `-` disables |
| `-psk` | — | must match the nodes |
| `-cluster` | `rezoagwe` | must match the nodes |
| `-headless` | `false` | no TUI |
| `-logfile` / `-debug` / `-version` | — | as above |

### Where to look next

- [README.md](README.md) — install, package, cross-compile
- [DESIGN.md](DESIGN.md) — the protocol, and why each decision went the way it did
- [android/README.md](android/README.md) — the Android app in detail, and what hardware testing has found
- [electron/README.md](electron/README.md) — the desktop client in detail
- [ROADMAP.md](ROADMAP.md) — what has shipped and what is next

## 13. Repair previews and cluster profiles

### Guarded repair

The Go gateway and client now support a two-step repair workflow:

```sh
rezoagwectl repair -divergent -preview -limit 100 > plan.json
# Inspect plan.json: source node, keys, values, versions and expiry.
rezoagwectl repair -apply-plan plan.json
```

A preview contains `id`, `from`, `node_id`, `created_at`, `total`, `offset`,
`next`, and `items`. Each item contains the exact local update that would be
reasserted; a missing local key has `current: null`. Values and tombstones are
both included. Protect saved preview files as you would an export of the data.

For additional pages, reuse the **same ID**, even after applying the first page:

```sh
rezoagwectl repair -preview -plan PREVIEW_ID -offset NEXT_OFFSET -limit 100 > next.json
rezoagwectl repair -apply-plan next.json
```

Candidate membership and values remain stable during paging. Fetching a new
`-divergent -preview` instead would create a new snapshot. Nodes keep up to four
previews for ten minutes; paging an expired or evicted ID returns an explicit
error. Pages default to 100 entries and are capped at 500. Restarting a node
clears the page cache. A saved page remains guarded by its exact expected state.

The corresponding authenticated HTTP routes are:

- `POST /repair/preview` with `{"keys":["a"],"offset":0,"limit":100}` or
  `{"divergent":true,"limit":100}`.
- `POST /repair/preview` with `{"id":"PREVIEW_ID","offset":100,"limit":100}`.
- `POST /repair/apply` with the saved preview page as the body.

Before applying, repair observes peer clocks and stamps the selected source
after them, so deliberately choosing an older source still outranks the known
remote version. Counter exhaustion is refused instead of wrapping.

Applying compares the source identity and the exact local value, version,
delete state, and expiry under the store lock. A change since preview returns
`changed` and is skipped. A tombstone uses the same guard. The operation is
per-key, not an atomic multi-key transaction or a distributed transaction;
concurrent remote writes can still arrive afterward.

Results include `rewritten`, `changed`, `refused`, `absent`, `remaining`,
`complete`, per-key outcomes, and a fresh `after` consistency report.
`remaining` counts selected entries not rewritten (including later pages);
`after` separately reports replication still outstanding. `complete` requires
no selected work outstanding and agreement from all known peers. A successful
local rewrite can therefore have `complete: false` while replication catches up.
The CLI returns exit 4 for an incomplete applied page.

The existing `repair -divergent` now collects the full named candidate set,
independently of the 50-key display cap. Very large
fingerprint replies remain subject to the existing stream frame limit; a failed
comparison cannot produce a successful completion claim.

### Cluster profiles and migration

Desktop and Android store node state and rendezvous rosters under
`profiles/<SHA-256 of cluster name>/`. Each cluster has its own node identity,
values, tombstones, chat and roster. Switching back restores its saved profile.
Changing a PSK within the same cluster retains that cluster's identity.

Desktop shows source/destination entry counts (the destination count is deferred
when journal replay is pending) and a confirmation before applying
a cluster change. Android shows the destination and retention policy in a
rotation-safe confirmation. Neither switch copies source data into the target.
The existing desktop Export/Import actions provide explicit migration; Android
Settings now offers file-picker Export and Import (merge by version) actions.

Go's default data path also includes the cluster profile. An explicit `-data`
path remains exactly the operator-supplied path; use separate explicit files
for separate clusters.

Legacy migration is one-time: the initial saved app cluster (or first cluster
used with the upgraded Go default path) owns the old unscoped files. Originals
are retained, and migration markers prevent old files being recopied on later
switches. **For a Go upgrade with legacy data, first launch with the original
cluster name.** A legacy state file did not record its cluster, so that association
cannot be inferred from its contents. Export/import is the explicit way to move
its data to another cluster.

### Coordination guarantees

CAS guards the replica receiving the request. Two partitioned replicas may both
accept an absent-key claim; last-write-wins later resolves their values but cannot
undo external work. Use an external consensus coordinator for exclusive ownership
across replicas. No consensus-backed locking mode is implemented.

## 14. Persistence, watches and restore

### Journal durability

Go, Electron and Android accept three persistence modes, and Go two more:

| Mode | Save behavior | Power-loss acknowledgement |
|---|---|---|
| `snapshot` (default) | Atomic replacement of the JSON state file | No |
| `journal` | Append checksummed changed-key records to `<state>.wal` | No |
| `journal-sync` | Journal plus file and directory fsync | Yes, after a successful flush |
| `disk` (Go only) | Append changed entries to a log in `<state>.db/`; values over 64 bytes stay on disk | No |
| `disk-sync` (Go only) | The same, plus file and directory fsync | Yes, after a successful flush |

Go: `-durability journal-sync` with persistence enabled. Electron and Android:
Settings → Persistence/Durability. Changing modes restarts the node while keeping
its profile. Legacy profile migration retains both the checkpoint and WAL; a
destination with a journal reports its count after opening. Diagnostics report the mode, pending state, errors and whether the
last save confirmed durability. The journal reuses the state format's keys,
versions, tombstones, expiry, identity and chat metadata.

A save that fails is tried again after one second, then at growing intervals up to
a minute, until it succeeds. Diagnostics show the error for as long as it is owed.

Use a `disk` mode when the values are too large to keep in memory or rewriting
the state file takes too long. Keys and versions still have to fit in memory.
The first start in a disk mode converts the state file, and starting in another
mode converts back; the old files are renamed (`.migrated-…`, `.retired-…`) and
can be deleted once you are satisfied. To copy the data, use Export or Snapshot,
or stop the node and copy the whole `.db` directory.

A checkpoint is written after 64 records or when the journal exceeds 16 MiB.
Recovery replays complete checksummed records and truncates an unterminated final
record. A missing checkpoint also blocks recovery: a delta journal cannot reconstruct
unchanged checkpoint-only keys. Corruption in a complete record blocks saving and keeps the original
files for recovery. Snapshot mode also replays existing journals before retiring
them. Switching modes first records the newest state, so a crash between checkpoint
replacement and journal removal cannot restore an older value.

Writes still enter memory first. Go and Electron coalesce saves; Android calls
its serialized persister synchronously, so fsync can add operation latency. Journal mode
alone does **not** make every mutation durable before returning. To require that
acknowledgement from the Go gateway:

```bash
rezoagwectl put -durable colour blue
# Equivalent HTTP request:
curl -i -X PUT -H 'X-Rezoagwe-Durability: durable' --data-binary blue \
  http://127.0.0.1:8080/kv/colour
```

Success has `X-Rezoagwe-Accepted: durable`; an ordinary PUT has `memory`.
The gateway rejects a durable request before mutation if neither journal-sync nor
disk-sync persistence is in use. If the write enters memory but flushing fails, it returns 503 and
explicitly reports that the memory write happened. This is local durability, not
replication acknowledgement or a distributed transaction. Desktop and Android
writes use memory acceptance; their persistence health reports later saves.
Storage hardware must honor fsync for its usual guarantees. Copying a live state
JSON file alone is not a backup in journal mode: use Export or Snapshot, or stop
the node and retain both state and WAL. Journal checkpoints still construct full
in-memory state and retain full chat metadata per record; only the disk modes keep
values out of memory.

### Resumable Go watches

`GET /kv?watch=1&prefix=app/` emits SSE IDs on the initial `snapshot`, subsequent
`kv` events and resume `ready` events. Reconnect with `Last-Event-ID` set to the
last fully processed ID. `client.WatchFrom(prefix, cursor, stop)` exposes this in Go;
`WatchEvent.ID` carries the cursor. Retry policy remains the caller's choice.

The node retains at most 2,048 events and approximately 8 MiB of payload. Cursors
are bound to the process and prefix. An expired, foreign, future or restarted-node
cursor returns HTTP 409 with `code: resnapshot_required`; reconnect without a
cursor and replace the baseline. A live consumer that overruns its 256-event
queue receives `dropped`, then `resnapshot`, and the stream closes. Watch history
is in memory, independent of the state journal. Compare versions when applying
events: baseline/live overlap can produce duplicates, and concurrent mutation
callbacks can arrive in publication order rather than version order.

### Bounded key browsing and value previews

The desktop Keys screen searches key names and loads pages of 200 entries with
512-character previews. Only visible rows plus an overscan margin are mounted.
Edit fetches the full current value and version on demand; history remains an
explicit operation. Runtime entry notifications carry bounded previews instead
of every full value. Export intentionally contains complete values.

The Go gateway supports `GET /kv?limit=100&offset=0&preview=true&prefix=app/`.
The response is `{entries,total,offset,limit}`; limits range from 1–500. Previews
are at most 512 UTF-8 bytes and expose `truncated`. `GET /kv/{key}` retrieves the
full value. Omitting `limit` preserves the existing array response. Pages are live
views, not stable snapshots: concurrent key changes can shift offsets. The store
remains memory-resident and key sorting still scans the keyspace.

### Replication limits and bounded repair work

Hello messages advertise optional `limits.max_value_bytes` and `limits.max_keys`
on all three ports. Older peers can omit the field. Diagnostics explain unequal
limits and the possibility of permanent divergence. Repair skips SET values known
to exceed the destination's value limit, while still sending deletions. A peer's
key limit is diagnostic, not a reason to suppress updates to keys it already has.

Go processes repair sends with two workers and a queue of 16 jobs. Electron and
Android allow two active repair sends and defer excess work. Subsequent
anti-entropy rounds retry deferred work. JSON-encoded byte sizes determine batch
splitting; Electron yields between batches. Go and Android repair streams no
longer run synchronously in the incoming packet handler, keeping that handler
available for heartbeats. These limits cover anti-entropy pushes/pulls, not every
outgoing write or state-sync transfer, and do not guarantee bandwidth fairness.

### Backup restore preview and selected apply

Desktop: Keys → Restore backup → choose a JSON export → inspect additions,
overwrites and deletions → select keys → Apply selected. Compare full values on
demand. Deleting keys absent from the backup and restoring a different cluster
both require explicit options. Backup selection is capped at 64 MiB.

Go CLI:

```bash
rezoagwectl restore -preview backup.json
rezoagwectl restore -preview -plan PREVIEW_ID -offset 100 -limit 100
rezoagwectl restore -plan PREVIEW_ID colour app/config
# Optional preview behavior:
rezoagwectl restore -preview -delete-missing -cross-cluster backup.json
```

The HTTP equivalents are `POST /restore/preview` with
`{backup: <export object>, delete_missing: false, allow_cross_cluster: false}` and
`POST /restore/apply` with `{id: "preview ID", keys: ["colour"]}`. Preview pages use
`POST /repair/preview` with `{id,offset,limit}`. The gateway body limit is 32 MiB.
The Go client exposes `PreviewRestore` and `ApplyRestore`. A read-only gateway
rejects all POST requests, including these non-mutating preview requests.

Go retains at most four repair/restore plans combined; Electron retains at most
four restore plans. Plans expire after ten minutes and selected restore apply
is limited to 500 keys. A first Go restore preview returns up to 100 items;
subsequent pages use the requested limit. Electron restore pages contain 100 items.
Preview does not write data. Desktop restore apply is serialized with settings
changes so a profile cannot be replaced while its restore is still running.
Apply checks each key's exact local state, including
absence and tombstones; changed keys are reported and skipped. Applied entries
receive fresh local versions above observed peer clocks, then replicate normally.
Expired backup values become deletions. Reports include refusals, changed keys
and a post-restore consistency check. This is a sequence of guarded local writes,
not an all-or-nothing transaction or a guarantee against unseen concurrent writes.
Android keeps its existing import/export UI; the new wizard is in Electron and
the Go gateway/CLI.
