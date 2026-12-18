//go:build compat

package compat

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	aiplatform "cloud.google.com/go/aiplatform/apiv1"
	"cloud.google.com/go/aiplatform/apiv1/aiplatformpb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// covers: google.cloud.aiplatform.v1.TensorboardService/CreateTensorboard, google.cloud.aiplatform.v1.TensorboardService/GetTensorboard, google.cloud.aiplatform.v1.TensorboardService/ListTensorboards, google.cloud.aiplatform.v1.TensorboardService/UpdateTensorboard, google.cloud.aiplatform.v1.TensorboardService/DeleteTensorboard, google.cloud.aiplatform.v1beta1.TensorboardService/CreateTensorboardExperiment, google.cloud.aiplatform.v1beta1.TensorboardService/ListTensorboardExperiments, google.cloud.aiplatform.v1beta1.TensorboardService/DeleteTensorboardExperiment, google.cloud.aiplatform.v1beta1.TensorboardService/CreateTensorboardRun, google.cloud.aiplatform.v1beta1.TensorboardService/ListTensorboardRuns, google.cloud.aiplatform.v1beta1.TensorboardService/CreateTensorboardTimeSeries, google.cloud.aiplatform.v1beta1.TensorboardService/ListTensorboardTimeSeries, google.cloud.aiplatform.v1beta1.TensorboardService/ReadTensorboardTimeSeriesData
//
// TestGcloudAgentPlatformTensorboards2402 (#2402): `gcloud ai tensorboards
// create`, `list`, `describe`, `update` and `delete`;
// `tensorboard-experiments create`, `list` and `delete`, `tensorboard-runs
// create` and `list`, `tensorboard-time-series create`, `list` and `read`
// (of points the official client wrote; those groups are in gcloud's beta
// track only, which sends v1beta1), through the configuration
// `cloudburrow gcloud-setup` writes, with egress to Google blocked.
func TestGcloudAgentPlatformTensorboards2402(t *testing.T) {
	h := New(t)
	endpoint := apEndpoint(h)
	g := newGcloudSession(t, h)
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Minute)
	defer cancel()
	suffix := apSuffix()
	loc := []string{"--region", "us-central1", "--project", g.project, "--quiet"}
	// The TensorBoard experiment, run and time series groups are in
	// gcloud's beta track only (Cloud SDK 593.0.0); the others are GA.
	run := func(args ...string) string {
		t.Helper()
		cmd := []string{"ai"}
		if strings.HasPrefix(args[0], "tensorboard-") {
			cmd = []string{"beta", "ai"}
		}
		out, err := g.run(nil, append(append(cmd, args...), loc...)...)
		if err != nil {
			t.Fatalf("gcloud %s %s: %v\n%s", strings.Join(cmd, " "), strings.Join(args, " "), err, out)
		}
		return out
	}
	last := func(out string) string {
		f := strings.Fields(strings.TrimSpace(out))
		if len(f) == 0 {
			return ""
		}
		return f[len(f)-1]
	}
	name := "gcloud-tb-" + suffix
	run("tensorboards", "create", "--display-name", name, "--description", "from gcloud")
	id := last(run("tensorboards", "list", "--filter", "displayName="+name, "--format", "value(name.basename())"))
	if id == "" {
		t.Fatalf("tensorboards list does not list %s", name)
	}
	defer g.run(nil, append([]string{"ai", "tensorboards", "delete", id}, loc...)...)
	if out := run("tensorboards", "describe", id, "--format", "value(description,displayName)"); !strings.Contains(out, "from gcloud") {
		t.Errorf("tensorboards describe: %s", out)
	}
	run("tensorboards", "update", id, "--description", "changed")
	if out := run("tensorboards", "describe", id, "--format", "value(description)"); last(out) != "changed" {
		t.Errorf("after tensorboards update: %s", out)
	}
	run("tensorboard-experiments", "create", id, "--tensorboard-experiment-id", "gexp", "--display-name", "gcloud experiment")
	if out := run("tensorboard-experiments", "list", id, "--format", "value(name.basename())"); last(out) != "gexp" {
		t.Errorf("tensorboard-experiments list: %s", out)
	}
	expName := "projects/" + g.project + "/locations/us-central1/tensorboards/" + id + "/experiments/gexp"
	run("tensorboard-runs", "create", expName, "--tensorboard-run-id", "grun", "--display-name", "gcloud run")
	if out := run("tensorboard-runs", "list", "--tensorboard-experiment-id", expName, "--format", "value(displayName)"); !strings.Contains(out, "gcloud run") {
		t.Errorf("tensorboard-runs list: %s", out)
	}
	runName := expName + "/runs/grun"
	run("tensorboard-time-series", "create", runName, "--display-name", "accuracy", "--type", "SCALAR", "--plugin-name", "scalars")
	tsID := last(run("tensorboard-time-series", "list", "--tensorboard-run-id", runName, "--format", "value(name.basename())"))
	if tsID == "" {
		t.Fatal("tensorboard-time-series list lists none")
	}
	// Points written through the official client, read back by gcloud.
	c, err := aiplatform.NewTensorboardClient(ctx, vertexOpts(endpoint)...)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if _, err := c.WriteTensorboardRunData(ctx, &aiplatformpb.WriteTensorboardRunDataRequest{TensorboardRun: runName, TimeSeriesData: []*aiplatformpb.TimeSeriesData{{
		TensorboardTimeSeriesId: tsID, ValueType: aiplatformpb.TensorboardTimeSeries_SCALAR, Values: []*aiplatformpb.TimeSeriesDataPoint{
			{Step: 1, Value: &aiplatformpb.TimeSeriesDataPoint_Scalar{Scalar: &aiplatformpb.Scalar{Value: 0.5}}},
			{Step: 2, Value: &aiplatformpb.TimeSeriesDataPoint_Scalar{Scalar: &aiplatformpb.Scalar{Value: 0.75}}}}}}}); err != nil {
		t.Fatalf("WriteTensorboardRunData: %v", err)
	}
	if out := run("tensorboard-time-series", "read", runName+"/timeSeries/"+tsID, "--format", "json"); !strings.Contains(out, "0.75") {
		t.Errorf("tensorboard-time-series read: %s", out)
	}
	run("tensorboard-experiments", "delete", expName)
	run("tensorboards", "delete", id)
	if _, err := c.GetTensorboard(ctx, &aiplatformpb.GetTensorboardRequest{Name: "projects/" + g.project + "/locations/us-central1/tensorboards/" + id}); status.Code(err) != codes.NotFound {
		t.Errorf("the TensorBoard after tensorboards delete: %v, want NOT_FOUND", err)
	}
}

// covers: google.cloud.aiplatform.v1.TensorboardService/CreateTensorboard, google.cloud.aiplatform.v1.TensorboardService/GetTensorboard, google.cloud.aiplatform.v1.TensorboardService/UpdateTensorboard, google.cloud.aiplatform.v1.TensorboardService/DeleteTensorboard, google.cloud.aiplatform.v1.TensorboardService/CreateTensorboardExperiment, google.cloud.aiplatform.v1.TensorboardService/GetTensorboardExperiment, google.cloud.aiplatform.v1.TensorboardService/DeleteTensorboardExperiment, google.cloud.aiplatform.v1.TensorboardService/CreateTensorboardRun, google.cloud.aiplatform.v1.TensorboardService/GetTensorboardRun, google.cloud.aiplatform.v1.TensorboardService/DeleteTensorboardRun, google.cloud.aiplatform.v1.FeatureRegistryService/CreateFeatureGroup, google.cloud.aiplatform.v1.FeatureRegistryService/GetFeatureGroup, google.cloud.aiplatform.v1.FeatureRegistryService/UpdateFeatureGroup, google.cloud.aiplatform.v1.FeatureRegistryService/DeleteFeatureGroup, google.cloud.aiplatform.v1.FeatureRegistryService/CreateFeature, google.cloud.aiplatform.v1.FeatureRegistryService/GetFeature, google.cloud.aiplatform.v1.FeatureRegistryService/DeleteFeature, google.cloud.aiplatform.v1.FeatureOnlineStoreAdminService/CreateFeatureOnlineStore, google.cloud.aiplatform.v1.FeatureOnlineStoreAdminService/GetFeatureOnlineStore, google.cloud.aiplatform.v1.FeatureOnlineStoreAdminService/UpdateFeatureOnlineStore, google.cloud.aiplatform.v1.FeatureOnlineStoreAdminService/DeleteFeatureOnlineStore, google.cloud.aiplatform.v1.FeatureOnlineStoreAdminService/CreateFeatureView, google.cloud.aiplatform.v1.FeatureOnlineStoreAdminService/GetFeatureView, google.cloud.aiplatform.v1.FeatureOnlineStoreAdminService/DeleteFeatureView, google.cloud.aiplatform.v1.VertexRagDataService/CreateRagCorpus, google.cloud.aiplatform.v1.VertexRagDataService/GetRagCorpus, google.cloud.aiplatform.v1.VertexRagDataService/UpdateRagCorpus, google.cloud.aiplatform.v1.VertexRagDataService/DeleteRagCorpus, google.cloud.aiplatform.v1.VertexRagDataService/ImportRagFiles, google.cloud.aiplatform.v1.VertexRagDataService/GetRagFile, google.cloud.aiplatform.v1.VertexRagDataService/ListRagFiles, google.cloud.aiplatform.v1.VertexRagDataService/DeleteRagFile, google.cloud.aiplatform.v1.VertexRagDataService/GetRagEngineConfig, google.cloud.aiplatform.v1.VertexRagDataService/UpdateRagEngineConfig
//
// TestTerraformAgentPlatform2402 (#2402): google_vertex_ai_tensorboard,
// _tensorboard_experiment and _tensorboard_run; _feature_group (on a
// BigQuery table of the instance's) and _feature_group_feature;
// _feature_online_store (Bigtable) and _feature_online_store_featureview
// (of the group's features, on a cron); _rag_corpus (the local embedding
// model, the RagManagedDb), _rag_file (one Cloud Storage object) and
// _rag_engine_config (a region of its own) apply with the official
// hashicorp/google provider through `cloudburrow terraform`, read back
// through the official clients, plan clean, change labels, descriptions
// and node counts in place, import with the provider's own
// ImportStateVerifyIgnore lists (8.12.0), and destroy.
func TestTerraformAgentPlatform2402(t *testing.T) {
	h := New(t)
	endpoint := apEndpoint(h)
	shardEndpoint(h, "CLOUDBURROW_TEST_RUN_STORAGE", EnvStorage)
	gcs := storageClient(t, h)
	bq, bqProject := bigqueryClient(t, h)
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
	defer cancel()
	m := newTFModule(t)
	suffix := apSuffix()
	dataset := "tf_fs_" + suffix
	apUsersTable(ctx, t, bq, dataset)
	bucket := "tf-rag-" + suffix
	dataformBucket(ctx, t, gcs, m.project, bucket)
	dsPutObject(t, ctx, gcs, bucket, "docs/cats.txt", "Cats are small furry animals that purr and like to sleep in warm sunny places.")
	// The experiment and run go under a TensorBoard made with the official
	// client: the provider's google_vertex_ai_tensorboard reads runCount
	// into a string attribute (resource_vertex_ai_tensorboard.go, 8.12.0,
	// read 2026-12-03), and the API's JSON gives an int32 as a number, so a
	// TensorBoard with runs cannot be refreshed by the provider, here or
	// against Google ([gaps.md](docs/gaps.md)).
	hostClient, err := aiplatform.NewTensorboardClient(ctx, vertexOpts(endpoint)...)
	if err != nil {
		t.Fatal(err)
	}
	defer hostClient.Close()
	hostOp, err := hostClient.CreateTensorboard(ctx, &aiplatformpb.CreateTensorboardRequest{Parent: "projects/" + m.project + "/locations/us-central1",
		Tensorboard: &aiplatformpb.Tensorboard{DisplayName: "tf-host-" + suffix}})
	if err != nil {
		t.Fatal(err)
	}
	host, err := hostOp.Wait(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if op, err := hostClient.DeleteTensorboard(context.Background(), &aiplatformpb.DeleteTensorboardRequest{Name: host.GetName()}); err == nil {
			_ = op.Wait(context.Background())
		}
	}()
	hostID := host.GetName()[strings.LastIndex(host.GetName(), "/")+1:]
	body := func(stage string, maxNodes int) string {
		return fmt.Sprintf(`
resource "google_vertex_ai_tensorboard" "tb" {
  project      = %[1]q
  region       = "us-central1"
  display_name = "tf-tb-%[2]s"
  description  = "a TensorBoard from Terraform (%[3]s)"
  labels = {
    stage = %[3]q
  }
}

resource "google_vertex_ai_tensorboard_experiment" "exp" {
  project                   = %[1]q
  location                  = "us-central1"
  tensorboard               = %[9]q
  tensorboard_experiment_id = "tf-exp"
  display_name              = "experiment"
  description               = %[3]q
}

resource "google_vertex_ai_tensorboard_run" "run" {
  project            = %[1]q
  location           = "us-central1"
  tensorboard        = %[9]q
  experiment         = google_vertex_ai_tensorboard_experiment.exp.tensorboard_experiment_id
  tensorboard_run_id = "tf-run"
  display_name       = "run"
  description        = %[3]q
}

resource "google_vertex_ai_feature_group" "fg" {
  project     = %[1]q
  region      = "us-central1"
  name        = "tf_users_%[2]s"
  description = "users"
  labels = {
    stage = %[3]q
  }
  big_query {
    big_query_source {
      input_uri = "bq://%[4]s.%[5]s.users"
    }
    entity_id_columns = ["entity_id"]
  }
}

resource "google_vertex_ai_feature_group_feature" "age" {
  project       = %[1]q
  region        = "us-central1"
  feature_group = google_vertex_ai_feature_group.fg.name
  name          = "age"
  description   = %[3]q
}

resource "google_vertex_ai_feature_online_store" "fos" {
  project = %[1]q
  region  = "us-central1"
  name    = "tf_bt_%[2]s"
  labels = {
    stage = %[3]q
  }
  bigtable {
    auto_scaling {
      min_node_count         = 1
      max_node_count         = %[6]d
      cpu_utilization_target = 60
    }
  }
  force_destroy = true
}

resource "google_vertex_ai_feature_online_store_featureview" "fv" {
  project              = %[1]q
  region               = "us-central1"
  feature_online_store = google_vertex_ai_feature_online_store.fos.name
  name                 = "tf_view"
  labels = {
    stage = %[3]q
  }
  sync_config {
    cron = "0 4 * * *"
  }
  feature_registry_source {
    feature_groups {
      feature_group_id = google_vertex_ai_feature_group.fg.name
      feature_ids      = [google_vertex_ai_feature_group_feature.age.name]
    }
  }
}

resource "google_vertex_ai_rag_engine_config" "cfg" {
  project = %[1]q
  region  = "europe-west1"
  rag_managed_db_config {
    basic {}
  }
}

resource "google_vertex_ai_rag_corpus" "corpus" {
  project      = %[1]q
  region       = "us-central1"
  display_name = "tf-rag-%[2]s"
  description  = %[3]q
  vector_db_config {
    rag_managed_db {
      knn {}
    }
    rag_embedding_model_config {
      vertex_prediction_endpoint {
        endpoint = "projects/%[1]s/locations/us-central1/publishers/google/models/%[7]s"
      }
    }
  }
}

resource "google_vertex_ai_rag_file" "file" {
  project    = %[1]q
  region     = "us-central1"
  rag_corpus = google_vertex_ai_rag_corpus.corpus.name
  gcs_source {
    uris = ["gs://%[8]s/docs/cats.txt"]
  }
}

output "tensorboard" {
  value = google_vertex_ai_tensorboard.tb.id
}

output "corpus" {
  value = google_vertex_ai_rag_corpus.corpus.name
}

output "file" {
  value = google_vertex_ai_rag_file.file.name
}
`, m.project, suffix, stage, bqProject, dataset, maxNodes, embeddingModel, bucket, hostID)
	}
	m.write(body("dev", 2))
	m.must("init", "-input=false", "-no-color")
	m.apply()
	out := func(name string) string {
		return strings.Trim(strings.TrimSpace(m.stdout("output", "-no-color", name)), `"`)
	}
	parent := "projects/" + m.project + "/locations/us-central1"
	tbName := strings.TrimPrefix(out("tensorboard"), "//aiplatform.googleapis.com/")
	if !strings.HasPrefix(tbName, "projects/") {
		tbName = parent + "/tensorboards/" + tbName[strings.LastIndex(tbName, "/")+1:]
	}
	opts := vertexOpts(endpoint)
	tc, err := aiplatform.NewTensorboardClient(ctx, opts...)
	if err != nil {
		t.Fatal(err)
	}
	defer tc.Close()
	reg, err := aiplatform.NewFeatureRegistryClient(ctx, opts...)
	if err != nil {
		t.Fatal(err)
	}
	defer reg.Close()
	admin, err := aiplatform.NewFeatureOnlineStoreAdminClient(ctx, opts...)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close()
	data, err := aiplatform.NewVertexRagDataClient(ctx, opts...)
	if err != nil {
		t.Fatal(err)
	}
	defer data.Close()
	if r, err := tc.GetTensorboardRun(ctx, &aiplatformpb.GetTensorboardRunRequest{Name: host.GetName() + "/experiments/tf-exp/runs/tf-run"}); err != nil || r.GetDescription() != "dev" {
		t.Errorf("the run: %v %v", r, err)
	}
	if g, err := reg.GetFeatureGroup(ctx, &aiplatformpb.GetFeatureGroupRequest{Name: parent + "/featureGroups/tf_users_" + suffix}); err != nil || g.GetLabels()["stage"] != "dev" {
		t.Errorf("the feature group: %v %v", g, err)
	}
	view := parent + "/featureOnlineStores/tf_bt_" + suffix + "/featureViews/tf_view"
	if v, err := admin.GetFeatureView(ctx, &aiplatformpb.GetFeatureViewRequest{Name: view}); err != nil || v.GetSyncConfig().GetCron() != "0 4 * * *" {
		t.Errorf("the feature view: %v %v", v, err)
	}
	corpus := out("corpus")
	if !strings.HasPrefix(corpus, "projects/") {
		corpus = parent + "/ragCorpora/" + corpus
	}
	file := out("file")
	if !strings.HasPrefix(file, "projects/") {
		file = corpus + "/ragFiles/" + file
	}
	if f, err := data.GetRagFile(ctx, &aiplatformpb.GetRagFileRequest{Name: file}); err != nil || f.GetFileStatus().GetState() != aiplatformpb.FileStatus_ACTIVE {
		t.Errorf("the RAG file %s: %v %v", file, f, err)
	}
	if c, err := data.GetRagEngineConfig(ctx, &aiplatformpb.GetRagEngineConfigRequest{Name: "projects/" + m.project + "/locations/europe-west1/ragEngineConfig"}); err != nil ||
		c.GetRagManagedDbConfig().GetBasic() == nil {
		t.Errorf("the RAG Engine config: %v %v", c, err)
	}
	m.planClean()
	m.write(body("prod", 3))
	m.apply()
	if b, err := tc.GetTensorboard(ctx, &aiplatformpb.GetTensorboardRequest{Name: tbName}); err != nil || b.GetLabels()["stage"] != "prod" {
		t.Errorf("the TensorBoard after the change: %v %v", b, err)
	}
	if s, err := admin.GetFeatureOnlineStore(ctx, &aiplatformpb.GetFeatureOnlineStoreRequest{Name: parent + "/featureOnlineStores/tf_bt_" + suffix}); err != nil ||
		s.GetBigtable().GetAutoScaling().GetMaxNodeCount() != 3 {
		t.Errorf("the online store after the change: %v %v", s, err)
	}
	if c, err := data.GetRagCorpus(ctx, &aiplatformpb.GetRagCorpusRequest{Name: corpus}); err != nil || c.GetDescription() != "prod" {
		t.Errorf("the corpus after the change: %v %v", c, err)
	}
	m.planClean()
	m.refreshOnly()
	tbID := tbName[strings.LastIndex(tbName, "/")+1:]
	m.importVerify("google_vertex_ai_tensorboard.tb", tbName, "labels", "project", "region", "terraform_labels")
	m.importVerify("google_vertex_ai_tensorboard_experiment.exp", host.GetName()+"/experiments/tf-exp",
		"labels", "location", "tensorboard", "tensorboard_experiment_id", "terraform_labels")
	m.importVerify("google_vertex_ai_tensorboard_run.run", host.GetName()+"/experiments/tf-exp/runs/tf-run",
		"experiment", "labels", "location", "tensorboard", "tensorboard_run_id", "terraform_labels")
	m.importVerify("google_vertex_ai_feature_group.fg", parent+"/featureGroups/tf_users_"+suffix, "description", "etag", "labels", "region", "terraform_labels")
	m.importVerify("google_vertex_ai_feature_group_feature.age", parent+"/featureGroups/tf_users_"+suffix+"/features/age",
		"feature_group", "labels", "name", "region", "terraform_labels")
	m.importVerify("google_vertex_ai_feature_online_store.fos", parent+"/featureOnlineStores/tf_bt_"+suffix,
		"etag", "force_destroy", "labels", "name", "region", "terraform_labels")
	m.importVerify("google_vertex_ai_feature_online_store_featureview.fv", view, "feature_online_store", "labels", "name", "region", "terraform_labels")
	m.importVerify("google_vertex_ai_rag_corpus.corpus", corpus, "region", "vector_db_config.0.api_auth.0.api_key_config.0.api_key_string")
	m.importVerify("google_vertex_ai_rag_file.file", file, "max_embedding_requests_per_min", "rag_corpus", "rag_file_parsing_config",
		"rag_file_transformation_config", "region")
	m.importVerify("google_vertex_ai_rag_engine_config.cfg", "projects/"+m.project+"/locations/europe-west1/ragEngineConfig", "region")
	m.apply()
	m.planClean()
	m.must("destroy", "-auto-approve", "-input=false", "-no-color")
	if _, err := tc.GetTensorboard(ctx, &aiplatformpb.GetTensorboardRequest{Name: parent + "/tensorboards/" + tbID}); status.Code(err) != codes.NotFound {
		t.Errorf("the TensorBoard survived destroy: %v", err)
	}
	if _, err := reg.GetFeatureGroup(ctx, &aiplatformpb.GetFeatureGroupRequest{Name: parent + "/featureGroups/tf_users_" + suffix}); status.Code(err) != codes.NotFound {
		t.Errorf("the feature group survived destroy: %v", err)
	}
	if _, err := data.GetRagCorpus(ctx, &aiplatformpb.GetRagCorpusRequest{Name: corpus}); status.Code(err) != codes.NotFound {
		t.Errorf("the corpus survived destroy: %v", err)
	}
}

// covers: google.cloud.aiplatform.v1.TensorboardService/CreateTensorboard, google.cloud.aiplatform.v1.TensorboardService/DeleteTensorboard, google.cloud.aiplatform.v1.TensorboardService/CreateTensorboardExperiment, google.cloud.aiplatform.v1.TensorboardService/CreateTensorboardRun, google.cloud.aiplatform.v1.TensorboardService/ListTensorboardRuns, google.cloud.aiplatform.v1.TensorboardService/CreateTensorboardTimeSeries, google.cloud.aiplatform.v1.TensorboardService/ListTensorboardTimeSeries, google.cloud.aiplatform.v1.TensorboardService/WriteTensorboardRunData, google.cloud.aiplatform.v1.TensorboardService/BatchReadTensorboardTimeSeriesData, google.cloud.aiplatform.v1.FeatureRegistryService/CreateFeatureGroup, google.cloud.aiplatform.v1.FeatureRegistryService/GetFeatureGroup, google.cloud.aiplatform.v1.FeatureRegistryService/DeleteFeatureGroup, google.cloud.aiplatform.v1.FeatureRegistryService/CreateFeature, google.cloud.aiplatform.v1.FeatureRegistryService/ListFeatures, google.cloud.aiplatform.v1.FeatureOnlineStoreAdminService/CreateFeatureOnlineStore, google.cloud.aiplatform.v1.FeatureOnlineStoreAdminService/GetFeatureOnlineStore, google.cloud.aiplatform.v1.FeatureOnlineStoreAdminService/DeleteFeatureOnlineStore, google.cloud.aiplatform.v1.FeatureOnlineStoreAdminService/CreateFeatureView, google.cloud.aiplatform.v1.FeatureOnlineStoreAdminService/SyncFeatureView, google.cloud.aiplatform.v1.FeatureOnlineStoreAdminService/ListFeatureViewSyncs, google.cloud.aiplatform.v1.FeatureOnlineStoreService/FetchFeatureValues, google.cloud.aiplatform.v1.VertexRagDataService/CreateRagCorpus, google.cloud.aiplatform.v1.VertexRagDataService/ImportRagFiles, google.cloud.aiplatform.v1.VertexRagDataService/ListRagFiles, google.cloud.aiplatform.v1.VertexRagDataService/ListRagCorpora, google.cloud.aiplatform.v1.VertexRagDataService/DeleteRagCorpus, google.cloud.aiplatform.v1.VertexRagDataService/GetRagEngineConfig, google.cloud.aiplatform.v1.VertexRagService/RetrieveContexts
//
// TestPythonAgentPlatform2402 (#2402): the pinned Vertex AI SDK
// (testdata/aiplatformpy/agentplatform.py) writes and reads a TensorBoard
// run's scalars, makes a feature group on a BigQuery table, a Bigtable
// online store and a feature view, syncs and reads it, and builds a RAG
// corpus on the local embedding model from a Cloud Storage folder and
// retrieves from it, against the instance over REST.
func TestPythonAgentPlatform2402(t *testing.T) {
	h := New(t)
	endpoint := apEndpoint(h)
	runShardEndpoint(h, "CLOUDBURROW_TEST_RUN_STORAGE", EnvStorage)
	gcs := storageClient(t, h)
	bq, bqProject := bigqueryClient(t, h)
	creds := os.Getenv("CLOUDBURROW_TEST_CREDENTIALS")
	if creds == "" {
		t.Skip("CLOUDBURROW_TEST_CREDENTIALS is not set: the SDK needs the instance's ADC fixture")
	}
	if _, err := exec.LookPath("docker"); err != nil {
		t.Skip("docker is required")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
	defer cancel()
	build := exec.CommandContext(ctx, "docker", "build", "-t", aiplatformPyImage, "testdata/aiplatformpy")
	build.Dir = moduleRoot(t)
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build the Python SDK fixture: %v\n%s", err, out)
	}
	suffix := apSuffix()
	dataset := "py_fs_" + suffix
	apUsersTable(ctx, t, bq, dataset)
	bucket := "py-rag-" + suffix
	dataformBucket(ctx, t, gcs, h.Project(), bucket)
	dsPutObject(t, ctx, gcs, bucket, "docs/cats.txt", "Cats are small furry animals that purr and like to sleep in warm sunny places.")
	dsPutObject(t, ctx, gcs, bucket, "docs/ships.txt", "Container ships carry cargo in steel boxes across the ocean between ports.")
	_, port, err := net.SplitHostPort(stripScheme(endpoint))
	if err != nil {
		t.Fatal(err)
	}
	network := internalNetwork(t, ctx, aiplatformPyImage, port)
	run := exec.CommandContext(ctx, "docker", "run", "--pull=never", "--rm", "--network", network,
		"-v", filepath.Join(moduleRoot(t), "testdata", "aiplatformpy", "agentplatform.py")+":/flow/agentplatform.py:ro",
		"-v", creds+":/creds/adc.json:ro",
		"-e", "CB_ENDPOINT=http://host.docker.internal:"+port,
		"-e", "CB_PROJECT="+h.Project(), "-e", "CB_LOCATION=us-central1",
		"-e", "CB_CREDENTIALS=/creds/adc.json", "-e", "CB_BUCKET="+bucket, "-e", "CB_SUFFIX="+suffix,
		"-e", "CB_TABLE=bq://"+bqProject+"."+dataset+".users", "-e", "CB_EMBEDDING_MODEL="+embeddingModel,
		"-e", "GOOGLE_CLOUD_UNIVERSE_DOMAIN=cloudburrow.localhost",
		aiplatformPyImage, "/flow/agentplatform.py")
	out, combined, err := runForResult(run)
	if err != nil {
		t.Fatalf("the Agent Platform flow: %v\n%s", err, combined)
	}
	var res struct {
		Tensorboard  string
		TBSteps      []int     `json:"tb_steps"`
		TBValues     []float64 `json:"tb_values"`
		TBRuns       []string  `json:"tb_runs"`
		Features     []string
		RowsSynced   int `json:"rows_synced"`
		Alice        map[string]any
		Corpus       string
		CorpusModel  string `json:"corpus_model"`
		Imported     int
		Files        []string
		Retrieved    []string
		EngineTier   string   `json:"engine_tier"`
		CorporaAfter []string `json:"corpora_after"`
	}
	line := ""
	for _, l := range strings.Split(string(out), "\n") {
		if s, ok := strings.CutPrefix(l, "RESULT "); ok {
			line = s
		}
	}
	if err := json.Unmarshal([]byte(line), &res); err != nil {
		t.Fatalf("the flow printed no result (%v):\n%s", err, combined)
	}
	t.Logf("Python SDK flow: %s", line)
	parent := runParent(h)
	if !strings.HasPrefix(res.Tensorboard, parent+"/tensorboards/") || fmt.Sprint(res.TBSteps) != "[1 2 3]" || fmt.Sprint(res.TBValues) != "[0.9 0.5 0.25]" ||
		fmt.Sprint(res.TBRuns) != "[py-run]" {
		t.Errorf("TensorBoard: %s %v %v %v", res.Tensorboard, res.TBSteps, res.TBValues, res.TBRuns)
	}
	if fmt.Sprint(res.Features) != "[age score]" || res.RowsSynced != 3 {
		t.Errorf("Feature Store: features %v, %d rows synced", res.Features, res.RowsSynced)
	}
	if age, ok := res.Alice["age"].(map[string]any); !ok || fmt.Sprint(age["int64_value"]) != "31" {
		t.Errorf("alice's features = %v", res.Alice)
	}
	if !strings.HasPrefix(res.Corpus, parent+"/ragCorpora/") || !strings.HasSuffix(res.CorpusModel, "/publishers/google/models/"+embeddingModel) ||
		res.Imported != 2 || fmt.Sprint(res.Files) != "[cats.txt ships.txt]" {
		t.Errorf("RAG corpus %s (model %s): %d imported, files %v", res.Corpus, res.CorpusModel, res.Imported, res.Files)
	}
	if fmt.Sprint(res.Retrieved) != "[gs://"+bucket+"/docs/cats.txt]" {
		t.Errorf("retrieval_query = %v", res.Retrieved)
	}
	if res.EngineTier != "Basic" || len(res.CorporaAfter) != 0 {
		t.Errorf("engine tier %q; the corpus after delete_corpus: %v", res.EngineTier, res.CorporaAfter)
	}
}
