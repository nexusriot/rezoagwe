package e2e

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"
)

type overview struct {
	Managed bool   `json:"managed"`
	Self    string `json:"self"`
	Role    string `json:"role"`
	Invited string `json:"invited"`
	Members []struct {
		Member string `json:"member"`
		Role   string `json:"role"`
	} `json:"members"`
	Waiting []struct {
		Member string `json:"member"`
		Nick   string `json:"nick"`
	} `json:"waiting"`
}

func (n node) members(t *testing.T) overview {
	t.Helper()
	var o overview
	n.getJSON(t, "/members", &o)
	return o
}

func setRole(t *testing.T, n node, member, role string) {
	t.Helper()
	status, _, body := n.do(t, http.MethodPost, "/members/"+member, fmt.Sprintf(`{"role":%q}`, role), nil)
	if status != http.StatusOK {
		t.Fatalf("%s: giving %s the role %s answered %d: %s", n.name, member, role, status, body)
	}
}

func holdsRole(t *testing.T, n node, role string) {
	t.Helper()
	eventually(t, n.name+" to be "+role, converge, func() (bool, string) {
		o := n.members(t)
		return o.Role == role, fmt.Sprintf("it is %q", o.Role)
	})
}

func holdsKey(t *testing.T, n node, key, want string) {
	t.Helper()
	eventually(t, n.name+" to hold "+key, converge, func() (bool, string) {
		v, _, ok := n.get(t, key)
		return ok && v == want, fmt.Sprintf("it holds %q", v)
	})
}

// valuesProveThemselves expects the administrator, the member and the guest, and
// members/from-member to be everywhere.
func valuesProveThemselves(t *testing.T, author string) {
	t.Helper()
	signedBy := func(n node, key string) (member string, proven bool) {
		var s struct {
			Member string `json:"member"`
			Proven bool   `json:"proven"`
		}
		n.getJSON(t, "/signature/"+key, &s)
		return s.Member, s.Proven
	}
	for _, n := range []node{adminNode, member, guest} {
		if by, proven := signedBy(n, "members/from-member"); by != author || !proven {
			t.Errorf("%s: signed by %q, proven %v; want %s", n.name, by, proven, author)
		}
	}
	// One that says it is somebody's, and is not.
	forged := `{"cluster":"members","entries":[{"action":"set","key":"members/from-member","value":"forged",` +
		`"version":{"counter":999999,"node":"nobody"}}]}`
	status, _, body := adminNode.do(t, http.MethodPost, "/import?mode=merge", forged, nil)
	if status != http.StatusOK || !strings.Contains(body, "no member signed it") {
		t.Errorf("a forged import answered %d: %s", status, body)
	}
	holdsKey(t, adminNode, "members/from-member", "m")
	if status, _, body := member.do(t, http.MethodPost, "/vouch", "", nil); status != http.StatusOK || !strings.Contains(body, `"signed":0`) {
		t.Errorf("there was something to vouch for (%d): %s", status, body)
	}
	if status, _, _ := guest.do(t, http.MethodPost, "/vouch", "", nil); status != http.StatusForbidden {
		t.Errorf("a read-only member vouched: %d", status)
	}
	// Counted on two nodes at the same time: the sum is signed by whoever merged it.
	for _, n := range []node{adminNode, member} {
		if status, _, body := n.do(t, http.MethodPost, "/counter/members/count?by=2", "", nil); status != http.StatusOK {
			t.Fatalf("counting answered %d: %s", status, body)
		}
	}
	for _, n := range []node{adminNode, member, guest} {
		holdsKey(t, n, "members/count", "4")
		if _, proven := signedBy(n, "members/count"); !proven {
			t.Errorf("%s: nobody is shown to have signed the sum", n.name)
		}
	}
}

func setRule(t *testing.T, body string) (adopted int) {
	t.Helper()
	status, _, answer := adminNode.do(t, http.MethodPost, "/rules", body, nil)
	var done struct {
		Adopted int `json:"adopted"`
	}
	if err := json.Unmarshal([]byte(answer), &done); status != http.StatusOK || err != nil {
		t.Fatalf("the rule %s answered %d: %s", body, status, answer)
	}
	return done.Adopted
}

func (n node) rules(t *testing.T) (prefixes []string) {
	t.Helper()
	var rules []struct {
		Prefix string `json:"prefix"`
	}
	n.getJSON(t, "/rules", &rules)
	for _, r := range rules {
		prefixes = append(prefixes, r.Prefix)
	}
	return prefixes
}

// rulesHold has the administrator say which keys the member may change.
func rulesHold(t *testing.T, id string) {
	t.Helper()
	member.put(t, "rules/kept", "before")
	holdsKey(t, adminNode, "rules/kept", "before")
	if status, _, _ := member.do(t, http.MethodPost, "/rules", `{"prefix":"rules/","writers":[]}`, nil); status != http.StatusForbidden {
		t.Errorf("a node that is no administrator made a rule: %d", status)
	}
	if n := setRule(t, `{"prefix":"rules/","writers":[]}`); n != 1 {
		t.Errorf("%d values that were there were signed anew, want 1", n)
	}
	setRule(t, fmt.Sprintf(`{"prefix":"rules/open/","writers":[%q]}`, id[:8]))
	for _, n := range []node{member, guest} {
		eventually(t, n.name+" to have the rules", converge, func() (bool, string) {
			got := n.rules(t)
			return len(got) == 2, fmt.Sprint(got)
		})
	}
	if status, body := member.putStatus(t, "rules/kept", "after"); status != http.StatusForbidden || !strings.Contains(body, "only administrators may change") {
		t.Errorf("a write that a rule forbids answered %d: %s", status, body)
	}
	member.put(t, "rules/open/x", "allowed")
	holdsKey(t, adminNode, "rules/open/x", "allowed")
	holdsKey(t, guest, "rules/open/x", "allowed")
	holdsKey(t, guest, "rules/kept", "before")

	setRule(t, `{"prefix":"rules/","off":true}`)
	eventually(t, "the rule to go", converge, func() (bool, string) {
		status, body := member.putStatus(t, "rules/kept", "after")
		return status == http.StatusNoContent, body
	})
	holdsKey(t, adminNode, "rules/kept", "after")
}

// privateValuesHold has the administrator say who can read which values.
func privateValuesHold(t *testing.T, reader string) {
	t.Helper()
	setReaders := func(body string) (rewritten int) {
		status, _, answer := adminNode.do(t, http.MethodPost, "/private", body, nil)
		var done struct {
			Rewritten int `json:"rewritten"`
		}
		if err := json.Unmarshal([]byte(answer), &done); status != http.StatusOK || err != nil {
			t.Fatalf("the readers %s answered %d: %s", body, status, answer)
		}
		return done.Rewritten
	}
	shows := func(n node, key, state, value string) {
		t.Helper()
		eventually(t, fmt.Sprintf("%s to have %s %s", n.name, key, state), converge, func() (bool, string) {
			status, header, body := n.do(t, http.MethodGet, "/kv/"+key, "", nil)
			got := header.Get("X-Rezoagwe-Private")
			if state == "locked" { // it says so instead of showing something else
				return got == state && status == http.StatusForbidden && !strings.Contains(body, "rezoagwe:private:"), fmt.Sprintf("%d %q %q", status, got, body)
			}
			return got == state && body == value, fmt.Sprintf("%d %q %q", status, got, body)
		})
	}
	member.put(t, "private/old", "swordfish")
	holdsKey(t, adminNode, "private/old", "swordfish")
	if status, _, _ := member.do(t, http.MethodPost, "/private", `{"prefix":"private/","readers":[]}`, nil); status != http.StatusForbidden {
		t.Errorf("a node that is no administrator chose readers: %d", status)
	}
	if n := setReaders(fmt.Sprintf(`{"prefix":"private/","readers":[%q]}`, reader[:8])); n != 1 {
		t.Errorf("%d values that were there were encrypted, want 1", n)
	}
	shows(adminNode, "private/old", "open", "swordfish")
	shows(guest, "private/old", "open", "swordfish")
	shows(member, "private/old", "locked", "")

	// Whoever may write there need not be able to read.
	member.put(t, "private/new", "marlin")
	shows(guest, "private/new", "open", "marlin")
	shows(member, "private/new", "locked", "")
	if status, _, _ := member.do(t, http.MethodGet, "/export", "", nil); status != http.StatusOK {
		t.Errorf("an export answered %d", status)
	}

	setReaders(`{"prefix":"private/","off":true}`)
	shows(member, "private/new", "", "marlin")
	shows(member, "private/old", "", "swordfish")
}

func TestNodesUseTemporaryKeys(t *testing.T) {
	for _, n := range core {
		eventually(t, n.name+" to have the keys of the others", converge, func() (bool, string) {
			with := 0
			for _, l := range n.diagnostics(t).Snapshot.Links {
				if l.Temporary {
					with++
				}
			}
			return with >= len(core)-1, fmt.Sprintf("it has %d", with)
		})
	}
}

// The script of node-tls asks a gateway that made its own certificate.
func TestAGatewayMakesItsOwnCertificate(t *testing.T) {
	eventually(t, "node-tls to get through its script", settle, func() (bool, string) {
		if err := certified.ready(); err != nil {
			return false, err.Error()
		}
		_, _, ok := certified.get(t, "done")
		return ok, "not yet"
	})
	holds := func(key string, want ...string) {
		v, _, _ := certified.get(t, key)
		for _, w := range want {
			if !strings.Contains(v, w) {
				t.Errorf("%s is %q, without %q", key, v, w)
			}
		}
	}
	holds("done", "same kept")
	holds("mode", "600")
	holds("none", "1 ", "-tls-pin")
	holds("wrong", "1 ")
}

// The whole life of a membership, in one go: each step starts from the last.
func TestAnAdministratorDecidesWhoBelongs(t *testing.T) {
	adminNode.put(t, "members/secret", "s")
	ids := map[string]string{}
	eventually(t, "three nodes to ask to join", converge, func() (bool, string) {
		for _, w := range adminNode.members(t).Waiting {
			ids[w.Nick] = w.Member
		}
		return len(ids) == 3, fmt.Sprint(ids)
	})
	if got := member.members(t).Self; got != ids["sybil"] {
		t.Fatalf("node-member shows the id %s, and the administrator %s", got, ids["sybil"])
	}
	if status, body := member.putStatus(t, "members/early", "x"); status != http.StatusForbidden {
		t.Errorf("a write before the approval answered %d: %s", status, body)
	}
	uninvited.put(t, "members/uninvited", "x")
	time.Sleep(6 * time.Second) // a heartbeat, so that everybody was in touch
	for _, n := range []node{member, guest, uninvited} {
		if _, _, ok := n.get(t, "members/secret"); ok {
			t.Errorf("%s was given the store before it was approved", n.name)
		}
	}
	if status, _, _ := member.do(t, http.MethodPost, "/members/"+ids["quentin"], `{"role":"writer"}`, nil); status != http.StatusForbidden {
		t.Errorf("a node that is no administrator decided: %d", status)
	}

	setRole(t, adminNode, ids["sybil"], "writer")
	setRole(t, adminNode, ids["quentin"][:8], "reader")
	holdsRole(t, member, "writer")
	holdsRole(t, guest, "reader")
	holdsKey(t, member, "members/secret", "s")
	holdsKey(t, guest, "members/secret", "s")
	member.put(t, "members/from-member", "m")
	holdsKey(t, adminNode, "members/from-member", "m")
	holdsKey(t, guest, "members/from-member", "m")
	valuesProveThemselves(t, ids["sybil"])
	if status, body := guest.putStatus(t, "members/from-guest", "g"); status != http.StatusForbidden {
		t.Errorf("a read-only member's write answered %d: %s", status, body)
	}
	rulesHold(t, ids["sybil"])
	privateValuesHold(t, ids["quentin"])
	guest.say(t, "the guest may talk")
	eventually(t, "the guest's line", converge, func() (bool, string) {
		return contains(chatTexts(member.chat(t)), "the guest may talk"), "not there"
	})

	// Being removed takes the key of private values away with everything else.
	if status, _, body := adminNode.do(t, http.MethodPost, "/private", fmt.Sprintf(`{"prefix":"left/","readers":[%q,%q]}`, ids["sybil"], ids["quentin"]), nil); status != http.StatusOK {
		t.Fatalf("choosing readers answered %d: %s", status, body)
	}
	setRole(t, adminNode, ids["quentin"], "removed")
	holdsRole(t, guest, "removed")
	if _, _, body := adminNode.do(t, http.MethodGet, "/private", "", nil); !strings.Contains(body, ids["sybil"]) || strings.Contains(body, ids["quentin"]) {
		t.Errorf("who can read after somebody was removed: %s", body)
	}
	eventually(t, "node-member to know", converge, func() (bool, string) {
		return !contains(member.peerAddrs(t), "node-guest:3137"), "it is still a peer"
	})
	member.put(t, "members/after", "x")
	holdsKey(t, adminNode, "members/after", "x")
	time.Sleep(6 * time.Second)
	if _, _, ok := guest.get(t, "members/after"); ok {
		t.Error("a removed node still gets what is written")
	}

	// It was in touch all along, and has achieved nothing.
	if _, _, ok := adminNode.get(t, "members/uninvited"); ok {
		t.Error("the pre-shared key alone was enough to write")
	}
	if got := uninvited.members(t).Invited; got != adminNode.members(t).Self {
		t.Errorf("node-uninvited was not told of the administrator: %q", got)
	}
}
