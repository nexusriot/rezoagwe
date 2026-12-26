package vault

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"os"
	"testing"
)

var update = flag.Bool("update", false, "rewrite testdata/vault.json")

// Every implementation reproduces these: see VaultTest.kt and vault.test.js.
type vector struct {
	Passphrase string `json:"passphrase"`
	Salt       string `json:"salt"`
	Kind       string `json:"kind"`
	Nonce      string `json:"nonce"`
	Plain      string `json:"plain"`
	Sealed     string `json:"sealed"`
}

func TestVaultVectors(t *testing.T) {
	const file = "../../testdata/vault.json"
	var vectors []vector
	if *update {
		for i, v := range []vector{
			{Passphrase: "s3cret", Kind: State, Plain: `{"node_id":"a","clock":3}`},
			{Passphrase: "пароль 🔑", Kind: Export, Plain: ""},
			{Passphrase: "s3cret", Kind: Journal, Plain: "\x00\xff"},
			{Passphrase: "s3cret", Kind: Chat, Plain: `{"ts":1,"text":"é"}`},
		} {
			v.Plain = hex.EncodeToString([]byte(v.Plain))
			v.Salt = hex.EncodeToString(bytes.Repeat([]byte{byte(i + 1)}, saltLen))
			v.Nonce = hex.EncodeToString(bytes.Repeat([]byte{byte(0xf0 + i)}, nonceLen))
			vectors = append(vectors, v)
		}
	} else {
		data, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(data, &vectors); err != nil {
			t.Fatal(err)
		}
	}
	unhex := func(s string) []byte {
		b, err := hex.DecodeString(s)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	for i := range vectors {
		v := &vectors[i]
		secret := derive(v.Passphrase, unhex(v.Salt))
		k := &Key{header: append(append([]byte(magic), unhex(v.Salt)...), checkOf(secret)...), secret: secret}
		got := hex.EncodeToString(append(bytes.Clone(k.header), k.seal(unhex(v.Nonce), v.Kind, unhex(v.Plain))...))
		if *update {
			v.Sealed = got
		} else if got != v.Sealed {
			t.Errorf("%d: %s", i, got)
		}
		plain, current, err := New(v.Passphrase).Open(v.Kind, unhex(v.Sealed))
		if err != nil || !current || hex.EncodeToString(plain) != v.Plain {
			t.Errorf("%d: %x, %v, %v", i, plain, current, err)
		}
	}
	if *update {
		data, _ := json.MarshalIndent(vectors, "", "  ")
		if err := os.WriteFile(file, append(data, '\n'), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func TestTheWrongKeyIsNotDamage(t *testing.T) {
	sealed := New("k").Seal(State, []byte("data"))
	for name, c := range map[string]struct {
		v    *Vault
		kind string
		data []byte
		want error
	}{
		"no key":        {nil, State, sealed, ErrNoKey},
		"wrong key":     {New("other", "another"), State, sealed, ErrWrongKey},
		"damaged":       {New("k"), State, append(bytes.Clone(sealed[:len(sealed)-1]), sealed[len(sealed)-1]^1), ErrDamaged},
		"cut short":     {New("k"), State, sealed[:HeaderLen+3], ErrDamaged},
		"cut very":      {New("k"), State, sealed[:12], ErrDamaged},
		"of other kind": {New("k"), Roster, sealed, ErrDamaged},
	} {
		if _, _, err := c.v.Open(c.kind, c.data); !errors.Is(err, c.want) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if errors.Is(ErrDamaged, ErrLocked) {
		t.Error("damage counts as being locked out")
	}
	if got, current, err := New("new", "k").Open(State, sealed); string(got) != "data" || current || err != nil {
		t.Errorf("with the older key: %q, %v, %v", got, current, err)
	}
	if got := New("", "k").Seal(State, []byte("x")); string(got) != "x" {
		t.Error("sealed without a current key")
	}
}
