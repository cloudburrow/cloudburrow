package metadata

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/vmrelay"
)

// startServer runs s on a loopback port, as `up` does.
func startServer(t *testing.T, s *Server) string {
	t.Helper()
	if err := s.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Stop(context.Background()) })
	return s.Addr()
}

// podClient is a pod's client behind its node's relay: each connection
// begins with the PROXY header the relay (cluster.MetadataNodeScript)
// writes, the pod's address as its source and token as the node's.
func podClient(token string, pod netip.Addr) *http.Client {
	return &http.Client{Transport: &http.Transport{DisableKeepAlives: true,
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			c, err := (&net.Dialer{}).DialContext(ctx, network, addr)
			if err != nil {
				return nil, err
			}
			h := vmrelay.Encode(vmrelay.Header{Src: netip.AddrPortFrom(pod, 40000),
				Dst: netip.MustParseAddrPort("169.254.169.254:80"), Token: token})
			if _, err := c.Write(h); err != nil {
				c.Close()
				return nil, err
			}
			return c, nil
		}}}
}

// metaGet is a metadata request with the flavor header, under host.
func metaGet(t *testing.T, client *http.Client, addr, host, path string) (int, string, error) {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, "http://"+addr+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	if host != "" {
		req.Host = host
	}
	req.Header.Set(FlavorHeader, FlavorValue)
	resp, err := client.Do(req)
	if err != nil {
		return 0, "", err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b), nil
}

// tokenFrom is the access token in a token response.
func tokenFrom(t *testing.T, body string) string {
	t.Helper()
	var tok struct {
		AccessToken string `json:"access_token"`
	}
	if err := json.Unmarshal([]byte(body), &tok); err != nil || tok.AccessToken == "" {
		t.Fatalf("not a token response: %v %q", err, body)
	}
	return tok.AccessToken
}

const (
	tokenPath    = "/computeMetadata/v1/instance/service-accounts/default/token"
	identityPath = "/computeMetadata/v1/instance/service-accounts/default/identity?audience=https://x.example"
	emailPath    = "/computeMetadata/v1/instance/service-accounts/default/email"
)

// A caller on this machine, under any host that is not a workload's
// account host (#3388), is told the instance's account but is minted no
// token of it, nor an identity token: any local process, another user's
// included, and a pod that dials the published port directly, arrive this
// way. The metadata values are still served.
func TestHostCallersAreMintedNothing(t *testing.T) {
	c, _ := testCreds(t)
	addr := startServer(t, NewServer(c, "demo", "127.0.0.1", 0))
	for _, host := range []string{"", "localhost", "metadata.google.internal", "169.254.169.254",
		"cloudburrow-host.cloudburrow.svc.cluster.local:9004", ProjectHost("other-project")} {
		for _, path := range []string{tokenPath, identityPath} {
			code, body, err := metaGet(t, http.DefaultClient, addr, host, path)
			if err != nil {
				t.Fatal(err)
			}
			if code != http.StatusForbidden || strings.Contains(body, "access_token") || strings.Count(body, ".") == 2 {
				t.Errorf("host %q %s = %d %q, want 403 and nothing minted", host, path, code, body)
			}
		}
		if code, body, _ := metaGet(t, http.DefaultClient, addr, host, emailPath); code != http.StatusOK || body != c.Email {
			t.Errorf("host %q email = %d %q, want the instance's", host, code, body)
		}
	}
	if code, body, _ := metaGet(t, http.DefaultClient, addr, "", "/computeMetadata/v1/project/project-id"); code != http.StatusOK || body != "demo" {
		t.Errorf("project-id = %d %q", code, body)
	}
	if live := c.LiveTokens(time.Now()); len(live) != 0 {
		t.Errorf("tokens minted for callers on this machine: %v", live)
	}
}

// A pod reaches the metadata server through its node's relay and is told
// its own account (#3388): a Cloud Run revision's, which the resolver
// names by the pod's address, and the project's Compute Engine default
// service account for any other pod, as a GKE node's pods without Workload
// Identity are told the node's. Never the instance's: its token, email and
// identity token are the pod's account's.
func TestPodsAreToldTheirOwnAccount(t *testing.T) {
	c, _ := testCreds(t)
	const sa = "runner@demo.iam.gserviceaccount.com"
	runPod := netip.MustParseAddr("10.244.0.7")
	asked := 0
	addr := startServer(t, NewServer(c, "demo", "127.0.0.1", 0).WithPods(func(_ context.Context, cluster string, ip netip.Addr) (string, bool) {
		asked++
		if cluster != "cloudburrow-demo" {
			t.Errorf("resolver asked for cluster %q", cluster)
		}
		return sa, ip == runPod
	}))
	tok := c.NodeRelayToken("cloudburrow-demo")
	def := DefaultComputeAccount("demo")
	for _, tc := range []struct {
		pod  netip.Addr
		host string
		want string
	}{
		{runPod, "169.254.169.254", sa},
		{runPod, "metadata.google.internal", sa},
		{netip.MustParseAddr("10.244.0.8"), "metadata.google.internal", def},
		{netip.MustParseAddr("10.244.0.8"), "169.254.169.254", def},
		{netip.MustParseAddr("10.244.0.9"), ProjectHost("other-project"), DefaultComputeAccount("other-project")},
	} {
		client := podClient(tok, tc.pod)
		code, body, err := metaGet(t, client, addr, tc.host, emailPath)
		if err != nil || code != http.StatusOK || body != tc.want {
			t.Errorf("pod %s at %s: email = %d %q %v, want %s", tc.pod, tc.host, code, body, err, tc.want)
		}
		code, body, err = metaGet(t, client, addr, tc.host, tokenPath)
		if err != nil || code != http.StatusOK {
			t.Fatalf("pod %s at %s: token = %d %q %v", tc.pod, tc.host, code, body, err)
		}
		if got, ok := c.TokenAccount(tokenFrom(t, body), time.Now()); !ok || got != tc.want {
			t.Errorf("pod %s at %s: token is %q's (%v), want %s's", tc.pod, tc.host, got, ok, tc.want)
		}
		code, body, _ = metaGet(t, client, addr, tc.host, identityPath)
		if email, _, ok := c.IDTokenClaims(body, time.Now()); code != http.StatusOK || !ok || email != tc.want {
			t.Errorf("pod %s at %s: identity = %d, email %q (%v), want %s", tc.pod, tc.host, code, email, ok, tc.want)
		}
		if code, _, _ := metaGet(t, client, addr, tc.host, "/computeMetadata/v1/instance/service-accounts/"+c.Email+"/token"); code != http.StatusNotFound {
			t.Errorf("pod %s: the instance's account by email = %d, want 404", tc.pod, code)
		}
	}
	for _, it := range c.LiveTokens(time.Now()) {
		if it.Email == c.Email {
			t.Errorf("a pod was minted the instance's token")
		}
	}
	if asked == 0 {
		t.Error("the pod resolver was never asked")
	}
}

// Only a header carrying a token the instance's key made is a pod's: a
// process on this machine that writes a PROXY header itself, with no
// token, another key's, or a cluster name changed, has its connection
// closed and is minted nothing.
func TestForgedRelayHeadersAreRefused(t *testing.T) {
	c, _ := testCreds(t)
	other, _ := testCreds(t)
	addr := startServer(t, NewServer(c, "demo", "127.0.0.1", 0))
	good := c.NodeRelayToken("cloudburrow-demo")
	_, mac, _ := strings.Cut(good, ":")
	for _, tok := range []string{"x", "cloudburrow-demo:", other.NodeRelayToken("cloudburrow-demo"),
		"cloudburrow-other:" + mac, strings.ToUpper(good)} {
		_, _, err := metaGet(t, podClient(tok, netip.MustParseAddr("10.244.0.7")), addr, "metadata.google.internal", tokenPath)
		if err == nil {
			t.Errorf("token %q: answered, want the connection closed", tok)
		}
	}
	// And a header with no token TLV at all.
	conn, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	h := vmrelay.Encode(vmrelay.Header{Src: netip.MustParseAddrPort("10.244.0.7:1"), Dst: netip.MustParseAddrPort("169.254.169.254:80")})
	_, _ = conn.Write(append(h, "GET "+tokenPath+" HTTP/1.1\r\nHost: metadata.google.internal\r\nMetadata-Flavor: Google\r\n\r\n"...))
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	if resp, err := http.ReadResponse(bufio.NewReader(conn), nil); err == nil {
		t.Errorf("a header without a token was answered %d", resp.StatusCode)
	}
	if live := c.LiveTokens(time.Now()); len(live) != 0 {
		t.Errorf("tokens minted to forged headers: %v", live)
	}
}

// A workload's account host is keyed (#3388): the label of earlier
// releases, an unkeyed hash of the email anyone could compute, names
// nobody even when a resolver vouches for it; the keyed label is answered
// from any caller, as Cloud Run's workloads and Cloud Build's steps reach
// the server through cloudburrow-host.
func TestAccountHostsAreKeyed(t *testing.T) {
	c, dir := testCreds(t)
	const sa = "runner@demo.iam.gserviceaccount.com"
	sum := sha256.Sum256([]byte(sa))
	legacy := AccountHostPrefix + hex.EncodeToString(sum[:])[:16]
	keyed := c.AccountHostLabel(sa)
	addr := startServer(t, NewServer(c, "demo", "127.0.0.1", 0).WithAccounts(func(label string) (string, bool) {
		return sa, label == legacy || label == keyed
	}))
	if code, body, _ := metaGet(t, http.DefaultClient, addr, legacy+".cloudburrow-run.svc.cluster.local:9004", tokenPath); code == http.StatusOK {
		t.Errorf("the unkeyed label = %d %q, want refused", code, body)
	}
	code, body, _ := metaGet(t, http.DefaultClient, addr, keyed+".cloudburrow-run.svc.cluster.local:9004", tokenPath)
	if code != http.StatusOK {
		t.Fatalf("the keyed label = %d %q", code, body)
	}
	if got, _ := c.TokenAccount(tokenFrom(t, body), time.Now()); got != sa {
		t.Errorf("the keyed label's token is %q's, want %s's", got, sa)
	}
	// The key is the instance's, owner-only, and the same on the next up.
	fi, err := os.Stat(filepath.Join(dir, HostKeyFileName))
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("%s: %v %v, want 0600", HostKeyFileName, fi, err)
	}
	again, err := LoadOrCreate(dir, "demo", "http://127.0.0.1:9005/token")
	if err != nil {
		t.Fatal(err)
	}
	if again.AccountHostLabel(sa) != keyed || again.NodeRelayToken("k") != c.NodeRelayToken("k") {
		t.Error("the key changed between loads")
	}
	if other, _ := testCreds(t); other.AccountHostLabel(sa) == keyed {
		t.Error("two instances derive the same label")
	}
	// A label RegisterAccountHost issued is answered without a resolver.
	setAccountHostKey(c.hostKey())
	label := RegisterAccountHost("dataflow@demo.iam.gserviceaccount.com")
	addr2 := startServer(t, NewServer(c, "demo", "127.0.0.1", 0))
	if code, body, _ := metaGet(t, http.DefaultClient, addr2, label+":9007", emailPath); code != http.StatusOK || body != "dataflow@demo.iam.gserviceaccount.com" {
		t.Errorf("a registered label = %d %q", code, body)
	}
}
