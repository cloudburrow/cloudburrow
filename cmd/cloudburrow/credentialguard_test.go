package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"cloud.google.com/go/container/apiv1/containerpb"
	"github.com/cloudburrow/cloudburrow/internal/apiauth/apiauthtest"
	"github.com/cloudburrow/cloudburrow/internal/iamcheck"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	grpcmd "google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

// goodBearer is the one credential the tests' check accepts.
const goodBearer = "instance-issued"

func testCheck(tok string) bool { return tok == goodBearer }

func TestCredentialRoute(t *testing.T) {
	keys := route(http.MethodPost, "/v1/projects/*/serviceAccounts/*/keys")
	gen := route(http.MethodPost, "/v1/projects/*/workstations/*:generateAccessToken")
	for _, tc := range []struct {
		match  func(*http.Request) bool
		method string
		path   string
		want   bool
	}{
		{keys, http.MethodPost, "/v1/projects/p/serviceAccounts/a@p.iam.gserviceaccount.com/keys", true},
		{keys, http.MethodPost, "/v1/projects/p/serviceAccounts/a/keys/", true},
		{keys, http.MethodGet, "/v1/projects/p/serviceAccounts/a/keys", false},
		{keys, http.MethodPost, "/v1/projects/p/serviceAccounts/a/keys/k", false},
		{keys, http.MethodPost, "/v1/projects//serviceAccounts/a/keys", false},
		{keys, http.MethodPost, "/v1/projects/p/serviceAccounts/a:keys", false},
		{gen, http.MethodPost, "/v1/projects/p/workstations/w:generateAccessToken", true},
		{gen, http.MethodPost, "/v1/projects/p/workstations/w:start", false},
		{gen, http.MethodPost, "/v1/projects/p/workstations/:generateAccessToken", false},
		{gen, http.MethodPost, "/v1/projects/p/workstations/w", false},
	} {
		if got := tc.match(httptest.NewRequest(tc.method, tc.path, nil)); got != tc.want {
			t.Errorf("%s %s = %v; want %v", tc.method, tc.path, got, tc.want)
		}
	}
}

// guardedCase is one JSON call of a guarded method.
type guardedCase struct {
	name, service, method, httpMethod, path string
	routes                                  []credentialRoute
}

// TestCredentialGuardJSON (#3386): each JSON method that answers credential
// material is Google's 401 without a credential (CREDENTIALS_MISSING, its
// service and method named) and with one the instance did not issue, also
// in access_token; the instance's credential is served; the service's other
// methods serve any caller.
func TestCredentialGuardJSON(t *testing.T) {
	cases := []guardedCase{
		{"iam keys.create", "iam.googleapis.com", "google.iam.admin.v1.IAM.CreateServiceAccountKey",
			http.MethodPost, "/v1/projects/p/serviceAccounts/a@p.iam.gserviceaccount.com/keys", iamKeyRoutes},
		{"iam scim tokens.create", "iam.googleapis.com", "google.iam.admin.v1.WorkforcePools.CreateWorkforcePoolProviderScimToken",
			http.MethodPost, "/v1/locations/global/workforcePools/wp/providers/pr/scimTenants/st/tokens", iamKeyRoutes},
		{"redis getAuthString", "redis.googleapis.com", "google.cloud.redis.v1.CloudRedis.GetInstanceAuthString",
			http.MethodGet, "/v1/projects/p/locations/us-central1/instances/i/authString", redisAuthRoutes},
		{"redis v1beta1 getAuthString", "redis.googleapis.com", "google.cloud.redis.v1beta1.CloudRedis.GetInstanceAuthString",
			http.MethodGet, "/v1beta1/projects/p/locations/us-central1/instances/i/authString", redisAuthRoutes},
		{"workstations generateAccessToken", "workstations.googleapis.com", "google.cloud.workstations.v1.Workstations.GenerateAccessToken",
			http.MethodPost, "/v1/projects/p/locations/l/workstationClusters/c/workstationConfigs/f/workstations/w:generateAccessToken", workstationTokenRoutes},
		{"sql sslCerts.insert", "sqladmin.googleapis.com", "google.cloud.sql.v1.SqlSslCertsService.Insert",
			http.MethodPost, "/v1/projects/p/instances/i/sslCerts", sqlCertRoutes},
		{"sql v1beta4 sslCerts.insert", "sqladmin.googleapis.com", "google.cloud.sql.v1beta4.SqlSslCertsService.Insert",
			http.MethodPost, "/sql/v1beta4/projects/p/instances/i/sslCerts", sqlCertRoutes},
	}
	served := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := guardJSON(testCheck, tc.service, tc.routes, served)
			do := func(path, auth string) *httptest.ResponseRecorder {
				r := httptest.NewRequest(tc.httpMethod, path, strings.NewReader("{}"))
				if auth != "" {
					r.Header.Set("Authorization", auth)
				}
				w := httptest.NewRecorder()
				h.ServeHTTP(w, r)
				return w
			}
			w := do(tc.path, "")
			if w.Code != http.StatusUnauthorized || w.Header().Get("WWW-Authenticate") == "" {
				t.Fatalf("without a credential: HTTP %d %s; want 401 with WWW-Authenticate", w.Code, w.Body)
			}
			var body struct {
				Error struct {
					Status  string
					Details []map[string]any
				}
			}
			if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil || body.Error.Status != "UNAUTHENTICATED" {
				t.Fatalf("without a credential: %s; want UNAUTHENTICATED", w.Body)
			}
			found := false
			for _, d := range body.Error.Details {
				md, _ := d["metadata"].(map[string]any)
				if d["reason"] == "CREDENTIALS_MISSING" && md["service"] == tc.service && md["method"] == tc.method {
					found = true
				}
			}
			if !found {
				t.Errorf("without a credential: details %v; want CREDENTIALS_MISSING for %s %s", body.Error.Details, tc.service, tc.method)
			}
			if w := do(tc.path, "Bearer ya29.foreign"); w.Code != http.StatusUnauthorized {
				t.Errorf("foreign token: HTTP %d; want 401", w.Code)
			}
			if w := do(tc.path+"?access_token=ya29.foreign", ""); w.Code != http.StatusUnauthorized {
				t.Errorf("foreign access_token: HTTP %d; want 401", w.Code)
			}
			if w := do(tc.path, "Bearer "+goodBearer); w.Code != http.StatusOK {
				t.Errorf("instance's token: HTTP %d %s; want served", w.Code, w.Body)
			}
			if w := do(tc.path+"?access_token="+goodBearer, ""); w.Code != http.StatusOK {
				t.Errorf("instance's access_token: HTTP %d; want served", w.Code)
			}
			// The same path's parent, and a GET of a POST method, are other
			// methods: served to anyone.
			other := httptest.NewRequest(http.MethodGet, tc.path[:strings.LastIndex(tc.path, "/")], nil)
			if tc.httpMethod == http.MethodGet {
				other = httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader("{}"))
			}
			ow := httptest.NewRecorder()
			h.ServeHTTP(ow, other)
			if ow.Code != http.StatusOK {
				t.Errorf("%s %s without a credential: HTTP %d; want served", other.Method, other.URL.Path, ow.Code)
			}
		})
	}
	// A nil check (no credentials known) refuses every guarded call.
	h := guardJSON(nil, "iam.googleapis.com", iamKeyRoutes, served)
	r := httptest.NewRequest(http.MethodPost, cases[0].path, nil)
	r.Header.Set("Authorization", "Bearer "+goodBearer)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != http.StatusUnauthorized {
		t.Errorf("nil check: HTTP %d; want 401", w.Code)
	}
}

// TestCredentialGuardGRPC (#3386): the gRPC side of the same guards.
func TestCredentialGuardGRPC(t *testing.T) {
	for _, tc := range []struct {
		service string
		methods map[string]string
	}{
		{"iam.googleapis.com", iamKeyMethods},
		{"redis.googleapis.com", redisAuthMethods},
		{"workstations.googleapis.com", workstationTokenMethods},
	} {
		in := guardMethods(testCheck, tc.service, tc.methods)
		for full, name := range tc.methods {
			call := func(auth string) error {
				ctx := context.Background()
				if auth != "" {
					ctx = grpcmd.NewIncomingContext(ctx, grpcmd.Pairs("authorization", auth))
				}
				_, err := in(ctx, nil, &grpc.UnaryServerInfo{FullMethod: full},
					func(context.Context, any) (any, error) { return "served", nil })
				return err
			}
			err := call("")
			if status.Code(err) != codes.Unauthenticated || !strings.Contains(status.Convert(err).Message(), "missing required authentication credential") {
				t.Errorf("%s without a credential = %v; want UNAUTHENTICATED", full, err)
			}
			if !strings.Contains(status.Convert(err).Proto().String(), name) {
				t.Errorf("%s without a credential: details do not name %s", full, name)
			}
			if err := call("Bearer ya29.foreign"); status.Code(err) != codes.Unauthenticated {
				t.Errorf("%s with a foreign token = %v; want UNAUTHENTICATED", full, err)
			}
			if err := call("Bearer " + goodBearer); err != nil {
				t.Errorf("%s with the instance's token = %v; want served", full, err)
			}
		}
		_, err := in(context.Background(), nil, &grpc.UnaryServerInfo{FullMethod: "/google.other.v1.Service/Get"},
			func(context.Context, any) (any, error) { return "served", nil })
		if err != nil {
			t.Errorf("%s: another method without a credential = %v; want served", tc.service, err)
		}
	}
}

// TestGKECredentialGuard (#3386): clusters.get and clusters.list need a
// credential only when the answer carries a client key or password.
func TestGKECredentialGuard(t *testing.T) {
	withKey := &containerpb.Cluster{Name: "k", MasterAuth: &containerpb.MasterAuth{ClientKey: "dummy-key"}}
	without := &containerpb.Cluster{Name: "n", MasterAuth: &containerpb.MasterAuth{ClusterCaCertificate: "ca"}}
	in := gkeCredentialGuard(testCheck)
	call := func(method string, resp any, auth string) error {
		ctx := context.Background()
		if auth != "" {
			ctx = grpcmd.NewIncomingContext(ctx, grpcmd.Pairs("authorization", auth))
		}
		_, err := in(ctx, nil, &grpc.UnaryServerInfo{FullMethod: method}, func(context.Context, any) (any, error) { return resp, nil })
		return err
	}
	const get, list = "/google.container.v1.ClusterManager/GetCluster", "/google.container.v1.ClusterManager/ListClusters"
	if err := call(get, withKey, ""); status.Code(err) != codes.Unauthenticated {
		t.Errorf("GetCluster with a client key, no credential = %v; want UNAUTHENTICATED", err)
	}
	if err := call(list, &containerpb.ListClustersResponse{Clusters: []*containerpb.Cluster{without, withKey}}, "Bearer ya29.foreign"); status.Code(err) != codes.Unauthenticated {
		t.Errorf("ListClusters with a client key, foreign token = %v; want UNAUTHENTICATED", err)
	}
	if err := call(get, withKey, "Bearer "+goodBearer); err != nil {
		t.Errorf("GetCluster with the instance's token = %v; want served", err)
	}
	if err := call(get, without, ""); err != nil {
		t.Errorf("GetCluster without a client key, no credential = %v; want served", err)
	}

	answer := func(body string) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(body))
		})
	}
	do := func(h http.Handler, path, auth string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodGet, path, nil)
		if auth != "" {
			r.Header.Set("Authorization", auth)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	const one, all = "/v1/projects/p/locations/us-central1-a/clusters/k", "/v1/projects/p/locations/-/clusters"
	keyed := gkeCredentialGuardJSON(testCheck, answer(`{"name":"k","masterAuth":{"clientKey":"dummy-key"}}`))
	if w := do(keyed, one, ""); w.Code != http.StatusUnauthorized || strings.Contains(w.Body.String(), "dummy-key") {
		t.Errorf("clusters.get with a client key, no credential: HTTP %d %s; want 401 without the key", w.Code, w.Body)
	}
	if w := do(keyed, one, "Bearer "+goodBearer); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "dummy-key") {
		t.Errorf("clusters.get with the instance's token: HTTP %d; want the cluster", w.Code)
	}
	listed := gkeCredentialGuardJSON(testCheck, answer(`{"clusters":[{"name":"k","masterAuth":{"password":"dummy"}}]}`))
	if w := do(listed, all, ""); w.Code != http.StatusUnauthorized ||
		!strings.Contains(w.Body.String(), "google.container.v1.ClusterManager.ListClusters") {
		t.Errorf("clusters.list with a password, no credential: HTTP %d %s; want 401 naming ListClusters", w.Code, w.Body)
	}
	plain := gkeCredentialGuardJSON(testCheck, answer(`{"name":"n","masterAuth":{"clusterCaCertificate":"ca"}}`))
	if w := do(plain, one, ""); w.Code != http.StatusOK {
		t.Errorf("clusters.get without a client key, no credential: HTTP %d; want served", w.Code)
	}
}

// storageHostBearer is the token storageHost accepts: apiauthtest's, which
// the port's own check accepts too (#3413).
var storageHostBearer = apiauthtest.Token()

// storageHost is a host answering the Storage server's credential check
// (iamcheck.CredentialPath), accepting storageHostBearer only: hmacKeys.create
// needs a credential the instance issued (#3386).
func storageHost(t *testing.T) *iamcheck.Credentials {
	t.Helper()
	h := httptest.NewServer(iamcheck.CredentialHandler(func(tok string) bool { return tok == storageHostBearer }))
	t.Cleanup(h.Close)
	return &iamcheck.Credentials{Base: h.URL}
}
