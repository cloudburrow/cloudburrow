package main

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/portrange"
)

// A per-process HTTPS intercept for calls a tool makes to a fixed Google
// host whatever its endpoint settings say, shared by `cloudburrow terraform
// --intercept-hardcoded` (#1578, terraform_intercept.go) and `cloudburrow
// node` (#2040, node.go). It:
//   - mints a CA and a leaf certificate for the intercepted hosts alone, in
//     memory, valid one day, the CA name-constrained to those hosts. Only
//     the CA certificate is written, to a directory of its own in the
//     instance's state directory, removed when the run ends; neither private
//     key is ever written or printed. Nothing is installed in a keychain or
//     system trust store, and no hosts file or resolver is touched: only the
//     one child process is told to trust the CA and use the proxy.
//   - starts an HTTPS proxy on loopback that accepts CONNECT only to the
//     intercepted hosts on 443, terminates TLS there with the leaf, and
//     sends each request whose path the route allows, path unchanged (or
//     under a prefix), to the instance's own front for it. Every other
//     CONNECT, path and plain proxy request is refused 403 and counted:
//     nothing is ever forwarded to the internet.

// interceptRoute is where one intercepted host's requests go.
type interceptRoute struct {
	to    *url.URL               // the front: scheme and host
	allow func(path string) bool // the only paths sent on; anything else is 403
	under string                 // prepended to the path on the front ("" for none)
}

// localIntercept is a running intercept: its proxy and CA directory.
type localIntercept struct {
	who      string // the command and flag, for the refusal and the report
	dir      string
	caFile   string
	proxy    *http.Server
	inner    *http.Server
	listener net.Listener
	conns    *connListener
	hosts    []string // the hosts served, in the order given
	routes   map[string]interceptRoute
	served   map[string]*atomic.Int64 // per host
	mu       sync.Mutex
	refused  map[string]int // what was refused, and how often
	log      io.Writer
}

// startLocalIntercept starts an intercept serving hosts by routes, its CA
// directory a new "<dirPrefix>*" in stateDir. who names it in its refusals
// and its report ("cloudburrow terraform --intercept-hardcoded").
func startLocalIntercept(stateDir, dirPrefix, who string, hosts []string, routes map[string]interceptRoute, log io.Writer) (*localIntercept, error) {
	if len(hosts) == 0 {
		return nil, fmt.Errorf("%s: no host to intercept", who)
	}
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		return nil, err
	}
	dir, err := os.MkdirTemp(stateDir, dirPrefix)
	if err != nil {
		return nil, err
	}
	ok := false
	defer func() {
		if !ok {
			_ = os.RemoveAll(dir)
		}
	}()
	caPEM, leaf, err := mintInterceptCerts(who, hosts, time.Now())
	if err != nil {
		return nil, err
	}
	caFile := filepath.Join(dir, "ca.pem")
	if err := os.WriteFile(caFile, caPEM, 0o600); err != nil {
		return nil, err
	}
	ln, err := portrange.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	served := map[string]*atomic.Int64{}
	for _, h := range hosts {
		served[h] = new(atomic.Int64)
	}
	ic := &localIntercept{who: who, dir: dir, caFile: caFile, listener: ln, log: log, hosts: hosts, routes: routes,
		served: served, refused: map[string]int{},
		conns: &connListener{ch: make(chan net.Conn), done: make(chan struct{}), addr: ln.Addr()}}
	rp := &httputil.ReverseProxy{
		Rewrite: func(r *httputil.ProxyRequest) {
			rt := routes[hostOnly(r.In.Host)]
			r.SetURL(rt.to)
			r.Out.URL.Path = rt.under + r.In.URL.Path
			if r.In.URL.RawPath != "" {
				r.Out.URL.RawPath = rt.under + r.In.URL.RawPath
			} else {
				r.Out.URL.RawPath = ""
			}
		},
	}
	ic.inner = &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			h := hostOnly(r.Host)
			rt, ok := routes[h]
			if !ok || ic.served[h] == nil || !rt.allow(r.URL.Path) {
				ic.refuse(w, h+r.URL.Path)
				return
			}
			ic.served[h].Add(1)
			rp.ServeHTTP(w, r)
		}),
		ReadHeaderTimeout: 30 * time.Second,
	}
	tlsCfg := &tls.Config{Certificates: []tls.Certificate{leaf}, MinVersion: tls.VersionTLS12, NextProtos: []string{"http/1.1"}}
	go func() { _ = ic.inner.Serve(tls.NewListener(ic.conns, tlsCfg)) }()
	ic.proxy = &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			host, port, err := net.SplitHostPort(r.Host)
			if r.Method != http.MethodConnect || err != nil || port != "443" || ic.served[host] == nil {
				ic.refuse(w, r.Host)
				return
			}
			hj, ok := w.(http.Hijacker)
			if !ok {
				http.Error(w, "cannot hijack", http.StatusInternalServerError)
				return
			}
			conn, _, err := hj.Hijack()
			if err != nil {
				return
			}
			if _, err := io.WriteString(conn, "HTTP/1.1 200 Connection established\r\n\r\n"); err != nil {
				_ = conn.Close()
				return
			}
			if !ic.conns.push(conn) {
				_ = conn.Close()
			}
		}),
		ReadHeaderTimeout: 30 * time.Second,
	}
	go func() { _ = ic.proxy.Serve(ln) }()
	ok = true
	return ic, nil
}

// refuse answers 403 for anything but an intercepted host and path, and
// counts it so the run ends naming what was refused.
func (ic *localIntercept) refuse(w http.ResponseWriter, what string) {
	ic.mu.Lock()
	ic.refused[what]++
	ic.mu.Unlock()
	http.Error(w, ic.who+": refused "+what+": only "+strings.Join(ic.hosts, ", ")+
		" are served, locally; nothing is forwarded to the internet", http.StatusForbidden)
}

// refusedCount is how many requests were refused, in all.
func (ic *localIntercept) refusedCount() int {
	ic.mu.Lock()
	defer ic.mu.Unlock()
	n := 0
	for _, c := range ic.refused {
		n += c
	}
	return n
}

// proxyEnv is base without any proxy setting of its own, nor any variable
// in drop, plus the intercept's proxy, with NO_PROXY reset to loopback (a
// user's NO_PROXY could otherwise exempt googleapis.com) and bindAddress.
func (ic *localIntercept) proxyEnv(base []string, bindAddress string, drop ...string) []string {
	dropped := map[string]bool{"HTTPS_PROXY": true, "HTTP_PROXY": true, "NO_PROXY": true, "ALL_PROXY": true}
	for _, d := range drop {
		dropped[d] = true
	}
	var out []string
	for _, kv := range base {
		k, _, _ := strings.Cut(kv, "=")
		if dropped[strings.ToUpper(k)] {
			continue
		}
		out = append(out, kv)
	}
	proxy := "http://" + ic.listener.Addr().String()
	noProxy := "127.0.0.1,localhost,::1"
	if bindAddress != "" && !strings.Contains(noProxy, bindAddress) {
		noProxy += "," + bindAddress
	}
	return append(out,
		"HTTPS_PROXY="+proxy, "https_proxy="+proxy, "HTTP_PROXY="+proxy, "http_proxy="+proxy,
		"NO_PROXY="+noProxy, "no_proxy="+noProxy)
}

// stop shuts the proxy down, removes the CA directory and reports what the
// intercept served and refused.
func (ic *localIntercept) stop() {
	_ = ic.proxy.Close()
	ic.conns.close()
	_ = ic.inner.Close()
	_ = os.RemoveAll(ic.dir)
	ic.mu.Lock()
	var refused []string
	for k, n := range ic.refused {
		refused = append(refused, fmt.Sprintf("%s (%d)", k, n))
	}
	ic.mu.Unlock()
	sort.Strings(refused)
	for _, h := range ic.hosts {
		fmt.Fprintf(ic.log, "%s served %d request(s) to %s locally\n", ic.who, ic.served[h].Load(), h)
	}
	if len(refused) != 0 {
		fmt.Fprintf(ic.log, "%s refused %s\n", ic.who, strings.Join(refused, ", "))
	}
}

func hostOnly(hostport string) string {
	if h, _, err := net.SplitHostPort(hostport); err == nil {
		return h
	}
	return hostport
}

// mintInterceptCerts makes a CA, name-constrained to hosts, and a leaf for
// hosts signed by it. It returns the CA certificate's PEM, and the leaf with
// its key, which stays in memory. The CA's key is dropped on return.
func mintInterceptCerts(who string, hosts []string, now time.Time) ([]byte, tls.Certificate, error) {
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, tls.Certificate{}, err
	}
	serial := func() *big.Int {
		n, _ := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 127))
		return n
	}
	ca := &x509.Certificate{
		SerialNumber:                serial(),
		Subject:                     pkix.Name{CommonName: who + " (ephemeral CA)"},
		NotBefore:                   now.Add(-time.Minute),
		NotAfter:                    now.Add(24 * time.Hour),
		IsCA:                        true,
		BasicConstraintsValid:       true,
		MaxPathLenZero:              true,
		KeyUsage:                    x509.KeyUsageCertSign,
		PermittedDNSDomainsCritical: true,
		PermittedDNSDomains:         hosts,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, ca, ca, &caKey.PublicKey, caKey)
	if err != nil {
		return nil, tls.Certificate{}, err
	}
	caCert, err := x509.ParseCertificate(caDER)
	if err != nil {
		return nil, tls.Certificate{}, err
	}
	leafKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, tls.Certificate{}, err
	}
	leaf := &x509.Certificate{
		SerialNumber: serial(),
		Subject:      pkix.Name{CommonName: hosts[0]},
		DNSNames:     hosts,
		NotBefore:    now.Add(-time.Minute),
		NotAfter:     now.Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	leafDER, err := x509.CreateCertificate(rand.Reader, leaf, caCert, &leafKey.PublicKey, caKey)
	if err != nil {
		return nil, tls.Certificate{}, err
	}
	caPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER})
	return caPEM, tls.Certificate{Certificate: [][]byte{leafDER, caDER}, PrivateKey: leafKey}, nil
}

// connListener hands hijacked CONNECT tunnels to the inner TLS server.
type connListener struct {
	ch   chan net.Conn
	done chan struct{}
	once sync.Once
	addr net.Addr
}

func (l *connListener) push(c net.Conn) bool {
	select {
	case l.ch <- c:
		return true
	case <-l.done:
		return false
	}
}

func (l *connListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.ch:
		return c, nil
	case <-l.done:
		return nil, net.ErrClosed
	}
}

func (l *connListener) close()         { l.once.Do(func() { close(l.done) }) }
func (l *connListener) Close() error   { l.close(); return nil }
func (l *connListener) Addr() net.Addr { return l.addr }
