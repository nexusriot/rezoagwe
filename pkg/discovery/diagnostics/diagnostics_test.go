package diagnostics

import (
	"strings"
	"testing"
	"time"

	"github.com/nexusriot/rezoagwe/pkg/discovery/model"
	"github.com/nexusriot/rezoagwe/pkg/discovery/topology"
	"github.com/nexusriot/rezoagwe/pkg/metrics"
)

var now = time.Unix(10_000, 0)

// healthy is a node with nothing wrong with it, which every test starts from
// and breaks in exactly one way.
func healthy() Snapshot {
	return Snapshot{
		Addr:              "10.0.0.1:3137",
		BindAddr:          "10.0.0.1:3137",
		LocalIPv4:         "10.0.0.1",
		Nick:              "alice",
		Cluster:           "rezoagwe",
		KeyFingerprint:    "deadbeef",
		PSKSet:            true,
		UptimeSec:         600,
		StreamListener:    true,
		Seeds:             []string{"10.0.0.9:9999"},
		Peers:             []Peer{{Addr: "10.0.0.2:3137", Nick: "bob", LastSeen: now.Unix() - 2, PeerCount: metrics.PeerCount{PacketsIn: 10, PacketsOut: 10}}},
		Strangers:         []Stranger{},
		Gauges:            metrics.Gauges{Peers: 1, Keys: 3},
		HeartbeatInterval: 5 * time.Second,
		EvictThreshold:    15 * time.Second,
		Topology: topology.Build(topology.Input{
			SelfAddr: "10.0.0.1:3137",
			Peers:    []topology.Peer{{Addr: "10.0.0.2:3137"}},
			Now:      now,
		}),
	}
}

func titles(checks []Check) string {
	var b strings.Builder
	for _, c := range checks {
		b.WriteString(string(c.Severity) + ":" + c.Title + "\n")
	}
	return b.String()
}

func findCheck(t *testing.T, checks []Check, substr string) Check {
	t.Helper()
	for _, c := range checks {
		if strings.Contains(c.Title, substr) {
			return c
		}
	}
	t.Fatalf("no check mentioning %q in:\n%s", substr, titles(checks))
	return Check{}
}

func mustNotFind(t *testing.T, checks []Check, substr string) {
	t.Helper()
	for _, c := range checks {
		if strings.Contains(c.Title, substr) {
			t.Fatalf("unexpected check %q in:\n%s", c.Title, titles(checks))
		}
	}
}

func TestAHealthyNodeSaysSo(t *testing.T) {
	checks := Checks(healthy(), now)
	if len(checks) == 0 || checks[0].Severity != SeverityOK {
		t.Fatalf("healthy node did not lead with an OK:\n%s", titles(checks))
	}
	if Worst(checks) != SeverityOK {
		t.Fatalf("worst severity = %q, want ok:\n%s", Worst(checks), titles(checks))
	}
}

// The claim: auth failures mean a key or cluster-name mismatch, and the finding
// has to name the fingerprint that lets two operators compare without sharing a
// secret.
func TestAuthFailuresBlameTheKey(t *testing.T) {
	d := healthy()
	d.Metrics.AuthFailures = 3
	c := findCheck(t, Checks(d, now), "failed authentication")
	if c.Severity != SeverityError {
		t.Fatalf("severity = %q, want error", c.Severity)
	}
	if !strings.Contains(c.Detail, "deadbeef") || !strings.Contains(c.Detail, "rezoagwe") {
		t.Fatalf("detail names neither the fingerprint nor the cluster: %s", c.Detail)
	}
}

func TestSkewDropsBlameAClock(t *testing.T) {
	d := healthy()
	d.Metrics.SkewDrops = 1
	c := findCheck(t, Checks(d, now), "clock skew")
	if c.Severity != SeverityError || !strings.Contains(c.Detail, "clock") {
		t.Fatalf("check = %+v", c)
	}
}

// A peer this node talks to and never hears from is a firewall, not loss — and
// the rule must say so rather than leaving it as a packet count.
func TestOneWayTrafficIsReportedAsAFirewall(t *testing.T) {
	d := healthy()
	d.Peers = []Peer{{Addr: "10.0.0.2:3137", PeerCount: metrics.PeerCount{PacketsOut: 40, PacketsIn: 0}}}
	c := findCheck(t, Checks(d, now), "never answered")
	if c.Severity != SeverityError || !strings.Contains(c.Detail, "firewall") {
		t.Fatalf("check = %+v", c)
	}
}

// The same peer during the first seconds of a start is not yet a finding.
func TestOneWayTrafficIsNotReportedBeforeTheNodeSettles(t *testing.T) {
	d := healthy()
	d.UptimeSec = 1
	d.Peers = []Peer{{Addr: "10.0.0.2:3137", PeerCount: metrics.PeerCount{PacketsOut: 2}}}
	mustNotFind(t, Checks(d, now), "never answered")
}

func TestNoPeersAndNoSeedsIsExplained(t *testing.T) {
	d := healthy()
	d.Peers = nil
	d.Seeds = nil
	d.Topology = topology.Build(topology.Input{SelfAddr: d.Addr, Now: now})
	c := findCheck(t, Checks(d, now), "No peers and no seeds")
	if c.Severity != SeverityWarn {
		t.Fatalf("severity = %q", c.Severity)
	}
}

func TestNoPeersDespiteSeedsNamesTheSeeds(t *testing.T) {
	d := healthy()
	d.Peers = nil
	d.Topology = topology.Build(topology.Input{SelfAddr: d.Addr, Now: now})
	c := findCheck(t, Checks(d, now), "No peers learned")
	if !strings.Contains(c.Detail, "10.0.0.9:9999") {
		t.Fatalf("detail does not name the seed: %s", c.Detail)
	}
}

// The trap this whole feature exists for: a node bound to ":3137" tells every
// peer to reach it at an address that resolves to the peer's own machine.
func TestLoopbackAdvertiseIsFlagged(t *testing.T) {
	d := healthy()
	d.Addr = ":3137"
	c := findCheck(t, Checks(d, now), "loopback")
	if c.Severity != SeverityWarn || !strings.Contains(c.Detail, "-advertise") {
		t.Fatalf("check does not point at the fix: %+v", c)
	}
}

func TestAnOverriddenAdvertiseAddressIsInformational(t *testing.T) {
	d := healthy()
	d.Addr = "203.0.113.7:3137"
	d.AdvertiseAddr = "203.0.113.7:3137"
	c := findCheck(t, Checks(d, now), "Advertise address is overridden")
	if c.Severity != SeverityInfo {
		t.Fatalf("severity = %q, want info", c.Severity)
	}
}

func TestStrangersAreReportedAsANatSignature(t *testing.T) {
	d := healthy()
	d.Strangers = []Stranger{{Addr: "192.168.1.5:51234", PacketsIn: 4}}
	c := findCheck(t, Checks(d, now), "without being a peer")
	if !strings.Contains(c.Detail, "NAT") {
		t.Fatalf("detail = %s", c.Detail)
	}
}

func TestStalePeersAreWarnedBeforeEviction(t *testing.T) {
	d := healthy()
	d.Peers = []Peer{{Addr: "10.0.0.2:3137", Nick: "bob", LastSeen: now.Unix() - 12,
		PeerCount: metrics.PeerCount{PacketsIn: 1, PacketsOut: 1}}}
	c := findCheck(t, Checks(d, now), "going stale")
	if !strings.Contains(c.Detail, "bob") {
		t.Fatalf("detail does not name the peer: %s", c.Detail)
	}
}

// A partition is the failure a KV store cannot report on its own, so this is
// the check that most has to work.
func TestAPartitionIsReported(t *testing.T) {
	d := healthy()
	d.Topology = topology.Build(topology.Input{
		SelfAddr: "10.0.0.1:3137",
		Peers:    []topology.Peer{{Addr: "10.0.0.2:3137"}},
		Views: map[string]model.PeerView{
			"10.0.0.8:3137": {Peers: []string{"10.0.0.9:3137"}, At: now},
			"10.0.0.9:3137": {Peers: []string{"10.0.0.8:3137"}, At: now},
		},
		Now: now,
	})
	c := findCheck(t, Checks(d, now), "partitioned")
	if c.Severity != SeverityError || !strings.Contains(c.Detail, "2 | 2") {
		t.Fatalf("check = %+v", c)
	}
}

func TestNoPskIsInformationalNotAWarning(t *testing.T) {
	d := healthy()
	d.PSKSet = false
	c := findCheck(t, Checks(d, now), "No pre-shared key")
	if c.Severity != SeverityInfo {
		t.Fatalf("severity = %q, want info", c.Severity)
	}
	// It must not suppress the healthy line: an info is not a problem.
	if Checks(d, now)[0].Severity != SeverityOK {
		t.Fatal("an info finding suppressed the healthy line")
	}
}

func TestTombstonesKeptForeverAreMentionedOnlyWhenThereAreSome(t *testing.T) {
	d := healthy()
	mustNotFind(t, Checks(d, now), "tombstone")
	d.Gauges.Tombstones = 5
	findCheck(t, Checks(d, now), "tombstone")
}

func TestSendErrorNamesTheLastFailure(t *testing.T) {
	d := healthy()
	d.Metrics.SendErrors = 2
	d.Metrics.LastSendError = &metrics.SendError{Addr: "10.0.0.4:3137", Kind: "hello", Message: "no route to host"}
	c := findCheck(t, Checks(d, now), "send error")
	if !strings.Contains(c.Detail, "10.0.0.4:3137") || !strings.Contains(c.Detail, "no route to host") {
		t.Fatalf("detail = %s", c.Detail)
	}
}

func TestAnyWarningSuppressesTheHealthyLine(t *testing.T) {
	d := healthy()
	d.StreamListener = false
	checks := Checks(d, now)
	if checks[0].Severity == SeverityOK {
		t.Fatalf("healthy line survived a warning:\n%s", titles(checks))
	}
	if Worst(checks) != SeverityWarn {
		t.Fatalf("worst = %q, want warn", Worst(checks))
	}
}

func TestReportIsPasteableAndCoversTheFindings(t *testing.T) {
	d := healthy()
	d.Metrics.AuthFailures = 1
	out := Report(d, now)
	for _, want := range []string{"rezoagwe node diagnostics", "10.0.0.1:3137", "deadbeef",
		"peers (1)", "topology:", "checks", "[ERROR]"} {
		if !strings.Contains(out, want) {
			t.Fatalf("report missing %q:\n%s", want, out)
		}
	}
}

// A node with no -advertise is advertising the address it bound, not nothing.
func TestReportNamesTheAdvertisedAddressEvenWhenItIsTheBindAddress(t *testing.T) {
	d := healthy()
	d.AdvertiseAddr = ""
	out := Report(d, now)
	if !strings.Contains(out, "advertising 10.0.0.1:3137 (from -node)") {
		t.Fatalf("report does not say what is advertised:\n%s", out)
	}

	d.AdvertiseAddr = "203.0.113.7:3137"
	out = Report(d, now)
	if !strings.Contains(out, "advertising 203.0.113.7:3137 (-advertise)") {
		t.Fatalf("report does not mark an overridden advertise address:\n%s", out)
	}
}

// An oversized frame and an unroutable peer are both "send error", and the
// advice is opposite. Blaming the route for the first is what the live run
// found: the counter said "message too long" and the prose said to go and
// check an address that was perfectly fine.
func TestAnOversizedFrameIsNotBlamedOnTheRoute(t *testing.T) {
	d := healthy()
	d.Metrics.SendErrors = 7
	d.Metrics.LastSendError = &metrics.SendError{
		Addr: "10.0.0.4:3137", Kind: "kv", Oversize: true,
		Message: "packet exceeds maximum datagram payload",
	}

	c := findCheck(t, Checks(d, now), "send error")
	if strings.Contains(c.Detail, "no longer routes") {
		t.Errorf("an oversized frame was blamed on the route:\n%s", c.Detail)
	}
	for _, want := range []string{"too large for one datagram", "stream", "divergent"} {
		if !strings.Contains(c.Detail, want) {
			t.Errorf("detail does not mention %q:\n%s", want, c.Detail)
		}
	}
}

// With no stream listener the oversized frame had nowhere to go, and that is
// the actionable half: the two checks have to point at each other rather than
// leave the reader to join them up.
func TestAnOversizedFrameWithNoStreamNamesTheListener(t *testing.T) {
	d := healthy()
	d.StreamListener = false
	d.Metrics.SendErrors = 1
	d.Metrics.LastSendError = &metrics.SendError{
		Addr: "10.0.0.4:3137", Kind: "kv_batch", Oversize: true,
		Message: "packet exceeds maximum datagram payload",
	}

	checks := Checks(d, now)
	send := findCheck(t, checks, "send error")
	if !strings.Contains(send.Detail, "no stream listener") {
		t.Errorf("the send check does not name the missing listener:\n%s", send.Detail)
	}
	listener := findCheck(t, checks, "No stream listener")
	if !strings.Contains(listener.Detail, "oversized frame") {
		t.Errorf("the listener check does not connect to the failure:\n%s", listener.Detail)
	}
}

// An ordinary failure keeps the ordinary explanation: the network really is
// the usual cause, and the oversize wording would be a wrong guess.
func TestAnOrdinarySendErrorStillBlamesTheNetwork(t *testing.T) {
	d := healthy()
	d.Metrics.SendErrors = 1
	d.Metrics.LastSendError = &metrics.SendError{
		Addr: "10.0.0.4:3137", Kind: "hello", Message: "no route to host",
	}
	c := findCheck(t, Checks(d, now), "send error")
	if !strings.Contains(c.Detail, "no longer routes") {
		t.Errorf("an ordinary failure lost its explanation:\n%s", c.Detail)
	}
	if strings.Contains(c.Detail, "too large") {
		t.Errorf("an ordinary failure was described as oversized:\n%s", c.Detail)
	}
}

// A node whose store limits are turning peers away is the one node in a
// cluster that cannot gossip its way back to agreement, and it used to be the
// one reporting "Node looks healthy": the refusals were counted as stale
// rejections, which no rule looks at because staleness is normal.
func TestRefusedRemoteUpdatesAreAnError(t *testing.T) {
	d := healthy()
	d.Metrics.KVRefused = 189
	d.Gauges.Keys = 10

	checks := Checks(d, now)
	if checks[0].Severity == SeverityOK {
		t.Fatalf("a node refusing remote updates reported as healthy: %+v", checks[0])
	}
	var found *Check
	for i := range checks {
		if strings.Contains(checks[i].Title, "refused") {
			found = &checks[i]
			break
		}
	}
	if found == nil {
		t.Fatalf("no check named the refusals: %+v", checks)
	}
	if found.Severity != SeverityError {
		t.Fatalf("severity = %q, want error", found.Severity)
	}
	if !strings.Contains(found.Title, "189") {
		t.Fatalf("title does not say how many: %q", found.Title)
	}
	// The point of the check is that waiting does not fix it.
	for _, want := range []string{"not stale", "divergent", "-max-keys"} {
		if !strings.Contains(found.Detail, want) {
			t.Fatalf("detail does not mention %q: %q", want, found.Detail)
		}
	}
}

// Stale rejections stay unremarkable: they are last-write-wins working, and a
// rule that fired on them would cry wolf on every healthy cluster.
func TestStaleRejectionsAreNotAFinding(t *testing.T) {
	d := healthy()
	d.Metrics.KVRejectedStale = 5000

	checks := Checks(d, now)
	if checks[0].Severity != SeverityOK {
		t.Fatalf("stale rejections alone made the node unhealthy: %+v", checks)
	}
}

// Chat is the one payload with no digest behind it, so a line that never
// arrived leaves nothing in the store to compare. Until the sequence existed
// the loss was not quiet, it was invisible — no counter at either end moved.
func TestLostChatLinesAreAFinding(t *testing.T) {
	d := healthy()
	d.ChatGaps = []ChatGap{{Addr: "10.0.0.2:3137", Nick: "bob", Lost: 3}}

	checks := Checks(d, now)
	var found *Check
	for i := range checks {
		if strings.Contains(checks[i].Title, "chat line") {
			found = &checks[i]
			break
		}
	}
	if found == nil {
		t.Fatalf("no check named the lost lines: %+v", checks)
	}
	if found.Severity != SeverityWarn {
		t.Fatalf("severity = %q, want warn", found.Severity)
	}
	if !strings.Contains(found.Title, "3") {
		t.Fatalf("title does not say how many: %q", found.Title)
	}
	if !strings.Contains(found.Detail, "bob") {
		t.Fatalf("detail does not say whose: %q", found.Detail)
	}
}

// A gap that may still close is not a loss, and reporting it as one would make
// every reordered datagram look like data loss.
func TestAnOutstandingChatGapIsOnlyInformational(t *testing.T) {
	d := healthy()
	d.ChatGaps = []ChatGap{{Addr: "10.0.0.2:3137", Nick: "bob", Outstanding: 2}}

	checks := Checks(d, now)
	for _, c := range checks {
		if strings.Contains(c.Title, "chat line") {
			if c.Severity != SeverityInfo {
				t.Fatalf("severity = %q, want info — it may still arrive", c.Severity)
			}
			return
		}
	}
	t.Fatalf("no check mentioned the outstanding gap: %+v", checks)
}

// A clean stream says nothing at all.
func TestARecoveredChatGapIsNotAFinding(t *testing.T) {
	d := healthy()
	d.ChatGaps = []ChatGap{{Addr: "10.0.0.2:3137", Nick: "bob", Recovered: 4}}

	checks := Checks(d, now)
	if checks[0].Severity != SeverityOK {
		t.Fatalf("a repaired gap made the node unhealthy: %+v", checks)
	}
}

// Both guards refuse the frame, so nothing is broken — but neither has a
// legitimate cause, and these are exactly the frames that used to raise an
// author's sequence out of reach and silence them for good.
func TestMalformedChatRepairIsReported(t *testing.T) {
	d := healthy()
	d.Metrics.ChatUnsolicited = 3
	d.Metrics.ChatSelfAttributed = 1

	checks := Checks(d, now)
	var found *Check
	for i := range checks {
		if strings.Contains(checks[i].Title, "malformed repair") {
			found = &checks[i]
			break
		}
	}
	if found == nil {
		t.Fatalf("no check named the refused frames: %+v", checks)
	}
	if found.Severity != SeverityWarn {
		t.Fatalf("severity = %q, want warn — they were refused, not acted on", found.Severity)
	}
	if !strings.Contains(found.Title, "4") {
		t.Fatalf("title does not total them: %q", found.Title)
	}
	for _, want := range []string{"nobody asked for", "claiming to be"} {
		if !strings.Contains(found.Detail, want) {
			t.Fatalf("detail does not separate the two causes (%q): %q", want, found.Detail)
		}
	}
}

// A cluster where nothing misbehaves says nothing.
func TestNoMalformedRepairIsNotAFinding(t *testing.T) {
	checks := Checks(healthy(), now)
	for _, c := range checks {
		if strings.Contains(c.Title, "malformed repair") {
			t.Fatalf("reported malformed repair on a clean cluster: %+v", c)
		}
	}
}

// Two nodes sharing an identity is the one divergence replication cannot
// repair, so it has to be said out loud. Measured on a live cluster: the two
// stayed split on a shared key for as long as they ran, and every tool
// reported the node healthy.
func TestAPeerUsingOurIdentityIsAnError(t *testing.T) {
	checks := Checks(Snapshot{
		NodeID:    "00000000-dead-beef",
		Impostors: []string{"192.168.18.79:3142"},
	}, time.Now())

	c := findCheck(t, checks, "using this node's identity")
	if c.Severity != SeverityError {
		t.Fatalf("severity = %v, want error", c.Severity)
	}
	if !strings.Contains(c.Title, "192.168.18.79:3142") {
		t.Fatalf("the check does not name the peer: %q", c.Title)
	}
}

// A node that changed address rebinds once. Reporting that as a shared
// identity would fire on every DHCP lease.
func TestASingleAddressChangeIsNotReported(t *testing.T) {
	checks := Checks(Snapshot{
		IDConflicts: []IDConflict{{ID: "peer-id", Addrs: []string{"a:1", "b:1"}, Flips: 1}},
	}, time.Now())

	mustNotFind(t, checks, "is claimed by")
}

func TestOneIDClaimedByTwoLiveAddressesIsAnError(t *testing.T) {
	checks := Checks(Snapshot{
		IDConflicts: []IDConflict{{
			ID: "00000000-dead-beef", Addrs: []string{"192.168.18.79:3141", "192.168.18.79:3142"},
			Flips: 12,
		}},
	}, time.Now())

	c := findCheck(t, checks, "is claimed by")
	if c.Severity != SeverityError {
		t.Fatalf("severity = %v, want error", c.Severity)
	}
	for _, want := range []string{"192.168.18.79:3141", "192.168.18.79:3142"} {
		if !strings.Contains(c.Title, want) {
			t.Fatalf("the check does not name %s: %q", want, c.Title)
		}
	}
}

// Tombstone GC is the one setting that can silently undo a delete: a node away
// longer than the age comes back still holding the value and pushes it back
// (DESIGN.md §5.5). Demonstrated on a live pair — the delete was undone on
// both nodes and the consistency check reported them converged.
//
// So the advice has to state the constraint, not only the benefit. The three
// ports word it differently, but a port that recommends the setting without
// saying what bounds it is telling a user to lose deletes.
func TestTombstoneAdviceStatesWhatBoundsTheAge(t *testing.T) {
	d := healthy()
	d.Gauges.Tombstones = 7
	c := findCheck(t, Checks(d, time.Now()), "tombstone(s) kept forever")

	if !strings.Contains(c.Detail, "longest") {
		t.Errorf("the advice does not say what the age must exceed: %q", c.Detail)
	}
}

// Counted since the beginning and explained by nothing. The stream is the only
// path for a value too big for a datagram and for a whole-store sync on join,
// so a node whose streams fail is not slightly degraded: an oversized entry
// cannot reach that peer by any path, and the replicas stay divergent for as
// long as the key lives.
func TestStreamErrorsAreExplainedNotJustCounted(t *testing.T) {
	d := healthy()
	d.Metrics.StreamErrors = 5

	c := findCheck(t, Checks(d, now), "stream (TCP) error")
	if c.Severity != SeverityWarn {
		t.Fatalf("severity = %v, want warn", c.Severity)
	}
	if !strings.Contains(c.Detail, "firewall that passes UDP and blocks TCP") {
		t.Fatalf("detail does not name the usual cause: %q", c.Detail)
	}

	for _, got := range Checks(healthy(), now) {
		if strings.Contains(got.Title, "stream (TCP)") {
			t.Fatalf("a healthy node raised %q", got.Title)
		}
	}
}

// A node whose gossip loop runs late is evicted by peers that have nothing
// against it. Every counter stays clean while it happens, which is why this
// check reads a timing rather than a total.
func TestGossipLatenessPastEvictionIsAnError(t *testing.T) {
	d := healthy()
	d.Metrics.GossipLate.Max = 18 // seconds, past the 15 s eviction threshold
	d.Metrics.GossipRound.Max = 17

	check := findCheck(t, Checks(d, now), "Gossip ran")
	if check.Severity != SeverityError {
		t.Errorf("severity = %q, want error", check.Severity)
	}
	if !strings.Contains(check.Detail, "evicting") {
		t.Errorf("detail does not say what goes wrong: %q", check.Detail)
	}
}

func TestGossipLatenessHalfTheBudgetIsAWarning(t *testing.T) {
	d := healthy()
	d.Metrics.GossipLate.Max = 9 // over half of 15 s, under the whole
	d.Metrics.GossipRound.Max = 8

	check := findCheck(t, Checks(d, now), "Gossip ran")
	if check.Severity != SeverityWarn {
		t.Errorf("severity = %q, want warn", check.Severity)
	}
}

// A tick a few milliseconds late is a scheduler, not a problem.
func TestOrdinaryGossipLatenessIsSilent(t *testing.T) {
	d := healthy()
	d.Metrics.GossipLate.Max = 0.002
	d.Metrics.GossipRound.Max = 0.01

	for _, c := range Checks(d, now) {
		if strings.Contains(c.Title, "Gossip ran") {
			t.Fatalf("a 2 ms overrun was reported: %q", c.Title)
		}
	}
}

func TestReportIncludesTimings(t *testing.T) {
	d := healthy()
	d.Metrics.GossipRound = metrics.HistogramSnapshot{
		Bounds: []float64{0.001, 1}, Counts: []uint64{1, 0, 0}, Count: 1, Sum: 0.001, Max: 0.001,
	}
	d.Metrics.GossipLate.Max = 0.5
	out := Report(d, now)
	if !strings.Contains(out, "timings") {
		t.Errorf("report has no timings line:\n%s", out)
	}
	if !strings.Contains(out, "late max 500ms") {
		t.Errorf("report does not name the worst lateness:\n%s", out)
	}
}

// Telling a node that is already looking on the LAN to configure a seed is
// advice it has taken.
func TestNoPeersWithLANDiscoverySaysSomethingUseful(t *testing.T) {
	d := healthy()
	d.Peers = nil
	d.Seeds = nil
	d.Gauges.Peers = 0
	d.MDNS = true
	d.Topology = topology.Build(topology.Input{SelfAddr: d.Addr, Now: now})

	check := findCheck(t, Checks(d, now), "LAN discovery")
	if check.Severity != SeverityWarn {
		t.Errorf("severity = %q, want warn", check.Severity)
	}
	if strings.Contains(check.Detail, "Give it -bootstrap") {
		t.Error("it still recommends the thing this node is replacing")
	}
	if !strings.Contains(check.Detail, "multicast") {
		t.Errorf("detail does not name the usual cause: %q", check.Detail)
	}
}

func TestNoPeersWithoutLANDiscoveryStillRecommendsSeeds(t *testing.T) {
	d := healthy()
	d.Peers = nil
	d.Seeds = nil
	d.Gauges.Peers = 0
	d.Topology = topology.Build(topology.Input{SelfAddr: d.Addr, Now: now})

	check := findCheck(t, Checks(d, now), "No peers and no seeds")
	if !strings.Contains(check.Detail, "-mdns") {
		t.Errorf("detail does not mention LAN discovery as an option: %q", check.Detail)
	}
}

// The rendezvous service is the only thing that sees where a node's packets
// really come from. When it has told us, that outranks the local heuristics —
// they can say an address looks wrong, this one says which is right.
func TestAnObservedAdvertiseMismatchNamesTheAddressToUse(t *testing.T) {
	d := healthy()
	d.Addr = "127.0.0.1:3137"
	d.BindAddr = "127.0.0.1:3137"
	d.SeenAt = "10.0.0.4:51234"
	d.AdvertiseMismatch = "10.0.0.4:51234"

	check := findCheck(t, Checks(d, now), "does not see this node at")
	if check.Severity != SeverityError {
		t.Errorf("severity = %q, want error", check.Severity)
	}
	// The ephemeral source port of a stream means nothing; the port the node
	// binds is the one peers need.
	if !strings.Contains(check.Detail, "-advertise 10.0.0.4:3137") {
		t.Errorf("detail does not suggest the bound port: %q", check.Detail)
	}
	// And it must not also raise the loopback guess about the same thing.
	mustNotFind(t, Checks(d, now), "Advertising a loopback address")
}

// Without an observation the old heuristic still has to work: most nodes never
// reach a rendezvous service that reports one.
func TestLoopbackIsStillCaughtWithoutAnObservation(t *testing.T) {
	d := healthy()
	d.Addr = "127.0.0.1:3137"
	d.BindAddr = "127.0.0.1:3137"

	check := findCheck(t, Checks(d, now), "Advertising a loopback address")
	if check.Severity != SeverityWarn {
		t.Errorf("severity = %q, want warn", check.Severity)
	}
}

// Agreement is silence. A node doing the right thing must not be told off.
func TestAnAgreeingObservationRaisesNothing(t *testing.T) {
	d := healthy()
	d.SeenAt = "10.0.0.1:51234"
	mustNotFind(t, Checks(d, now), "does not see this node at")
}

// A node that cannot read its state file starts anyway — losing the store is
// bad and refusing to start is worse — but it starts empty and with a new
// identity, and then rewrites the unreadable file with that new state. The only
// other trace was a log line that goes nowhere without -logfile, and the file
// that was the evidence is gone by the time anyone looks.
func TestAnUnreadableStateFileIsReported(t *testing.T) {
	snap := healthy()
	snap.DataPath = "/var/lib/rezoagwe/node.json"
	snap.LoadError = "unexpected end of JSON input"

	checks := Checks(snap, now)
	found := findCheck(t, checks, "State file could not be read")
	if found.Severity != SeverityError {
		t.Errorf("severity = %v, want error", found.Severity)
	}
	for _, want := range []string{
		"/var/lib/rezoagwe/node.json",  // which file
		"unexpected end of JSON input", // why
		"new identity",                 // and the consequence that is not obvious
		"different author",
	} {
		if !strings.Contains(found.Detail, want) {
			t.Errorf("detail does not mention %q: %s", want, found.Detail)
		}
	}
}

func TestAReadableStateFileIsNotReported(t *testing.T) {
	// Every node has a state file, so a finding for the ordinary case would be
	// noise on every report and get ignored along with the real one.
	mustNotFind(t, Checks(healthy(), now), "State file could not be read")
}

// GC off warns that a node away too long will undo a delete. GC on is that
// same hazard, configured — and said nothing at all, which is the asymmetry:
// the advice appeared only while it was not being followed.
//
// It cannot be reported after the fact. A node that reclaimed a tombstone and
// then accepted a set for that key cannot tell a resurrection from someone
// writing it again, so the only honest moment is while the age is configured.
func TestTombstoneGCNamesTheExposureItCreates(t *testing.T) {
	snap := healthy()
	snap.TombstoneTTL = 30 * time.Second

	found := findCheck(t, Checks(snap, now), "Tombstones are reclaimed")
	if found.Severity != SeverityInfo {
		t.Errorf("severity = %v, want info", found.Severity)
	}
	for _, want := range []string{"30s", "away for longer", "undone"} {
		if !strings.Contains(found.Title+" "+found.Detail, want) {
			t.Errorf("finding does not mention %q: %s — %s", want, found.Title, found.Detail)
		}
	}
}

func TestGCOffSaysTheOppositeAndNotBoth(t *testing.T) {
	snap := healthy()
	snap.TombstoneTTL = 0
	snap.Gauges.Tombstones = 3

	checks := Checks(snap, now)
	findCheck(t, checks, "kept forever")
	mustNotFind(t, checks, "Tombstones are reclaimed")
}

// And a node with GC on but nothing deleted yet still says it, because the
// exposure is the setting and not the tombstones it has happened to collect.
func TestTheGCExposureIsReportedBeforeAnythingIsDeleted(t *testing.T) {
	snap := healthy()
	snap.TombstoneTTL = time.Hour
	snap.Gauges.Tombstones = 0

	findCheck(t, Checks(snap, now), "Tombstones are reclaimed")
}

// The send-error counter only climbs, so one blip — an interface bouncing, a
// peer that went away before its eviction — used to hold a node at "warning"
// for the rest of its life while every packet since had gone out fine. Observed
// on hardware: a tablet replicating happily in a four-node cluster warned about
// failures minutes old, beside Go and desktop nodes calling the same cluster
// healthy. A warning that cannot clear is one the reader learns to scroll past.
func TestASendErrorAgesOutOfTheWarnings(t *testing.T) {
	d := healthy()
	d.Metrics.SendErrors = 2
	d.Metrics.LastSendError = &metrics.SendError{
		Addr: "10.0.0.4:3137", Kind: "hello", Message: "network is unreachable",
		At: now.Add(-SendErrorRecentWindow - time.Second).Unix(),
	}

	checks := Checks(d, now)
	c := findCheck(t, checks, "send error")
	if c.Severity != SeverityInfo {
		t.Fatalf("an old send error is still %q: %s", c.Severity, c.Title)
	}
	if !strings.Contains(c.Detail, "history") {
		t.Fatalf("detail does not say it is history: %s", c.Detail)
	}
	// The whole point: the node reads as healthy again.
	if checks[0].Severity != SeverityOK {
		t.Fatalf("the healthy line is still suppressed:\n%s", titles(checks))
	}
	// And the count is not hidden — it is what says the blip happened at all.
	if !strings.Contains(c.Title, "2 send error") {
		t.Fatalf("the count was dropped: %s", c.Title)
	}
}

// Still a warning while it is happening: the fix must not silence the case the
// check exists for.
func TestARecentSendErrorIsStillAWarning(t *testing.T) {
	d := healthy()
	d.Metrics.SendErrors = 1
	d.Metrics.LastSendError = &metrics.SendError{
		Addr: "10.0.0.4:3137", Kind: "hello", Message: "network is unreachable",
		At: now.Add(-time.Second).Unix(),
	}
	c := findCheck(t, Checks(d, now), "send error")
	if c.Severity != SeverityWarn {
		t.Fatalf("a send error one second old is %q, want warn", c.Severity)
	}
	if Worst(Checks(d, now)) != SeverityWarn {
		t.Fatal("a node failing to send right now reads as healthy")
	}
}

// Read off a live node's report: "last successful save: 1792948669209 ms UTC;
// ... retained recovery file: " — a raw epoch and an empty name. The Android
// port printed the same; the desktop already said it as a time.
func TestTheSavedStateLineReadsAsATime(t *testing.T) {
	got := persistenceDetail("journal-sync", true, 1792948669209, false, "")
	want := "Mode: journal-sync; durable: true; Last save: 2026-10-25T17:17:49Z; pending: false; recovery: none"
	if got != want {
		t.Fatalf("got  %q\nwant %q", got, want)
	}
	if got := persistenceDetail("snapshot", false, 0, true, "/x.corrupt-1"); !strings.Contains(got, "Last save: never") || !strings.Contains(got, "recovery: /x.corrupt-1") {
		t.Fatalf("got %q", got)
	}
}

func TestLoopbackRecognisesEverySpelling(t *testing.T) {
	for addr, want := range map[string]bool{
		":3137": true, "127.0.0.1:3137": true, "127.9.9.9:3137": true, "localhost:3137": true, "[::1]:3137": true,
		"10.0.0.1:3137": false, "[2001:db8::1]:3137": false, "127.example.com:3137": false, "nonsense": false,
	} {
		if got := loopback(addr); got != want {
			t.Errorf("loopback(%q) = %v, want %v", addr, got, want)
		}
	}
}

func TestRepairsThatBackUpAreReported(t *testing.T) {
	warned := func(d Snapshot) string {
		for _, c := range Checks(d, time.Now()) {
			if strings.Contains(c.Title, "backing up") {
				return c.Title + ": " + c.Detail
			}
		}
		return ""
	}
	slow := Repair{Addr: "10.0.0.9:3137", Queued: 12, OldestSec: 61, BytesPerSec: 700}
	if got := warned(Snapshot{Repairs: []Repair{{Addr: "x", Queued: 900, OldestSec: 59}}}); got != "" {
		t.Errorf("warned about an ordinary wait: %s", got)
	}
	if got := warned(Snapshot{Repairs: []Repair{slow}}); !strings.Contains(got, "10.0.0.9:3137") || strings.Contains(got, "-repair-rate") {
		t.Errorf("%q", got)
	}
	if got := warned(Snapshot{Repairs: []Repair{slow}, RepairRate: 1000}); !strings.Contains(got, "-repair-rate") {
		t.Errorf("a configured limit is not named: %q", got)
	}
}
