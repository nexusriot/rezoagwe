package main

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nexusriot/rezoagwe/pkg/client"
	"github.com/nexusriot/rezoagwe/pkg/discovery/httpapi"
	"github.com/nexusriot/rezoagwe/pkg/discovery/node"
	pb "github.com/nexusriot/rezoagwe/pkg/proto"
	"github.com/nexusriot/rezoagwe/pkg/transport"
)

// printed runs a command and returns what it wrote to standard output.
func printed(t *testing.T, c command, verb string, args ...string) (string, int, error) {
	t.Helper()
	real := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	out := make(chan string)
	go func() {
		data, _ := io.ReadAll(r)
		out <- string(data)
	}()
	os.Stdout = w
	c.args = args
	code, err := c.dispatch(verb)
	os.Stdout = real
	w.Close()
	return <-out, exitCode(code, err), err
}

func TestMapsConfirmationsAndFilesFromTheCommandLine(t *testing.T) {
	dir := t.TempDir()
	net := transport.NewMemNet(1)
	start := func(addr string) *node.Node {
		n, err := node.New(node.Config{
			NodeAddr: addr, Nick: addr, Transport: net.Node(addr), DataPath: filepath.Join(dir, addr+".json"),
			GossipInterval: time.Hour, HeartbeatInterval: time.Hour, EvictThreshold: time.Hour,
		}, nil)
		if err != nil {
			t.Fatal(err)
		}
		n.Start()
		t.Cleanup(n.Stop)
		return n
	}
	a, b := start("10.0.0.1:1"), start("10.0.0.2:1")
	a.Model.AddPeer(b.Addr())
	b.Model.AddPeer(a.Addr())
	srv, err := httpapi.Serve(httpapi.Config{Addr: "127.0.0.1:0"}, a)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { srv.Close() })
	plain := command{client: client.New(client.Config{BaseURL: srv.URL()})}
	with := func(copies string, timeout time.Duration) command {
		c := plain
		if c.confirm, err = parseConfirm(copies, timeout); err != nil {
			t.Fatal(err)
		}
		return c
	}
	expect := func(want string, code int, c command, verb string, args ...string) {
		t.Helper()
		out, got, err := printed(t, c, verb, args...)
		if got != code || !strings.Contains(out, want) {
			t.Errorf("%s %q: exit %d, %q, %v; want %d, %q", verb, args, got, out, err, code, want)
		}
	}

	expect(`{"9":"nine"}`, exitOK, plain, "hset", "m", "9", "nine")
	expect(`{"10":"ten","9":"nine"}`, exitOK, with("1", 0), "hset", "m", "10", "ten")
	if v, _ := b.Get("m"); v != `{"10":"ten","9":"nine"}` {
		t.Errorf("confirmed, and the other node has %q", v)
	}
	expect(`{"10":"ten"}`, exitOK, plain, "hdel", "m", "9")
	expect("1 other node(s) saved it; 10.0.0.2:1: saved", exitOK, plain, "confirm", "m")
	expect("1 of 2 other node(s) saved it", exitUnconfirmed, with("2", time.Second), "confirm", "m")
	expect("", exitNotFound, plain, "confirm", "nothing")
	if _, code, err := printed(t, with("2", time.Second), "put", "k", "v"); code != exitUnconfirmed || err == nil {
		t.Errorf("an unconfirmed put: exit %d, %v", code, err)
	}
	if v, _ := a.Get("k"); v != "v" {
		t.Errorf("the write itself was taken back: %q", v)
	}

	file := filepath.Join(dir, "file")
	data := []byte{0, 255, 10, 13}
	os.WriteFile(file, data, 0o600)
	c := plain
	c.file = file
	expect("", exitOK, c, "put", "f")
	if v, _ := b.Get("f"); v != "" && !bytes.Equal([]byte(v), data) {
		t.Errorf("stored %q", v)
	}
	back := plain
	back.file = filepath.Join(dir, "back")
	expect("", exitOK, back, "get", "f")
	if got, _ := os.ReadFile(back.file); !bytes.Equal(got, data) {
		t.Errorf("read back %q", got)
	}
	if err := os.Truncate(file, pb.LargeFileBytes); err != nil {
		t.Fatal(err)
	}
	if _, code, err := printed(t, c, "put", "big"); code != exitError || !strings.Contains(err.Error(), "-large") {
		t.Errorf("a large file: exit %d, %v", code, err)
	}
	c.large = true
	expect("", exitOK, c, "put", "big")
}

func TestConfirmFlag(t *testing.T) {
	for _, bad := range []string{"0", "-1", "two"} {
		if _, err := parseConfirm(bad, 0); err == nil {
			t.Errorf("-confirm %s was accepted", bad)
		}
	}
	if _, err := parseConfirm("", -time.Second); err == nil {
		t.Error("a negative timeout was accepted")
	}
	if c, err := parseConfirm("", 0); c != nil || err != nil {
		t.Errorf("not asked for: %v, %v", c, err)
	}
	if c, err := parseConfirm("all", time.Second); err != nil || c.Copies != 0 || c.Timeout != time.Second {
		t.Errorf("all: %+v, %v", c, err)
	}
}

func TestListingAndChatInPages(t *testing.T) {
	c, _ := restoreSetup(t, 1)
	for _, k := range []string{"a/1", "a/2", "b/1"} {
		if _, err := c.Put(k, "v", client.PutOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	var got []string
	for after := ""; ; {
		p, err := c.Page("a/", "", after, 1)
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range p.Entries {
			got = append(got, e.Key)
		}
		if after = p.Next; after == "" {
			break
		}
	}
	if strings.Join(got, " ") != "a/1 a/2" {
		t.Errorf("pages: %q", got)
	}
	for _, text := range []string{"one", "two", "Two again"} {
		if err := c.Say(text); err != nil {
			t.Fatal(err)
		}
	}
	p, err := c.ChatPage("", "TWO", 1)
	if err != nil || len(p.Lines) != 1 || p.Lines[0].Text != "Two again" || p.Next == "" {
		t.Fatalf("%+v, %v", p, err)
	}
	if p, err = c.ChatPage(p.Next, "TWO", 5); err != nil || len(p.Lines) != 1 || p.Lines[0].Text != "two" {
		t.Fatalf("the page before: %+v, %v", p, err)
	}
}
