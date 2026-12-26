package httpapi

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/nexusriot/rezoagwe/pkg/discovery/node"
	pb "github.com/nexusriot/rezoagwe/pkg/proto"
	"github.com/nexusriot/rezoagwe/pkg/transport"
)

func call(t *testing.T, s *Server, method, path, body string, headers ...string) (*http.Response, string) {
	t.Helper()
	req, err := http.NewRequest(method, s.URL()+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	return resp, string(data)
}

// pair is a served node and a peer that keeps its state on disk.
func pair(t *testing.T) (*Server, *node.Node, *node.Node) {
	t.Helper()
	net := transport.NewMemNet(1)
	var nodes []*node.Node
	for i, addr := range []string{"10.0.0.1:1", "10.0.0.2:1"} {
		n, err := node.New(node.Config{NodeAddr: addr, Nick: fmt.Sprint("n", i+1), Transport: net.Node(addr),
			DataPath: t.TempDir() + "/s.json", ChatHistory: 1000}, nil)
		if err != nil {
			t.Fatal(err)
		}
		n.Start()
		t.Cleanup(n.Stop)
		nodes = append(nodes, n)
	}
	nodes[0].Model.AddPeer(nodes[1].Addr())
	nodes[1].Model.AddPeer(nodes[0].Addr())
	s, err := Serve(Config{Addr: "127.0.0.1:0"}, nodes[0])
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s, nodes[0], nodes[1]
}

func TestConfirmedWritesOverHTTP(t *testing.T) {
	s, _, peer := pair(t)
	r, body := call(t, s, "PUT", "/kv/k", "v", "X-Rezoagwe-Confirm", "1")
	var c node.Confirmation
	if err := json.Unmarshal([]byte(body), &c); err != nil || r.StatusCode != 200 || !c.OK || c.Confirmed != 1 ||
		c.Peers[0].Nick != "n2" && c.Peers[0].Addr != "10.0.0.2:1" || r.Header.Get("ETag") != `"`+c.Version+`"` {
		t.Fatalf("%d %s", r.StatusCode, body)
	}
	if v, _ := peer.Get("k"); v != "v" {
		t.Fatal("the peer does not have it")
	}
	// Too many asked for: written, and says so.
	r, body = call(t, s, "PUT", "/kv/k", "w", "X-Rezoagwe-Confirm", "2", "X-Rezoagwe-Confirm-Timeout", "200ms")
	if r.StatusCode != 503 || !strings.Contains(body, "written here, but not confirmed") || r.Header.Get("X-Rezoagwe-Confirmed") != "1" {
		t.Fatalf("%d %s", r.StatusCode, body)
	}
	if _, got := call(t, s, "GET", "/kv/k", ""); got != "w" {
		t.Fatalf("the write was undone: %q", got)
	}
	if r, body = call(t, s, "POST", "/map/m?field=a", "1", "X-Rezoagwe-Confirm", "all"); r.StatusCode != 200 || body != `{"a":"1"}` || r.Header.Get("X-Rezoagwe-Confirmed") != "1" {
		t.Fatalf("%d %s", r.StatusCode, body)
	}
	if r, _ = call(t, s, "DELETE", "/kv/k", "", "X-Rezoagwe-Confirm", "1"); r.StatusCode != 200 {
		t.Fatalf("delete: %d", r.StatusCode)
	}
	if r, body = call(t, s, "POST", "/confirm/m?copies=1", ""); r.StatusCode != 200 || !strings.Contains(body, `"state":"saved"`) {
		t.Fatalf("%d %s", r.StatusCode, body)
	}
	if r, body = call(t, s, "POST", "/confirm/m?copies=1&synced=true", ""); r.StatusCode != 503 {
		t.Fatalf("%d %s", r.StatusCode, body)
	}
	if r, _ = call(t, s, "POST", "/confirm/none", ""); r.StatusCode != 404 {
		t.Fatalf("%d", r.StatusCode)
	}
	// A malformed wish is refused before anything is written.
	for _, bad := range [][]string{{"X-Rezoagwe-Confirm", "0"}, {"X-Rezoagwe-Confirm", "some"},
		{"X-Rezoagwe-Confirm", "1", "X-Rezoagwe-Confirm-Timeout", "2h"}} {
		for _, at := range []string{"PUT /kv/bad", "POST /map/bad?field=f", "POST /counter/bad", "POST /set/bad"} {
			method, path, _ := strings.Cut(at, " ")
			if r, _ := call(t, s, method, path, "v", bad...); r.StatusCode != 400 {
				t.Errorf("%s %v: %d", at, bad, r.StatusCode)
			}
		}
	}
	if r, _ = call(t, s, "GET", "/kv/bad", ""); r.StatusCode != 404 {
		t.Fatal("a refused request wrote")
	}
}

func TestMapsOverHTTP(t *testing.T) {
	s, a, b := pair(t)
	odd := "é &=/?\n"
	call(t, s, "POST", "/map/m?field="+url.QueryEscape(odd), "one")
	call(t, s, "POST", "/map/m?field=b", "")
	if _, err := b.SetField("m", "other", "x"); err != nil {
		t.Fatal(err)
	}
	for end := time.Now().Add(3 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		v, _ := a.Get("m")
		w, _ := b.Get("m")
		if v == w && strings.Contains(v, "other") {
			break
		}
		if time.Now().After(end) {
			t.Fatalf("%s and %s", v, w)
		}
	}
	r, body := call(t, s, "GET", "/kv/m", "")
	want := map[string]string{odd: "one", "b": "", "other": "x"}
	got := map[string]string{}
	json.Unmarshal([]byte(body), &got)
	if fmt.Sprint(got) != fmt.Sprint(want) || r.Header.Get("X-Rezoagwe-Type") != "map" {
		t.Fatalf("%s", body)
	}
	if _, body = call(t, s, "POST", "/map/m?op=remove&field=b", ""); strings.Contains(body, `"b"`) {
		t.Fatal(body)
	}
	for path, code := range map[string]int{"/map/m": 400, "/map/m?field=a&op=x": 400, "/map/m?op=remove&field=gone": 200, "/set/m": 409} {
		if r, body := call(t, s, "POST", path, "v"); r.StatusCode != code {
			t.Errorf("%s: %d %s", path, r.StatusCode, body)
		}
	}
	if r, _ := call(t, s, "PUT", "/kv/m", "plain"); r.StatusCode != 409 {
		t.Fatalf("a plain write over a map: %d", r.StatusCode)
	}
}

func TestPagesOverHTTP(t *testing.T) {
	s, a, _ := pair(t)
	for i := range 25 {
		a.Set(fmt.Sprintf("p/%02d", i), strings.Repeat("x", 600), 0)
	}
	a.Set("other", "v", 0)
	var keys []string
	for after := ""; ; {
		_, body := call(t, s, "GET", "/kv?prefix=p/&limit=10&preview=true&after="+after, "")
		var page struct {
			Entries []kvItem
			Next    *string
		}
		if err := json.Unmarshal([]byte(body), &page); err != nil || page.Next == nil {
			t.Fatal(body)
		}
		for _, e := range page.Entries {
			if !e.Truncated || len(e.Value) != 512 {
				t.Fatal("no preview")
			}
			keys = append(keys, e.Key)
		}
		if after = *page.Next; after == "" {
			break
		}
	}
	if len(keys) != 25 || keys[24] != "p/24" {
		t.Fatalf("%v", keys)
	}
	if _, body := call(t, s, "GET", "/kv?after=&contains=/1", ""); strings.Count(body, `"key"`) != 10 {
		t.Fatal(body)
	}
	for _, path := range []string{"/kv?after=&limit=0", "/kv?after=&limit=501", "/kv?contains=x", "/chat?limit=x", "/chat?before=x"} {
		if r, _ := call(t, s, "GET", path, ""); r.StatusCode != 400 {
			t.Errorf("%s: %d", path, r.StatusCode)
		}
	}
	if _, body := call(t, s, "GET", "/kv?limit=5&offset=24", ""); !strings.Contains(body, `"total":26`) || strings.Count(body, `"key"`) != 2 {
		t.Fatal(body)
	}

	for i := range 30 {
		a.Model.AppendChat(pb.ChatEntry{TS: int64(1000 + i), Sender: "s", Text: fmt.Sprint("Line ", i)})
	}
	count, before := 0, ""
	for {
		_, body := call(t, s, "GET", "/chat?q=line&limit=7&before="+url.QueryEscape(before), "")
		var page struct {
			Lines []pb.ChatEntry
			Next  string
		}
		json.Unmarshal([]byte(body), &page)
		count += len(page.Lines)
		if before = page.Next; before == "" {
			break
		}
	}
	if count != 30 {
		t.Fatalf("%d lines", count)
	}
}
