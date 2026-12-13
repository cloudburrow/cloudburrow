package trace

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

// The relay answers Cloud Monitoring's name (#2798) with a certificate its
// CA vouches for, and hands its requests to the route's port, never Cloud
// Trace's; while the route has no port the request is refused (503) and an
// HTTP/2 connection closed, so nothing is forwarded anywhere. A CA kept
// from before the name was added is replaced, as it cannot vouch for it.
func TestGoogleRelayRoutesCloudMonitoring2798(t *testing.T) {
	traceSide := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "trace") }))
	defer traceSide.Close()
	monSide := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "monitoring "+r.URL.Path)
	}))
	defer monSide.Close()

	dir := filepath.Join(t.TempDir(), "relay")
	// A CA made when the relay answered only Cloud Trace's names.
	saved := GoogleRelayNames
	GoogleRelayNames = []string{"cloudtrace.googleapis.com", "telemetry.googleapis.com"}
	_, _, oldPEM, err := relayCA(dir, time.Now())
	GoogleRelayNames = saved
	if err != nil {
		t.Fatal(err)
	}
	r, err := ServeGoogleRelay("127.0.0.1:0", dir, traceSide.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if string(r.CAPEM()) == string(oldPEM) {
		t.Fatal("the relay kept a CA whose constraints leave out monitoring.googleapis.com")
	}
	roots := x509.NewCertPool()
	roots.AppendCertsFromPEM(r.CAPEM())
	block, _ := pemDecode(r.CAPEM())
	if ca, err := x509.ParseCertificate(block); err != nil || !slices.Contains(ca.PermittedDNSDomains, MonitoringName) {
		t.Fatalf("the new CA's constraints: %v %v", err, ca)
	}
	var mu = make(chan string, 1)
	mu <- ""
	r.Route(MonitoringName, func() string { a := <-mu; mu <- a; return a })
	client := &http.Client{Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "tcp", r.Addr())
		},
		TLSClientConfig: &tls.Config{RootCAs: roots, NextProtos: []string{"http/1.1"}},
		TLSNextProto:    map[string]func(string, *tls.Conn) http.RoundTripper{}}}
	get := func(url string) (int, string) {
		t.Helper()
		resp, err := client.Get(url)
		if err != nil {
			t.Fatalf("GET %s: %v", url, err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}
	if code, body := get("https://monitoring.googleapis.com/v3/projects/p/timeSeries"); code != http.StatusServiceUnavailable {
		t.Errorf("monitoring.googleapis.com without a port = %d %s; want 503", code, body)
	}
	// HTTP/2 without a port: the connection is closed, nothing relayed.
	c, err := tls.Dial("tcp", r.Addr(), &tls.Config{RootCAs: roots, ServerName: MonitoringName, NextProtos: []string{"h2"}})
	if err != nil {
		t.Fatalf("h2 handshake: %v", err)
	}
	_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
	if n, err := c.Read(make([]byte, 1)); err == nil || n > 0 {
		t.Errorf("an h2 connection for an unserved name read %d bytes (%v); want it closed", n, err)
	}
	c.Close()
	<-mu
	mu <- monSide.Listener.Addr().String()
	if code, body := get("https://monitoring.googleapis.com/v3/projects/p/timeSeries"); code != http.StatusOK || body != "monitoring /v3/projects/p/timeSeries" {
		t.Errorf("monitoring.googleapis.com = %d %q; want the Monitoring port's answer", code, body)
	}
	if code, body := get("https://cloudtrace.googleapis.com/v1/projects/p/traces"); code != http.StatusOK || body != "trace" {
		t.Errorf("cloudtrace.googleapis.com = %d %q; want Cloud Trace's port", code, body)
	}
}

func pemDecode(b []byte) ([]byte, bool) {
	blk, _ := pem.Decode(b)
	if blk == nil {
		return nil, false
	}
	return blk.Bytes, true
}
