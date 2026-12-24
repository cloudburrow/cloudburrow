package grpc

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/health"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/status"

	"github.com/cloudburrow/cloudburrow/internal/apiauth/apiauthtest"
)

// Every call to a server on this transport needs a credential the
// instance issued (#3413), gRPC and JSON alike, on a server with a JSON
// API and on one without; Authenticate's open requests are served
// without one.
func TestEveryCallNeedsACredential(t *testing.T) {
	ctx := context.Background()
	apiauthtest.Token()
	for _, withJSON := range []bool{true, false} {
		s := New("127.0.0.1:0")
		if withJSON {
			s.ServeHTTP(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "json") }))
			s.Authenticate("example.googleapis.com", func(r *http.Request) bool { return r.URL.Path == "/open" }, nil)
		}
		if err := s.Register(func(g *grpc.Server) { healthpb.RegisterHealthServer(g, health.NewServer()) }); err != nil {
			t.Fatal(err)
		}
		if err := s.Start(ctx); err != nil {
			t.Fatal(err)
		}
		defer s.Stop(ctx)

		bare, err := grpc.NewClient(s.Addr(), grpc.WithTransportCredentials(insecure.NewCredentials()))
		if err != nil {
			t.Fatal(err)
		}
		defer bare.Close()
		_, err = healthpb.NewHealthClient(bare).Check(ctx, &healthpb.HealthCheckRequest{})
		if status.Code(err) != codes.Unauthenticated || !strings.HasPrefix(status.Convert(err).Message(), "Request is missing required authentication credential.") {
			t.Errorf("json=%v: gRPC without a credential = %v; want UNAUTHENTICATED", withJSON, err)
		}
		if !withJSON {
			continue
		}
		resp, err := http.Get("http://" + s.Addr() + "/v2/anything")
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized || !strings.Contains(string(b), `"status":"UNAUTHENTICATED"`) ||
			!strings.Contains(string(b), `"service":"example.googleapis.com"`) {
			t.Errorf("JSON without a credential = %d %s; want 401", resp.StatusCode, b)
		}
		resp, err = http.Get("http://" + s.Addr() + "/open")
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Errorf("an open path = %d; want 200", resp.StatusCode)
		}
	}
}

// A JSON call refused for want of a credential names the API and method
// NameJSON gives it, as Google's ErrorInfo does (a port serving several
// APIs names the one called); one it names none of keeps the server's.
func TestRefusedJSONNamesItsMethod(t *testing.T) {
	ctx := context.Background()
	apiauthtest.Token()
	s := New("127.0.0.1:0")
	s.ServeHTTP(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "json") }))
	s.Authenticate("run.googleapis.com", nil, nil)
	s.NameJSON(func(r *http.Request) (string, string) {
		if r.URL.Path == "/v1/projects/p/triggers/t:run" {
			return "cloudbuild.googleapis.com", "google.devtools.cloudbuild.v1.CloudBuild.RunBuildTrigger"
		}
		return "", ""
	})
	if err := s.Register(func(g *grpc.Server) { healthpb.RegisterHealthServer(g, health.NewServer()) }); err != nil {
		t.Fatal(err)
	}
	if err := s.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer s.Stop(ctx)
	for path, want := range map[string][]string{
		"/v1/projects/p/triggers/t:run": {`"service":"cloudbuild.googleapis.com"`, `"method":"google.devtools.cloudbuild.v1.CloudBuild.RunBuildTrigger"`},
		"/v2/projects/p/services":       {`"service":"run.googleapis.com"`},
	} {
		resp, err := http.Post("http://"+s.Addr()+path, "application/json", strings.NewReader("{}"))
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Errorf("%s = %d %s; want 401", path, resp.StatusCode, b)
		}
		for _, w := range want {
			if !strings.Contains(string(b), w) {
				t.Errorf("%s = %s; want %s", path, b, w)
			}
		}
	}
}
