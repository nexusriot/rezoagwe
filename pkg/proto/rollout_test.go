package proto

import (
	"bytes"
	"encoding/json"
	"errors"
	"testing"
	"time"
)

func open(t *testing.T, c *Codec, pkt []byte) Frame {
	t.Helper()
	f, err := c.Open(append([]byte(nil), pkt...))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	return f
}

func frames(t *testing.T, c *Codec, to string, kind MessageKind, v interface{}) [][]byte {
	t.Helper()
	out, err := c.Message(kind, v).Frames(to)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestNothingOfAMessageIsReadable(t *testing.T) {
	c := NewCodec("secret", "prod")
	out := frames(t, c, "peer", KindChat, ChatMessage{Sender: "10.0.0.7:3137", Nick: "marguerite", Text: "attack at dawn"})
	if len(out) != 1 {
		t.Fatalf("%d frames, want 1", len(out))
	}
	for _, s := range []string{"attack", "marguerite", "10.0.0.7", "text", "secret", "prod"} {
		if bytes.Contains(out[0], []byte(s)) {
			t.Errorf("the packet shows %q", s)
		}
	}
}

// Every bit is authenticated, the unencrypted head included.
func TestEveryByteIsAuthenticated(t *testing.T) {
	pkt, _ := NewCodec("secret", "prod").Encode(KindKV, KVUpdate{Key: "k"})
	for i := range pkt {
		bad := append([]byte(nil), pkt...)
		bad[i] ^= 1
		if _, err := NewCodec("secret", "prod").Open(bad); err == nil {
			t.Errorf("byte %d can be changed", i)
		}
	}
}

// A node from before encryption is refused by name rather than as noise, but
// only when it really belongs to the cluster.
func TestUnencryptedFramesAreRefused(t *testing.T) {
	old := NewCodecWith(CodecOptions{PSK: "k", AllowUnencrypted: true})
	pkt := frames(t, old, "peer", KindHello, Hello{From: "a:1"})[1]
	f, err := NewCodec("k", "").Open(pkt)
	if !errors.Is(err, ErrUnencrypted) || !bytes.Contains(f.Body, []byte("a:1")) {
		t.Errorf("same cluster: %v, body %q", err, f.Body)
	}
	if _, err := NewCodec("other", "").Open(pkt); !errors.Is(err, ErrBadMAC) {
		t.Errorf("other key: %v", err)
	}
}

// A message sent both ways is taken once, in either order, by a node that
// accepts both and by one that only accepts the encrypted form.
func TestBothFormsArriveOnce(t *testing.T) {
	for _, allow := range []bool{true, false} {
		for _, order := range [][2]int{{0, 1}, {1, 0}} {
			sender := NewCodecWith(CodecOptions{PSK: "k", AllowUnencrypted: true})
			both := frames(t, sender, "peer", KindDirectMessage, ChatMessage{Text: "once"})
			if len(both) != 2 {
				t.Fatalf("%d frames for an unknown peer, want 2", len(both))
			}
			rcv := NewCodecWith(CodecOptions{PSK: "k", AllowUnencrypted: allow})
			taken := 0
			for _, i := range order {
				if _, err := rcv.Open(both[i]); err == nil {
					taken++
				} else if !errors.Is(err, ErrTwin) && !errors.Is(err, ErrUnencrypted) {
					t.Errorf("allow %v, order %v: %v", allow, order, err)
				}
			}
			if taken != 1 {
				t.Errorf("allow %v, order %v: taken %d times", allow, order, taken)
			}
		}
	}
}

func TestAPeerIsAnsweredTheWayItSpeaks(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	c := NewCodecWith(CodecOptions{PSK: "k", AllowUnencrypted: true})
	c.now = func() time.Time { return now }
	forms := func() (s string) {
		for _, pkt := range frames(t, c, "p", KindHello, Hello{}) {
			if pkt[0] == sealedMagic {
				s += "sealed "
			} else {
				s += "signed "
			}
		}
		return s
	}
	check := func(when, want string) {
		t.Helper()
		if got := forms(); got != want {
			t.Errorf("%s: %q, want %q", when, got, want)
		}
	}
	check("never heard", "sealed signed ")
	c.Heard("p", Frame{})
	check("heard unencrypted", "signed ")
	c.Heard("p", Frame{Encrypted: true})
	check("heard encrypted", "sealed ")
	c.Heard("p", Frame{})
	check("one late unencrypted packet", "sealed ")
	now = now.Add(linkMemory + time.Second)
	check("long silent", "sealed signed ")
	c.Heard("p", Frame{})
	check("back on an old version", "signed ")
	c.Understands("p")
	check("said it can do better", "sealed ")

	if n := len(frames(t, NewCodec("k", ""), "p", KindHello, Hello{})); n != 1 {
		t.Errorf("%d frames when unencrypted ones are not allowed", n)
	}
}

func TestReplyMatchesTheRequest(t *testing.T) {
	a := NewCodecWith(CodecOptions{PSK: "k", AllowUnencrypted: true})
	b := NewCodecWith(CodecOptions{PSK: "k", AllowUnencrypted: true})
	for i, pkt := range frames(t, a, "b", KindStateRequest, StateRequest{}) {
		if i == 1 {
			b = NewCodecWith(CodecOptions{PSK: "k", AllowUnencrypted: true}) // or it is a twin
		}
		req := open(t, b, pkt)
		reply, err := b.Message(KindStateResponse, StateResponse{}).Reply(req)
		if err != nil {
			t.Fatal(err)
		}
		if got := open(t, a, reply); got.Encrypted != req.Encrypted {
			t.Errorf("request encrypted %v, reply %v", req.Encrypted, got.Encrypted)
		}
	}
}

// An old node would store the base64 as if it were the value, under the same
// version, and nothing would ever put that right.
func TestBinaryValuesNeverGoUnencrypted(t *testing.T) {
	text, blob := KVUpdate{Key: "t", Value: "text"}, KVUpdate{Key: "b", Value: "\xff\x00"}
	c := NewCodecWith(CodecOptions{PSK: "k", AllowUnencrypted: true})
	c.Heard("old", Frame{})
	if out := frames(t, c, "old", KindKV, blob); len(out) != 0 {
		t.Error("a binary update was sent to an old node")
	}
	if out := frames(t, c, "old", KindKVBatch, KVBatch{Updates: []KVUpdate{blob}}); len(out) != 0 {
		t.Error("an empty batch was sent")
	}
	if out := frames(t, c, "unknown", KindKV, blob); len(out) != 1 || out[0][0] != sealedMagic {
		t.Errorf("%d frames to an unknown peer, want the sealed one", len(out))
	}
	in := []KVUpdate{blob, text, blob, text}
	for _, v := range []interface{}{KVBatch{Updates: in}, StateResponse{KV: in}} {
		out := frames(t, c, "old", KindKVBatch, v)
		var got struct{ Updates, KV []KVUpdate }
		if err := json.Unmarshal(open(t, NewCodecWith(CodecOptions{PSK: "k", AllowUnencrypted: true}), out[0]).Body, &got); err != nil {
			t.Fatal(err)
		}
		if n := len(got.Updates) + len(got.KV); n != 2 {
			t.Errorf("%T: %d updates sent, want the 2 with text", v, n)
		}
	}
	if len(in) != 4 || in[0].Value != blob.Value || in[1].Value != "text" {
		t.Error("the caller's updates were changed")
	}
}

// The three steps of moving to a new key, with the nodes at different steps in
// every combination that can occur.
func TestKeyRotation(t *testing.T) {
	steps := []CodecOptions{
		{PSK: "old"},
		{PSK: "old", Accept: []string{"new"}},
		{PSK: "new", Accept: []string{"old"}},
		{PSK: "new"},
	}
	for from := range steps {
		for to := range steps {
			pkt, _ := NewCodecWith(steps[from]).Encode(KindHello, Hello{})
			f, err := NewCodecWith(steps[to]).Open(pkt)
			if d := from - to; d >= -1 && d <= 1 {
				if err != nil {
					t.Errorf("step %d to %d: %v", from, to, err)
				} else if want := NewCodec(steps[from].PSK, "").KeyFingerprint(); f.Key != want {
					t.Errorf("step %d to %d: opened by %s, want %s", from, to, f.Key, want)
				}
			}
		}
	}
	if _, err := NewCodec("new", "").Open(first(NewCodec("old", "").Encode(KindHello, Hello{}))); !errors.Is(err, ErrBadMAC) {
		t.Errorf("the old key still works after it was dropped: %v", err)
	}
	c := NewCodecWith(CodecOptions{PSK: "a", Accept: []string{"b", "a", "b"}})
	if got := c.AcceptedKeys(); len(got) != 1 {
		t.Errorf("accepted keys %v, want one", got)
	}
}

func first(pkt []byte, _ error) []byte { return pkt }

func TestBinaryValuesSurviveJSON(t *testing.T) {
	for _, v := range []string{"", "text", "\x00", "\xff", "a\xffb", "\xed\xa0\x80", "é\xc3"} {
		data, err := json.Marshal(KVUpdate{Action: KVSet, Key: "k", Value: v, Version: Version{Counter: 1, Node: "n"}})
		if err != nil {
			t.Fatal(err)
		}
		var back KVUpdate
		if err := json.Unmarshal(data, &back); err != nil || back.Value != v {
			t.Errorf("%q came back as %q (%v)", v, back.Value, err)
		}
		if bytes.Contains(data, []byte(`"enc"`)) != IsBinary(v) {
			t.Errorf("%q: %s", v, data)
		}
		if text, _ := EncodeValue(v); IsBinary(v) && EncodedLen(v) != len(text) {
			t.Errorf("%q: EncodedLen %d, want %d", v, EncodedLen(v), len(text))
		}
	}
	for _, bad := range []string{
		`{"key":"k","value":"_w==","enc":"b64"}`, `{"key":"k","value":"/x==","enc":"b64"}`, `{"key":"k","value":"x","enc":"gzip"}`,
	} {
		if err := json.Unmarshal([]byte(bad), &KVUpdate{}); err == nil {
			t.Errorf("accepted %s", bad)
		}
	}
}

func TestLinksAreBounded(t *testing.T) {
	c := NewCodec("", "")
	for i := 0; i < maxLinks+10; i++ {
		c.Heard(string(rune(i+0x4E00)), Frame{Encrypted: true})
	}
	if n := len(c.links); n > maxLinks {
		t.Errorf("%d links", n)
	}
}
