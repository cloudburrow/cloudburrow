package main

import (
	"crypto/tls"
	"crypto/x509"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/cloudburrow/cloudburrow/internal/config"
)

// TestNodeInterceptServesOnlyTheTokenEndpoint (#2040): `cloudburrow
// node`'s intercept tunnels CONNECT oauth2.googleapis.com:443 to the
// instance's metadata server, /token and /revoke alone, path unchanged,
// under a certificate only its own CA signs; it refuses and counts every
// other path, host, port and plain proxy request; Node is told to use the
// proxy (NODE_USE_ENV_PROXY=1) and trust that CA alone as an extra
// (NODE_EXTRA_CA_CERTS), the caller's own settings for both dropped; and
// when it stops, its CA directory is gone.
func TestNodeInterceptServesOnlyTheTokenEndpoint(t *testing.T) {
	var gotPath, gotHost, gotAssertion string
	front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		gotPath, gotHost, gotAssertion = r.URL.Path, r.Host, r.PostForm.Get("assertion")
		_, _ = io.WriteString(w, `{"access_token":"local","expires_in":3600,"token_type":"Bearer"}`)
	}))
	defer front.Close()
	_, port, _ := net.SplitHostPort(front.Listener.Addr().String())
	cfg := config.Default()
	cfg.StateDir = t.TempDir()
	cfg.Endpoints.Metadata, _ = strconv.Atoi(port)

	var log strings.Builder
	ic, err := startNodeIntercept(cfg, &log)
	if err != nil {
		t.Fatal(err)
	}
	files, _ := filepath.Glob(filepath.Join(ic.dir, "*"))
	if len(files) != 1 || filepath.Base(files[0]) != "ca.pem" || !strings.HasPrefix(ic.dir, cfg.InstanceDir()) {
		t.Fatalf("the intercept directory %s holds %v, want only ca.pem in %s", ic.dir, files, cfg.InstanceDir())
	}
	caPEM, err := os.ReadFile(ic.caFile)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(caPEM), "PRIVATE KEY") {
		t.Fatal("ca.pem holds a private key")
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(caPEM) {
		t.Fatal("ca.pem holds no certificate")
	}
	proxyURL, _ := url.Parse("http://" + ic.listener.Addr().String())
	client := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(proxyURL), TLSClientConfig: &tls.Config{RootCAs: pool}}}

	resp, err := client.PostForm("https://oauth2.googleapis.com/token",
		url.Values{"grant_type": {"urn:ietf:params:oauth:grant-type:jwt-bearer"}, "assertion": {"a.b.c"}})
	if err != nil {
		t.Fatalf("the token exchange through the intercept: %v", err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || !strings.Contains(string(b), `"access_token":"local"`) {
		t.Errorf("the token exchange: %d %s", resp.StatusCode, b)
	}
	if gotPath != "/token" || gotHost != front.Listener.Addr().String() || gotAssertion != "a.b.c" {
		t.Errorf("the metadata server got %q at %q, assertion %q", gotPath, gotHost, gotAssertion)
	}

	refused := []string{
		"https://oauth2.googleapis.com/tokeninfo?access_token=x", // another path
		"https://storage.googleapis.com/storage/v1/b",            // another Google host
		"https://iamcredentials.googleapis.com/v1/x:signBlob",    // signing
		"https://example.com/",                                   // the internet
		"http://oauth2.googleapis.com/token",                     // plain proxying
		"https://oauth2.googleapis.com:8443/token",               // another port
	}
	for _, u := range refused {
		resp, err := client.Get(u)
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode != http.StatusForbidden {
				t.Errorf("%s through the intercept: %d, want 403", u, resp.StatusCode)
			}
		}
	}
	if n := ic.refusedCount(); n != len(refused) {
		t.Errorf("the intercept counted %d refusals, want %d", n, len(refused))
	}

	plain := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(proxyURL)}}
	if resp, err := plain.Post("https://oauth2.googleapis.com/token", "", nil); err == nil {
		resp.Body.Close()
		t.Error("a client without the intercept's CA trusted its certificate")
	}

	env := ic.env([]string{"NO_PROXY=googleapis.com", "NODE_EXTRA_CA_CERTS=/etc/mine.pem", "NODE_USE_ENV_PROXY=0",
		"https_proxy=http://corp:3128", "HOME=/h"}, "127.0.0.1")
	joined := "\n" + strings.Join(env, "\n") + "\n"
	for _, want := range []string{"HTTPS_PROXY=" + proxyURL.String(), "https_proxy=" + proxyURL.String(), "HTTP_PROXY=" + proxyURL.String(),
		"NO_PROXY=127.0.0.1,localhost,::1", "NODE_USE_ENV_PROXY=1", "NODE_EXTRA_CA_CERTS=" + ic.caFile, "HOME=/h"} {
		if !strings.Contains(joined, "\n"+want+"\n") {
			t.Errorf("Node's environment lacks %s:%s", want, joined)
		}
	}
	for _, gone := range []string{"googleapis.com", "/etc/mine.pem", "NODE_USE_ENV_PROXY=0", "corp:3128"} {
		if strings.Contains(joined, gone) {
			t.Errorf("Node's environment keeps the caller's %s:%s", gone, joined)
		}
	}

	ic.stop()
	if _, err := os.Stat(ic.dir); !os.IsNotExist(err) {
		t.Errorf("the CA directory survived stop: %v", err)
	}
	for _, w := range []string{"cloudburrow node served 1 request(s) to oauth2.googleapis.com locally",
		"oauth2.googleapis.com/tokeninfo (1)", "storage.googleapis.com:443 (1)", "example.com:443 (1)"} {
		if !strings.Contains(log.String(), w) {
			t.Errorf("stop's report lacks %q:\n%s", w, log.String())
		}
	}
}

// TestNodeInterceptNeedsTheMetadataServer: with no metadata server there is
// no token endpoint to answer the exchange, so the intercept refuses to start.
func TestNodeInterceptNeedsTheMetadataServer(t *testing.T) {
	cfg := config.Default()
	cfg.StateDir = t.TempDir()
	cfg.Endpoints.Metadata = 0
	if _, err := startNodeIntercept(cfg, io.Discard); err == nil {
		t.Fatal("the intercept started without a metadata server")
	}
}

func TestNodeHonoursEnvProxy(t *testing.T) {
	for v, want := range map[string]bool{"v26.1.0": true, "v24.0.0": true, "v24.11.1": true, "v23.11.0": false,
		"v22.21.0": true, "v22.20.0": false, "v20.19.5": false, "v18.0.0": false, "garbage": true} {
		if got := nodeHonoursEnvProxy(v); got != want {
			t.Errorf("nodeHonoursEnvProxy(%q) = %v, want %v", v, got, want)
		}
	}
}

func TestWrapperArgsNode(t *testing.T) {
	ours, theirs, bin, err := wrapperArgs([]string{"--name", "x", "--binary", "npx", "--", "tsx", "app.ts"}, "node")
	if err != nil || bin != "npx" || strings.Join(ours, " ") != "--name x" || strings.Join(theirs, " ") != "tsx app.ts" {
		t.Errorf("wrapperArgs = %v %v %q %v", ours, theirs, bin, err)
	}
	_, theirs, bin, _ = wrapperArgs([]string{"app.js", "--port", "1"}, "node")
	if bin != "node" || strings.Join(theirs, " ") != "app.js --port 1" {
		t.Errorf("without --, every argument is node's: %v %q", theirs, bin)
	}
}
