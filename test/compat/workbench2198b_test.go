//go:build compat

package compat

import (
	"context"
	"crypto"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/aiplatform/apiv1/aiplatformpb"
	nbpb "cloud.google.com/go/notebooks/apiv2/notebookspb"
	"github.com/google/uuid"
)

// verifyIDToken checks an RS256 identity token against the instance's
// signing keys (the metadata server's /certs, a JWKS) and returns its
// claims.
func verifyIDToken(t *testing.T, metadataAddr, tok string) map[string]any {
	t.Helper()
	parts := strings.Split(strings.TrimSpace(tok), ".")
	if len(parts) != 3 {
		t.Fatalf("the identity token is not a JWT: %.80q", tok)
	}
	var header struct{ Alg, Kid string }
	hb, _ := base64.RawURLEncoding.DecodeString(parts[0])
	if json.Unmarshal(hb, &header) != nil || header.Alg != "RS256" {
		t.Fatalf("the token's header = %s", hb)
	}
	resp, err := http.Get("http://" + metadataAddr + "/certs")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	var jwks struct {
		Keys []struct{ Kid, N, E string }
	}
	if err := json.Unmarshal(body, &jwks); err != nil {
		t.Fatalf("the instance's /certs: %v %s", err, body)
	}
	var key *rsa.PublicKey
	for _, k := range jwks.Keys {
		if k.Kid == header.Kid {
			n, _ := base64.RawURLEncoding.DecodeString(k.N)
			e, _ := base64.RawURLEncoding.DecodeString(k.E)
			key = &rsa.PublicKey{N: new(big.Int).SetBytes(n), E: int(new(big.Int).SetBytes(e).Int64())}
		}
	}
	if key == nil {
		t.Fatalf("no key %q in the instance's /certs", header.Kid)
	}
	sig, _ := base64.RawURLEncoding.DecodeString(parts[2])
	sum := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if err := rsa.VerifyPKCS1v15(key, crypto.SHA256, sum[:], sig); err != nil {
		t.Fatalf("the identity token's signature does not verify against the instance's keys: %v", err)
	}
	cb, _ := base64.RawURLEncoding.DecodeString(parts[1])
	var claims map[string]any
	if err := json.Unmarshal(cb, &claims); err != nil {
		t.Fatal(err)
	}
	return claims
}

// covers: google.cloud.notebooks.v2.NotebookService/CreateInstance, google.cloud.notebooks.v2.NotebookService/DeleteInstance
//
// TestWorkbenchJupyterLabBearerAndIdentity (#2198): an instance's
// proxy_uri, which refuses a request with neither the console's session
// nor a token, takes a bearer token (Authorization: Bearer, as Google's
// proxy does) in place of the session; and the instance's metadata
// server mints identity tokens for its service account, as a Compute
// Engine VM's does: Google's google.oauth2.id_token.fetch_id_token in
// the kernel gets one for an audience, standard format (aud, azp, sub,
// iss); format=full adds email and google.compute_engine (the instance's
// name, ID, zone and project); every one verifies against the instance's
// IAM signing keys; a request without an audience is refused. Google's
// JupyterLab plugins run in it with the instance's gcloud: the Dataproc
// plugin's credentials are its project and region, its browser-side API
// URLs the instance's JupyterLab's own routes (which list the clusters),
// the BigQuery plugin lists projects and datasets, and the Cloud Storage
// plugin buckets.
func TestWorkbenchJupyterLabBearerAndIdentity(t *testing.T) {
	h := New(t)
	_, clients := workbenchClients(t, h)
	runShardEndpoint(h, "CLOUDBURROW_TEST_RUN_BIGQUERY", EnvBigQuery)
	meta := h.Endpoint(EnvMetadata)
	c := clients["grpc"]
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
	t.Cleanup(cancel)
	project := strings.TrimSpace(os.Getenv(EnvBigQueryProject))
	if project == "" {
		t.Skipf("%s is not set", EnvBigQueryProject)
	}
	id := "wb-id-" + strings.ReplaceAll(uuid.NewString(), "-", "")[:8]
	op, err := c.CreateInstance(ctx, &nbpb.CreateInstanceRequest{Parent: "projects/" + project + "/locations/us-central1-a", InstanceId: id,
		Instance: &nbpb.Instance{Infrastructure: &nbpb.Instance_GceSetup{GceSetup: &nbpb.GceSetup{}}}})
	if err != nil {
		t.Fatalf("CreateInstance: %v", err)
	}
	in, err := op.Wait(ctx)
	if err != nil {
		t.Fatalf("the create operation: %v", err)
	}
	t.Cleanup(func() {
		if op, err := c.DeleteInstance(context.Background(), &nbpb.DeleteInstanceRequest{Name: in.GetName()}); err == nil {
			_ = op.Wait(context.Background())
		}
	})
	m := proxyURIRE.FindStringSubmatch(in.GetProxyUri())
	if m == nil {
		t.Fatalf("proxy_uri %q", in.GetProxyUri())
	}
	getPath := func(path, auth string) (int, string) {
		req, _ := http.NewRequest(http.MethodGet, "http://127.0.0.1:"+m[2]+path, nil)
		req.Host = in.GetProxyUri()
		if auth != "" {
			req.Header.Set("Authorization", auth)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}
	get := func(auth string) (int, string) { return getPath("/api/status", auth) }
	if code, _ := get(""); code != http.StatusUnauthorized {
		t.Errorf("no session and no token = %d, want 401", code)
	}
	// The instance's own access token, for application default
	// credentials, as `gcloud auth print-access-token` gives one: the
	// metadata server mints none to a program on this machine (#3388).
	bearer := "Bearer " + instanceToken(t, h)
	if code, body := get(bearer); code != http.StatusOK || !strings.Contains(body, "started") {
		t.Errorf("a bearer token = %d %.200s, want the server's status", code, body)
	}

	// Google's JupyterLab plugins, as on a Workbench VM, read the
	// instance's gcloud configuration and reach the instance's APIs.
	var creds struct {
		ProjectID   string `json:"project_id"`
		RegionID    string `json:"region_id"`
		ConfigError int    `json:"config_error"`
		LoginError  int    `json:"login_error"`
	}
	if code, body := getPath("/dataproc-plugin/credentials", bearer); code != http.StatusOK || json.Unmarshal([]byte(body), &creds) != nil ||
		creds.ProjectID != project || creds.RegionID != "us-central1" || creds.ConfigError != 0 || creds.LoginError != 0 {
		t.Errorf("the Dataproc plugin's credentials = %d project %q region %q errors %d/%d", code, creds.ProjectID, creds.RegionID, creds.ConfigError, creds.LoginError)
	}
	var urls map[string]string
	if code, body := getPath("/dataproc-plugin/getGcpServiceUrls", bearer); code != http.StatusOK || json.Unmarshal([]byte(body), &urls) != nil {
		t.Errorf("the Dataproc plugin's service URLs = %d %.300s", code, body)
	}
	// Its browser side calls the APIs itself, through the instance's
	// JupyterLab.
	prefix := "http://" + in.GetProxyUri() + "/cloudburrow-api/"
	if !strings.HasPrefix(urls["dataproc_url"], prefix) || !strings.HasPrefix(urls["bigquery_url"], prefix) {
		t.Errorf("the Dataproc plugin's service URLs = %v, want the instance's %s routes", urls, prefix)
	} else {
		path := strings.TrimPrefix(urls["dataproc_url"], "http://"+in.GetProxyUri()) + "v1/projects/" + project + "/regions/us-central1/clusters"
		code, body := getPath(path, bearer)
		if os.Getenv(EnvDataproc) != "" {
			if code != http.StatusOK || !strings.HasPrefix(strings.TrimSpace(body), "{") {
				t.Errorf("listing clusters from the page = %d %.300s", code, body)
			}
		} else if code != http.StatusBadRequest || !strings.Contains(body, "refused this request locally") {
			// An instance without Dataproc: the plugin's calls end at
			// CloudBurrow's refusal, never at Google.
			t.Errorf("listing clusters from the page, Dataproc not served = %d %.300s; want CloudBurrow's local refusal", code, body)
		}
	}
	// Its principal is the instance's service account (OAuth 2.0
	// userinfo for the instance's token).
	var identity struct {
		Principal string `json:"principal"`
		Project   string `json:"project"`
	}
	if code, body := getPath("/bigquery-jupyter-plugin/config", bearer); code != http.StatusOK || json.Unmarshal([]byte(body), &identity) != nil ||
		!strings.HasSuffix(identity.Principal, ".gserviceaccount.com") || identity.Project != project {
		t.Errorf("the BigQuery plugin's identity = %d %.300s", code, body)
	}
	if code, body := getPath("/bigquery-jupyter-plugin/projects", bearer); code != http.StatusOK || !strings.Contains(body, `"`+project+`"`) {
		t.Errorf("the BigQuery plugin's projects = %d %.300s", code, body)
	}
	if code, body := getPath("/bigquery-jupyter-plugin/datasets?project_id="+project, bearer); code != http.StatusOK || strings.Contains(body, `"error"`) {
		t.Errorf("the BigQuery plugin's datasets = %d %.300s", code, body)
	}
	if code, body := getPath("/gcs-jupyter-plugin/api/storage/listBuckets", bearer); code != http.StatusOK || strings.Contains(body, `"error"`) {
		t.Errorf("the Cloud Storage plugin's buckets = %d %.300s", code, body)
	}

	lab := openJupyterLab(t, in.GetProxyUri(), in.GetName())
	out, status := lab.execute(`
import subprocess
print("gcloudproject", subprocess.run(["gcloud", "config", "get", "project"], capture_output=True, text=True).stdout.strip())
import google.auth.transport.requests, google.oauth2.id_token, os, urllib.request
print("fetched", google.oauth2.id_token.fetch_id_token(google.auth.transport.requests.Request(), "https://service.example.test"))
host = os.environ["GCE_METADATA_HOST"]
def md(path):
    r = urllib.request.Request("http://" + host + "/computeMetadata/v1/instance/service-accounts/default/" + path, headers={"Metadata-Flavor": "Google"})
    try:
        return urllib.request.urlopen(r).read().decode()
    except urllib.error.HTTPError as e:
        return "HTTP %d" % e.code
print("standard", md("identity?audience=https://standard.example.test"))
print("full", md("identity?audience=https://full.example.test&format=full"))
print("noaudience", md("identity"))
print("email", md("email"))
import json
tok = json.loads(md("token"))["access_token"]
ui = urllib.request.Request("http://" + host + "/oauth2/v3/userinfo", headers={"Authorization": "Bearer " + tok})
print("tokenaccount", json.loads(urllib.request.urlopen(ui).read().decode())["email"])
`)
	if status != "ok" {
		t.Fatalf("the cell = %s: %s", status, out)
	}
	field := func(name string) string {
		r := regexp.MustCompile(`(?m)^` + name + ` (\S+)`).FindStringSubmatch(out)
		if r == nil {
			t.Fatalf("no %s in %q", name, out)
		}
		return r[1]
	}
	email := field("email")
	// Google's fetch_id_token asks the metadata server for format=full.
	if fetched := verifyIDToken(t, meta, field("fetched")); fetched["aud"] != "https://service.example.test" || fetched["email"] != email {
		t.Errorf("fetch_id_token's claims = %v", fetched)
	}
	std := verifyIDToken(t, meta, field("standard"))
	if std["aud"] != "https://standard.example.test" || std["iss"] != "https://accounts.google.com" || std["sub"] == nil || std["azp"] != std["sub"] || std["email"] != nil {
		t.Errorf("the standard token's claims = %v", std)
	}
	full := verifyIDToken(t, meta, field("full"))
	ce, _ := full["google"].(map[string]any)["compute_engine"].(map[string]any)
	if full["aud"] != "https://full.example.test" || full["email"] != email || full["email_verified"] != true || ce == nil ||
		ce["instance_name"] != id || ce["instance_id"] != in.GetId() || ce["zone"] != "us-central1-a" || ce["project_id"] != project {
		t.Errorf("the full token's claims = %v", full)
	}
	if field("gcloudproject") != project {
		t.Errorf("gcloud's project in the instance = %q, want %s", field("gcloudproject"), project)
	}
	// The notebook's token is its instance's service account's, the
	// Compute Engine default one here, never the CloudBurrow instance's own
	// (#3398).
	if acct := field("tokenaccount"); acct != email || !strings.HasSuffix(email, "-compute@developer.gserviceaccount.com") {
		t.Errorf("the notebook's token is %q's, its email %q: want the instance's Compute Engine default service account", acct, email)
	}
	if !strings.Contains(out, "noaudience HTTP 400") {
		t.Errorf("identity without an audience: %q, want HTTP 400", out)
	}
}

// covers: google.cloud.aiplatform.v1.NotebookService/AssignNotebookRuntime, google.cloud.aiplatform.v1.NotebookService/GetNotebookRuntime, google.cloud.aiplatform.v1.NotebookService/StopNotebookRuntime
//
// TestColabEnterpriseRuntimeJupyterServer (#2198): a Colab Enterprise
// runtime the official aiplatform client assigns runs the real Jupyter
// Server, as Google's runtimes do: RUNNING, its proxy_uri is
// HASH-dot-REGION.notebooks.localhost:PORT, where the console serves the
// runtime's JupyterLab; the server's kernels include the one the
// runtime's cells run on; a new Python 3 kernel queries the instance's
// BigQuery with Google's client and %%bigquery, its home /home/colab, and
// cannot reach the internet. A stopped runtime has no proxy_uri.
func TestColabEnterpriseRuntimeJupyterServer(t *testing.T) {
	h := New(t)
	_, clients := notebookClients(t, h)
	runShardEndpoint(h, "CLOUDBURROW_TEST_RUN_BIGQUERY", EnvBigQuery)
	// For grantBigQueryUser.
	shardEndpoint(h, "CLOUDBURROW_TEST_RUN_RESOURCEMANAGER", EnvResourceManager)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
	t.Cleanup(cancel)
	c := clients["grpc"]
	// The runtime's project is the one its BigQuery client queries.
	project := strings.TrimSpace(os.Getenv(EnvBigQueryProject))
	if project == "" {
		t.Skipf("%s is not set", EnvBigQueryProject)
	}
	parent := fmt.Sprintf("projects/%s/locations/us-central1", project)
	suffix := strings.ReplaceAll(uuid.NewString(), "-", "")[:8]
	top, err := c.CreateNotebookRuntimeTemplate(ctx, &aiplatformpb.CreateNotebookRuntimeTemplateRequest{Parent: parent, NotebookRuntimeTemplateId: "lab-tpl-" + suffix,
		NotebookRuntimeTemplate: &aiplatformpb.NotebookRuntimeTemplate{DisplayName: "JupyterLab template"}})
	if err != nil {
		t.Fatal(err)
	}
	tpl, err := top.Wait(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if op, err := c.DeleteNotebookRuntimeTemplate(context.Background(), &aiplatformpb.DeleteNotebookRuntimeTemplateRequest{Name: tpl.GetName()}); err == nil {
			_ = op.Wait(context.Background())
		}
	})
	op, err := c.AssignNotebookRuntime(ctx, &aiplatformpb.AssignNotebookRuntimeRequest{Parent: parent, NotebookRuntimeTemplate: tpl.GetName(), NotebookRuntimeId: "lab-" + suffix,
		NotebookRuntime: &aiplatformpb.NotebookRuntime{DisplayName: "JupyterLab runtime", RuntimeUser: "dev@example.com"}})
	// Its code runs as its runtime user (end-user credentials, #3413).
	grantBigQueryUser(t, h, project, "user:dev@example.com")
	if err != nil {
		t.Fatalf("AssignNotebookRuntime: %v", err)
	}
	rt, err := op.Wait(ctx)
	if err != nil {
		t.Fatalf("the assign operation: %v", err)
	}
	t.Cleanup(func() {
		if op, err := c.DeleteNotebookRuntime(context.Background(), &aiplatformpb.DeleteNotebookRuntimeRequest{Name: rt.GetName()}); err == nil {
			_ = op.Wait(context.Background())
		}
	})
	if m := proxyURIRE.FindStringSubmatch(rt.GetProxyUri()); rt.GetRuntimeState() != aiplatformpb.NotebookRuntime_RUNNING || m == nil || m[1] != "us-central1" {
		t.Fatalf("assigned runtime: %s, proxy_uri %q", rt.GetRuntimeState(), rt.GetProxyUri())
	}
	got, err := c.GetNotebookRuntime(ctx, &aiplatformpb.GetNotebookRuntimeRequest{Name: rt.GetName()})
	if err != nil || got.GetProxyUri() != rt.GetProxyUri() {
		t.Fatalf("GetNotebookRuntime's proxy_uri = %q, %v", got.GetProxyUri(), err)
	}
	lab := openJupyterLab(t, rt.GetProxyUri(), rt.GetName())
	var kernels []struct{ Name string }
	if st, b := lab.do(http.MethodGet, "/api/kernels", nil); st != http.StatusOK || json.Unmarshal(b, &kernels) != nil || len(kernels) != 1 || kernels[0].Name != "python3" {
		t.Errorf("the runtime's kernels = %d %s, want its one python3 kernel", st, b)
	}
	out, status := lab.execute(`
import os
from google.cloud import bigquery
print("total", list(bigquery.Client().query("SELECT 40 + 2 AS t").result())[0].t, os.environ.get("HOME"))
ip = get_ipython()
ip.run_cell_magic("bigquery", "df", "SELECT 7 AS seven")
print("magic", int(ip.user_ns["df"]["seven"][0]))
import urllib.request
try:
    urllib.request.urlopen("https://www.google.com", timeout=5)
    print("egress reached the internet")
except Exception as e:
    print("egress blocked", type(e).__name__)
`)
	if status != "ok" {
		t.Fatalf("the cell = %s: %s", status, out)
	}
	for _, want := range []string{"total 42 /home/colab", "magic 7", "egress blocked"} {
		if !strings.Contains(out, want) {
			t.Errorf("the cell's output %q lacks %q", out, want)
		}
	}
	sop, err := c.StopNotebookRuntime(ctx, &aiplatformpb.StopNotebookRuntimeRequest{Name: rt.GetName()})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := sop.Wait(ctx); err != nil {
		t.Fatal(err)
	}
	if got, err := c.GetNotebookRuntime(ctx, &aiplatformpb.GetNotebookRuntimeRequest{Name: rt.GetName()}); err != nil || got.GetProxyUri() != "" {
		t.Errorf("a stopped runtime's proxy_uri = %q, %v", got.GetProxyUri(), err)
	}
}

// covers: google.cloud.notebooks.v2.NotebookService/CreateInstance
//
// TestIAMEnforcementWorkbenchProxyBearer (#2198): with enforcement on, an
// instance's proxy_uri takes a bearer token only from a principal with
// notebooks.instances.use on the instance (Google's Workbench proxy
// admits "users with the notebooks.instances.use permission"): a
// principal with no role, and one with Notebooks Viewer (which lacks it),
// are refused with 403; Notebooks Editor (which has it) reaches the
// instance's Jupyter Server.
func TestIAMEnforcementWorkbenchProxyBearer(t *testing.T) {
	h := New(t)
	_, clients := workbenchClients(t, h)
	h.Endpoint(EnvResourceManager)
	h.Endpoint(EnvMetadata)
	requireIAMEnforcement(t)
	c := clients["grpc"]
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
	t.Cleanup(cancel)
	project := iamProject(t, h, "iewbp-")
	id := "wb-use-" + strings.ReplaceAll(uuid.NewString(), "-", "")[:8]
	op, err := c.CreateInstance(ctx, &nbpb.CreateInstanceRequest{Parent: "projects/" + project + "/locations/us-central1-a", InstanceId: id,
		Instance: &nbpb.Instance{Infrastructure: &nbpb.Instance_GceSetup{GceSetup: &nbpb.GceSetup{}}}})
	if err != nil {
		t.Fatalf("CreateInstance: %v", err)
	}
	in, err := op.Wait(ctx)
	if err != nil {
		t.Fatalf("the create operation: %v", err)
	}
	t.Cleanup(func() {
		if op, err := c.DeleteInstance(context.Background(), &nbpb.DeleteInstanceRequest{Name: in.GetName()}); err == nil {
			_ = op.Wait(context.Background())
		}
	})
	m := proxyURIRE.FindStringSubmatch(in.GetProxyUri())
	if m == nil {
		t.Fatalf("proxy_uri %q", in.GetProxyUri())
	}
	p := newIAMPrincipal(t, h, project, "iewbp")
	status := func() int {
		req, _ := http.NewRequest(http.MethodGet, "http://127.0.0.1:"+m[2]+"/api/status", nil)
		req.Host = in.GetProxyUri()
		req.Header.Set("Authorization", "Bearer "+p.token)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	if code := status(); code != http.StatusForbidden {
		t.Errorf("a bearer token with no role = %d, want 403", code)
	}
	p.grant("roles/notebooks.viewer")
	if code := status(); code != http.StatusForbidden {
		t.Errorf("a bearer token with Notebooks Viewer = %d, want 403", code)
	}
	p.grant("roles/notebooks.editor")
	waitGranted(t, "the proxy with Notebooks Editor", func() error {
		if code := status(); code != http.StatusOK {
			return fmt.Errorf("status %d", code)
		}
		return nil
	})
}
