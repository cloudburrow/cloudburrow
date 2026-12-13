// Package googlerelay is the instance cluster's shared Google API relay
// (#2689): the address the cluster's DNS answers every *.googleapis.com
// name with (internal/cluster, GoogleAPIsRule), so that a pod whose
// client dials one of Google's API names, whatever its settings, never
// reaches Google. Before, only the names some workload's host aliases
// listed (Managed Kafka Connect's relay, Cloud Trace's, AlloyDB Omni's)
// stayed on the machine; any other name went through the node's resolver
// and, on a user's machine, which has no egress block, to Google.
//
// The relay answers TLS for any name under googleapis.com, with a
// certificate made for that name (SNI) and signed by its CA, which is
// name-constrained to googleapis.com and kept in the instance's
// directory. Then, per name, as the Beam relay's googleHosts map and
// internal/egress route an outbound dispatcher's URL:
//
//   - a name whose API this instance serves (egress.API: the host's first
//     label, a regional prefix dropped, www.googleapis.com's /storage/
//     paths) is handed to that API's local port: HTTP/2 (gRPC) as it is,
//     to the port's plaintext HTTP/2, and HTTP/1.1 proxied with the
//     port's own address as Host, as CloudBurrow's listeners accept only
//     their own names (hostguard);
//   - every other name is answered only to refuse it: PERMISSION_DENIED,
//     as a gRPC status or Google's JSON error, never relayed.
//
// A pod that does not trust the CA fails its handshake instead: either
// way nothing is dialled out. Nothing here dials anything but a local
// API's loopback port.
package googlerelay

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
	"io"
	"log"
	"math/big"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/net/http2"

	"github.com/cloudburrow/cloudburrow/internal/egress"
	"github.com/cloudburrow/cloudburrow/internal/portrange"
)

// Domain is the domain whose every name the relay answers.
const Domain = "googleapis.com"

// Where the relay's CA is kept, in its directory.
const (
	CAFile    = "ca.pem"
	caKeyFile = "ca-key.pem"
)

// Relay is a running relay.
type Relay struct {
	served egress.LocalAPIs
	logf   func(format string, args ...any)
	ln     net.Listener
	srv    *http.Server
	h1     *connListener
	ca     *x509.Certificate
	caKey  *ecdsa.PrivateKey
	caPEM  []byte
	wg     sync.WaitGroup

	mu    sync.Mutex
	certs map[string]*tls.Certificate
	// refused counts the requests refused, by name.
	refused map[string]int
}

// Serve starts the relay on addr (port 0 takes one of the instance's
// range). served maps an API to its local "http://host:port" ("" when not
// served; nil serves nothing); the CA is read from dir, or made and kept
// there. logf, when set, logs each refusal.
func Serve(addr, dir string, served egress.LocalAPIs, logf func(string, ...any)) (*Relay, error) {
	ca, key, caPEM, err := loadCA(dir, time.Now())
	if err != nil {
		return nil, fmt.Errorf("the Google API relay's CA: %w", err)
	}
	ln, err := portrange.Listen("tcp", addr)
	if err != nil {
		return nil, err
	}
	r := &Relay{served: served, logf: logf, ln: ln, ca: ca, caKey: key, caPEM: caPEM,
		certs: map[string]*tls.Certificate{}, refused: map[string]int{}}
	r.srv = &http.Server{Handler: http.HandlerFunc(r.proxy), ReadHeaderTimeout: 30 * time.Second,
		// HTTP/2 is carried raw or refused (serve), never served here.
		TLSNextProto: map[string]func(*http.Server, *tls.Conn, http.Handler){},
		ErrorLog:     log.New(io.Discard, "", 0)}
	r.h1 = &connListener{ch: make(chan net.Conn), addr: ln.Addr(), done: make(chan struct{})}
	go func() { _ = r.srv.Serve(r.h1) }()
	r.wg.Add(1)
	go func() {
		defer r.wg.Done()
		r.serve()
	}()
	return r, nil
}

// Addr is the relay's bound address, "" for a nil relay.
func (r *Relay) Addr() string {
	if r == nil {
		return ""
	}
	return r.ln.Addr().String()
}

// CAPEM is the CA certificate a pod may be given to trust, PEM.
func (r *Relay) CAPEM() []byte {
	if r == nil {
		return nil
	}
	return r.caPEM
}

// Refused is how many requests for name the relay has refused.
func (r *Relay) Refused(name string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.refused[normalize(name)]
}

// Close stops the relay.
func (r *Relay) Close() error {
	if r == nil {
		return nil
	}
	err := r.ln.Close()
	_ = r.h1.Close()
	_ = r.srv.Close()
	r.wg.Wait()
	return err
}

func normalize(host string) string {
	return strings.ToLower(strings.TrimSuffix(host, "."))
}

// IsName is whether host is a name the relay answers: one under
// googleapis.com, a DNS name (letters, digits and hyphens).
func IsName(host string) bool {
	h := normalize(host)
	rest, ok := strings.CutSuffix(h, "."+Domain)
	if !ok || rest == "" {
		return false
	}
	for _, l := range strings.Split(rest, ".") {
		if l == "" || len(l) > 63 {
			return false
		}
		for _, c := range l {
			if (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '-' {
				return false
			}
		}
	}
	return true
}

// Backend is the local address ("host:port") a request for host and path
// is handed to, or "" when the instance does not serve it.
func (r *Relay) Backend(host, path string) string {
	if r.served == nil || !IsName(host) {
		return ""
	}
	api, ok := egress.API(host, path, r.served)
	if !ok {
		return ""
	}
	base := r.served(api)
	if base == "" {
		return ""
	}
	u, err := url.Parse(base)
	if err != nil || u.Host == "" {
		return ""
	}
	return dialable(u.Host)
}

// h2Backend is the address an HTTP/2 connection for name is carried to as
// it is, "" to refuse it: www.googleapis.com's service is its path's, so
// its HTTP/2 is never carried whole.
func (r *Relay) h2Backend(name string) string {
	if strings.HasPrefix(normalize(name), "www.") {
		return ""
	}
	return r.Backend(name, "/")
}

// certFor is the relay's certificate for name, made once.
func (r *Relay) certFor(name string) (*tls.Certificate, error) {
	name = normalize(name)
	r.mu.Lock()
	defer r.mu.Unlock()
	if c := r.certs[name]; c != nil {
		return c, nil
	}
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	now := time.Now()
	tmpl := &x509.Certificate{
		SerialNumber: serial(),
		Subject:      pkix.Name{CommonName: name},
		DNSNames:     []string{name},
		NotBefore:    now.Add(-time.Hour),
		NotAfter:     now.Add(365 * 24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, r.ca, &k.PublicKey, r.caKey)
	if err != nil {
		return nil, err
	}
	c := &tls.Certificate{Certificate: [][]byte{der, r.ca.Raw}, PrivateKey: k}
	r.certs[name] = c
	return c, nil
}

func (r *Relay) serve() {
	cfg := &tls.Config{MinVersion: tls.VersionTLS12,
		GetConfigForClient: func(hello *tls.ClientHelloInfo) (*tls.Config, error) {
			if !IsName(hello.ServerName) {
				return nil, fmt.Errorf("%q is not a name the Google API relay answers", hello.ServerName)
			}
			cert, err := r.certFor(hello.ServerName)
			if err != nil {
				return nil, err
			}
			c := &tls.Config{MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{*cert},
				NextProtos: []string{"h2", "http/1.1"}}
			if strings.HasPrefix(normalize(hello.ServerName), "www.") {
				c.NextProtos = []string{"http/1.1"}
			}
			return c, nil
		}}
	for {
		raw, err := r.ln.Accept()
		if err != nil {
			return
		}
		go func() {
			c := tls.Server(raw, cfg)
			_ = c.SetDeadline(time.Now().Add(30 * time.Second))
			if err := c.Handshake(); err != nil {
				_ = raw.Close()
				return
			}
			_ = c.SetDeadline(time.Time{})
			st := c.ConnectionState()
			if st.NegotiatedProtocol == "h2" {
				if addr := r.h2Backend(st.ServerName); addr != "" {
					pipe(c, addr)
					return
				}
				// Answered, to refuse it (a gRPC client's status).
				(&http2.Server{}).ServeConn(c, &http2.ServeConnOpts{Handler: http.HandlerFunc(r.refuse)})
				_ = c.Close()
				return
			}
			select {
			case r.h1.ch <- c:
			case <-r.h1.done:
				_ = c.Close()
			}
		}()
	}
}

// refuse answers a request the instance does not serve: PERMISSION_DENIED,
// as gRPC's status or Google's JSON error, never relayed.
func (r *Relay) refuse(w http.ResponseWriter, req *http.Request) {
	host := req.Host
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	host = normalize(host)
	r.mu.Lock()
	r.refused[host]++
	r.mu.Unlock()
	if r.logf != nil {
		r.logf("googleapis relay: refused %s%s (not served by this instance; never sent to Google)", host, req.URL.Path)
	}
	msg := "CloudBurrow does not serve " + host + " in this instance, and never sends a request to Google"
	if strings.HasPrefix(req.Header.Get("Content-Type"), "application/grpc") {
		w.Header().Set("Content-Type", "application/grpc")
		w.Header().Set("Trailer", "Grpc-Status, Grpc-Message")
		w.WriteHeader(http.StatusOK)
		w.Header().Set("Grpc-Status", "7")
		w.Header().Set("Grpc-Message", url.PathEscape(msg))
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=UTF-8")
	w.WriteHeader(http.StatusForbidden)
	_, _ = io.WriteString(w, `{"error":{"code":403,"message":`+strconv.Quote(msg)+`,"status":"PERMISSION_DENIED"}}`)
}

// proxy relays an HTTP/1.1 request to its API's local port, or refuses it.
func (r *Relay) proxy(w http.ResponseWriter, req *http.Request) {
	host := req.Host
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	// The name asked must be the name the connection was made for.
	if req.TLS == nil || !strings.EqualFold(normalize(host), normalize(req.TLS.ServerName)) {
		http.Error(w, "the Google API relay answers a request only for the name its connection was made for", http.StatusMisdirectedRequest)
		return
	}
	// The relay serves a client library's calls, never a page's.
	if req.Header.Get("Origin") != "" {
		http.Error(w, "the Google API relay serves no browser request", http.StatusForbidden)
		return
	}
	addr := r.Backend(host, req.URL.Path)
	if addr == "" {
		r.refuse(w, req)
		return
	}
	(&httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.Out.URL.Scheme, pr.Out.URL.Host, pr.Out.Host = "http", addr, addr
		},
		// The API names its own address in the URLs it answers with (a
		// resumable upload's Location): the pod comes back through
		// Google's name, which is the relay.
		ModifyResponse: func(resp *http.Response) error {
			if loc := resp.Header.Get("Location"); loc != "" {
				if u, err := url.Parse(loc); err == nil && u.Host == addr {
					u.Scheme, u.Host = "https", req.Host
					resp.Header.Set("Location", u.String())
				}
			}
			return nil
		},
		Transport:     &http.Transport{Proxy: nil, MaxIdleConnsPerHost: 8, IdleConnTimeout: time.Minute},
		ErrorLog:      log.New(io.Discard, "", 0),
		FlushInterval: -1,
	}).ServeHTTP(w, req)
}

// pipe carries an HTTP/2 connection to addr as it is: the port speaks
// prior-knowledge HTTP/2 without TLS (h2c), which is what is left once
// the relay has taken the TLS off.
func pipe(c net.Conn, addr string) {
	defer c.Close()
	up, err := net.DialTimeout("tcp", addr, 10*time.Second)
	if err != nil {
		return
	}
	defer up.Close()
	done := make(chan struct{}, 2)
	go func() { _, _ = io.Copy(up, c); done <- struct{}{} }()
	go func() { _, _ = io.Copy(c, up); done <- struct{}{} }()
	<-done
}

// dialable is addr with an unspecified host (a bind to every interface)
// as loopback.
func dialable(addr string) string {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return addr
	}
	if ip := net.ParseIP(host); host == "" || (ip != nil && ip.IsUnspecified()) {
		host = "127.0.0.1"
	}
	return net.JoinHostPort(host, port)
}

// connListener hands the HTTP/1.1 connections to the HTTP server.
type connListener struct {
	ch   chan net.Conn
	addr net.Addr
	done chan struct{}
	once sync.Once
}

func (l *connListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.ch:
		return c, nil
	case <-l.done:
		return nil, net.ErrClosed
	}
}
func (l *connListener) Close() error   { l.once.Do(func() { close(l.done) }); return nil }
func (l *connListener) Addr() net.Addr { return l.addr }

// loadCA reads the CA from dir, or makes it (and keeps it there when dir
// is set): ECDSA P-256, ten years, name-constrained to googleapis.com, so
// trusting it vouches for nothing else.
func loadCA(dir string, now time.Time) (*x509.Certificate, *ecdsa.PrivateKey, []byte, error) {
	if dir != "" {
		cp, err1 := os.ReadFile(filepath.Join(dir, CAFile))
		kp, err2 := os.ReadFile(filepath.Join(dir, caKeyFile))
		if err1 == nil && err2 == nil {
			cb, _ := pem.Decode(cp)
			kb, _ := pem.Decode(kp)
			if cb == nil || kb == nil {
				return nil, nil, nil, fmt.Errorf("%s or %s in %s holds no PEM (delete both to make a new CA)", CAFile, caKeyFile, dir)
			}
			ca, err := x509.ParseCertificate(cb.Bytes)
			if err != nil {
				return nil, nil, nil, err
			}
			k, err := x509.ParsePKCS8PrivateKey(kb.Bytes)
			if err != nil {
				return nil, nil, nil, err
			}
			ek, ok := k.(*ecdsa.PrivateKey)
			if !ok {
				return nil, nil, nil, errors.New(caKeyFile + " is not an ECDSA key")
			}
			return ca, ek, cp, nil
		}
	}
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, nil, nil, err
	}
	tmpl := &x509.Certificate{
		SerialNumber:                serial(),
		Subject:                     pkix.Name{Organization: []string{"CloudBurrow"}, CommonName: "CloudBurrow Google API relay CA"},
		NotBefore:                   now.Add(-time.Hour),
		NotAfter:                    now.Add(10 * 365 * 24 * time.Hour),
		IsCA:                        true,
		BasicConstraintsValid:       true,
		KeyUsage:                    x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		PermittedDNSDomainsCritical: true,
		PermittedDNSDomains:         []string{Domain},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &k.PublicKey, k)
	if err != nil {
		return nil, nil, nil, err
	}
	ca, err := x509.ParseCertificate(der)
	if err != nil {
		return nil, nil, nil, err
	}
	caPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	if dir == "" {
		return ca, k, caPEM, nil
	}
	kb, err := x509.MarshalPKCS8PrivateKey(k)
	if err != nil {
		return nil, nil, nil, err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, nil, nil, err
	}
	if err := os.WriteFile(filepath.Join(dir, caKeyFile), pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: kb}), 0o600); err != nil {
		return nil, nil, nil, err
	}
	if err := os.WriteFile(filepath.Join(dir, CAFile), caPEM, 0o644); err != nil {
		return nil, nil, nil, err
	}
	return ca, k, caPEM, nil
}

func serial() *big.Int {
	n, _ := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 120))
	return n
}
