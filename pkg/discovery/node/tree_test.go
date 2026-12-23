package node

import (
	"fmt"
	"strings"
	"testing"
	"time"

	pb "github.com/nexusriot/rezoagwe/pkg/proto"
	"github.com/nexusriot/rezoagwe/pkg/transport"
)

// newTreePair is newPairedNodes after both have said hello, which is what
// tells each that the other understands the tree.
func newTreePair(t *testing.T) (*Node, *Node) {
	t.Helper()
	net := transport.NewMemNet(1)
	a, b := newPairedNodes(t, net)
	a.helloAllPeers()
	b.helloAllPeers()
	waitFor(t, "hellos", func() bool { return a.speaksTree(b.Addr()) && b.speaksTree(a.Addr()) })
	return a, b
}

func (n *Node) speaksTree(addr string) bool {
	n.limitsMu.Lock()
	defer n.limitsMu.Unlock()
	return n.peerTrees[addr]
}

func sameRoot(a, b *Node) bool {
	x, _ := a.Model.Store.TreeNode("")
	y, _ := b.Model.Store.TreeNode("")
	return x == y
}

func TestATreeRoundFindsAFewDifferencesInALargeStore(t *testing.T) {
	a, b := newTreePair(t)
	for i := 0; i < 20_000; i++ {
		u := a.Model.Store.Set(fmt.Sprintf("k%05d", i), "v")
		b.Model.Store.Apply(u)
	}
	a.Model.Store.Set("k00007", "newer here")
	b.Model.Store.Set("k19999", "newer there")
	a.Model.Store.Delete("k12345")
	b.Model.Store.Set("only there", "x")
	if _, err := a.Model.Store.Increment("hits", 2); err != nil {
		t.Fatal(err)
	}
	if _, err := b.Model.Store.Increment("hits", 5); err != nil {
		t.Fatal(err)
	}

	a.antiEntropyRound(b.Addr())
	waitFor(t, "one round to converge the stores", func() bool { return sameRoot(a, b) })
	for _, n := range []*Node{a, b} {
		if v, _ := n.Get("hits"); v != "7" {
			t.Fatalf("hits = %s, want 7", v)
		}
	}
	if pushed := a.Metrics.AEPushed.Load() + b.Metrics.AEPushed.Load(); pushed > 10 {
		t.Fatalf("%d entries pushed for five differences", pushed)
	}

	// Equal stores: nothing below the root to look at.
	root, _ := a.Model.Store.TreeNode("")
	if below, leaves := b.Model.Store.CompareTree([]pb.TreeNode{root}, treeMaxNodes, treeMaxEntries); below != nil || leaves != nil {
		t.Fatal("a peer holding the same store answered")
	}
}

func TestTreeRoundsFillAnEmptyStore(t *testing.T) {
	a, b := newTreePair(t)
	for i := 0; i < 5000; i++ {
		b.Model.Store.Set(fmt.Sprintf("k%05d", i), "v")
	}
	for deadline := time.Now().Add(20 * time.Second); !sameRoot(a, b); time.Sleep(50 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("holds %d of 5000 keys", a.Model.Store.Len())
		}
		a.antiEntropyRound(b.Addr())
	}
}

// A peer that never said it understands the tree keeps the exchange it knows,
// and is not sent what it would store as something else.
func TestAnOlderPeerGetsTheFlatDigestAndNoTypedValues(t *testing.T) {
	net := transport.NewMemNet(1)
	a, b := newPairedNodes(t, net) // no hello: b is as good as an old build
	a.Model.Store.Set("plain", "v")
	if _, err := a.Model.Store.Increment("hits", 1); err != nil {
		t.Fatal(err)
	}
	if d := a.Model.Store.Digest("", 100); len(d.Entries) != 1 || d.Entries[0].Key != "plain" {
		t.Fatalf("digest lists %+v", d.Entries)
	}
	if push, _ := a.Model.Store.Reconcile(pb.Digest{}, 100, 100); len(push) != 1 || push[0].Key != "plain" {
		t.Fatalf("pushes %+v", push)
	}
	for _, u := range a.stateResponse(0).KV {
		if u.Type != "" {
			t.Fatal("a typed value in the list an older joiner reads")
		}
	}
	a.antiEntropyRound(b.Addr())
	waitFor(t, "the plain key", func() bool { v, _ := b.Get("plain"); return v == "v" })
}

func TestTypedValuesReplicateAndReachAJoiner(t *testing.T) {
	net := transport.NewMemNet(1)
	a, b := newPairedNodes(t, net)
	a.Increment("hits", 2)
	b.AddElement("tags", "x")
	waitFor(t, "both", func() bool {
		h, _ := b.Get("hits")
		s, _ := a.Get("tags")
		return h == "2" && s == `["x"]`
	})
	c := newTestNode(t, net, "10.0.0.3:3137")
	c.Model.AddPeer(a.Addr())
	c.requestStateFromPeers()
	if !sameRoot(a, c) {
		t.Fatal("a joiner did not get the typed values")
	}
	a.Submit("/incr hits 3")
	a.Submit("/sadd tags y")
	a.Submit("/srem tags x")
	a.Submit("/incr tags")
	log := a.Chat()
	var said []string
	for _, e := range log[len(log)-4:] {
		said = append(said, e.Text)
	}
	if want := `hits = 5|tags = ["x","y"]|tags = ["y"]|tags was not changed: key holds a value of another type; delete it first`; strings.Join(said, "|") != want {
		t.Fatalf("said %q", said)
	}
}

func TestExportsAndSeedsKeepTypes(t *testing.T) {
	net := transport.NewMemNet(1)
	a, b := newPairedNodes(t, net)
	a.Increment("hits", 2)
	dump, err := a.Export()
	if err != nil {
		t.Fatal(err)
	}
	a.Increment("hits", 5)
	if _, err := a.Import(dump, true); err != nil {
		t.Fatal(err)
	}
	if v, _ := a.Get("hits"); v != "2" {
		t.Fatalf("seeding left %s, want the file's 2", v)
	}
	waitFor(t, "the seed", func() bool { v, _ := b.Get("hits"); return v == "2" })
	b.Increment("hits", 1)
	waitFor(t, "both", func() bool {
		x, _ := a.Get("hits")
		y, _ := b.Get("hits")
		return x == y && x == "3"
	})
}

// Three peers hold a third of the store each; a joiner that asked one of them
// started with its gaps.
func TestAJoinerMergesSeveralPeers(t *testing.T) {
	net := transport.NewMemNet(1)
	j := newTestNode(t, net, "10.0.0.9:3137")
	for i := 1; i <= 3; i++ {
		p := newTestNode(t, net, fmt.Sprintf("10.0.0.%d:3137", i))
		p.Model.Store.Set(fmt.Sprintf("from%d", i), "v")
		j.Model.AddPeer(p.Addr())
	}
	j.requestStateFromPeers()
	if got := j.Model.Store.Len(); got != 3 {
		t.Fatalf("holds %d keys after joining, want all 3", got)
	}
}
