package httpapi

import (
	"net/http"
	"strings"
	"testing"

	"github.com/nexusriot/rezoagwe/pkg/discovery/node"
	"github.com/nexusriot/rezoagwe/pkg/members"
	pb "github.com/nexusriot/rezoagwe/pkg/proto"
	"github.com/nexusriot/rezoagwe/pkg/transport"
)

func memberGateway(t *testing.T, admins ...string) (*node.Node, string) {
	t.Helper()
	n, err := node.New(node.Config{
		NodeAddr: "10.0.0.1:1", Transport: transport.NewMemNet(1).Node("10.0.0.1:1"), Admins: admins,
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	n.Start()
	t.Cleanup(n.Stop)
	s, err := Serve(Config{Addr: "127.0.0.1:0"}, n)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return n, s.URL()
}

func TestMembersThroughTheGateway(t *testing.T) {
	n, url := memberGateway(t, members.Self)
	who := strings.Repeat("ab", 16)
	for _, c := range []struct {
		member, body string
		code         int
	}{
		{who, `{"role":"reader"}`, http.StatusOK},
		{who[:8], `{"role":"writer"}`, http.StatusOK},
		{"123456", `{"role":"writer"}`, http.StatusNotFound},
		{who, `{"role":"admin"}`, http.StatusBadRequest},
		{who, `{"role":""}`, http.StatusBadRequest},
		{who, `nonsense`, http.StatusBadRequest},
		{n.Members.Identity().Member(), `{"role":"removed"}`, http.StatusBadRequest},
	} {
		if resp := do(t, "POST", url+"/members/"+c.member, c.body, nil); resp.StatusCode != c.code {
			t.Errorf("%s %s: %d, want %d: %s", c.member, c.body, resp.StatusCode, c.code, bodyOf(t, resp))
		}
	}
	if body := bodyOf(t, do(t, "GET", url+"/members", "", nil)); !strings.Contains(body, `"member":"`+who+`","role":"writer"`) || strings.Contains(body, n.Members.Identity().Secret()) {
		t.Errorf("members: %s", body)
	}
}

func TestANodeWithoutTheRightSaysSo(t *testing.T) {
	_, url := memberGateway(t, strings.Repeat("ab", 16))
	for _, r := range [][3]string{
		{"POST", "/members/" + strings.Repeat("cd", 16), `{"role":"writer"}`},
		{"PUT", "/kv/k", "v"},
		{"POST", "/counter/n", "1"},
		{"POST", "/import", `{"entries":[]}`},
		{"POST", "/vouch", ""},
	} {
		resp := do(t, r[0], url+r[1], r[2], nil)
		if body := bodyOf(t, resp); resp.StatusCode != http.StatusForbidden || !strings.Contains(body, "administrator") {
			t.Errorf("%s %s: %d %s", r[0], r[1], resp.StatusCode, body)
		}
	}
	if resp := do(t, "DELETE", url+"/kv/k", "", nil); resp.StatusCode/100 == 2 {
		t.Errorf("delete: %d", resp.StatusCode)
	}
}

func TestSignaturesThroughTheGateway(t *testing.T) {
	n, url := memberGateway(t, members.Self)
	if _, err := n.Set("a b/k", "v", 0); err != nil {
		t.Fatal(err)
	}
	// From before anything was signed.
	if ok, err := n.Model.Store.ApplyWithReason(pb.KVUpdate{Action: pb.KVSet, Key: "old", Value: "v", Version: pb.Version{Counter: 5, Node: "n-0"}}); !ok {
		t.Fatal(err)
	}
	get := func(path, want string, code int) {
		t.Helper()
		resp := do(t, "GET", url+path, "", nil)
		if body := bodyOf(t, resp); resp.StatusCode != code || !strings.Contains(body, want) {
			t.Errorf("%s: %d %s", path, resp.StatusCode, body)
		}
	}
	post := func(body, want string, code int) {
		t.Helper()
		resp := do(t, "POST", url+"/vouch", body, nil)
		if got := bodyOf(t, resp); resp.StatusCode != code || !strings.Contains(got, want) {
			t.Errorf("vouch %q: %d %s", body, resp.StatusCode, got)
		}
	}
	get("/signature/a%20b/k", `"member":"`+n.Members.Identity().Member()+`"`, http.StatusOK)
	get("/signature/a%20b/k", `"proven":true`, http.StatusOK)
	get("/signature/old", `"proven":false`, http.StatusOK)
	get("/signature/none", "no such key", http.StatusNotFound)
	post(`nonsense`, "malformed", http.StatusBadRequest)
	post(`{"keys":[]}`, "no keys", http.StatusBadRequest)
	post(`{"keys":["a b/k"]}`, `"signed":0`, http.StatusOK)
	post(``, `"signed":1`, http.StatusOK)
	get("/signature/old", `"proven":true`, http.StatusOK)
}
