package proto

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
)

const valuesPath = "../../testdata/values.json"

// valueVectors are signed updates that every port has to judge the same way.
type valueVectors struct {
	Member  string     `json:"member"`
	Cluster string     `json:"cluster"`
	Good    []KVUpdate `json:"good"`
	Bad     []badValue `json:"bad"`
}

type badValue struct {
	Why    string   `json:"why"`
	Update KVUpdate `json:"update"`
}

func TestValueVectors(t *testing.T) {
	if *updateVectors {
		writeValueVectors(t)
	}
	data, err := os.ReadFile(valuesPath)
	if err != nil {
		t.Fatal(err)
	}
	var v valueVectors
	if err := json.Unmarshal(data, &v); err != nil {
		t.Fatal(err)
	}
	if len(v.Good) == 0 || len(v.Bad) == 0 {
		t.Fatal("no cases")
	}
	for _, u := range v.Good {
		if u.Signer(v.Cluster) != v.Member || u.SignerNamed() != v.Member || u.Signer("other") != "" {
			t.Errorf("refused: %+v", u)
		}
	}
	for _, b := range v.Bad {
		if b.Update.Signer(v.Cluster) != "" {
			t.Errorf("accepted: %s", b.Why)
		}
	}
}

func writeValueVectors(t *testing.T) {
	id, err := NewIdentity()
	if err != nil {
		t.Fatal(err)
	}
	v := valueVectors{Member: id.Member(), Cluster: "home"}
	at := Version{Counter: MaxTypedCount, Node: "n-1"}
	for _, u := range []KVUpdate{
		{Action: KVSet, Key: "ключ\n1", Value: "значение <&>\u2028", Version: at},
		{Action: KVSet, Key: "empty", Version: at},
		{Action: KVSet, Key: "binary", Value: "\x00\xff\xfe", Version: at},
		{Action: KVSet, Key: "ttl", Value: "x", Version: at, ExpiresAt: 1767225600},
		{Action: KVDelete, Key: "gone", Version: at, DeletedAt: 1767225600},
		{Action: KVSet, Key: "n", Value: `[["w1",3,1],["w2",1,0]]`, Version: at, Type: TypeCounter},
		{Action: KVSet, Key: "s", Value: `[[["w1",1]],[["é\"",[["w1",1]]]]]`, Version: at, Type: TypeSet, BaseCounter: 4, BaseNode: "n-2"},
	} {
		id.SignValue(v.Cluster, &u)
		v.Good = append(v.Good, u)
	}
	expired := func(u KVUpdate) KVUpdate {
		u.Action, u.Was, u.Value, u.DeletedAt = KVDelete, "2d711642b726b04401627ca9fbac32f5c8530fb1903cc4db02258717921a4881", "", 1767225699
		return u
	}
	ttl := v.Good[3]
	v.Good = append(v.Good, expired(ttl))
	bad := func(why string, u KVUpdate, change func(*KVUpdate)) {
		change(&u)
		v.Bad = append(v.Bad, badValue{why, u})
	}
	plain, del, set := v.Good[0], v.Good[4], v.Good[6]
	bad("not signed", plain, func(u *KVUpdate) { u.By, u.Sig = "", "" })
	bad("another value", plain, func(u *KVUpdate) { u.Value += "x" })
	bad("another key", plain, func(u *KVUpdate) { u.Key += "x" })
	bad("another counter", plain, func(u *KVUpdate) { u.Version.Counter-- })
	bad("another node", plain, func(u *KVUpdate) { u.Version.Node = "n-2" })
	bad("another expiry", ttl, func(u *KVUpdate) { u.ExpiresAt++ })
	bad("a set turned into a delete", plain, func(u *KVUpdate) { u.Action, u.Value = KVDelete, "" })
	bad("a set that never expires turned into an expired one", plain, func(u *KVUpdate) { *u = expired(*u) })
	bad("an expired one with another value", expired(ttl), func(u *KVUpdate) { u.Was = "00" + u.Was[2:] })
	bad("a delete that carries a value", del, func(u *KVUpdate) { u.Value = "x" })
	bad("another time of a delete", del, func(u *KVUpdate) { u.DeletedAt++ })
	bad("another type", set, func(u *KVUpdate) { u.Type = TypeCounter })
	bad("another base", set, func(u *KVUpdate) { u.BaseCounter++ })
	bad("a stray field", plain, func(u *KVUpdate) { u.Was = "00" })
	bad("a line break in the signature", plain, func(u *KVUpdate) { u.Sig = u.Sig[:40] + "\n" + u.Sig[40:] })
	bad("a signature without its padding", plain, func(u *KVUpdate) { u.Sig = strings.TrimRight(u.Sig, "=") })
	bad("a cut signature", plain, func(u *KVUpdate) { u.Sig = u.Sig[:40] })
	bad("a key that is no point of the curve", plain, func(u *KVUpdate) { u.By = "A" + u.By[1:]; u.By = u.By[:84] + "AA==" })
	data, _ := json.MarshalIndent(v, "", "  ")
	if err := os.WriteFile(valuesPath, append(data, '\n'), 0o644); err != nil {
		t.Fatal(err)
	}
}
