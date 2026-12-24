package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"time"

	"cloud.google.com/go/container/apiv1/containerpb"
	"google.golang.org/grpc"
	grpcmd "google.golang.org/grpc/metadata"

	"github.com/cloudburrow/cloudburrow/internal/metadata"
	"github.com/cloudburrow/cloudburrow/internal/service/apikeys"
	"github.com/cloudburrow/cloudburrow/internal/service/secrets"
	"github.com/cloudburrow/cloudburrow/internal/service/sqladmin"
)

// Credential material needs a credential (#3386).
//
// #3385 made Secret Manager's payloads need a bearer credential this
// instance issued. Every other method that answers credential material is
// held to the same rule, with the same check (secrets.AuthorizeBearer over
// metadata.Credentials.BearerAccount) and Google's same 401
// UNAUTHENTICATED: on Google every call needs a credential, and these are
// the ones whose answer is itself one. No setting turns this off. Every
// other method still serves any caller (ADR-0004).
//
// Served in this process:
//   - IAM: projects.serviceAccounts.keys.create (privateKeyData) and a
//     workforce pool SCIM tenant's tokens.create (securityToken);
//   - API Keys: keys.create and the operation that answers it, and
//     keys.getKeyString (keyString);
//   - Memorystore for Redis: instances.getAuthString;
//   - Cloud Workstations: workstations.generateAccessToken;
//   - Cloud SQL Admin: sslCerts.insert (clientCert.certPrivateKey);
//   - GKE: clusters.get and clusters.list when an answer carries a client
//     key or password (a cluster made with issueClientCertificate).
//
// Served in the cluster, which ask the host through cloudburrow-host
// (CredentialPath): Cloud Storage's hmacKeys.create (secret) and
// Firestore's userCreds create and resetPassword (securePassword).

// instanceBearer accepts a bearer credential this instance issued: a live
// access token it minted, or a self-signed JWT signed by a key it holds.
func instanceBearer(creds *metadata.Credentials) secrets.BearerCheck {
	if creds == nil {
		return nil
	}
	return func(tok string) bool {
		_, ok := creds.BearerAccount(tok, time.Now())
		return ok
	}
}

// credentialRoute is a JSON method whose answer is credential material.
type credentialRoute struct {
	// method is the method's name as ErrorInfo gives it.
	method string
	// match reports a request for it.
	match func(*http.Request) bool
}

// guardJSON makes every route of service need a credential check accepts,
// in front of next.
func guardJSON(check secrets.BearerCheck, service string, routes []credentialRoute, next http.Handler) http.Handler {
	for _, rt := range routes {
		next = secrets.BearerHandler(check, service, rt.method, rt.match, next)
	}
	return next
}

// outermost makes guard the outermost of a service's JSON wrappers, so a
// caller is authenticated before IAM enforcement or the enablement gate
// answer, as on Google.
func outermost(prev func(http.Handler) http.Handler, guard func(http.Handler) http.Handler) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		if prev != nil {
			next = prev(next)
		}
		return guard(next)
	}
}

// route matches method and a path pattern whose "*" segments match any one
// non-empty segment, and whose last segment may be "*:verb".
func route(method, pattern string) func(*http.Request) bool {
	want := strings.Split(strings.Trim(pattern, "/"), "/")
	return func(r *http.Request) bool {
		if r.Method != method {
			return false
		}
		got := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
		if len(got) != len(want) {
			return false
		}
		for i, w := range want {
			g := got[i]
			switch {
			case w == "*":
				if g == "" || strings.Contains(g, ":") && i == len(want)-1 {
					return false
				}
			case strings.HasPrefix(w, "*:"):
				id, verb, ok := strings.Cut(g, ":")
				if !ok || id == "" || ":"+verb != w[1:] {
					return false
				}
			case w != g:
				return false
			}
		}
		return true
	}
}

// guardMethods is the gRPC side of a guard: methods (full gRPC name to the
// name ErrorInfo gives it) need a credential check accepts.
func guardMethods(check secrets.BearerCheck, service string, methods map[string]string) grpc.UnaryServerInterceptor {
	return secrets.BearerInterceptor(check, service, methods)
}

// prepend puts i ahead of a service's other interceptors, so a call is
// authenticated before IAM enforcement looks at it.
func prepend(i grpc.UnaryServerInterceptor, rest []grpc.UnaryServerInterceptor) []grpc.UnaryServerInterceptor {
	return append([]grpc.UnaryServerInterceptor{i}, rest...)
}

// ---- IAM (Resource Manager's port)

// iamKeyMethods are IAM's gRPC methods that answer a private key.
var iamKeyMethods = map[string]string{
	"/google.iam.admin.v1.IAM/CreateServiceAccountKey": "google.iam.admin.v1.IAM.CreateServiceAccountKey",
}

// iamKeyRoutes are IAM's JSON methods that answer a private key or a
// token. The SCIM token method has no published gRPC definition; its name
// here follows the IAM API's others (UNVERIFIED, docs re-read 2026-12-23:
// https://docs.cloud.google.com/iam/docs/reference/rest publishes REST only).
var iamKeyRoutes = []credentialRoute{
	{"google.iam.admin.v1.IAM.CreateServiceAccountKey", route(http.MethodPost, "/v1/projects/*/serviceAccounts/*/keys")},
	{"google.iam.admin.v1.WorkforcePools.CreateWorkforcePoolProviderScimToken",
		route(http.MethodPost, "/v1/locations/*/workforcePools/*/providers/*/scimTenants/*/tokens")},
}

// ---- API Keys

// apiKeyRoutes are the API Keys methods that answer a key string: create
// (its operation's response), getKeyString, and operations.get of a
// create's operation.
func apiKeyRoutes(srv *apikeys.Server) []credentialRoute {
	return []credentialRoute{
		{"google.api.apikeys.v2.ApiKeys.CreateKey", route(http.MethodPost, "/v2/projects/*/locations/*/keys")},
		{"google.api.apikeys.v2.ApiKeys.GetKeyString", route(http.MethodGet, "/v2/projects/*/locations/*/keys/*/keyString")},
		{"google.longrunning.Operations.GetOperation", func(r *http.Request) bool {
			if !route(http.MethodGet, "/v2/operations/*")(r) {
				return false
			}
			return srv.OperationAnswersKeyString(strings.TrimPrefix(r.URL.Path, "/v2/"))
		}},
	}
}

// ---- Memorystore for Redis

var redisAuthMethods = map[string]string{
	"/google.cloud.redis.v1.CloudRedis/GetInstanceAuthString":      "google.cloud.redis.v1.CloudRedis.GetInstanceAuthString",
	"/google.cloud.redis.v1beta1.CloudRedis/GetInstanceAuthString": "google.cloud.redis.v1beta1.CloudRedis.GetInstanceAuthString",
}

var redisAuthRoutes = []credentialRoute{
	{"google.cloud.redis.v1.CloudRedis.GetInstanceAuthString", route(http.MethodGet, "/v1/projects/*/locations/*/instances/*/authString")},
	{"google.cloud.redis.v1beta1.CloudRedis.GetInstanceAuthString", route(http.MethodGet, "/v1beta1/projects/*/locations/*/instances/*/authString")},
}

// ---- Cloud Workstations

var workstationTokenMethods = map[string]string{
	"/google.cloud.workstations.v1.Workstations/GenerateAccessToken": "google.cloud.workstations.v1.Workstations.GenerateAccessToken",
}

var workstationTokenRoutes = []credentialRoute{
	{"google.cloud.workstations.v1.Workstations.GenerateAccessToken",
		route(http.MethodPost, "/v1/projects/*/locations/*/workstationClusters/*/workstationConfigs/*/workstations/*:generateAccessToken")},
}

// ---- Cloud SQL Admin

var sqlCertRoutes = []credentialRoute{
	{"google.cloud.sql.v1.SqlSslCertsService.Insert", route(http.MethodPost, "/v1/projects/*/instances/*/sslCerts")},
	{"google.cloud.sql.v1beta4.SqlSslCertsService.Insert", route(http.MethodPost, "/sql/v1beta4/projects/*/instances/*/sslCerts")},
}

// ---- GKE

// gkeCredentialMethods are the methods whose answer carries a cluster's
// masterAuth.
var gkeCredentialMethods = map[string]string{
	"/google.container.v1.ClusterManager/GetCluster":   "google.container.v1.ClusterManager.GetCluster",
	"/google.container.v1.ClusterManager/ListClusters": "google.container.v1.ClusterManager.ListClusters",
}

// carriesClientCredential reports a masterAuth with a client key or a
// password: credentials to the cluster's Kubernetes API.
func carriesClientCredential(a *containerpb.MasterAuth) bool {
	return a.GetClientKey() != "" || a.GetPassword() != ""
}

// gkeCredentialGuard refuses a cluster's client credentials to a caller
// without a credential check accepts. Only an answer that carries them is
// refused: a cluster made without issueClientCertificate answers any
// caller, as before.
func gkeCredentialGuard(check secrets.BearerCheck) grpc.UnaryServerInterceptor {
	return func(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
		method, guarded := gkeCredentialMethods[info.FullMethod]
		resp, err := handler(ctx, req)
		if err != nil || !guarded {
			return resp, err
		}
		carries := false
		switch out := resp.(type) {
		case *containerpb.Cluster:
			carries = carriesClientCredential(out.GetMasterAuth())
		case *containerpb.ListClustersResponse:
			for _, c := range out.GetClusters() {
				carries = carries || carriesClientCredential(c.GetMasterAuth())
			}
		}
		if !carries {
			return resp, nil
		}
		md, _ := grpcmd.FromIncomingContext(ctx)
		if err := secrets.AuthorizeBearer(check, gkeAPI, method, md.Get("authorization")); err != nil {
			return nil, err
		}
		return resp, nil
	}
}

// gkeAPI is GKE's googleapis.com name.
const gkeAPI = "container.googleapis.com"

// gkeCredentialGuardJSON is gkeCredentialGuard over JSON: clusters.get and
// clusters.list (gkeClusterPath).
func gkeCredentialGuardJSON(check secrets.BearerCheck, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || !gkeClusterPath.MatchString(r.URL.Path) {
			next.ServeHTTP(w, r)
			return
		}
		rec := httptest.NewRecorder()
		next.ServeHTTP(rec, r)
		if rec.Code == http.StatusOK && jsonCarriesClientCredential(rec.Body.Bytes()) {
			method := gkeCredentialMethods["/google.container.v1.ClusterManager/GetCluster"]
			if strings.HasSuffix(r.URL.Path, "/clusters") {
				method = gkeCredentialMethods["/google.container.v1.ClusterManager/ListClusters"]
			}
			// The same 401 as every guarded JSON method (BearerHandler),
			// decided after the answer is known.
			secrets.BearerHandler(check, gkeAPI, method, func(*http.Request) bool { return true },
				http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { replay(w, rec) })).ServeHTTP(w, r)
			return
		}
		replay(w, rec)
	})
}

// jsonCarriesClientCredential reports a cluster, or a listing of them, whose
// masterAuth has a client key or a password.
func jsonCarriesClientCredential(body []byte) bool {
	var out struct {
		MasterAuth map[string]any `json:"masterAuth"`
		Clusters   []struct {
			MasterAuth map[string]any `json:"masterAuth"`
		} `json:"clusters"`
	}
	if json.Unmarshal(body, &out) != nil {
		return false
	}
	carries := func(a map[string]any) bool {
		k, _ := a["clientKey"].(string)
		p, _ := a["password"].(string)
		return k != "" || p != ""
	}
	if carries(out.MasterAuth) {
		return true
	}
	for _, c := range out.Clusters {
		if carries(c.MasterAuth) {
			return true
		}
	}
	return false
}

// replay writes a recorded answer.
func replay(w http.ResponseWriter, rec *httptest.ResponseRecorder) {
	for k, v := range rec.Header() {
		w.Header()[k] = v
	}
	w.WriteHeader(rec.Code)
	_, _ = w.Write(rec.Body.Bytes())
}

// ---- the console

// bearerTransport sends token's bearer credential on every request without
// an Authorization of its own: the console's calls of a guarded method
// over the network (Cloud Storage's hmacKeys.create, Cloud SQL's
// sslCerts.insert) present the instance's own token, as Google's console
// presents the signed-in user's. A nil token, or an empty one, sends none.
type bearerTransport struct {
	token func() string
	base  http.RoundTripper
}

func (b bearerTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	base := b.base
	if base == nil {
		base = http.DefaultTransport
	}
	if b.token == nil || r.Header.Get("Authorization") != "" {
		return base.RoundTrip(r)
	}
	tok := b.token()
	if tok == "" {
		return base.RoundTrip(r)
	}
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+tok)
	return base.RoundTrip(r)
}

// liveToken sends token's bearer credential on every gRPC call, minted
// when the call is made.
type liveToken func() string

func (t liveToken) GetRequestMetadata(context.Context, ...string) (map[string]string, error) {
	if tok := t(); tok != "" {
		return map[string]string{"authorization": "Bearer " + tok}, nil
	}
	return nil, nil
}

func (liveToken) RequireTransportSecurity() bool { return false }

// consoleHTTPClient is http.DefaultClient presenting token.
func consoleHTTPClient(token func() string) *http.Client {
	if token == nil {
		return http.DefaultClient
	}
	return &http.Client{Transport: bearerTransport{token: token}}
}

// ---- wiring

// credentialGuarded are the in-process services whose credential material
// needs a credential; nil ones are not served.
type credentialGuarded struct {
	apiKeys      *apikeys.Server
	memorystore  *memorystoreAdminService
	workstations *workstationsService
	gke          *gkeService
	sqlAdmin     *sqladmin.Server
}

// use installs every guard with check. It runs after IAM enforcement and
// the enablement gate have been wired, so each guard is outermost.
func (g credentialGuarded) use(check secrets.BearerCheck) {
	if g.apiKeys != nil {
		srv := g.apiKeys
		g.apiKeys.Wrap = outermost(g.apiKeys.Wrap, func(next http.Handler) http.Handler {
			return guardJSON(check, "apikeys.googleapis.com", apiKeyRoutes(srv), next)
		})
	}
	if m := g.memorystore; m != nil {
		m.interpose = prepend(guardMethods(check, "redis.googleapis.com", redisAuthMethods), m.interpose)
		m.wrapRedisJSON = outermost(m.wrapRedisJSON, func(next http.Handler) http.Handler {
			return guardJSON(check, "redis.googleapis.com", redisAuthRoutes, next)
		})
	}
	if ws := g.workstations; ws != nil {
		ws.interpose = prepend(guardMethods(check, "workstations.googleapis.com", workstationTokenMethods), ws.interpose)
		ws.wrapJSON = outermost(ws.wrapJSON, func(next http.Handler) http.Handler {
			return guardJSON(check, "workstations.googleapis.com", workstationTokenRoutes, next)
		})
	}
	if k := g.gke; k != nil {
		k.interpose = prepend(gkeCredentialGuard(check), k.interpose)
		k.wrapJSON = outermost(k.wrapJSON, func(next http.Handler) http.Handler {
			return gkeCredentialGuardJSON(check, next)
		})
	}
	if g.sqlAdmin != nil {
		g.sqlAdmin.Wrap = outermost(g.sqlAdmin.Wrap, func(next http.Handler) http.Handler {
			return guardJSON(check, "sqladmin.googleapis.com", sqlCertRoutes, next)
		})
	}
}
