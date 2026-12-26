package proto

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"sync"
)

// XAES-256-GCM (c2sp.org/XAES-256-GCM): AES-256-GCM under a key derived from
// the first half of a 24-byte nonce. Every member of a cluster seals with the
// same key and picks nonces at random, and the 12-byte nonce of plain GCM is
// too short for that: it is only safe for about four billion messages.
const (
	sealNonceLen = 24
	sealTagLen   = 16
)

// XAES returns the AES-256-GCM for one 24-byte nonce, whose last 12 bytes it is
// then given.
func XAES(key, nonce []byte) (cipher.AEAD, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	var k1 [aes.BlockSize]byte
	block.Encrypt(k1[:], k1[:])
	var msb byte
	for i := len(k1) - 1; i >= 0; i-- {
		msb, k1[i] = k1[i]>>7, k1[i]<<1|msb
	}
	k1[len(k1)-1] ^= msb * 0x87

	var derived [32]byte
	for i := 0; i < 2; i++ {
		m := derived[i*aes.BlockSize : (i+1)*aes.BlockSize]
		m[1], m[2] = byte(i+1), 'X'
		copy(m[4:], nonce[:12])
		for j := range m {
			m[j] ^= k1[j]
		}
		block.Encrypt(m, m)
	}
	inner, err := aes.NewCipher(derived[:])
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(inner)
}

// stretchRounds makes each guess at a pre-shared key expensive. An observer can
// try guesses against a captured packet for as long as they like, so a short
// key is only as good as the cost of one guess.
const stretchRounds = 600_000

var stretched sync.Map // [2]string{psk, cluster} -> []byte

// DeriveKey turns (psk, cluster) into the key frames are sealed with. An empty
// psk is allowed and only keeps clusters apart: the name is public.
func DeriveKey(psk, cluster string) []byte {
	if cluster == "" {
		cluster = DefaultCluster
	}
	salt := append([]byte(sealDomain+"\x00"), cluster...)
	if psk == "" {
		mac := hmac.New(sha256.New, nil)
		mac.Write(salt)
		return mac.Sum(nil)
	}
	id := [2]string{psk, cluster}
	if key, ok := stretched.Load(id); ok {
		return key.([]byte)
	}
	key := StretchKey(psk, salt)
	stretched.Store(id, key)
	return key
}

// StretchKey turns a passphrase into a 32-byte key, expensively.
//
// The passphrase is hashed to hex first so that every implementation hands its
// PBKDF2 the same ASCII, whatever it does with a password's encoding.
func StretchKey(passphrase string, salt []byte) []byte {
	digest := sha256.Sum256([]byte(passphrase))
	return pbkdf2Block([]byte(hex.EncodeToString(digest[:])), salt, stretchRounds)
}

// pbkdf2Block is PBKDF2-HMAC-SHA256 for exactly one block of output, which is
// what a 32-byte key takes. (crypto/pbkdf2 needs a newer Go than go.mod asks.)
func pbkdf2Block(password, salt []byte, rounds int) []byte {
	prf := hmac.New(sha256.New, password)
	prf.Write(salt)
	prf.Write(binary.BigEndian.AppendUint32(nil, 1))
	u := prf.Sum(nil)
	out := append([]byte(nil), u...)
	for i := 1; i < rounds; i++ {
		prf.Reset()
		prf.Write(u)
		u = prf.Sum(u[:0])
		for j := range out {
			out[j] ^= u[j]
		}
	}
	return out
}

// deriveSignKey is the key of the frames that came before encryption.
func deriveSignKey(psk, cluster string) []byte {
	if cluster == "" {
		cluster = DefaultCluster
	}
	mac := hmac.New(sha256.New, []byte(psk))
	mac.Write([]byte(signDomain + "\x00" + cluster))
	return mac.Sum(nil)
}

// KeyID is a short, non-secret label for a derived key: a hash of it, never a
// prefix of it. Sealed frames carry it to say which key opens them.
func KeyID(key []byte) string {
	sum := sha256.Sum256(key)
	return hex.EncodeToString(sum[:keyIDLen])
}
