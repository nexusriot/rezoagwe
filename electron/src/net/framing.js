'use strict';

// Streams carry the same authenticated frames as datagrams, with a 4-byte
// big-endian length prefix, so a payload larger than a datagram needs no
// separate chunking protocol.

/** Caps a stream frame so a corrupt length prefix cannot make the app allocate wildly. */
const MAX_FRAME_SIZE = 64 << 20;

function frameWithLength(data) {
  if (data.length > MAX_FRAME_SIZE) throw new RangeError('frame exceeds maximum size');
  const hdr = Buffer.alloc(4);
  hdr.writeUInt32BE(data.length, 0);
  return Buffer.concat([hdr, data]);
}

/** Writes one length-prefixed frame to a stream (anything with write()). */
function writeFrame(stream, data) {
  stream.write(frameWithLength(data));
}

/**
 * Incremental parser for length-prefixed frames: feed it chunks, it yields whole
 * frames. Kept separate from the socket so the parsing can be tested on its own.
 */
class FrameReader {
  constructor() {
    // Chunks are kept as a list and joined once per frame. Re-concatenating the
    // whole buffer on every chunk was quadratic: a 64 MB frame in 64 KiB chunks
    // took ten seconds of synchronous copying on the main process — before the
    // MAC, so anyone who could reach the port could buy that with junk.
    this.chunks = [];
    this.length = 0;
  }

  /** Appends a chunk and returns every complete frame now available. Throws on an oversized prefix. */
  push(chunk) {
    if (chunk.length) {
      this.chunks.push(Buffer.from(chunk));
      this.length += chunk.length;
    }
    const frames = [];
    for (;;) {
      if (this.length < 4) break;
      const n = this.#peekLength();
      if (n > MAX_FRAME_SIZE) throw new RangeError('frame exceeds maximum size');
      if (this.length < 4 + n) break;
      const all = this.chunks.length === 1 ? this.chunks[0] : Buffer.concat(this.chunks, this.length);
      frames.push(all.subarray(4, 4 + n));
      const rest = all.subarray(4 + n);
      this.chunks = rest.length ? [rest] : [];
      this.length = rest.length;
    }
    return frames;
  }

  /** Bytes buffered toward the next frame. */
  get buffered() { return this.length; }

  #peekLength() {
    const first = this.chunks[0];
    if (first.length >= 4) return first.readUInt32BE(0);
    const hdr = Buffer.concat(this.chunks, Math.min(this.length, 16)).subarray(0, 4);
    return hdr.readUInt32BE(0);
  }
}

/** Reads frame after frame of one stream, and holds the sender back while nobody is waiting for the next. */
class FrameStream {
  constructor(stream) {
    this.stream = stream;
    this.reader = new FrameReader();
    this.frames = [];
    this.error = null;
    this.wake = null;
    this.onData = (chunk) => {
      try {
        this.frames.push(...this.reader.push(chunk));
      } catch (e) {
        this.error = e;
      }
      if (this.frames.length && this.stream.pause) this.stream.pause();
      this.signal();
    };
    this.onEnd = () => this.fail(new Error('stream closed before a frame arrived'));
    this.onError = (e) => this.fail(e);
    stream.on('data', this.onData);
    stream.on('end', this.onEnd);
    stream.on('close', this.onEnd);
    stream.on('error', this.onError);
  }

  fail(e) {
    this.error ||= e;
    this.signal();
  }

  signal() { if (this.wake) this.wake(); }

  /**
   * The next frame. The time is that without a byte arriving, not the total: a
   * fixed ten seconds is a throughput assumption that a large state sync cannot
   * meet, which is why Go scales its deadline with the payload.
   */
  async next(timeoutMs = 10_000) {
    for (;;) {
      if (this.frames.length) return this.frames.shift();
      if (this.error) throw this.error;
      if (this.stream.resume) this.stream.resume();
      let timer;
      const late = await new Promise((resolve) => {
        this.wake = () => resolve(false);
        timer = setTimeout(() => resolve(true), timeoutMs);
      });
      clearTimeout(timer);
      this.wake = null;
      if (late) throw new Error('stream read timed out');
    }
  }

  close() {
    this.stream.removeListener('data', this.onData);
    this.stream.removeListener('end', this.onEnd);
    this.stream.removeListener('close', this.onEnd);
    this.stream.removeListener('error', this.onError);
    if (this.stream.resume && !this.stream.destroyed) this.stream.resume(); // so that its end is noticed
  }
}

/** Writes a frame and waits for the other side to take it in, so that a long answer is not all in memory. */
async function writeFrameWait(stream, data) {
  if (stream.destroyed) throw new Error('stream closed');
  if (stream.write(frameWithLength(data)) || !stream.writableNeedDrain) return;
  await new Promise((resolve, reject) => {
    const done = (e) => {
      stream.removeListener('drain', onDrain);
      stream.removeListener('close', onClose);
      if (e) reject(e);
      else resolve();
    };
    const onDrain = () => done(null);
    const onClose = () => done(new Error('stream closed'));
    stream.on('drain', onDrain);
    stream.on('close', onClose);
  });
}

/**
 * Reads exactly one frame from a stream, or rejects on close/error/timeout. A
 * stream in this protocol carries one request and one response, so one frame is
 * all anybody ever waits for.
 */
async function readFrame(stream, timeoutMs) {
  const frames = new FrameStream(stream);
  try {
    return await frames.next(timeoutMs);
  } finally {
    frames.close();
  }
}

module.exports = { MAX_FRAME_SIZE, frameWithLength, writeFrame, writeFrameWait, readFrame, FrameReader, FrameStream };
