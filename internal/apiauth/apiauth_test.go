package apiauth_test

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/net/http2"
	"golang.org/x/net/http2/h2c"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/health"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	"github.com/cloudburrow/cloudburrow/internal/apiauth"
	"github.com/cloudburrow/cloudburrow/internal/apiauth/apiauthtest"
	"github.com/cloudburrow/cloudburrow/internal/apienable"
	"github.com/cloudburrow/cloudburrow/internal/iamcheck"
)

const good = "good-token"

func init() {
	apiauth.Use(func(_ context.Context, tok string) bool { return tok == good })
}

func ok() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte("served")) })
}

type errBody struct {
	Error struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
		Status  string `json:"status"`
		Errors  []struct {
			Reason, Message string
		} `json:"errors"`
		Details []map[string]any `json:"details"`
	} `json:"error"`
}

func TestWrapJSON(t *testing.T) {
	h := apiauth.Wrap(ok(), apiauth.Options{Service: "tasks.googleapis.com",
		Open:   func(r *http.Request) bool { return r.URL.Path == "/healthz" },
		Method: func(*http.Request) string { return "google.cloud.tasks.v2.CloudTasks.ListQueues" }})
	for _, tc := range []struct {
		name, path, auth string
		want             int
		missing          bool
	}{
		{"no credential", "/v2/projects/p/locations/l/queues", "", 401, true},
		{"not bearer", "/v2/projects/p/locations/l/queues", "Basic Zm9vOmJhcg==", 401, false},
		{"unknown token", "/v2/projects/p/locations/l/queues", "Bearer nope", 401, false},
		{"the string owner", "/v2/projects/p/locations/l/queues", "Bearer owner", 401, false},
		{"accepted", "/v2/projects/p/locations/l/queues", "Bearer " + good, 200, false},
		{"lower-case scheme", "/v2/projects/p/locations/l/queues", "bearer " + good, 200, false},
		{"access_token parameter", "/v2/projects/p/locations/l/queues?access_token=" + good, "", 200, false},
		{"bad access_token", "/v2/projects/p/locations/l/queues?access_token=x", "", 401, false},
		{"open path", "/healthz", "", 200, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodGet, tc.path, nil)
			if tc.auth != "" {
				r.Header.Set("Authorization", tc.auth)
			}
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			if w.Code != tc.want {
				t.Fatalf("code = %d; want %d (%s)", w.Code, tc.want, w.Body)
			}
			if tc.want != 401 {
				return
			}
			if got := w.Header().Get("WWW-Authenticate"); !strings.HasPrefix(got, "Bearer") {
				t.Errorf("WWW-Authenticate = %q", got)
			}
			var b errBody
			if err := json.Unmarshal(w.Body.Bytes(), &b); err != nil {
				t.Fatal(err)
			}
			if b.Error.Status != "UNAUTHENTICATED" || b.Error.Code != 401 {
				t.Errorf("body = %+v", b.Error)
			}
			prefix := "Request had invalid authentication credentials."
			if tc.missing {
				prefix = "Request is missing required authentication credential."
			}
			if !strings.HasPrefix(b.Error.Message, prefix) {
				t.Errorf("message = %q; want prefix %q", b.Error.Message, prefix)
			}
			if tc.missing {
				if len(b.Error.Details) != 1 || b.Error.Details[0]["reason"] != "CREDENTIALS_MISSING" {
					t.Fatalf("details = %v", b.Error.Details)
				}
				md, _ := b.Error.Details[0]["metadata"].(map[string]any)
				if md["service"] != "tasks.googleapis.com" || md["method"] != "google.cloud.tasks.v2.CloudTasks.ListQueues" {
					t.Errorf("metadata = %v", md)
				}
			}
		})
	}
}

func TestWrapPreflightServed(t *testing.T) {
	h := apiauth.Wrap(ok(), apiauth.Options{})
	r := httptest.NewRequest(http.MethodOptions, "/v1/x", nil)
	r.Header.Set("Access-Control-Request-Method", "POST")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != 200 {
		t.Fatalf("preflight = %d", w.Code)
	}
	// An OPTIONS that is not a preflight is checked like any request.
	w = httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodOptions, "/v1/x", nil))
	if w.Code != 401 {
		t.Fatalf("bare OPTIONS = %d; want 401", w.Code)
	}
}

func TestWrapV1Envelope(t *testing.T) {
	h := apiauth.Wrap(ok(), apiauth.Options{Service: "compute.googleapis.com", Envelope: apiauth.V1Envelope})
	for _, tc := range []struct {
		auth, reason string
	}{{"", "required"}, {"Bearer bad", "authError"}} {
		r := httptest.NewRequest(http.MethodGet, "/compute/v1/projects/p/zones", nil)
		if tc.auth != "" {
			r.Header.Set("Authorization", tc.auth)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		var b errBody
		_ = json.Unmarshal(w.Body.Bytes(), &b)
		if w.Code != 401 || len(b.Error.Errors) != 1 || b.Error.Errors[0].Reason != tc.reason || b.Error.Status != "UNAUTHENTICATED" {
			t.Errorf("%q: %d %s", tc.auth, w.Code, w.Body)
		}
	}
}

// serveGRPC serves a gRPC health server behind Wrap over h2c, as the
// service ports do, and dials it.
func serveGRPC(t *testing.T, opts ...grpc.DialOption) healthpb.HealthClient {
	t.Helper()
	g := grpc.NewServer()
	healthpb.RegisterHealthServer(g, health.NewServer())
	h := apiauth.Wrap(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { g.ServeHTTP(w, r) }),
		apiauth.Options{Service: "example.googleapis.com"})
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: h2c.NewHandler(h, &http2.Server{}), ReadHeaderTimeout: 5 * time.Second}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	conn, err := grpc.NewClient(ln.Addr().String(), append([]grpc.DialOption{grpc.WithTransportCredentials(insecure.NewCredentials())}, opts...)...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return healthpb.NewHealthClient(conn)
}

func TestWrapGRPC(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	_, err := serveGRPC(t).Check(ctx, &healthpb.HealthCheckRequest{})
	st, _ := status.FromError(err)
	if st.Code() != codes.Unauthenticated || !strings.HasPrefix(st.Message(), "Request is missing required authentication credential.") {
		t.Fatalf("no credential: %v", err)
	}
	var info *errdetails.ErrorInfo
	for _, d := range st.Details() {
		if e, ok := d.(*errdetails.ErrorInfo); ok {
			info = e
		}
	}
	if info == nil || info.GetReason() != "CREDENTIALS_MISSING" || info.GetMetadata()["method"] != "grpc.health.v1.Health.Check" ||
		info.GetMetadata()["service"] != "example.googleapis.com" {
		t.Errorf("ErrorInfo = %v", info)
	}

	// A stream is refused the same way.
	wc, err := serveGRPC(t).Watch(ctx, &healthpb.HealthCheckRequest{})
	if err == nil {
		_, err = wc.Recv()
	}
	if status.Code(err) != codes.Unauthenticated {
		t.Errorf("Watch without a credential: %v", err)
	}

	if _, err := serveGRPC(t, grpc.WithPerRPCCredentials(bearer("nope"))).Check(ctx, &healthpb.HealthCheckRequest{}); status.Code(err) != codes.Unauthenticated ||
		!strings.HasPrefix(status.Convert(err).Message(), "Request had invalid authentication credentials.") {
		t.Errorf("bad credential: %v", err)
	}
	if _, err := serveGRPC(t, grpc.WithPerRPCCredentials(bearer(good))).Check(ctx, &healthpb.HealthCheckRequest{}); err != nil {
		t.Errorf("accepted credential: %v", err)
	}
	if _, err := serveGRPC(t, apiauthtest.DialOption()).Check(ctx, &healthpb.HealthCheckRequest{}); err != nil {
		t.Errorf("apiauthtest's credential: %v", err)
	}
}

func TestInterceptors(t *testing.T) {
	g := grpc.NewServer(grpc.ChainUnaryInterceptor(apiauth.UnaryInterceptor("example.googleapis.com", nil)),
		grpc.ChainStreamInterceptor(apiauth.StreamInterceptor("example.googleapis.com", nil)))
	healthpb.RegisterHealthServer(g, health.NewServer())
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = g.Serve(ln) }()
	t.Cleanup(g.Stop)
	dial := func(opts ...grpc.DialOption) healthpb.HealthClient {
		c, err := grpc.NewClient(ln.Addr().String(), append([]grpc.DialOption{grpc.WithTransportCredentials(insecure.NewCredentials())}, opts...)...)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = c.Close() })
		return healthpb.NewHealthClient(c)
	}
	ctx := context.Background()
	if _, err := dial().Check(ctx, &healthpb.HealthCheckRequest{}); status.Code(err) != codes.Unauthenticated {
		t.Errorf("no credential: %v", err)
	}
	if _, err := dial(grpc.WithPerRPCCredentials(bearer(good))).Check(ctx, &healthpb.HealthCheckRequest{}); err != nil {
		t.Errorf("accepted: %v", err)
	}
}

type bearer string

func (b bearer) GetRequestMetadata(context.Context, ...string) (map[string]string, error) {
	return map[string]string{"authorization": "Bearer " + string(b)}, nil
}
func (bearer) RequireTransportSecurity() bool { return false }

func TestRemoteCaches(t *testing.T) {
	var asked atomic.Int32
	host := httptest.NewServer(iamcheck.CredentialHandler(func(tok string) bool {
		asked.Add(1)
		return tok == "minted"
	}))
	defer host.Close()
	v := apiauth.Remote(host.URL)
	ctx := context.Background()
	for i := 0; i < 3; i++ {
		if !v(ctx, "minted") {
			t.Fatal("refused a token the host accepts")
		}
		if v(ctx, "forged") {
			t.Fatal("accepted a token the host refuses")
		}
	}
	if n := asked.Load(); n != 2 {
		t.Errorf("host asked %d times; want 2 (one per token)", n)
	}
	// A host that cannot be reached refuses.
	if apiauth.Remote("http://127.0.0.1:1")(ctx, "minted") {
		t.Error("an unreachable host accepted")
	}
}

// TestRemoteKeepsNoRefusalOfASilentHost (#3413): a host that does not
// answer refuses the call, but once it answers the same token is judged at
// once, not refused for as long as a refusal is kept. The fronts' first
// callers (up's own pollers) come before the host serves.
func TestRemoteKeepsNoRefusalOfASilentHost(t *testing.T) {
	var up atomic.Bool
	check := iamcheck.CredentialHandler(func(tok string) bool { return tok == "minted" })
	host := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !up.Load() {
			http.Error(w, "starting", http.StatusServiceUnavailable)
			return
		}
		check.ServeHTTP(w, r)
	}))
	defer host.Close()
	v := apiauth.Remote(host.URL)
	ctx := context.Background()
	if v(ctx, "minted") {
		t.Fatal("a host that did not answer accepted")
	}
	up.Store(true)
	if !v(ctx, "minted") {
		t.Error("the owner's token was refused after the host began to answer")
	}
	if v(ctx, "forged") {
		t.Error("accepted a token the host refuses")
	}
}

func TestNoVerifierRefuses(t *testing.T) {
	apiauth.Use(nil)
	defer apiauth.Use(func(_ context.Context, tok string) bool { return tok == good })
	if apiauth.Accepts(context.Background(), good) {
		t.Fatal("accepted with no verifier")
	}
}

type keyFunc func(apienable.KeyCall) *apienable.Refusal

func (f keyFunc) CheckKey(_ context.Context, c apienable.KeyCall) *apienable.Refusal { return f(c) }

// A key is judged before the credential, as Google's front end judges it
// (#3413): a key restricted to another API is API_KEY_SERVICE_BLOCKED with
// no credential too, and a key that passes is not asked about again by
// the Gate inside.
func TestWrapChecksTheKeyFirst(t *testing.T) {
	var asked atomic.Int32
	apienable.UseKeys(keyFunc(func(c apienable.KeyCall) *apienable.Refusal {
		asked.Add(1)
		if c.Key == "storage-only" && c.Service != "storage.googleapis.com" {
			return &apienable.Refusal{HTTP: 403, Status: "PERMISSION_DENIED", Reason: "API_KEY_SERVICE_BLOCKED",
				Message: "Requests to this API " + c.Service + " are blocked."}
		}
		return nil
	}))
	t.Cleanup(func() { apienable.UseKeys(nil) })
	h := apiauth.Wrap(apienable.Gate(nil, "pubsub.googleapis.com", ok()), apiauth.Options{Service: "pubsub.googleapis.com"})
	for _, tc := range []struct {
		name, key, auth string
		want            int
		reason          string
		asks            int32
	}{
		{"blocked key, no credential", "storage-only", "", 403, "API_KEY_SERVICE_BLOCKED", 1},
		{"blocked key, credential", "storage-only", "Bearer " + good, 403, "API_KEY_SERVICE_BLOCKED", 1},
		{"allowed key, no credential", "any", "", 401, "CREDENTIALS_MISSING", 1},
		{"allowed key, credential", "any", "Bearer " + good, 200, "", 1},
		{"no key, credential", "", "Bearer " + good, 200, "", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			asked.Store(0)
			r := httptest.NewRequest(http.MethodGet, "/v1/projects/p/topics", nil)
			if tc.key != "" {
				r.Header.Set("X-Goog-Api-Key", tc.key)
			}
			if tc.auth != "" {
				r.Header.Set("Authorization", tc.auth)
			}
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			if w.Code != tc.want {
				t.Fatalf("code = %d; want %d (%s)", w.Code, tc.want, w.Body)
			}
			if tc.reason != "" && !strings.Contains(w.Body.String(), tc.reason) {
				t.Errorf("body = %s; want %s", w.Body, tc.reason)
			}
			if got := asked.Load(); got != tc.asks {
				t.Errorf("key checked %d times; want %d", got, tc.asks)
			}
		})
	}
}

// The interceptors judge the key first too.
func TestInterceptorsCheckTheKeyFirst(t *testing.T) {
	apienable.UseKeys(keyFunc(func(c apienable.KeyCall) *apienable.Refusal {
		return &apienable.Refusal{HTTP: 403, Status: "PERMISSION_DENIED", Reason: "API_KEY_SERVICE_BLOCKED", Message: "blocked"}
	}))
	t.Cleanup(func() { apienable.UseKeys(nil) })
	g := grpc.NewServer(grpc.ChainUnaryInterceptor(apiauth.UnaryInterceptor("example.googleapis.com", nil)))
	healthpb.RegisterHealthServer(g, health.NewServer())
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = g.Serve(ln) }()
	t.Cleanup(g.Stop)
	c, err := grpc.NewClient(ln.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	ctx := metadata.AppendToOutgoingContext(context.Background(), "x-goog-api-key", "k")
	if _, err := healthpb.NewHealthClient(c).Check(ctx, &healthpb.HealthCheckRequest{}); status.Code(err) != codes.PermissionDenied {
		t.Errorf("blocked key with no credential: %v; want PERMISSION_DENIED", err)
	}
}
