package sqladmin

import (
	"bufio"
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/cloudsqlconn"
	"golang.org/x/oauth2"

	"github.com/cloudburrow/cloudburrow/internal/apiauth/apiauthtest"
)

// echoEngine is the fake engine with its address moved to an echo server.
type echoEngine struct {
	*fake
	addr string
}

func (e echoEngine) Addr() string { return e.addr }

func echoServer(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() { defer c.Close(); _, _ = io.Copy(c, c) }()
		}
	}()
	return ln.Addr().String()
}

// TestConnectorDialsThroughTheListener drives the official Go connector
// (cloud.google.com/go/cloudsqlconn) end to end: connectSettings,
// generateEphemeralCert, the TLS 1.3 handshake with the ephemeral client
// certificate, and the forwarded connection to the engine.
func TestConnectorDialsThroughTheListener(t *testing.T) {
	dir := t.TempDir()
	srv := NewServer("127.0.0.1:0", echoEngine{newFake(), echoServer(t)})
	if err := srv.EnableConnector("127.0.0.1:0", dir); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if err := srv.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer srv.Stop(ctx)
	connAddr := srv.conn.ln.Addr().String()

	d, err := cloudsqlconn.NewDialer(ctx,
		cloudsqlconn.WithAdminAPIEndpoint("http://"+srv.Addr()+"/"),
		cloudsqlconn.WithTokenSource(oauth2.StaticTokenSource(&oauth2.Token{AccessToken: apiauthtest.Token(), Expiry: time.Now().Add(time.Hour)})),
		// Built-in metrics export to monitoring.googleapis.com by default
		// (cloudsqlconn v1.27): never from a test.
		cloudsqlconn.WithBuiltInMetrics(false),
		// The connector dials port 3307; this test's listener is elsewhere.
		cloudsqlconn.WithDialFunc(func(ctx context.Context, network, addr string) (net.Conn, error) {
			if !strings.HasSuffix(addr, ":3307") {
				t.Errorf("connector dialed %s, want port 3307", addr)
			}
			return (&net.Dialer{}).DialContext(ctx, network, connAddr)
		}))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	c, err := d.Dial(ctx, "proj:us-central1:pg")
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	echoPGStartup(t, c)

	// The CA is kept, so a restart presents the same one.
	if _, err := os.Stat(filepath.Join(dir, "cloudsql-pg-server-ca.json")); err != nil {
		t.Fatal(err)
	}
	again := NewServer("", newFake())
	if err := again.EnableConnector("127.0.0.1:0", dir); err != nil {
		t.Fatal(err)
	}
	if !again.conn.cas["pg"].cert.Equal(srv.conn.cas["pg"].cert) {
		t.Error("the server CA changed after a restart")
	}
}

// TestConnectorRefusesIAMAuthAndBadKeys: an access_token this instance
// did not mint is 400 (#1944); a key that is not PEM is 400.
func TestConnectorRefusesIAMAuthAndBadKeys(t *testing.T) {
	srv := NewServer("", newFake())
	if err := srv.EnableConnector("127.0.0.1:0", t.TempDir()); err != nil {
		t.Fatal(err)
	}
	for body, want := range map[string]int{
		`{"public_key":"x","access_token":"t"}`: http.StatusBadRequest,
		`{"public_key":"not pem"}`:              http.StatusBadRequest,
	} {
		req, _ := http.NewRequest(http.MethodPost, "/v1/projects/p/instances/pg:generateEphemeralCert", strings.NewReader(body))
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		if rec.Code != want {
			t.Errorf("%s: %d, want %d", body, rec.Code, want)
		}
	}
	// No listener bound: the connector methods say so rather than hand out
	// an address nothing answers on.
	srv.conn.unavailable = "port in use"
	req, _ := http.NewRequest(http.MethodGet, "/v1/projects/p/instances/pg/connectSettings", nil)
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusServiceUnavailable {
		t.Errorf("connectSettings without a listener: %d, want 503", rec.Code)
	}
}

func TestParseDNSName(t *testing.T) {
	p, i, ok := parseDNSName(dnsName("my-proj", "postgres") + ".")
	if !ok || p != "my-proj" || i != "postgres" {
		t.Errorf("parseDNSName: %q %q %v", p, i, ok)
	}
	if _, _, ok := parseDNSName("postgres.example.com"); ok {
		t.Error("parseDNSName accepted a foreign name")
	}
}

// echoPGStartup speaks the start of the PostgreSQL protocol through c, a
// connector connection to the echo engine: an SSLRequest, which the
// connector answers 'N' itself (its TLS is the encryption, #2348), then a
// startup message, which reaches the engine and comes back.
func echoPGStartup(t *testing.T, c net.Conn) {
	t.Helper()
	if _, err := c.Write([]byte{0, 0, 0, 8, 0x04, 0xd2, 0x16, 0x2f}); err != nil {
		t.Fatal(err)
	}
	r := bufio.NewReader(c)
	if b, err := r.ReadByte(); err != nil || b != 'N' {
		t.Fatalf("SSLRequest answered %q, %v; want 'N'", b, err)
	}
	startup := append([]byte{0, 0, 0, 0, 0, 3, 0, 0}, "user\x00echo\x00\x00"...)
	startup[3] = byte(len(startup))
	if _, err := c.Write(startup); err != nil {
		t.Fatal(err)
	}
	got := make([]byte, len(startup))
	if _, err := io.ReadFull(r, got); err != nil || string(got) != string(startup) {
		t.Fatalf("echo through the connector: %q, %v", got, err)
	}
}
