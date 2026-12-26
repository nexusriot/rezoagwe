package node

import (
	"fmt"
	"net"
	"os"
	"runtime"
	"sort"
	"strconv"
	"testing"
	"time"

	pb "github.com/nexusriot/rezoagwe/pkg/proto"
	"github.com/nexusriot/rezoagwe/pkg/transport"
)

// Measurements rather than checks, on real sockets:
//
//	REZOAGWE_SCALE=100000 go test ./pkg/discovery/node -run TestScale -v
//
// The number is how many keys to store. DESIGN §7 has the results.

func scaleKeys(t *testing.T) int {
	t.Helper()
	n, _ := strconv.Atoi(os.Getenv("REZOAGWE_SCALE"))
	if n == 0 {
		t.Skip("set REZOAGWE_SCALE to a number of keys")
	}
	return n
}

// slowLink hands over what is read from its streams at a limited rate, after a
// delay for each dial.
type slowLink struct {
	transport.Transport
	bytesPerSecond int
	delay          time.Duration
}

type slowConn struct {
	net.Conn
	link *slowLink
}

func (l *slowLink) Dial(addr string) (net.Conn, error) {
	time.Sleep(l.delay)
	c, err := l.Transport.Dial(addr)
	if err != nil || l.bytesPerSecond == 0 {
		return c, err
	}
	return &slowConn{c, l}, nil
}

func (c *slowConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p[:min(len(p), 16<<10)])
	time.Sleep(time.Duration(n) * time.Second / time.Duration(c.link.bytesPerSecond))
	return n, err
}

func scaleNode(t *testing.T, change func(*Config)) *Node {
	t.Helper()
	// Datagrams and streams share a port number, so find one that is free.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	ln.Close()
	tr, err := transport.ListenUDP(addr)
	if err != nil {
		t.Fatal(err)
	}
	cfg := Config{NodeAddr: addr, PSK: "k", Transport: tr, GossipInterval: time.Hour, HeartbeatInterval: time.Hour, EvictThreshold: 2 * time.Hour}
	if change != nil {
		change(&cfg)
	}
	n, err := New(cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	n.Start()
	t.Cleanup(n.Stop)
	return n
}

func fill(n *Node, keys int) {
	for i := range keys {
		n.Model.Store.Set(fmt.Sprintf("bench/%07d", i), fmt.Sprintf("a value of an ordinary length, number %d", i))
	}
}

func heap() float64 {
	runtime.GC()
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	return float64(m.HeapAlloc) / (1 << 20)
}

func quantiles(d []time.Duration) string {
	sort.Slice(d, func(i, j int) bool { return d[i] < d[j] })
	if len(d) == 0 {
		return "nothing"
	}
	return fmt.Sprintf("median %s, slowest %s", d[len(d)/2].Round(time.Microsecond), d[len(d)-1].Round(time.Microsecond))
}

func TestScalePages(t *testing.T) {
	keys := scaleKeys(t)
	n := scaleNode(t, nil)
	started := time.Now()
	fill(n, keys)
	t.Logf("%d keys written in %s, %.0f MiB of heap", keys, time.Since(started).Round(time.Millisecond), heap())
	started = time.Now()
	n.Model.Store.PageAfter("", "", "", 100)
	t.Logf("the first page sorts the keys: %s", time.Since(started).Round(time.Millisecond))
	var pages []time.Duration
	after, seen := "", 0
	for i := 0; ; i++ {
		if i%50 == 0 {
			n.Model.Store.Set(fmt.Sprintf("other/%d", i), "written between two pages")
		}
		at := time.Now()
		p := n.Model.Store.PageAfter("bench/", "", after, 100)
		pages = append(pages, time.Since(at))
		seen += len(p.Entries)
		if after = p.Next; after == "" {
			break
		}
	}
	if seen != keys {
		t.Errorf("%d of %d keys were listed", seen, keys)
	}
	t.Logf("%d pages of 100, a write after every 50: %s", len(pages), quantiles(pages))
	var last []time.Duration
	for range 5 {
		at := time.Now()
		n.Model.Store.PageAt("bench/", keys-100, 100)
		last = append(last, time.Since(at))
	}
	t.Logf("the last page by offset: %s", quantiles(last))
	at := time.Now()
	n.Model.Store.PageAfter("", "no such text", "", 100)
	t.Logf("a search that finds nothing, one page: %s", time.Since(at).Round(time.Microsecond))
}

func TestScaleFirstSync(t *testing.T) {
	keys := scaleKeys(t)
	a := scaleNode(t, nil)
	fill(a, keys)
	pull := func(what string, link *slowLink) {
		var progress []time.Duration
		b := scaleNode(t, func(c *Config) {
			if link != nil {
				link.Transport, c.Transport = c.Transport, link
			}
		})
		heard := make(chan struct{}, 1)
		done := make(chan struct{})
		started := time.Now()
		go func() { b.requestStateFrom(a.Addr(), heard); close(done) }()
		for last, running := started, true; running; {
			select {
			case <-heard:
				progress = append(progress, time.Since(last))
				last = time.Now()
			case <-done:
				running = false
			}
		}
		if b.Model.Store.Len() != keys {
			t.Errorf("%s: %d of %d keys arrived", what, b.Model.Store.Len(), keys)
		}
		t.Logf("%s: %s in %d parts, between two: %s", what, time.Since(started).Round(time.Millisecond), len(progress), quantiles(progress))
	}
	pull("on this computer", nil)
	pull("at 4 MB/s and 50 ms away", &slowLink{bytesPerSecond: 4 << 20, delay: 50 * time.Millisecond})

	// As one frame, which is what peers from before parts get.
	b := scaleNode(t, nil)
	started := time.Now()
	ok := b.exchangeStream(a.Addr(), pb.KindStateRequest, pb.StateRequest{From: b.Addr()})
	t.Logf("in one frame: %t, %d keys in %s", ok, b.Model.Store.Len(), time.Since(started).Round(time.Millisecond))
}

// What one peer that does not answer costs the others.
func TestScaleSlowPeers(t *testing.T) {
	keys := scaleKeys(t)
	mute, err := net.Listen("tcp", "127.0.0.1:0") // takes connections and never says a word
	if err != nil {
		t.Fatal(err)
	}
	defer mute.Close()
	disk := func(c *Config) { c.DataPath, c.Durability = t.TempDir()+"/state.json", "journal-sync" }
	nodes := []*Node{scaleNode(t, nil), scaleNode(t, disk), scaleNode(t, nil)}
	a, b := nodes[0], nodes[1]
	fill(a, keys)
	for _, n := range nodes {
		for _, m := range nodes {
			if n != m {
				n.Model.AddPeer(m.Addr())
			}
		}
	}
	b.requestStateFrom(a.Addr(), nil)

	writes := func(what string, n int, write func(i int)) {
		var took []time.Duration
		for i := range n {
			at := time.Now()
			write(i)
			took = append(took, time.Since(at))
		}
		t.Logf("%s: %s", what, quantiles(took))
	}
	set := func(i int) {
		if _, err := a.Set(fmt.Sprint("w/", i), "v", 0); err != nil {
			t.Error(err)
		}
	}
	writes("a write, everybody well", 500, set)
	for _, n := range nodes {
		n.Model.AddPeer(mute.Addr().String())
	}
	writes("a write, one peer mute", 500, set)
	large := string(make([]byte, 200<<10)) // goes by stream
	writes("a write of 200 KB, one peer mute", 20, func(i int) { a.Set(fmt.Sprint("l/", i), large, 0) })
	writes("confirmed as synced by one other, one peer mute", 20, func(i int) {
		u, _ := a.Set(fmt.Sprint("c/", i), "v", 0)
		if r := a.Confirm(u, ConfirmOptions{Copies: 1, Synced: true, Timeout: 5 * time.Second}); !r.OK {
			t.Error(r)
		}
	})

	var joins []time.Duration
	for range 6 { // whom it asks first is chance
		d := scaleNode(t, nil)
		for _, addr := range []string{mute.Addr().String(), a.Addr(), b.Addr()} {
			d.Model.AddPeer(addr)
		}
		started := time.Now()
		go d.requestStateFromPeers()
		for d.Model.Store.Len() < keys && time.Since(started) < time.Minute {
			time.Sleep(5 * time.Millisecond)
		}
		if d.Model.Store.Len() < keys {
			t.Errorf("a joiner got %d of %d keys", d.Model.Store.Len(), keys)
		}
		joins = append(joins, time.Since(started))
	}
	t.Logf("a joiner whose peers include the mute one: %s", quantiles(joins))
}

// A comparison of two equal stores, and the repair of a few differences.
func TestScaleComparison(t *testing.T) {
	keys := scaleKeys(t)
	a, b := scaleNode(t, nil), scaleNode(t, nil)
	fill(a, keys)
	b.requestStateFrom(a.Addr(), nil)
	a.Model.AddPeer(b.Addr())
	b.Model.AddPeer(a.Addr())
	a.helloAllPeers()
	b.helloAllPeers()
	waitFor(t, "greetings", func() bool { _, can := a.peerCan(b.Addr(), pb.CapTree); return can })
	bytes := func() uint64 { return a.Metrics.BytesSent.Load() + b.Metrics.BytesSent.Load() }
	before := bytes()
	a.antiEntropyRound(b.Addr())
	time.Sleep(300 * time.Millisecond)
	t.Logf("a round between equal stores: %d bytes", bytes()-before)
	for i := range 10 {
		a.Model.Store.Set(fmt.Sprintf("bench/%07d", i*keys/10), "changed, and nobody was told")
	}
	before = bytes()
	at := time.Now()
	same := func() bool {
		x, _ := a.Model.Store.TreeNode("")
		y, _ := b.Model.Store.TreeNode("")
		return x.Hash == y.Hash
	}
	for !same() && time.Since(at) < 30*time.Second {
		a.antiEntropyRound(b.Addr())
		for wait := time.Now(); !same() && time.Since(wait) < time.Second; time.Sleep(5 * time.Millisecond) {
		}
	}
	t.Logf("10 changed keys found and repaired: %t, %s, %d bytes", same(), time.Since(at).Round(time.Millisecond), bytes()-before)
}
