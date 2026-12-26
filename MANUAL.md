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
| **cluster name** | feeds the key every packet is encrypted with |
| **pre-shared key** | same |
| the network | they have to be able to reach each other |

If two nodes disagree on either of the first two, they are simply deaf to each
other — no error, no half-join. Every screen shows a **key fingerprint**; if two
nodes show different fingerprints, that is the problem, and nothing else is.
(With an [administrator](#17-deciding-who-belongs) a new node also has to be approved.
The other exceptions are a [key change in progress](#15-encryption-and-changing-the-key),
and a node from before encryption, which shows another one for the same key.)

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
| `o` | Older chat: page back, and search |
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
/hset <key> <field> <value>   /hdel <key> <field>
/confirm <key>   /search <text>
/members       /approve <member> [reader]      /remove <member>       /vouch
/rules         /rule <prefix> <who>...         /private [<prefix> <who>...]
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
| `/members` | GET | this node's member id, who belongs, who asks to join |
| `/members/{member}` | POST | `{"role":"writer"}`, `"reader"` or `"removed"`, on an administrator's node |
| `/activity` | GET | the activity feed |
| `/kv` | GET | list keys; `prefix`, `contains`, `after`, `limit`, `offset`, `preview`; `watch=1` opens SSE |
| `/kv/{key}` | GET PUT DELETE | read, write, delete one key |
| `/counter/{key}` | POST | add `?by=` to a counter (default 1), creating it |
| `/set/{key}` | POST | `?op=add` or `?op=remove` the element in the body |
| `/map/{key}` | POST | `?field=` gets the value in the body; `&op=remove` removes the field |
| `/confirm/{key}` | POST | have other nodes save the value, and say which did ([more](#knowing-that-a-write-reached-others)) |
| `/history/{key}` | GET | the recorded versions of a key |
| `/signature/{key}` | GET | who signed a value, and whether they are a member |
| `/rules` | GET, POST | who may change which keys ([more](#who-may-change-which-keys)) |
| `/private` | GET, POST | who can read which values ([more](#who-can-read-which-values)) |
| `/hooks` | GET | how the [hooks](#running-something-when-a-key-changes) are doing |
| `/vouch` | POST | sign what no member signed: `{"keys":[…]}`, or an empty body for all of it |
| `/chat` | GET POST | read the conversation, say a line (the POST body is the line itself, as plain text); `?before=&q=&limit=` pages back and searches |
| `/export` `/import` | GET POST | the whole store out and back |
| `/snapshot` | POST | write a snapshot now |
| `/repair` | POST | make this node's copy of named keys win |
| `/repair/preview` | POST | inspect a stable repair/restore preview page without changing keys |
| `/repair/apply` | POST | apply a saved repair page with local change guards |
| `/restore/preview` | POST | compare a backup with current data without changing keys |
| `/restore/apply` | POST | apply explicitly selected keys from a restore preview |
| `/restore/jobs` | GET POST | list recent restore jobs; start one |
| `/restore/jobs/{id}` | GET | progress and per-key results |
| `/restore/jobs/{id}/cancel` | POST | stop a restore before its next key |
| `/topology` | GET | the cluster as a graph |
| `/diagnostics` | GET | what is wrong, in JSON or `?format=text` |
| `/consistency` | GET | ask every replica whether they agree |

```bash
curl -X PUT  localhost:8137/kv/greeting -d 'hello'
curl         localhost:8137/kv/greeting
curl -X DELETE localhost:8137/kv/greeting
```

### Counters, sets and maps

An ordinary value is replaced by the newest write, so two nodes adding one to it
at the same time lose one of the additions. A counter, a set and a map keep both:

```bash
curl -X POST 'localhost:8137/counter/visits'                    # 1
curl -X POST 'localhost:8137/counter/visits?by=5'               # 6
curl -X POST 'localhost:8137/set/tags?op=add' -d 'urgent'       # ["urgent"]
curl -X POST 'localhost:8137/set/tags?op=remove' -d 'urgent'    # []
curl         'localhost:8137/kv/visits'                         # 6
curl -X POST 'localhost:8137/map/ann?field=city' -d 'Oslo'      # {"city":"Oslo"}
curl -X POST 'localhost:8137/map/ann?field=city&op=remove'      # {}
```

The first operation creates the key. After that:

- In a map, two people who change different fields both keep their edit. If they
  change the same field at the same time, one of the two values is lost.
- `PUT` over a counter, a set or a map is refused with `409`: it would throw away what
  other nodes have added. Delete the key first.
- They cannot have a TTL.
- Removing an element removes the adds this node has seen. One made elsewhere at
  the same moment survives.
- Upgrade every node before using them. An older node does not receive these
  keys, and a consistency check against it reports them as missing. A map cannot be
  written while a node that has no maps is in the cluster. Do not
  import an export that contains them into an older node.

The same operations are chat commands (`/incr`, `/sadd`, `/srem`, `/hset`, `/hdel`)
everywhere, and `rezoagwectl incr`, `sadd`, `srem`, `hset` and `hdel`. In the desktop
and Android apps, opening such a key offers *Add* and *Remove*, or the fields of the map,
instead of a value to edit.

### Knowing that a write reached others

A write is done as soon as your node has it; the others hear of it a moment later. To
wait until, say, two other nodes have **saved it to disk**:

```bash
curl -X PUT localhost:8137/kv/order/17 -d 'paid' -H 'X-Rezoagwe-Confirm: 2'
rezoagwectl put order/17 paid -confirm 2
rezoagwectl confirm order/17           # ask about something written earlier
```

The answer names each node and what it did. If too few saved it in time (5 seconds
unless you say otherwise) you get `503`, or exit code `6`: **the write is still there
and still travels on**, it is only not confirmed. A node that runs with `-data -` never counts.
Add `-durable` to count only copies that survive a power cut, which takes `journal-sync` or `disk-sync`
on those nodes.

In the apps: *Who has saved it* on a key, and a number of copies in the dialog that writes one.
In chat, `/confirm <key>` asks all of them.

This counts copies. It is not a vote: if the network is split, each half can confirm a
different value, and one of them loses when they meet again.

### Files

```bash
rezoagwectl put photos/cat -file cat.jpg
rezoagwectl get photos/cat -file copy.jpg
```

The apps have *Store a file* and *Save as a file*, the web page too. Every node keeps a
copy of every file, in memory unless it uses a [disk mode](#journal-durability), so
from 8 MB on you are asked whether you mean it (`-large`). The most that fits is 32 MB through the gateway and about 48 MB in
the apps.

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

`rezoagwectl watch -reconnect app/` does the reconnecting for you. It resumes where
it stopped, also after a restart of the node, and when the node cannot say what was missed, for instance because it
crashed, it prints a warning and the whole list again. With `-json` that list
carries `"reset":true`; every event is one line of JSON. Without `-reconnect` the command ends with the connection.

### Running something when a key changes

A Go node can run a command or call a web address by itself. Put this into a file, for instance `hooks.json`:

```json
[
  {"name": "reload", "prefix": "config/nginx", "run": ["sh", "-c", "cat > /etc/nginx/app.conf && nginx -s reload"]},
  {"name": "tell", "prefix": "orders/", "on": ["set"], "from": "others", "post": "http://127.0.0.1:9000/changed"}
]
```

and start the node with `-hooks hooks.json`. A mistake in the file is named and keeps the node from starting.

| Field | Meaning |
|---|---|
| `name` | your name for it, each once |
| `prefix` | the beginning of the keys it is for; leave it out for all |
| `on` | `set`, `delete`, `expire`; leave it out for all three |
| `from` | `others` ignores what this node wrote itself, so a hook that writes keys does not set itself off |
| `run` | a program and its arguments. The value comes on its standard input, the rest in `REZOAGWE_KEY`, `REZOAGWE_ACTION`, `REZOAGWE_VERSION`, `REZOAGWE_TYPE`, `REZOAGWE_SOURCE`, `REZOAGWE_NODE` |
| `post` / `headers` | an address that gets the change as JSON, and headers to send along |
| `timeout` | how long one attempt may take, `30s` unless you say otherwise |
| `catch_up` | `true` runs it for every key when the node cannot say what was missed: the first time, and after a crash |

A command that ends with an error, or an answer that is not a success, is tried up to five times. If a key changes several times
meanwhile, the hook runs once more, with the latest value. It can happen that one runs twice for the
same change, so make it something that may be repeated. `rezoagwectl hooks` shows how they are doing.

**Whoever may write a key decides what the command reads.** Give it only as data: a script that puts
`$REZOAGWE_KEY` into another command without quotes hands your computer to them.

### Locking the gateway down

```bash
-http-token s3cret     # every request needs it, /health and /metrics included
-http-readonly         # refuse every mutating request (403); reads and watches still work
-http-tls-cert / -http-tls-key   # serve it over TLS
-http-tls-cert auto    # the same, with a certificate the node makes itself
```

The token goes in `Authorization: Bearer <token>` or `X-Rezoagwe-Token`. There is
deliberately no exemption for health checks.

Requests from a browser are refused, except those of the [web page](#the-web-page) if you serve it: anything carrying an `Origin`
header (or a cross-site `Sec-Fetch-Site`) gets `403`, and a gateway bound to a
loopback address also refuses a `Host` that is not `localhost` or a loopback IP
(`421`). That keeps a web page from driving an open gateway on your machine.
`curl`, `rezoagwectl` and Prometheus are unaffected. Note that `-http :8080`
listens on every interface; use `-http 127.0.0.1:8080` unless the gateway is
meant to be reached from elsewhere, and set a token if it is.

### The web page

```bash
head -c 24 /dev/urandom | base64 > token && chmod 600 token
./dist/rezoagwe-discovery -headless -node :3137 -http 127.0.0.1:8137 -web \
    -http-token-file token -bootstrap 127.0.0.1:9999 -cluster demo -psk s3cret
```

Open `http://127.0.0.1:8137/` and paste what is in `token`. You can browse, search and edit
keys, store files, see who wrote what, approve members, chat and read the diagnostics; what
others change shows up by itself. The page is off unless you ask for it, and the
node does not start with it if there is no token. With `-http-readonly` it only shows.

The browser forgets the token when you close the tab. **From another computer, use TLS**
(`-http-tls-cert`): without it the token and everything you see cross
the network readable. Only the Go node serves the page.

**If you have no certificate**, `-http-tls-cert auto` makes one. When it starts, the node prints:

```
certificate, as a browser shows it: 5E:0A:…
for rezoagwectl: -tls-pin 9c41…
```

The browser warns, because nobody else vouches for the certificate. Look at its details,
compare the SHA-256 fingerprint with the printed one, and only then go on. On the command line:

```bash
export REZOAGWE_SERVER=https://192.168.1.20:8137 REZOAGWE_TLS_PIN=9c41…
rezoagwectl ls
```

The pin stays the same when the certificate is renewed, as long as `<state file>.tls` is kept;
the fingerprint in the browser changes then, about every two years.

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
rezoagwectl ls -contains mode     # any key with `mode` in it
rezoagwectl watch app/            # add -reconnect to survive a restart of the node
rezoagwectl history config/mode
rezoagwectl signer config/mode    # who wrote it
rezoagwectl del config/mode
rezoagwectl incr visits           # a counter; `incr visits -- -2` subtracts
rezoagwectl sadd tags urgent      # a set
rezoagwectl srem tags urgent
rezoagwectl hset ann city Oslo    # a field of a map; `hdel ann city` removes it
rezoagwectl put order/17 paid -confirm 2     # wait until 2 other nodes have saved it
rezoagwectl put photos/cat -file cat.jpg     # `get photos/cat -file copy.jpg` writes it back

rezoagwectl peers | health | topology | doctor | check
rezoagwectl export backup.json
rezoagwectl import backup.json
rezoagwectl say 'deploying now'
rezoagwectl chat
rezoagwectl chat -search deploy -limit 20     # older chat; -before pages further back
```

Exit codes are meant to be branched on: `0` ok, `1` error, `2` no such key,
`3` version mismatch, `4` replicas disagree, `5` damaged state, `6` written but not
confirmed by as many nodes as you asked for. An error is never reported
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
- **Join a cluster** takes an [invitation](#inviting-a-device) and fills in the rest.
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

- With an [invitation](#inviting-a-device) none of that is typed: scan its QR code with the camera.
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
fingerprints means a different cluster name or pre-shared key — or a node from
before encryption, or a [key change](#15-encryption-and-changing-the-key) halfway —
and nothing else needs investigating until they match.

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
| *N node(s) refused because they do not encrypt* | they run a version from before encryption: upgrade them, or see [upgrading](#upgrading-a-cluster-from-before-encryption) |
| *N node(s) do not encrypt yet* / *Unencrypted packets are still allowed* | an upgrade is under way / is finished, and `-allow-unencrypted` can go |
| *N node(s) use another accepted key* / *No node uses the other accepted key* | a key change is under way / is finished, and `-psk-accept` can go |
| *N node(s) ask to join* | compare each member id with what that device shows, then [approve it](#17-deciding-who-belongs) or ignore it |
| *This node is waiting to be approved* | an administrator has to approve it |
| *This cluster has administrators, and this node does not know them* | it needs `-admin`, with an id you got from the administrator |
| *N key(s) are not signed by a member* | they are from before `-admin`, or by somebody who is no member. If they are right, [vouch for them](#who-wrote-a-value) |
| *N update(s) refused because no member signed them* | a node passed them on: usually one without `-admin`. If they all have it, find out which one makes them up |
| *N member(s) check nobody* | `-admin` is missing there, so they let in whoever has the key |
| *N packet(s) claimed to be from another member* | they were refused, and the activity feed names who signed them. A node that got a new key causes a few for half a minute; one started from a copied state file keeps causing them. Otherwise find out whose device it is |
| *This node's member key could not be read* | it has a new one and has to be approved again |
| *This node's member key and list are not saved* | the disk is full or read-only. The node keeps trying; do not restart it before it succeeds |
| *No pre-shared key* | packets are only as secret as the cluster name |
| *N remote update(s) refused by this node's limits* | `-max-keys` / `-max-value-bytes` are too small for what the cluster holds; this node can never converge on those keys, and waiting will not fix it |
| *Repairs to … are backing up* | entries that peer lacks have waited over a minute: its connection is slow or stalled, or `-repair-rate` is too low for what changed |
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

With an [administrator](#17-deciding-who-belongs), a merge also refuses entries that no
member of this cluster signed, such as those of a backup from an older version or of
another cluster. `-seed` and `restore` write them as this node's own.

Merge is the safe default and the only one you want on a running cluster. Seed
exists for restoring into an empty one.

An export holds every value. To encrypt it, give a password:

```bash
rezoagwectl -password-file pw export backup.json
rezoagwectl -password-file pw import backup.json    # restore -preview takes it too
```

`$REZOAGWE_EXPORT_PASSWORD` works in place of the file. The apps ask for a password
when exporting, and for the password of any file that needs one; all three open each
other's. Encrypting and decrypting happen in `rezoagwectl`, so the node never sees the
password. Nobody can open the file without it.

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

**A node that crashed or was restored from an old state file jumps ahead in its
numbering.** Its next version and chat line get a 16-digit number taken from the
time of day, so that it cannot reuse one it had already published. That is
expected, and the other nodes' clocks follow. What it writes then also wins over
anything written to the same keys while it was away. The `.writer` file beside the
state file is how a node knows it was shut down cleanly: it exists only while the
node is stopped, and can be deleted. Leave it out of backups. Put back together
with the state, it makes an old copy look current until a peer has answered. A
write made before that can land on a version already in use, which `/consistency`
reports and `/repair` settles, and a chat line said before that can go unheard.
Nodes older than this release show the chat lines but count the numbers skipped
as lost.

**Two nodes must never start from copies of one state file.** They share an
identity, so their writes land at identical versions, neither is newer, and
neither replica ever accepts the other. They diverge permanently. Both report it
under Diag, and the fix is to stop one and delete its state file.

**A node whose store limits are too small never converges.** `-max-keys` and
`-max-value-bytes`, and the same limits in the apps' Settings, refuse a peer's update, which is a deliberate divergence, not
a transient one. The node counts it apart from staleness and raises an error
saying waiting will not help.

**A chat line is recoverable only while some node still keeps it.** Chat is
sequenced per author, and gaps are repaired by asking the author, or if they are gone or
no longer have the line, another node. A line nobody has is reported lost by name rather
than silently missing — every line is either delivered or named. Each node keeps 5000
lines (`-chat-history`, and in the apps' Settings), in a file `<state file>.chat`. Up to
64 missed lines come back in a gossip round, so after a long absence it takes a while.
Direct messages are never handed on.

**A removed map field still takes a little room** until the whole key is deleted: the
other nodes have to learn that it was removed.

**Keys must be text; values need not be.** A key, a set element or a chat line
that is not valid UTF-8 is refused with `422`. A value can be any bytes:

```bash
curl -X PUT --data-binary @icon.png localhost:8137/kv/icon
curl localhost:8137/kv/icon > copy.png
```

Listings and exports show such a value as base64 with `"enc":"b64"`, and the
screens as `(binary, N bytes)`, to be replaced by or saved as a [file](#files). While
`-allow-unencrypted` is set, writing one is refused with `409`.

**Clocks matter.** Packets carry a timestamp and are refused outside a ±30 s
window. A node whose clock is badly wrong is deaf, and Diag names clock skew
separately from a wrong key.

**The pre-shared key is one key for everybody.** Anyone who has it can read
everything and impersonate any node, unless you [decide who belongs](#17-deciding-who-belongs),
and can read packets recorded before they got it. State files, snapshots and exports are not encrypted unless you
[ask for it](#16-encrypted-storage). See DESIGN.md §11.

---

## 12. Quick reference

### `rezoagwe-discovery`

| Flag | Default | Meaning |
|---|---|---|
| `-node` | `:3137` | address to bind |
| `-advertise` | `-node` | address peers should use; `auto` asks the rendezvous |
| `-bootstrap` | `:9999` | rendezvous address, or a comma-separated list of seeds |
| `-cluster` | `rezoagwe` | cluster name; nodes only talk to their own |
| `-psk` | — | pre-shared key encrypting every packet |
| `-psk-accept` | — | a further key to accept, never used to send; may be repeated ([changing the key](#changing-the-key)) |
| `-psk-file` / `-psk-accept-file` / `-http-token-file` | — | the same, read from a file ([why](#keeping-keys-off-the-command-line)) |
| `-storage-key-file` / `-storage-key-old-file` | — | encrypt what is stored, and change that key ([encrypted storage](#16-encrypted-storage)) |
| `-allow-unencrypted` | `false` | also work with nodes from before encryption, during an [upgrade](#upgrading-a-cluster-from-before-encryption) |
| `-join` / `-join-file` | — | join a cluster with the code of an [invitation](#inviting-a-device), the first time |
| `-admin` | — | member id of an administrator, or `self`; only members they approve belong ([more](#17-deciding-who-belongs)) |
| `-nick` | `anon` | chat nickname |
| `-data` | config dir | state file; `-` disables persistence |
| `-durability` | `snapshot` | `snapshot`, `journal`, `journal-sync`, `disk`, or `disk-sync`; see [durability usage](#journal-durability) |
| `-http` | — | serve the HTTP gateway here, e.g. `:8080` |
| `-http-token` | — | require this bearer token on every request |
| `-web` | `false` | serve the [web page](#the-web-page); needs `-http` and a token |
| `-http-readonly` | `false` | refuse every mutating request |
| `-hooks` | — | a file with [commands to run when keys change](#running-something-when-a-key-changes) |
| `-http-tls-cert` / `-http-tls-key` | — | serve the gateway over TLS; `-http-tls-cert auto` [makes a certificate](#the-web-page) |
| `-max-value-bytes` | `0` | refuse values longer than this (0 = no limit) |
| `-max-keys` | `0` | refuse writes past this many live keys (0 = no limit) |
| `-chat-history` | `5000` | lines of chat to keep, at most 100000 (0 = only the recent 500) |
| `-repair-rate` | `0` | most bytes a second sent to repair peers (0 = no limit) |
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
| `-psk-accept` | — | a further key to accept; may be repeated |
| `-psk-file` / `-psk-accept-file` / `-storage-key-file` / `-storage-key-old-file` | — | as for a node |
| `-allow-unencrypted` | `false` | also answer nodes from before encryption |
| `-admin` / `-join` / `-join-file` | — | serve [only members](#a-rendezvous-only-for-members) |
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

### When the state will not load

Stop the node first. Then look, which changes nothing:

```bash
rezoagwectl inspect /var/lib/rezoagwe/node.json
```

It lists the files, what they hold, each damaged place with its offset, and what a
node would do if you started it. `-records` lists every intact record, and `-json`
gives the same for scripts. It reads state files, journals and disk logs of the Go
node, and the state files and journals of the desktop app.

To get back what can be read:

```bash
rezoagwectl recover /var/lib/rezoagwe/node.json recovered.json
```

The original stays as it is, and an existing file is never overwritten. Both
commands end with exit code `5` when something is missing. Keys in damaged records
come back as older records have them, or not at all; peers then send what they hold.

To use the result, move the original files out of the way (the state file, `.wal`,
`.writer` and the `.db` directory), put the new file under the old name, and check
that the node's user can read and write it. Leave `.members` where it is: it is the node's
member key, and without it the node has to be [approved](#17-deciding-who-belongs) again. Start one node from it, never one from
each: they would share an identity.

If the node has already started once on a broken state file, the original is beside
it as `….corrupt-…`. Point the commands at that name.

In a disk mode, one kind of damage does not stop the node: a broken record near the
end of the newest log file. The node copies the whole log to `….db.damaged-…`, leaves
out the broken part and carries on. Its diagnostics show a warning with the name of
the copy until the next start. Both commands read that copy, and you can delete it
once you no longer need it.

### Resumable Go watches

`GET /kv?watch=1&prefix=app/` emits SSE IDs on the initial `snapshot`, subsequent
`kv` events and resume `ready` events. Reconnect with `Last-Event-ID` set to the
last fully processed ID. `client.WatchFrom(prefix, cursor, stop)` exposes this in Go;
`WatchEvent.ID` carries the cursor, and retrying is up to the caller.
`client.Follow(ctx, options, handle)` retries by itself: it moves on only once
`handle` has returned, and marks a snapshot that replaces the baseline with
`Resnapshot`.

The node retains at most 2,048 events and approximately 8 MiB of payload. Cursors
are bound to the node and prefix. They stay good over a clean restart, for which the node
keeps the recent events in `<state file>.events`, but not over a crash. An expired, foreign or future
cursor returns HTTP 409 with `code: resnapshot_required`; reconnect without a
cursor and replace the baseline. A live consumer that overruns its 256-event
queue receives `dropped`, then `resnapshot`, and the stream closes. While the node runs, watch history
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
full value. Omitting `limit` preserves the existing array response.

An offset shifts when keys are added or removed between two pages. To read a store
that is changing, page by key: `GET /kv?after=&limit=100`, then pass the `next` of each answer
as the `after` of the following one until it is empty. A key that is there all
the time is returned exactly once. `contains=` keeps only keys with that text in them; such
a page can be short, or empty, and still have a `next`. The desktop, the web page and
`rezoagwectl ls` do this for you.

### Replication limits and bounded repair work

Hello messages advertise optional `limits.max_value_bytes` and `limits.max_keys`
on all three ports. Older peers can omit the field. Diagnostics explain unequal
limits and the possibility of permanent divergence. Repair skips SET values known
to exceed the destination's value limit, while still sending deletions. A peer's
key limit is diagnostic, not a reason to suppress updates to keys it already has.

Repairs wait in a queue per peer, and each queue is sent from on its own, so a slow
or stalled peer does not hold up the others. At most 1024 entries wait per peer;
later rounds find the rest again.

On a slow connection, set `-repair-rate` (or *Repair rate* in the apps' Settings) to
the most bytes a second repairs may use, for example half the upload speed. Peers
share it evenly. It does not limit new writes, chat, heartbeats or the first sync of
a joining node. A single value larger than the limit is still sent in one go.

`GET /diagnostics` lists the queues under `snapshot.repairs`, and the metrics are
`rezoagwe_repair_queued`, `rezoagwe_repair_bytes_total` and
`rezoagwe_anti_entropy_deferred_total`.

### Backup restore preview and selected apply

Desktop: Keys → Restore backup → choose a JSON export → inspect additions,
overwrites and deletions → select keys, or all of them → Restore selected keys. Compare full values on
demand. Deleting keys absent from the backup and restoring a different cluster
both require explicit options. Backup selection is capped at 64 MiB.

Android: Settings → Restore from a backup → Choose a backup → tap a key to compare
both values → tick keys, or all of them → Restore. The choice survives turning the
phone. The file may be up to 32 MiB. *Import into this profile* is still there, and
is a merge by version, not a restore.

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
four restore plans, and Android one. Plans expire after ten minutes. `POST
/restore/apply` is limited to 500 keys; larger restores run as jobs, below. A first Go restore preview returns up to 100 items;
subsequent pages use the requested limit. Electron restore pages contain 100 items.
Preview does not write data. Desktop restore apply is serialized with settings
changes so a profile cannot be replaced while its restore is still running.
Apply checks each key's exact local state, including
absence and tombstones; changed keys are reported and skipped. Applied entries
receive fresh local versions above observed peer clocks, then replicate normally.
Expired backup values become deletions. Reports include refusals, changed keys
and a post-restore consistency check. This is a sequence of guarded local writes,
not an all-or-nothing transaction or a guarantee against unseen concurrent writes.

### Large restores: progress, cancelling and results

A restore of any size runs as a job on the node. The apps always use one. With the CLI:

```bash
rezoagwectl restore -plan PREVIEW_ID -all            # follow it; Ctrl+C cancels
rezoagwectl restore -plan PREVIEW_ID -all -detach    # start it and return
rezoagwectl restore -jobs
rezoagwectl restore -job JOB_ID -status changed
rezoagwectl restore -job JOB_ID -cancel
rezoagwectl restore -job JOB_ID -results results.json
```

**Cancelling does not undo anything.** It stops before the next key; keys already
written stay, and the rest are listed as `not-attempted`. To continue, preview the
same file again: only what is still different is offered.

The report keeps two facts apart: how many keys were written on this node, and
whether every peer agrees afterwards. Peers that are slow or away catch up by
themselves, so "not every peer agrees yet" is not a failed restore. The CLI exits
with 4 in that case, and when any key was not written.

Per-key statuses are `rewritten`, `changed` (someone wrote it after the preview, so
it was skipped), `refused` (with the reason, such as a size limit), `pending` and
`not-attempted`. A saved results file lists key names but no values, and only its
owner can read it when the CLI or desktop creates it. The preview output does hold
values: treat a saved one like the backup itself.

One restore runs at a time on a node. Closing the desktop or phone dialog does not
stop it, but quitting the app or stopping the node cancels it. Settings cannot be
applied while one runs. The last four jobs are kept until the node restarts, on the
phone only the latest.

## 15. Encryption, and changing the key

Every packet is encrypted with a key made from the cluster name and the
pre-shared key. **Set a pre-shared key**: without one the key comes from the
cluster name, which anybody can guess. A long random one is best:

```bash
openssl rand -base64 32
```

### Upgrading a cluster from before encryption

An upgraded node does not talk to one that is not, unless it is told to. To
upgrade without splitting the cluster:

1. Upgrade the nodes and every rendezvous one at a time, each with
   `-allow-unencrypted` added (*Allow nodes that do not encrypt yet* in the
   apps' Settings). Old and new nodes keep working together.
2. When all are upgraded, the diagnostics stop saying *N node(s) do not encrypt
   yet* and say *Unencrypted packets are still allowed*.
3. Restart each without `-allow-unencrypted`, one at a time.

Until step 3 what goes to an old node can be read on the network, and values that
are not text cannot be written. Upgrading everything at once needs none of this.

The key fingerprint of an upgraded node differs from an old one's, with the same
settings. Compare it between upgraded nodes.

### Changing the key

**With an administrator** ([deciding who belongs](#17-deciding-who-belongs)) it is one step,
on their node:

```bash
rezoagwectl change-key
rezoagwectl key             # who does not have it yet
```

In the apps it is *Change the key* on the Peers screen, in chat `/changekey`. Members that
are here have the new key within seconds, the others when they return, and nobody else gets
it. Nothing restarts and nobody loses anybody.

* A node from before this version keeps the old key, and the diagnostics name it. Upgrade it.
* A rendezvous gets the new key only if it [knows the members](#a-rendezvous-only-for-members).
  Otherwise restart it with the new key, which the apps show in Settings, or run it in the
  app of a member.
* The nodes keep the new key beside their state file, so leave `-psk` as it is, or drop it.
  A *different* `-psk` counts as changed by hand. With `-data -` nothing is kept, and the
  node needs the new one.

**Without an administrator** it takes three passes over every node and every rendezvous, one at a time; nobody loses
anybody on the way. From `old` to `new`:

| Pass | Flags | In the apps' Settings |
|---|---|---|
| 1 | `-psk old -psk-accept new` | key `old`, *another key to accept* `new` |
| 2 | `-psk new -psk-accept old` | key `new`, *another key to accept* `old` |
| 3 | `-psk new` | key `new`, *another key to accept* empty |

Finish a pass on every machine before starting the next. During pass 2 the
diagnostics count the nodes that *use another accepted key*; when they say *No node
uses the other accepted key*, start pass 3. A node that was away during the change
has to be given the new key when it comes back.

If the old key has leaked, somebody may have recorded packets and can read those. Only what
is sent after the change (after pass 3, by hand) is safe from them.

### Keeping keys off the command line

Every user of a machine can read the arguments of every program on it. Give keys in a
file or in the environment instead:

```bash
openssl rand -base64 32 > psk; chmod 600 psk
rezoagwe-discovery -psk-file psk …
REZOAGWE_PSK="$(cat psk)" rezoagwe-discovery …      # the same
```

| Flag | Environment |
|---|---|
| `-psk-file` | `REZOAGWE_PSK` |
| `-psk-accept-file` | `REZOAGWE_PSK_ACCEPT` |
| `-storage-key-file` | `REZOAGWE_STORAGE_KEY` |
| `-storage-key-old-file` | `REZOAGWE_STORAGE_KEY_OLD` |
| `-http-token-file` | `REZOAGWE_HTTP_TOKEN` |
| `-join-file` | `REZOAGWE_JOIN` |

A file holds the key on one line. Flags win over the environment. The systemd packages
read `/etc/default/rezoagwe-discovery` and `rezoagwe-bootstrap`, which only root can
read; put the variables there.

## 16. Encrypted storage

Everything a node stores is readable by whoever can read its files: values, chat, the
rendezvous roster, snapshots. A storage key encrypts all of it:

```bash
openssl rand -base64 32 > storage-key; chmod 600 storage-key
rezoagwe-discovery -storage-key-file storage-key …
rezoagwe-bootstrap -storage-key-file storage-key …
```

What is already stored is encrypted at that start, in every `-durability` mode. Each
node can have a key of its own; it is never sent anywhere.

**Keep a copy of the key somewhere else.** Without it the files cannot be opened, by
anyone. A new node fills up again from the others, but what only this one held is lost.
Where the key is kept matters too: beside the data, on the same disk, it protects
against little more than a copied file.

In the apps, turn on *Encrypt stored data* in Settings. The app makes the key and keeps
it in the system's secret storage (the Android Keystore, or the desktop's keyring);
*Copy recovery key* gives you the copy to keep.

### Changing the key, or turning it off

| To | Start once with |
|---|---|
| change the key | `-storage-key-file new -storage-key-old-file old` |
| stop encrypting | `-storage-key-old-file old` |

Both rewrite everything at that start; afterwards the old key is not needed for the
state files. Snapshots are not rewritten, so keep the old key for as long as you keep
them.

### When a node says its data is encrypted

`encrypted, and no key was given` and `encrypted with another key` stop the start, and
nothing is changed. Start it with the right key. In the apps the diagnostics say *The
stored data is locked*:

* If the desktop's keyring was locked, unlock it and start the node again.
* Otherwise stop both services and enter the recovery key in Settings.
* Without the key, *Set locked data aside* renames the files, and the node starts empty
  under a new identity.

`rezoagwectl inspect` and `recover` take the key with `-storage-key-file`.

### Old copies

Files from before stay readable: `.corrupt-…`, `.migrated-…`, `.retired-…` and
`.damaged-…` copies, the original of a state that moved into a profile, and earlier
snapshots. The diagnostics list them as *older file(s) are not encrypted*. Delete them
when you are sure nothing in them is needed. A deleted file can still be recovered from
many disks; encrypting the whole disk is the answer to that.

## 17. Deciding who belongs

By default everybody with the pre-shared key belongs, and any of them can write under
another's name. With an **administrator**, nobody belongs until they are approved, each
node signs what it sends, and you can shut out one lost phone without changing the key on
all the others.

Every node has a **member id**, 32 letters and digits made from a key only it has:

```bash
rezoagwectl members          # "this node: 3f0c…"
```

In the apps it is on the Peers screen, in chat `/members` shows it.

### Turning it on

1. Upgrade every node to a version that has this, and finish any upgrade that uses
   `-allow-unencrypted`. Nodes from before it are refused from step 2 on.
2. Pick the administrator's node and restart it with `-admin self`. Everybody else now
   shows up there as asking to join, and gets nothing until you approve them, so do the
   next step right away.
3. Approve them, each after comparing the member id with what that device shows:

   ```bash
   rezoagwectl members
   rezoagwectl approve 3f0c81        # the start of the id is enough
   ```

4. Restart every other node with `-admin <the administrator's member id>`. In the apps
   it is *Administrators* in Settings. **A node without it still lets everybody in**; the
   diagnostics on the others say *N member(s) check nobody* until none is left.

5. If the administrator's diagnostics then say *N key(s) are not signed by a member*, run
   `rezoagwectl vouch` there, once ([why](#who-wrote-a-value)).

A node added later comes in with an invitation, below. Or it gets the same `-admin` and key, and
then your approval; until then it says that it is waiting, and refuses writes.

### Inviting a device

On the administrator's node, for one device each:

```bash
rezoagwectl invite                 # a code, and the same as a QR code
rezoagwectl invite -read-only -valid 1h
rezoagwectl invites ; rezoagwectl uninvite 5d1f09aa
```

On the new device, one of:

* **A phone**: point its camera at the QR code and open the link, or paste the code under
  *Join a cluster* in Settings. The app asks before it does anything.
* **The desktop client**: paste it under *Join a cluster* in Settings.
* **A Go node**: `rezoagwe-discovery -join 'rezoagwe:…'`, once. Later starts need no key,
  administrator or seed, only `-cluster`, as long as the state file and `<state file>.members`
  are there. Leaving `-join` in place does no harm either.

In the apps, *Invite a device* is on the administrator's Peers screen, on the web page under
*Members*, in chat it is `/invite [reader|rendezvous]`, which puts the code into the activity feed.

* A code works **once**, for a day unless you say otherwise. Whoever has it first gets in, so hand
  it over like a key, and look at `rezoagwectl members` afterwards.
* The node that made it has to be running and reachable. If the new device is on another
  network, say where: `rezoagwectl invite -address home.example.org:3137`.
* The clocks of the two may differ by half a minute at most.
* An app that joins keeps what it had under the name of its old cluster.

### A rendezvous only for members

By default a rendezvous tells anybody with the pre-shared key where the nodes are. To have it tell only
members, invite it and start it with the code, once:

```bash
rezoagwectl -rendezvous invite
rezoagwe-bootstrap -join 'rezoagwe:…'
```

One that runs already can be restarted with `-admin <the administrator's member id>` instead, and
then be approved like a node. In the apps it is *Rendezvous only for members* in Settings. It
then also takes part in [changing the key](#changing-the-key). Do this when every node is upgraded
and names the administrator: it answers no others.

### Read-only and removed members

```bash
rezoagwectl approve 3f0c81 -read-only
rezoagwectl remove 3f0c81
rezoagwectl approve 3f0c81                 # back in, with all rights
```

A read-only member sees everything and can chat; its writes are refused by itself and by
every other node. In the apps the buttons are on the administrator's Peers screen, in chat
the commands are `/approve <member> [reader]` and `/remove <member>`. Other nodes follow
within seconds, one that is switched off when it comes back.

**Removing does not take back what the device already has**: its copy of the data, and the
pre-shared key. It gets nothing new, but with the key it could read packets somebody
records. So change the key along with it:

```bash
rezoagwectl -change-key remove 3f0c81
```

In the apps that is the checkbox when you remove somebody, in chat `/remove <member> key`. A
removed device can only come back when you approve it again or with an invitation made later.

### Who wrote a value

Every value is signed by the node that wrote it and keeps that signature wherever it goes.
With an administrator, a node refuses values no member signed, whoever sends them, so a
member cannot alter what others wrote or make something up in their name.

```bash
rezoagwectl signer config/mode    # signed by alice (member 3f0c…)
```

In the apps and the terminal UI it is above a key's history. A counter or a set shows who
signed it last, not who made each change.

Values from before this version are not signed. They stay readable where they are, but other
nodes do not get them. Look at what the diagnostics name, and if you believe it, sign it as
your node's own, on one node that may write:

```bash
rezoagwectl vouch                 # everything no member signed
rezoagwectl vouch config/mode     # or only this
```

In the apps it is *Sign them* on the Peers screen, in chat `/vouch`. Nobody can tell
afterwards who wrote those values first.

### Who may change which keys

An administrator can keep some keys to certain members. A rule covers all keys that start
the same way:

```bash
rezoagwectl rule config/ admins            # only administrators
rezoagwectl rule sensors/ 3f0c81 77ab02    # these two, and administrators
rezoagwectl rule config/public/ anyone     # everybody who may write
rezoagwectl rule config/ off               # end it
rezoagwectl rules                          # what holds now
```

If several fit a key, **only the longest one counts**: above, `config/public/x` is
open to everybody although `config/` is not. `rezoagwectl rule "" admins` covers every key without a rule of its own. In the
apps and on the web page the rules are with the members on the administrator's node, in chat it is
`/rule config/ admins`.

A write that is not allowed is refused at once, with the reason, and every node refuses it from
others too. What was there before stays: the administrator's node signs the values it has
under the prefix as its own, and says how many. So **check that this node is up to date** when you set a
rule (`rezoagwectl check`): what other nodes hold under it and this one does not no longer counts.

* **Upgrade every node first.** Older ones neither know nor obey rules. The diagnostics name them.
* **Rules hide nothing.** Every member can read every key, whatever the rule. For that there are private values:

### Who can read which values

An administrator can also say who can read the values of the keys that start with something. The other nodes store them
encrypted and pass them on, and cannot read them:

```bash
rezoagwectl private hr/ 3f0c81 77ab02      # these two, and administrators
rezoagwectl private hr/ admins             # only administrators
rezoagwectl private hr/ off                # everybody again
rezoagwectl private                        # what is private now
```

In the apps and on the web page it is *Who can read what*, with the members on the administrator's node, in chat
`/private hr/ admins`. The values that are there are encrypted at once. As with rules, only the longest beginning that fits
a key counts. Administrators can always read. Somebody who may write but not read can replace a value without seeing it; use a
[rule](#who-may-change-which-keys) as well if they should not.

* **Upgrade every node first**, and let everybody who shall read connect to the administrator's node once.
* **Taking a reader away protects what is written afterwards.** What their device has read or stored, it has. If it was a
  password, change the password. [Removing a member](#read-only-and-removed-members) takes them out of all the readers too.
* **Names of keys stay visible**, as do sizes, times and who wrote a value. Put nothing secret into a name.
* Counters, sets and maps cannot be private.
* Exports and snapshots hold private values as the node stores them, encrypted. To read them again it takes the key of a reader or
  administrator, so back up `<state file>.members` of at least two of those.

### More than one administrator, and losing one

Name several: `-admin 3f0c…,77ab…`, the same on every node. If the only administrator is
lost, name another node as administrator on every node, and approve everybody again. A
decision counts for as long as whoever made it is named. What the lost administrator wrote
itself then has no known signer: [vouch for it](#who-wrote-a-value).

The node's key is in `<state file>.members`. Back it up with the state file, above all the
administrator's, and keep it secret: whoever has it *is* that member. With `-data -` a node
gets a new key at every start and has to be approved every time.

### What it does not protect against

* A member with write access who writes something false, or deletes what is right, in its own
  name, under any key that [no rule](#who-may-change-which-keys) keeps from it. You can see
  who it was. So give write access only to devices you trust.
* A rendezvous that does not [know the members](#a-rendezvous-only-for-members) tells anybody
  with the pre-shared key who is where.
