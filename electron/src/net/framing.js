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

/**
 * Reads exactly one frame from a stream, or rejects on close/error/timeout. A
 * stream in this protocol carries one request and one response, so one frame is
 * all anybody ever waits for.
 */
function readFrame(stream, timeoutMs) {
  return new Promise((resolve, reject) => {
    const reader = new FrameReader();
    let done = false;
    const finish = (err, frame) => {
      if (done) return;
      done = true;
      clearTimeout(timer);
      stream.removeListener('data', onData);
      stream.removeListener('end', onEnd);
      stream.removeListener('close', onEnd);
      stream.removeListener('error', onError);
      if (err) reject(err);
      else resolve(frame);
    };
    const onData = (chunk) => {
      // An inactivity timeout, not a total one: a fixed ten seconds is a
      // throughput assumption that a large state sync or a near-maximum value
      // cannot meet, which is why Go scales its deadline with the payload.
      clearTimeout(timer);
      timer = setTimeout(onTimeout, timeoutMs || 10_000);
      let frames;
      try {
        frames = reader.push(chunk);
      } catch (e) {
        finish(e);
        return;
      }
      if (frames.length) finish(null, frames[0]);
    };
    const onEnd = () => finish(new Error('stream closed before a frame arrived'));
    const onError = (e) => finish(e);
    const onTimeout = () => finish(new Error('stream read timed out'));
    let timer = setTimeout(onTimeout, timeoutMs || 10_000);
    stream.on('data', onData);
    stream.on('end', onEnd);
    stream.on('close', onEnd);
    stream.on('error', onError);
  });
}

module.exports = { MAX_FRAME_SIZE, frameWithLength, writeFrame, readFrame, FrameReader };
