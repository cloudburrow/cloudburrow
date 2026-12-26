package main

import (
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/cloudburrow/cloudburrow/internal/components"
	"github.com/cloudburrow/cloudburrow/internal/config"
	"github.com/cloudburrow/cloudburrow/internal/service/alloydb"
)

// TestAlloyDBMLGatewayGuarded2285: the model gateway answers the servers'
// calls, which name the URL they are given (cloudburrow-host's in-cluster
// name), and refuses a request for a foreign host (DNS rebinding, #676)
// and a cross-site browser request.
func TestAlloyDBMLGatewayGuarded2285(t *testing.T) {
	cfg := config.Config{StateDir: t.TempDir(), Name: "mlguard", BindAddress: "127.0.0.1"}
	cfg.Cluster.Namespace = "cb-mlguard"
	api, err := alloydb.NewServer("", "", alloydb.Options{ConnectorHost: "127.0.0.1"})
	if err != nil {
		t.Fatal(err)
	}
	s := &alloyDBService{cfg: cfg, engine: newAlloyDBEngine(cfg, nil)}
	if err := s.serveML(api); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.mlServer.Close() })
	gw, err := url.Parse(s.engine.mlGateway)
	if err != nil || !strings.HasPrefix(gw.Host, "cloudburrow-host.cb-mlguard.svc.cluster.local:") {
		t.Fatalf("gateway URL %q: %v", s.engine.mlGateway, err)
	}
	// The URL a server is given (components.WithAlloyDBML) is one the
	// gateway answers, naming the server (#3432).
	for _, a := range components.WithAlloyDBML(components.Backend{}, "img", s.engine.mlGateway, "alloydb-abc", "p", "us-central1", 2).Args {
		v, ok := strings.CutPrefix(a, "cloudburrow.ml_gateway=")
		if !ok {
			continue
		}
		u, err := url.Parse(v)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := http.Post("http://"+s.MLAddr()+u.Path+"/models", "application/json",
			strings.NewReader(`{"server":"alloydb-abc","database":"postgres","models":[]}`))
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK || !strings.HasSuffix(u.Path, "/servers/alloydb-abc") {
			t.Errorf("the server's gateway URL %s: %s", v, resp.Status)
		}
	}
	post := func(host, origin string) int {
		t.Helper()
		req, err := http.NewRequest("POST", "http://"+s.MLAddr()+gw.Path+"/models",
			strings.NewReader(`{"server":"alloydb-abc","database":"postgres","models":[]}`))
		if err != nil {
			t.Fatal(err)
		}
		req.Host = host
		req.Header.Set("Content-Type", "application/json")
		if origin != "" {
			req.Header.Set("Origin", origin)
			req.Header.Set("Sec-Fetch-Site", "cross-site")
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	for _, host := range []string{gw.Host, "cloudburrow-host.cb-mlguard.svc:" + gw.Port(), "cloudburrow-host", s.MLAddr()} {
		if code := post(host, ""); code != http.StatusOK {
			t.Errorf("Host %q (a server's call): %d, want 200", host, code)
		}
	}
	for _, host := range []string{"attacker.example:" + gw.Port(), "cloudburrow-host.cb-mlguard:" + gw.Port(), "alloydb-ml.attacker.example"} {
		if code := post(host, ""); code != http.StatusMisdirectedRequest {
			t.Errorf("Host %q: %d, want 421", host, code)
		}
	}
	if code := post(gw.Host, "https://attacker.example"); code == http.StatusOK {
		t.Errorf("a cross-site Origin was answered")
	}
}
