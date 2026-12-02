//go:build compat

package compat

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	aiplatform "cloud.google.com/go/aiplatform/apiv1"
	"cloud.google.com/go/aiplatform/apiv1/aiplatformpb"
	"cloud.google.com/go/alloydb/apiv1/alloydbpb"
	"golang.org/x/oauth2"
	"golang.org/x/oauth2/google"
	"google.golang.org/api/option"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	grpcoauth "google.golang.org/grpc/credentials/oauth"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/structpb"
)

// The AlloyDB Omni engine's model relay (#2290), which `env` names.
const (
	EnvAlloyDBOmniRelay = "CLOUDBURROW_TEST_ALLOYDB_OMNI_RELAY"
	EnvAlloyDBOmniKeys  = "CLOUDBURROW_TEST_ALLOYDB_OMNI_KEYS"
)

// TestAlloyDBOmniModelRelay2290 (#2290): what an AlloyDB Omni server's ML
// agent is given, with the official Go clients standing in for the agent
// (no test runs Omni: its licence terms are the end user's to accept).
// The official AlloyDB client creates a primary; its server's service
// account key file, read by the official oauth2/google library, gets an
// access token from oauth2.googleapis.com/token at the relay (TLS, the
// AlloyDB CA, SNI the Google name); the official Vertex AI client, with
// that token, embeds and generates through the relay over gRPC, the same
// answer the local endpoint gives it directly, and a self-signed JWT of
// the key embeds over REST. A call without a token is UNAUTHENTICATED.
// Cloud Monitoring's official client then reads the calls as the node's
// node/mlintegration/model_call_count and model_error_count. In the
// cluster the relay is a Service of its own at port 443, which the
// server's pod reaches.
//
// covers: google.cloud.alloydb.v1.AlloyDBAdmin/CreateCluster, google.cloud.alloydb.v1.AlloyDBAdmin/CreateInstance, google.cloud.aiplatform.v1.PredictionService/Predict, google.cloud.aiplatform.v1.PredictionService/GenerateContent, google.monitoring.v3.MetricService/ListTimeSeries
func TestAlloyDBOmniModelRelay2290(t *testing.T) {
	h := New(t)
	relay := strings.TrimSpace(os.Getenv(EnvAlloyDBOmniRelay))
	keys := strings.TrimSpace(os.Getenv(EnvAlloyDBOmniKeys))
	caFile := strings.TrimSpace(os.Getenv(EnvAlloyDBCA))
	if relay == "" || keys == "" || caFile == "" {
		t.Skipf("%s, %s and %s are required", EnvAlloyDBOmniRelay, EnvAlloyDBOmniKeys, EnvAlloyDBCA)
	}
	h.Endpoint(EnvLocalAI)
	direct := predictionClientAt(t, h, EnvEmbeddings)
	c := alloyDBClients(t, h)["grpc"]
	mc := alloyDBMonitoring(t, h)
	project := h.Project()
	ctx := alloyDBWait(t)

	loc := "projects/" + project + "/locations/us-central1"
	id := fmt.Sprintf("omniml-%d", time.Now().UnixNano()%1e6)
	name := loc + "/clusters/" + id
	t.Cleanup(func() {
		if op, err := c.DeleteCluster(context.Background(), &alloydbpb.DeleteClusterRequest{Name: name, Force: true}); err == nil {
			_ = op.Wait(alloyDBWait(t))
		}
	})
	op, err := c.CreateCluster(ctx, &alloydbpb.CreateClusterRequest{Parent: loc, ClusterId: id, Cluster: &alloydbpb.Cluster{
		PscConfig:   &alloydbpb.Cluster_PscConfig{PscEnabled: true},
		InitialUser: &alloydbpb.UserPassword{User: "postgres", Password: "burrow-pw"}}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := waitLRO(ctx, op); err != nil {
		t.Fatal(err)
	}
	iop, err := c.CreateInstance(ctx, &alloydbpb.CreateInstanceRequest{Parent: name, InstanceId: "primary", Instance: &alloydbpb.Instance{
		InstanceType: alloydbpb.Instance_PRIMARY, MachineConfig: &alloydbpb.Instance_MachineConfig{CpuCount: 2}}})
	if err != nil {
		t.Fatal(err)
	}
	primary, err := waitLRO(ctx, iop)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256([]byte(primary.GetName()))
	server := "alloydb-" + hex.EncodeToString(sum[:6])
	key, err := os.ReadFile(filepath.Join(keys, server+".json"))
	if err != nil {
		t.Fatalf("the primary's key: %v", err)
	}
	var kf map[string]string
	if err := json.Unmarshal(key, &kf); err != nil || kf["type"] != "service_account" ||
		kf["client_email"] != server+"@"+project+".iam.gserviceaccount.com" || kf["token_uri"] != "https://oauth2.googleapis.com/token" {
		t.Fatalf("the primary's key file: %v %v", kf["client_email"], err)
	}

	// Every Google name resolves to the relay, as the server's /etc/hosts
	// makes them: nothing here dials anything else.
	pem, err := os.ReadFile(caFile)
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(pem) {
		t.Fatalf("%s holds no certificate", caFile)
	}
	dial := func(ctx context.Context, network, _ string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, network, relay)
	}
	hc := &http.Client{Timeout: 5 * time.Minute, Transport: &http.Transport{Proxy: nil, DialContext: dial, ForceAttemptHTTP2: true,
		TLSClientConfig: &tls.Config{RootCAs: pool}}}
	actx := context.WithValue(ctx, oauth2.HTTPClient, hc)
	const scope = "https://www.googleapis.com/auth/cloud-platform"
	creds, err := google.CredentialsFromJSONWithType(actx, key, google.ServiceAccount, scope)
	if err != nil {
		t.Fatal(err)
	}
	tok, err := creds.TokenSource.Token()
	if err != nil {
		t.Fatalf("the key's JWT-bearer grant: %v", err)
	}
	if !strings.HasPrefix(tok.AccessToken, "ya29.") {
		t.Errorf("the access token %.8s...", tok.AccessToken)
	}
	vertex := func(withToken bool) *aiplatform.PredictionClient {
		opts := []grpc.DialOption{
			grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return dial(ctx, "tcp", "") }),
			grpc.WithTransportCredentials(credentials.NewTLS(&tls.Config{RootCAs: pool, ServerName: "us-central1-aiplatform.googleapis.com"})),
		}
		if withToken {
			opts = append(opts, grpc.WithPerRPCCredentials(grpcoauth.TokenSource{TokenSource: creds.TokenSource}))
		}
		conn, err := grpc.NewClient("passthrough:///us-central1-aiplatform.googleapis.com:443", opts...)
		if err != nil {
			t.Fatal(err)
		}
		pc, err := aiplatform.NewPredictionClient(ctx, option.WithGRPCConn(conn))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = pc.Close() })
		return pc
	}
	pc := vertex(true)

	const text = "A burrow keeps the colony dry through the winter."
	in, _ := structpb.NewValue(map[string]any{"content": text})
	embed := loc + "/publishers/google/models/" + embeddingModel
	values := func(resp *aiplatformpb.PredictResponse) []float64 {
		vals := resp.GetPredictions()[0].GetStructValue().GetFields()["embeddings"].GetStructValue().GetFields()["values"].GetListValue().GetValues()
		out := make([]float64, len(vals))
		for i, v := range vals {
			out[i] = v.GetNumberValue()
		}
		return out
	}
	want, err := direct.Predict(ctx, &aiplatformpb.PredictRequest{Endpoint: embed, Instances: []*structpb.Value{in}})
	if err != nil {
		t.Fatalf("the local endpoint's embedding: %v", err)
	}
	for i := 0; i < 2; i++ {
		got, err := pc.Predict(ctx, &aiplatformpb.PredictRequest{Endpoint: embed, Instances: []*structpb.Value{in}})
		if err != nil {
			t.Fatalf("Predict through the relay: %v", err)
		}
		g, w := values(got), values(want)
		if len(g) != 768 || len(g) != len(w) {
			t.Fatalf("Predict through the relay: %d values, the endpoint's %d", len(g), len(w))
		}
		for j := range g {
			if d := g[j] - w[j]; d > 1e-6 || d < -1e-6 {
				t.Fatalf("value %d: %v through the relay, %v from the endpoint", j, g[j], w[j])
			}
		}
	}
	// A model the local endpoint does not serve is its NOT_FOUND.
	if _, err := pc.Predict(ctx, &aiplatformpb.PredictRequest{Endpoint: loc + "/publishers/google/models/text-embedding-005",
		Instances: []*structpb.Value{in}}); status.Code(err) != codes.NotFound {
		t.Errorf("Predict of text-embedding-005: %v, want the endpoint's NOT_FOUND", err)
	}
	maxTokens := int32(4)
	if gc, err := pc.GenerateContent(ctx, &aiplatformpb.GenerateContentRequest{
		Model:            "projects/" + project + "/locations/global/publishers/google/models/" + localModel,
		Contents:         []*aiplatformpb.Content{{Role: "user", Parts: []*aiplatformpb.Part{{Data: &aiplatformpb.Part_Text{Text: "Name a burrowing animal."}}}}},
		GenerationConfig: &aiplatformpb.GenerationConfig{MaxOutputTokens: &maxTokens}}); err != nil || len(gc.GetCandidates()) == 0 {
		t.Errorf("GenerateContent through the relay: %v %v", gc, err)
	}

	// REST, signed in with the key's self-signed JWT.
	jwt, err := google.JWTAccessTokenSourceWithScope(key, scope)
	if err != nil {
		t.Fatal(err)
	}
	rest := &http.Client{Timeout: 5 * time.Minute, Transport: &oauth2.Transport{Source: jwt, Base: hc.Transport}}
	res, err := rest.Post("https://us-central1-aiplatform.googleapis.com/v1/"+embed+":predict", "application/json",
		strings.NewReader(`{"instances":[{"content":"`+text+`"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	var rp struct {
		Predictions []struct{ Embeddings struct{ Values []float64 } }
	}
	_ = json.NewDecoder(res.Body).Decode(&rp)
	_ = res.Body.Close()
	if res.StatusCode != http.StatusOK || len(rp.Predictions) != 1 || len(rp.Predictions[0].Embeddings.Values) != 768 {
		t.Errorf("REST predict with a self-signed JWT: %d, %d predictions", res.StatusCode, len(rp.Predictions))
	}

	// Without a token: UNAUTHENTICATED, as Google's front end answers.
	if _, err := vertex(false).Predict(ctx, &aiplatformpb.PredictRequest{Endpoint: embed, Instances: []*structpb.Value{in}}); status.Code(err) != codes.Unauthenticated {
		t.Errorf("Predict without a token: %v", err)
	}
	if res, err := hc.Post("https://us-central1-aiplatform.googleapis.com/v1/"+embed+":predict", "application/json", strings.NewReader("{}")); err != nil ||
		res.StatusCode != http.StatusUnauthorized {
		t.Errorf("REST predict without a token: %v %v", res, err)
	} else {
		_, _ = io.Copy(io.Discard, res.Body)
		_ = res.Body.Close()
	}

	// In the cluster: the relay's own Service at 443, which the server's
	// pod reaches.
	if kc := strings.TrimSpace(os.Getenv(envKubeconfig)); kc != "" {
		kubectl := func(args ...string) (string, error) {
			out, err := exec.Command("kubectl", append([]string{"--kubeconfig", kc, "-n", "cloudburrow"}, args...)...).CombinedOutput()
			return strings.TrimSpace(string(out)), err
		}
		svc, err := kubectl("get", "service", "cloudburrow-host-alloydb-googleapis", "-o", "jsonpath={.spec.clusterIP} {.spec.ports[0].port}")
		f := strings.Fields(svc)
		if err != nil || len(f) != 2 || net.ParseIP(f[0]) == nil || f[1] != "443" {
			t.Fatalf("the relay's Service: %q %v", svc, err)
		}
		if out, err := kubectl("exec", "deployment/"+server, "-c", server, "--", "bash", "-c",
			"exec 3<>/dev/tcp/"+f[0]+"/443 && echo reached"); err != nil || !strings.Contains(out, "reached") {
			t.Errorf("the server's pod reaching %s:443: %q %v", f[0], out, err)
		}
	} else {
		t.Logf("%s is not set: the relay's Service is not checked", envKubeconfig)
	}

	// The node's series: the relay's calls, the unauthenticated ones not.
	node := fmt.Sprintf(`resource.labels.cluster_id = %q AND resource.labels.instance_id = "primary"`, id)
	type check struct {
		metric, filter string
		want           int64
	}
	checks := []check{
		{"model_call_count", fmt.Sprintf(`metric.labels.provider = "google" AND metric.labels.model_type = "text_embedding" AND metric.labels.model_qualified_name = %q`, embeddingModel), 3},
		{"model_call_count", `metric.labels.provider = "google" AND metric.labels.model_type = "text_embedding" AND metric.labels.model_qualified_name = "text-embedding-005"`, 1},
		{"model_call_count", fmt.Sprintf(`metric.labels.provider = "google" AND metric.labels.model_type = "llm" AND metric.labels.model_qualified_name = %q`, localModel), 1},
		{"model_error_count", `metric.labels.error_code = "ERROR_4XX" AND metric.labels.provider = "google" AND metric.labels.model_qualified_name = "text-embedding-005"`, 1},
	}
	for deadline := time.Now().Add(4 * time.Minute); ; {
		var missing []string
		for _, ck := range checks {
			ts := alloyDBSeries(ctx, t, mc, project, "node/mlintegration/"+ck.metric, node+" AND "+ck.filter)
			if n := pointSum(ts); n != ck.want {
				missing = append(missing, fmt.Sprintf("%s %s = %d, want %d", ck.metric, ck.filter, n, ck.want))
			}
			if len(ts) > 0 {
				if r := ts[0].GetResource(); r.GetType() != "alloydb.googleapis.com/InstanceNode" || r.GetLabels()["node_id"] == "" {
					t.Errorf("%s's resource = %v", ck.metric, r)
				}
			}
		}
		if len(missing) == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("node/mlintegration series: %s", strings.Join(missing, "; "))
		}
		time.Sleep(10 * time.Second)
	}
}
