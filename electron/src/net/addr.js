'use strict';

const os = require('node:os');

// Address helpers shared by both roles. The rules match the Go model and the
// Kotlin engine: an empty host is the wildcard and resolves to loopback, and a
// node listening on ":3137" recognises "127.0.0.1:3137" as itself.

/** Splits "host:port" on the last colon. IPv6 literals keep their brackets stripped. */
function splitHostPort(addr) {
  const i = addr.lastIndexOf(':');
  if (i < 0) return null;
  let host = addr.slice(0, i);
  const port = Number(addr.slice(i + 1));
  if (!Number.isInteger(port) || port <= 0 || port > 65535 || addr.slice(i + 1).trim() === '') return null;
  if (host.startsWith('[') && host.endsWith(']')) host = host.slice(1, -1);
  return { host, port };
}

/**
 * Whether addr is a usable host:port. Gossip is hearsay at the application
 * level, so malformed entries are refused at the door instead of lingering in
 * the peer list until eviction.
 */
function validPeerAddr(addr) {
  if (typeof addr !== 'string') return false;
  const parts = splitHostPort(addr);
  if (!parts) return false;
  // An IPv6 literal must be bracketed, as Go's net.SplitHostPort insists:
  // "2a00::1:3137" has no single reading and a Go peer refuses it.
  const host = addr.slice(0, addr.lastIndexOf(':'));
  if (host.includes(':') && !(host.startsWith('[') && host.endsWith(']'))) return false;
  return !/[\s]/.test(parts.host);
}

/** "host:port", bracketing an IPv6 literal the way every peer parses it. */
function joinHostPort(host, port) {
  return host.includes(':') && !host.startsWith('[') ? `[${host}]:${port}` : `${host}:${port}`;
}

/** Canonicalises an address so a node recognises the aliases of its own. */
function normalizeAddr(addr) {
  if (typeof addr !== 'string') return '';
  const i = addr.lastIndexOf(':');
  if (i < 0) return addr;
  let host = addr.slice(0, i);
  const port = addr.slice(i + 1);
  if (host === '' || host === '0.0.0.0' || host === 'localhost' || host === '::' || host === '[::]') host = '127.0.0.1';
  return `${host}:${port}`;
}

/** Where a datagram to addr actually goes: a missing host is the loopback interface. */
function targetOf(addr) {
  const parts = splitHostPort(addr);
  if (!parts) return null;
  return { host: parts.host === '' ? '127.0.0.1' : parts.host, port: parts.port };
}

/** The first non-loopback IPv4 address, which is what peers on the LAN can reach. */
function localIpv4() {
  try {
    const ifaces = os.networkInterfaces();
    for (const name of Object.keys(ifaces)) {
      for (const a of ifaces[name] || []) {
        if (!a.internal && (a.family === 'IPv4' || a.family === 4)) return a.address;
      }
    }
  } catch {
    // fall through
  }
  return '127.0.0.1';
}

/**
 * Whether an advertised host and an observed one name the same place.
 *
 * A wildcard advertises nothing in particular, which is exactly the case this
 * exists for: whatever the rendezvous saw, the node is not telling peers to use
 * it. A literal that simply differs is a mismatch. A name is left alone rather
 * than called wrong, because a node deliberately advertising a hostname peers
 * can resolve is doing the right thing, and flagging it would train people to
 * ignore this — resolving it here would mean a DNS lookup on a path that runs
 * every time a screen repaints, so a name is assumed correct.
 */
function sameHost(advertised, observed) {
  if (!advertised || advertised === '0.0.0.0' || advertised === '::') return false;
  if (advertised.toLowerCase() === String(observed || '').toLowerCase()) return true;
  // Only a literal can be judged without a lookup.
  if (/^[0-9.]+$/.test(advertised) || advertised.includes(':')) return false;
  return true;
}

/**
 * The auto-detected advertise host, which does not fall back to loopback once a
 * real address has been seen. localIpv4 answers 127.0.0.1 whenever no interface
 * has an IPv4 address, so a network drop made the node's own address 127.0.0.1
 * for the length of the outage — and every chat line written meanwhile kept
 * that sender in every peer's log. A real change of address is still followed.
 * The Kotlin port's StickyHost.
 */
function stickyHost(detect = localIpv4) {
  let lastReal = '';
  return () => {
    const found = detect();
    if (!isLoopbackHost(found)) {
      lastReal = found;
      return found;
    }
    return lastReal || found;
  };
}

function isLoopbackHost(host) {
  return !host || host === 'localhost' || host.startsWith('127.') || host === '::1';
}

module.exports = { splitHostPort, joinHostPort, validPeerAddr, normalizeAddr, targetOf, localIpv4, sameHost, stickyHost };
