package httpapi

import (
	"crypto/tls"
	"crypto/x509"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nexusriot/rezoagwe/pkg/discovery/node"
	"github.com/nexusriot/rezoagwe/pkg/members"
	"github.com/nexusriot/rezoagwe/pkg/transport"
	"github.com/nexusriot/rezoagwe/pkg/vault"
)

func TestRulesThroughTheGateway(t *testing.T) {
	_, url := memberGateway(t, members.Self)
	who := strings.Repeat("ab", 16)
	if body := bodyOf(t, do(t, "GET", url+"/rules", "", nil)); strings.TrimSpace(body) != "[]" {
		t.Errorf("no rules: %s", body)
	}
	for _, c := range []struct {
		body string
		code int
		want string
	}{
		{`{"prefix":"config/","writers":["` + who + `"]}`, 200, `"adopted":0`},
		{`{"prefix":"config/","writers":[]}`, 200, `"writers":[]`},
		{`{"prefix":"","writers":["*"]}`, 200, `"*"`},
		{`{"prefix":"x","writers":["123456"]}`, 404, "no such member"},
		{`{"prefix":"x","writers":["*","` + who + `"]}`, 400, ""},
		// Left out, these would shut out more people than anybody meant to.
		{`{"prefix":"x"}`, 400, "writers or off"},
		{`{"writers":[]}`, 400, "prefix"},
		{`{"prefix":"x","writers":[],"off":true}`, 400, "writers or off"},
		{`{"prefix":"x","off":true}`, 400, "none"},
		{`nonsense`, 400, "malformed"},
		{`{"prefix":"","off":true}`, 200, `"off":true`},
	} {
		resp := do(t, "POST", url+"/rules", c.body, nil)
		if body := bodyOf(t, resp); resp.StatusCode != c.code || !strings.Contains(body, c.want) {
			t.Errorf("%s: %d %s", c.body, resp.StatusCode, body)
		}
	}
	for _, path := range []string{"/rules", "/members"} {
		if body := bodyOf(t, do(t, "GET", url+path, "", nil)); strings.Count(body, `"prefix"`) != 1 {
			t.Errorf("%s: %s", path, body)
		}
	}
	_, other := memberGateway(t, who)
	if resp := do(t, "POST", other+"/rules", `{"prefix":"x","writers":[]}`, nil); resp.StatusCode != http.StatusForbidden {
		t.Errorf("not an administrator: %d", resp.StatusCode)
	}
}

func tlsGateway(t *testing.T, cfg Config) *Server {
	t.Helper()
	n, err := node.New(node.Config{NodeAddr: "10.0.0.1:1", Transport: transport.NewMemNet(1).Node("10.0.0.1:1")}, nil)
	if err != nil {
		t.Fatal(err)
	}
	n.Start()
	t.Cleanup(n.Stop)
	cfg.Addr, cfg.TLSCert = "127.0.0.1:0", TLSAuto
	s, err := Serve(cfg, n)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func TestTheGatewayMakesACertificate(t *testing.T) {
	path := filepath.Join(t.TempDir(), "n.json.tls")
	v := vault.New("storage")
	s := tlsGateway(t, Config{TLSFile: path, Vault: v})
	if !strings.HasPrefix(s.URL(), "https://") {
		t.Fatal(s.URL())
	}
	conn, err := tls.Dial("tcp", s.Addr(), &tls.Config{InsecureSkipVerify: true})
	if err != nil {
		t.Fatal(err)
	}
	leaf := conn.ConnectionState().PeerCertificates[0]
	conn.Close()
	shown, pin := s.Certificate()
	if len(shown) != 95 || pinOf(leaf) != pin {
		t.Errorf("shown %s, pin %s", shown, pin)
	}
	// Whoever decides to trust it can.
	roots := x509.NewCertPool()
	roots.AddCert(leaf)
	for _, name := range []string{"localhost", "127.0.0.1", "10.0.0.1"} {
		if _, err := leaf.Verify(x509.VerifyOptions{Roots: roots, DNSName: name}); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("%v, %v", info, err)
	}
	if data, _ := os.ReadFile(path); strings.Contains(string(data), "PRIVATE KEY") {
		t.Error("the key is stored in the clear although the node encrypts what it stores")
	}
	// The same one after a restart, or everybody would be asked again.
	if again, _ := tlsGateway(t, Config{TLSFile: path, Vault: v}).Certificate(); again != shown {
		t.Error("another certificate after a restart")
	}
	if _, err := newOwnCert(path, nil, nil); err == nil {
		t.Error("replaced a certificate it could not read")
	}
}

func TestACertificateIsRenewedInTime(t *testing.T) {
	path := filepath.Join(t.TempDir(), "tls")
	c, err := newOwnCert(path, nil, []string{"localhost"})
	if err != nil {
		t.Fatal(err)
	}
	first, pin := c.fingerprints()
	now := time.Now().Add(certLife - certRenew - time.Hour)
	c.now = func() time.Time { return now }
	c.get(nil)
	if shown, _ := c.fingerprints(); shown != first {
		t.Error("renewed too early")
	}
	now = now.Add(2 * time.Hour)
	c.get(nil)
	shown, again := c.fingerprints()
	if shown == first || again != pin {
		t.Errorf("not renewed under the same key: %s, %s", shown, again)
	}
	if !c.cert.Leaf.NotAfter.After(now.Add(certLife - time.Hour)) {
		t.Error("the new one ends too early")
	}
	stored, err := newOwnCert(path, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if kept, _ := stored.fingerprints(); kept != shown {
		t.Error("the new one was not stored")
	}
}
