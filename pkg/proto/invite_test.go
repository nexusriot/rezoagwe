package proto

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nexusriot/rezoagwe/pkg/qr"
)

const joiningPath = "../../testdata/joining.json"

// joiningVectors are read by all three implementations. After
// `go test ./pkg/proto -run TestJoiningVectors -update` they are this one's.
type joiningVectors struct {
	Codes []struct {
		Code    string   `json:"code"`
		Cluster string   `json:"cluster"`
		Admin   string   `json:"admin"`
		Addrs   []string `json:"addrs"`
		Secret  string   `json:"secret"`
		Expires int64    `json:"expires"`
		Key     string   `json:"key"`
		KeyID   string   `json:"key_id"`
	} `json:"codes"`
	Broken []string `json:"broken"`
	Frame  struct {
		Code   int    `json:"code"` // of Codes, whose key it is sealed with
		TS     int64  `json:"ts"`
		Frame  string `json:"frame"`
		Member string `json:"member"`
		Body   string `json:"body"`
	} `json:"frame"`
	Record struct {
		Cluster string    `json:"cluster"`
		Admin   string    `json:"admin"`
		Record  KeyRecord `json:"record"`
	} `json:"record"`
	QR []struct {
		Text   string `json:"text"`
		Size   int    `json:"size"`
		SHA256 string `json:"sha256"` // of the rows, joined by line feeds
	} `json:"qr"`
}

func rowsHash(t *testing.T, text string) (int, string) {
	t.Helper()
	c, err := qr.Encode(text)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256([]byte(strings.Join(c.Rows(), "\n")))
	return len(c), hex.EncodeToString(sum[:])
}

func TestJoiningVectors(t *testing.T) {
	data, err := os.ReadFile(joiningPath)
	if err != nil {
		t.Fatal(err)
	}
	var v joiningVectors
	if err := json.Unmarshal(data, &v); err != nil {
		t.Fatal(err)
	}
	if *updateVectors {
		updateJoining(t, &v)
	}
	for _, c := range v.Codes {
		secret, _ := hex.DecodeString(c.Secret)
		want := Invitation{Cluster: c.Cluster, Admin: c.Admin, Addrs: c.Addrs, Secret: secret, Expires: c.Expires}
		if code, err := want.Code(); err != nil || code != c.Code {
			t.Errorf("%s: %q %v", c.Cluster, code, err)
		}
		got, err := ParseInvitation("\n REZOAGWE://" + c.Code[len("rezoagwe:"):40] + "\n  " + c.Code[40:] + " ")
		if err != nil || got.Cluster != c.Cluster || got.Admin != c.Admin || !slices.Equal(got.Addrs, c.Addrs) ||
			hex.EncodeToString(got.Secret) != c.Secret || got.Expires != c.Expires {
			t.Errorf("%s: read as %+v %v", c.Cluster, got, err)
		}
		if key := InviteKey(secret, c.Cluster); hex.EncodeToString(key) != c.Key || KeyID(key) != c.KeyID {
			t.Errorf("%s: another key", c.Cluster)
		}
	}
	for _, b := range v.Broken {
		if got, err := ParseInvitation(b); err == nil {
			t.Errorf("%q was read as %+v", b, got)
		}
	}
	frame, _ := hex.DecodeString(v.Frame.Frame)
	key, _ := hex.DecodeString(v.Codes[v.Frame.Code].Key)
	c := NewCodecWith(CodecOptions{Key: key, Cluster: v.Codes[v.Frame.Code].Cluster})
	c.now = func() time.Time { return time.Unix(v.Frame.TS, 0) }
	if f, err := c.Open(frame); err != nil || f.Kind != KindJoin || f.Member != v.Frame.Member || string(f.Body) != v.Frame.Body {
		t.Errorf("the frame: %+v %v", f, err)
	}
	if FrameKey(frame) != v.Codes[v.Frame.Code].KeyID {
		t.Error("the frame does not name its invitation")
	}
	r := v.Record.Record
	if r.Admin(v.Record.Cluster) != v.Record.Admin || r.Admin("another") != "" {
		t.Error("the key record is not its administrator's")
	}
	for _, change := range []func(*KeyRecord){
		func(r *KeyRecord) { r.Seq++ }, func(r *KeyRecord) { r.Key += "x" }, func(r *KeyRecord) { r.At++ },
	} {
		forged := r
		if change(&forged); forged.Admin(v.Record.Cluster) != "" {
			t.Errorf("a changed key record still counts: %+v", forged)
		}
	}
	for _, q := range v.QR {
		if size, sum := rowsHash(t, q.Text); size != q.Size || sum != q.SHA256 {
			t.Errorf("QR code of %d bytes: %d modules, %s", len(q.Text), size, sum)
		}
	}
	if _, err := qr.Encode(strings.Repeat("x", 667)); err == nil {
		t.Error("a QR code of any length")
	}
}

func updateJoining(t *testing.T, v *joiningVectors) {
	for i := range v.Codes {
		c := &v.Codes[i]
		secret, _ := hex.DecodeString(c.Secret)
		code, err := Invitation{Cluster: c.Cluster, Admin: c.Admin, Addrs: c.Addrs, Secret: secret, Expires: c.Expires}.Code()
		if err != nil {
			t.Fatal(err)
		}
		key := InviteKey(secret, c.Cluster)
		c.Code, c.Key, c.KeyID = code, hex.EncodeToString(key), KeyID(key)
	}
	who, _ := NewIdentity()
	key, _ := hex.DecodeString(v.Codes[v.Frame.Code].Key)
	c := NewCodecWith(CodecOptions{Key: key, Cluster: v.Codes[v.Frame.Code].Cluster, Identity: who, AlwaysSign: true})
	c.now = func() time.Time { return time.Unix(v.Frame.TS, 0) }
	frame, err := c.Message(KindJoin, Join{Nick: "é", Node: "n1", Session: "AAAA"}).Proven()
	if err != nil {
		t.Fatal(err)
	}
	body, _ := json.Marshal(Join{Nick: "é", Node: "n1", Session: "AAAA"})
	v.Frame.Frame, v.Frame.Member, v.Frame.Body = hex.EncodeToString(frame), who.Member(), string(body)
	v.Record.Admin = who.Member()
	v.Record.Record = who.SignKey(v.Record.Cluster, KeyRecord{Seq: 3, Key: "kéy", At: 1767225600})
	good := v.Codes[0].Code
	v.Broken = []string{"", "rezoagwe:", "x", good[:len(good)-1], good + "A", good[:20] + "A" + good[21:], strings.TrimPrefix(good, "rezoagwe:")}
	for i := range v.QR {
		v.QR[i].Size, v.QR[i].SHA256 = rowsHash(t, v.QR[i].Text)
	}
	out, _ := json.MarshalIndent(v, "", " ")
	if err := os.WriteFile(joiningPath, append(out, '\n'), 0o644); err != nil {
		t.Fatal(err)
	}
}
