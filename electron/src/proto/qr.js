'use strict';

/*
 * Draws a text as a QR code, for a phone to read an invitation from the screen. The
 * twin of Go's pkg/qr: byte mode and error correction level M, up to version 20.
 */

// By version from 1: error correction bytes per block, and blocks.
const ECC_PER_BLOCK = [10, 16, 26, 18, 24, 16, 18, 22, 22, 26, 30, 22, 22, 24, 24, 28, 28, 26, 26, 26];
const BLOCKS = [1, 1, 1, 2, 2, 4, 4, 4, 5, 5, 5, 8, 9, 9, 10, 10, 11, 13, 14, 16];

/** How many modules of a version hold data. */
function rawModules(v) {
  let n = (16 * v + 128) * v + 64;
  if (v >= 2) {
    const align = Math.floor(v / 7) + 2;
    n -= (25 * align - 10) * align - 55;
    if (v >= 7) n -= 36;
  }
  return n;
}

const dataBytes = (v) => Math.floor(rawModules(v) / 8) - ECC_PER_BLOCK[v - 1] * BLOCKS[v - 1];

function content(text, countBits, size) {
  const bits = [];
  const add = (value, n) => { for (let i = n - 1; i >= 0; i--) bits.push((value >> i) & 1); };
  add(4, 4); // byte mode
  add(text.length, countBits);
  for (const b of text) add(b, 8);
  add(0, Math.min(4, 8 * size - bits.length));
  while (bits.length % 8) bits.push(0);
  const out = [];
  for (let i = 0; i < bits.length; i += 8) out.push(bits.slice(i, i + 8).reduce((a, b) => a * 2 + b, 0));
  for (let pad = 0xec; out.length < size; pad ^= 0xec ^ 0x11) out.push(pad);
  return out;
}

/** Multiplies in GF(256) over 0x11D. */
function mul(x, y) {
  let z = 0;
  for (let i = 7; i >= 0; i--) {
    z = (z << 1) ^ ((z >> 7) * 0x11d);
    z ^= ((y >> i) & 1) * x;
  }
  return z & 0xff;
}

function divisor(degree) {
  const out = new Array(degree).fill(0);
  out[degree - 1] = 1;
  let root = 1;
  for (let i = 0; i < degree; i++) {
    for (let j = 0; j < degree; j++) out[j] = mul(out[j], root) ^ (j + 1 < degree ? out[j + 1] : 0);
    root = mul(root, 2);
  }
  return out;
}

function remainder(data, div) {
  const out = new Array(div.length).fill(0);
  for (const b of data) {
    const factor = b ^ out.shift();
    out.push(0);
    for (let i = 0; i < out.length; i++) out[i] ^= mul(div[i], factor);
  }
  return out;
}

/** Splits the data into blocks, adds their error correction, and interleaves them. */
function withEcc(v, data) {
  const blocks = BLOCKS[v - 1];
  const ecc = ECC_PER_BLOCK[v - 1];
  const raw = Math.floor(rawModules(v) / 8);
  const short = blocks - (raw % blocks);
  const shortLen = Math.floor(raw / blocks) - ecc;
  const div = divisor(ecc);
  const parts = [];
  for (let i = 0, at = 0; i < blocks; i++) {
    const n = shortLen + (i >= short ? 1 : 0);
    parts.push(data.slice(at, at + n));
    at += n;
  }
  const sums = parts.map((p) => remainder(p, div));
  const out = [];
  for (let i = 0; i <= shortLen; i++) for (const p of parts) if (i < p.length) out.push(p[i]);
  for (let i = 0; i < ecc; i++) for (const s of sums) out.push(s[i]);
  return out;
}

function alignments(v, size) {
  if (v === 1) return [];
  const n = Math.floor(v / 7) + 2;
  const step = Math.floor((v * 8 + n * 3 + 5) / (n * 4 - 4)) * 2;
  const out = [6];
  for (let i = n - 1, at = size - 7; i > 0; i--, at -= step) out[i] = at;
  return out;
}

const MASKS = [
  (x, y) => (x + y) % 2 === 0,
  (x, y) => y % 2 === 0,
  (x) => x % 3 === 0,
  (x, y) => (x + y) % 3 === 0,
  (x, y) => (Math.floor(x / 3) + Math.floor(y / 2)) % 2 === 0,
  (x, y) => ((x * y) % 2) + ((x * y) % 3) === 0,
  (x, y) => (((x * y) % 2) + ((x * y) % 3)) % 2 === 0,
  (x, y) => (((x + y) % 2) + ((x * y) % 3)) % 2 === 0,
];

class Canvas {
  constructor(size) {
    this.size = size;
    this.dark = Array.from({ length: size }, () => new Array(size).fill(false));
    this.fixed = Array.from({ length: size }, () => new Array(size).fill(false)); // modules that are no data
  }

  set(x, y, dark) {
    this.dark[y][x] = dark;
    this.fixed[y][x] = true;
  }

  format(mask) {
    const { size } = this;
    let rem = mask; // level M is 0
    for (let i = 0; i < 10; i++) rem = (rem << 1) ^ ((rem >> 9) * 0x537);
    const bits = ((mask << 10) | rem) ^ 0x5412;
    const bit = (i) => ((bits >> i) & 1) === 1;
    for (let i = 0; i < 6; i++) this.set(8, i, bit(i));
    this.set(8, 7, bit(6));
    this.set(8, 8, bit(7));
    this.set(7, 8, bit(8));
    for (let i = 9; i < 15; i++) this.set(14 - i, 8, bit(i));
    for (let i = 0; i < 8; i++) this.set(size - 1 - i, 8, bit(i));
    for (let i = 8; i < 15; i++) this.set(8, size - 15 + i, bit(i));
    this.set(8, size - 8, true);
  }

  mask(m) {
    for (let y = 0; y < this.size; y++) {
      for (let x = 0; x < this.size; x++) if (!this.fixed[y][x] && MASKS[m](x, y)) this.dark[y][x] = !this.dark[y][x];
    }
  }

  /** How hard the code is to read. */
  penalty() {
    const { size, dark } = this;
    let total = 0;
    let count = 0;
    for (const at of [(y, x) => dark[y][x], (x, y) => dark[y][x]]) {
      for (let a = 0; a < size; a++) {
        const light = (from) => {
          for (let i = from; i < from + 4; i++) if (i >= 0 && i < size && at(a, i)) return false;
          return true;
        };
        let run = 0;
        for (let b = 0; b < size; b++) {
          run = b > 0 && at(a, b) === at(a, b - 1) ? run + 1 : 1;
          if (run === 5) total += 3;
          else if (run > 5) total++;
          // 1011101 with four light modules on a side looks like a corner.
          if (b + 7 <= size && at(a, b) && !at(a, b + 1) && at(a, b + 2) && at(a, b + 3) && at(a, b + 4) && !at(a, b + 5) && at(a, b + 6)) {
            total += (light(b - 4) ? 40 : 0) + (light(b + 7) ? 40 : 0);
          }
        }
      }
    }
    for (let y = 0; y < size; y++) {
      for (let x = 0; x < size; x++) {
        const d = dark[y][x];
        if (d) count++;
        if (x > 0 && y > 0 && d === dark[y - 1][x] && d === dark[y][x - 1] && d === dark[y - 1][x - 1]) total += 3;
      }
    }
    const all = size * size;
    return total + 10 * (Math.floor((Math.abs(20 * count - 10 * all) + all - 1) / all) - 1);
  }
}

function draw(v, data) {
  const size = 17 + 4 * v;
  const c = new Canvas(size);
  for (let i = 0; i < size; i++) {
    c.set(6, i, i % 2 === 0);
    c.set(i, 6, i % 2 === 0);
  }
  for (const [cx, cy] of [[3, 3], [size - 4, 3], [3, size - 4]]) {
    for (let dy = -4; dy <= 4; dy++) {
      for (let dx = -4; dx <= 4; dx++) {
        const [x, y, d] = [cx + dx, cy + dy, Math.max(Math.abs(dx), Math.abs(dy))];
        if (x >= 0 && x < size && y >= 0 && y < size) c.set(x, y, d !== 2 && d !== 4);
      }
    }
  }
  const marks = alignments(v, size);
  const last = marks.length - 1;
  marks.forEach((x, i) => marks.forEach((y, j) => {
    if ((i === 0 && (j === 0 || j === last)) || (i === last && j === 0)) return; // a corner
    for (let dy = -2; dy <= 2; dy++) {
      for (let dx = -2; dx <= 2; dx++) c.set(x + dx, y + dy, Math.max(Math.abs(dx), Math.abs(dy)) !== 1);
    }
  }));
  c.format(0);
  if (v >= 7) {
    let rem = v;
    for (let i = 0; i < 12; i++) rem = (rem << 1) ^ ((rem >> 11) * 0x1f25);
    const bits = (v << 12) | rem;
    for (let i = 0; i < 18; i++) {
      const on = ((bits >> i) & 1) === 1;
      c.set(size - 11 + (i % 3), Math.floor(i / 3), on);
      c.set(Math.floor(i / 3), size - 11 + (i % 3), on);
    }
  }
  let i = 0;
  for (let right = size - 1; right >= 1; right -= 2) {
    if (right === 6) right = 5;
    for (let n = 0; n < size; n++) {
      const y = ((right + 1) & 2) === 0 ? size - 1 - n : n;
      for (let x = right; x > right - 2; x--) {
        if (c.fixed[y][x] || i >= 8 * data.length) continue;
        c.dark[y][x] = ((data[i >> 3] >> (7 - (i % 8))) & 1) === 1;
        i++;
      }
    }
  }
  let best = 0;
  let least = Infinity;
  for (let m = 0; m < 8; m++) {
    c.mask(m);
    c.format(m);
    const p = c.penalty();
    if (p < least) [best, least] = [m, p];
    c.mask(m); // a second time undoes it
  }
  c.mask(best);
  c.format(best);
  return c.dark;
}

/**
 * The smallest code that holds the text, line by line with # for dark, or null when
 * it is too long. It has no margin; a reader needs one of four modules.
 */
function qrRows(text) {
  const bytes = Buffer.from(text, 'utf8');
  for (let v = 1; v <= BLOCKS.length; v++) {
    const countBits = v >= 10 ? 16 : 8;
    if (4 + countBits + 8 * bytes.length <= 8 * dataBytes(v)) {
      return draw(v, withEcc(v, content(bytes, countBits, dataBytes(v)))).map((r) => r.map((d) => (d ? '#' : '.')).join(''));
    }
  }
  return null;
}

module.exports = { qrRows };
