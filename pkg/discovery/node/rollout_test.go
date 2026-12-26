package node

import (
	"bytes"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nexusriot/rezoagwe/pkg/discovery/diagnostics"
	"github.com/nexusriot/rezoagwe/pkg/discovery/model"
	pb "github.com/nexusriot/rezoagwe/pkg/proto"
	"github.com/nexusriot/rezoagwe/pkg/transport"
)

func newRolloutNode(t *testing.T, net *transport.MemNet, addr string, set func(*Config)) *Node {
	t.Helper()
	cfg := Config{
		NodeAddr: addr, Nick: addr, Transport: net.Node(addr),
		GossipInterval: idleInterval, HeartbeatInterval: idleInterval,
		EvictThreshold: idleInterval, SweepInterval: idleInterval,
	}
	set(&cfg)
	n, err := New(cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	n.Start()
	t.Cleanup(n.Stop)
	return n
}

func allowOld(c *Config) { c.AllowUnencrypted = true }

// oldNode speaks only the form from before encryption: it drops anything else,
// datagram or stream, as that version did.
type oldNode struct {
	addr  string
	tr    transport.Transport
	codec *pb.Codec
	kv    *model.KVStore
	got   chan pb.Frame
}

func newOldNode(t *testing.T, net *transport.MemNet, addr string) *oldNode {
	o := &oldNode{addr: addr, tr: net.Node(addr), kv: model.NewKVStore(addr), got: make(chan pb.Frame, 100),
		codec: pb.NewCodecWith(pb.CodecOptions{AllowUnencrypted: true})}
	t.Cleanup(func() { o.tr.Close() })
	go func() {
		for pkt := range o.tr.Packets() {
			if f, err := o.codec.Open(pkt.Data); err == nil && !f.Encrypted {
				o.got <- f
			}
		}
	}()
	go func() {
		for conn := range o.tr.Streams() {
			frame, err := transport.ReadFrameFrom(conn, time.Second)
			if err == nil {
				if f, err := o.codec.Open(frame); err == nil && !f.Encrypted && f.Kind == pb.KindStateRequest {
					reply, _ := o.codec.Message(pb.KindStateResponse, pb.StateResponse{KV: o.kv.Updates()}).Reply(f)
					transport.WriteFrameTo(conn, time.Second, reply)
				}
			}
			conn.Close()
		}
	}()
	return o
}

func (o *oldNode) send(t *testing.T, to string, kind pb.MessageKind, v interface{}) {
	t.Helper()
	pkt, err := o.codec.Message(kind, v).Reply(pb.Frame{})
	if err != nil {
		t.Fatal(err)
	}
	if err := o.tr.Send(to, pkt); err != nil {
		t.Fatal(err)
	}
}

func (o *oldNode) next(t *testing.T, kind pb.MessageKind) []byte {
	t.Helper()
	timeout := time.After(3 * time.Second)
	for {
		select {
		case f := <-o.got:
			if f.Kind == kind {
				return f.Body
			}
		case <-timeout:
			t.Fatalf("no %s arrived", kind)
		}
	}
}

func finding(n *Node, part string) bool {
	return slices.ContainsFunc(n.HealthChecks(), func(c diagnostics.Check) bool { return strings.Contains(c.Title, part) })
}

func TestAnUpgradedNodeTalksToAnOldOneWhileAllowed(t *testing.T) {
	net := transport.NewMemNet(1)
	old := newOldNode(t, net, "10.0.0.2:3137")
	old.kv.Set("theirs", "v")
	n := newRolloutNode(t, net, "10.0.0.1:3137", allowOld)

	old.send(t, n.Addr(), pb.KindHello, pb.Hello{From: old.addr, ID: "old"})
	waitFor(t, "the peer", func() bool { return n.Model.HasPeer(old.addr) })
	n.Set("mine", "v", 0)
	if body := old.next(t, pb.KindKV); !bytes.Contains(body, []byte("mine")) {
		t.Errorf("got %s", body)
	}
	n.requestStateFrom(old.addr, nil)
	if _, ok := n.Get("theirs"); !ok {
		t.Error("the old node's store was not fetched")
	}

	if _, err := n.Set("blob", "\xff", 0); !errors.Is(err, model.ErrBinaryNotYet) {
		t.Errorf("a binary write: %v", err)
	}
	// One that came from an upgraded peer is not offered to the old one.
	n.Model.Store.Apply(pb.KVUpdate{Action: pb.KVSet, Key: "blob", Value: "\xff", Version: pb.Version{Counter: 50, Node: "x"}})
	old.send(t, n.Addr(), pb.KindPullRequest, pb.PullRequest{From: old.addr, Keys: []string{"blob", "mine"}})
	var batch pb.KVBatch
	if err := json.Unmarshal(old.next(t, pb.KindKVBatch), &batch); err != nil {
		t.Fatal(err)
	}
	if len(batch.Updates) != 1 || batch.Updates[0].Key != "mine" {
		t.Errorf("sent %+v, want only the text value", batch.Updates)
	}
	if !finding(n, "1 node(s) do not encrypt yet") {
		t.Errorf("not reported: %+v", n.HealthChecks())
	}
}

func TestAnOldNodeIsRefusedByName(t *testing.T) {
	net := transport.NewMemNet(1)
	old := newOldNode(t, net, "10.0.0.2:3137")
	n := newTestNode(t, net, "10.0.0.1:3137")
	old.send(t, n.Addr(), pb.KindKV, pb.KVUpdate{Action: pb.KVSet, Key: "k", Value: "v", Version: pb.Version{Counter: 1, Node: "old"}})
	old.send(t, n.Addr(), pb.KindHello, pb.Hello{From: old.addr, ID: "old"})
	waitFor(t, "both refusals", func() bool { return n.Metrics.UnencryptedDrops.Load() == 2 })
	if _, ok := n.Get("k"); ok || n.Model.HasPeer(old.addr) {
		t.Error("an unencrypted packet was acted on")
	}
	if n.Metrics.AuthFailures.Load() != 0 {
		t.Error("reported as a wrong key")
	}
	if !finding(n, "refused because they do not encrypt") {
		t.Errorf("not reported: %+v", n.HealthChecks())
	}
}

// The end of a rollout: some nodes already refuse what others still send, and
// nobody has heard of anybody yet.
func TestNodesMeetWhateverTheirSetting(t *testing.T) {
	for _, order := range [][2]bool{{true, false}, {false, true}, {true, true}} {
		net := transport.NewMemNet(1)
		mk := func(addr string, allow bool) *Node {
			return newRolloutNode(t, net, addr, func(c *Config) { c.AllowUnencrypted = allow })
		}
		a, b := mk("10.0.0.1:3137", order[0]), mk("10.0.0.2:3137", order[1])
		b.Model.Store.Set("b", "v")
		a.Model.AddPeer(b.Addr())
		a.join()
		waitFor(t, "the store and the introduction", func() bool {
			_, ok := a.Get("b")
			return ok && b.Model.HasPeer(a.Addr())
		})
		b.helloAllPeers()
		waitFor(t, "both to know the other encrypts", func() bool {
			for _, n := range []*Node{a, b} {
				if l := n.codec.Links(); len(l) != 1 || !l[0].Encrypted {
					return false
				}
			}
			return true
		})
		before := len(a.Chat())
		b.Submit("/msg 10.0.0.1:3137 once")
		waitFor(t, "the message", func() bool { return len(a.Chat()) > before })
		time.Sleep(20 * time.Millisecond)
		if n := len(a.Chat()) - before; n != 1 {
			t.Errorf("%v: a message arrived %d times", order, n)
		}
		for _, n := range []*Node{a, b} {
			if m := n.Metrics.Snapshot(); m.ReplayDrops+m.AuthFailures+m.MalformedDrops != 0 {
				t.Errorf("%v: the second form of a message was counted as a fault", order)
			}
			if finding(n, "do not encrypt") {
				t.Errorf("%v: an upgraded node was reported as old", order)
			}
		}
	}
}

func TestNodesOnBothSidesOfAKeyChangeTalk(t *testing.T) {
	net := transport.NewMemNet(1)
	key := func(psk, accept string) func(*Config) {
		return func(c *Config) { c.PSK, c.AcceptPSKs = psk, []string{accept} }
	}
	a := newRolloutNode(t, net, "10.0.0.1:3137", key("old", "new"))
	b := newRolloutNode(t, net, "10.0.0.2:3137", key("new", "old"))
	a.Model.AddPeer(b.Addr())
	b.Model.AddPeer(a.Addr())
	a.Set("a", "1", 0)
	b.Set("blob", "\xff\x00", 0)
	waitFor(t, "both writes", func() bool {
		_, x := b.Get("a")
		v, _ := a.Get("blob")
		return x && v == "\xff\x00"
	})
	a.helloAllPeers()
	waitFor(t, "the report", func() bool { return finding(b, "1 node(s) use another accepted key") })
}
