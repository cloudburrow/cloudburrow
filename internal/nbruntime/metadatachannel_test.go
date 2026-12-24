package nbruntime

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/vmrelay"
)

// metadataGet sends a metadata request on c, begun with header when it
// is not nil, and returns the response's status and body, or an error
// when the server closed the connection unanswered.
func metadataGet(t *testing.T, addr string, header []byte, path string) (int, string, error) {
	t.Helper()
	c, err := net.DialTimeout("tcp", addr, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(15 * time.Second))
	if header != nil {
		if _, err := c.Write(header); err != nil {
			return 0, "", err
		}
	}
	req, _ := http.NewRequest(http.MethodGet, "http://metadata.google.internal"+path, nil)
	req.Header.Set("Metadata-Flavor", "Google")
	if err := req.Write(c); err != nil {
		return 0, "", err
	}
	resp, err := http.ReadResponse(bufio.NewReader(c), req)
	if err != nil {
		return 0, "", err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b), nil
}

func relayHeader(src string, token string) []byte {
	return vmrelay.Encode(vmrelay.Header{Src: netip.MustParseAddrPort(src), Dst: netip.MustParseAddrPort("172.30.0.2:8082"), Token: token})
}

// A Workbench instance's metadata server (#3398) answers its own notebook
// alone, as a Compute Engine VM's answers only that VM: a connection the
// instance's relay carries, begun with the relay's PROXY header (its
// token, the notebook's address), is served the instance's service
// account's token; a local process's plain connection, a connection with
// another token (a pod, or anything that is not the relay), and one from
// another address (a container that reached the relay over Docker's
// default bridge) are closed unanswered, not even the project answered.
func TestJupyterMetadataAnswersOnlyItsNotebook(t *testing.T) {
	jl := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/kernels", "/api/terminals":
			_, _ = io.WriteString(w, `[]`)
		default:
			_, _ = io.WriteString(w, `{}`)
		}
	}))
	defer jl.Close()
	bin, calls := fakeJupyterDocker(t, jl.URL)
	var minted atomic.Value
	m := &Manager{Instance: "w1", Docker: bin, Owner: "cloudburrow-local@p.iam.gserviceaccount.com", BigQuery: func() string { return "127.0.0.1:9050" }}
	defer m.Close()
	key := "workbench/projects/p/locations/us-central1-a/instances/one"
	const sa = "nb-sa@p.iam.gserviceaccount.com"
	m.ConnectWith(key, "p", Options{IdleDisabled: true, Jupyter: &Jupyter{Volume: "cb-workbench-1", Name: "one", ID: "1", Account: sa,
		Mint: func(a string) (string, error) { minted.Store(a); return "tok-for-" + a, nil }}})
	waitState(t, m, key, StateConnected)

	b, _ := os.ReadFile(calls)
	port := regexp.MustCompile(`8082=proxy:host\.docker\.internal:(\d+)`).FindStringSubmatch(string(b))
	if port == nil {
		t.Fatalf("no proxied metadata relay in:\n%s", b)
	}
	addr := "127.0.0.1:" + port[1]
	rt, _ := os.ReadFile(calls + ".relay-token")
	token := strings.TrimSpace(string(rt))
	const tokenPath = "/computeMetadata/v1/instance/service-accounts/default/token"

	// The notebook (172.30.0.3, the fake's inspect), through its relay:
	// its own account's token.
	code, body, err := metadataGet(t, addr, relayHeader("172.30.0.3:40000", token), tokenPath)
	var tr struct {
		AccessToken string `json:"access_token"`
	}
	if err != nil || code != http.StatusOK || json.Unmarshal([]byte(body), &tr) != nil || tr.AccessToken != "tok-for-"+sa {
		t.Fatalf("the notebook's token request = %d %q %v, want its service account's token", code, body, err)
	}
	if got, _ := minted.Load().(string); got != sa {
		t.Errorf("minted for %q, want the instance's service account %s", got, sa)
	}
	if code, body, err := metadataGet(t, addr, relayHeader("172.30.0.3:40001", token), "/computeMetadata/v1/project/project-id"); err != nil || code != 200 || body != "p" {
		t.Errorf("the notebook's project-id = %d %q %v", code, body, err)
	}

	for _, c := range []struct {
		why    string
		header []byte
		path   string
	}{
		{"a local process (no PROXY header)", nil, tokenPath},
		{"a local process, for the project alone", nil, "/computeMetadata/v1/project/project-id"},
		{"a pod or process with another token", relayHeader("172.30.0.3:40002", strings.Repeat("0", 64)), tokenPath},
		{"a node relay's token shape (cluster:hmac)", relayHeader("172.30.0.3:40003", "cloudburrow-demo:"+token), tokenPath},
		{"no token", vmrelay.Encode(vmrelay.Header{Src: netip.MustParseAddrPort("172.30.0.3:40004"), Dst: netip.MustParseAddrPort("172.30.0.2:8082")}), tokenPath},
		{"another container through the relay (the default bridge)", relayHeader("172.17.0.9:40005", token), tokenPath},
	} {
		minted.Store("")
		if code, body, err := metadataGet(t, addr, c.header, c.path); err == nil {
			t.Errorf("%s: served %d %q, want the connection closed", c.why, code, body)
		}
		if got, _ := minted.Load().(string); got != "" {
			t.Errorf("%s: a token was minted for %q", c.why, got)
		}
	}
}

// The instance's own account's token is never served (#3398), whatever
// account the instance names: a Workbench instance whose service account
// is the CloudBurrow instance's own (an account created with its ID) is
// refused a token and an identity token, and nothing is minted.
func TestJupyterMetadataNeverMintsTheOwnersToken(t *testing.T) {
	const owner = "cloudburrow-local@p.iam.gserviceaccount.com"
	for _, account := range []string{owner, "CloudBurrow-Local@p.iam.gserviceaccount.com"} {
		calls := 0
		m := &Manager{Owner: owner}
		s := &session{project: "p", opts: Options{Jupyter: &Jupyter{Name: "one", ID: "7", Account: account,
			Mint:   func(a string) (string, error) { calls++; return "tok:" + a, nil },
			MintID: func(a string, _ map[string]any) (string, error) { calls++; return "id:" + a, nil }}}}
		srv := httptest.NewServer(m.metadataHandler(s))
		for _, path := range []string{
			"/computeMetadata/v1/instance/service-accounts/default/token",
			"/computeMetadata/v1/instance/service-accounts/" + account + "/token",
			"/computeMetadata/v1/instance/service-accounts/default/identity?audience=https://x.example",
		} {
			req, _ := http.NewRequest(http.MethodGet, srv.URL+path, nil)
			req.Header.Set("Metadata-Flavor", "Google")
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			b, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			if resp.StatusCode != http.StatusForbidden || strings.Contains(string(b), "tok:") || strings.Contains(string(b), "id:") {
				t.Errorf("%s as %s = %d %q, want 403", path, account, resp.StatusCode, b)
			}
		}
		srv.Close()
		if calls != 0 {
			t.Errorf("%s: minted %d tokens for the owner's account", account, calls)
		}
	}
	// Another account is still served its own.
	m := &Manager{Owner: owner}
	s := &session{project: "p", opts: Options{Jupyter: &Jupyter{Account: "sa@p.iam.gserviceaccount.com",
		Mint: func(a string) (string, error) { return "tok:" + a, nil }}}}
	srv := httptest.NewServer(m.metadataHandler(s))
	defer srv.Close()
	req, _ := http.NewRequest(http.MethodGet, srv.URL+"/computeMetadata/v1/instance/service-accounts/default/token", nil)
	req.Header.Set("Metadata-Flavor", "Google")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || !strings.Contains(string(b), "tok:sa@p.iam.gserviceaccount.com") {
		t.Errorf("the instance's own service account = %d %q", resp.StatusCode, b)
	}
}

// The image's relay.py writes the PROXY header the listener reads: the
// client's address, the token from CB_RELAY_TOKEN (taken out of its
// environment), for a proxy: target alone; and it refuses to start a
// proxied target without a token.
func TestRelayPyProxyHeader(t *testing.T) {
	py, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 is not installed")
	}
	dir := t.TempDir()
	script := filepath.Join(dir, "relay.py")
	src, err := context_.ReadFile("image/relay.py")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(script, src, 0o644); err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	peer := newNotebookPeer()
	peer.set(netip.MustParseAddr("127.0.0.1"))
	const token = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	rl := newRelayedListener(ln, token, peer)
	m := &Manager{}
	s := &session{project: "p", opts: Options{Jupyter: &Jupyter{Mint: func(a string) (string, error) { return "tok:" + a, nil }}}}
	srv := &http.Server{Handler: m.metadataHandler(s), ReadHeaderTimeout: 10 * time.Second}
	go func() { _ = srv.Serve(rl) }()
	defer srv.Close()

	// A port for the relay in the workers' range.
	var relayPort int
	for p := 20000 + int(time.Now().UnixNano()%11000); ; p++ {
		l, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", p))
		if err == nil {
			l.Close()
			relayPort = p
			break
		}
	}
	// Without a token, a proxied target is refused.
	cmd := exec.Command(py, "-I", script, fmt.Sprintf("%d=proxy:%s", relayPort, ln.Addr()))
	cmd.Env = []string{"PATH=" + os.Getenv("PATH")}
	if out, err := cmd.CombinedOutput(); err == nil || !strings.Contains(string(out), "CB_RELAY_TOKEN") {
		t.Errorf("relay.py with no token = %v %q, want a refusal", err, out)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cmd = exec.CommandContext(ctx, py, "-I", script, fmt.Sprintf("%d=proxy:%s", relayPort, ln.Addr()))
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "CB_RELAY_TOKEN=" + token}
	stdout, _ := cmd.StdoutPipe()
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { cancel(); _ = cmd.Wait() }()
	if line, err := bufio.NewReader(stdout).ReadString('\n'); err != nil || strings.TrimSpace(line) != "ready" {
		t.Fatalf("relay.py: %q %v", line, err)
	}
	resp, err := (&http.Client{Timeout: 15 * time.Second}).Do(func() *http.Request {
		req, _ := http.NewRequest(http.MethodGet, fmt.Sprintf("http://127.0.0.1:%d/computeMetadata/v1/instance/service-accounts/default/token", relayPort), nil)
		req.Header.Set("Metadata-Flavor", "Google")
		return req
	}())
	if err != nil {
		t.Fatalf("through relay.py: %v", err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || !strings.Contains(string(b), "tok:") {
		t.Errorf("through relay.py = %d %q, want the token", resp.StatusCode, b)
	}
}
