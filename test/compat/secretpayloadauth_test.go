//go:build compat

package compat

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	parametermanager "cloud.google.com/go/parametermanager/apiv1"
	pmpb "cloud.google.com/go/parametermanager/apiv1/parametermanagerpb"
	secretmanager "cloud.google.com/go/secretmanager/apiv1"
	secretmanagerpb "cloud.google.com/go/secretmanager/apiv1/secretmanagerpb"
	"golang.org/x/oauth2"
	"google.golang.org/api/option"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
)

// Secret Manager serves a payload only to a credential this instance issued
// (#3385). The harness's own clients present the instance's account's
// access token, exchanged for the ADC fixture's signed assertion at the
// instance's token endpoint, as a client on a developer's machine gets one
// from application default credentials: the metadata server mints no token
// to a caller on this machine (#3388). The tests below check what a caller
// without one, or with one the instance did not issue, is answered.

// ownerTokens caches the instance's token per fixture: it is live for an
// hour (metadata.TokenTTL), longer than any shard runs, and is fetched
// again after half of that.
var ownerTokens struct {
	sync.Mutex
	m map[string]ownerToken
}

type ownerToken struct {
	tok string
	at  time.Time
}

// instanceToken is an access token the instance mints for its own account,
// for the ADC fixture's assertion.
func instanceToken(t *testing.T, h *Harness) string {
	t.Helper()
	tok, err := mintInstanceToken(h.Context(), credentialsFixture(t))
	if err != nil {
		t.Fatal(err)
	}
	return tok
}

// instanceCreds is instanceToken as a gRPC client's per-call credential.
func instanceCreds(t *testing.T, h *Harness) option.ClientOption {
	t.Helper()
	return option.WithGRPCDialOption(grpc.WithPerRPCCredentials(bearerCreds(instanceToken(t, h))))
}

// instanceTokenSource is instanceToken for a REST client.
func instanceTokenSource(t *testing.T, h *Harness) option.ClientOption {
	t.Helper()
	return option.WithTokenSource(oauth2.StaticTokenSource(&oauth2.Token{AccessToken: instanceToken(t, h), TokenType: "Bearer"}))
}

// wantUnauthenticated checks err is Google's 401 for a call with no
// credential (missing) or one it did not issue.
func wantUnauthenticated(t *testing.T, what string, err error, missing bool) {
	t.Helper()
	st, _ := status.FromError(err)
	if st.Code() != codes.Unauthenticated {
		t.Fatalf("%s = %v; want UNAUTHENTICATED", what, err)
	}
	prefix := "Request had invalid authentication credentials."
	if missing {
		prefix = "Request is missing required authentication credential."
	}
	if !strings.HasPrefix(st.Message(), prefix) {
		t.Errorf("%s message = %q; want it to start %q", what, st.Message(), prefix)
	}
	if !missing {
		return
	}
	var info *errdetails.ErrorInfo
	for _, d := range st.Details() {
		if ei, ok := d.(*errdetails.ErrorInfo); ok {
			info = ei
		}
	}
	if info == nil || info.GetReason() != "CREDENTIALS_MISSING" || info.GetDomain() != "googleapis.com" ||
		info.GetMetadata()["service"] != "secretmanager.googleapis.com" ||
		info.GetMetadata()["method"] != "google.cloud.secretmanager.v1.SecretManagerService.AccessSecretVersion" {
		t.Errorf("%s ErrorInfo = %v; want CREDENTIALS_MISSING for secretmanager.googleapis.com's AccessSecretVersion", what, info)
	}
}

// covers: google.cloud.secretmanager.v1.SecretManagerService/AccessSecretVersion
//
// TestSecretPayloadNeedsCredential (#3385): the official client without
// credentials, and one presenting a token the instance did not mint, are
// refused AccessSecretVersion with Google's 401, over gRPC and over REST,
// and read nothing; every other call is refused without one too (#3413); the
// instance's own token, from its metadata server, reads the payload.
func TestSecretPayloadNeedsCredential(t *testing.T) {
	h := New(t)
	ctx := h.Context()
	endpoint := h.Endpoint(EnvSecrets)
	owner := secretsClient(t, h)
	id := "payload-auth-3385"
	parent := secretsParent(h)
	name := parent + "/secrets/" + id
	if _, err := owner.CreateSecret(ctx, &secretmanagerpb.CreateSecretRequest{Parent: parent, SecretId: id,
		Secret: &secretmanagerpb.Secret{Replication: &secretmanagerpb.Replication{
			Replication: &secretmanagerpb.Replication_Automatic_{Automatic: &secretmanagerpb.Replication_Automatic{}}}}}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = owner.DeleteSecret(ctx, &secretmanagerpb.DeleteSecretRequest{Name: name}) })
	if _, err := owner.AddSecretVersion(ctx, &secretmanagerpb.AddSecretVersionRequest{Parent: name,
		Payload: &secretmanagerpb.SecretPayload{Data: []byte("dummy-not-a-secret")}}); err != nil {
		t.Fatal(err)
	}
	version := name + "/versions/1"

	grpcOpts := func(extra ...option.ClientOption) []option.ClientOption {
		return append([]option.ClientOption{option.WithEndpoint(endpoint), option.WithoutAuthentication(),
			option.WithGRPCDialOption(grpc.WithTransportCredentials(insecure.NewCredentials()))}, extra...)
	}
	none, err := secretmanager.NewClient(ctx, grpcOpts()...)
	if err != nil {
		t.Fatal(err)
	}
	defer none.Close()
	forged, err := secretmanager.NewClient(ctx, grpcOpts(option.WithGRPCDialOption(grpc.WithPerRPCCredentials(bearerCreds("cbl_not-minted-here"))))...)
	if err != nil {
		t.Fatal(err)
	}
	defer forged.Close()
	// "owner", which `cloudburrow terraform` sent before, is no credential.
	ownerWord, err := secretmanager.NewClient(ctx, grpcOpts(option.WithGRPCDialOption(grpc.WithPerRPCCredentials(bearerCreds("owner"))))...)
	if err != nil {
		t.Fatal(err)
	}
	defer ownerWord.Close()

	_, err = none.AccessSecretVersion(ctx, &secretmanagerpb.AccessSecretVersionRequest{Name: version})
	wantUnauthenticated(t, "AccessSecretVersion without credentials", err, true)
	_, err = forged.AccessSecretVersion(ctx, &secretmanagerpb.AccessSecretVersionRequest{Name: version})
	wantUnauthenticated(t, "AccessSecretVersion with a token not minted here", err, false)
	_, err = ownerWord.AccessSecretVersion(ctx, &secretmanagerpb.AccessSecretVersionRequest{Name: version})
	wantUnauthenticated(t, `AccessSecretVersion with "owner"`, err, false)
	// latest, through an alias, is refused as well.
	_, err = none.AccessSecretVersion(ctx, &secretmanagerpb.AccessSecretVersionRequest{Name: name + "/versions/latest"})
	wantUnauthenticated(t, "AccessSecretVersion of latest without credentials", err, true)

	// Every other method is refused without credentials too (#3413), as
	// every Google API call is, and served with the instance's token.
	_, err = none.GetSecretVersion(ctx, &secretmanagerpb.GetSecretVersionRequest{Name: version})
	wantCredentialRefused(t, "GetSecretVersion without credentials", err, true,
		"secretmanager.googleapis.com", "google.cloud.secretmanager.v1.SecretManagerService.GetSecretVersion")
	if _, err := owner.GetSecretVersion(ctx, &secretmanagerpb.GetSecretVersionRequest{Name: version}); err != nil {
		t.Errorf("GetSecretVersion with the instance's token: %v", err)
	}

	got, err := owner.AccessSecretVersion(ctx, &secretmanagerpb.AccessSecretVersionRequest{Name: version})
	if err != nil || string(got.GetPayload().GetData()) != "dummy-not-a-secret" {
		t.Fatalf("AccessSecretVersion with the instance's token = %v, %v", got, err)
	}

	// REST: the official REST client, and the raw request.
	rest := secretsRESTClient(t, h)
	if got, err := rest.AccessSecretVersion(ctx, &secretmanagerpb.AccessSecretVersionRequest{Name: version}); err != nil ||
		string(got.GetPayload().GetData()) != "dummy-not-a-secret" {
		t.Errorf("REST AccessSecretVersion with the instance's token = %v, %v", got, err)
	}
	restNone, err := secretmanager.NewRESTClient(ctx, option.WithEndpoint("http://"+endpoint), option.WithoutAuthentication())
	if err != nil {
		t.Fatal(err)
	}
	defer restNone.Close()
	_, err = restNone.AccessSecretVersion(ctx, &secretmanagerpb.AccessSecretVersionRequest{Name: version})
	if st, _ := status.FromError(err); st.Code() != codes.Unauthenticated {
		t.Errorf("REST AccessSecretVersion without credentials = %v; want UNAUTHENTICATED", err)
	}
	for _, c := range []struct{ what, auth string }{{"no Authorization", ""}, {"a token not minted here", "Bearer cbl_not-minted-here"}} {
		req, _ := http.NewRequest(http.MethodGet, "http://"+endpoint+"/v1/"+version+":access", nil)
		if c.auth != "" {
			req.Header.Set("Authorization", c.auth)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		var body struct {
			Error struct {
				Code   int    `json:"code"`
				Status string `json:"status"`
			} `json:"error"`
		}
		if resp.StatusCode != http.StatusUnauthorized || json.Unmarshal(b, &body) != nil || body.Error.Code != 401 ||
			body.Error.Status != "UNAUTHENTICATED" || strings.Contains(string(b), "dummy-not-a-secret") ||
			strings.Contains(string(b), "ZHVtbXktbm90LWEtc2VjcmV0") {
			t.Errorf("GET :access with %s = %d %s; want 401 UNAUTHENTICATED and no payload", c.what, resp.StatusCode, b)
		}
	}
}

// covers: google.cloud.parametermanager.v1.ParameterManager/RenderParameterVersion
//
// TestParameterRenderNeedsCredential (#3385): a rendered parameter version
// carries the payloads of the secrets it references, so
// RenderParameterVersion, like AccessSecretVersion, is refused Google's 401
// without a credential the instance issued, over gRPC and REST, and served
// with the instance's own token. Reading the version itself needs one too,
// as every call does (#3413).
func TestParameterRenderNeedsCredential(t *testing.T) {
	h := New(t)
	ctx := h.Context()
	addr := h.Endpoint(EnvParameterManager)
	c := parameterManagerClients(t, h)["grpc"]
	parent := "projects/" + h.Project() + "/locations/global"
	p, err := c.CreateParameter(ctx, &pmpb.CreateParameterRequest{Parent: parent, ParameterId: "render-auth-3385",
		Parameter: &pmpb.Parameter{Format: pmpb.ParameterFormat_UNFORMATTED}})
	if err != nil {
		t.Fatal(err)
	}
	v, err := c.CreateParameterVersion(ctx, &pmpb.CreateParameterVersionRequest{Parent: p.GetName(), ParameterVersionId: "v1",
		ParameterVersion: &pmpb.ParameterVersion{Payload: &pmpb.ParameterVersionPayload{Data: []byte("dummy")}}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = c.DeleteParameterVersion(ctx, &pmpb.DeleteParameterVersionRequest{Name: v.GetName()})
		_ = c.DeleteParameter(ctx, &pmpb.DeleteParameterRequest{Name: p.GetName()})
	})
	none, err := parametermanager.NewClient(ctx, option.WithEndpoint(addr), option.WithoutAuthentication(),
		option.WithGRPCDialOption(grpc.WithTransportCredentials(insecure.NewCredentials())))
	if err != nil {
		t.Fatal(err)
	}
	defer none.Close()
	restNone, err := parametermanager.NewRESTClient(ctx, option.WithEndpoint("http://"+addr), option.WithoutAuthentication())
	if err != nil {
		t.Fatal(err)
	}
	defer restNone.Close()
	for transport, cl := range map[string]*parametermanager.Client{"grpc": none, "rest": restNone} {
		_, err := cl.RenderParameterVersion(ctx, &pmpb.RenderParameterVersionRequest{Name: v.GetName()})
		if st, _ := status.FromError(err); st.Code() != codes.Unauthenticated ||
			!strings.HasPrefix(st.Message(), "Request is missing required authentication credential.") {
			t.Errorf("%s RenderParameterVersion without credentials = %v; want UNAUTHENTICATED", transport, err)
		}
		// As every call is without one (#3413).
		if _, err := cl.GetParameterVersion(ctx, &pmpb.GetParameterVersionRequest{Name: v.GetName()}); status.Code(err) != codes.Unauthenticated {
			t.Errorf("%s GetParameterVersion without credentials = %v; want UNAUTHENTICATED", transport, err)
		}
		if _, err := c.GetParameterVersion(ctx, &pmpb.GetParameterVersionRequest{Name: v.GetName()}); err != nil {
			t.Errorf("GetParameterVersion with the instance's token: %v", err)
		}
	}
	for transport, cl := range parameterManagerClients(t, h) {
		r, err := cl.RenderParameterVersion(ctx, &pmpb.RenderParameterVersionRequest{Name: v.GetName()})
		if err != nil || string(r.GetRenderedPayload()) != "dummy" {
			t.Errorf("%s RenderParameterVersion with the instance's token = %v, %v", transport, r, err)
		}
	}
}

// TestSecretPayloadEncryptedInEtcd (#3385): the Kubernetes Secret a version
// is kept in is stored in the cluster's etcd encrypted with secretbox: every
// value under /registry/secrets/ carries the provider's prefix, and none
// holds the payload. Read from etcd itself, through etcdctl in its pod; no
// value is printed.
func TestSecretPayloadEncryptedInEtcd(t *testing.T) {
	h := New(t)
	kubeconfig := strings.TrimSpace(os.Getenv(envKubeconfig))
	if kubeconfig == "" {
		t.Skipf("%s is not set: etcd is read through the cluster", envKubeconfig)
	}
	ctx := h.Context()
	sm := secretsClient(t, h)
	const marker = "dummy-etcd-marker-3385"
	parent := secretsParent(h)
	name := parent + "/secrets/etcd-at-rest-3385"
	if _, err := sm.CreateSecret(ctx, &secretmanagerpb.CreateSecretRequest{Parent: parent, SecretId: "etcd-at-rest-3385",
		Secret: &secretmanagerpb.Secret{Replication: &secretmanagerpb.Replication{
			Replication: &secretmanagerpb.Replication_Automatic_{Automatic: &secretmanagerpb.Replication_Automatic{}}}}}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sm.DeleteSecret(context.Background(), &secretmanagerpb.DeleteSecretRequest{Name: name}) })
	if _, err := sm.AddSecretVersion(ctx, &secretmanagerpb.AddSecretVersionRequest{Parent: name,
		Payload: &secretmanagerpb.SecretPayload{Data: []byte(marker)}}); err != nil {
		t.Fatal(err)
	}
	kubectl := func(args ...string) ([]byte, error) {
		c, cancel := context.WithTimeout(ctx, 2*time.Minute)
		defer cancel()
		return exec.CommandContext(c, "kubectl", append([]string{"--kubeconfig", kubeconfig}, args...)...).Output()
	}
	pod, err := kubectl("-n", "kube-system", "get", "pods", "-l", "component=etcd", "-o", "jsonpath={.items[0].metadata.name}")
	if err != nil || len(pod) == 0 {
		t.Fatalf("find the etcd pod: %v", err)
	}
	out, err := kubectl("-n", "kube-system", "exec", string(pod), "--", "etcdctl", "--endpoints=https://127.0.0.1:2379",
		"--cacert=/etc/kubernetes/pki/etcd/ca.crt", "--cert=/etc/kubernetes/pki/etcd/server.crt",
		"--key=/etc/kubernetes/pki/etcd/server.key", "get", "/registry/secrets/", "--prefix", "-w", "json")
	if err != nil {
		t.Fatalf("etcdctl get /registry/secrets/: %v", err)
	}
	var resp struct {
		KVs []struct {
			Key   []byte `json:"key"`
			Value []byte `json:"value"`
		} `json:"kvs"`
	}
	if err := json.Unmarshal(out, &resp); err != nil || len(resp.KVs) == 0 {
		t.Fatalf("etcdctl's answer: %v (%d keys)", err, len(resp.KVs))
	}
	for _, kv := range resp.KVs {
		if !strings.HasPrefix(string(kv.Value), "k8s:enc:secretbox:v1:") {
			t.Errorf("%s is stored without secretbox encryption", kv.Key)
		}
		if strings.Contains(string(kv.Value), marker) {
			t.Errorf("%s holds the payload in plain form", kv.Key)
		}
	}
}

// TestSecretPayloadWithTheADCFixture (#3385): the official client given
// `cloudburrow env`'s application default credentials, the generated
// fixture, and the plaintext endpoint reads a payload: what it sends (a
// self-signed JWT, or a token from the fixture's local token endpoint) is a
// credential the instance issued.
func TestSecretPayloadWithTheADCFixture(t *testing.T) {
	h := New(t)
	path := credentialsFixture(t)
	ctx := h.Context()
	owner := secretsClient(t, h)
	parent := secretsParent(h)
	name := parent + "/secrets/adc-fixture-3385"
	if _, err := owner.CreateSecret(ctx, &secretmanagerpb.CreateSecretRequest{Parent: parent, SecretId: "adc-fixture-3385",
		Secret: &secretmanagerpb.Secret{Replication: &secretmanagerpb.Replication{
			Replication: &secretmanagerpb.Replication_Automatic_{Automatic: &secretmanagerpb.Replication_Automatic{}}}}}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = owner.DeleteSecret(context.Background(), &secretmanagerpb.DeleteSecretRequest{Name: name}) })
	if _, err := owner.AddSecretVersion(ctx, &secretmanagerpb.AddSecretVersionRequest{Parent: name,
		Payload: &secretmanagerpb.SecretPayload{Data: []byte("dummy-adc")}}); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", path)
	c, err := secretmanager.NewClient(ctx, option.WithEndpoint(h.Endpoint(EnvSecrets)),
		option.WithGRPCDialOption(grpc.WithTransportCredentials(insecure.NewCredentials())))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	got, err := c.AccessSecretVersion(ctx, &secretmanagerpb.AccessSecretVersionRequest{Name: name + "/versions/1"})
	if err != nil || string(got.GetPayload().GetData()) != "dummy-adc" {
		t.Fatalf("AccessSecretVersion with the ADC fixture = %v, %v", got, err)
	}
}

// curlAuthHeader is a curl -H argument presenting the instance's token
// (#3413) from a file of the test's own, "@file", so the token is in no
// process's arguments.
func curlAuthHeader(t *testing.T, h *Harness) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "auth-header")
	if err := os.WriteFile(path, []byte("Authorization: Bearer "+instanceToken(t, h)+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return "@" + path
}
