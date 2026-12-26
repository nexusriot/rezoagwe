package node

import (
	"fmt"
	"math/rand"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nexusriot/rezoagwe/pkg/transport"
)

// quiet is a node that sends nothing on its own.
func quiet(t *testing.T, tr transport.Transport, addr string, rate int) *Node {
	t.Helper()
	n, err := New(Config{
		NodeAddr: addr, Nick: addr, Transport: tr, RepairRate: rate,
		GossipInterval: time.Hour, HeartbeatInterval: time.Hour, EvictThreshold: 2 * time.Hour,
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(n.Stop)
	return n
}

func within(t *testing.T, limit time.Duration, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(limit); !ok(); time.Sleep(2 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("not within %s: %s", limit, what)
		}
	}
}

// stalled accepts connections and never reads from them.
func stalled(net *transport.MemNet, addr string) { net.Node(addr) }

const large = 2 * transport.MaxDatagramPayload

func TestAStalledPeerDoesNotHoldUpTheOthers(t *testing.T) {
	netw := transport.NewMemNet(1)
	a := quiet(t, netw.Node("a:1"), "a:1", 0)
	b := quiet(t, netw.Node("b:1"), "b:1", 0)
	b.Start()
	a.Model.Store.Set("large", strings.Repeat("x", large))
	a.Model.Store.Set("small", "v")
	for i := range 5 {
		addr := fmt.Sprintf("slow%d:1", i)
		stalled(netw, addr)
		a.Model.AddPeer(addr)
		a.queueRepair(addr, []string{"large"})
	}
	within(t, time.Second, "the stalled transfers to start", func() bool { return a.Metrics.Snapshot().Gauges.RepairQueued == 5 })
	a.Model.AddPeer("b:1")
	a.queueRepair("b:1", []string{"large", "small"})
	within(t, 2*time.Second, "the healthy peer repaired", func() bool {
		v, _ := b.Model.Store.Get("large")
		w, _ := b.Model.Store.Get("small")
		return len(v) == large && w == "v"
	})
	// Departure cuts a transfer off, and so does stopping.
	a.forgetPeerCursor("slow0:1")
	within(t, time.Second, "the departed peer's transfer cut off", func() bool { return len(a.Repairs()) == 5 })
	start := time.Now()
	a.Stop()
	if took := time.Since(start); took > 2*time.Second {
		t.Errorf("stopping took %s", took)
	}
}

func TestAPeerWithoutStreamsStillGetsWhatFitsADatagram(t *testing.T) {
	netw := transport.NewMemNet(1)
	tr := &noDial{Transport: netw.Node("a:1")}
	a := quiet(t, tr, "a:1", 0)
	b := quiet(t, netw.Node("b:1"), "b:1", 0)
	b.Start()
	var keys []string
	for i := range 6 {
		k := fmt.Sprintf("k%d", i)
		a.Model.Store.Set(k, strings.Repeat("x", large))
		a.Model.Store.Set(k+"small", "v")
		keys = append(keys, k, k+"small")
	}
	a.Model.AddPeer("b:1")
	a.queueRepair("b:1", keys)
	within(t, 2*time.Second, "the small entries", func() bool { return b.Model.Store.Len() == 6 })
	within(t, time.Second, "the queue empty", func() bool { return a.Repairs()[0].Queued == 0 })
	if r := a.Repairs()[0]; r.Failed != 6 {
		t.Errorf("%+v, want 6 failed", r)
	}
	if tr.dials != 1 {
		t.Errorf("%d connections tried, want 1: each can cost the whole timeout", tr.dials)
	}
}

type noDial struct {
	transport.Transport
	dials int
}

func (n *noDial) Dial(string) (net.Conn, error) { n.dials++; return nil, transport.ErrNoRoute }

func TestARepairQueueHoldsAKeyOnceAndHasALimit(t *testing.T) {
	netw := transport.NewMemNet(1)
	a := quiet(t, netw.Node("a:1"), "a:1", 0)
	stalled(netw, "b:1")
	a.Model.AddPeer("b:1")
	a.Model.Store.Set("large", strings.Repeat("x", large))
	for range 3 {
		a.queueRepair("b:1", []string{"large", "large"})
	}
	if r := a.Repairs()[0]; r.Queued != 1 || r.Deferred != 0 {
		t.Errorf("%+v, want one key queued", r)
	}
	keys := make([]string, 2*maxQueuedRepairs)
	for i := range keys {
		keys[i] = fmt.Sprint(i)
	}
	a.queueRepair("b:1", keys)
	r := a.Repairs()[0]
	if r.Queued != maxQueuedRepairs || r.Deferred != uint64(maxQueuedRepairs+1) ||
		a.Metrics.AEDeferred.Load() != r.Deferred {
		t.Errorf("%+v", r)
	}
	// An address that is no peer leaves nothing behind.
	a.queueRepair("stranger:1", []string{"none"})
	within(t, time.Second, "the stranger's queue gone", func() bool { return len(a.Repairs()) == 1 })
}

// The clock is simulated, so the outcome does not depend on the machine.
func TestTheRateIsKeptAndSharedByBytes(t *testing.T) {
	const rate = 100_000
	r := newRepairQueues(rate)
	now := r.filled
	rnd := rand.New(rand.NewSource(1))
	small, big := &repairQueue{addr: "small"}, &repairQueue{addr: "big"}
	r.peers["small"], r.peers["big"] = small, big
	sent := map[*repairQueue]float64{}
	size := map[*repairQueue]float64{small: 5_000, big: 200_000}
	run := func(d time.Duration, active ...*repairQueue) {
		for end := now.Add(d); now.Before(end); now = now.Add(time.Millisecond) {
			rnd.Shuffle(len(active), func(i, j int) { active[i], active[j] = active[j], active[i] })
			for _, q := range active {
				if r.grant(q, size[q], now) == 0 {
					sent[q] += size[q]
				}
			}
		}
	}
	run(100*time.Second, small, big)
	total := sent[small] + sent[big]
	if total < 0.95*rate*100 || total > 1.05*rate*100 {
		t.Errorf("%.0f bytes in 100 s, want about %d", total, rate*100)
	}
	if ratio := sent[big] / sent[small]; ratio < 0.9 || ratio > 1.1 {
		t.Errorf("the peer with large entries got %.2f times the other's bytes", ratio)
	}
	// Sending alone earns no debt to a peer that shows up later.
	run(100*time.Second, big)
	small.share = max(small.share, r.turn) // as queueRepair does
	clear(sent)
	run(20*time.Second, small, big)
	if ratio := sent[big] / sent[small]; ratio < 0.6 || ratio > 1.4 {
		t.Errorf("after a pause the ratio is %.2f", ratio)
	}
}

// link carries bytes at a fixed speed, one after another, like an uplink with a
// deep buffer. It notes how long small packets, such as heartbeats, sat in it.
type link struct {
	transport.Transport
	speed float64
	mu    sync.Mutex
	free  time.Time
	worst time.Duration
}

func (l *link) Send(addr string, data []byte) error {
	if len(data) > transport.MaxDatagramPayload {
		return transport.ErrPacketTooLarge
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now()
	if l.free.Before(now) {
		l.free = now
	}
	l.free = l.free.Add(time.Duration(float64(len(data)) / l.speed * float64(time.Second)))
	wait := l.free.Sub(now)
	if len(data) < 1000 {
		l.worst = max(l.worst, wait)
	}
	data = append([]byte(nil), data...)
	time.AfterFunc(wait, func() { l.Transport.Send(addr, data) })
	return nil
}

func TestHeartbeatsGetThroughWhileASlowLinkCarriesRepairs(t *testing.T) {
	const speed = 2_000_000
	worst := map[int]time.Duration{}
	for _, rate := range []int{0, speed / 2} {
		netw := transport.NewMemNet(1)
		slow := &link{Transport: netw.Node("a:1"), speed: speed}
		a := quiet(t, slow, "a:1", rate)
		b := quiet(t, netw.Node("b:1"), "b:1", 0)
		b.Start()
		a.Model.AddPeer("b:1")
		var keys []string
		for i := range 60 {
			k := fmt.Sprintf("k%02d", i)
			a.Model.Store.Set(k, strings.Repeat("x", 40_000))
			keys = append(keys, k)
		}
		a.queueRepair("b:1", keys)
		within(t, 20*time.Second, "all entries", func() bool {
			a.helloAllPeers()
			time.Sleep(10 * time.Millisecond)
			return b.Model.Store.Len() == len(keys)
		})
		slow.mu.Lock()
		worst[rate] = slow.worst
		slow.mu.Unlock()
	}
	if worst[0] < 500*time.Millisecond {
		t.Errorf("without a limit a heartbeat waited %s at most; the link is not slow enough to show anything", worst[0])
	}
	if worst[speed/2] > 200*time.Millisecond {
		t.Errorf("with a limit a heartbeat still waited %s", worst[speed/2])
	}
}
