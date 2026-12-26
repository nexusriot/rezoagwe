package e2e

import (
	"bufio"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"
)

// A watch is the one gateway route that holds a connection open, and the only
// thing here that a unit test cannot exercise honestly: in-process there is no
// chunked transfer, no proxy buffering and no half-closed socket. The
// properties worth asserting are that the stream starts with a usable baseline
// and that a write made on *another* node arrives on it.

type sseEvent struct {
	name string
	data string
}

// openWatch starts a watch stream against a node and returns a reader over it.
func openWatch(t *testing.T, n node, query string) (*bufio.Reader, func()) {
	t.Helper()
	return openWatchFrom(t, n, query, "")
}

func openWatchFrom(t *testing.T, n node, query, cursor string) (*bufio.Reader, func()) {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, n.url+"/kv?watch=1"+query, nil)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	if cursor != "" {
		req.Header.Set("Last-Event-ID", cursor)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("watch %s: %v", n.name, err)
	}
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		t.Fatalf("watch %s: status %d", n.name, resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/event-stream") {
		resp.Body.Close()
		t.Fatalf("watch %s: content-type %q", n.name, ct)
	}
	return bufio.NewReader(resp.Body), func() { resp.Body.Close() }
}

// nextEvent reads one event, failing if none arrives before the deadline.
func nextEvent(t *testing.T, br *bufio.Reader, within time.Duration) sseEvent {
	t.Helper()
	type result struct {
		ev  sseEvent
		err error
	}
	done := make(chan result, 1)
	go func() {
		var ev sseEvent
		for {
			line, err := br.ReadString('\n')
			if err != nil {
				done <- result{err: err}
				return
			}
			line = strings.TrimRight(line, "\r\n")
			switch {
			case strings.HasPrefix(line, ": "):
				// the keep-alive ping
			case strings.HasPrefix(line, "event: "):
				ev.name = strings.TrimPrefix(line, "event: ")
			case strings.HasPrefix(line, "data: "):
				ev.data = strings.TrimPrefix(line, "data: ")
			case line == "" && ev.name != "":
				done <- result{ev: ev}
				return
			}
		}
	}()
	select {
	case r := <-done:
		if r.err != nil {
			t.Fatalf("read event: %v", r.err)
		}
		return r.ev
	case <-time.After(within):
		t.Fatal("no event arrived")
	}
	return sseEvent{}
}

func TestWatchOpensWithTheStoreAsItStands(t *testing.T) {
	br, closeStream := openWatch(t, a, "")
	defer closeStream()

	ev := nextEvent(t, br, converge)
	if ev.name != "snapshot" {
		t.Fatalf("first event = %q, want snapshot", ev.name)
	}
	var baseline []struct {
		Key     string `json:"key"`
		Value   string `json:"value"`
		Version string `json:"version"`
	}
	if err := json.Unmarshal([]byte(ev.data), &baseline); err != nil {
		t.Fatalf("decode snapshot: %v", err)
	}
	// The suite seeded this before any test ran, so a baseline that does not
	// carry it is a baseline taken from nothing.
	for _, e := range baseline {
		if e.Key == preJoinKey {
			if e.Value != preJoinVal {
				t.Errorf("baseline holds %q = %q, want %q", e.Key, e.Value, preJoinVal)
			}
			if e.Version == "" {
				t.Error("baseline entry carries no version, so a client cannot deduplicate it")
			}
			return
		}
	}
	t.Errorf("the seeded key is missing from the baseline of %d entries", len(baseline))
}

// The property that matters: a write made on one process arrives on a stream
// held open against another. Nothing in-process can test this.
func TestWatchDeliversAWriteMadeOnAnotherNode(t *testing.T) {
	br, closeStream := openWatch(t, b, "&prefix=watch/")
	defer closeStream()

	if ev := nextEvent(t, br, converge); ev.name != "snapshot" {
		t.Fatalf("first event = %q, want snapshot", ev.name)
	}

	// Written on a, watched on b, replicated between them over real sockets.
	a.put(t, "watch/from-a", "arrived by replication")

	deadline := time.Now().Add(converge)
	for time.Now().Before(deadline) {
		ev := nextEvent(t, br, converge)
		if ev.name != "kv" {
			continue
		}
		var got struct {
			Source string `json:"source"`
			Update struct {
				Key   string `json:"key"`
				Value string `json:"value"`
			} `json:"update"`
		}
		if err := json.Unmarshal([]byte(ev.data), &got); err != nil {
			t.Fatalf("decode event: %v", err)
		}
		if got.Update.Key != "watch/from-a" {
			continue
		}
		if got.Update.Value != "arrived by replication" {
			t.Errorf("value = %q, want the written value", got.Update.Value)
		}
		if got.Source != "remote" {
			t.Errorf("source = %q, want remote: it was written on another node", got.Source)
		}
		return
	}
	t.Fatal("the write never arrived on the stream")
}

// A key outside the prefix must not appear, or a client filtering server-side
// is paying for a filter that does not filter.
func TestWatchPrefixExcludesOtherKeys(t *testing.T) {
	br, closeStream := openWatch(t, a, "&prefix=scoped/")
	defer closeStream()

	if ev := nextEvent(t, br, converge); ev.name != "snapshot" {
		t.Fatalf("first event = %q, want snapshot", ev.name)
	}

	a.put(t, "unscoped/ignored", "should not appear")
	a.put(t, "scoped/wanted", "should appear")

	ev := nextEvent(t, br, converge)
	if ev.name != "kv" {
		t.Fatalf("event = %q, want kv", ev.name)
	}
	if strings.Contains(ev.data, "unscoped/ignored") {
		t.Errorf("a key outside the prefix was delivered: %s", ev.data)
	}
	if !strings.Contains(ev.data, "scoped/wanted") {
		t.Errorf("the prefixed key was not the first event: %s", ev.data)
	}
}

// A disconnected client must release its subscription, or every curl against
// the gateway leaves one behind for the life of the process.
func TestWatchSubscriptionsAreReleased(t *testing.T) {
	before := a.metric(t, `rezoagwe_watchers`)

	br, closeStream := openWatch(t, a, "")
	nextEvent(t, br, converge) // the snapshot, so the handler is certainly running

	deadline := time.Now().Add(converge)
	for a.metric(t, `rezoagwe_watchers`) <= before && time.Now().Before(deadline) {
		time.Sleep(100 * time.Millisecond)
	}
	if got := a.metric(t, `rezoagwe_watchers`); got != before+1 {
		t.Fatalf("watchers = %v, want %v while a stream is open", got, before+1)
	}

	closeStream()
	for time.Now().Before(deadline) {
		// A write is what makes the handler notice the client has gone.
		a.put(t, "watch/poke", time.Now().String())
		if a.metric(t, `rezoagwe_watchers`) == before {
			return
		}
		time.Sleep(200 * time.Millisecond)
	}
	t.Fatalf("watchers = %v after the client disconnected, want %v",
		a.metric(t, `rezoagwe_watchers`), before)
}

// The timing histograms have to be real series by the time a cluster has been
// gossiping for a minute, or the diagnostics rule that reads them has nothing
// to read.
func TestGossipTimingsAreExported(t *testing.T) {
	deadline := time.Now().Add(settle)
	for time.Now().Before(deadline) {
		if a.metric(t, `rezoagwe_gossip_round_seconds_count`) > 0 {
			break
		}
		time.Sleep(time.Second)
	}
	if got := a.metric(t, `rezoagwe_gossip_round_seconds_count`); got == 0 {
		t.Fatal("no gossip rounds were timed")
	}
	// A healthy cluster's worst tick must be nowhere near the eviction
	// threshold; this is the rule that catches a node too busy to stay a
	// member, and it is only meaningful if it is quiet when things are fine.
	if late := a.metric(t, `rezoagwe_gossip_lateness_seconds_max`); late > 5 {
		t.Errorf("worst gossip lateness = %vs on a healthy cluster", late)
	}
}

// The node at the other end is killed and started again. Nothing it holds may
// go unheard, and the watcher has to be told that its picture was replaced.
func TestAReconnectingWatchOutlivesTheNode(t *testing.T) {
	heard := func(what string, match func(line string) bool) {
		t.Helper()
		eventually(t, "the watcher to hear "+what, settle, func() (bool, string) {
			lines := watcher.chat(t)
			for _, e := range lines {
				if match(e.Text) {
					return true, ""
				}
			}
			return false, fmt.Sprintf("%d lines without it", len(lines))
		})
	}
	stamp := fmt.Sprint(time.Now().UnixNano())
	awaitCrash(t)
	disk.put(t, "watched/key", "before "+stamp)
	heard("a write", func(l string) bool { return strings.Contains(l, "before "+stamp) })

	awaitCrash(t)
	disk.put(t, "watched/key", "after "+stamp)
	heard("a write to the new process", func(l string) bool { return strings.Contains(l, "after "+stamp) })
	heard("that its baseline was replaced", func(l string) bool {
		return strings.Contains(l, `"reset":true`) && strings.Contains(l, stamp)
	})
}

// leftWatch is where a watch of node-restart stood just before it went down, and
// what was written after that.
type leftWatch struct{ cursor, value string }

var beforeRestart leftWatch

const restartWatched = "restart-watch/"

// note takes both down again each time it is called, as nobody knows which time is
// the last.
func (l *leftWatch) note(n node, up int64) {
	req, err := http.NewRequest(http.MethodGet, n.url+"/kv?watch=1&prefix="+restartWatched, nil)
	if err != nil {
		return
	}
	resp, err := client.Do(req)
	if err != nil {
		return
	}
	defer resp.Body.Close()
	line, err := bufio.NewReader(resp.Body).ReadString('\n')
	cursor, ok := strings.CutPrefix(strings.TrimSpace(line), "id: ")
	if err != nil || !ok {
		return
	}
	value := fmt.Sprint(up)
	if post(http.MethodPut, n.url+"/kv/"+restartWatched+"k", value) == nil {
		*l = leftWatch{cursor, value}
	}
}

// Whoever watched a node that was stopped and started goes on where they were.
func TestAWatchGoesOnAfterARestart(t *testing.T) {
	ensureRestarted(t, restart, envSeconds("E2E_RESTART_SEC", 30)+settle)
	if beforeRestart.cursor == "" {
		t.Fatal("nothing was watched before the restart")
	}
	br, closeStream := openWatchFrom(t, restart, "&prefix="+restartWatched, beforeRestart.cursor)
	defer closeStream()
	ev := nextEvent(t, br, converge)
	if ev.name != "kv" || !strings.Contains(ev.data, fmt.Sprintf(`"value":%q`, beforeRestart.value)) {
		t.Errorf("first came %s %s, want the write from before the restart, %q", ev.name, ev.data, beforeRestart.value)
	}
	for ev.name == "kv" {
		ev = nextEvent(t, br, converge)
	}
	if ev.name != "ready" {
		t.Errorf("after what was missed came %q, want ready", ev.name)
	}
}

// node-restart runs a command and calls node-solo for keys under hooked/.
func TestHooksRunWhenAnotherNodeWrites(t *testing.T) {
	ensureRestarted(t, restart, envSeconds("E2E_RESTART_SEC", 30)+settle)
	a.put(t, "hooked/x", "written on a")
	eventually(t, "the command to copy the value", converge, func() (bool, string) {
		v, _, ok := a.get(t, "copy/hooked/x")
		return ok && v == "written on a", fmt.Sprintf("it holds %q", v)
	})
	eventually(t, "node-solo to be called", converge, func() (bool, string) {
		for _, line := range chatTexts(solo.chat(t)) {
			if strings.Contains(line, `"hook":"tell"`) && strings.Contains(line, `"key":"hooked/x"`) && strings.Contains(line, "written on a") {
				return true, ""
			}
		}
		return false, fmt.Sprint(chatTexts(solo.chat(t)))
	})
	_, _, body := restart.do(t, http.MethodGet, "/hooks", "", nil)
	if !strings.Contains(body, `"name":"copy"`) || strings.Contains(body, `"error"`) {
		t.Errorf("the hooks say %s", body)
	}
}
