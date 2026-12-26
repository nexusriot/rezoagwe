package main

import (
	"errors"
	"strings"
	"testing"

	"github.com/nexusriot/rezoagwe/pkg/client"
	"github.com/nexusriot/rezoagwe/pkg/discovery/httpapi"
	"github.com/nexusriot/rezoagwe/pkg/discovery/node"
	"github.com/nexusriot/rezoagwe/pkg/members"
	pb "github.com/nexusriot/rezoagwe/pkg/proto"
	"github.com/nexusriot/rezoagwe/pkg/transport"
)

func TestRulesAndAPinnedCertificate(t *testing.T) {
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
	srv, err := httpapi.Serve(httpapi.Config{Addr: "127.0.0.1:0", TLSCert: httpapi.TLSAuto}, n)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { srv.Close() })
	cert, pin := srv.Certificate()
	with := func(url, pin string) command {
		return command{client: client.New(client.Config{BaseURL: url, TLSPin: pin})}
	}

	c := with(srv.URL(), pin)
	for _, step := range []struct {
		line string
		want string
		code int
	}{
		{"rules", "no write rules", exitOK},
		{"rule config/ abababab", `"config/": rule set`, exitOK},
		{"rule  anyone", "", exitError},
		{"rules", who, exitOK},
		{"rule config/ admins", "rule set", exitOK},
		{"rules", "admins", exitOK},
		{"rule config/ off", "no rule any more", exitOK},
		{"rule config/ off", "", exitError},
		{"rule config/", "", exitError},
		{"private", "nothing is private", exitOK},
		{"private s/ admins", `"s/" is private: 0 value(s) encrypted`, exitOK},
		{"private", "readable here", exitOK},
		{"put s/a swordfish", "", exitOK},
		{"get s/a", "swordfish", exitOK},
		{"ls s/", "swordfish", exitOK},
		{"private s/ abababab", "", exitError}, // never heard
		{"private s/", "", exitError},
		{"private s/ off", "1 value(s) decrypted", exitOK},
		{"hooks", "[]", exitOK},
	} {
		words := strings.Fields(step.line)
		out, code, err := printed(t, c, words[0], words[1:]...)
		if code != step.code || !strings.Contains(out, step.want) {
			t.Errorf("%s: %d %q %v", step.line, code, out, err)
		}
	}

	if _, _, err := printed(t, with(srv.URL(), strings.ToUpper(strings.Repeat("0a", 32))), "rules"); !errors.Is(err, client.ErrPin) {
		t.Errorf("another key: %v", err)
	}
	if _, _, err := printed(t, with(srv.URL(), cert), "rules"); !errors.Is(err, client.ErrPin) {
		t.Errorf("the certificate's own fingerprint is no pin: %v", err)
	}
	if _, _, err := printed(t, with(srv.URL(), ""), "rules"); err == nil {
		t.Error("trusted without a pin")
	}
	if _, _, err := printed(t, with(strings.Replace(srv.URL(), "https", "http", 1), pin), "rules"); err == nil || !strings.Contains(err.Error(), "https://") {
		t.Errorf("a pin without TLS: %v", err)
	}
}
