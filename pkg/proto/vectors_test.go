package proto

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"os"
	"reflect"
	"testing"
	"time"
)

// testdata/wire.json is checked by all three implementations (wirevectors.test.js,
// WireVectorsTest.kt). After adding a case, fill in the rest of it with
//
//	go test ./pkg/proto -run TestWireVectors -update
var updateVectors = flag.Bool("update", false, "rewrite the expected results in testdata/wire.json")

const wirePath = "../../testdata/wire.json"

type keyVector struct {
	PSK     string `json:"psk"`
	Cluster string `json:"cluster"`
	Key     string `json:"key"`
	ID      string `json:"id"`
}

type frameVector struct {
	PSK     string `json:"psk"`
	Cluster string `json:"cluster"`
	Kind    int    `json:"kind"`
	TS      int64  `json:"ts"`
	Nonce   string `json:"nonce"`
	Body    string `json:"body"`
	// Signed is the form from before encryption, made with the first eight
	// bytes of the nonce.
	Sealed string `json:"sealed"`
	Signed string `json:"signed"`
}

type valueVector struct {
	Bytes string `json:"bytes"`
	Value string `json:"value"`
	Enc   string `json:"enc"`
	Hash  string `json:"hash"`
}

type wireVectors struct {
	Keys   []keyVector   `json:"keys"`
	Frames []frameVector `json:"frames"`
	Values []valueVector `json:"values"`
	// Refused are values no implementation may accept.
	Refused []valueVector `json:"refused"`
	// Messages are bodies that every implementation reads and writes the same.
	Messages []messageVector `json:"messages"`
}

type messageVector struct {
	Kind int             `json:"kind"`
	Body json.RawMessage `json:"body"`
}

// readBack is what a node makes of a message it did not write.
func readBack(t *testing.T, m messageVector) json.RawMessage {
	t.Helper()
	into := map[MessageKind]any{
		KindHello: &Hello{}, KindMembers: &Members{}, KindChatPull: &ChatPull{}, KindChatBacklog: &ChatBacklog{}, KindStateRequest: &StateRequest{},
		KindStateResponse: &StateResponse{}, KindConfirm: &Confirm{}, KindConfirmed: &Confirmed{},
	}[MessageKind(m.Kind)]
	if into == nil {
		t.Fatalf("no message of kind %d here", m.Kind)
	}
	if err := json.Unmarshal(m.Body, into); err != nil {
		t.Fatal(err)
	}
	out, err := json.Marshal(into)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func messagesToShare() []messageVector {
	line := ChatEntry{TS: 7, Sender: "h:1", Nick: "é", Text: "said", Seq: 3, Node: "n1", Key: "k", Sig: "s"}
	msg := ChatMessage{Sender: "h:1", Nick: "é", Text: "said", TS: 7, Seq: 3, Node: "n1", Key: "k", Sig: "s"}
	set := KVUpdate{Action: "set", Key: "k", Value: "v", Version: Version{Counter: 5, Node: "n1"}, By: "b", Sig: "s"}
	typed := KVUpdate{Action: "set", Key: "m", Value: `[["f",1,"n1",null]]`, Type: "map", Version: Version{Counter: 6, Node: "n1"}}
	out := []messageVector{}
	for _, m := range []struct {
		kind MessageKind
		body any
	}{
		{KindHello, Hello{From: "h:1", Nick: "n", ID: "n1", ChatSeq: 9, Caps: []string{"history", "confirm", "maps"}}},
		{KindChatPull, ChatPull{From: "h:2", Seqs: []uint64{3, 1 << 40}, Author: "n1"}},
		{KindChatPull, ChatPull{From: "h:2", Seqs: []uint64{3}}},
		{KindChatBacklog, ChatBacklog{From: "h:2", Messages: []ChatMessage{msg}, Unavailable: []uint64{4}, Author: "n1"}},
		{KindHello, Hello{From: "h:1", Caps: []string{"rules"}, Members: "m", Rules: "r", Session: "c2Vzc2lvbg=="}},
		{KindMembers, Members{From: "h:1", Records: []MemberRecord{{Member: "aa", Role: RoleWriter, Seq: 1, At: 2, By: "b", Sig: "s"}}, Rules: []WriteRule{
			{Prefix: "", Writers: []string{AnyWriter}, Seq: 1, At: 2, By: "b", Sig: "s"},
			{Prefix: "é/", Writers: []string{}, Off: true, Seq: 3, At: 4, By: "b", Sig: "s"},
		}}},
		{KindStateRequest, StateRequest{From: "h:2", Session: "c2Vzc2lvbg=="}},
		{KindStateRequest, StateRequest{From: "h:2"}},
		{KindStateRequest, StateRequest{From: "h:2", Have: "c3Vt", Chunks: true, ChatLines: 5000, ChatSince: 100}},
		{KindStateResponse, StateResponse{KV: []KVUpdate{set}, Typed: []KVUpdate{typed}, Chat: ChatLog{line}, More: true}},
		{KindStateResponse, StateResponse{KV: []KVUpdate{}}},
		{KindConfirm, Confirm{From: "h:2", Update: set}},
		{KindConfirm, Confirm{From: "h:2", Update: typed}},
		{KindConfirmed, Confirmed{From: "h:1", ID: "n1", State: ConfirmRefused, Reason: "why"}},
		{KindConfirmed, Confirmed{From: "h:1", ID: "n1", State: ConfirmSynced}},
	} {
		body, _ := json.Marshal(m.body)
		out = append(out, messageVector{int(m.kind), body})
	}
	return out
}

func hashHex(v string) string {
	sum := sha256.Sum256([]byte(v))
	return hex.EncodeToString(sum[:])
}

func TestWireVectors(t *testing.T) {
	raw, err := os.ReadFile(wirePath)
	if err != nil {
		t.Fatal(err)
	}
	var want, got wireVectors
	if err := json.Unmarshal(raw, &want); err != nil {
		t.Fatal(err)
	}
	unhex := func(s string) []byte {
		b, err := hex.DecodeString(s)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	for _, v := range want.Keys {
		key := DeriveKey(v.PSK, v.Cluster)
		v.Key, v.ID = hex.EncodeToString(key), KeyID(key)
		got.Keys = append(got.Keys, v)
	}
	for _, v := range want.Frames {
		at := func() time.Time { return time.Unix(v.TS, 0) }
		c := NewCodecWith(CodecOptions{PSK: v.PSK, Cluster: v.Cluster, AllowUnencrypted: true})
		c.now = at
		nonce, body := unhex(v.Nonce), []byte(v.Body)
		sealed, err := c.keys.Load().keys[0].frame(sealedMagic, nonce, c.header(MessageKind(v.Kind)), body)
		if err != nil {
			t.Fatal(err)
		}
		v.Sealed, v.Signed = hex.EncodeToString(sealed), hex.EncodeToString(c.sign(MessageKind(v.Kind), nonce[:signNonceLen], body))
		got.Frames = append(got.Frames, v)
		if f, err := c.Open(sealed); err != nil || int(f.Kind) != v.Kind || !bytes.Equal(f.Body, body) {
			t.Errorf("sealed frame opened as %+v, %v", f, err)
		}
		if _, err := c.Open(unhex(v.Signed)); !errors.Is(err, ErrTwin) {
			t.Errorf("the signed form after the sealed one: %v", err)
		}
	}
	for _, v := range want.Values {
		raw := string(unhex(v.Bytes))
		v.Value, v.Enc = EncodeValue(raw)
		v.Hash = hashHex(raw)
		got.Values = append(got.Values, v)
	}
	for _, v := range want.Refused {
		if _, err := DecodeValue(v.Value, v.Enc); err == nil {
			t.Errorf("accepted %+v", v)
		}
		got.Refused = append(got.Refused, v)
	}
	if *updateVectors {
		want.Messages = messagesToShare()
	}
	for _, v := range want.Messages {
		var compact bytes.Buffer
		if err := json.Compact(&compact, v.Body); err != nil {
			t.Fatal(err)
		}
		v.Body = readBack(t, v)
		if !bytes.Equal(v.Body, compact.Bytes()) {
			t.Errorf("kind %d: %s was read as %s", v.Kind, compact.Bytes(), v.Body)
		}
		got.Messages = append(got.Messages, v)
	}
	want.Messages = got.Messages // compared above, as the file is indented
	if *updateVectors {
		out, err := json.MarshalIndent(got, "", " ")
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(wirePath, append(out, '\n'), 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	if !reflect.DeepEqual(want, got) {
		g, _ := json.Marshal(got)
		w, _ := json.Marshal(want)
		t.Errorf("\n got %s\nwant %s", g, w)
	}
}
