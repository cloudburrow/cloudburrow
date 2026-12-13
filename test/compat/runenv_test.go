//go:build compat

package compat

import (
	"context"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/pubsub/v2"
	runpb "cloud.google.com/go/run/apiv2/runpb"
	"cloud.google.com/go/storage"
	"google.golang.org/api/option"
)

const envProbeImage = "dev.local/cloudburrow-envprobe:compat"

// TestCloudRunRevisionReachesStorageAndPubSubWithNoClientOptions (#576): a
// Cloud Run service whose container calls storage.NewClient(ctx) and
// pubsub.NewClient(ctx, project) with no options lists a bucket and
// publishes to a topic, through the official clients, because the adapter
// injected the in-cluster STORAGE_EMULATOR_HOST, PUBSUB_EMULATOR_HOST and
// GOOGLE_CLOUD_PROJECT into its pod. The deployment sets no variable of its
// own, and GetService shows none. The host then reads the object list back from the container
// and pulls the message it published: the same emulators, not a copy.
func TestCloudRunRevisionReachesStorageAndPubSubWithNoClientOptions(t *testing.T) {
	h := New(t)
	rc := runClient(t, h)
	storageAddr := runShardEndpoint(h, "CLOUDBURROW_TEST_RUN_STORAGE", EnvStorage)
	pubsubAddr := runShardEndpoint(h, "CLOUDBURROW_TEST_RUN_PUBSUB", EnvPubSub)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	loadEnvProbe(ctx, t)

	// The host's own clients, to set up what the revision reads and to
	// check what it wrote.
	sc, err := storage.NewClient(ctx, storage.WithDisabledClientMetrics(), option.WithoutAuthentication(), option.WithEndpoint(storageAddr+"/storage/v1/"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sc.Close() })
	t.Setenv("PUBSUB_EMULATOR_HOST", pubsubAddr)
	pc, err := pubsub.NewClient(ctx, h.Project())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pc.Close() })

	bh := bucket(t, h, sc)
	w := bh.Object("from-the-host.txt").NewWriter(ctx)
	if _, err := w.Write([]byte("hello")); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("write an object: %v", err)
	}
	const topicID, subID = "envprobe-topic", "envprobe-sub"
	tn := topic(t, h, pc, topicID)
	sn := subscription(t, h, pc, subID, tn)

	// No Env at all: everything the container needs is injected.
	id := "compat-envprobe"
	name := runParent(h) + "/services/" + id
	op, err := rc.CreateService(ctx, &runpb.CreateServiceRequest{
		Parent: runParent(h), ServiceId: id,
		Service: &runpb.Service{Template: &runpb.RevisionTemplate{
			Containers: []*runpb.Container{{Image: envProbeImage}}}},
	})
	if err != nil {
		t.Fatalf("CreateService: %v", err)
	}
	t.Cleanup(func() {
		delCtx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		_, _ = rc.DeleteService(delCtx, &runpb.DeleteServiceRequest{Name: name})
	})
	svc, err := op.Wait(ctx)
	if err != nil {
		t.Fatalf("the service never became ready: %v", err)
	}

	// The Cloud Run API shows exactly the caller's env, which is none: the
	// injected variables are in the pod, not in the resource, as Cloud Run
	// keeps K_SERVICE and PORT out of it, so Terraform sees no drift.
	got, err := rc.GetService(ctx, &runpb.GetServiceRequest{Name: name})
	if err != nil {
		t.Fatalf("GetService: %v", err)
	}
	if env := got.GetTemplate().GetContainers()[0].GetEnv(); len(env) != 0 {
		t.Errorf("GetService shows env %v; want none, as none was set", env)
	}
	// The Knative Service holds them, in-cluster, and no host address or
	// credential.
	manifest, err := kubectlGet(t, "ksvc", id)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"name: STORAGE_EMULATOR_HOST", "name: PUBSUB_EMULATOR_HOST",
		"name: GOOGLE_CLOUD_PROJECT", "storage.", ".svc.cluster.local:", "cloudburrow.dev/injected-env"} {
		if !strings.Contains(manifest, want) {
			t.Errorf("the Knative Service lacks %q:\n%s", want, manifest)
		}
	}
	for _, bad := range []string{"127.0.0.1", "GOOGLE_APPLICATION_CREDENTIALS"} {
		if strings.Contains(manifest, bad) {
			t.Errorf("the Knative Service names %s:\n%s", bad, manifest)
		}
	}

	base, host := ingress(t), hostOf(t, svc.GetUri())
	q := url.Values{"bucket": {bh.BucketName()}, "topic": {topicID}}
	code, body := httpGet(t, base, host, "/?"+q.Encode())
	if code != http.StatusOK || !strings.Contains(body, "ENV PROBE: OK") {
		t.Fatalf("the revision's clients did not reach the emulators: %d %s", code, body)
	}
	if !strings.Contains(body, "objects=from-the-host.txt ") {
		t.Errorf("the revision listed a different bucket: %s", body)
	}
	// What the container itself read from its environment.
	if !strings.Contains(body, "project="+h.Project()+" ") ||
		!strings.Contains(body, "storage=http://storage.") || !strings.Contains(body, "pubsub=pubsub.") {
		t.Errorf("the container was not given the in-cluster addresses and its project: %s", body)
	}
	t.Logf("%s", strings.TrimSpace(body))

	// The message the revision published is on the host's subscription.
	recvCtx, stop := context.WithTimeout(ctx, 30*time.Second)
	defer stop()
	var data string
	if err := pc.Subscriber(sn).Receive(recvCtx, func(_ context.Context, m *pubsub.Message) {
		m.Ack()
		data = string(m.Data)
		stop()
	}); err != nil && recvCtx.Err() == nil {
		t.Fatalf("Receive: %v", err)
	}
	if data != "from-the-revision" {
		t.Errorf("the host's subscription received %q, want the revision's message", data)
	}
}

// loadEnvProbe compiles testdata/envprobe, builds its image and loads it
// into the instance's own kind cluster, skipping without one.
func loadEnvProbe(ctx context.Context, t *testing.T) {
	t.Helper()
	cluster := strings.TrimSpace(os.Getenv("CLOUDBURROW_TEST_CLUSTER"))
	if cluster == "" {
		t.Skip("CLOUDBURROW_TEST_CLUSTER is not set; the fixture must be loaded into the owned cluster")
	}
	for _, bin := range []string{"docker", "kind", "go"} {
		if _, err := exec.LookPath(bin); err != nil {
			t.Skipf("%s is required to build the fixture", bin)
		}
	}
	root := moduleRoot(t)
	dir := root + "/testdata/envprobe"
	build := exec.CommandContext(ctx, "go", "build", "-trimpath", "-o", dir+"/envprobe", "./testdata/envprobe")
	build.Dir = root
	build.Env = append(os.Environ(), "GOOS=linux", "CGO_ENABLED=0")
	if b, err := build.CombinedOutput(); err != nil {
		t.Fatalf("compile the env probe: %v\n%s", err, b)
	}
	t.Cleanup(func() { _ = os.Remove(dir + "/envprobe") })
	if b, err := exec.CommandContext(ctx, "docker", "build", "-t", envProbeImage, dir).CombinedOutput(); err != nil {
		t.Fatalf("build the env probe image: %v\n%s", err, b)
	}
	if b, err := exec.CommandContext(ctx, "kind", "load", "docker-image", envProbeImage, "--name", cluster).CombinedOutput(); err != nil {
		t.Fatalf("load the env probe: %v\n%s", err, b)
	}
}

// runShardEndpoint is the host endpoint of a service a Cloud Run test needs
// beside Run. CI's run shard exports it under a name of its own, so that
// shard does not run the whole Storage or Pub/Sub suite a second time; an
// instance with every service needs only the ordinary variable.
func runShardEndpoint(h *Harness, own, shared string) string {
	h.t.Helper()
	if strings.TrimSpace(os.Getenv(own)) != "" {
		return h.Endpoint(own)
	}
	return h.Endpoint(shared)
}

// shardEndpoint is runShardEndpoint for a test whose clients, gcloud
// session or Terraform module read the shared variable: the shard's own
// name is exported under the shared one for this test only, so a shard
// runs a test that needs a service beside its own without running that
// service's suite a second time (#1568). It skips without either.
func shardEndpoint(h *Harness, own, shared string) string {
	h.t.Helper()
	addr := runShardEndpoint(h, own, shared)
	h.t.Setenv(shared, addr)
	return addr
}

// scaleShardEndpoint is for the tests that take minutes each: Cloud Run's
// scaling, the prediction containers and Secret Manager's 2,000 versions.
// They run only where the scale shard's own name for their service is
// exported (#1821), which the run and storage shards do not export, so each
// runs once, in the scale shard, which exports neither CLOUDBURROW_TEST_RUN
// nor CLOUDBURROW_TEST_SECRETS, so their suites run there no second time. A
// developer's instance exports every name and runs them all. The address is
// exported under the shared name for this test only, for its clients,
// gcloud session or Terraform module. It skips without the shard's name.
func scaleShardEndpoint(h *Harness, own, shared string) string {
	h.t.Helper()
	addr := h.Endpoint(own)
	h.t.Setenv(shared, addr)
	return addr
}

// The scale shard's names for Cloud Run and Secret Manager (#1821).
const (
	envScaleRun     = "CLOUDBURROW_TEST_SCALE_RUN"
	envScaleSecrets = "CLOUDBURROW_TEST_SCALE_SECRETS"
)

// The shards' own names for a service a test needs beside the shard's
// (#1568), each read through shardEndpoint so the service's own suite stays
// in its shard: Cloud KMS for the customer-managed keys of Memorystore
// (memorystore), Firestore (emulators, #1881) and the Backup and DR
// Service (sql); Secret Manager for Cloud SQL's Data API (sql); and Cloud
// Storage on an instance that serves no Pub/Sub (sql), for its
// notifications' refusal.
const (
	envCMEKKMS         = "CLOUDBURROW_TEST_CMEK_KMS"
	envCloudSQLSecrets = "CLOUDBURROW_TEST_CLOUDSQL_SECRETS"
	envNoPubSubStorage = "CLOUDBURROW_TEST_NOPUBSUB_STORAGE"
	// Resource Manager for the sql shard's tests that make a folder or
	// purge a project (#1568).
	envSQLResourceManager = "CLOUDBURROW_TEST_SQL_RESOURCEMANAGER"
	// Service Usage for the sql shard's gcloud privateca roots create,
	// which has generateServiceIdentity name the CA service agent (#1834).
	envSQLServiceUsage = "CLOUDBURROW_TEST_SQL_SERVICEUSAGE"
	// Cloud Logging for the sql shard's Backup and DR job log test (#1924).
	envSQLLogging = "CLOUDBURROW_TEST_SQL_LOGGING"
	// Resource Manager for the memorystore shard's IAM auth tests, which
	// grant a principal the connect role (#1614).
	envMemorystoreResourceManager = "CLOUDBURROW_TEST_MEMORYSTORE_RESOURCEMANAGER"
	// Resource Manager for the emulators shard's Firestore with MongoDB
	// compatibility tests, which grant the roles a sign-in's principal
	// needs (#1738, #1742, #1743; #1761).
	envFirestoreResourceManager = "CLOUDBURROW_TEST_FIRESTORE_RESOURCEMANAGER"
	// Resource Manager, which serves the Organization Policy API, for the
	// run shard's tests beside Cloud Run, Cloud Build and Artifact Registry
	// (#1890, #1891, #1895) and Cloud Build's service accounts, and for the
	// emulators shard's beside BigQuery, Bigtable and Spanner; before these
	// names those tests asked for RESOURCEMANAGER, which only the storage
	// and iam shards export, and ran in no shard (main run 44560144998).
	envRunResourceManager = "CLOUDBURROW_TEST_RUN_RESOURCEMANAGER"
	// The local Vertex AI endpoint Cloud Run starts without a model, and
	// Cloud KMS, for the run shard's Document AI and Speech-to-Text
	// customer-managed key tests (#1972): their OCR and Whisper need no
	// generation model, and LOCALAI, which the generation tests read, stays
	// unexported in CI.
	envRunLocalAI              = "CLOUDBURROW_TEST_RUN_LOCALAI"
	envRunKMS                  = "CLOUDBURROW_TEST_RUN_KMS"
	envBigQueryResourceManager = "CLOUDBURROW_TEST_BIGQUERY_RESOURCEMANAGER"
	// Certificate Authority Service for the sql shard's
	// CUSTOMER_MANAGED_CAS_CA instances, whose CA pools issue their server
	// certificates (#1834).
	envSQLPrivateCA = "CLOUDBURROW_TEST_SQL_PRIVATECA"
	// The API Keys API for the run shard's Cloud Build webhook triggers,
	// whose URLs carry a key of the project's (#1915).
	envRunAPIKeys = "CLOUDBURROW_TEST_RUN_APIKEYS"
)
