'use strict';

const crypto = require('node:crypto');
const { xaesSeal, xaesOpen, stretchKey } = require('../proto/codec');

/*
 * Encrypts what is kept on disk, in the format of Go's pkg/vault:
 *
 *   sealed = magic(8) salt(16) check(8) nonce(24) box
 *
 * The check, the first bytes of the key's hash, is what tells a wrong key from a
 * damaged file. Damage is set aside and lived without, while a file whose key is
 * merely missing must be left alone until somebody supplies it.
 */
const MAGIC = Buffer.from('RZGWENC1');
const DOMAIN = Buffer.from('rezoagwe/file/v1\0');
const SALT_LEN = 16;
const CHECK_LEN = 8;
const NONCE_LEN = 24;
const TAG_LEN = 16;
const HEADER_LEN = MAGIC.length + SALT_LEN + CHECK_LEN;

const Kind = Object.freeze({ STATE: 'state', JOURNAL: 'journal', ROSTER: 'roster', EXPORT: 'export', MEMBERS: 'members', CHAT: 'chat' });

/** The data is encrypted and none of the keys opens it. */
class LockedError extends Error {}

const isSealed = (data) => Buffer.isBuffer(data) && data.subarray(0, MAGIC.length).equals(MAGIC);
const checkOf = (secret) => crypto.createHash('sha256').update(secret).digest().subarray(0, CHECK_LEN);
const derive = (passphrase, salt) => stretchKey(passphrase, Buffer.concat([DOMAIN, salt]));

/** Seals with one passphrase, or not at all if it is empty, and opens with that and any older ones. */
class Vault {
  /** `lost` says that data has to be encrypted and the key cannot be had: then nothing is stored. */
  constructor(current = '', older = [], lost = false) {
    this.lost = lost;
    this.current = current;
    this.older = older.filter((p) => p && p !== current);
    /** What to seal with, once a salt is settled: one for all files means deriving one key. */
    this.sealer = null;
  }

  get seals() { return this.lost || this.current !== ''; }

  /** The key a file's first bytes name. */
  key(header) {
    const salt = header.subarray(MAGIC.length, MAGIC.length + SALT_LEN);
    const check = header.subarray(MAGIC.length + SALT_LEN, HEADER_LEN);
    const passphrases = [this.current, ...this.older].filter(Boolean);
    if (!passphrases.length) throw new LockedError('encrypted, and no key was given');
    for (const p of passphrases) {
      const secret = derive(p, salt);
      if (!checkOf(secret).equals(check)) continue;
      const key = { secret, header: Buffer.from(header) };
      if (p === this.current && !this.sealer) this.sealer = key;
      return { ...key, current: p === this.current };
    }
    throw new LockedError('encrypted with another key, or its first bytes are damaged');
  }

  /** The sealed Buffer, or data as it is when the vault does not encrypt. */
  seal(kind, data, nonce = crypto.randomBytes(NONCE_LEN)) {
    if (!this.seals) return data;
    if (this.lost) throw new LockedError('the storage key could not be read');
    if (!this.sealer) {
      const salt = crypto.randomBytes(SALT_LEN);
      const secret = derive(this.current, salt);
      this.sealer = { secret, header: Buffer.concat([MAGIC, salt, checkOf(secret)]) };
    }
    const { secret, header } = this.sealer;
    return Buffer.concat([header, nonce, xaesSeal(secret, nonce, Buffer.concat([header, Buffer.from(kind)]), [Buffer.from(data)])]);
  }

  /** { plain, current }: the Buffer that was sealed, and whether this is how it would be stored now. */
  open(kind, data) {
    if (!isSealed(data)) return { plain: data, current: !this.seals };
    if (data.length < HEADER_LEN + NONCE_LEN + TAG_LEN) throw new Error('damaged: it does not decrypt');
    const header = data.subarray(0, HEADER_LEN);
    const { secret, current } = this.key(header);
    const box = data.subarray(HEADER_LEN + NONCE_LEN);
    const plain = xaesOpen(secret, data.subarray(HEADER_LEN, HEADER_LEN + NONCE_LEN), Buffer.concat([header, Buffer.from(kind)]), box);
    if (!plain) throw new Error('damaged: it does not decrypt');
    return { plain, current };
  }
}

/**
 * Reads a backup that may be encrypted, with the password somebody typed or, for
 * a snapshot, a storage key. { text }, or { needsPassword, wrong }.
 */
function openBackup(data, password, storageKey) {
  try {
    return { text: new Vault(password || '', [storageKey]).open(Kind.EXPORT, data).plain.toString('utf8') };
  } catch (e) {
    if (e instanceof LockedError) return { needsPassword: true, wrong: !!password };
    throw e;
  }
}

module.exports = { HEADER_LEN, Vault, Kind, LockedError, isSealed, openBackup };
