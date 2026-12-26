'use strict';

const crypto = require('node:crypto');

/*
 * The code of an invitation, which lets one device into a cluster; the twin of
 * pkg/proto/invite.go. It says where an administrator's node is and holds a secret
 * only that node knows, and not the pre-shared key.
 */

const PREFIX = 'rezoagwe:';
const DOMAIN = 'rezoagwe/invite/v1';
const VERSION = 1;
const SUM_LEN = 4;
const SECRET_LEN = 16;
const ADMIN_LEN = 16;
const MAX_ADDRS = 4;
const MAX_TEXT = 255;

const checksum = (b) => crypto.createHash('sha256').update(b).digest().subarray(0, SUM_LEN);
const incomplete = () => new Error('not a complete invitation code');

/** Writes an invitation { cluster, admin, addrs, secret, expires } down. */
function invitationCode(v) {
  const admin = Buffer.from(v.admin, 'hex');
  if (admin.length !== ADMIN_LEN || v.secret.length !== SECRET_LEN || !(v.expires >= 0 && v.expires <= 0xffffffff)
    || !v.addrs.length || v.addrs.length > MAX_ADDRS) throw incomplete();
  const texts = [v.cluster, ...v.addrs].map((s) => {
    const b = Buffer.from(s, 'utf8');
    if (!b.length || b.length > MAX_TEXT || b.toString('utf8') !== s) {
      throw new Error('a cluster name or an address in an invitation is text of at most 255 bytes');
    }
    return Buffer.concat([Buffer.from([b.length]), b]);
  });
  const expires = Buffer.alloc(4);
  expires.writeUInt32BE(v.expires);
  const out = Buffer.concat([Buffer.from([VERSION]), expires, v.secret, admin, texts[0], Buffer.from([v.addrs.length]), ...texts.slice(1)]);
  return PREFIX + Buffer.concat([out, checksum(out)]).toString('base64url');
}

/** Reads a code as somebody may have copied it. Throws when it is none. */
function parseInvitation(code) {
  const text = String(code || '').replace(/\s+/g, '');
  if (text.slice(0, PREFIX.length).toLowerCase() !== PREFIX) throw incomplete();
  const encoded = text.slice(PREFIX.length).replace(/^\/\//, '');
  const all = Buffer.from(encoded, 'base64url');
  if (all.toString('base64url') !== encoded || all.length < 1 + 4 + SECRET_LEN + ADMIN_LEN + SUM_LEN) throw incomplete();
  const data = all.subarray(0, all.length - SUM_LEN);
  if (!checksum(data).equals(all.subarray(data.length))) throw incomplete();
  if (data[0] !== VERSION) throw new Error('this invitation is from a newer version');
  let at = 5 + SECRET_LEN + ADMIN_LEN;
  const next = () => {
    const end = at + 1 + data[at];
    if (!(end <= data.length)) throw incomplete();
    const s = data.toString('utf8', at + 1, end);
    at = end;
    return s;
  };
  const v = {
    cluster: next(), expires: data.readUInt32BE(1), secret: Buffer.from(data.subarray(5, 5 + SECRET_LEN)),
    admin: data.toString('hex', 5 + SECRET_LEN, 5 + SECRET_LEN + ADMIN_LEN), addrs: [],
  };
  const count = data[at++];
  for (let i = 0; i < count; i++) v.addrs.push(next());
  if (at !== data.length || invitationCode(v) !== PREFIX + encoded) throw incomplete();
  return v;
}

/** What the frames of an invitation are sealed with. */
const inviteKey = (secret, cluster) => crypto.createHmac('sha256', secret).update(`${DOMAIN}\0${cluster}`, 'utf8').digest();

module.exports = { invitationCode, parseInvitation, inviteKey, INVITE_SECRET_LEN: SECRET_LEN };
