package proto

import (
	"bytes"
	"crypto/ecdh"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"testing"
	"time"
)

const sessionPath = "../../testdata/session.json"

// sessionVector is a message under temporary keys that every port opens, and the
// unsigned one they also make byte for byte.
type sessionVector struct {
	PSK      string `json:"psk"`
	Cluster  string `json:"cluster"`
	Sender   string `json:"sender"` // private keys
	Receiver string `json:"receiver"`
	Kind     int    `json:"kind"`
	TS       int64  `json:"ts"`
	Nonce    string `json:"nonce"`
	Body     string `json:"body"`
	Frame    string `json:"frame"`
	// Signed is by Member.
	Signed string `json:"signed"`
	Member string `json:"member"`
}

func ephemeral(t *testing.T, secret string) *sessionKey {
	t.Helper()
	raw, err := hex.DecodeString(secret)
	if err != nil {
		t.Fatal(err)
	}
	k, err := ecdh.P256().NewPrivateKey(raw)
	if err != nil {
		t.Fatal(err)
	}
	return newSessionKey(k, time.Unix(1<<40, 0))
}

func TestSessionVectors(t *testing.T) {
	data, err := os.ReadFile(sessionPath)
	if err != nil && !*updateVectors {
		t.Fatal(err)
	}
	var v sessionVector
	if *updateVectors {
		v = sessionVector{
			PSK: "sëcret", Cluster: "home", Kind: int(KindChat), TS: 1767225600, Body: `{"text":"é"}`,
			Sender:   "0102030405060708090a0b0c0d0e0f101112131415161718191a1b1c1d1e1f20",
			Receiver: "2102030405060708090a0b0c0d0e0f101112131415161718191a1b1c1d1e1f21",
			Nonce:    "000102030405060708090a0b0c0d0e0f1011121314151617",
		}
	} else if err := json.Unmarshal(data, &v); err != nil {
		t.Fatal(err)
	}
	id, _ := NewIdentity()
	at := func() time.Time { return time.Unix(v.TS, 0) }
	from := NewCodecWith(CodecOptions{PSK: v.PSK, Cluster: v.Cluster, Identity: id, AlwaysSign: true})
	from.now, from.session = at, ephemeral(t, v.Sender)
	receiver := ephemeral(t, v.Receiver)
	nonce, _ := hex.DecodeString(v.Nonce)
	made, err := from.sealSession(from.keys.Load().keys[0], receiver.public, 0, nonce, from.header(MessageKind(v.Kind)), []byte(v.Body))
	if err != nil {
		t.Fatal(err)
	}
	if *updateVectors {
		signed, err := from.Message(MessageKind(v.Kind), json.RawMessage(v.Body)).forSession(from.keys.Load().keys[0], receiver.public, true)
		if err != nil {
			t.Fatal(err)
		}
		v.Frame, v.Signed, v.Member = hex.EncodeToString(made), hex.EncodeToString(signed), id.Member()
		out, _ := json.MarshalIndent(v, "", " ")
		if err := os.WriteFile(sessionPath, append(out, '\n'), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if hex.EncodeToString(made) != v.Frame {
		t.Errorf("made %x", made)
	}
	to := NewCodecWith(CodecOptions{PSK: "other", Accept: []string{v.PSK}, Cluster: v.Cluster})
	to.now, to.session = at, receiver
	for frame, member := range map[string]string{v.Frame: "", v.Signed: v.Member} {
		raw, _ := hex.DecodeString(frame)
		f, err := to.Open(raw)
		if err != nil || int(f.Kind) != v.Kind || string(f.Body) != v.Body || f.Member != member || !f.Encrypted {
			t.Errorf("opened as %+v, %v", f, err)
		}
	}
}

// pair are two codecs that have met, and the clock they share.
func pair(t *testing.T) (a, b *Codec, clock *time.Time) {
	t.Helper()
	now := time.Unix(1767225600, 0)
	clock = &now
	a, b = NewCodec("k", "c"), NewCodec("k", "c")
	for _, c := range []*Codec{a, b} {
		c.now = func() time.Time { return *clock }
	}
	greet(a, b)
	return a, b, clock
}

func greet(a, b *Codec) {
	a.LearnSession("b", b.SessionKey())
	b.LearnSession("a", a.SessionKey())
}

func frameTo(t *testing.T, c *Codec, addr string, kind MessageKind, v any) []byte {
	t.Helper()
	pkts, err := c.Message(kind, v).Frames(addr)
	if err != nil || len(pkts) != 1 {
		t.Fatalf("%d frames, %v", len(pkts), err)
	}
	return pkts[0]
}

// The point of it all: with everything that crossed the network and the pre-shared
// key, but without the keys that were thrown away, nothing can be read.
func TestRecordedPacketsStayClosedOnceTheKeysAreGone(t *testing.T) {
	a, b, clock := pair(t)
	secret := KVUpdate{Action: KVSet, Key: "k", Value: "the secret"}
	recorded := frameTo(t, a, "b", KindKV, secret)
	if recorded[0] != sessionMagic {
		t.Fatalf("sent as %#x", recorded[0])
	}
	thief := NewCodec("k", "c") // has the pre-shared key
	thief.now = b.now
	if _, err := thief.Open(recorded); !errors.Is(err, ErrOldSession) {
		t.Errorf("opened with the pre-shared key alone: %v", err)
	}
	// Not even by the nodes themselves, once the key has had its time.
	first := b.session
	*clock = clock.Add(sessionLife)
	b.SessionKey()
	if b.session == first || b.lastSession != first {
		t.Fatal("the key was not replaced after its time")
	}
	*clock = clock.Add(sessionGrace + time.Second)
	b.SessionKey()
	if b.lastSession != nil {
		t.Error("the old key is still there after the grace")
	}
	if _, err := b.Open(recorded); !errors.Is(err, ErrOldSession) {
		t.Errorf("still opened: %v", err)
	}
}

func TestAKeyChangeLosesNothing(t *testing.T) {
	a, b, clock := pair(t)
	*clock = clock.Add(sessionLife - time.Second)
	greet(a, b)
	*clock = clock.Add(2 * time.Second)
	b.SessionKey() // a has not heard of the new one yet
	if _, err := b.Open(frameTo(t, a, "b", KindKV, KVUpdate{Key: "k"})); err != nil {
		t.Errorf("sealed for the key before: %v", err)
	}
	greet(a, b)
	if _, err := b.Open(frameTo(t, a, "b", KindKV, KVUpdate{Key: "k"})); err != nil {
		t.Errorf("sealed for the new key: %v", err)
	}
	// A sender never uses a key so long that the receiver has dropped it.
	if sessionMemory+DefaultSkew > sessionGrace {
		t.Error("a key is used for longer than it is opened")
	}
}

func TestWhatGoesUnderTemporaryKeys(t *testing.T) {
	a, b, clock := pair(t)
	for kind := MessageKind(0); kind < KindBootstrapRegister; kind++ {
		open := kind == KindHello || kind == KindGoodbye || kind == KindMembers || kind == KindStateRequest
		pkt := frameTo(t, a, "b", kind, struct{}{})
		if (pkt[0] == sessionMagic) == open {
			t.Errorf("%s sent as %#x", kind, pkt[0])
		}
		if f, err := b.Open(pkt); err != nil || f.Kind != kind {
			t.Errorf("%s: %+v, %v", kind, f, err)
		}
	}
	if links := a.Links(); len(links) != 0 {
		t.Errorf("links before anything was heard: %+v", links)
	}
	a.Heard("b", Frame{Encrypted: true})
	if links := a.Links(); len(links) != 1 || !links[0].Temporary {
		t.Errorf("links: %+v", links)
	}
	// To somebody who gave no key, or not lately, and to one that went back to an
	// older version, it goes in the form they read.
	*clock = clock.Add(sessionMemory)
	if pkt := frameTo(t, a, "b", KindKV, struct{}{}); pkt[0] != sealedMagic {
		t.Errorf("an old key was used: %#x", pkt[0])
	}
	greet(a, b)
	a.LearnSession("b", "")
	if pkt := frameTo(t, a, "b", KindKV, struct{}{}); pkt[0] != sealedMagic {
		t.Errorf("sent to an old version: %#x", pkt[0])
	}
	if pkt := frameTo(t, a, "x", KindKV, struct{}{}); pkt[0] != sealedMagic {
		t.Errorf("sent to a stranger: %#x", pkt[0])
	}
}

func TestAnswersUseTheKeyOfTheRequest(t *testing.T) {
	a, b, _ := pair(t)
	f, err := b.Open(frameTo(t, a, "b", KindFingerprint, struct{}{}))
	if err != nil {
		t.Fatal(err)
	}
	// b need not know where the request came from.
	b.LearnSession("a", "")
	answer, err := b.Message(KindFingerprintReply, struct{}{}).Reply(f)
	if err != nil || answer[0] != sessionMagic {
		t.Fatalf("%v, %#x", err, answer[0])
	}
	if _, err := a.Open(answer); err != nil {
		t.Error(err)
	}
	// A state request is readable without, and brings a key for its answer.
	stranger := NewCodec("k", "c")
	stranger.now = b.now
	pkt := frameTo(t, stranger, "b", KindStateRequest, StateRequest{Session: stranger.SessionKey()})
	if f, err = b.Open(pkt); err != nil || pkt[0] != sealedMagic {
		t.Fatalf("%v, %#x", err, pkt[0])
	}
	f.AnswerTo(stranger.SessionKey())
	if answer, err = b.Message(KindStateResponse, struct{}{}).Reply(f); err != nil || answer[0] != sessionMagic {
		t.Fatalf("%v, %#x", err, answer[0])
	}
	if _, err := stranger.Open(answer); err != nil {
		t.Error(err)
	}
	f, _ = b.Open(frameTo(t, stranger, "b", KindStateRequest, StateRequest{}))
	f.AnswerTo("nonsense")
	if answer, _ = b.Message(KindStateResponse, struct{}{}).Reply(f); answer[0] != sealedMagic {
		t.Errorf("answered %#x", answer[0])
	}
}

func TestSessionFramesAreRefused(t *testing.T) {
	a, b, _ := pair(t)
	pkt := frameTo(t, a, "b", KindKV, KVUpdate{Key: "k"})
	for i := range pkt {
		bad := bytes.Clone(pkt)
		bad[i] ^= 1
		if _, err := b.Open(bad); err == nil {
			t.Fatalf("byte %d can be changed", i)
		}
	}
	for n := range pkt {
		if _, err := b.Open(pkt[:n]); err == nil {
			t.Fatalf("opened %d bytes of it", n)
		}
	}
	if len(b.session.opens) != 0 {
		t.Error("a key nobody proved to have was remembered")
	}
	if _, err := b.Open(pkt); err != nil {
		t.Fatal(err)
	}
	if _, err := b.Open(pkt); !errors.Is(err, ErrReplay) {
		t.Errorf("a second time: %v", err)
	}
	// The public keys are in the open, so the pre-shared key has to count.
	outsider := NewCodec("guess", "c")
	outsider.now = a.now
	outsider.LearnSession("b", b.SessionKey())
	if _, err := b.Open(frameTo(t, outsider, "b", KindKV, KVUpdate{Key: "k"})); !errors.Is(err, ErrBadMAC) {
		t.Errorf("without the pre-shared key: %v", err)
	}
	// A frame that says it is signed has to be.
	nonce := make([]byte, sealNonceLen)
	for form, body := range map[byte][]byte{1: []byte("{}"), 2: []byte("{}")} {
		pkt, _ := a.sealSession(a.keys.Load().keys[0], b.session.public, form, nonce, a.header(KindKV), body)
		if _, err := b.Open(pkt); err == nil {
			t.Errorf("form %d was opened", form)
		}
	}
}

func TestSessionKeysAreBounded(t *testing.T) {
	a, b, _ := pair(t)
	for i := range maxLinks + 10 {
		a.LearnSession(string(rune(i+1000)), b.SessionKey())
	}
	if len(a.sessions) > maxLinks {
		t.Errorf("%d peers remembered", len(a.sessions))
	}
}
