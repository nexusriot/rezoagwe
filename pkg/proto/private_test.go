package proto

import (
	"bytes"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"flag"
	"os"
	"strings"
	"testing"
)

var updatePrivate = flag.Bool("update-private", false, "rewrite testdata/private.json")

const privateVectors = "../../testdata/private.json"

type privateValue struct {
	Key    string `json:"key"`
	Hex    string `json:"hex"` // the value
	Stored string `json:"stored"`
}

type privateFile struct {
	Cluster string `json:"cluster"`
	Admin   string `json:"admin"`
	// Reader is the private key of a member, and Reads what they read.
	Reader string         `json:"reader"`
	Sender string         `json:"sender"` // the private key of the temporary pair, and
	Nonce  string         `json:"nonce"`  // the nonce of the first value
	Rule   PrivateRule    `json:"rule"`
	Off    PrivateRule    `json:"off"`
	KeyIDs []string       `json:"key_ids"` // of the rule, newest first
	Values []privateValue `json:"values"`
	// Unreadable must not open, and Bad are rules nobody takes.
	Unreadable []privateValue `json:"unreadable"`
	Bad        []PrivateRule  `json:"bad"`
}

func makePrivateVectors(t *testing.T) privateFile {
	t.Helper()
	admin, _ := NewIdentity()
	reader, _ := NewIdentity()
	f := privateFile{Cluster: "home", Admin: admin.Member(), Reader: reader.Secret()}
	readers := map[string]string{
		admin.Member():  base64.StdEncoding.EncodeToString(admin.Public()),
		reader.Member(): base64.StdEncoding.EncodeToString(reader.Public()),
	}
	var keys []*BoxKey
	for range 3 {
		k, _ := NewBoxKey()
		keys = append(keys, k)
		f.KeyIDs = append(f.KeyIDs, k.ID())
	}
	rule := func(r PrivateRule) PrivateRule {
		r.Prefix, r.Seq, r.At = "secret/é/", 1<<53-1, 1767225600
		if err := r.Fill(f.Cluster, keys, readers); err != nil {
			t.Fatal(err)
		}
		return admin.SignPrivate(f.Cluster, r)
	}
	f.Rule = rule(PrivateRule{Readers: []string{reader.Member()}})
	f.Off = rule(PrivateRule{Readers: []string{}, Off: true})

	own, _ := NewBoxKey()
	nonce := bytes.Repeat([]byte{7}, sealNonceLen)
	f.Sender, f.Nonce = hex.EncodeToString(own.priv.Bytes()), hex.EncodeToString(nonce)
	for i, v := range []string{"swordfish", "", "\xff\x00\x80", strings.Repeat("é", 300)} {
		s, err := newPrivateSender(own, keys[i%3].Public())
		if err != nil {
			t.Fatal(err)
		}
		nonce[0] = byte(i)
		if i == 0 {
			f.Nonce = hex.EncodeToString(nonce)
		}
		key := "secret/é/" + string(rune('a'+i))
		stored, err := s.sealWith(nonce, f.Cluster, key, v)
		if err != nil {
			t.Fatal(err)
		}
		f.Values = append(f.Values, privateValue{key, hex.EncodeToString([]byte(v)), stored})
	}
	good := f.Values[0].Stored
	stranger, _ := NewBoxKey()
	s, _ := NewPrivateSender(stranger.Public())
	foreign, _ := s.Seal(f.Cluster, "k", "v")
	f.Unreadable = []privateValue{
		{Key: "secret/é/other", Stored: good},
		{Key: "secret/é/a", Stored: good[:len(good)-8] + "AAAA" + good[len(good)-4:]},
		{Key: "secret/é/a", Stored: good[:len(good)-4]},
		{Key: "secret/é/a", Stored: privateMark + keys[0].ID() + ":"},
		{Key: "secret/é/a", Stored: privateMark + keys[0].ID() + ":!!!!"},
		{Key: "k", Stored: foreign},
	}
	bad := func(change func(*PrivateRule)) {
		r := f.Rule
		r.Readers, r.Boxes = append([]string{}, r.Readers...), append([]PrivateBox{}, r.Boxes...)
		change(&r)
		f.Bad = append(f.Bad, admin.SignPrivate(f.Cluster, r))
	}
	bad(func(r *PrivateRule) { r.Off = true })
	bad(func(r *PrivateRule) { r.Boxes[0], r.Boxes[1] = r.Boxes[1], r.Boxes[0] })
	bad(func(r *PrivateRule) { r.Boxes[0].Box = "AAAA" })
	bad(func(r *PrivateRule) { r.Public = "AAAA" })
	bad(func(r *PrivateRule) { r.Older = "AAAA" })
	bad(func(r *PrivateRule) { r.Readers = []string{"somebody"} })
	bad(func(r *PrivateRule) { r.Prefix = strings.Repeat("p", MaxRulePrefix+1) })
	forged := f.Rule
	forged.Readers = []string{}
	f.Bad = append(f.Bad, forged)
	return f
}

func TestPrivateVectors(t *testing.T) {
	if *updatePrivate {
		data, _ := json.MarshalIndent(makePrivateVectors(t), "", "  ")
		if err := os.WriteFile(privateVectors, append(data, '\n'), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	data, err := os.ReadFile(privateVectors)
	if err != nil {
		t.Fatal(err)
	}
	var f privateFile
	if err := json.Unmarshal(data, &f); err != nil {
		t.Fatal(err)
	}
	reader, err := LoadIdentity(f.Reader)
	if err != nil {
		t.Fatal(err)
	}
	for name, r := range map[string]PrivateRule{"rule": f.Rule, "off": f.Off} {
		if r.Check() != nil || r.Admin(f.Cluster) != f.Admin || r.Admin("other") != "" {
			t.Errorf("%s: %v, signed by %q", name, r.Check(), r.Admin(f.Cluster))
		}
		keys := r.Keys(f.Cluster, reader.BoxKey())
		if len(keys) != len(f.KeyIDs) {
			t.Fatalf("%s: %d keys, want %d", name, len(keys), len(f.KeyIDs))
		}
		opener := NewPrivateReader()
		for i, k := range keys {
			if k.ID() != f.KeyIDs[i] {
				t.Errorf("%s: key %d is %s, want %s", name, i, k.ID(), f.KeyIDs[i])
			}
			opener.Add(k)
		}
		for _, v := range f.Values {
			got, err := opener.Open(f.Cluster, v.Key, v.Stored)
			if want, _ := hex.DecodeString(v.Hex); err != nil || got != string(want) {
				t.Errorf("%s: %q: %q, %v", name, v.Key, got, err)
			}
		}
		for i, v := range f.Unreadable {
			if got, err := opener.Open(f.Cluster, v.Key, v.Stored); err == nil {
				t.Errorf("unreadable %d opened: %q", i, got)
			}
		}
		if _, err := opener.Open("other", f.Values[0].Key, f.Values[0].Stored); err == nil {
			t.Error("opened in another cluster")
		}
	}
	other, _ := NewIdentity()
	if f.Rule.Keys(f.Cluster, other.BoxKey()) != nil {
		t.Error("somebody who is no reader got the keys")
	}
	for i, r := range f.Bad {
		if r.Check() == nil && r.Admin(f.Cluster) != "" {
			t.Errorf("bad rule %d is taken", i)
		}
	}

	scalar, _ := hex.DecodeString(f.Sender)
	nonce, _ := hex.DecodeString(f.Nonce)
	own, _ := loadBoxKey(scalar)
	s, err := newPrivateSender(own, f.Rule.Public)
	if err != nil {
		t.Fatal(err)
	}
	value, _ := hex.DecodeString(f.Values[0].Hex)
	if got, _ := s.sealWith(nonce, f.Cluster, f.Values[0].Key, string(value)); got != f.Values[0].Stored {
		t.Errorf("sealed %s, want %s", got, f.Values[0].Stored)
	}
}

func TestOnlySoManyReplacedKeysAreKept(t *testing.T) {
	admin, _ := NewIdentity()
	var keys []*BoxKey
	for range MaxPrivateKeys + 5 {
		k, _ := NewBoxKey()
		keys = append(keys, k)
	}
	r := PrivateRule{Prefix: "p", Readers: []string{}, Seq: 1}
	if err := r.Fill("home", keys, map[string]string{admin.Member(): base64.StdEncoding.EncodeToString(admin.Public())}); err != nil {
		t.Fatal(err)
	}
	if err := r.Check(); err != nil {
		t.Fatal(err)
	}
	if got := r.Keys("home", admin.BoxKey()); len(got) != MaxPrivateKeys+1 || got[0].ID() != keys[0].ID() || got[8].ID() != keys[8].ID() {
		t.Errorf("%d keys", len(got))
	}
}
