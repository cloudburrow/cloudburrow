package workstations

import (
	"bufio"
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

// CA is the gateway's certificate authority: it signs each cluster's
// certificate for *.cluster-HASH.cloudworkstations.localhost, as Google's
// gateway serves a certificate for its cluster's domain. Clients trust it
// by its file (gcloud's core/custom_ca_certs_file, `cloudburrow env`'s
// CLOUDBURROW_WORKSTATIONS_CA_FILE); it is kept in the instance's
// directory, so a certificate a client trusted stays good across runs.
type CA struct {
	cert    *x509.Certificate
	key     *ecdsa.PrivateKey
	certPEM []byte
	// Path is the CA certificate's file.
	Path string

	mu     sync.Mutex
	leaves map[string]*tls.Certificate
}

// LoadCA reads the CA in dir, making it the first time.
func LoadCA(dir string) (*CA, error) {
	certPath := filepath.Join(dir, "workstations-ca.pem")
	keyPath := filepath.Join(dir, "workstations-ca-key.pem")
	if c, err := readCA(certPath, keyPath); err == nil {
		return c, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	serial, _ := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 120))
	tmpl := &x509.Certificate{SerialNumber: serial,
		Subject:   pkix.Name{CommonName: "CloudBurrow Cloud Workstations gateway CA", Organization: []string{"CloudBurrow"}},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().AddDate(10, 0, 0),
		KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageCRLSign, BasicConstraintsValid: true, IsCA: true,
		// It signs only the workstations' hosts.
		PermittedDNSDomainsCritical: true, PermittedDNSDomains: []string{HostDomain}}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		return nil, err
	}
	kder, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	if err := os.WriteFile(keyPath, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: kder}), 0o600); err != nil {
		return nil, err
	}
	if err := os.WriteFile(certPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o644); err != nil {
		return nil, err
	}
	return readCA(certPath, keyPath)
}

func readCA(certPath, keyPath string) (*CA, error) {
	cb, err := os.ReadFile(certPath)
	if err != nil {
		return nil, err
	}
	kb, err := os.ReadFile(keyPath)
	if err != nil {
		return nil, err
	}
	cblock, _ := pem.Decode(cb)
	kblock, _ := pem.Decode(kb)
	if cblock == nil || kblock == nil {
		return nil, fmt.Errorf("workstations: %s or %s is not PEM", certPath, keyPath)
	}
	cert, err := x509.ParseCertificate(cblock.Bytes)
	if err != nil {
		return nil, err
	}
	key, err := x509.ParseECPrivateKey(kblock.Bytes)
	if err != nil {
		return nil, err
	}
	return &CA{cert: cert, key: key, certPEM: cb, Path: certPath, leaves: map[string]*tls.Certificate{}}, nil
}

// PEM is the CA certificate.
func (c *CA) PEM() []byte { return c.certPEM }

// leaf is the certificate for a host's cluster domain: every host of a
// cluster (WORKSTATION and PORT-WORKSTATION) is one label under it.
func (c *CA) leaf(serverName string) (*tls.Certificate, error) {
	name := strings.ToLower(strings.TrimSuffix(serverName, "."))
	if !strings.HasSuffix(name, "."+HostDomain) {
		return nil, fmt.Errorf("no certificate for %q", serverName)
	}
	parts := strings.SplitN(name, ".", 2)
	if len(parts) != 2 || !strings.HasPrefix(parts[1], "cluster-") {
		return nil, fmt.Errorf("no certificate for %q", serverName)
	}
	domain := parts[1]
	c.mu.Lock()
	defer c.mu.Unlock()
	if l := c.leaves[domain]; l != nil && time.Until(l.Leaf.NotAfter) > 24*time.Hour {
		return l, nil
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	serial, _ := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 120))
	tmpl := &x509.Certificate{SerialNumber: serial, Subject: pkix.Name{CommonName: "*." + domain},
		DNSNames: []string{"*." + domain, domain}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().AddDate(0, 0, 90),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, c.cert, &key.PublicKey, c.key)
	if err != nil {
		return nil, err
	}
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		return nil, err
	}
	l := &tls.Certificate{Certificate: [][]byte{der, c.cert.Raw}, PrivateKey: key, Leaf: leaf}
	c.leaves[domain] = l
	return l, nil
}

// TLSConfig serves each cluster's certificate by the name the client asks
// for.
func (c *CA) TLSConfig() *tls.Config {
	return &tls.Config{MinVersion: tls.VersionTLS12, NextProtos: []string{"http/1.1"},
		GetCertificate: func(h *tls.ClientHelloInfo) (*tls.Certificate, error) { return c.leaf(h.ServerName) }}
}

// Split shares one port between the API and the gateway: a connection
// that opens with a TLS handshake is the gateway's (the API is plaintext,
// as every CloudBurrow API port is), served TLS with cfg; a plaintext
// HTTP/1 connection whose Host is a workstation's host (under HostDomain)
// is the gateway's too; any other (gRPC's HTTP/2 preface, the JSON API's
// requests) is the API's. Closing either listener closes ln.
func Split(ln net.Listener, cfg *tls.Config) (api, gateway net.Listener) {
	s := &splitter{ln: ln, cfg: cfg, api: make(chan net.Conn), gw: make(chan net.Conn), done: make(chan struct{})}
	go s.run()
	return &splitListener{s: s, ch: s.api}, &splitListener{s: s, ch: s.gw}
}

type splitter struct {
	ln      net.Listener
	cfg     *tls.Config
	api, gw chan net.Conn
	done    chan struct{}
	once    sync.Once
	err     error
}

// peekLimit bounds the request head read to find its Host.
const peekLimit = 16 * 1024

func (s *splitter) run() {
	for {
		c, err := s.ln.Accept()
		if err != nil {
			s.err = err
			s.once.Do(func() { close(s.done) })
			return
		}
		go s.route(c)
	}
}

func (s *splitter) route(c net.Conn) {
	_ = c.SetReadDeadline(time.Now().Add(30 * time.Second))
	br := bufio.NewReaderSize(c, peekLimit)
	first, err := br.Peek(1)
	if err != nil {
		_ = c.Close()
		return
	}
	var out net.Conn = &peekedConn{Conn: c, r: br}
	to := s.api
	if first[0] == 0x16 {
		out, to = tls.Server(out, s.cfg), s.gw
	} else if gatewayHost(br) {
		to = s.gw
	}
	_ = c.SetReadDeadline(time.Time{})
	select {
	case to <- out:
	case <-s.done:
		_ = c.Close()
	}
}

// gatewayHost reads ahead to the end of an HTTP/1 request's head, and
// reports whether its Host is a workstation's. gRPC's HTTP/2 preface, or
// a head with no Host, is the API's.
func gatewayHost(br *bufio.Reader) bool {
	for {
		// What has arrived; more only when the head is not all there.
		b, _ := br.Peek(br.Buffered())
		head := string(b)
		if strings.HasPrefix(head, "PRI ") {
			return false
		}
		if end := strings.Index(head, "\r\n\r\n"); end >= 0 {
			for _, line := range strings.Split(head[:end], "\r\n")[1:] {
				k, v, ok := strings.Cut(line, ":")
				if ok && strings.EqualFold(strings.TrimSpace(k), "host") {
					h := strings.ToLower(strings.TrimSpace(v))
					if i := strings.LastIndex(h, ":"); i >= 0 {
						h = h[:i]
					}
					return strings.HasSuffix(strings.TrimSuffix(h, "."), "."+HostDomain)
				}
			}
			return false
		}
		if len(b) >= peekLimit {
			return false
		}
		if _, err := br.Peek(len(b) + 1); err != nil {
			return false
		}
	}
}

type splitListener struct {
	s  *splitter
	ch chan net.Conn
}

func (l *splitListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.ch:
		return c, nil
	case <-l.s.done:
		if l.s.err != nil {
			return nil, l.s.err
		}
		return nil, net.ErrClosed
	}
}

func (l *splitListener) Close() error {
	err := l.s.ln.Close()
	l.s.once.Do(func() { close(l.s.done) })
	return err
}

func (l *splitListener) Addr() net.Addr { return l.s.ln.Addr() }

type peekedConn struct {
	net.Conn
	r *bufio.Reader
}

func (c *peekedConn) Read(p []byte) (int, error) { return c.r.Read(p) }

// CloseWrite half-closes a TCP connection, for the tunnel.
func (c *peekedConn) CloseWrite() error {
	if tc, ok := c.Conn.(interface{ CloseWrite() error }); ok {
		return tc.CloseWrite()
	}
	return nil
}
