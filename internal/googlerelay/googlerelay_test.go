package googlerelay

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"golang.org/x/net/http2"
	"golang.org/x/net/http2/h2c"
)

// backend is a local API's port: HTTP/1.1 and prior-knowledge HTTP/2,
// recording each request's Host and protocol.
type backend struct {
	srv  *httptest.Server
	mu   sync.Mutex
	seen []string
}

func newBackend(t *testing.T) *backend {
	b := &backend{}
	b.srv = httptest.NewUnstartedServer(h2c.NewHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b.mu.Lock()
		b.seen = append(b.seen, r.Proto+" "+r.Host+" "+r.URL.Path)
		b.mu.Unlock()
		if r.Header.Get("Content-Type") == "application/grpc" {
			w.Header().Set("Content-Type", "application/grpc")
			w.Header().Set("Trailer", "Grpc-Status")
			w.WriteHeader(http.StatusOK)
			w.Header().Set("Grpc-Status", "0")
			return
		}
		_, _ = io.WriteString(w, "local "+r.URL.Path)
	}), &http2.Server{}))
	b.srv.Start()
	t.Cleanup(b.srv.Close)
	return b
}

func serve(t *testing.T, served map[string]string) *Relay {
	t.Helper()
	r, err := Serve("127.0.0.1:0", t.TempDir(), func(api string) string { return served[api] }, t.Logf)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = r.Close() })
	return r
}

func client(t *testing.T, r *Relay, h2 bool) *http.Client {
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(r.CAPEM()) {
		t.Fatal("no CA")
	}
	dial := func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, r.Addr())
	}
	if h2 {
		return &http.Client{Transport: &http2.Transport{TLSClientConfig: &tls.Config{RootCAs: pool},
			DialTLSContext: func(ctx context.Context, network, addr string, cfg *tls.Config) (net.Conn, error) {
				c, err := dial(ctx, network, addr)
				if err != nil {
					return nil, err
				}
				tc := tls.Client(c, cfg)
				return tc, tc.HandshakeContext(ctx)
			}}}
	}
	return &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool}, DialContext: dial,
		ForceAttemptHTTP2: false, TLSNextProto: map[string]func(string, *tls.Conn) http.RoundTripper{}}}
}

// #2689: a served API's name reaches the API's local port, over HTTP/1.1
// with the port's own Host and over HTTP/2 as it is; www.googleapis.com
// by its path.
func TestRelayServesLocalAPIs2689(t *testing.T) {
	t.Parallel()
	b := newBackend(t)
	r := serve(t, map[string]string{"storage": b.srv.URL, "pubsub": b.srv.URL, "run": b.srv.URL})
	backendHost := strings.TrimPrefix(b.srv.URL, "http://")
	for _, u := range []string{"https://storage.googleapis.com/storage/v1/b", "https://www.googleapis.com/storage/v1/b/x",
		"https://us-central1-run.googleapis.com/v2/projects"} {
		resp, err := client(t, r, false).Get(u)
		if err != nil {
			t.Fatalf("%s: %v", u, err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != 200 || !strings.HasPrefix(string(body), "local /") {
			t.Errorf("%s: %d %s", u, resp.StatusCode, body)
		}
	}
	req, _ := http.NewRequest("POST", "https://pubsub.googleapis.com/google.pubsub.v1.Publisher/Publish", bytes.NewReader(nil))
	req.Header.Set("Content-Type", "application/grpc")
	resp, err := client(t, r, true).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.ProtoMajor != 2 || resp.Trailer.Get("Grpc-Status") != "0" {
		t.Errorf("gRPC through the relay: %s, trailer %v", resp.Proto, resp.Trailer)
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	want := []string{"HTTP/1.1 " + backendHost + " /storage/v1/b", "HTTP/1.1 " + backendHost + " /storage/v1/b/x",
		"HTTP/1.1 " + backendHost + " /v2/projects", "HTTP/2.0 pubsub.googleapis.com /google.pubsub.v1.Publisher/Publish"}
	if strings.Join(b.seen, "\n") != strings.Join(want, "\n") {
		t.Errorf("the API saw\n%s\nwant\n%s", strings.Join(b.seen, "\n"), strings.Join(want, "\n"))
	}
}

// Every other googleapis.com name is answered only to refuse it,
// PERMISSION_DENIED, as Google's JSON error or a gRPC status; a name
// outside googleapis.com gets no handshake. Nothing is relayed.
func TestRelayRefusesTheRest2689(t *testing.T) {
	t.Parallel()
	b := newBackend(t)
	r := serve(t, map[string]string{"storage": b.srv.URL})
	resp, err := client(t, r, false).Get("https://zz-unlisted-8f3a1c.googleapis.com/v1/things")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 403 || !strings.Contains(string(body), `"status":"PERMISSION_DENIED"`) {
		t.Errorf("unserved REST: %d %s", resp.StatusCode, body)
	}
	req, _ := http.NewRequest("POST", "https://secretmanager.googleapis.com/google.cloud.secretmanager.v1.SecretManagerService/AccessSecretVersion", bytes.NewReader(nil))
	req.Header.Set("Content-Type", "application/grpc")
	resp, err = client(t, r, true).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.Trailer.Get("Grpc-Status") != "7" {
		t.Errorf("unserved gRPC: trailer %v", resp.Trailer)
	}
	// www.googleapis.com's other paths, and a request whose Host is not
	// its connection's name.
	resp, err = client(t, r, false).Get("https://www.googleapis.com/oauth2/v4/token")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 403 {
		t.Errorf("www's unserved path: %d", resp.StatusCode)
	}
	breq, _ := http.NewRequest("GET", "https://storage.googleapis.com/storage/v1/b", nil)
	breq.Header.Set("Origin", "https://example.com")
	resp, err = client(t, r, false).Do(breq)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 403 {
		t.Errorf("a browser's request: %d", resp.StatusCode)
	}
	if r.Refused("zz-unlisted-8f3a1c.googleapis.com") != 1 || r.Refused("secretmanager.googleapis.com") != 1 || r.Refused("www.googleapis.com") != 1 {
		t.Errorf("refusals not counted")
	}
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM(r.CAPEM())
	for _, name := range []string{"example.com", "accounts.google.com", "googleapis.com", "_grpclb._tcp.pubsub.googleapis.com", ""} {
		c, err := tls.Dial("tcp", r.Addr(), &tls.Config{ServerName: name, RootCAs: pool, InsecureSkipVerify: name == ""})
		if err == nil {
			c.Close()
			t.Errorf("%q: handshake accepted", name)
		}
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(b.seen) != 0 {
		t.Errorf("a refused request reached the API: %q", b.seen)
	}
}

// The CA is kept in the directory and name-constrained to googleapis.com.
func TestRelayCA2689(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	r1, err := Serve("127.0.0.1:0", dir, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	ca1 := r1.CAPEM()
	_ = r1.Close()
	r2, err := Serve("127.0.0.1:0", dir, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer r2.Close()
	if !bytes.Equal(ca1, r2.CAPEM()) {
		t.Error("a second start made a new CA")
	}
	blk, _ := pem.Decode(ca1)
	ca, err := x509.ParseCertificate(blk.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	if !ca.IsCA || !ca.PermittedDNSDomainsCritical || strings.Join(ca.PermittedDNSDomains, ",") != "googleapis.com" {
		t.Errorf("CA constraints: %v %v %v", ca.IsCA, ca.PermittedDNSDomainsCritical, ca.PermittedDNSDomains)
	}
	for name, want := range map[string]bool{"storage.googleapis.com": true, "a.b.googleapis.com": true, "googleapis.com.": false,
		"x.googleapis.com.evil": false, "x_y.googleapis.com": false, "": false} {
		if IsName(name) != want {
			t.Errorf("IsName(%q) = %v", name, !want)
		}
	}
}
