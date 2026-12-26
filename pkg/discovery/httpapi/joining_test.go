package httpapi

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/nexusriot/rezoagwe/pkg/discovery/node"
	"github.com/nexusriot/rezoagwe/pkg/members"
	pb "github.com/nexusriot/rezoagwe/pkg/proto"
)

func TestInvitationsAndTheKeyThroughTheGateway(t *testing.T) {
	n, url := memberGateway(t, members.Self)
	who := strings.Repeat("ab", 16)
	if _, err := n.SetMember(who, pb.RoleWriter); err != nil {
		t.Fatal(err)
	}
	resp := do(t, "POST", url+"/invites", `{"role":"reader","seconds":3600,"addrs":["192.0.2.7:1"]}`, nil)
	if resp.Header.Get("Cache-Control") != "no-store" {
		t.Error("the answer with the code may be cached")
	}
	var i node.Invitation
	if err := json.Unmarshal([]byte(bodyOf(t, resp)), &i); err != nil {
		t.Fatal(err)
	}
	v, err := pb.ParseInvitation(i.Code)
	if err != nil || i.Role != pb.RoleReader || len(v.Addrs) == 0 || v.Addrs[0] != "192.0.2.7:1" || len(i.QR) < 21 {
		t.Fatalf("%+v %v", i, err)
	}
	list := bodyOf(t, do(t, "GET", url+"/members", "", nil))
	if !strings.Contains(list, i.ID) || strings.Contains(list, i.Code) {
		t.Errorf("the list names the invitation and not its code: %s", list)
	}
	for _, c := range []struct {
		method, path, body string
		code               int
	}{
		{"POST", "/invites", `{"role":"admin"}`, 400},
		{"POST", "/invites", `{"seconds":-1}`, 400},
		{"POST", "/invites", `{"seconds":99999999999}`, 400},
		{"POST", "/invites", `x`, 400},
		{"DELETE", "/invites/" + i.ID, "", 204},
		{"DELETE", "/invites/" + i.ID, "", 404},
		{"POST", "/members/" + who, `{"role":"writer","change_key":true}`, 400},
		{"POST", "/key", `{}`, 200},
		{"POST", "/members/" + who, `{"role":"removed","change_key":true}`, 200},
	} {
		if got := do(t, c.method, url+c.path, c.body, nil); got.StatusCode != c.code {
			t.Errorf("%s %s %s: %d", c.method, c.path, c.body, got.StatusCode)
		}
	}
	var k node.KeyStatus
	key := bodyOf(t, do(t, "GET", url+"/key", "", nil))
	if err := json.Unmarshal([]byte(key), &k); err != nil || k.Seq != 2 {
		t.Errorf("%s %v", key, err)
	}
	if strings.Contains(key, n.Members.Keys().Current) {
		t.Error("the key itself is shown")
	}
}

func TestInvitationsNeedAnAdministratorsNode(t *testing.T) {
	_, url := memberGateway(t, strings.Repeat("cd", 16))
	for _, path := range []string{"/invites", "/key"} {
		if got := do(t, "POST", url+path, `{}`, nil); got.StatusCode != http.StatusForbidden {
			t.Errorf("%s: %d", path, got.StatusCode)
		}
	}
}
