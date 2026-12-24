package secrets

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	secretmanagerpb "cloud.google.com/go/secretmanager/apiv1/secretmanagerpb"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	grpcmd "google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	"github.com/cloudburrow/cloudburrow/internal/apiauth"
	"github.com/cloudburrow/cloudburrow/internal/apiauth/apiauthtest"
)

func onlyGood(tok string) bool { return tok == "good" }

// TestAuthorizeBearer (#3385): no credential is CREDENTIALS_MISSING, one
// the check refuses (or any, with no check) is invalid, and only one it
// accepts passes.
func TestAuthorizeBearer(t *testing.T) {
	const method = "google.cloud.secretmanager.v1.SecretManagerService.AccessSecretVersion"
	for _, tc := range []struct {
		name    string
		check   BearerCheck
		auth    []string
		missing bool
		ok      bool
	}{
		{"none", onlyGood, nil, true, false},
		{"blank", onlyGood, []string{"  "}, true, false},
		{"accepted", onlyGood, []string{"Bearer good"}, false, true},
		{"lower-case scheme", onlyGood, []string{"bearer good"}, false, true},
		{"refused", onlyGood, []string{"Bearer bad"}, false, false},
		{"owner", onlyGood, []string{"Bearer owner"}, false, false},
		{"basic", onlyGood, []string{"Basic Z29vZA=="}, false, false},
		{"empty bearer", onlyGood, []string{"Bearer "}, false, false},
		{"no check", nil, []string{"Bearer good"}, false, false},
	} {
		err := AuthorizeBearer(tc.check, serviceName, method, tc.auth)
		if tc.ok {
			if err != nil {
				t.Errorf("%s: %v; want nil", tc.name, err)
			}
			continue
		}
		st, _ := status.FromError(err)
		if st.Code() != codes.Unauthenticated {
			t.Errorf("%s: %v; want UNAUTHENTICATED", tc.name, err)
			continue
		}
		var info *errdetails.ErrorInfo
		for _, d := range st.Details() {
			if ei, ok := d.(*errdetails.ErrorInfo); ok {
				info = ei
			}
		}
		if tc.missing {
			if !strings.HasPrefix(st.Message(), "Request is missing required authentication credential.") || info == nil ||
				info.GetReason() != "CREDENTIALS_MISSING" || info.GetDomain() != "googleapis.com" ||
				info.GetMetadata()["service"] != serviceName || info.GetMetadata()["method"] != method {
				t.Errorf("%s: %q %v; want Google's missing-credential answer", tc.name, st.Message(), info)
			}
		} else if !strings.HasPrefix(st.Message(), "Request had invalid authentication credentials.") || info != nil {
			t.Errorf("%s: %q %v; want Google's invalid-credential answer", tc.name, st.Message(), info)
		}
	}
}

// TestPayloadInterceptor: only AccessSecretVersion is guarded over gRPC.
func TestPayloadInterceptor(t *testing.T) {
	icpt := PayloadInterceptor(onlyGood)
	called := 0
	h := func(context.Context, any) (any, error) { called++; return "ok", nil }
	call := func(method, auth string) error {
		ctx := context.Background()
		if auth != "" {
			ctx = grpcmd.NewIncomingContext(ctx, grpcmd.Pairs("authorization", auth))
		}
		_, err := icpt(ctx, nil, &grpc.UnaryServerInfo{FullMethod: method}, h)
		return err
	}
	const access = "/google.cloud.secretmanager.v1.SecretManagerService/AccessSecretVersion"
	if err := call(access, ""); status.Code(err) != codes.Unauthenticated {
		t.Errorf("access without credentials = %v", err)
	}
	if err := call(access, "Bearer bad"); status.Code(err) != codes.Unauthenticated {
		t.Errorf("access with a refused token = %v", err)
	}
	if called != 0 {
		t.Fatalf("handler ran %d times for refused calls", called)
	}
	if err := call(access, "Bearer good"); err != nil || called != 1 {
		t.Errorf("access with an accepted token = %v (handler ran %d)", err, called)
	}
	if err := call("/google.cloud.secretmanager.v1.SecretManagerService/GetSecretVersion", ""); err != nil || called != 2 {
		t.Errorf("GetSecretVersion without credentials = %v", err)
	}
}

// TestPayloadHandler: GET …:access, global and regional, is Google's 401
// JSON without an accepted credential; every other request passes.
func TestPayloadHandler(t *testing.T) {
	h := PayloadHandler(onlyGood, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"payload":{"data":"c2VjcmV0"}}`))
	}))
	for _, tc := range []struct {
		method, path, auth string
		want               int
	}{
		{http.MethodGet, "/v1/projects/p/secrets/s/versions/latest:access", "", 401},
		{http.MethodGet, "/v1/projects/p/locations/us-central1/secrets/s/versions/1:access", "", 401},
		{http.MethodGet, "/v1/projects/p/secrets/s/versions/1:access", "Bearer bad", 401},
		{http.MethodGet, "/v1/projects/p/secrets/s/versions/1:access", "Bearer good", 200},
		{http.MethodGet, "/v1/projects/p/secrets/s/versions/1:access?access_token=good", "", 200},
		{http.MethodGet, "/v1/projects/p/secrets/s/versions/1:access?oauth_token=good", "", 200},
		{http.MethodGet, "/v1/projects/p/secrets/s/versions/1:access?access_token=bad", "", 401},
		{http.MethodGet, "/v1/projects/p/secrets/s/versions/1", "", 200},
		{http.MethodPost, "/v1/projects/p/secrets/s:addVersion", "", 200},
	} {
		req := httptest.NewRequest(tc.method, tc.path, nil)
		if tc.auth != "" {
			req.Header.Set("Authorization", tc.auth)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != tc.want {
			t.Errorf("%s %s (%q) = %d; want %d", tc.method, tc.path, tc.auth, rec.Code, tc.want)
			continue
		}
		if tc.want != 401 {
			continue
		}
		var body struct {
			Error struct {
				Code    int              `json:"code"`
				Status  string           `json:"status"`
				Message string           `json:"message"`
				Details []map[string]any `json:"details"`
			} `json:"error"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil || body.Error.Code != 401 || body.Error.Status != "UNAUTHENTICATED" ||
			strings.Contains(rec.Body.String(), "c2VjcmV0") {
			t.Errorf("%s: body %s; want Google's 401 and no payload", tc.path, rec.Body)
		}
		if rec.Header().Get("WWW-Authenticate") == "" {
			t.Errorf("%s: no WWW-Authenticate", tc.path)
		}
		if tc.auth == "" && !strings.Contains(tc.path, "_token=") && (len(body.Error.Details) == 0 || body.Error.Details[0]["reason"] != "CREDENTIALS_MISSING") {
			t.Errorf("%s: details %v; want ErrorInfo CREDENTIALS_MISSING", tc.path, body.Error.Details)
		}
	}
}

// TestServerRequiresPayloadCredential: a Server told to require a
// credential guards AccessSecretVersion on its port, gRPC and JSON alike,
// and serves the rest without one.
func TestServerRequiresPayloadCredential(t *testing.T) {
	// Every call needs a credential the instance issued (#3413); "good"
	// stands for one here, and apiauthtest's for another the payload
	// guard does not accept.
	apiauth.AlsoAccept("good")
	srv := NewServer("127.0.0.1:0", newTestStore(t))
	srv.RequirePayloadCredential(onlyGood)
	if err := srv.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = srv.Stop(context.Background()) })
	conn, err := grpc.NewClient(srv.Addr(), grpc.WithTransportCredentials(insecure.NewCredentials()), apiauthtest.DialOption())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	c := secretmanagerpb.NewSecretManagerServiceClient(conn)
	ctx := context.Background()
	if _, err := c.CreateSecret(ctx, &secretmanagerpb.CreateSecretRequest{Parent: "projects/demo", SecretId: "s",
		Secret: &secretmanagerpb.Secret{Replication: &secretmanagerpb.Replication{
			Replication: &secretmanagerpb.Replication_Automatic_{Automatic: &secretmanagerpb.Replication_Automatic{}}}}}); err != nil {
		t.Fatalf("CreateSecret without credentials: %v", err)
	}
	if _, err := c.AddSecretVersion(ctx, &secretmanagerpb.AddSecretVersionRequest{Parent: "projects/demo/secrets/s",
		Payload: &secretmanagerpb.SecretPayload{Data: []byte("dummy")}}); err != nil {
		t.Fatalf("AddSecretVersion without credentials: %v", err)
	}
	req := &secretmanagerpb.AccessSecretVersionRequest{Name: "projects/demo/secrets/s/versions/1"}
	if _, err := c.AccessSecretVersion(ctx, req); status.Code(err) != codes.Unauthenticated {
		t.Errorf("gRPC access without credentials = %v", err)
	}
	bare, err := grpc.NewClient(srv.Addr(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = bare.Close() })
	if v, err := secretmanagerpb.NewSecretManagerServiceClient(bare).AccessSecretVersion(grpcmd.AppendToOutgoingContext(ctx, "authorization", "Bearer good"), req); err != nil ||
		string(v.GetPayload().GetData()) != "dummy" {
		t.Errorf("gRPC access with an accepted token = %v, %v", v, err)
	}
	for auth, want := range map[string]int{"": 401, "Bearer bad": 401, "Bearer good": 200} {
		r, _ := http.NewRequest(http.MethodGet, "http://"+srv.Addr()+"/v1/projects/demo/secrets/s/versions/1:access", nil)
		if auth != "" {
			r.Header.Set("Authorization", auth)
		}
		resp, err := apiauthtest.Client().Do(r)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != want {
			t.Errorf("JSON access with %q = %d; want %d", auth, resp.StatusCode, want)
		}
	}
}
