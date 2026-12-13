package trace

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
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/portrange"
)

// The Google-name relay (#2620): how a pod whose exporter dials Cloud
// Trace at Google's own name, with no endpoint setting to change it,
// reaches this instance's Cloud Trace instead, as on Google Cloud the same
// exporter reaches Google's.
//
// The pod is Cloud Run's Cloud Storage FUSE mounter (run/gcsfuse.go):
// gcsfuse sets up its OpenTelemetry trace exporter at every start, whatever
// its sampling ratio, and Google's exporter
// (opentelemetry-operations-go/exporter/trace) dials
// cloudtrace.googleapis.com:443 as soon as it finds a project, which it
// does from the metadata server every pod of the cluster reaches (#2641).
// Such a pod resolves GoogleRelayNames to this relay (its host aliases)
// and trusts the relay's CA, and only that CA (SSL_CERT_FILE); the relay
// answers TLS with a certificate for the name, signed by the CA, and hands
// each request to the instance's Cloud Trace port:
//
//   - HTTP/2 (gRPC: the v1 and v2 APIs and OTLP/gRPC) is carried as it is
//     to the port's plaintext HTTP/2;
//   - HTTP/1.1 (the JSON APIs and OTLP/HTTP's POST /v1/traces) is proxied
//     with the port's own address as Host, as CloudBurrow's listeners
//     answer only to their own names (hostguard).
//
// The relay serves only those names: a pod that dials another of Google's
// through it fails its handshake, and nothing is ever forwarded off the
// machine. The CA is kept in the instance's directory, its key 0600 and
// never printed, so a pod made before a restart still trusts the relay
// after it; it is name-constrained to GoogleRelayNames, so trusting it
// vouches for nothing else.

// GoogleRelayNames are the names the relay answers for: Cloud Trace's API
// and the Telemetry API's, which ingests OTLP into Cloud Trace.
var GoogleRelayNames = []string{"cloudtrace.googleapis.com", "telemetry.googleapis.com"}

// Where the relay's CA is kept, in its directory.
const (
	RelayCAFile    = "ca.pem"
	relayCAKeyFile = "ca-key.pem"
)

// GoogleRelay is a running relay.
type GoogleRelay struct {
	backend string
	ln      net.Listener
	srv     *http.Server
	h1      *connListener
	caPEM   []byte
	cert    *tls.Certificate
	wg      sync.WaitGroup
}

// ServeGoogleRelay starts the relay on addr (port 0 takes one of the
// instance's range), handing requests to backend, the Cloud Trace port's
// address; the CA is read from dir, or made and kept there.
func ServeGoogleRelay(addr, dir, backend string) (*GoogleRelay, error) {
	if backend == "" {
		return nil, errors.New("the Cloud Trace relay has no Cloud Trace port to hand requests to")
	}
	now := time.Now()
	ca, key, caPEM, err := relayCA(dir, now)
	if err != nil {
		return nil, fmt.Errorf("the Cloud Trace relay's CA: %w", err)
	}
	cert, err := relayCert(ca, key, now)
	if err != nil {
		return nil, err
	}
	ln, err := portrange.Listen("tcp", addr)
	if err != nil {
		return nil, err
	}
	r := &GoogleRelay{backend: dialable(backend), ln: ln, caPEM: caPEM, cert: cert}
	target := &url.URL{Scheme: "http", Host: r.backend}
	proxy := &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(target)
			pr.Out.Host = r.backend
		},
		Transport: &http.Transport{Proxy: nil, MaxIdleConnsPerHost: 8, IdleConnTimeout: time.Minute},
		ErrorLog:  log.New(io.Discard, "", 0),
	}
	r.srv = &http.Server{Handler: relayGuard(proxy), ReadHeaderTimeout: 30 * time.Second,
		// HTTP/2 is carried raw (pipe), never served here.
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

// Addr is the relay's bound address.
func (r *GoogleRelay) Addr() string {
	if r == nil {
		return ""
	}
	return r.ln.Addr().String()
}

// CAPEM is the CA certificate a pod is given to trust, PEM.
func (r *GoogleRelay) CAPEM() []byte {
	if r == nil {
		return nil
	}
	return r.caPEM
}

// Close stops the relay.
func (r *GoogleRelay) Close() error {
	if r == nil {
		return nil
	}
	err := r.ln.Close()
	_ = r.h1.Close()
	_ = r.srv.Close()
	r.wg.Wait()
	return err
}

// relayGuard refuses a request whose Host is not one of the relay's names
// (421, as hostguard does) and one a browser sent (any Origin): the relay
// serves an exporter's calls, never a page's.
func relayGuard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		host := req.Host
		if h, _, err := net.SplitHostPort(host); err == nil {
			host = h
		}
		if !relayName(host) || req.TLS == nil || !strings.EqualFold(host, req.TLS.ServerName) {
			http.Error(w, "the Cloud Trace relay answers only to "+strings.Join(GoogleRelayNames, " and "), http.StatusMisdirectedRequest)
			return
		}
		if req.Header.Get("Origin") != "" {
			http.Error(w, "the Cloud Trace relay serves no browser request", http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, req)
	})
}

func relayName(host string) bool {
	return slices.Contains(GoogleRelayNames, strings.ToLower(strings.TrimSuffix(host, ".")))
}

func (r *GoogleRelay) serve() {
	cfg := &tls.Config{MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{*r.cert},
		NextProtos: []string{"h2", "http/1.1"},
		GetConfigForClient: func(hello *tls.ClientHelloInfo) (*tls.Config, error) {
			if !relayName(hello.ServerName) {
				return nil, fmt.Errorf("%q is not a name the Cloud Trace relay serves", hello.ServerName)
			}
			return nil, nil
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
			if c.ConnectionState().NegotiatedProtocol == "h2" {
				r.pipe(c)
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

// pipe carries an HTTP/2 connection to the Cloud Trace port as it is: the
// port speaks prior-knowledge HTTP/2 without TLS (h2c), which is what is
// left once the relay has taken the TLS off.
func (r *GoogleRelay) pipe(c net.Conn) {
	defer c.Close()
	up, err := net.DialTimeout("tcp", r.backend, 10*time.Second)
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
// as loopback, which the relay dials.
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

// relayCA reads the CA from dir, or makes it (and keeps it there when dir
// is set): ECDSA P-256, ten years, name-constrained to GoogleRelayNames.
func relayCA(dir string, now time.Time) (*x509.Certificate, *ecdsa.PrivateKey, []byte, error) {
	if dir != "" {
		cp, err1 := os.ReadFile(filepath.Join(dir, RelayCAFile))
		kp, err2 := os.ReadFile(filepath.Join(dir, relayCAKeyFile))
		if err1 == nil && err2 == nil {
			cb, _ := pem.Decode(cp)
			kb, _ := pem.Decode(kp)
			if cb == nil || kb == nil {
				return nil, nil, nil, fmt.Errorf("%s or %s in %s holds no PEM (delete both to make a new CA)", RelayCAFile, relayCAKeyFile, dir)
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
				return nil, nil, nil, fmt.Errorf("%s is not an ECDSA key", relayCAKeyFile)
			}
			return ca, ek, cp, nil
		}
	}
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, nil, nil, err
	}
	tmpl := &x509.Certificate{
		SerialNumber:                relaySerial(),
		Subject:                     pkix.Name{Organization: []string{"CloudBurrow"}, CommonName: "CloudBurrow Cloud Trace relay CA"},
		NotBefore:                   now.Add(-time.Hour),
		NotAfter:                    now.Add(10 * 365 * 24 * time.Hour),
		IsCA:                        true,
		BasicConstraintsValid:       true,
		KeyUsage:                    x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		PermittedDNSDomainsCritical: true,
		PermittedDNSDomains:         GoogleRelayNames,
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
	if err := os.WriteFile(filepath.Join(dir, relayCAKeyFile), pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: kb}), 0o600); err != nil {
		return nil, nil, nil, err
	}
	if err := os.WriteFile(filepath.Join(dir, RelayCAFile), caPEM, 0o644); err != nil {
		return nil, nil, nil, err
	}
	return ca, k, caPEM, nil
}

// relayCert is the relay's certificate for GoogleRelayNames, made at each
// start (only the CA is kept), valid a year.
func relayCert(ca *x509.Certificate, caKey *ecdsa.PrivateKey, now time.Time) (*tls.Certificate, error) {
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	tmpl := &x509.Certificate{
		SerialNumber: relaySerial(),
		Subject:      pkix.Name{CommonName: GoogleRelayNames[0]},
		DNSNames:     GoogleRelayNames,
		NotBefore:    now.Add(-time.Hour),
		NotAfter:     now.Add(365 * 24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca, &k.PublicKey, caKey)
	if err != nil {
		return nil, err
	}
	return &tls.Certificate{Certificate: [][]byte{der, ca.Raw}, PrivateKey: k}, nil
}

func relaySerial() *big.Int {
	n, _ := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 120))
	return n
}
