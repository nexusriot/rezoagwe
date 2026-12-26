package proto

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"testing"
	"time"
)

const membersPath = "../../testdata/members.json"

// memberVectors are checked by all three implementations. Signatures are random,
// so each has to accept the others' rather than make the same.
type memberVectors struct {
	Secret string `json:"secret"`
	Public string `json:"public"`
	Member string `json:"member"`

	PSK     string `json:"psk"`
	Cluster string `json:"cluster"`
	Frame   struct {
		Kind  int    `json:"kind"`
		TS    int64  `json:"ts"`
		Body  string `json:"body"`
		Frame string `json:"frame"`
		// Forged is the same with one byte of the signature changed.
		Forged string `json:"forged"`
	} `json:"frame"`
	Chat   ChatMessage  `json:"chat"`
	Record MemberRecord `json:"record"`
}

func TestMemberVectors(t *testing.T) {
	if *updateVectors {
		writeMemberVectors(t)
	}
	data, err := os.ReadFile(membersPath)
	if err != nil {
		t.Fatal(err)
	}
	var v memberVectors
	if err := json.Unmarshal(data, &v); err != nil {
		t.Fatal(err)
	}
	id, err := LoadIdentity(v.Secret)
	if err != nil {
		t.Fatal(err)
	}
	if hex.EncodeToString(id.Public()) != v.Public || id.Member() != v.Member || id.Secret() != v.Secret {
		t.Error("the key reads differently")
	}
	c := NewCodec(v.PSK, v.Cluster)
	c.now = func() time.Time { return time.Unix(v.Frame.TS, 0) }
	frame, _ := hex.DecodeString(v.Frame.Frame)
	f, err := c.Open(frame)
	if err != nil || f.Member != v.Member || string(f.Body) != v.Frame.Body || int(f.Kind) != v.Frame.Kind {
		t.Errorf("frame: %+v, %v", f, err)
	}
	forged, _ := hex.DecodeString(v.Frame.Forged)
	if _, err := c.Open(forged); !errors.Is(err, ErrBadMAC) {
		t.Errorf("forged frame: %v", err)
	}
	if v.Chat.Author() != v.Member {
		t.Error("chat signature refused")
	}
	if v.Record.Admin(v.Cluster) != v.Member || v.Record.Admin("other") != "" {
		t.Error("record signature")
	}
}

func writeMemberVectors(t *testing.T) {
	id, err := NewIdentity()
	if err != nil {
		t.Fatal(err)
	}
	v := memberVectors{Secret: id.Secret(), Public: hex.EncodeToString(id.Public()), Member: id.Member(), PSK: "s3cret", Cluster: "home"}
	v.Frame.Kind, v.Frame.TS, v.Frame.Body = int(KindGoodbye), 1767225600, `{"from":"10.0.0.1:3137","nick":"зоя"}`
	c := NewCodecWith(CodecOptions{PSK: v.PSK, Cluster: v.Cluster, Identity: id})
	c.now = func() time.Time { return time.Unix(v.Frame.TS, 0) }
	nonce := make([]byte, sealNonceLen)
	for i := range nonce {
		nonce[i] = byte(i + 1)
	}
	head, body := c.header(KindGoodbye), []byte(v.Frame.Body)
	sig := id.sign(frameDomain, nonce, head, body)
	good, _ := c.keys.Load().keys[0].frame(memberMagic, nonce, head, id.public, sig, body)
	sig[40] ^= 1
	nonce[0]++
	bad, _ := c.keys.Load().keys[0].frame(memberMagic, nonce, head, id.public, sig, body)
	v.Frame.Frame, v.Frame.Forged = hex.EncodeToString(good), hex.EncodeToString(bad)
	v.Chat = ChatMessage{Sender: "10.0.0.1:3137", Nick: "зоя", Text: "line one\n<b>&two", TS: 1767225600, Action: true, Seq: 7, Node: "n-1"}
	id.SignChat(&v.Chat)
	v.Record = id.SignMember(v.Cluster, MemberRecord{Member: "00112233445566778899aabbccddeeff", Role: RoleReader, Nick: "télé", Node: "n-2", Seq: 3, At: 1767225600})
	data, _ := json.MarshalIndent(v, "", "  ")
	if err := os.WriteFile(membersPath, append(data, '\n'), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestWhichFormAPeerGets(t *testing.T) {
	id, _ := NewIdentity()
	hello := func(o CodecOptions, peer func(*Codec)) byte {
		o.PSK = "k"
		c := NewCodecWith(o)
		peer(c)
		pkts, err := c.Message(KindHello, Hello{}).Frames("p:1")
		if err != nil || len(pkts) != 1 {
			t.Fatalf("%d frames, %v", len(pkts), err)
		}
		return pkts[0][0]
	}
	quiet := func(*Codec) {}
	open := CodecOptions{Identity: id}
	if hello(open, quiet) != sealedMagic {
		t.Error("a peer that may be older got a form it cannot read")
	}
	if hello(open, func(c *Codec) { c.UnderstandsSigned("p:1") }) != memberMagic {
		t.Error("a peer that reads signatures got none")
	}
	if hello(CodecOptions{Identity: id, AlwaysSign: true}, quiet) != memberMagic {
		t.Error("a cluster with administrators sent an unsigned frame")
	}
	// A rendezvous may be older. It only cares who asks when there are administrators.
	c := NewCodecWith(CodecOptions{PSK: "k", Identity: id})
	c.UnderstandsSigned("b:1")
	if pkts, _ := c.Message(KindBootstrapRegister, BootstrapRegister{}).Frames("b:1"); pkts[0][0] != sealedMagic {
		t.Error("a rendezvous got a signed frame")
	}
	c = NewCodecWith(CodecOptions{PSK: "k", Identity: id, AlwaysSign: true})
	if pkts, _ := c.Message(KindBootstrapRegister, BootstrapRegister{}).Frames("b:1"); pkts[0][0] != memberMagic {
		t.Error("a rendezvous that checks members cannot tell who asks")
	}
	// Two plaintexts under one nonce would give the key's stream away.
	m := c.Message(KindHello, Hello{})
	sealed, _ := m.Sealed()
	proven, _ := m.Proven()
	if string(sealed[5:29]) == string(proven[5:29]) {
		t.Error("both forms use one nonce")
	}
}

func TestAMemberCannotSendAnothersFrameOn(t *testing.T) {
	id, _ := NewIdentity()
	c := NewCodecWith(CodecOptions{PSK: "k", Identity: id, AlwaysSign: true})
	pkt, _ := c.Encode(KindGoodbye, Goodbye{From: "a"})
	pkt, _ = c.Message(KindGoodbye, Goodbye{From: "a"}).Proven()
	// Whoever has the psk opens it and seals it again under a new nonce.
	k := c.keys.Load().keys[0]
	aead, _ := XAES(k.seal, pkt[5:29])
	plain, err := aead.Open(nil, pkt[17:29], pkt[29:], pkt[:5])
	if err != nil {
		t.Fatal(err)
	}
	nonce := make([]byte, sealNonceLen)
	again, _ := c.keys.Load().keys[0].frame(memberMagic, nonce, plain)
	if _, err := NewCodec("k", "").Open(again); !errors.Is(err, ErrBadMAC) {
		t.Errorf("taken: %v", err)
	}
}
