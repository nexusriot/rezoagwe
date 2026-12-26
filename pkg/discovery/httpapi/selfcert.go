package httpapi

import (
	"bytes"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net"
	"os"
	"sync"
	"time"

	"github.com/nexusriot/rezoagwe/pkg/vault"
)

// TLSAuto as Config.TLSCert has the gateway make a certificate of its own. Nobody
// vouches for such a one, so a browser warns, and a person compares the fingerprint
// it shows with the one this node printed. After that the connection is as safe as
// with any other.
const TLSAuto = "auto"

const (
	certLife = 2 * 365 * 24 * time.Hour // longer ones are refused by some browsers
	// certRenew is how long before its end a certificate is replaced. The key stays,
	// and with it what rezoagwectl -tls-pin goes by.
	certRenew = 30 * 24 * time.Hour
)

// ownCert is a certificate this node makes and renews.
type ownCert struct {
	path  string // "" keeps it in memory
	vault *vault.Vault
	hosts []string
	now   func() time.Time

	mu   sync.Mutex
	cert *tls.Certificate
}

func newOwnCert(path string, v *vault.Vault, hosts []string) (*ownCert, error) {
	c := &ownCert{path: path, vault: v, hosts: hosts, now: time.Now}
	if path != "" {
		data, err := os.ReadFile(path)
		if err == nil {
			plain, current, err := v.Open(vault.TLS, data)
			if err == nil {
				c.cert, err = parseCert(plain)
			}
			if err != nil {
				// Making another would have everybody who trusts this one warned.
				return nil, fmt.Errorf("%s: %w; without that file the node makes a new certificate", path, err)
			}
			if !current {
				if err := c.store(); err != nil {
					return nil, err
				}
			}
		} else if !os.IsNotExist(err) {
			return nil, err
		}
	}
	_, err := c.get(nil)
	return c, err
}

func parseCert(data []byte) (*tls.Certificate, error) {
	cert, err := tls.X509KeyPair(data, data)
	if err == nil && cert.Leaf == nil {
		cert.Leaf, err = x509.ParseCertificate(cert.Certificate[0])
	}
	return &cert, err
}

// get is tls.Config.GetCertificate.
func (c *ownCert) get(*tls.ClientHelloInfo) (*tls.Certificate, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.cert != nil && c.now().Before(c.cert.Leaf.NotAfter.Add(-certRenew)) {
		return c.cert, nil
	}
	fresh, err := c.make()
	if err != nil {
		if c.cert != nil {
			return c.cert, nil
		}
		return nil, err
	}
	old := c.cert
	c.cert = fresh
	if err := c.store(); err != nil && old == nil {
		return nil, err
	}
	return c.cert, nil
}

func (c *ownCert) make() (*tls.Certificate, error) {
	var key crypto.Signer
	if c.cert != nil {
		key, _ = c.cert.PrivateKey.(crypto.Signer)
	}
	if key == nil {
		k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			return nil, err
		}
		key = k
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 120))
	if err != nil {
		return nil, err
	}
	now := c.now()
	t := &x509.Certificate{
		SerialNumber: serial, Subject: pkix.Name{CommonName: "rezoagwe node"},
		NotBefore: now.Add(-time.Hour), NotAfter: now.Add(certLife),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
	}
	for _, h := range c.hosts {
		if ip := net.ParseIP(h); ip != nil {
			t.IPAddresses = append(t.IPAddresses, ip)
		} else if h != "" {
			t.DNSNames = append(t.DNSNames, h)
		}
	}
	der, err := x509.CreateCertificate(rand.Reader, t, t, key.Public(), key)
	if err != nil {
		return nil, err
	}
	leaf, err := x509.ParseCertificate(der)
	return &tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key, Leaf: leaf}, err
}

// store replaces the file, readable by its owner only.
func (c *ownCert) store() error {
	if c.path == "" {
		return nil
	}
	key, err := x509.MarshalPKCS8PrivateKey(c.cert.PrivateKey)
	if err != nil {
		return err
	}
	var out bytes.Buffer
	pem.Encode(&out, &pem.Block{Type: "CERTIFICATE", Bytes: c.cert.Certificate[0]})
	pem.Encode(&out, &pem.Block{Type: "PRIVATE KEY", Bytes: key})
	f, err := os.OpenFile(c.path+".tmp", os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	_, err = f.Write(c.vault.Seal(vault.TLS, out.Bytes()))
	if err = errors.Join(err, f.Sync(), f.Close()); err != nil {
		return err
	}
	return os.Rename(c.path+".tmp", c.path)
}

// fingerprints name the certificate the way a browser shows it, and its key, which
// outlives it, the way rezoagwectl -tls-pin takes it.
func (c *ownCert) fingerprints() (cert, pin string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return colons(sha256.Sum256(c.cert.Leaf.Raw)), pinOf(c.cert.Leaf)
}

func colons(sum [sha256.Size]byte) string {
	out := make([]byte, 0, 3*len(sum))
	for i, b := range sum {
		if i > 0 {
			out = append(out, ':')
		}
		out = fmt.Appendf(out, "%02X", b)
	}
	return string(out)
}

// pinOf is the SHA-256 of a certificate's public key, in hex.
func pinOf(c *x509.Certificate) string {
	sum := sha256.Sum256(c.RawSubjectPublicKeyInfo)
	return hex.EncodeToString(sum[:])
}

// certHosts are the names and addresses a node is likely reached by.
func certHosts(advertise string) []string {
	hosts := []string{"localhost", "127.0.0.1", "::1"}
	add := func(h string) {
		for _, have := range hosts {
			if have == h {
				return
			}
		}
		hosts = append(hosts, h)
	}
	if name, err := os.Hostname(); err == nil && name != "" {
		add(name)
	}
	if h, _, err := net.SplitHostPort(advertise); err == nil && h != "" {
		add(h)
	}
	addrs, _ := net.InterfaceAddrs()
	for _, a := range addrs {
		if ip, ok := a.(*net.IPNet); ok && ip.IP.IsGlobalUnicast() {
			add(ip.IP.String())
		}
	}
	return hosts
}
