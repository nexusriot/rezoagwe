package client

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"sync"
	"testing"
	"time"

	"github.com/nexusriot/rezoagwe/pkg/discovery/httpapi"
)

// flaky stands between a client and a gateway and can cut every connection.
type flaky struct {
	*httptest.Server
	mu    sync.Mutex
	down  bool
	conns map[net.Conn]struct{}
}

func newFlaky(t *testing.T, to string) *flaky {
	t.Helper()
	u, err := url.Parse(to)
	if err != nil {
		t.Fatal(err)
	}
	proxy := httputil.NewSingleHostReverseProxy(u)
	proxy.FlushInterval = -1
	proxy.ErrorHandler = func(w http.ResponseWriter, _ *http.Request, _ error) { w.WriteHeader(http.StatusBadGateway) }
	f := &flaky{conns: map[net.Conn]struct{}{}}
	f.Server = httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		down := f.down
		f.mu.Unlock()
		if down {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		defer func() { _ = recover() }() // the proxy panics to abort a cut stream
		proxy.ServeHTTP(w, r)
	}))
	f.Config.ConnState = func(c net.Conn, s http.ConnState) {
		f.mu.Lock()
		defer f.mu.Unlock()
		if s == http.StateClosed {
			delete(f.conns, c)
		} else {
			f.conns[c] = struct{}{}
		}
	}
	f.Start()
	t.Cleanup(f.Close)
	return f
}

func (f *flaky) set(down bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.down = down
	if down {
		for c := range f.conns {
			c.Close()
		}
	}
}

func quick(o FollowOptions) FollowOptions {
	o.MinBackoff, o.MaxBackoff = 5*time.Millisecond, 20*time.Millisecond
	return o
}

func next(t *testing.T, ch <-chan WatchEvent) WatchEvent {
	t.Helper()
	select {
	case ev := <-ch:
		return ev
	case <-time.After(5 * time.Second):
		t.Fatal("no event")
		return WatchEvent{}
	}
}

// follow collects events until the test ends.
func follow(t *testing.T, c *Client, o FollowOptions) <-chan WatchEvent {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	ch, done := make(chan WatchEvent, 10_000), make(chan error, 1)
	go func() { done <- c.Follow(ctx, quick(o), func(ev WatchEvent) error { ch <- ev; return nil }) }()
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-done:
			if !errors.Is(err, context.Canceled) {
				t.Errorf("Follow = %v, want the context's error", err)
			}
		case <-time.After(2 * time.Second):
			t.Error("Follow did not stop when cancelled")
		}
	})
	return ch
}

// Whatever was written while the connection was down arrives once it is back,
// in order and exactly once.
func TestFollowLosesNothingAcrossDisconnects(t *testing.T) {
	n, c := gateway(t, httpapi.Config{})
	f := newFlaky(t, c.base)
	n.Set("app/0", "before", 0)
	events := follow(t, New(Config{BaseURL: f.URL}), FollowOptions{Prefix: "app/"})
	if ev := next(t, events); ev.Name != "snapshot" || len(ev.Snapshot) != 1 || ev.Resnapshot {
		t.Fatalf("opened with %+v", ev)
	}
	const rounds, each = 4, 25
	for r := range rounds {
		for i := range each {
			if i == 5 {
				f.set(true)
			}
			n.Set("app/k", fmt.Sprint(r*each+i), 0)
			n.Set("other", "not asked for", 0)
		}
		f.set(false)
	}
	for want := range rounds * each {
		ev := next(t, events)
		if ev.Name != "kv" || ev.Event.Update.Value != fmt.Sprint(want) {
			t.Fatalf("got %s %q, want change %d", ev.Name, ev.Event.Update.Value, want)
		}
	}
	select {
	case ev := <-events:
		t.Fatalf("one too many: %+v", ev)
	case <-time.After(50 * time.Millisecond):
	}
}

// A restarted node cannot say what was missed. The state has to be replaced,
// and the caller told so.
func TestFollowReplacesTheBaselineWhenTheNodeForgot(t *testing.T) {
	first, c1 := gateway(t, httpapi.Config{})
	second, c2 := gateway(t, httpapi.Config{})
	first.Set("k", "first", 0)
	second.Set("k", "second", 0)
	var mu sync.Mutex
	at := c1.base
	front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		to, _ := url.Parse(at)
		mu.Unlock()
		p := httputil.NewSingleHostReverseProxy(to)
		p.FlushInterval = -1
		defer func() { _ = recover() }()
		p.ServeHTTP(w, r)
	}))
	t.Cleanup(front.Close)
	events := follow(t, New(Config{BaseURL: front.URL}), FollowOptions{})
	if ev := next(t, events); ev.Snapshot[0].Value != "first" || ev.Resnapshot {
		t.Fatalf("%+v", ev)
	}
	mu.Lock()
	at = c2.base
	mu.Unlock()
	front.CloseClientConnections()
	if ev := next(t, events); ev.Name != "snapshot" || !ev.Resnapshot || ev.Snapshot[0].Value != "second" {
		t.Fatalf("%+v", ev)
	}
	second.Set("k", "later", 0)
	if ev := next(t, events); ev.Name != "kv" || ev.Resnapshot || ev.Event.Update.Value != "later" {
		t.Fatalf("%+v", ev)
	}
}

// script answers each connection in turn, repeating the last answer.
func script(t *testing.T, answers ...func(http.ResponseWriter, *http.Request)) (*Client, func() []string) {
	t.Helper()
	var mu sync.Mutex
	var cursors []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		cursors = append(cursors, r.Header.Get("Last-Event-ID"))
		answer := answers[min(len(cursors), len(answers))-1]
		mu.Unlock()
		answer(w, r)
	}))
	t.Cleanup(srv.Close)
	return New(Config{BaseURL: srv.URL}), func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), cursors...)
	}
}

func says(text string) func(http.ResponseWriter, *http.Request) {
	return func(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, text) }
}

func hangs(w http.ResponseWriter, r *http.Request) {
	w.(http.Flusher).Flush()
	<-r.Context().Done()
}

const kvEvent = "id: %s\nevent: kv\ndata: {\"update\":{\"key\":\"k\",\"value\":\"%s\"}}\n\n"

func TestFollowResumesOnlyPastWhatWasHandled(t *testing.T) {
	c, cursors := script(t,
		says("id: 1\nevent: snapshot\ndata: []\n\n"+fmt.Sprintf(kvEvent, "2", "a")+"id: 3\nevent: kv\ndata: {\"upd"), // cut short
		says("id: 4\nevent: ready\ndata: {}\n\n"),
		hangs)
	follow(t, c, FollowOptions{})
	deadline := time.Now().Add(5 * time.Second)
	for len(cursors()) < 3 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if got := fmt.Sprint(cursors()); got != "[ 2 4]" {
		t.Fatalf("asked to resume from %v", got)
	}
}

func TestFollowReportsWhatASlowConsumerMissed(t *testing.T) {
	c, cursors := script(t,
		says("id: 1\nevent: snapshot\ndata: []\n\nevent: dropped\ndata: {\"events\":7}\n\nevent: resnapshot\ndata: {}\n\n"),
		func(w http.ResponseWriter, r *http.Request) {
			io.WriteString(w, "id: 9\nevent: snapshot\ndata: []\n\n")
			hangs(w, r)
		})
	events := follow(t, c, FollowOptions{})
	next(t, events)
	if ev := next(t, events); !ev.Resnapshot || ev.Dropped != 7 {
		t.Fatalf("%+v", ev)
	}
	if got := fmt.Sprint(cursors()); got != "[ ]" {
		t.Fatalf("resumed from %v after falling behind", got)
	}
}

// A connection whose other end is gone without a word never ends by itself.
func TestFollowLeavesASilentConnection(t *testing.T) {
	c, _ := script(t, hangs, func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, "id: 1\nevent: snapshot\ndata: []\n\n")
		w.(http.Flusher).Flush()
		for range 10 { // quiet, but not silent
			time.Sleep(20 * time.Millisecond)
			io.WriteString(w, ": ping\n\n")
			w.(http.Flusher).Flush()
		}
		fmt.Fprintf(w, kvEvent, "2", "same connection")
		hangs(w, r)
	})
	events := follow(t, c, FollowOptions{IdleTimeout: 100 * time.Millisecond})
	next(t, events)
	if ev := next(t, events); ev.Name != "kv" {
		t.Fatalf("pings did not keep the connection: %+v", ev)
	}
}

func TestFollowStops(t *testing.T) {
	refuse := func(status int) func(http.ResponseWriter, *http.Request) {
		return func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(status) }
	}
	c, cursors := script(t, refuse(503), refuse(429), refuse(401))
	err := c.Follow(context.Background(), quick(FollowOptions{}), func(WatchEvent) error { return nil })
	if Status(err) != 401 || len(cursors()) != 3 {
		t.Errorf("Follow = %v after %d attempts, want the 401 on the third", err, len(cursors()))
	}

	mine := errors.New("disk full")
	c, _ = script(t, says("id: 1\nevent: snapshot\ndata: []\n\n"))
	if err := c.Follow(context.Background(), quick(FollowOptions{}), func(WatchEvent) error { return mine }); err != mine {
		t.Errorf("Follow = %v, want the handler's own error", err)
	}

	// Cancelling has to cut a long wait short, not sit it out.
	c, _ = script(t, refuse(503))
	ctx, cancel := context.WithCancel(context.Background())
	start := time.Now()
	err = c.Follow(ctx, FollowOptions{MinBackoff: time.Hour, OnDisconnect: func(_ error, wait time.Duration) {
		if wait < 30*time.Minute || wait > time.Hour {
			t.Errorf("wait = %s", wait)
		}
		cancel()
	}}, func(WatchEvent) error { return nil })
	if !errors.Is(err, context.Canceled) || time.Since(start) > 2*time.Second {
		t.Errorf("Follow = %v after %s", err, time.Since(start))
	}
}
