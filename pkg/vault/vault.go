// Package vault encrypts what is kept on disk: state, journals, the disk log,
// rosters, snapshots and exports.
//
//	sealed   = header(32) nonce(24) box
//	header   = magic(8) salt(16) check(8)
//	key      = PBKDF2-HMAC-SHA256(hex(sha256(passphrase)), domain || 0x00 || salt)
//	check    = the first 8 bytes of sha256(key)
//	box      = XAES-256-GCM(key, nonce, plaintext), authenticating header || kind
//
// The check is what tells a wrong passphrase from a damaged file. The two need
// opposite treatment: damage is set aside and lived without, while a file whose
// key is merely missing must be left alone until somebody supplies it.
package vault

import (
	"bytes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"sync"

	pb "github.com/nexusriot/rezoagwe/pkg/proto"
)

const (
	magic    = "RZGWENC1"
	domain   = "rezoagwe/file/v1\x00"
	saltLen  = 16
	checkLen = 8
	nonceLen = 24
	tagLen   = 16

	// HeaderLen is the length of what names the key of a sealed file.
	HeaderLen = len(magic) + saltLen + checkLen
	// BoxOverhead is what Key.Seal adds.
	BoxOverhead = nonceLen + tagLen
)

// Kinds keep one kind of file from being passed off as another.
const (
	State   = "state"
	Journal = "journal"
	Segment = "segment"
	Roster  = "roster"
	Export  = "export"
	Members = "members"
	Chat    = "chat"
	TLS     = "tls"
	Events  = "events"
)

var (
	// ErrLocked means that the data is sealed and none of the keys opens it.
	ErrLocked = errors.New("encrypted")
	// ErrNoKey and ErrWrongKey are the two ways to be locked out.
	ErrNoKey    = fmt.Errorf("%w, and no key was given", ErrLocked)
	ErrWrongKey = fmt.Errorf("%w with another key, or its first bytes are damaged", ErrLocked)
	// ErrDamaged means that the key is right and the data is not.
	ErrDamaged = errors.New("damaged: it does not decrypt")
)

// Vault seals with one passphrase and opens with that and any older ones. A nil
// Vault seals nothing: what it is given is what gets stored.
type Vault struct {
	current string
	older   []string

	mu   sync.Mutex
	key  *Key            // what to seal with, once a salt is settled
	keys map[string]*Key // by header
}

// Key seals and opens under one header.
type Key struct {
	header  []byte
	secret  []byte
	current bool
}

// New returns a vault that seals with passphrase, or stores plain data when that
// is empty, and also opens what the older ones sealed. With neither it is nil.
func New(passphrase string, older ...string) *Vault {
	v := &Vault{current: passphrase, keys: map[string]*Key{}}
	for _, p := range older {
		if p != "" && p != passphrase {
			v.older = append(v.older, p)
		}
	}
	if passphrase == "" && len(v.older) == 0 {
		return nil
	}
	return v
}

// Seals reports whether the vault encrypts what it is given.
func (v *Vault) Seals() bool { return v != nil && v.current != "" }

// Sealed reports whether data is encrypted.
func Sealed(data []byte) bool { return bytes.HasPrefix(data, []byte(magic)) }

var derived sync.Map // [2]string{passphrase, salt} -> []byte

func derive(passphrase string, salt []byte) []byte {
	id := [2]string{passphrase, string(salt)}
	if key, ok := derived.Load(id); ok {
		return key.([]byte)
	}
	key := pb.StretchKey(passphrase, append([]byte(domain), salt...))
	derived.Store(id, key)
	return key
}

func checkOf(secret []byte) []byte {
	sum := sha256.Sum256(secret)
	return sum[:checkLen]
}

// Key returns the key a header names.
func (v *Vault) Key(header []byte) (*Key, error) {
	if len(header) < HeaderLen {
		return nil, ErrDamaged
	}
	header = header[:HeaderLen]
	if v == nil {
		return nil, ErrNoKey
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	if k := v.keys[string(header)]; k != nil {
		return k, nil
	}
	salt, check := header[len(magic):len(magic)+saltLen], header[len(magic)+saltLen:]
	for i, p := range append([]string{v.current}, v.older...) {
		if p == "" {
			continue
		}
		secret := derive(p, salt)
		if !bytes.Equal(checkOf(secret), check) {
			continue
		}
		k := &Key{header: bytes.Clone(header), secret: secret, current: i == 0}
		v.keys[string(header)] = k
		if k.current && v.key == nil {
			v.key = k // one salt for all of a node's files means deriving one key
		}
		return k, nil
	}
	return nil, ErrWrongKey
}

// Sealer returns the key to seal with, or nil when data is stored as it is.
func (v *Vault) Sealer() *Key {
	if !v.Seals() {
		return nil
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.key == nil {
		salt := random(saltLen)
		secret := derive(v.current, salt)
		header := append(append([]byte(magic), salt...), checkOf(secret)...)
		v.key = &Key{header: header, secret: secret, current: true}
		v.keys[string(header)] = v.key
	}
	return v.key
}

// Seal encrypts data, or returns it as it is when the vault does not encrypt.
func (v *Vault) Seal(kind string, data []byte) []byte {
	k := v.Sealer()
	if k == nil {
		return data
	}
	return append(bytes.Clone(k.header), k.Seal(kind, data)...)
}

// Open returns what was sealed. Data that is not sealed is returned as it is.
// current says that this is how the vault would store it now.
func (v *Vault) Open(kind string, data []byte) (plain []byte, current bool, err error) {
	if !Sealed(data) {
		return data, !v.Seals(), nil
	}
	k, err := v.Key(data)
	if err != nil {
		return nil, false, err
	}
	plain, err = k.Open(kind, data[HeaderLen:])
	return plain, k.current, err
}

// Header is what a file sealed with this key begins with.
func (k *Key) Header() []byte { return k.header }

// Current reports whether k, or for nil no key, is what v seals with.
func (v *Vault) Current(k *Key) bool {
	if k == nil {
		return !v.Seals()
	}
	return k.current
}

// Seal returns a fresh nonce and the box for data.
func (k *Key) Seal(kind string, data []byte) []byte {
	return k.seal(random(nonceLen), kind, data)
}

func (k *Key) seal(nonce []byte, kind string, data []byte) []byte {
	out := make([]byte, nonceLen, nonceLen+len(data)+tagLen)
	copy(out, nonce)
	return k.aead(nonce).Seal(out, nonce[12:], data, k.context(kind))
}

// Open is the opposite of Seal.
func (k *Key) Open(kind string, sealed []byte) ([]byte, error) {
	if len(sealed) < BoxOverhead {
		return nil, ErrDamaged
	}
	nonce := sealed[:nonceLen]
	plain, err := k.aead(nonce).Open(nil, nonce[12:], sealed[nonceLen:], k.context(kind))
	if err != nil {
		return nil, ErrDamaged
	}
	return plain, nil
}

func (k *Key) context(kind string) []byte { return append(bytes.Clone(k.header), kind...) }

func (k *Key) aead(nonce []byte) cipher.AEAD {
	aead, err := pb.XAES(k.secret, nonce)
	if err != nil {
		panic(err) // the key is always 32 bytes
	}
	return aead
}

func random(n int) []byte {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(err) // no source of randomness: nothing here can be made safe
	}
	return b
}
