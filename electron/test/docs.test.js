'use strict';

const test = require('node:test');
const assert = require('node:assert/strict');
const fs = require('node:fs');
const path = require('node:path');

const ELECTRON = path.join(__dirname, '..');
const REPO = path.join(ELECTRON, '..');
const read = (p) => fs.readFileSync(path.join(REPO, p), 'utf8');

const DOCS = ['README.md', 'DESIGN.md', 'ROADMAP.md', 'MANUAL.md', 'android/README.md', 'electron/README.md'];

/**
 * Documentation, checked the way code is.
 *
 * Everything asserted here is a claim a reader will act on: a command they will
 * type, a file they will open, a table they will trust instead of reading the
 * source. Prose rots quietly — the Android README still said the app had never
 * run on a phone months after it had — so the claims that *can* be mechanically
 * tied to the code are tied to it here.
 */

/** The targets a Makefile actually defines. */
function targetsOf(makefile) {
  const src = read(makefile);
  return new Set([...src.matchAll(/^\.PHONY:\s*(.+)$/gm)].flatMap((m) => m[1].trim().split(/\s+/)));
}

/**
 * Every `make <target>` a document tells the reader to *run*.
 *
 * Only code — fenced blocks and inline spans — counts: prose says things like
 * "make replays fail closed", and a checker that reads those is a checker
 * nobody can leave switched on.
 */
function invocations(doc) {
  const lines = read(doc).split('\n');
  const found = [];
  let inFence = false;
  let paragraph = '';
  for (const line of lines) {
    if (line.startsWith('```')) {
      inFence = !inFence;
      continue;
    }
    paragraph = line.trim() === '' ? '' : `${paragraph} ${line}`;
    // Inside a fence the whole line is a command; outside it, only the parts
    // wrapped in backticks are.
    const code = inFence ? line : [...line.matchAll(/`([^`]+)`/g)].map((m) => m[1]).join(' ; ');
    for (const m of code.matchAll(/\bmake\s+(?:-C\s+(\S+)\s+)?([a-z][a-z0-9_.-]*)/g)) {
      found.push({ dir: m[1] || null, target: m[2], context: paragraph });
    }
  }
  return found;
}

test('every make target the docs tell you to run exists', () => {
  const rootTargets = targetsOf('Makefile');
  const electronTargets = targetsOf('electron/Makefile');
  let checked = 0;

  for (const doc of DOCS) {
    const home = doc.startsWith('electron/') ? electronTargets : rootTargets;
    for (const { dir, target, context } of invocations(doc)) {
      checked++;
      // A doc may point the reader at the other Makefile, as electron/README.md
      // does when it lists what the repository root offers.
      const fromRoot = /repository root|from the root/i.test(context) || target.startsWith('electron-');
      const targets = dir ? targetsOf(path.join(dir, 'Makefile')) : fromRoot ? rootTargets : home;
      assert.ok(targets.has(target), `${doc} says "make ${dir ? `-C ${dir} ` : ''}${target}", which no Makefile defines`);
    }
  }
  // A silent pass because the extraction stopped matching would be worse than a
  // failure, so the checker proves it still finds the commands.
  assert.ok(checked > 20, `only ${checked} make commands found in the docs`);
});

test('the help each Makefile prints describes targets and variables it has', () => {
  // `make help` is the documentation most people read, and it is the copy most
  // likely to be left behind: it once offered "make shots DIR=…" for a variable
  // called SHOTS_DIR.
  for (const makefile of ['Makefile', 'electron/Makefile']) {
    const src = read(makefile);
    const targets = targetsOf(makefile);
    const variables = new Set([...src.matchAll(/^([A-Z_]+)\s*[:?]?=/gm)].map((m) => m[1]));
    const help = [...src.matchAll(/@echo "([^"]*)"/g)].map((m) => m[1]).join('\n');
    assert.ok(help.length > 100, `${makefile} prints no help worth checking`);

    for (const m of help.matchAll(/\bmake\s+([a-z][a-z0-9_.-]*)/g)) {
      assert.ok(targets.has(m[1]), `${makefile}'s help offers "make ${m[1]}", which it does not define`);
    }
    // "make run | dev" and "make deb-arm64 | deb-armhf | debs" list alternatives.
    for (const m of help.matchAll(/\|\s*([a-z][a-z0-9_-]*)/g)) {
      assert.ok(targets.has(m[1]), `${makefile}'s help offers "${m[1]}", which it does not define`);
    }
    for (const m of help.matchAll(/\b([A-Z][A-Z_]+)=/g)) {
      assert.ok(variables.has(m[1]), `${makefile}'s help mentions ${m[1]}=, which it never defines`);
    }
  }
});

test('every npm script the docs mention is defined', () => {
  const scripts = new Set(Object.keys(JSON.parse(read('electron/package.json')).scripts));
  for (const doc of DOCS) {
    for (const m of read(doc).matchAll(/npm run ([a-z][a-z0-9:-]*)/g)) {
      assert.ok(scripts.has(m[1]), `${doc} says "npm run ${m[1]}", which package.json does not define`);
    }
  }
});

test('every file a document links to or names in a layout tree is really there', () => {
  for (const doc of DOCS) {
    const dir = path.dirname(path.join(REPO, doc));
    const src = read(doc);
    for (const m of src.matchAll(/\]\(([^)]+)\)/g)) {
      const target = m[1];
      if (/^(https?:|#|mailto:)/.test(target)) continue;
      const [file] = target.split('#');
      assert.ok(fs.existsSync(path.resolve(dir, file)), `${doc} links to ${target}, which does not exist`);
    }
  }
});

test('the layout tree in each README names files that exist', () => {
  const trees = [
    ['electron/README.md', ELECTRON],
    ['android/README.md', path.join(REPO, 'android', 'app', 'src', 'main', 'java', 'com', 'nexusriot', 'rezoagwe')],
  ];
  for (const [doc, base] of trees) {
    const src = read(doc);
    // Lines of a box-drawing tree that name a file with an extension.
    for (const m of src.matchAll(/^[│├└─\s]+([A-Za-z0-9_.-]+\.(?:js|mjs|kt|sh|json))\s{2,}/gm)) {
      const name = m[1];
      const hits = [];
      const walk = (dir) => {
        for (const entry of fs.readdirSync(dir, { withFileTypes: true })) {
          if (entry.name === 'node_modules' || entry.name === 'build' || entry.name.startsWith('.')) continue;
          const full = path.join(dir, entry.name);
          if (entry.isDirectory()) walk(full);
          else if (entry.name === name) hits.push(full);
        }
      };
      walk(base);
      assert.ok(hits.length > 0, `${doc} lists ${name} in its layout, which is not in the tree`);
    }
  }
});

test('the message kinds in DESIGN.md are the ones on the wire', () => {
  // The table is what a second implementation is written from; a kind that
  // drifted here would be read as protocol.
  const { Kind } = require('../src/proto/wire');
  const design = read('DESIGN.md');
  const documented = new Map();
  for (const m of design.matchAll(/^\|\s*(\d+)\s*\|\s*`(\w+)`\s*\|/gm)) documented.set(m[2], Number(m[1]));
  assert.ok(documented.size >= 14, `only ${documented.size} message kinds documented`);

  const actual = new Map();
  for (const [name, value] of Object.entries(Kind)) {
    // KV_BATCH in code is KVBatch in the table: compare on letters alone.
    actual.set(name.replace(/_/g, '').toLowerCase(), value);
  }
  for (const [name, value] of documented) {
    const key = name.toLowerCase();
    assert.ok(actual.has(key), `DESIGN.md documents a message kind "${name}" that the codec does not define`);
    assert.equal(actual.get(key), value, `DESIGN.md gives ${name} the wrong number`);
  }
  assert.equal(documented.size, actual.size, 'a message kind exists that DESIGN.md never documents');
});

// The JS check above only holds two of the three implementations together. The
// Kotlin table drifted from DESIGN.md's once already — two kinds allocated by
// the consistency check existed in Go and JS and not in Kotlin, so a packet
// either of them sent was labelled "unknown" on a phone.
test('the message kinds in DESIGN.md are the ones the Kotlin port defines', () => {
  const kotlin = read('android/app/src/main/java/com/nexusriot/rezoagwe/proto/Wire.kt');
  const block = kotlin.slice(kotlin.indexOf('object Kind {'), kotlin.indexOf('fun name('));
  const defined = new Map();
  for (const m of block.matchAll(/const val ([A-Z_]+): Byte = (\d+)/g)) {
    defined.set(m[1].replace(/_/g, '').toLowerCase(), Number(m[2]));
  }

  const design = read('DESIGN.md');
  const documented = new Map();
  for (const m of design.matchAll(/^\|\s*(\d+)\s*\|\s*`(\w+)`\s*\|/gm)) documented.set(m[2], Number(m[1]));

  for (const [name, value] of documented) {
    const key = name.toLowerCase();
    assert.ok(defined.has(key), `DESIGN.md documents kind "${name}" that Wire.kt does not define`);
    assert.equal(defined.get(key), value, `Wire.kt gives ${name} the wrong number`);
  }
  assert.equal(defined.size, documented.size, 'Wire.kt defines a kind DESIGN.md never documents');
});

test('the HTTP gateway table in DESIGN.md matches the routes the Go server registers', () => {
  const go = read('pkg/discovery/httpapi/httpapi.go');
  const routes = new Set();
  for (const m of go.matchAll(/mux\.HandleFunc\("(\w+) ([^"]+)"/g)) {
    routes.add(`${m[1]} ${m[2].replace(/\{[^}]+\}/, '{key}')}`);
  }
  // The web page is not on the mux: it is served before the token is asked for.
  if (/HasPrefix\(path, "\/ui\/"\)/.test(read('pkg/discovery/httpapi/web.go'))) routes.add('GET /ui/');
  const design = read('DESIGN.md');
  const table = design.slice(design.indexOf('## 8. HTTP gateway'), design.indexOf('## 9.'));
  const documented = new Set();
  for (const m of table.matchAll(/^\|\s*`(GET|PUT|POST|DELETE)`\s*\|\s*`([^`]+)`/gm)) {
    documented.add(`${m[1]} ${m[2].replace(/\{[^}]+\}/, '{key}')}`);
  }
  // The table folds "GET /chat; POST sends" into one row, so it is a subset.
  for (const route of documented) {
    assert.ok(routes.has(route), `DESIGN.md documents ${route}, which the server does not serve`);
  }
  for (const route of routes) {
    const [method, urlPath] = route.split(' ');
    const mentioned = [...documented].some((d) => d.endsWith(` ${urlPath}`));
    assert.ok(mentioned, `the server serves ${method} ${urlPath}, which DESIGN.md never documents`);
  }
});

test('the chat commands in the README are the ones the engines answer', () => {
  // Three implementations share this vocabulary; the README is where a user
  // reads it, so it has to be the same list.
  const engine = read('electron/src/core/node-engine.js');
  const from = engine.indexOf('commands: ');
  const help = engine.slice(from, engine.indexOf(');', from));
  const fromEngine = new Set([...help.matchAll(/\/(\w+)/g)].map((m) => m[1]));
  assert.ok(fromEngine.size >= 9, `only ${fromEngine.size} commands read out of the help text`);
  const readme = read('README.md');
  const section = readme.slice(readme.indexOf('### Chat commands'), readme.indexOf('### HTTP gateway'));
  const documented = new Set([...section.matchAll(/`\/(\w+)/g)].map((m) => m[1]));

  for (const command of fromEngine) {
    assert.ok(documented.has(command), `/${command} is a command but the README never lists it`);
  }
  for (const command of documented) {
    if (command === 'help') continue; // the engine answers it without listing itself
    assert.ok(fromEngine.has(command), `the README documents /${command}, which no engine answers`);
  }
});

test('the TUI hotkey table matches the keys the controller binds', () => {
  const controller = read('pkg/discovery/controller/controller.go');
  const bound = new Set([...controller.matchAll(/case '(.)':/g)].map((m) => m[1]));
  const readme = read('README.md');
  const table = readme.slice(readme.indexOf('### Hotkeys'), readme.indexOf('### Chat commands'));
  const documented = new Set();
  for (const row of table.split('\n')) {
    if (!row.startsWith('|')) continue;
    const keys = row.slice(0, row.indexOf('|', 1) + 1);
    for (const m of keys.matchAll(/`([A-Za-z?/])`/g)) documented.add(m[1]);
  }

  for (const key of bound) {
    assert.ok(documented.has(key), `the TUI binds "${key}", which the README's hotkey table omits`);
  }
  for (const key of documented) {
    assert.ok(bound.has(key), `the README documents the hotkey "${key}", which nothing binds`);
  }
});

test('the CLI flags the README shows are flags the binaries accept', () => {
  const flags = (file) => new Set(
    [...read(file).matchAll(/flag\.\w+\("([a-z-]+)"/g)].map((m) => m[1]),
  );
  const discovery = flags('cmd/discovery/discovery.go');
  const bootstrap = flags('cmd/bootstrap/bootstrap.go');
  const readme = read('README.md');
  const usage = readme.slice(readme.indexOf('### Usage'), readme.indexOf('### Desktop app'));

  for (const m of usage.matchAll(/rezoagwe-(bootstrap|discovery)([^\n`]*)/g)) {
    const known = m[1] === 'bootstrap' ? bootstrap : discovery;
    for (const flag of m[2].matchAll(/-([a-z-]+)/g)) {
      assert.ok(known.has(flag[1]), `the README passes -${flag[1]} to rezoagwe-${m[1]}, which has no such flag`);
    }
  }
});

test('DESIGN.md sections are numbered in order and its own links resolve', () => {
  const design = read('DESIGN.md');
  const headings = [...design.matchAll(/^## (\d+)\. (.+)$/gm)];
  headings.forEach((h, i) => {
    assert.equal(Number(h[1]), i + 1, `DESIGN.md jumps to section ${h[1]} ("${h[2]}") where ${i + 1} was expected`);
  });
  // GitHub lowercases, drops anything but letters, digits, spaces and hyphens,
  // then turns each remaining space into a hyphen — so "A & B" keeps the gap the
  // "&" left behind and anchors as "a--b".
  const slug = (num, title) => `#${num.replace(/\./g, '')}-${title.toLowerCase()
    .replace(/[^a-z0-9 -]/g, '').replace(/ /g, '-')}`;
  // Subsections count. Collecting only "## N." meant every link to a "### N.M"
  // heading failed the moment one was written, however correct it was — the
  // check could only ever say "not a heading there" about a heading that was
  // right in front of it.
  const subsections = [...design.matchAll(/^### (\d+\.\d+) (.+)$/gm)];
  const anchors = new Set([
    ...headings.map((h) => slug(h[1], h[2])),
    ...subsections.map((h) => slug(h[1], h[2])),
  ]);
  for (const doc of DOCS) {
    for (const m of read(doc).matchAll(/\]\((?:DESIGN\.md)?(#[\w-]+)\)/g)) {
      if (!m[0].includes('DESIGN.md')) continue;
      assert.ok(anchors.has(m[1]), `${doc} links to DESIGN.md${m[1]}, which is not a heading there`);
    }
  }
});

test('the environment variables the docs offer are read by the scripts', () => {
  // A knob that was renamed in the script and kept in the README is worse than
  // an undocumented one: it looks supported and does nothing.
  const sources = ['scripts/e2e.sh', 'scripts/common.sh', 'e2e/docker-compose.yml']
    .filter((f) => fs.existsSync(path.join(REPO, f)))
    .map(read)
    .join('\n');
  assert.ok(sources.length > 100, 'the e2e scripts are missing');

  const readme = read('README.md');
  const section = readme.slice(readme.indexOf('### End-to-end tests'), readme.indexOf('### Debian packages'));
  const documented = new Set([...section.matchAll(/\b(E2E_[A-Z_]+|KEEP_STACK)=/g)].map((m) => m[1]));
  assert.ok(documented.size >= 2, `only ${documented.size} e2e variables documented`);
  for (const name of documented) {
    // A whole-word match: "E2E_LATE_JOIN" is a substring of "E2E_LATE_JOIN_SEC",
    // so `includes` would wave a truncated name through.
    assert.match(sources, new RegExp(`\\b${name}\\b`), `README.md offers ${name}=, which no e2e script reads`);
  }
});

test('no document still claims the Android app has never run on hardware', () => {
  // The claim outlived the run by months, which is exactly why it is pinned.
  for (const doc of DOCS) {
    const src = read(doc);
    assert.ok(!/not yet on a physical phone/i.test(src), `${doc} still says the app has not run on a phone`);
    assert.ok(!/not on a phone yet/i.test(src), `${doc} still says the app has not run on a phone`);
  }
});

// The flag check above runs one way only: it catches a README that offers a
// flag the binary dropped, and misses a flag the binary grew that no document
// mentions. `-timeout` and `-version` sat undocumented for several releases
// because nothing looked in this direction.
test('DESIGN.md documents every flag the binaries define, and no others', () => {
  const design = read('DESIGN.md');
  const ref = design.slice(design.indexOf('## 15. Command-line reference'));
  assert.ok(ref.length > 500, 'DESIGN.md no longer has a command-line reference');

  // One table per binary, in the order the section presents them.
  const tables = ref.split(/^### /m).slice(1);
  const documented = (heading) => {
    const table = tables.find((t) => t.startsWith(heading));
    assert.ok(table, `DESIGN.md §15 has no table for ${heading}`);
    return new Set([...table.matchAll(/^\|\s*`-([a-z-]+)`/gm)].map((m) => m[1]));
  };
  const defined = (file) => {
    const src = read(file);
    const names = [...src.matchAll(/flag\.\w+\("([a-z-]+)"/g)].map((m) => m[1]);
    // pkg/secret defines these: a key, and the file it can be read from.
    for (const m of src.matchAll(/secret\.NewFlag\(flag\.CommandLine, \w+, "([a-z-]+)"/g)) names.push(`${m[1]}-file`);
    if (src.includes('secret.Accept(')) names.push('psk-accept', 'psk-accept-file');
    return new Set(names);
  };

  // Every binary the repository builds, not just the two that were here
  // first: rezoagwectl shipped with eight flags and no entry in this section
  // at all, and the loop below could not notice because its name was not in
  // this list. A new cmd/ directory has to be added here as well.
  const built = fs.readdirSync(path.join(REPO, 'cmd')).sort();
  assert.deepEqual(built, ['bootstrap', 'ctl', 'discovery'],
    'the set of binaries changed — add the new one to DESIGN.md §15 and to this list');

  for (const [heading, source] of [
    ['`rezoagwe-discovery`', 'cmd/discovery/discovery.go'],
    ['`rezoagwe-bootstrap`', 'cmd/bootstrap/bootstrap.go'],
    ['`rezoagwectl`', 'cmd/ctl/ctl.go'],
  ]) {
    const docs = documented(heading);
    const code = defined(source);
    for (const flag of code) {
      assert.ok(docs.has(flag), `${source} accepts -${flag}, which DESIGN.md §15 never documents`);
    }
    for (const flag of docs) {
      assert.ok(code.has(flag), `DESIGN.md §15 documents -${flag} for ${heading}, which it does not accept`);
    }
  }
});

// The two checks above hold DESIGN.md to the JavaScript and Kotlin ports. Go is
// the reference implementation and was the one nothing compared the table to,
// which is how its constant for kind 12 came to be the only name in the project
// that was not the documented one.
test('the message kinds in DESIGN.md are the ones the Go codec defines', () => {
  const go = read('pkg/proto/wire.go');
  const block = go.slice(go.indexOf('const ('), go.indexOf('// String names the kind'));
  const defined = new Map();
  for (const m of block.matchAll(/Kind(\w+)\s+MessageKind\s*=\s*(\d+)/g)) {
    defined.set(m[1].toLowerCase(), Number(m[2]));
  }
  assert.ok(defined.size >= 14, `only ${defined.size} kinds found in wire.go`);

  const design = read('DESIGN.md');
  const documented = new Map();
  for (const m of design.matchAll(/^\|\s*(\d+)\s*\|\s*`(\w+)`\s*\|/gm)) documented.set(m[2], Number(m[1]));

  for (const [name, value] of documented) {
    const key = name.toLowerCase();
    assert.ok(defined.has(key), `DESIGN.md documents kind "${name}" that wire.go does not define`);
    assert.equal(defined.get(key), value, `wire.go gives ${name} the wrong number`);
  }
  assert.equal(defined.size, documented.size, 'wire.go defines a kind DESIGN.md never documents');
});

/**
 * The chart, which is the one document nothing used to check.
 *
 * It is an image, so it rots invisibly: the previous export said "protobuf",
 * "no auth" and "no anti-entropy" for four releases after all three stopped
 * being true, and a reader who trusts a picture has no way to tell. These are
 * the claims in it that can be tied to the code.
 */
test('the chart names every message kind and contradicts none of the protocol', () => {
  const chart = read('rezo_agwe.drawio');
  const { Kind } = require('../src/proto/wire');

  for (const [name, value] of Object.entries(Kind)) {
    // The diagram writes the numbers and the CamelCase names the table uses.
    const camel = name.split('_').map((w) => w[0] + w.slice(1).toLowerCase()).join('');
    assert.ok(
      new RegExp(`\\b${camel}\\b`, 'i').test(chart),
      `the chart never mentions ${camel} (kind ${value})`,
    );
  }

  // Claims the chart used to make that the protocol outgrew.
  for (const stale of [/protobuf/i, /no auth\b/i, /plaintext/i, /wire v2/i, /no anti-entropy/i, /Pre-PoC/i]) {
    assert.ok(!stale.test(chart), `the chart still claims ${stale} — re-export it: make chart`);
  }
  // And the ones it must keep making, since they are the reason for the picture.
  for (const claim of [/wire v3/i, /XAES-256-GCM/i, /anti-entropy/i, /last-write-wins/i]) {
    assert.match(chart, claim, 'the chart no longer explains how the protocol works');
  }
});

test('every document agrees on how many implementations there are', () => {
  // The chart said "four implementations of one protocol" and "The same node,
  // four times over" while drawing three boxes — and its own footer said "all
  // three fold the same store". Nothing caught it: the kind table and the
  // staleness regexes above both passed, because a wrong *count* contradicts no
  // single claim. A reader who trusts a picture went looking for a fourth port.
  const ports = ['', 'android', 'electron'].filter((dir) => (
    dir === ''
      ? fs.existsSync(path.join(REPO, 'cmd', 'discovery'))
      : fs.existsSync(path.join(REPO, dir, 'src')) || fs.existsSync(path.join(REPO, dir, 'app'))
  ));
  assert.equal(ports.length, 3, 'the set of implementations changed — update the docs and this test');

  const words = ['zero', 'one', 'two', 'three', 'four', 'five'];
  const want = words[ports.length];
  const wrong = words.filter((w) => w !== want && w !== 'one');

  const chart = read('rezo_agwe.drawio');
  for (const phrase of ['implementations of one protocol', 'times over']) {
    const found = new RegExp(`(\\w+)\\s+${phrase}`, 'i').exec(chart);
    assert.ok(found, `the chart no longer says "<n> ${phrase}"`);
    assert.equal(
      found[1].toLowerCase(), want,
      `the chart says "${found[1]} ${phrase}" but the repository has ${ports.length} implementations`,
    );
  }

  // And the prose must not drift the other way. Quoted spans are skipped:
  // these documents routinely quote a claim they used to make wrongly ("the
  // picture said \"four implementations\""), and a check that cannot tell a
  // quotation from an assertion forbids describing the very mistake it exists
  // to prevent.
  for (const doc of ['README.md', 'DESIGN.md']) {
    const text = read(doc).replace(/["\u201c\u201d][^"\u201c\u201d]*["\u201c\u201d]/g, '');
    for (const bad of wrong) {
      assert.ok(
        !new RegExp(`${bad}\\s+implementations`, 'i').test(text),
        `${doc} says "${bad} implementations"; there are ${ports.length}`,
      );
    }
  }
});

test('the chart image was exported from the chart source', () => {
  // `make chart` is one command, but only if someone runs it. A .drawio edited
  // after the .png it produced means the README is showing the old picture.
  const src = fs.statSync(path.join(REPO, 'rezo_agwe.drawio'));
  const png = fs.statSync(path.join(REPO, 'rezo_agwe.png'));
  assert.ok(png.size > 10_000, 'rezo_agwe.png looks truncated');
  // Generous, because git does not record mtimes: a fresh clone stamps both
  // files with its own checkout time and the order is arbitrary. A minute is
  // far longer than any checkout takes and far shorter than the gap this is
  // looking for, which is an edit someone never exported.
  assert.ok(
    png.mtimeMs >= src.mtimeMs - 60_000,
    'rezo_agwe.drawio is newer than rezo_agwe.png: run `make chart` to re-export it',
  );
});

/**
 * A wire field the rendezvous service sends must exist in every rendezvous
 * service, not only in the reference one.
 *
 * `seen_at` shipped in Go alone. Nothing failed: both ports ignored an unknown
 * field and kept talking, so every suite stayed green while a node joining
 * through the phone or the desktop silently lost the one check that can say
 * *which* address it should be advertising, and `-advertise auto` against one
 * fell back to advertising the wildcard. A field that only one implementation
 * writes is a protocol fork that nothing else can see, which is exactly what a
 * check has to be pointed at.
 */
test('every implementation of the rendezvous service sends the fields DESIGN says it does', () => {
  const sources = {
    Go: read('pkg/bootstrap/server/server.go'),
    Kotlin: read('android/app/src/main/java/com/nexusriot/rezoagwe/core/BootstrapServer.kt'),
    JavaScript: read('electron/src/core/bootstrap-server.js'),
  };
  const wires = {
    Go: read('pkg/proto/wire.go'),
    Kotlin: read('android/app/src/main/java/com/nexusriot/rezoagwe/proto/Wire.kt'),
    JavaScript: read('electron/src/proto/wire.js'),
  };

  assert.match(read('DESIGN.md'), /SeenAt/, 'DESIGN.md is where this claim lives');

  for (const [port, src] of Object.entries(wires)) {
    assert.match(src, /seen_at|SeenAt/, `${port} does not define the roster's observed-address field`);
  }
  for (const [port, src] of Object.entries(sources)) {
    assert.match(
      src, /[Ss]eenAt|seen_at/,
      `${port}'s rendezvous service never fills in the address it observed`,
    );
  }
});

/**
 * And the rule that reads it. A service that reports the address is only half
 * the feature: the port also has to compare it with what the node advertises
 * and say so, or the finding exists in one implementation and the other two
 * fall back to guessing at loopback.
 */
test('every implementation reports an advertised address the rendezvous contradicts', () => {
  const rules = {
    Go: read('pkg/discovery/diagnostics/diagnostics.go'),
    Kotlin: read('android/app/src/main/java/com/nexusriot/rezoagwe/core/Diagnostics.kt'),
    JavaScript: read('electron/src/core/diagnostics.js'),
  };
  for (const [port, src] of Object.entries(rules)) {
    assert.match(
      src, /does not see this node at/,
      `${port} cannot produce the one finding that names the right address`,
    );
    assert.match(src, /[Aa]dvertiseMismatch/, `${port} never reads the observed address`);
  }
});

/**
 * A node that cannot read its state file starts anyway — losing the store is
 * bad and refusing to start is worse — but it starts with an empty replica
 * *and a new identity*, and then rewrites the file that was the evidence. Its
 * earlier writes are outranked until anti-entropy refills it and every chat
 * line it has said reads as coming from a different author.
 *
 * The desktop client reported this from the start; Go logged it to a logger
 * that is discarded without `-logfile`, and the Kotlin port caught the
 * exception and returned null. The mirror image of the `seen_at` gap: a finding
 * that exists in one implementation and not the other two, invisible to every
 * suite because each port is only ever tested against itself.
 */
test('every implementation reports a state file it could not read', () => {
  // Each port wraps a long message differently — Go concatenates across lines,
  // Kotlin uses `+` between quoted pieces, JavaScript template literals. Join
  // the pieces back up so the check is about what the message says and not
  // about where its author happened to break the line.
  const joined = (src) => src.replace(/\s+/g, ' ').replace(/['"`] ?\+? ?['"`]/g, '');
  const rules = {
    Go: joined(read('pkg/discovery/diagnostics/diagnostics.go')),
    Kotlin: joined(read('android/app/src/main/java/com/nexusriot/rezoagwe/core/Diagnostics.kt')),
    JavaScript: joined(read('electron/src/core/diagnostics.js')),
  };
  for (const [port, src] of Object.entries(rules)) {
    assert.match(src, /State file could not be read/, `${port} loses a corrupt state file in silence`);
    assert.match(
      src, /new identity/,
      `${port} does not say the node also lost its identity, which is the part nobody guesses`,
    );
  }

  // And the layer underneath has to keep the reason, or the rule has nothing
  // to fire on.
  const loaders = {
    Go: read('pkg/discovery/model/model.go'),
    Kotlin: read('android/app/src/main/java/com/nexusriot/rezoagwe/core/Persistence.kt'),
    JavaScript: read('electron/src/core/node-engine.js'),
  };
  for (const [port, src] of Object.entries(loaders)) {
    assert.match(src, /[Ll]oadError/, `${port} does not record why the state file failed to load`);
  }
});

/**
 * Both halves of the tombstone-GC advice, in every implementation.
 *
 * With GC off all three warn that a node away too long will undo a delete.
 * With GC on — the same hazard, configured — all three said nothing, and the
 * undoing leaves no trace anywhere: the delete is reversed on every replica and
 * the consistency check calls the result converged, because it is.
 *
 * Checked across the three because that is where this project's findings go
 * missing: a rule written in one implementation is a silence in the other two.
 */
test('every implementation names the exposure tombstone GC creates', () => {
  const rules = {
    Go: read('pkg/discovery/diagnostics/diagnostics.go'),
    Kotlin: read('android/app/src/main/java/com/nexusriot/rezoagwe/core/Diagnostics.kt'),
    JavaScript: read('electron/src/core/diagnostics.js'),
  };
  for (const [port, src] of Object.entries(rules)) {
    assert.match(src, /kept forever/, `${port} does not warn when GC is off`);
    assert.match(
      src, /Tombstones are reclaimed/,
      `${port} says nothing once GC is on, which is the configured form of the same hazard`,
    );
  }
});
