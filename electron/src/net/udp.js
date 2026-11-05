'use strict';

const dgram = require('node:dgram');
const net = require('node:net');
const { EventEmitter } = require('node:events');
const { targetOf, joinHostPort } = require('./addr');

/**
 * The largest payload a datagram can carry: 65535 less the 8-byte UDP and
 * 20-byte IPv4 headers.
 *
 * send checks this itself rather than letting the OS reject the write, because
 * the OS refusal is a platform-specific errno the caller cannot portably
 * recognise — and the caller has to recognise it, since the right answer is to
 * put the same frame on a stream, not to count a send error and drop it.
 */
const MAX_DATAGRAM_PAYLOAD = 65507;

/** Thrown by send for a payload no datagram can carry: "use a stream", not "the network failed". */
class PacketTooLargeError extends Error {
  constructor(size) {
    super(`packet of ${size} bytes exceeds the ${MAX_DATAGRAM_PAYLOAD}-byte datagram payload`);
    this.name = 'PacketTooLargeError';
    this.code = 'EPACKETTOOLARGE';
  }
}

/** Bounds a stream dial so an unreachable peer cannot stall a joiner. */
const DIAL_TIMEOUT_MS = 5_000;
/** Bounds one request/response exchange on a stream. */
const STREAM_TIMEOUT_MS = 10_000;

/** Concurrent inbound streams one transport serves; matches Go's transport.MaxInboundStreams. */
const MAX_INBOUND_STREAMS = 64;

/**
 * Datagrams and streams on one port.
 *
 * Datagrams carry the protocol; streams carry payloads that do not fit one — a
 * full state sync or a large bootstrap roster. Both are framed identically, the
 * stream form simply adding a length prefix.
 *
 * One socket for everything matters: a fresh socket per packet burns a
 * descriptor and an ephemeral port per message, and makes every packet appear
 * to come from a different port.
 */
class UdpTransport extends EventEmitter {
  constructor(socket, server, port) {
    super();
    this.socket = socket;
    this.server = server;
    this.port = port;
    this.closed = false;
    socket.on('message', (data, rinfo) => {
      this.emit('packet', { from: joinHostPort(rinfo.address, rinfo.port), data: Buffer.from(data) });
    });
    socket.on('error', (e) => {
      if (!this.closed) this.emit('error', { what: 'datagram socket', error: e });
    });
    if (server) {
      server.on('connection', (conn) => {
        conn.setTimeout(STREAM_TIMEOUT_MS, () => conn.destroy());
        conn.on('error', () => {});
        this.emit('stream', conn);
      });
      server.on('error', (e) => {
        if (!this.closed) this.emit('error', { what: 'stream listener', error: e });
      });
    }
  }

  /**
   * Binds port for datagrams and, when possible, the same port for streams. A
   * failure to bind the stream listener is not fatal: the node still works,
   * falling back to datagram state sync.
   */
  static async listen(port, opts = {}) {
    const host = opts.host || '0.0.0.0';
    // No reuseAddr: with it a second instance on the same port bound
    // successfully and took every unicast datagram, so two engines ran one node
    // id with two clocks. A clean failure to bind is the right answer; UDP has
    // no TIME_WAIT to wait out on a restart.
    const socket = dgram.createSocket({ type: 'udp4' });
    await new Promise((resolve, reject) => {
      const onError = (e) => {
        socket.removeListener('listening', onListening);
        reject(e);
      };
      const onListening = () => {
        socket.removeListener('error', onError);
        resolve();
      };
      socket.once('error', onError);
      socket.once('listening', onListening);
      socket.bind(port, host);
    });
    const bound = socket.address().port;

    let server = null;
    try {
      server = await new Promise((resolve, reject) => {
        const srv = net.createServer();
        srv.once('error', reject);
        // Each inbound stream holds a socket and a buffer before anything in
        // it is authenticated; Go caps the same thing (MaxInboundStreams).
        srv.maxConnections = MAX_INBOUND_STREAMS;
        srv.listen(bound, host, () => {
          srv.removeListener('error', reject);
          resolve(srv);
        });
      });
    } catch (e) {
      server = null;
      if (opts.onError) opts.onError('stream listener unavailable', e);
    }
    return new UdpTransport(socket, server, bound);
  }

  /** False when the TCP port was taken, which drops state sync back to datagrams. */
  get streamsAvailable() {
    return this.server !== null;
  }

  /** Hands one datagram to the kernel. Resolves when handed over, never when delivered. */
  send(addr, data) {
    const target = targetOf(addr);
    if (!target) return Promise.reject(new Error(`unusable address: ${addr}`));
    if (this.closed) return Promise.reject(new Error('transport closed'));
    if (data.length > MAX_DATAGRAM_PAYLOAD) return Promise.reject(new PacketTooLargeError(data.length));
    return new Promise((resolve, reject) => {
      this.socket.send(data, 0, data.length, target.port, target.host, (err) => {
        if (err) reject(err);
        else resolve();
      });
    });
  }

  /** Opens a reliable stream to addr, or rejects when the stream path is unavailable. */
  dial(addr) {
    const target = targetOf(addr);
    if (!target) return Promise.reject(new Error(`unusable address: ${addr}`));
    if (!this.server) return Promise.reject(new Error('stream transport unavailable'));
    return new Promise((resolve, reject) => {
      const conn = net.connect({ host: target.host, port: target.port });
      const timer = setTimeout(() => {
        conn.destroy();
        reject(new Error(`dial ${addr} timed out`));
      }, DIAL_TIMEOUT_MS);
      conn.once('connect', () => {
        clearTimeout(timer);
        conn.setTimeout(STREAM_TIMEOUT_MS, () => conn.destroy());
        resolve(conn);
      });
      conn.once('error', (e) => {
        clearTimeout(timer);
        reject(e);
      });
    });
  }

  close() {
    if (this.closed) return Promise.resolve();
    this.closed = true;
    const closing = [];
    closing.push(new Promise((resolve) => {
      try {
        this.socket.close(() => resolve());
      } catch {
        resolve();
      }
    }));
    if (this.server) {
      closing.push(new Promise((resolve) => this.server.close(() => resolve())));
    }
    return Promise.all(closing).then(() => undefined);
  }
}

module.exports = {
  UdpTransport,
  PacketTooLargeError,
  MAX_DATAGRAM_PAYLOAD,
  DIAL_TIMEOUT_MS,
  STREAM_TIMEOUT_MS,
  MAX_INBOUND_STREAMS,
};
