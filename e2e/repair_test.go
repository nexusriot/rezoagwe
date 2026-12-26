package e2e

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
)

// repairReport is the answer to POST /repair.
type repairReport struct {
	From      string `json:"from"`
	Rewritten int    `json:"rewritten"`
	Absent    int    `json:"absent"`
	Refused   int    `json:"refused"`
	Keys      []struct {
		Key     string `json:"key"`
		Status  string `json:"status"`
		Version string `json:"version"`
		Error   string `json:"error"`
	} `json:"keys"`
}

// repair makes this node's copy of the named keys authoritative.
func (n node) repair(t *testing.T, keys ...string) repairReport {
	t.Helper()
	body, err := json.Marshal(map[string][]string{"keys": keys})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	code, _, out := n.do(t, http.MethodPost, "/repair", string(body), nil)
	if code != http.StatusOK {
		t.Fatalf("%s: POST /repair = %d: %s", n.name, code, out)
	}
	var report repairReport
	if err := json.Unmarshal([]byte(out), &report); err != nil {
		t.Fatalf("decode repair report: %v", err)
	}
	return report
}

// The cure for the condition the twins are in. They hold different values for
// one key at the identical version, so anti-entropy compares versions, finds
// them equal and is right to do nothing — this cluster stays split for as long
// as both nodes run, and the consistency check can only keep saying so.
//
// This runs after TestTwinsUnderOneIdentityAreReportedNotHidden, which asserts
// the split exists. Order matters: tests here run in the order they are
// written, and this one ends the split deliberately.
func TestRepairEndsASplitAntiEntropyCannot(t *testing.T) {
	const key = "split-brain"

	before, _, ok := twinA.get(t, key)
	if !ok {
		t.Fatalf("twin-a does not hold %s", key)
	}
	if other, _, ok := twinB.get(t, key); !ok || other == before {
		t.Fatalf("the twins are not split on %s: a=%q b=%q (%v)", key, before, other, ok)
	}

	report := twinA.repair(t, key)
	if report.Rewritten != 1 {
		t.Fatalf("repaired %d key(s), want 1: %+v", report.Rewritten, report.Keys)
	}
	if report.From == "" {
		t.Error("the report does not name the node whose copy was made authoritative")
	}

	// twin-b takes it, because the rewrite carries a version that is genuinely
	// newer rather than merely different.
	eventually(t, "twin-b to take twin-a's value", converge, func() (bool, string) {
		got, _, ok := twinB.get(t, key)
		if !ok {
			return false, "twin-b no longer holds the key"
		}
		if got != before {
			return false, "twin-b still holds " + got
		}
		return true, ""
	})

	// And the check that reported the split now reports agreement, which is
	// the only assertion that matters.
	eventually(t, "the twins to agree", converge, func() (bool, string) {
		r := twinA.consistency(t)
		if !r.Converged {
			return false, "the report still says the replicas disagree"
		}
		return true, ""
	})
}

// A key this node does not hold cannot be made authoritative from here, and
// deleting it everywhere instead would be a destructive guess about which
// replica was right.
func TestRepairReportsAKeyTheNodeDoesNotHold(t *testing.T) {
	report := a.repair(t, "never-written-anywhere")
	if report.Absent != 1 || report.Rewritten != 0 {
		t.Fatalf("report = %+v, want one absent and nothing rewritten", report)
	}
}

// "Repair everything" on the wrong node overwrites a cluster with stale data.
func TestRepairRefusesToGuessWhichKeys(t *testing.T) {
	code, _, _ := a.do(t, http.MethodPost, "/repair", `{"keys":[]}`, nil)
	if code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", code)
	}
}

// A value of arbitrary bytes used to be stored intact here and mangled on every
// replica, at the same version, so anti-entropy saw agreement and nothing could
// ever repair it. It then was refused. Now it travels, as base64.
func TestABinaryValueReplicatesAsItsBytes(t *testing.T) {
	const value = "\x00\xff\xfe\x80A"
	a.put(t, "binary-value", value)
	for _, n := range core {
		eventually(t, n.name+" to hold the same bytes", converge, func() (bool, string) {
			got, _, ok := n.get(t, "binary-value")
			return ok && got == value, fmt.Sprintf("%v %q", ok, got)
		})
	}
	for _, e := range b.entries(t) {
		if e.Key == "binary-value" && (e.Value != "AP/+gEE=" || e.Enc != "b64") {
			t.Errorf("listed as %+v", e)
		}
	}
	// A key names the entry in URLs and packets, so it still has to be text.
	if code, _, _ := a.do(t, http.MethodPut, "/kv/%ff%fe", "x", nil); code != http.StatusUnprocessableEntity {
		t.Errorf("a key that is not text: status = %d, want 422", code)
	}
}

// Text that looks unusual is still text, and crosses the cluster byte for byte.
func TestAwkwardButValidValuesStillReplicate(t *testing.T) {
	values := map[string]string{
		"utf8/emoji":    "🙂 ünïcödé 日本語",
		"utf8/control":  "\x00\x01\x02",
		"utf8/quotes":   `"quoted" \backslashed\`,
		"utf8/newlines": "one\ntwo\r\nthree",
	}
	for key, value := range values {
		a.put(t, key, value)
	}
	for key, value := range values {
		for _, n := range core {
			eventually(t, n.name+" to hold "+key, converge, func() (bool, string) {
				got, _, ok := n.get(t, key)
				if !ok {
					return false, "not there yet"
				}
				if got != value {
					return false, "holds different bytes: " + strings.ToValidUTF8(got, "?")
				}
				return true, ""
			})
		}
	}
}

// The rendezvous service is the only component that sees where a node's
// packets really come from, and it used that address only to pick a reply path.
func TestTheRosterReportsWhereANodeWasSeen(t *testing.T) {
	// Every node here advertises its container name, which is what the others
	// reach it by — so there is nothing to report as wrong, and the check must
	// stay silent rather than inventing a mismatch.
	for _, c := range a.diagnostics(t).Checks {
		if strings.Contains(c.Title, "does not see this node at") {
			t.Errorf("a correctly-configured node was told its address is wrong: %s", c.Detail)
		}
	}
	// And the snapshot carries the observation itself once bootstrap answers.
	eventually(t, "bootstrap to report where this node was seen", settle, func() (bool, string) {
		var payload struct {
			Snapshot struct {
				SeenAt string `json:"seen_at"`
			} `json:"snapshot"`
		}
		a.getJSON(t, "/diagnostics", &payload)
		if payload.Snapshot.SeenAt == "" {
			return false, "no observation recorded yet"
		}
		return true, ""
	})
}

// One record in the middle of a journal is damaged. The node would refuse the
// whole file; recovery gives back everything else, under the same identity.
func TestADamagedJournalGivesUpOnlyWhatWasDamaged(t *testing.T) {
	eventually(t, "node-damaged to be recovered", settle, func() (bool, string) {
		if err := damaged.ready(); err != nil {
			return false, err.Error()
		}
		_, _, ok := damaged.get(t, "after")
		return ok, "not yet"
	})
	if got, _, _ := damaged.get(t, "after"); got != "exit 5" {
		t.Errorf("recover ended with %q, want the code for an incomplete state", got)
	}
	if got, _, _ := damaged.get(t, "third"); got != "kept" {
		t.Errorf("the record after the damage is lost: %q", got)
	}
	if got, _, ok := damaged.get(t, "second"); ok {
		t.Errorf("a record that fails its checksum came back as %q", got)
	}
	if first, _, _ := damaged.get(t, "first"); !strings.Contains(first, damaged.health(t).NodeID) {
		t.Errorf("came back as another node: %s, was %s", damaged.health(t).NodeID, first)
	}
}

// node-c paces what it sends to repair its peers. Everything the suite asks of
// it holds all the same, and nothing may be left waiting in its queues.
func TestALimitOnRepairsLeavesNothingBehind(t *testing.T) {
	if got := c.diagnostics(t).Snapshot.RepairRate; got != 2_000_000 {
		t.Fatalf("node-c reports a repair rate of %d", got)
	}
	eventually(t, "node-c's repair queues to empty", settle, func() (bool, string) {
		for _, r := range c.diagnostics(t).Snapshot.Repairs {
			if r.Queued > 0 {
				return false, fmt.Sprintf("%d waiting for %s", r.Queued, r.Addr)
			}
		}
		return c.metric(t, "rezoagwe_repair_queued") == 0, "the gauge disagrees"
	})
}
