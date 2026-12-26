package model

import (
	pb "github.com/nexusriot/rezoagwe/pkg/proto"
)

// Values under some prefixes are private (pkg/proto/private.go). The store holds
// them encrypted, like every other node. They are encrypted where a local write
// comes in and decrypted where a value is shown, so that whatever passes them on,
// hashes or saves them needs to know nothing of it.

// Privacy encrypts and decrypts values. members.List is one.
type Privacy interface {
	// SealValue is how a value is stored.
	SealValue(key, value string) (string, error)
	// OpenValue reads a stored value. private says that it is encrypted; ok is false
	// when this node cannot read it.
	OpenValue(key, stored string) (value string, private, ok bool)
	// CheckTyped refuses a counter, a set or a map where values are private.
	CheckTyped(key string) error
}

// PrivateState says whether a value was stored encrypted.
type PrivateState string

const (
	NotPrivate    PrivateState = ""
	PrivateOpen   PrivateState = "open"   // and this node can read it
	PrivateLocked PrivateState = "locked" // and it cannot: the value shown is empty
)

// SetPrivacy is called before the store is in use.
func (kv *KVStore) SetPrivacy(p Privacy) { kv.privacy = p }

// Reveal is a stored value as a reader sees it.
func (kv *KVStore) Reveal(key, typ, stored string) (string, PrivateState) {
	if typ != "" {
		return pb.RenderTyped(typ, stored), NotPrivate
	}
	if kv.privacy == nil {
		return stored, NotPrivate
	}
	value, private, ok := kv.privacy.OpenValue(key, stored)
	switch {
	case !private:
		return stored, NotPrivate
	case !ok:
		return "", PrivateLocked
	}
	return value, PrivateOpen
}

func (kv *KVStore) seal(key, typ, value string) (string, error) {
	if kv.privacy == nil {
		return value, nil
	}
	if typ != "" {
		return value, kv.privacy.CheckTyped(key)
	}
	return kv.privacy.SealValue(key, value)
}

// Reseal writes a value again that is not stored the way it should be, encrypted or
// not, if the key still has the version given. The value does not change and neither
// does its expiry. False means that it cannot: this node cannot read it, or it is a
// counter, a set or a map.
func (kv *KVStore) Reseal(key string, expect pb.Version) (pb.KVUpdate, bool, error) {
	kv.mu.RLock()
	e, ok := kv.store[key]
	stored, readable := kv.valueOf(e)
	kv.mu.RUnlock()
	switch {
	case !ok || !e.Version.Equal(expect):
		return pb.KVUpdate{}, false, ErrVersionMismatch
	case !readable:
		return pb.KVUpdate{}, false, ErrUnreadable
	case e.Type != "" || e.Deleted:
		return pb.KVUpdate{}, false, nil
	}
	value, state := kv.Reveal(key, "", stored)
	if state == PrivateLocked {
		return pb.KVUpdate{}, false, nil
	}
	u, err := kv.Write(key, value, WriteOptions{Expect: &expect, ExpiresAt: e.ExpiresAt})
	return u, err == nil, err
}

// Exposed lists the keys that should be private, going by their name, and hold a
// value in plain. Counters, sets and maps cannot be private and are left out.
func (kv *KVStore) Exposed(private func(key string) bool) []string {
	kv.mu.RLock()
	defer kv.mu.RUnlock()
	now := kv.now().Unix()
	var out []string
	for _, k := range kv.index.keys() {
		if e := kv.store[k]; e.visible(now) && e.Type == "" && private(k) {
			if v, ok := kv.valueOf(e); ok && pb.PrivateKeyOf(v) == "" {
				out = append(out, k)
			}
		}
	}
	return out
}
