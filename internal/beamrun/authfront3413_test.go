package beamrun

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/health"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/metadata"
)

// The job's auth fronts (#3413): every call of a job's clients reaches the
// instance with the job's token, and with nothing else changed.

const jobTok = "job-token-3413"

func testCredential(t *testing.T) *jobCredential {
	t.Helper()
	d := &Docker{Token: func(account string) (string, error) {
		if account != "sa@p.iam.gserviceaccount.com" {
			return "", errors.New("unexpected account " + account)
		}
		return jobTok, nil
	}}
	c, err := d.credential("p", "sa@p.iam.gserviceaccount.com")
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// recorder is an instance port that records each request's Authorization
// and Host.
type recorder struct {
	mu    sync.Mutex
	auth  []string
	hosts []string
	fwd   []string
}

func (rec *recorder) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	rec.mu.Lock()
	rec.auth = append(rec.auth, strings.Join(r.Header.Values("Authorization"), ","))
	rec.hosts = append(rec.hosts, r.Host)
	rec.fwd = append(rec.fwd, r.Header.Get("X-Forwarded-Host"))
	rec.mu.Unlock()
	_, _ = io.WriteString(w, "ok")
}

func (rec *recorder) last(t *testing.T) (auth, host, fwd string) {
	t.Helper()
	rec.mu.Lock()
	defer rec.mu.Unlock()
	if len(rec.auth) == 0 {
		t.Fatal("the instance's port got no request")
	}
	n := len(rec.auth) - 1
	return rec.auth[n], rec.hosts[n], rec.fwd[n]
}

func startFront(t *testing.T, target string, cred *jobCredential) *authFront {
	t.Helper()
	f, err := startAuthFront(map[string]string{"storage": target}, target, cred, t.Logf)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = f.Close() })
	return f
}

func get(t *testing.T, u string, header map[string]string) {
	t.Helper()
	req, err := http.NewRequest("GET", u, nil)
	if err != nil {
		t.Fatal(err)
	}
	for k, v := range header {
		if k == "Host" {
			req.Host = v
			continue
		}
		req.Header.Set(k, v)
	}
	resp, err := (&http.Client{Transport: &http.Transport{Proxy: nil}}).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("GET %s: status %d", u, resp.StatusCode)
	}
}

func TestAuthFrontAddsTheJobTokenOverHTTP1(t *testing.T) {
	rec := &recorder{}
	up := httptest.NewServer(rec)
	defer up.Close()
	f := startFront(t, up.Listener.Addr().String(), testCredential(t))

	get(t, "http://"+f.Addr()+"/storage/v1/b/x/o", map[string]string{
		"Host": "storage.googleapis.com", "X-Forwarded-Host": "storage.googleapis.com"})
	auth, host, fwd := rec.last(t)
	if auth != "Bearer "+jobTok {
		t.Errorf("Authorization %q, want the job's token", auth)
	}
	// The relay's Host and forwarding headers go on as they came.
	if host != "storage.googleapis.com" || fwd != "storage.googleapis.com" {
		t.Errorf("Host %q, X-Forwarded-Host %q: changed by the front", host, fwd)
	}
}

func TestAuthFrontReplacesTheOwnerLiteral(t *testing.T) {
	rec := &recorder{}
	up := httptest.NewServer(rec)
	defer up.Close()
	f := startFront(t, up.Listener.Addr().String(), testCredential(t))
	for _, owner := range []string{"Bearer owner", "bearer owner", "Bearer  owner "} {
		get(t, "http://"+f.Addr()+"/v1/projects/p:runQuery", map[string]string{"Authorization": owner})
		if auth, _, _ := rec.last(t); auth != "Bearer "+jobTok {
			t.Errorf("%q: Authorization %q, want the job's token", owner, auth)
		}
	}
}

func TestAuthFrontKeepsAnotherCredential(t *testing.T) {
	rec := &recorder{}
	up := httptest.NewServer(rec)
	defer up.Close()
	f := startFront(t, up.Listener.Addr().String(), testCredential(t))

	get(t, "http://"+f.Addr()+"/x", map[string]string{"Authorization": "Bearer someone-elses"})
	if auth, _, _ := rec.last(t); auth != "Bearer someone-elses" {
		t.Errorf("Authorization %q, want the caller's own bearer", auth)
	}
	get(t, "http://"+f.Addr()+"/v2/", map[string]string{"Authorization": "Basic b2F1dGgyYWNjZXNzdG9rZW46eA=="})
	if auth, _, _ := rec.last(t); auth != "Basic b2F1dGgyYWNjZXNzdG9rZW46eA==" {
		t.Errorf("Authorization %q, want the caller's Basic credential", auth)
	}
	// An access_token system parameter is a credential too: none added.
	get(t, "http://"+f.Addr()+"/x?access_token=theirs", nil)
	if auth, _, _ := rec.last(t); auth != "" {
		t.Errorf("Authorization %q added to a request with access_token", auth)
	}
}

// authCapture is a gRPC server's record of each call's authorization.
type authCapture struct {
	mu   sync.Mutex
	seen []string
}

func (c *authCapture) unary(ctx context.Context, req any, info *grpc.UnaryServerInfo, h grpc.UnaryHandler) (any, error) {
	md, _ := metadata.FromIncomingContext(ctx)
	c.mu.Lock()
	c.seen = append(c.seen, strings.Join(md.Get("authorization"), ","))
	c.mu.Unlock()
	return h(ctx, req)
}

func (c *authCapture) last() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.seen) == 0 {
		return "<no call>"
	}
	return c.seen[len(c.seen)-1]
}

type staticAuth string

func (s staticAuth) GetRequestMetadata(context.Context, ...string) (map[string]string, error) {
	return map[string]string{"authorization": string(s)}, nil
}
func (staticAuth) RequireTransportSecurity() bool { return false }

func TestAuthFrontAddsTheJobTokenOverH2CGRPC(t *testing.T) {
	capture := &authCapture{}
	gs := grpc.NewServer(grpc.UnaryInterceptor(capture.unary))
	healthpb.RegisterHealthServer(gs, health.NewServer())
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = gs.Serve(ln) }()
	defer gs.Stop()
	f := startFront(t, ln.Addr().String(), testCredential(t))

	call := func(opts ...grpc.DialOption) {
		t.Helper()
		conn, err := grpc.NewClient(f.Addr(), append([]grpc.DialOption{grpc.WithTransportCredentials(insecure.NewCredentials())}, opts...)...)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		resp, err := healthpb.NewHealthClient(conn).Check(ctx, &healthpb.HealthCheckRequest{})
		if err != nil {
			t.Fatalf("a gRPC call through the front: %v", err)
		}
		if resp.Status != healthpb.HealthCheckResponse_SERVING {
			t.Fatalf("status %v", resp.Status)
		}
	}
	call()
	if got := capture.last(); got != "Bearer "+jobTok {
		t.Errorf("no credential: authorization %q, want the job's token", got)
	}
	call(grpc.WithPerRPCCredentials(staticAuth("Bearer owner")))
	if got := capture.last(); got != "Bearer "+jobTok {
		t.Errorf("Bearer owner: authorization %q, want the job's token", got)
	}
	call(grpc.WithPerRPCCredentials(staticAuth("Bearer someone-elses")))
	if got := capture.last(); got != "Bearer someone-elses" {
		t.Errorf("another bearer: authorization %q, want it kept", got)
	}
}

// A front reaches its one instance address: a request naming another host
// (an absolute URL, a Host header) still goes there, and a front of an
// address that is not the instance's is never started.
func TestAuthFrontReachesOnlyTheInstance(t *testing.T) {
	var elsewhere atomic.Int32
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { elsewhere.Add(1) }))
	defer other.Close()
	rec := &recorder{}
	up := httptest.NewServer(rec)
	defer up.Close()
	f := startFront(t, up.Listener.Addr().String(), testCredential(t))

	// An absolute-form request for the other server, sent to the front
	// as to a forward proxy.
	front := "http://" + f.Addr()
	proxied := &http.Client{Transport: &http.Transport{Proxy: func(*http.Request) (*url.URL, error) { return url.Parse(front) }}}
	resp, err := proxied.Get(other.URL + "/steal")
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	get(t, front+"/x", map[string]string{"Host": other.Listener.Addr().String()})
	if n := elsewhere.Load(); n != 0 {
		t.Errorf("the front reached a server that is not the instance's %d times", n)
	}
	if len(rec.auth) != 2 {
		t.Errorf("the instance's port got %d requests, want 2", len(rec.auth))
	}
	// CONNECT tunnels nothing.
	conn, err := net.Dial("tcp", f.Addr())
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.WriteString(conn, "CONNECT "+other.Listener.Addr().String()+" HTTP/1.1\r\nHost: "+other.Listener.Addr().String()+"\r\n\r\n")
	buf := make([]byte, 64)
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	n, _ := conn.Read(buf)
	_ = conn.Close()
	if !strings.Contains(string(buf[:n]), " 405 ") || elsewhere.Load() != 0 {
		t.Errorf("CONNECT answered %q", buf[:n])
	}

	live := map[string]string{"storage": up.Listener.Addr().String()}
	if _, err := startAuthFront(live, other.Listener.Addr().String(), testCredential(t), t.Logf); err == nil {
		t.Error("a front of an address that is not the instance's started")
	}
	if _, err := startAuthFront(live, "", testCredential(t), t.Logf); err == nil {
		t.Error("a front of no address started")
	}
	// jobNetwork fronts the instance's ports, never the private services
	// or the VPC tunnel (their targets are not live's).
	fronted, stop, err := authFronts(live, []string{live["storage"], other.Listener.Addr().String()}, map[int]bool{0: true}, testCredential(t), t.Logf)
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	if fronted[0] == live["storage"] || fronted[1] != other.Listener.Addr().String() {
		t.Errorf("authFronts: %v", fronted)
	}
}

// The job's token is lent to its own clients, not to a page in a browser.
func TestAuthFrontRefusesACrossSitePage(t *testing.T) {
	rec := &recorder{}
	up := httptest.NewServer(rec)
	defer up.Close()
	f := startFront(t, up.Listener.Addr().String(), testCredential(t))
	req, _ := http.NewRequest("POST", "http://"+f.Addr()+"/upload", strings.NewReader("x"))
	req.Header.Set("Origin", "https://evil.example")
	req.Header.Set("Sec-Fetch-Site", "cross-site")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden || len(rec.auth) != 0 {
		t.Errorf("a cross-site page's request: status %d, %d reached the instance", resp.StatusCode, len(rec.auth))
	}
}

// No credential, no job: never a stand-in token.
func TestJobWithoutATokenFails(t *testing.T) {
	if _, err := (&Docker{}).credential("p", ""); !errors.Is(err, errNoCredential) {
		t.Errorf("no Token: %v, want errNoCredential", err)
	}
	empty := &Docker{Token: func(string) (string, error) { return "", nil }}
	if _, err := empty.credential("p", ""); !errors.Is(err, errNoCredential) {
		t.Errorf("an empty token: %v, want errNoCredential", err)
	}
	failing := &Docker{Token: func(string) (string, error) { return "", errors.New("account disabled") }}
	if _, err := failing.credential("p", ""); err == nil || !strings.Contains(err.Error(), "account disabled") {
		t.Errorf("a failed mint: %v", err)
	}
	// The default account is the project's Compute Engine default.
	var asked string
	d := &Docker{Token: func(a string) (string, error) { asked = a; return "t", nil }}
	if _, err := d.credential("p", ""); err != nil || !strings.HasSuffix(asked, "-compute@developer.gserviceaccount.com") {
		t.Errorf("default account %q, %v", asked, err)
	}
	// jobNetwork fails before it starts anything.
	live := map[string]string{"storage": "127.0.0.1:1"}
	if _, stop, err := (&Docker{}).jobNetwork(context.Background(), "n", "r", t.TempDir(), "img", "l", live, nil, ""); !errors.Is(err, errNoCredential) {
		t.Errorf("jobNetwork without a credential: %v", err)
	} else {
		stop()
	}
	// And the clients hold no token at all.
	env := strings.Join((&Docker{}).clientEnv(Job{Project: "p"}, t.TempDir(), "10.0.0.2"), " ")
	if strings.Contains(env, "CB_ACCESS_TOKEN") || strings.Contains(env, "cloudburrow-dataflow") {
		t.Errorf("clientEnv carries a token: %s", env)
	}
	// A front whose mint fails refuses the call rather than sending it
	// without one.
	rec := &recorder{}
	up := httptest.NewServer(rec)
	defer up.Close()
	calls := 0
	c := &jobCredential{account: "a", now: time.Now, refresh: time.Hour, mint: func(string) (string, error) {
		calls++
		if calls == 1 {
			return "first", nil
		}
		return "", errors.New("gone")
	}}
	if _, err := c.token(); err != nil {
		t.Fatal(err)
	}
	c.refresh = 0
	f := startFront(t, up.Listener.Addr().String(), c)
	resp, err := http.Get("http://" + f.Addr() + "/x")
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized || len(rec.auth) != 0 {
		t.Errorf("a failed mint: status %d, %d reached the instance", resp.StatusCode, len(rec.auth))
	}
}

// The token is minted again at half its life.
func TestJobCredentialRefreshes(t *testing.T) {
	now := time.Unix(1000, 0)
	n := 0
	c := &jobCredential{account: "a", now: func() time.Time { return now }, refresh: 30 * time.Minute,
		mint: func(string) (string, error) { n++; return "t" + string(rune('0'+n)), nil }}
	a, _ := c.token()
	now = now.Add(29 * time.Minute)
	b, _ := c.token()
	now = now.Add(2 * time.Minute)
	d, _ := c.token()
	if a != "t1" || b != "t1" || d != "t2" {
		t.Errorf("tokens %q %q %q, want t1 t1 t2", a, b, d)
	}
}
