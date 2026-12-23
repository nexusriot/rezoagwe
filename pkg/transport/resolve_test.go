package transport

import (
	"errors"
	"net"
	"testing"
	"time"
)

func resolver(lookup func(string) (*net.UDPAddr, error)) *UDPTransport {
	return &UDPTransport{resolved: map[string]resolvedAddr{}, lookup: lookup, closed: make(chan struct{})}
}

func expire(t *UDPTransport, addr string) {
	e := t.resolved[addr]
	e.expires = time.Now().Add(-time.Second)
	t.resolved[addr] = e
}

// A seed behind dynamic DNS moves. Cached for good, it was sent to at the old
// address until this node restarted.
func TestAHostnameIsLookedUpAgain(t *testing.T) {
	current, fail, lookups := net.IPv4(10, 0, 0, 1), false, 0
	tr := resolver(func(string) (*net.UDPAddr, error) {
		lookups++
		if fail {
			return nil, errors.New("no such host")
		}
		return &net.UDPAddr{IP: current, Port: 1}, nil
	})
	want := func(ip net.IP, n int) {
		t.Helper()
		a, err := tr.resolve("seed.example:1")
		if err != nil || !a.IP.Equal(ip) || lookups != n {
			t.Fatalf("resolved %v (%v) after %d lookups, want %v after %d", a, err, lookups, ip, n)
		}
	}
	want(current, 1)
	want(current, 1) // cached
	old := current
	current = net.IPv4(10, 0, 0, 2)
	want(old, 1)
	expire(tr, "seed.example:1")
	want(current, 2)
	fail = true
	expire(tr, "seed.example:1")
	want(current, 3) // the last address that worked beats none
}

func TestALiteralAddressIsNeverLookedUpAgain(t *testing.T) {
	tr := resolver(func(a string) (*net.UDPAddr, error) { return net.ResolveUDPAddr("udp", a) })
	for _, addr := range []string{"10.0.0.1:1", ":1", "[::1]:1"} {
		if _, err := tr.resolve(addr); err != nil {
			t.Fatal(err)
		}
		if !tr.resolved[addr].expires.IsZero() {
			t.Errorf("%s was given an expiry", addr)
		}
	}
}

func TestASlowLookupDoesNotHoldUpOtherPeers(t *testing.T) {
	release := make(chan struct{})
	started := make(chan struct{})
	tr := resolver(func(a string) (*net.UDPAddr, error) {
		if a == "slow.example:1" {
			close(started)
			<-release
		}
		return &net.UDPAddr{IP: net.IPv4(10, 0, 0, 1), Port: 1}, nil
	})
	defer close(release)
	go tr.resolve("slow.example:1")
	<-started
	done := make(chan struct{})
	go func() { tr.resolve("10.0.0.2:1"); close(done) }()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("a send to one peer waited on another peer's DNS")
	}
}
