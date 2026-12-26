'use strict';

const { isUtf8 } = require('node:buffer');

// Values that are not text. A JavaScript string is UTF-16 and cannot hold any
// bytes, so such a value is kept as its base64 behind an unpaired surrogate,
// which no text can begin with. Everything that only stores, compares or copies
// a value can then treat it as the string it is; what looks inside one goes
// through this file. On the wire it is the base64 alone, beside "enc":"b64".

const MARK = '\udc00';
const ENC_BASE64 = 'b64';

/** Starts a value that is encrypted for chosen members (private.js), which goes on with the id of its key, a colon and a box. */
const PRIVATE_MARK = 'rezoagwe:private:';

/** The id of the key a value is encrypted for, or '' when it is not. */
const privateKeyOf = (v) => (v.startsWith(PRIVATE_MARK) && v[PRIVATE_MARK.length + 8] === ':' ? v.slice(PRIVATE_MARK.length, PRIVATE_MARK.length + 8) : '');

const isBinary = (v) => typeof v === 'string' && v.charCodeAt(0) === 0xdc00;

/** The value for some bytes: text when they are valid UTF-8, so that a value has one form only. */
function fromBytes(bytes) {
  const buf = Buffer.isBuffer(bytes) ? bytes : Buffer.from(bytes);
  return isUtf8(buf) ? buf.toString('utf8') : MARK + buf.toString('base64');
}

function toBytes(v) {
  return isBinary(v) ? Buffer.from(v.slice(1), 'base64') : Buffer.from(v, 'utf8');
}

/** How many bytes a value is. */
function byteSize(v) {
  if (!isBinary(v)) return Buffer.byteLength(v, 'utf8');
  return ((v.length - 1) / 4) * 3 - (v.endsWith('==') ? 2 : v.endsWith('=') ? 1 : 0);
}

/** The fields a value is written as in JSON. */
function encodeValue(v) {
  return isBinary(v) ? { value: v.slice(1), enc: ENC_BASE64 } : { value: v };
}

/** Undoes encodeValue. An encoding it does not know is an error: as text it would be another value. */
function decodeValue(text, enc) {
  if (!enc) {
    // Text from JSON may hold an unpaired surrogate, which is refused later on
    // and must not pass for the mark.
    return isBinary(text) ? `\udc01${text.slice(1)}` : text;
  }
  if (enc !== ENC_BASE64) throw new TypeError(`unknown value encoding ${JSON.stringify(enc)}`);
  const buf = Buffer.from(text, 'base64');
  if (buf.toString('base64') !== text) throw new TypeError('value is not valid base64');
  return fromBytes(buf);
}

/** What to show a person: the value, or the size of one that is not text. One that is encrypted has nothing to show. */
function describeValue(v) {
  if (privateKeyOf(v)) return '(private)';
  return isBinary(v) ? `(binary, ${byteSize(v)} bytes)` : v;
}

module.exports = { PRIVATE_MARK, privateKeyOf, isBinary, fromBytes, toBytes, byteSize, encodeValue, decodeValue, describeValue };
