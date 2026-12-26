// Package localtls serves one of the instance's ports over TLS beside
// plain HTTP, on loopback names only (#3435).
//
// Some of Google's clients send a credential to an https URL and to no
// other: gcloud's git credential helper (`gcloud auth git-helper`, which
// Secure Source Manager's documentation configures) answers only
// protocol=https, and the go command puts a .netrc's or GOAUTH's
// credentials only on https requests. Every service API here wants a
// credential (#3413), so the Run port, which serves Secure Source
// Manager's git URLs and Artifact Registry's module proxy, speaks TLS too:
// a connection that begins with a TLS handshake is served as https, any
// other as before.
//
// The certificates are signed by a certificate authority of the instance's
// own, kept in its directory, its key 0600 and never printed. It is
// name-constrained to localhost, its subdomains and the loopback
// addresses, so a client told to trust it (git's http.sslCAInfo, Go's
// SSL_CERT_FILE) vouches for nothing off this machine. Nothing is added to
// any system's trust store.
package localtls

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// The files of the authority's directory. RootsFile holds the authority
// and the public roots, for a client that takes one file for every host it
// talks to (Go's SSL_CERT_FILE).
const (
	CAFile    = "ca.pem"
	RootsFile = "roots.pem"
	keyFile   = "ca-key.pem"
)

const (
	domain   = "localhost"
	leafLife = 90 * 24 * time.Hour
	// maxCerts bounds the certificates kept, one per name asked for.
	maxCerts = 256
)

// Authority signs certificates for loopback names.
type Authority struct {
	ca    *x509.Certificate
	key   *ecdsa.PrivateKey
	caPEM []byte
	now   func() time.Time

	mu    sync.Mutex
	certs map[string]*tls.Certificate
}

// Load reads the authority kept in dir, or makes it and keeps it there.
// roots makes RootsFile's content from the authority's certificate; nil
// writes none.
func Load(dir string, roots func(caPEM []byte) ([]byte, error)) (*Authority, error) {
	a := &Authority{now: time.Now, certs: map[string]*tls.Certificate{}}
	if err := a.read(dir); err != nil {
		if err := a.create(dir); err != nil {
			return nil, err
		}
	}
	if roots != nil {
		b, err := roots(a.caPEM)
		if err != nil {
			return nil, err
		}
		if err := os.WriteFile(filepath.Join(dir, RootsFile), b, 0o644); err != nil {
			return nil, err
		}
	}
	return a, nil
}

// CAPEM is the authority's certificate, PEM.
func (a *Authority) CAPEM() []byte { return a.caPEM }

// read loads the authority from dir; one that ends within 30 days is not
// kept.
func (a *Authority) read(dir string) error {
	cp, err := os.ReadFile(filepath.Join(dir, CAFile))
	if err != nil {
		return err
	}
	kp, err := os.ReadFile(filepath.Join(dir, keyFile))
	if err != nil {
		return err
	}
	cb, _ := pem.Decode(cp)
	kb, _ := pem.Decode(kp)
	if cb == nil || kb == nil {
		return errors.New("not PEM")
	}
	ca, err := x509.ParseCertificate(cb.Bytes)
	if err != nil {
		return err
	}
	k, err := x509.ParsePKCS8PrivateKey(kb.Bytes)
	if err != nil {
		return err
	}
	key, ok := k.(*ecdsa.PrivateKey)
	if !ok || !key.PublicKey.Equal(ca.PublicKey) || a.now().Add(30*24*time.Hour).After(ca.NotAfter) {
		return errors.New("not a usable authority")
	}
	a.ca, a.key, a.caPEM = ca, key, pem.EncodeToMemory(cb)
	return nil
}

func (a *Authority) create(dir string) error {
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return err
	}
	now := a.now()
	tmpl := &x509.Certificate{
		SerialNumber:                serial(),
		Subject:                     pkix.Name{Organization: []string{"CloudBurrow"}, CommonName: "CloudBurrow localhost CA"},
		NotBefore:                   now.Add(-time.Hour),
		NotAfter:                    now.Add(10 * 365 * 24 * time.Hour),
		IsCA:                        true,
		BasicConstraintsValid:       true,
		KeyUsage:                    x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		PermittedDNSDomainsCritical: true,
		PermittedDNSDomains:         []string{domain},
		PermittedIPRanges: []*net.IPNet{
			{IP: net.IPv4(127, 0, 0, 0).To4(), Mask: net.CIDRMask(8, 32)},
			{IP: net.IPv6loopback, Mask: net.CIDRMask(128, 128)}},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &k.PublicKey, k)
	if err != nil {
		return err
	}
	ca, err := x509.ParseCertificate(der)
	if err != nil {
		return err
	}
	kb, err := x509.MarshalPKCS8PrivateKey(k)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	caPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	if err := os.WriteFile(filepath.Join(dir, keyFile), pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: kb}), 0o600); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(dir, CAFile), caPEM, 0o644); err != nil {
		return err
	}
	a.ca, a.key, a.caPEM = ca, k, caPEM
	return nil
}

// Config is the TLS configuration of a port on loopback: a certificate for
// the loopback addresses and localhost, or for the subdomain of localhost
// a client names. It offers HTTP/1.1, which every client this is for
// speaks.
func (a *Authority) Config() *tls.Config {
	return &tls.Config{MinVersion: tls.VersionTLS12, NextProtos: []string{"http/1.1"},
		GetCertificate: func(h *tls.ClientHelloInfo) (*tls.Certificate, error) { return a.certFor(h.ServerName) }}
}

func (a *Authority) certFor(name string) (*tls.Certificate, error) {
	name = strings.ToLower(strings.TrimSuffix(name, "."))
	// A client that dials an address names nothing.
	if name == "" || net.ParseIP(name) != nil {
		name = domain
	}
	if name != domain && !strings.HasSuffix(name, "."+domain) {
		return nil, fmt.Errorf("%q is not a name of this machine's loopback", name)
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	now := a.now()
	if c := a.certs[name]; c != nil && now.Add(leafLife/3).Before(c.Leaf.NotAfter) {
		return c, nil
	}
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	tmpl := &x509.Certificate{
		SerialNumber: serial(),
		Subject:      pkix.Name{Organization: []string{"CloudBurrow"}},
		NotBefore:    now.Add(-time.Hour),
		NotAfter:     now.Add(leafLife),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		DNSNames:     []string{name},
	}
	if name == domain {
		tmpl.IPAddresses = []net.IP{net.IPv4(127, 0, 0, 1).To4(), net.IPv6loopback}
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, a.ca, &k.PublicKey, a.key)
	if err != nil {
		return nil, err
	}
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		return nil, err
	}
	c := &tls.Certificate{Certificate: [][]byte{der, a.ca.Raw}, PrivateKey: k, Leaf: leaf}
	if len(a.certs) >= maxCerts {
		a.certs = map[string]*tls.Certificate{}
	}
	a.certs[name] = c
	return c, nil
}

func serial() *big.Int {
	n, _ := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 120))
	return n
}
