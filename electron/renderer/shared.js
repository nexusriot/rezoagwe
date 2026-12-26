/**
 * Presentation helpers shared by the renderer and its tests.
 *
 * Written as a UMD-ish module so the same file is a <script> in the window and a
 * require() in `node --test`: these are the rules a screenshot cannot check —
 * which screen pairs with which, when a second pane fits, how an age reads.
 */
(function attach(root, factory) {
  const api = factory();
  if (typeof module === 'object' && module.exports) module.exports = api;
  else root.Shared = api;
}(typeof globalThis !== 'undefined' ? globalThis : this, function build() {
  /** The screens, in the order they appear in the rail. */
  const SCREENS = [
    { id: 'keys', title: 'Keys', icon: 'K' },
    { id: 'chat', title: 'Chat', icon: 'C' },
    { id: 'peers', title: 'Peers', icon: 'P' },
    { id: 'graph', title: 'Graph', icon: 'G' },
    { id: 'activity', title: 'Activity', icon: 'A' },
    { id: 'diag', title: 'Diag', icon: 'D' },
    { id: 'bootstrap', title: 'Bootstrap', icon: 'B' },
    { id: 'settings', title: 'Settings', icon: 'S' },
  ];

  /**
   * What to show in the second pane next to the given screen.
   *
   * The pairings are chosen so the side pane answers the question the main one
   * raises — peers while chatting, the graph while looking at peers — and never
   * shows the same screen twice.
   */
  function companionOf(main) {
    switch (main) {
      case 'keys': return 'activity';
      case 'chat': return 'peers';
      case 'peers': return 'graph';
      case 'graph': return 'diag';
      case 'activity': return 'graph';
      case 'diag': return 'graph';
      case 'bootstrap': return 'peers';
      case 'settings': return 'diag';
      default: return 'graph';
    }
  }

  /** Two panes need enough width that neither ends up narrower than a usable list. */
  const TWO_PANE_MIN_WIDTH = 1100;
  /** A short window has no height to spare for two stacked headers. */
  const SHORT_HEIGHT = 520;

  /** Whether a second pane fits: width alone is not enough, a short window has no room either. */
  function splitFits(width, height) {
    return width >= TWO_PANE_MIN_WIDTH && height > SHORT_HEIGHT;
  }

  function formatUptime(seconds) {
    const s = Math.max(0, Math.floor(seconds));
    const h = Math.floor(s / 3600);
    const m = Math.floor((s % 3600) / 60);
    const sec = s % 60;
    if (h > 0) return `${h}h${String(m).padStart(2, '0')}m${String(sec).padStart(2, '0')}s`;
    if (m > 0) return `${m}m${String(sec).padStart(2, '0')}s`;
    return `${sec}s`;
  }

  /** How much of a key or value a one-line row shows before it is capped. */
  const ROW_TEXT_MAX = 120;

  function escapeControl(text) {
    return String(text).replace(/\n/g, ' ⏎ ').replace(/\r/g, '').replace(/\t/g, ' ');
  }

  function cap(text) {
    return text.length <= ROW_TEXT_MAX ? text : `${text.slice(0, ROW_TEXT_MAX - 3)}...`;
  }

  /**
   * Renders a store key for a one-line row.
   *
   * A key is arbitrary UTF-8: a newline or a tab in one is legal, and left
   * unescaped CSS collapses both to a single space — so two genuinely
   * different keys draw identically, next to a delete button. The value on the
   * row has always been escaped this way; the key was the one field that was
   * not. Capped too, since nothing bounds a key's length.
   */
  function displayKey(key) {
    if (!key) return '(empty key)';
    return cap(escapeControl(key));
  }

  /** The same treatment for a value preview, so a row renders consistently. */
  function displayValue(value) {
    if (!value) return '(empty)';
    return cap(escapeControl(value));
  }

  function formatBytes(bytes) {
    const b = Number(bytes) || 0;
    if (b < 1024) return `${b}B`;
    if (b < 1024 * 1024) return `${(b / 1024).toFixed(1)}kB`;
    return `${(b / (1024 * 1024)).toFixed(1)}MB`;
  }

  function formatTime(unixSeconds) {
    if (!unixSeconds) return '--:--:--';
    return new Date(unixSeconds * 1000).toTimeString().slice(0, 8);
  }

  /** For a history, where the time alone does not say which day. */
  function formatDateTime(unixSeconds) {
    if (!unixSeconds) return '--';
    const d = new Date(unixSeconds * 1000);
    const two = (n) => String(n).padStart(2, '0');
    return `${d.getFullYear()}-${two(d.getMonth() + 1)}-${two(d.getDate())} ${two(d.getHours())}:${two(d.getMinutes())}`;
  }

  const LARGE_FILE_HINT = 'Every node keeps a copy of this file, in memory and on disk. Store it anyway.';

  /** Who has saved a value, a line each, the count first. */
  function describeConfirmation(c) {
    if (!c) return ['There is no such key any more.'];
    if (!c.peers.length) return ['No other node is connected, so only this one has it.'];
    const good = { saved: 'saved it', synced: 'saved it, and it would survive a power cut' };
    const count = c.wanted > 0 && !c.ok ? `Only ${c.confirmed} of ${c.wanted}` : `${c.confirmed}`;
    return [`${count} other node(s) saved it${c.superseded ? '; one has a newer value already' : ''}`,
      ...c.peers.map((p) => `${p.nick || p.addr}: ${p.reason || good[p.state] || p.state}`)];
  }

  /** Colours a sender consistently, so the same peer keeps its tint across screens. */
  const PALETTE = [
    '#e57373', '#81c784', '#64b5f6', '#ba68c8',
    '#4dd0e1', '#ffb74d', '#aed581', '#fff176',
    '#4fc3f7', '#9575cd', '#f06292', '#4db6ac',
  ];

  function colorFor(seed) {
    if (!seed) return '#8a97a3';
    let h = 0;
    for (let i = 0; i < seed.length; i++) h = (h * 131 + seed.charCodeAt(i)) | 0;
    return PALETTE[((h % PALETTE.length) + PALETTE.length) % PALETTE.length];
  }

  /** How a node's connection state reads in the header. */
  function statusLabel(status) {
    if (!status || !status.running) return { label: 'STOPPED', tone: 'muted' };
    if (status.peers > 0) return { label: 'CONNECTED', tone: 'ok' };
    return { label: 'DEGRADED', tone: 'bad' };
  }

  /** Seconds left before an entry expires, or null when it never does. */
  function ttlRemaining(expiresAt, nowSec) {
    if (!expiresAt) return null;
    return Math.max(0, expiresAt - nowSec);
  }

  /** Below this a graph node is drawn as fading: nothing has been heard from it lately. */
  const STALE_AFTER_MS = 30_000;

  /**
   * How finely a store is summarised for a consistency check. The same number
   * as proto/wire.js, repeated here because the renderer is sandboxed and
   * cannot require it; a test pins the pair together.
   */
  const FINGERPRINT_BUCKETS = 16;

  /**
   * The settings the store did not keep as typed: a refused port, a blank
   * nickname, an address this client cannot use. Trimming is not a refusal.
   * The form is not repainted on events, so without this a refused value
   * stays on screen with the old one quietly in effect behind it.
   */
  /**
   * One side of a restore preview row. A tombstone printed "(empty)" — the same
   * words as a key holding an empty string, which is a legal and different
   * value — and an expiry printed as raw epoch seconds.
   */
  function describeRestoreSide(u) {
    if (!u) return '(absent)';
    if (u.action === 'delete') return '(deleted)';
    const expiry = u.expiresAt ? `expires ${new Date(u.expiresAt * 1000).toISOString()}` : 'expires never';
    return `${displayValue(u.value)} · ${expiry}`;
  }

  const RESTORE_STATUS = {
    rewritten: 'written', changed: 'skipped', refused: 'refused', pending: 'waiting', 'not-attempted': 'not attempted',
  };

  /** How a restore job stands. Local writes and replica agreement are separate facts. */
  function describeRestoreJob(j) {
    if (j.state === 'running') {
      if (j.phase === 'preparing') return 'Asking peers for their versions…';
      if (j.phase === 'comparing') return `Wrote ${j.restored} of ${j.total} keys. Comparing replicas…`;
      return `${j.processed} of ${j.total} keys`;
    }
    const parts = [`${j.restored} of ${j.total} keys written on this node`];
    if (j.changed) parts.push(`${j.changed} skipped because they changed since the preview`);
    if (j.refused) parts.push(`${j.refused} refused`);
    if (j.notAttempted) parts.push(`${j.notAttempted} not attempted`);
    const start = { cancelled: 'Cancelled. ', failed: `Failed: ${j.error}. ` }[j.state] || '';
    let peers = '';
    if (j.state === 'done') {
      if (j.error) peers = ` Note: ${j.error}.`;
      else if (!j.peers) peers = ' No peers were connected to compare with.';
      else peers = j.converged ? ' Every peer agrees.' : ' Not every peer agrees yet; run a consistency check later.';
    }
    return `${start}${parts.join('; ')}.${peers}`;
  }

  /**
   * What to tell someone before new storage limits take effect, or '' when
   * there is nothing they need to weigh.
   */
  function describeLimits(p) {
    const limit = (n, unit) => (n > 0 ? `${n}${unit}` : 'no limit');
    const lines = [];
    if (p.oversizedCount > 0) {
      const names = p.oversized.map((o) => `${displayKey(o.key)} (${formatBytes(o.bytes)})`).join(', ');
      lines.push(`${p.oversizedCount} stored value(s) are larger than ${limit(p.maxValueBytes, ' bytes')}: ${names}`
        + `${p.oversizedCount > p.oversized.length ? ', …' : ''}. They stay, but updates to them will be refused unless they fit.`);
    }
    if (p.maxKeys > 0 && p.liveKeys >= p.maxKeys) {
      lines.push(`This node holds ${p.liveKeys} keys, so a limit of ${p.maxKeys} refuses every new key. Nothing is deleted.`);
    }
    if (p.peers.length > 0) {
      lines.push('Peers with other limits: ' + p.peers.map((x) => `${x.name} (value ${limit(x.maxValueBytes, ' bytes')}, `
        + `keys ${limit(x.maxKeys, '')})`).join(', ') + '. What one node refuses and another holds never converges.');
    }
    if (p.unknown.length > 0 && (p.maxValueBytes > 0 || p.maxKeys > 0)) {
      lines.push(`Limits not known for: ${p.unknown.join(', ')}.`);
    }
    return lines.join('\n\n');
  }

  const BACKUP_PASSWORD_HINT = 'Enter its password, or the storage key if a node wrote it as a snapshot.';

  /** What the peers screen says about membership, a line each. */
  function describeMembers(o) {
    if (!o.managed) {
      return o.invited
        ? [`Other nodes only talk to members that an administrator approved. If ${o.invited} is one you trust, enter it `
          + 'under Administrators in Settings.']
        : ['No administrator is set, so everybody with the pre-shared key belongs. To approve nodes one by one, enter '
          + 'an administrator’s member id in the settings of every node, or "self" on that node.'];
    }
    const out = [{
      '': 'This node is waiting to be approved. Give an administrator its member id.',
      admin: 'This node is an administrator. Compare a member id with what that node shows before you approve it.',
      writer: 'This node is a member.',
      reader: 'This node is a read-only member: it can read and chat.',
      rendezvous: 'An administrator approved this node as a rendezvous, so nothing is sent to it.',
      removed: 'An administrator removed this node.',
    }[o.role]];
    return out;
  }

  /** How far a change of the pre-shared key has come, in lines. */
  function describeKey(k) {
    if (!k.seq) return [`It was never changed here. Fingerprint ${k.id}.`];
    const why = (b) => (b.rendezvous ? 'a rendezvous that has not said that it has it' : b.old ? 'its version cannot take it; upgrade it' : 'not yet');
    return [
      `Changed ${k.seq} time(s), last on ${new Date(k.at * 1000).toLocaleString()}. Fingerprint ${k.id}.`,
      ...k.behind.map((b) => `Without the new key: ${b.nick || b.addr} (${why(b)}).`),
      ...(k.away.length ? [`Not here, and given the key when they return: ${k.away.join(', ')}.`] : []),
    ];
  }

  function describeInvite(i, nowMs) {
    if (i.used) return `used by ${i.nick || i.member}`;
    return i.expires * 1000 > nowMs ? `for a ${i.role}, open until ${new Date(i.expires * 1000).toLocaleString()}` : 'expired';
  }

  /** Who a value is from, as engine.signature gives it. */
  /** What choosing the readers of a prefix did. */
  function describeReaders(off, r) {
    const out = [off ? `${r.rewritten} value(s) decrypted.` : `${r.rewritten} value(s) encrypted.`];
    if (r.typed) out.push(`${r.typed} counter(s), sets or maps there stay readable for everybody.`);
    if (r.failed) out.push(`${r.failed} value(s) stay as they were, first ${r.failure}.`);
    return out.join(' ');
  }

  /** The value of a key as a list shows it. */
  function entryValue(e) {
    return e.private === 'locked' ? '(private: this node is not one of its readers)' : displayValue(e.value) + (e.truncated ? ' …' : '');
  }

  function describeSignature(s) {
    return `${signedBy(s)}${s.writers ? ` Only ${s.writers} may change this key.` : ''}${s.readers ? ` Only ${s.readers} can read its values.` : ''}`;
  }

  function signedBy(s) {
    if (!s.member) return 'The current version is not signed.';
    if (s.barred) return `The current version is signed by ${s.nick || 'a member'} (member ${s.member}), who may not change this key, so other nodes do not take it.`;
    if (!s.proven) return `The current version is signed by ${s.member}, who is not a known member.`;
    return `The current version is signed by ${s.nick || 'a member'} (member ${s.member}).`;
  }

  /**
   * The write rule a form stands for: { writers }, or { error } when it names nobody.
   * mode is some, admins or anyone.
   */
  function ruleOf(mode, chosen) {
    if (mode === 'anyone') return { writers: ['*'] };
    if (mode === 'admins') return { writers: [] };
    return chosen.length ? { writers: chosen } : { error: 'Choose at least one member.' };
  }

  const describePrefix = (prefix) => (prefix ? `keys that start with "${prefix}"` : 'every key');

  /** What the settings screen says about stored data, a line each. */
  function describeStorage(s) {
    const out = [];
    if (s.locked) out.push(`Locked: ${s.locked}. Nothing was changed. Stop both services to unlock it.`);
    if (s.unreadablePsk) {
      out.push("The pre-shared key could not be read from this system's secret storage. Unlock that and start the node, "
        + 'or type the key again.');
    }
    if (!s.available) {
      out.push('This system has no secret storage (on Linux, a running keyring), so the pre-shared key is kept readable '
        + 'in the settings file and stored data cannot be encrypted.');
      return out;
    }
    out.push("The pre-shared key is kept in this system's secret storage.");
    out.push(s.encrypted
      ? "Keys, values, chat and the rendezvous roster are stored encrypted, with a key kept in this system's secret "
        + 'storage. Copy the recovery key: without either, the files cannot be opened, and only other nodes can refill this one.'
      : 'Stored data can be read by anyone who can read this account’s files.');
    return out;
  }

  function settingsNotKept(typed, stored) {
    const out = [];
    for (const [name, value] of Object.entries(typed)) {
      if (typeof value === 'boolean' || !(name in stored)) continue;
      const want = typeof value === 'number' ? value : String(value ?? '').trim();
      if (want !== stored[name]) out.push(name);
    }
    return out;
  }

  function isStale(lastSeenMs, nowMs) {
    return lastSeenMs > 0 && nowMs - lastSeenMs > STALE_AFTER_MS;
  }

  return {
    SCREENS,
    companionOf,
    splitFits,
    TWO_PANE_MIN_WIDTH,
    SHORT_HEIGHT,
    formatUptime,
    displayKey,
    displayValue,
    formatBytes,
    formatTime,
    formatDateTime,
    LARGE_FILE_HINT,
    describeConfirmation,
    colorFor,
    statusLabel,
    ttlRemaining,
    isStale,
    settingsNotKept,
    BACKUP_PASSWORD_HINT,
    describeStorage,
    describeMembers, describeKey, describeInvite, describeSignature, describeReaders, entryValue, ruleOf, describePrefix,
    describeLimits,
    describeRestoreSide,
    describeRestoreJob,
    RESTORE_STATUS,
    STALE_AFTER_MS,
    FINGERPRINT_BUCKETS,
    PALETTE,
  };
}));
