package proto

import (
	"bytes"
	"encoding/hex"
	"testing"
)

// The two vectors published with the XAES-256-GCM specification.
func TestXAESPublishedVectors(t *testing.T) {
	for _, v := range []struct {
		key  byte
		aad  string
		want string
	}{
		{1, "", "ce546ef63c9cc60765923609b33a9a1974e96e52daf2fcf7075e2271"},
		{3, "c2sp.org/XAES-256-GCM", "986ec1832593df5443a179437fd083bf3fdb41abd740a21f71eb769d"},
	} {
		nonce := []byte("ABCDEFGHIJKLMNOPQRSTUVWX")
		aead, err := XAES(bytes.Repeat([]byte{v.key}, 32), nonce)
		if err != nil {
			t.Fatal(err)
		}
		if got := hex.EncodeToString(aead.Seal(nil, nonce[12:], []byte("XAES-256-GCM"), []byte(v.aad))); got != v.want {
			t.Errorf("key %d: %s, want %s", v.key, got, v.want)
		}
	}
}

func TestStretchIsPBKDF2(t *testing.T) {
	// RFC 7914 section 11, first 32 bytes.
	if got := hex.EncodeToString(pbkdf2Block([]byte("passwd"), []byte("salt"), 1)); got != "55ac046e56e3089fec1691c22544b605f94185216dde0465e68b9d57c20dacbc" {
		t.Error(got)
	}
	if got := hex.EncodeToString(pbkdf2Block([]byte("Password"), []byte("NaCl"), 80000)); got != "4ddcd8f60b98be21830cee5ef22701f9641a4418d04c0414aeff08876b34ab56" {
		t.Error(got)
	}
}
