package httpapi

import (
	"net/http"
	"strings"
	"testing"

	"github.com/nexusriot/rezoagwe/pkg/members"
	pb "github.com/nexusriot/rezoagwe/pkg/proto"
)

func TestPrivateValuesThroughTheGateway(t *testing.T) {
	n, url := memberGateway(t, members.Self)
	if body := bodyOf(t, do(t, "GET", url+"/private", "", nil)); strings.TrimSpace(body) != "[]" {
		t.Errorf("none: %s", body)
	}
	do(t, "PUT", url+"/kv/s/a", "swordfish", nil)
	who := strings.Repeat("ab", 16)
	for _, c := range []struct {
		body string
		code int
		want string
	}{
		{`{"prefix":"s/","readers":[]}`, 200, `"rewritten":1`},
		{`{"prefix":"s/","readers":["` + who + `"]}`, 400, "no member that could read"},
		{`{"prefix":"s/","readers":["123456"]}`, 404, "no such member"},
		{`{"prefix":"x"}`, 400, "readers or off"},
		{`{"readers":[]}`, 400, "prefix"},
		{`{"prefix":"x","readers":[],"off":true}`, 400, "readers or off"},
		{`{"prefix":"x","off":true}`, 400, "no rule"},
		{`nonsense`, 400, "malformed"},
	} {
		resp := do(t, "POST", url+"/private", c.body, nil)
		if body := bodyOf(t, resp); resp.StatusCode != c.code || !strings.Contains(body, c.want) {
			t.Errorf("%s: %d %s", c.body, resp.StatusCode, body)
		}
	}
	// A member nobody heard yet has no key to encrypt for.
	if _, err := n.SetMember(who, pb.RoleWriter); err != nil {
		t.Fatal(err)
	}
	if resp := do(t, "POST", url+"/private", `{"prefix":"s/","readers":["`+who+`"]}`, nil); resp.StatusCode != 400 || !strings.Contains(bodyOf(t, resp), "not heard") {
		t.Errorf("%d", resp.StatusCode)
	}
	resp := do(t, "GET", url+"/kv/s/a", "", nil)
	if body := bodyOf(t, resp); body != "swordfish" || resp.Header.Get("X-Rezoagwe-Private") != "open" {
		t.Errorf("%q %v", body, resp.Header)
	}
	if body := bodyOf(t, do(t, "GET", url+"/kv", "", nil)); !strings.Contains(body, `"private":"open"`) || !strings.Contains(body, "swordfish") {
		t.Error(body)
	}
	if resp := do(t, "POST", url+"/counter/s/n", "", nil); resp.StatusCode != http.StatusConflict {
		t.Errorf("a counter: %d", resp.StatusCode)
	}

	// The same value on a node that is no reader.
	other, otherURL := memberGateway(t, who)
	if !other.Model.Store.Apply(n.Model.Store.UpdatesFor([]string{"s/a"})[0]) {
		t.Fatal("not taken")
	}
	resp = do(t, "GET", otherURL+"/kv/s/a", "", nil)
	if body := bodyOf(t, resp); resp.StatusCode != http.StatusForbidden || !strings.Contains(body, "not one of its readers") {
		t.Errorf("%d %s", resp.StatusCode, body)
	}
	for _, path := range []string{"/kv", "/kv?page=1", "/history/s/a"} {
		if body := bodyOf(t, do(t, "GET", otherURL+path, "", nil)); !strings.Contains(body, `"private":"locked"`) || strings.Contains(body, "rezoagwe:private") {
			t.Errorf("%s: %s", path, body)
		}
	}
	if resp := do(t, "POST", otherURL+"/private", `{"prefix":"x","readers":[]}`, nil); resp.StatusCode != http.StatusForbidden {
		t.Errorf("not an administrator: %d", resp.StatusCode)
	}
	if body := bodyOf(t, do(t, "GET", url+"/hooks", "", nil)); strings.TrimSpace(body) != "[]" {
		t.Errorf("hooks: %s", body)
	}
}
