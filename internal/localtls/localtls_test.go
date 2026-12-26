package localtls

import (
	"crypto/tls"
	"crypto/x509"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func serve(t *testing.T, a *Authority) string {
	t.Helper()
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, r.Host) }))
	ln := tls.NewListener(srv.Listener, a.Config())
	go func() { _ = http.Serve(ln, srv.Config.Handler) }()
	t.Cleanup(func() { _ = ln.Close() })
	return ln.Addr().String()
}

// A client that trusts the authority alone reaches the port by address, as
// localhost and by a subdomain of it, and by no other name; the authority
// is kept, with its key owner-only.
func TestLoopbackNamesOnly(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "tls")
	a, err := Load(dir, func(ca []byte) ([]byte, error) { return append([]byte("# roots\n"), ca...), nil })
	if err != nil {
		t.Fatal(err)
	}
	addr := serve(t, a)
	_, port, _ := net.SplitHostPort(addr)
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM(a.CAPEM())
	c := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool},
		Dial: func(string, string) (net.Conn, error) { return net.Dial("tcp", addr) }}}
	for _, h := range []string{"127.0.0.1", "localhost", "us-central1-go.pkg.localhost"} {
		resp, err := c.Get("https://" + h + ":" + port + "/")
		if err != nil {
			t.Errorf("%s: %v", h, err)
			continue
		}
		resp.Body.Close()
	}
	if resp, err := c.Get("https://us-central1-go.pkg.dev:" + port + "/"); err == nil {
		resp.Body.Close()
		t.Error("a Google name was served")
	}
	if a.ca.PermittedDNSDomainsCritical != true || len(a.ca.PermittedDNSDomains) != 1 || len(a.ca.PermittedIPRanges) != 2 {
		t.Errorf("the authority is not constrained to loopback: %v %v", a.ca.PermittedDNSDomains, a.ca.PermittedIPRanges)
	}
	st, err := os.Stat(filepath.Join(dir, keyFile))
	if err != nil || st.Mode().Perm() != 0o600 {
		t.Errorf("the authority's key: %v %v; want 0600", st, err)
	}
	roots, _ := os.ReadFile(filepath.Join(dir, RootsFile))
	if !strings.HasPrefix(string(roots), "# roots\n") || !strings.Contains(string(roots), string(a.CAPEM())) {
		t.Error("the roots file does not hold the authority")
	}
	again, err := Load(dir, nil)
	if err != nil || string(again.CAPEM()) != string(a.CAPEM()) {
		t.Errorf("the authority was not kept: %v", err)
	}
}
