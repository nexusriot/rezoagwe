package e2e

import (
	"bufio"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"
)

// Confirmed writes, maps and pages, between processes.

type confirmation struct {
	OK        bool `json:"ok"`
	Confirmed int  `json:"confirmed"`
	Peers     []struct {
		Addr   string `json:"addr"`
		State  string `json:"state"`
		Reason string `json:"reason"`
	} `json:"peers"`
}

func TestFieldsSetOnEveryNodeAtOnceAllStay(t *testing.T) {
	ensureRestarted(t, restart, envSeconds("E2E_RESTART_SEC", 30)+settle)
	onEvery(t, cluster, func(n node) error {
		_, err := n.operate("/map/suite/map?field="+n.name, "by "+n.name)
		return err
	})
	want := []string{}
	for _, name := range []string{"node-a", "node-b", "node-c", "node-late", "node-limited", "node-restart"} {
		want = append(want, fmt.Sprintf("%q:%q", name, "by "+name))
	}
	valueEverywhere(t, cluster, "suite/map", "{"+strings.Join(want, ",")+"}", converge)
	b.mustOperate(t, "/map/suite/map?op=remove&field=node-late", "")
	valueEverywhere(t, cluster, "suite/map", "{"+strings.Join(append(want[:3:3], want[4:]...), ",")+"}", converge)
}

// node-c and node-restart write to disk; the others hold what they have in
// memory only, and must not be counted.
func TestAConfirmedWriteNamesTheNodesThatSavedIt(t *testing.T) {
	ensureRestarted(t, restart, envSeconds("E2E_RESTART_SEC", 30)+settle)
	status, header, body := a.do(t, http.MethodPut, "/kv/suite/confirmed", "v", map[string]string{"X-Rezoagwe-Confirm": "2"})
	if status >= 300 || header.Get("X-Rezoagwe-Confirmed") != "2" {
		t.Fatalf("PUT = %d, confirmed %q: %s", status, header.Get("X-Rezoagwe-Confirmed"), body)
	}
	status, _, body = a.do(t, http.MethodPost, "/confirm/suite/confirmed?copies=all", "", nil)
	var got struct {
		Confirmation confirmation `json:"confirmation"`
	}
	if err := json.Unmarshal([]byte(body), &got); err != nil || status != http.StatusServiceUnavailable {
		t.Fatalf("%d %s: %v", status, body, err)
	}
	states := map[string]string{}
	for _, p := range got.Confirmation.Peers {
		states[strings.TrimSuffix(p.Addr, ":3137")] = p.State
	}
	if states["node-c"] != "saved" || states["node-restart"] != "saved" || states["node-b"] != "memory" {
		t.Fatalf("states %v", states)
	}
	status, _, body = a.do(t, http.MethodPost, "/confirm/suite/confirmed?copies=1&synced=true&timeout=2s", "", nil)
	if status != http.StatusServiceUnavailable {
		t.Fatalf("no node here syncs to disk: %d %s", status, body)
	}
}

func TestPagesHoldStillWhileOthersWrite(t *testing.T) {
	const keys = 120
	want := []string{}
	for i := 0; i < keys; i++ {
		want = append(want, fmt.Sprintf("suite/page/%03d", i))
		c.put(t, want[i], "v")
	}
	valueEverywhere(t, core, want[keys-1], "v", converge)
	var got []string
	for after, page := "", 0; ; page++ {
		status, _, body := b.do(t, http.MethodGet, "/kv?prefix=suite/page/&limit=25&after="+url.QueryEscape(after), "", nil)
		var out struct {
			Entries []entry `json:"entries"`
			Next    string  `json:"next"`
		}
		if err := json.Unmarshal([]byte(body), &out); err != nil || status != http.StatusOK {
			t.Fatalf("%d %s: %v", status, body, err)
		}
		for _, e := range out.Entries {
			if len(e.Key) == len(want[0]) {
				got = append(got, e.Key)
			}
		}
		if out.Next == "" {
			break
		}
		after = out.Next
		b.put(t, fmt.Sprintf("suite/page/%d", page), "sorts among them") // of another length
	}
	if strings.Join(got, " ") != strings.Join(want, " ") {
		t.Fatalf("%d keys, want %d: %v", len(got), keys, got)
	}
}

// The web page learns this way that it is out of date.
func TestEventsTellOfAWriteElsewhere(t *testing.T) {
	resp, err := (&http.Client{Timeout: converge}).Get(b.url + "/events")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	lines := make(chan string)
	go func() {
		defer close(lines)
		for r := bufio.NewScanner(resp.Body); r.Scan(); {
			lines <- r.Text()
		}
	}()
	heard := func(within time.Duration) bool {
		for end := time.After(within); ; {
			select {
			case line, ok := <-lines:
				if !ok {
					t.Fatal("the stream ended")
				}
				if strings.HasPrefix(line, "data:") && strings.Contains(line, `"kv"`) {
					return true
				}
			case <-end:
				return false
			}
		}
	}
	if !heard(converge) {
		t.Fatal("nothing at the start")
	}
	for i := 0; i < 5; i++ { // others may write meanwhile; that is no harm
		a.put(t, "suite/event", fmt.Sprint(i))
		if !heard(converge) {
			t.Fatalf("write %d was not told", i)
		}
	}
}
