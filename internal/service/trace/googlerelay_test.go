package trace

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	tracev2 "cloud.google.com/go/trace/apiv2"
	cloudtracev2pb "cloud.google.com/go/trace/apiv2/tracepb"
	"google.golang.org/api/option"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"

	"github.com/cloudburrow/cloudburrow/internal/apiauth/apiauthtest"
	grpctransport "github.com/cloudburrow/cloudburrow/internal/transport/grpc"
)

// The relay (#2620) answers Google's Cloud Trace name with a certificate
// its CA signs, and hands both a gRPC call (the official v2 client, over
// TLS as it dials Google) and a JSON request to the Cloud Trace port; it
// refuses any other name, and keeps its CA across restarts.
func TestGoogleRelayServesCloudTraceAtGooglesName(t *testing.T) {
	api, err := NewServer("")
	if err != nil {
		t.Fatal(err)
	}
	port := grpctransport.New("127.0.0.1:0")
	port.ServeHTTP(NewRESTHandler(api))
	if err := port.Register(func(g *grpc.Server) { api.Register(g) }); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if err := port.Start(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = port.Stop(context.Background()) })
	dir := filepath.Join(t.TempDir(), "relay")
	r, err := ServeGoogleRelay("127.0.0.1:0", dir, port.Addr())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = r.Close() })
	if fi, err := os.Stat(filepath.Join(dir, relayCAKeyFile)); err != nil || fi.Mode().Perm() != 0o600 {
		t.Errorf("the CA key: %v %v; want kept 0600", fi, err)
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(r.CAPEM()) {
		t.Fatal("the relay's CA PEM holds no certificate")
	}
	// Every name resolves to the relay, as a pod's host aliases make it.
	dial := func(ctx context.Context, _ string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, "tcp", r.Addr())
	}
	c, err := tracev2.NewClient(ctx, option.WithEndpoint("cloudtrace.googleapis.com:443"), option.WithoutAuthentication(), apiauthtest.GRPC(),
		option.WithGRPCDialOption(grpc.WithTransportCredentials(credentials.NewTLS(&tls.Config{RootCAs: roots}))),
		option.WithGRPCDialOption(grpc.WithContextDialer(dial)))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	t0 := time.Now().Add(-time.Minute)
	if err := c.BatchWriteSpans(ctx, &cloudtracev2pb.BatchWriteSpansRequest{Name: "projects/relay-p",
		Spans: []*cloudtracev2pb.Span{span("relay-p", tid, "00000000000000c1", "", "gcsfuse.read", t0, time.Millisecond, nil)}}); err != nil {
		t.Fatalf("BatchWriteSpans through the relay: %v", err)
	}
	// JSON over HTTP/1.1, by the same name.
	h1 := &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) { return dial(ctx, "") },
		TLSClientConfig: &tls.Config{RootCAs: roots, NextProtos: []string{"http/1.1"}}, TLSNextProto: map[string]func(string, *tls.Conn) http.RoundTripper{}}}
	authed := &http.Client{Transport: apiauthtest.Transport(h1.Transport)}
	resp, err := authed.Get("https://cloudtrace.googleapis.com/v1/projects/relay-p/traces/" + tid)
	if err != nil {
		t.Fatalf("GET through the relay: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !bytes.Contains(body, []byte("gcsfuse.read")) {
		t.Errorf("GET v1 trace through the relay = %d %s; want the span written over gRPC", resp.StatusCode, body)
	}
	// A browser's request is refused.
	req, _ := http.NewRequest(http.MethodGet, "https://cloudtrace.googleapis.com/v1/projects/relay-p/traces/"+tid, nil)
	req.Header.Set("Origin", "https://attacker.example")
	if resp, err := h1.Do(req); err != nil || resp.StatusCode != http.StatusForbidden {
		t.Errorf("a request with an Origin through the relay = %v %v; want 403", resp, err)
	} else {
		resp.Body.Close()
	}
	// Any other of Google's names fails its handshake: nothing is relayed.
	conn, err := tls.Dial("tcp", r.Addr(), &tls.Config{RootCAs: roots, ServerName: "storage.googleapis.com"})
	if err == nil {
		conn.Close()
		t.Error("the relay completed a handshake for storage.googleapis.com")
	}
	// The CA outlives the relay: a pod made before a restart still trusts it.
	pem := string(r.CAPEM())
	_ = r.Close()
	r2, err := ServeGoogleRelay("127.0.0.1:0", dir, port.Addr())
	if err != nil {
		t.Fatal(err)
	}
	defer r2.Close()
	if string(r2.CAPEM()) != pem {
		t.Error("a restarted relay made a new CA")
	}
	if _, err := ServeGoogleRelay("127.0.0.1:0", "", ""); err == nil || !strings.Contains(err.Error(), "no Cloud Trace port") {
		t.Errorf("a relay with no backend = %v", err)
	}
}
