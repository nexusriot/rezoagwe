package e2e

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

// Counters, sets and disk-backed storage, between processes.

// operate posts to /counter or /set and returns what the node says the value
// now is. It reports by error, so that goroutines can use it.
func (n node) operate(path, body string) (string, error) {
	resp, err := client.Post(n.url+path, "text/plain", strings.NewReader(body))
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	out, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", err
	}
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("%s: POST %s = %s: %s", n.name, path, resp.Status, out)
	}
	return string(out), nil
}

func (n node) mustOperate(t *testing.T, path, body string) string {
	t.Helper()
	out, err := n.operate(path, body)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// onEvery runs f against every listed node at the same time.
func onEvery(t *testing.T, nodes []node, f func(n node) error) {
	t.Helper()
	errs := make(chan error, len(nodes))
	for _, n := range nodes {
		go func(n node) { errs <- f(n) }(n)
	}
	for range nodes {
		if err := <-errs; err != nil {
			t.Error(err)
		}
	}
	if t.Failed() {
		t.FailNow()
	}
}

// Last-write-wins would keep one of these writes and discard the rest.
func TestIncrementsMadeOnEveryNodeAtOnceAllCount(t *testing.T) {
	ensureRestarted(t, restart, envSeconds("E2E_RESTART_SEC", 30)+settle)
	const each = 20
	onEvery(t, cluster, func(n node) error {
		for i := 0; i < each; i++ {
			if _, err := n.operate("/counter/typed/hits", ""); err != nil {
				return err
			}
		}
		_, err := n.operate("/counter/typed/hits?by=-5", "")
		return err
	})
	valueEverywhere(t, cluster, "typed/hits", fmt.Sprint(len(cluster)*(each-5)), converge)
}

func TestElementsAddedOnEveryNodeAtOnceAllStay(t *testing.T) {
	onEvery(t, cluster, func(n node) error {
		_, err := n.operate("/set/typed/members?op=add", n.name)
		return err
	})
	all := `["node-a","node-b","node-c","node-late","node-limited","node-restart"]`
	valueEverywhere(t, cluster, "typed/members", all, converge)

	b.mustOperate(t, "/set/typed/members?op=remove", "node-late")
	valueEverywhere(t, cluster, "typed/members", strings.Replace(all, `"node-late",`, "", 1), converge)
}

// The refusal has to hold on a node that only learned the type from a peer, and
// a delete has to clear the count everywhere rather than let it merge back.
func TestACounterIsReplacedOnlyAfterADelete(t *testing.T) {
	a.mustOperate(t, "/counter/typed/reset?by=40", "")
	valueEverywhere(t, core, "typed/reset", "40", converge)

	if code, body := b.putStatus(t, "typed/reset", "text"); code != http.StatusConflict {
		t.Fatalf("a plain write over a counter = %d: %s", code, body)
	}
	b.del(t, "typed/reset")
	absentEverywhere(t, core, "typed/reset", converge)

	onEvery(t, core, func(n node) error {
		_, err := n.operate("/counter/typed/reset", "")
		return err
	})
	valueEverywhere(t, core, "typed/reset", "3", converge)
}

// Written before the late joiner existed, so it arrived by state sync or
// repair, neither of which may carry it as an ordinary value.
func TestAJoinerReceivesACounterAsACounter(t *testing.T) {
	waitReady(t, late, envSeconds("E2E_LATE_JOIN_SEC", 25)+settle)
	valueEverywhere(t, []node{late}, preJoinCounter, "3", converge)
	if got := late.mustOperate(t, "/counter/"+preJoinCounter+"?by=2", ""); got != "5" {
		t.Fatalf("the joiner counted to %q, want 5", got)
	}
	valueEverywhere(t, cluster, preJoinCounter, "5", converge)
}

// A node that lost what it last published used to count on from the older
// number, and every peer took its next increments for ones it already had. Its
// next plain write could take a version it had already used for another value.
func TestWritesAfterAnOlderStateIsPutBackStillCount(t *testing.T) {
	all := append([]node{rollback}, core...)
	rollback.mustOperate(t, "/counter/typed/rolled?by=3", "")
	rollback.put(t, "rollback/save", "now")
	eventually(t, "node-rollback to copy its state", converge, func() (bool, string) {
		return countText(rollback.chat(t), "saved") > 0, "not yet"
	})
	rollback.mustOperate(t, "/counter/typed/rolled?by=4", "")
	rollback.mustOperate(t, "/set/typed/rolled-set?op=add", "lost")
	rollback.put(t, "typed/rolled-plain", "lost")
	heard := func(text string) {
		t.Helper()
		for _, n := range core {
			eventually(t, n.name+" to hear "+text, converge, func() (bool, string) {
				return countText(n.chat(t), text) == 1, "not yet"
			})
		}
	}
	for _, text := range []string{"rolled one", "rolled two", "rolled three"} {
		rollback.say(t, text)
		heard(text)
	}
	valueEverywhere(t, all, "typed/rolled-plain", "lost", converge)
	valueEverywhere(t, all, "typed/rolled", "7", converge)
	valueEverywhere(t, all, "typed/rolled-set", `["lost"]`, converge)

	id := rollback.health(t).NodeID
	before := rollback.health(t).UptimeSec
	rollback.put(t, "rollback/restore", "now")
	eventually(t, "node-rollback to come back", settle, func() (bool, string) {
		if err := rollback.ready(); err != nil {
			return false, err.Error()
		}
		return rollback.health(t).UptimeSec < before, "still the first process"
	})
	if now := rollback.health(t).NodeID; now != id {
		t.Fatalf("came back as another node: %s, was %s", now, id)
	}
	lost := map[string]float64{}
	for _, n := range core {
		lost[n.name] = n.metric(t, `rezoagwe_chat_lost_total`)
	}
	rollback.say(t, "rolled back") // a number they have all heard already, once
	heard("rolled back")
	for _, n := range core {
		if got := n.metric(t, `rezoagwe_chat_lost_total`); got != lost[n.name] {
			t.Errorf("%s took the numbers skipped for %v lost lines", n.name, got-lost[n.name])
		}
	}
	rollback.put(t, "typed/rolled-plain", "after")
	rollback.mustOperate(t, "/counter/typed/rolled?by=2", "")
	valueEverywhere(t, all, "typed/rolled-plain", "after", converge)
	rollback.mustOperate(t, "/set/typed/rolled-set?op=add", "after")
	valueEverywhere(t, all, "typed/rolled", "9", converge)
	valueEverywhere(t, all, "typed/rolled-set", `["after","lost"]`, converge)
}

func TestTypedValuesLeaveNoDifferences(t *testing.T) {
	eventually(t, "typed keys to agree on every replica", converge, func() (bool, string) {
		for _, p := range a.consistency(t).Peers {
			if !p.Reachable {
				return false, p.Addr + " did not answer"
			}
			for _, d := range p.Differences {
				if strings.HasPrefix(d.Key, "typed/") || d.Key == preJoinCounter {
					return false, fmt.Sprintf("%s differs on %s: %s against %s", p.Addr, d.Key, d.Local, d.Remote)
				}
			}
		}
		return true, ""
	})
}

// Every node here is of this version, so once greeted they compare trees. A
// capability that got lost on the way would leave them on the flat digest,
// where everything still converges and nothing says so.
func TestReplicasCompareTrees(t *testing.T) {
	for _, n := range core {
		if got := n.metric(t, `rezoagwe_messages_total{kind="tree",direction="received"}`); got == 0 {
			t.Errorf("%s was never sent a tree", n.name)
		}
	}
}

// ---- disk-backed storage ---------------------------------------------------

// awaitCrash waits for node-disk to be killed and come back, and leaves the
// caller at the start of the new process's life.
func awaitCrash(t *testing.T) {
	t.Helper()
	highest := int64(-1)
	eventually(t, "node-disk to be killed and come back", settle, func() (bool, string) {
		resp, err := client.Get(disk.url + "/health")
		if err != nil {
			return false, err.Error() // down, as it should be for a moment
		}
		defer resp.Body.Close()
		var h health
		if err := json.NewDecoder(resp.Body).Decode(&h); err != nil {
			return false, err.Error()
		}
		if h.UptimeSec < highest {
			return true, ""
		}
		highest = h.UptimeSec
		return false, fmt.Sprintf("still up, %ds", h.UptimeSec)
	})
}

// node-disk is alone in its cluster and is killed without warning, over and
// over. Nobody can hand its data back, so what it holds after a crash is what
// it had on disk when it said the write was durable.
func TestDurableWritesSurviveAKillOnDisk(t *testing.T) {
	awaitCrash(t)
	before := disk.health(t)
	if before.Peers != 0 {
		t.Fatalf("node-disk has %d peers, so this test would prove nothing", before.Peers)
	}
	stamp := fmt.Sprint(time.Now().UnixNano())
	big := strings.Repeat("d", bigValue) + stamp

	disk.put(t, "disk/overwritten", strings.Repeat("old", 1000))
	disk.put(t, "disk/overwritten", "new "+stamp)
	disk.put(t, "disk/deleted", strings.Repeat("gone", 1000))
	disk.del(t, "disk/deleted")
	hits := disk.mustOperate(t, "/counter/disk/hits?by=7", "")
	disk.mustOperate(t, "/set/disk/tags?op=add", "kept")
	// Acknowledged last: it covers everything written before it.
	code, hdr, body := disk.do(t, http.MethodPut, "/kv/disk/big", big,
		map[string]string{"X-Rezoagwe-Durability": "durable"})
	if code != http.StatusNoContent || hdr.Get("X-Rezoagwe-Accepted") != "durable" {
		t.Fatalf("durable PUT = %d (%s): %s", code, hdr.Get("X-Rezoagwe-Accepted"), body)
	}

	awaitCrash(t)
	if after := disk.health(t); after.NodeID != before.NodeID {
		t.Errorf("the node changed identity across the crash: %s -> %s", before.NodeID, after.NodeID)
	}
	for key, want := range map[string]string{
		"disk/overwritten": "new " + stamp,
		"disk/big":         big,
		"disk/hits":        hits,
		"disk/tags":        `["kept"]`,
	} {
		if got, _, ok := disk.get(t, key); !ok || got != want {
			t.Errorf("%s: %d bytes came back (found %v), want the %d written", key, len(got), ok, len(want))
		}
	}
	if _, _, ok := disk.get(t, "disk/deleted"); ok {
		t.Error("a deleted key came back after the crash")
	}
	// The counter has to go on from what was saved, not reuse its numbers.
	if got := disk.mustOperate(t, "/counter/disk/hits", ""); got == hits {
		t.Errorf("an increment after the crash left the counter at %s", got)
	}
}
