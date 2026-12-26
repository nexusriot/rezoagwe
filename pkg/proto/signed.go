package proto

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"strconv"
)

// Packets are signed by whoever sends them, but most of what a node holds reached
// it through others: repairs, state sync, imports. So every value is also signed
// by itself.
//
// For an ordinary value or a delete that is its author, whose node id is in the
// version. The state of a counter or a set comes from many writers at once, and
// is signed by whoever put it together: the author of the last operation, or a
// node that merged two states into one that nobody had before.

const valueDomain = "rezoagwe/value/v1"

// signedParts is what a value's signature covers. False means that it has a form
// no writer gives it.
func (u KVUpdate) signedParts(cluster string) ([][]byte, bool) {
	action, hash, deleted := u.Action, "", u.DeletedAt
	if u.Value != "" {
		sum := sha256.Sum256([]byte(u.Value))
		hash = hex.EncodeToString(sum[:])
	}
	switch {
	case u.Action == KVSet:
		if u.Was != "" || u.DeletedAt != 0 || u.Type != "" && u.ExpiresAt != 0 {
			return nil, false
		}
	case u.Action != KVDelete || u.Value != "" || u.Type != "" || u.BaseCounter != 0 || u.BaseNode != "":
		return nil, false
	case u.ExpiresAt != 0:
		// Expired. Every node does that by itself, so nobody signs it.
		action, hash, deleted = KVSet, u.Was, 0
	case u.Was != "" || u.DeletedAt == 0: // the time would be filled in by whoever stores it
		return nil, false
	}
	return fields(cluster, u.Key, string(action), hash,
		strconv.FormatUint(u.Version.Counter, 10), u.Version.Node,
		strconv.FormatInt(u.ExpiresAt, 10), strconv.FormatInt(deleted, 10),
		u.Type, strconv.FormatUint(u.BaseCounter, 10), u.BaseNode), true
}

// SignValue signs an update as this member's.
func (i *Identity) SignValue(cluster string, u *KVUpdate) {
	u.By, u.Sig = "", ""
	if parts, ok := u.signedParts(cluster); ok {
		u.By = base64.StdEncoding.EncodeToString(i.public)
		u.Sig = base64.StdEncoding.EncodeToString(i.sign(valueDomain, parts...))
	}
}

// Signer is the member who signed the update, or "" if nobody verifiably did.
func (u KVUpdate) Signer(cluster string) string {
	parts, ok := u.signedParts(cluster)
	if !ok || u.Sig == "" {
		return ""
	}
	return signer(u.By, u.Sig, valueDomain, parts...)
}

// SignerNamed is the member the update names, without checking the signature.
func (u KVUpdate) SignerNamed() string {
	public := unbase64(u.By)
	if len(public) != PublicKeyLen || u.Sig == "" {
		return ""
	}
	return MemberOf(public)
}
