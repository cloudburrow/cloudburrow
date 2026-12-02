package managedkafka

import (
	"crypto/tls"
	"crypto/x509"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestAPIRelay(t *testing.T) {
	t.Parallel()
	s := newTestServer(t, nil)
	f, err := NewFront(s, "127.0.0.1:0", FrontOptions{Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = f.Close() })
	storage := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/upload/storage/v1/b/x/o" {
			// A resumable upload's session, at the server's own address.
			w.Header().Set("Location", "http://"+r.Host+"/upload/storage/v1/b/x/o?upload_id=1")
		}
		_, _ = io.WriteString(w, "storage "+r.Host+" "+r.URL.Path)
	}))
	t.Cleanup(storage.Close)
	echo, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = echo.Close() })
	go func() {
		for {
			c, err := echo.Accept()
			if err != nil {
				return
			}
			go func() { defer c.Close(); _, _ = io.Copy(c, c) }()
		}
	}()
	backends := map[string]string{"storage": storage.Listener.Addr().String(), "pubsub": echo.Addr().String()}
	r, err := NewAPIRelay(f, "127.0.0.1:0", func(s string) string { return backends[s] })
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = r.Close() })
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM(f.CAPEM())
	dial := func(network, _ string) (net.Conn, error) { return net.Dial(network, r.Addr()) }
	cl := &http.Client{Transport: &http.Transport{Dial: dial, TLSClientConfig: &tls.Config{RootCAs: pool}}}
	for url, want := range map[string]string{
		"https://storage.googleapis.com/storage/v1/b": "storage " + backends["storage"] + " /storage/v1/b",
		"https://www.googleapis.com/storage/v1/b/x/o": "storage " + backends["storage"] + " /storage/v1/b/x/o",
	} {
		resp, err := cl.Get(url)
		if err != nil {
			t.Fatalf("%s: %v", url, err)
		}
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if string(b) != want {
			t.Errorf("%s: %q, want %q", url, b, want)
		}
	}
	// A Location naming the service's address comes back as Google's.
	resp, err := cl.Post("https://storage.googleapis.com/upload/storage/v1/b/x/o", "application/json", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if got := resp.Header.Get("Location"); got != "https://storage.googleapis.com/upload/storage/v1/b/x/o?upload_id=1" {
		t.Errorf("Location = %q", got)
	}
	// BigQuery is not served here: 404, not Google.
	if resp, err := cl.Get("https://bigquery.googleapis.com/bigquery/v2/projects"); err != nil || resp.StatusCode != http.StatusNotFound {
		t.Errorf("an unserved service: %v, %v", resp, err)
	}
	// Any other name is refused at TLS.
	if c, err := tls.Dial("tcp", r.Addr(), &tls.Config{ServerName: "oauth2.googleapis.com", RootCAs: pool}); err == nil {
		_ = c.Close()
		t.Error("TLS for oauth2.googleapis.com succeeded")
	}
	// HTTP/2 to Pub/Sub is carried as it is.
	c, err := tls.Dial("tcp", r.Addr(), &tls.Config{ServerName: "pubsub.googleapis.com", RootCAs: pool, NextProtos: []string{"h2"}})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if c.ConnectionState().NegotiatedProtocol != "h2" {
		t.Fatalf("ALPN %q", c.ConnectionState().NegotiatedProtocol)
	}
	_, _ = c.Write([]byte("PRI * HTTP/2.0"))
	buf := make([]byte, 14)
	if _, err := io.ReadFull(c, buf); err != nil || string(buf) != "PRI * HTTP/2.0" {
		t.Errorf("h2 pipe: %q, %v", buf, err)
	}
}

// TestAPIRelayConnectPath: the socket factory's Admin API path names its
// Connect cluster; the relay takes it off and sends the cluster's
// networks (#2358 round 5), and drops a header a worker sent itself.
func TestAPIRelayConnectPath(t *testing.T) {
	t.Parallel()
	s := newTestServer(t, nil)
	f, err := NewFront(s, "127.0.0.1:0", FrontOptions{Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = f.Close() })
	sql := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, r.URL.Path+" ["+r.Header.Get(connectNetworksHeader)+"]")
	}))
	t.Cleanup(sql.Close)
	r, err := NewAPIRelay(f, "127.0.0.1:0", func(string) string { return sql.Listener.Addr().String() })
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = r.Close() })
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM(f.CAPEM())
	dial := func(network, _ string) (net.Conn, error) { return net.Dial(network, r.Addr()) }
	cl := &http.Client{Transport: &http.Transport{Dial: dial, TLSClientConfig: &tls.Config{RootCAs: pool}}}
	get := func(url string, spoof bool) string {
		req, _ := http.NewRequest(http.MethodGet, url, nil)
		if spoof {
			req.Header.Set(connectNetworksHeader, "projects/x/global/networks/y")
		}
		resp, err := cl.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return string(b)
	}
	// A Connect cluster that does not exist has no networks.
	if got := get("https://sqladmin.googleapis.com/cloudburrow/connect/p/us-central1/cc/sql/v1beta4/projects/p/instances/i/connectSettings", true); got != "/sql/v1beta4/projects/p/instances/i/connectSettings []" {
		t.Errorf("the connect path: %q", got)
	}
	if got := get("https://sqladmin.googleapis.com/cloudburrow/connect/p/us-central1/cc/projects/p/instances/i/connectSettings", false); got != "/sql/v1beta4/projects/p/instances/i/connectSettings []" {
		t.Errorf("the connect path without the version: %q", got)
	}
	if got := get("https://sqladmin.googleapis.com/sql/v1beta4/projects/p/instances/i/connectSettings", true); got != "/sql/v1beta4/projects/p/instances/i/connectSettings []" {
		t.Errorf("Google's path: %q", got)
	}
}
