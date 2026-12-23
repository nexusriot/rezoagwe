package node

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/nexusriot/rezoagwe/pkg/discovery/model"
	pb "github.com/nexusriot/rezoagwe/pkg/proto"
	"github.com/nexusriot/rezoagwe/pkg/transport"
)

func lastLine(n *Node) string {
	log := n.Chat()
	return log[len(log)-1].Text
}

// The slash commands discarded the result of the write and said "set k".
func TestRefusedSlashCommandsSaySo(t *testing.T) {
	n := newTestNode(t, transport.NewMemNet(1), "10.0.0.1:3137")
	n.Model.Store.SetLimits(model.Limits{MaxValueBytes: 4})

	for _, line := range []string{"/set k too-large", "/setttl k 60 too-large"} {
		n.Submit(line)
		if got := lastLine(n); !strings.Contains(got, "was not set") {
			t.Errorf("%s answered %q", line, got)
		}
	}
	n.Submit("/del bad\xff")
	if got := lastLine(n); !strings.Contains(got, "was not deleted") {
		t.Errorf("refused delete answered %q", got)
	}
	n.Submit("/set k ok")
	if got := lastLine(n); got != "set k" {
		t.Errorf("accepted write answered %q", got)
	}
}

func TestImportCountsRefusedEntries(t *testing.T) {
	file, _ := json.Marshal(ExportFile{Entries: []pb.KVUpdate{
		{Action: pb.KVSet, Key: "big", Value: "too-large", Version: pb.Version{Counter: 1, Node: "x"}},
		{Action: pb.KVSet, Key: "ok", Value: "fine", Version: pb.Version{Counter: 2, Node: "x"}},
	}})
	for _, seed := range []bool{false, true} {
		n := newTestNode(t, transport.NewMemNet(1), "10.0.0.1:3137")
		n.Model.Store.SetLimits(model.Limits{MaxValueBytes: 4})
		res, err := n.ImportEntries(file, seed)
		if err != nil {
			t.Fatal(err)
		}
		if res.Applied != 1 || res.Refused != 1 || !strings.HasPrefix(res.Refusal, "big: ") {
			t.Errorf("seed=%v: %+v, want one applied and big refused", seed, res)
		}
	}
}

func TestTickLateness(t *testing.T) {
	const i = 10 * time.Second
	due := time.Now()
	for _, c := range []struct{ after, late, next time.Duration }{
		{0, 0, i},
		{-time.Millisecond, 0, i},
		{4 * time.Second, 4 * time.Second, i},
		// Two ticks were dropped; the next one is on the grid, not 10 s from now.
		{25 * time.Second, 25 * time.Second, 3 * i},
	} {
		late, next := tickLateness(due.Add(c.after), due, i)
		if late != c.late || next.Sub(due) != c.next {
			t.Errorf("handled %v after due: late=%v next=+%v, want %v and +%v", c.after, late, next.Sub(due), c.late, c.next)
		}
	}
}

// ResolveAdvertise asks what to advertise. Naming an address in the question
// registered the bind address, and a rendezvous handed ":3137" to everyone.
func TestResolveAdvertiseRegistersNothing(t *testing.T) {
	ln, err := netListen()
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	codec := pb.NewCodec("s3cret", "resolve-test")
	asked := make(chan pb.BootstrapDiscover, 1)
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		raw, err := transport.ReadFrameFrom(conn, time.Second)
		if err != nil {
			return
		}
		var req pb.BootstrapDiscover
		if _, err := codec.DecodeInto(raw, &req); err == nil {
			asked <- req
		}
	}()
	ResolveAdvertise(Config{
		NodeAddr: ":3137", BootstrapAddrs: []string{ln.Addr().String()}, PSK: "s3cret", Cluster: "resolve-test",
	}, time.Second)
	select {
	case req := <-asked:
		if req.From != "" {
			t.Fatalf("asked as %q, which the rendezvous registers", req.From)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the seed was never asked")
	}
}
