package apiauth

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/health"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/metadata"
)

func useSelf(t *testing.T, s *Self) {
	t.Helper()
	UseSelf(s)
	t.Cleanup(func() { UseSelf(nil) })
}

// TestSelfSourceIsTheProcesssCredential (#3413): where up has set its own
// credential source, the Instance forms present it, and a call made as a
// service agent presents the agent's token (the instance's where there is
// none); another host gets nothing.
func TestSelfSourceIsTheProcesssCredential(t *testing.T) {
	useSelf(t, &Self{
		Instance: func(context.Context) string { return "owner-token" },
		Agent: func(_ context.Context, email string) string {
			if email == "service-1@gs-project-accounts.iam.gserviceaccount.com" {
				return "agent-token"
			}
			return ""
		},
	})
	seen := map[string]string{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen[r.URL.Path] = r.Header.Get("Authorization")
	}))
	defer srv.Close()
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen["other"] = r.Header.Get("Authorization")
	}))
	defer other.Close()
	c := InstanceHTTP(nil, srv.URL)
	get := func(ctx context.Context, u string) {
		t.Helper()
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
		resp, err := c.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
	}
	ctx := context.Background()
	get(ctx, srv.URL+"/instance")
	get(AsAgent(ctx, "service-1@gs-project-accounts.iam.gserviceaccount.com"), srv.URL+"/agent")
	get(AsAgent(ctx, "service-2@gs-project-accounts.iam.gserviceaccount.com"), srv.URL+"/noagent")
	get(ctx, other.URL+"/x")
	for k, want := range map[string]string{
		"/instance": "Bearer owner-token",
		"/agent":    "Bearer agent-token",
		"/noagent":  "Bearer owner-token",
		"other":     "",
	} {
		if seen[k] != want {
			t.Errorf("%s got %q; want %q", k, seen[k], want)
		}
	}
	if got := AgentToken(ctx, ""); got != "" {
		t.Errorf("AgentToken of no email = %q", got)
	}
}

// TestInstanceDialSendsOneCredential: a gRPC call presents the instance's
// credential, or the agent's for a call made AsAgent, once.
func TestInstanceDialSendsOneCredential(t *testing.T) {
	useSelf(t, &Self{
		Instance: func(context.Context) string { return "owner-token" },
		Agent:    func(context.Context, string) string { return "agent-token" },
	})
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var got [][]string
	s := grpc.NewServer(grpc.UnaryInterceptor(func(ctx context.Context, req any, _ *grpc.UnaryServerInfo, h grpc.UnaryHandler) (any, error) {
		md, _ := metadata.FromIncomingContext(ctx)
		got = append(got, md.Get("authorization"))
		return h(ctx, req)
	}))
	healthpb.RegisterHealthServer(s, health.NewServer())
	go func() { _ = s.Serve(l) }()
	defer s.Stop()
	conn, err := grpc.NewClient(l.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()), InstanceDial())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	hc := healthpb.NewHealthClient(conn)
	ctx := context.Background()
	if _, err := hc.Check(ctx, &healthpb.HealthCheckRequest{}); err != nil {
		t.Fatal(err)
	}
	if _, err := hc.Check(AsAgent(ctx, "service-1@gcp-sa-pubsub.iam.gserviceaccount.com"), &healthpb.HealthCheckRequest{}); err != nil {
		t.Fatal(err)
	}
	want := []string{"Bearer owner-token", "Bearer agent-token"}
	for i, g := range got {
		if strings.Join(g, ",") != want[i] {
			t.Errorf("call %d sent %q; want %q", i, g, want[i])
		}
	}
}
