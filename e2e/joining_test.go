package e2e

import (
	"fmt"
	"net/http"
	"testing"
	"time"
)

type keyStatus struct {
	ID     string `json:"id"`
	Seq    uint64 `json:"seq"`
	Behind []struct {
		Addr string `json:"addr"`
	} `json:"behind"`
	Away []string `json:"away"`
}

func (n node) key(t *testing.T) keyStatus {
	t.Helper()
	var k keyStatus
	n.getJSON(t, "/key", &k)
	return k
}

func everybodyHasTheKey(t *testing.T, away ...string) {
	t.Helper()
	eventually(t, "the key to be everywhere", converge, func() (bool, string) {
		k := joinAdmin.key(t)
		return len(k.Behind) == 0 && fmt.Sprint(k.Away) == fmt.Sprint(away), fmt.Sprintf("%+v", k)
	})
}

// Coming in with a code, a changed key, a return, and a removal, each from where the
// last one ended.
func TestNodesJoinWithACodeAndTheKeyChanges(t *testing.T) {
	joinAdmin.put(t, "joining/secret", "s")
	roles := func() map[string]int {
		n := map[string]int{}
		for _, m := range joinAdmin.members(t).Members {
			n[m.Role]++
		}
		return n
	}
	eventually(t, "two nodes and the rendezvous to join", converge, func() (bool, string) {
		n := roles()
		return n["writer"] == 2 && n["rendezvous"] == 1, fmt.Sprint(n)
	})
	for _, n := range []node{joinGuest, joinAway} {
		eventually(t, n.name+" to answer", converge, func() (bool, string) {
			err := n.ready()
			return err == nil, fmt.Sprint(err)
		})
		holdsKey(t, n, "joining/secret", "s")
	}
	// Neither was told where the other is: that is what the rendezvous is for.
	eventually(t, "the guest to know the other", converge, func() (bool, string) {
		got := joinGuest.peerAddrs(t)
		return contains(got, "join-away:3137"), fmt.Sprint(got)
	})

	joinAdmin.put(t, "joining/leave", "x")
	eventually(t, "node join-away to leave", converge, func() (bool, string) {
		got := joinAdmin.peerAddrs(t)
		return !contains(got, "join-away:3137"), fmt.Sprint(got)
	})
	first := joinAdmin.key(t).ID
	if status, _, body := joinGuest.do(t, http.MethodPost, "/key", "{}", nil); status != http.StatusForbidden {
		t.Errorf("a node that is no administrator changed the key: %d %s", status, body)
	}
	for i := 0; i < 2; i++ {
		if status, _, body := joinAdmin.do(t, http.MethodPost, "/key", "{}", nil); status != http.StatusOK {
			t.Fatalf("changing the key answered %d: %s", status, body)
		}
	}
	everybodyHasTheKey(t, "sybil")
	joinGuest.put(t, "joining/since", "v")

	joinAdmin.put(t, "joining/return", "x")
	eventually(t, "join-away to be back", converge, func() (bool, string) {
		if err := joinAway.ready(); err != nil {
			return false, err.Error()
		}
		return joinAway.key(t).ID == joinAdmin.key(t).ID, "it has another key"
	})
	holdsKey(t, joinAway, "joining/since", "v")
	everybodyHasTheKey(t)
	if got := joinAdmin.key(t); got.ID == first || got.Seq != 2 {
		t.Errorf("after two changes the key is %+v, and it was %s", got, first)
	}

	id := joinGuest.members(t).Self
	status, _, body := joinAdmin.do(t, http.MethodPost, "/members/"+id, `{"role":"removed","change_key":true}`, nil)
	if status != http.StatusOK {
		t.Fatalf("removing the guest answered %d: %s", status, body)
	}
	holdsRole(t, joinGuest, "removed")
	everybodyHasTheKey(t)
	eventually(t, "the thief to answer", converge, func() (bool, string) {
		err := joinThief.ready()
		return err == nil, fmt.Sprint(err)
	})
	time.Sleep(6 * time.Second) // a heartbeat, so that everybody was in touch
	now := joinAdmin.key(t).ID
	if got := joinAway.key(t).ID; got != now {
		t.Errorf("join-away has the key %s, and the administrator %s", got, now)
	}
	for _, n := range []node{joinGuest, joinThief} {
		if n.key(t).ID == now {
			t.Errorf("%s was given the new key", n.name)
		}
	}
	if got := joinThief.peerAddrs(t); len(got) > 0 {
		t.Errorf("the old key still gets the addresses of the nodes: %v", got)
	}
	if got := joinAdmin.members(t).Waiting; len(got) > 0 {
		t.Errorf("the old key is still an introduction: %v", got)
	}
}
