package e2e

import (
	"bytes"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"
)

// signedFrame makes a packet the way nodes did before encryption: the body in
// the clear, behind a header that authenticates it.
func signedFrame(cluster string, kind byte, body interface{}) []byte {
	mac := hmac.New(sha256.New, []byte("e2e-secret"))
	mac.Write([]byte("rezoagwe/wire/v2\x00" + cluster))
	key := mac.Sum(nil)
	head := make([]byte, 17)
	head[0] = kind
	rand.Read(head[1:9])
	binary.BigEndian.PutUint64(head[9:], uint64(time.Now().Unix()))
	data, _ := json.Marshal(body)
	mac = hmac.New(sha256.New, key)
	mac.Write(head)
	mac.Write(data)
	return bytes.Join([][]byte{head, mac.Sum(nil), data}, nil)
}

const (
	kindKV            = 0
	kindStateRequest  = 2
	kindStateResponse = 3
)

func (n node) udp(t *testing.T, pkt []byte) {
	t.Helper()
	conn, err := net.Dial("udp", n.name+":3137")
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := conn.Write(pkt); err != nil {
		t.Fatal(err)
	}
}

func oldWrite(key string) map[string]interface{} {
	return map[string]interface{}{
		"action": "set", "key": key, "value": "from before encryption",
		"version": map[string]interface{}{"counter": 7, "node": "old-node"},
	}
}

func TestANodeFromBeforeEncryptionWorksOnlyWhereItIsAllowed(t *testing.T) {
	// Allowed: its writes land, and it can fetch the store over a stream.
	upgrading.udp(t, signedFrame("upgrade", kindKV, oldWrite("old-write")))
	eventually(t, "the old node's write", converge, func() (bool, string) {
		_, _, ok := upgrading.get(t, "old-write")
		return ok, "not there"
	})
	conn, err := net.DialTimeout("tcp", upgrading.name+":3137", 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(10 * time.Second))
	req := signedFrame("upgrade", kindStateRequest, map[string]string{"from": "old-node:3137"})
	conn.Write(append(binary.BigEndian.AppendUint32(nil, uint32(len(req))), req...))
	answer, err := io.ReadAll(conn)
	if err != nil || len(answer) < 5 {
		t.Fatalf("no answer to the old node: %d bytes, %v", len(answer), err)
	}
	if answer[4] != kindStateResponse || !bytes.Contains(answer, []byte("from before encryption")) {
		t.Errorf("answered an old node with something it cannot read: % x…", answer[:5])
	}
	// What such a node could not be sent is not taken while it may be there.
	if code, _, body := upgrading.do(t, http.MethodPut, "/kv/binary", "\xff\x00", nil); code != http.StatusConflict {
		t.Errorf("a binary value: status = %d %s, want 409", code, body)
	}
	if !upgrading.hasCheck(t, "do not encrypt yet") {
		t.Error("the diagnostics do not name the node to upgrade")
	}

	// Not allowed, which is the default: refused, counted and named.
	before := solo.metric(t, "rezoagwe_unencrypted_drops_total")
	solo.udp(t, signedFrame("solo", kindKV, oldWrite("old-write")))
	eventually(t, "the refusal to be counted", converge, func() (bool, string) {
		return solo.metric(t, "rezoagwe_unencrypted_drops_total") > before, "not counted"
	})
	if _, _, ok := solo.get(t, "old-write"); ok {
		t.Error("an unencrypted write was taken")
	}
	if !solo.hasCheck(t, "refused because they do not encrypt") {
		t.Error("the diagnostics do not say why the node is refused")
	}
}

func (n node) hasCheck(t *testing.T, title string) bool {
	t.Helper()
	for _, c := range n.diagnostics(t).Checks {
		if strings.Contains(c.Title, title) {
			return true
		}
	}
	return false
}

func TestAClusterWorksWhileItChangesItsKey(t *testing.T) {
	eventually(t, "the two to find each other", converge, func() (bool, string) {
		o, n := keyOld.peerAddrs(t), keyNew.peerAddrs(t)
		return len(o) == 1 && len(n) == 1, fmt.Sprintf("%v %v", o, n)
	})
	keyOld.put(t, "from-old-key", "1")
	keyNew.put(t, "from-new-key", "\xff\x00")
	for _, n := range []node{keyOld, keyNew} {
		for key, value := range map[string]string{"from-old-key": "1", "from-new-key": "\xff\x00"} {
			eventually(t, n.name+" to hold "+key, converge, func() (bool, string) {
				got, _, ok := n.get(t, key)
				return ok && got == value, fmt.Sprintf("%v %q", ok, got)
			})
		}
		if r := n.consistency(t); !r.Converged {
			t.Errorf("%s: %+v", n.name, r)
		}
		if got := n.metric(t, "rezoagwe_auth_failures_total"); got != 0 {
			t.Errorf("%s refused %v packets", n.name, got)
		}
		if !n.hasCheck(t, "use another accepted key") {
			t.Errorf("%s does not say that a node still uses the other key", n.name)
		}
	}
}
