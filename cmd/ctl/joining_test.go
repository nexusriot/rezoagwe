package main

import (
	"strings"
	"testing"
	"time"

	"github.com/nexusriot/rezoagwe/pkg/client"
	"github.com/nexusriot/rezoagwe/pkg/discovery/httpapi"
	"github.com/nexusriot/rezoagwe/pkg/discovery/node"
	"github.com/nexusriot/rezoagwe/pkg/members"
	pb "github.com/nexusriot/rezoagwe/pkg/proto"
	"github.com/nexusriot/rezoagwe/pkg/transport"
)

func TestInviteAndChangeKeyFromTheCommandLine(t *testing.T) {
	n, err := node.New(node.Config{
		NodeAddr: "10.0.0.1:1", Transport: transport.NewMemNet(1).Node("10.0.0.1:1"), Admins: []string{members.Self},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	n.Start()
	t.Cleanup(n.Stop)
	who := strings.Repeat("ab", 16)
	if _, err := n.SetMember(who, pb.RoleWriter); err != nil {
		t.Fatal(err)
	}
	srv, err := httpapi.Serve(httpapi.Config{Addr: "127.0.0.1:0"}, n)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { srv.Close() })
	c := command{client: client.New(client.Config{BaseURL: srv.URL()})}

	if out, _, err := printed(t, c, "invites"); err != nil || !strings.Contains(out, "no invitations") {
		t.Errorf("%q %v", out, err)
	}
	r := c
	r.readOnly, r.valid, r.address = true, time.Hour, "192.0.2.7:1, 192.0.2.8:1"
	out, _, err := printed(t, r, "invite")
	if err != nil {
		t.Fatal(err)
	}
	// Nothing but the code, for a script to take.
	v, err := pb.ParseInvitation(strings.TrimSuffix(out, "\n"))
	if err != nil || len(v.Addrs) < 2 || v.Addrs[1] != "192.0.2.8:1" || time.Until(time.Unix(v.Expires, 0)) > time.Hour {
		t.Errorf("%q %+v %v", out, v, err)
	}
	out, _, _ = printed(t, c, "invites")
	id, _, _ := strings.Cut(out, " ")
	if !strings.Contains(out, "reader") || !strings.Contains(out, "open until") {
		t.Errorf("%q", out)
	}
	if _, code, err := printed(t, c, "uninvite", id); code != exitOK || err != nil {
		t.Error(err)
	}
	r.rendezvous = true
	if _, _, err := printed(t, r, "invite"); err == nil {
		t.Error("read-only and a rendezvous at once")
	}
	if out, _, _ := printed(t, c, "key"); !strings.Contains(out, "never changed") {
		t.Errorf("%q", out)
	}
	if out, _, err := printed(t, c, "change-key"); err != nil || !strings.Contains(out, "change 1") || !strings.Contains(out, "not here") {
		t.Errorf("%q %v", out, err)
	}
	c.changeKey = true
	if out, _, err := printed(t, c, "remove", who); err != nil || !strings.Contains(out, "key was changed too") {
		t.Errorf("%q %v", out, err)
	}
	if out, _, _ := printed(t, c, "key"); !strings.Contains(out, "change 2") || !strings.Contains(out, "every member has it") {
		t.Errorf("%q", out)
	}
}
