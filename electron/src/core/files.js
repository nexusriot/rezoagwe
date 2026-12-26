'use strict';

const fs = require('node:fs');
const path = require('node:path');
const { LARGE_FILE_BYTES, MAX_REPLICABLE_VALUE_BYTES } = require('../proto/wire');
const { fromBytes, toBytes } = require('../proto/value');
const { REFUSAL } = require('./kvstore');
const { StoreRefusal } = require('./refusal');

// Files as values. Every node keeps a copy of every value, in memory too, so a
// large one is only stored when somebody says that this is meant.

/** What there is to say about a file before it is stored. */
function describeFile(file) {
  const { size } = fs.statSync(file);
  return { name: path.basename(file), size, large: size >= LARGE_FILE_BYTES };
}

/** A file as a value. Throws when it cannot be one, or is large and that was not confirmed. */
function readValue(file, { large = false } = {}) {
  const about = describeFile(file);
  if (about.size > MAX_REPLICABLE_VALUE_BYTES) throw new StoreRefusal(REFUSAL.UNSHIPPABLE, about.name);
  if (about.large && !large) {
    throw new Error(`${about.name} has ${about.size} bytes, and every node would keep a copy; confirm that this is meant`);
  }
  return fromBytes(fs.readFileSync(file));
}

function writeValue(file, value) {
  fs.writeFileSync(file, toBytes(value), { mode: 0o600 });
}

/** A file name to offer for a key, which may hold anything. */
function fileNameFor(key) {
  // eslint-disable-next-line no-control-regex
  const name = key.split('/').pop().replace(/[\\:*?"<>|\u0000-\u001f]/g, '_').replace(/^\.+/, '').slice(0, 100);
  return name || 'value';
}

module.exports = { describeFile, readValue, writeValue, fileNameFor };
