//go:build compat

package compat

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/aiplatform/apiv1/aiplatformpb"
	"cloud.google.com/go/alloydb/apiv1/alloydbpb"
	"cloud.google.com/go/bigquery"
	"cloud.google.com/go/cloudsqlconn/postgres/pgxv5"
	"cloud.google.com/go/iam/apiv1/iampb"
	"cloud.google.com/go/run/apiv2/runpb"
	"google.golang.org/api/option"
	sqladmin "google.golang.org/api/sqladmin/v1"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/types/known/structpb"
)

// The calls CloudBurrow makes as a service account Google documents (#3432),
// with IAM enforcement on: each is refused by the called API until that
// account holds the role, answers with it, and is refused again when the
// role is taken back, so no such call is made as the instance's owner.

// agentHarness is h with a project of the test's own, which Resource
// Manager knows, and that project's number.
func agentHarness(t *testing.T, h *Harness, prefix string) (*Harness, string) {
	t.Helper()
	project := iamProject(t, h, prefix)
	return &Harness{t: t, project: project}, assetProjectNumber(t, h, h.Endpoint(EnvResourceManager), project)
}

// waitAgent retries call until ok accepts its error: a role reaches
// BigQuery's front in a few seconds (#1767).
func waitAgent(t *testing.T, what string, call func() error, ok func(error) bool) {
	t.Helper()
	var err error
	for i := 0; i < 30; i++ {
		if err = call(); ok(err) {
			return
		}
		time.Sleep(time.Second)
	}
	t.Fatalf("%s: %v", what, err)
}

// refusedBy accepts an error that names the permission.
func refusedBy(permission string) func(error) bool {
	return func(err error) bool { return err != nil && strings.Contains(err.Error(), permission) }
}

func succeeded(err error) bool { return err == nil }

// agentNeedsRole: call is refused naming permission, answers once member
// has role in project, and is refused again once it is taken back.
func agentNeedsRole(t *testing.T, h *Harness, project, member, role, permission string, call func() error) {
	t.Helper()
	if err := call(); !refusedBy(permission)(err) {
		t.Fatalf("without %s, %s = %v; want a refusal naming %s", role, member, err, permission)
	}
	change := projectRoles(t, h, project, "serviceAccount:"+member)
	t.Cleanup(func() { change(role, false) })
	change(role, true)
	waitAgent(t, member+" with "+role, call, succeeded)
	change(role, false)
	waitAgent(t, member+" with "+role+" taken back", call, refusedBy(permission))
}

// deployedEcho deploys the model server fixture, which answers each
// instance with itself (it has no artifacts), to a new endpoint of h's
// project, and returns the endpoint's name: a model no weights are needed
// for, in an instance that serves none.
func deployedEcho(ctx context.Context, t *testing.T, h *Harness) string {
	t.Helper()
	buildModelServer(t, ctx)
	image := pushModelServer(t, ctx, h)
	mc, ec, _ := modelRegistryClients(t, h)
	parent := runParent(h)
	up, err := mc.UploadModel(ctx, &aiplatformpb.UploadModelRequest{Parent: parent, Model: &aiplatformpb.Model{
		DisplayName: "agent-echo", ContainerSpec: &aiplatformpb.ModelContainerSpec{ImageUri: image, PredictRoute: "/v1/models/linear:predict",
			HealthRoute: "/v1/models/linear", Ports: []*aiplatformpb.Port{{ContainerPort: 7080}}}}})
	if err != nil {
		t.Fatalf("UploadModel: %v", err)
	}
	ur, err := up.Wait(ctx)
	if err != nil {
		t.Fatalf("UploadModel operation: %v", err)
	}
	t.Cleanup(func() {
		if op, err := mc.DeleteModel(context.Background(), &aiplatformpb.DeleteModelRequest{Name: ur.GetModel()}); err == nil {
			_ = op.Wait(context.Background())
		}
	})
	cop, err := ec.CreateEndpoint(ctx, &aiplatformpb.CreateEndpointRequest{Parent: parent, Endpoint: &aiplatformpb.Endpoint{DisplayName: "agent-echo"}})
	if err != nil {
		t.Fatalf("CreateEndpoint: %v", err)
	}
	ep, err := cop.Wait(ctx)
	if err != nil {
		t.Fatalf("CreateEndpoint operation: %v", err)
	}
	t.Cleanup(func() {
		bg, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
		defer cancel()
		if e, err := ec.GetEndpoint(bg, &aiplatformpb.GetEndpointRequest{Name: ep.GetName()}); err == nil {
			for _, d := range e.GetDeployedModels() {
				if op, err := ec.UndeployModel(bg, &aiplatformpb.UndeployModelRequest{Endpoint: ep.GetName(), DeployedModelId: d.GetId()}); err == nil {
					_, _ = op.Wait(bg)
				}
			}
		}
		if op, err := ec.DeleteEndpoint(bg, &aiplatformpb.DeleteEndpointRequest{Name: ep.GetName()}); err == nil {
			_ = op.Wait(bg)
		}
	})
	dop, err := ec.DeployModel(ctx, &aiplatformpb.DeployModelRequest{Endpoint: ep.GetName(), DeployedModel: &aiplatformpb.DeployedModel{
		Model: ur.GetModel(), DisplayName: "echo", PredictionResources: &aiplatformpb.DeployedModel_DedicatedResources{
			DedicatedResources: &aiplatformpb.DedicatedResources{MachineSpec: &aiplatformpb.MachineSpec{MachineType: "n1-standard-2"},
				MinReplicaCount: 1, MaxReplicaCount: 1}}}, TrafficSplit: map[string]int32{"0": 100}})
	if err != nil {
		t.Fatalf("DeployModel: %v", err)
	}
	if _, err := dop.Wait(ctx); err != nil {
		t.Fatalf("DeployModel operation: %v", err)
	}
	// The endpoint's relay calls the container, a Cloud Run service here,
	// with no identity, which its invoke check refuses whoever predicts
	// (#3445, older than #3413), so the container is made public as a user must
	// today. The endpoint is not: aiplatform.endpoints.predict, which these
	// tests are about, is checked before the relay.
	rc := runClient(t, h)
	granted := 0
	for svc, err := range rc.ListServices(ctx, &runpb.ListServicesRequest{Parent: parent}).All() {
		if err != nil {
			t.Fatalf("list the containers' services: %v", err)
		}
		if _, err := rc.SetIamPolicy(ctx, &iampb.SetIamPolicyRequest{Resource: svc.GetName(), Policy: &iampb.Policy{
			Bindings: []*iampb.Binding{{Role: "roles/run.invoker", Members: []string{"allUsers"}}}}}); err != nil {
			t.Fatalf("let anyone call the container %s: %v", svc.GetName(), err)
		}
		granted++
	}
	if granted != 1 {
		t.Fatalf("the test's project has %d Cloud Run services, want the deployed model's container alone", granted)
	}
	return ep.GetName()
}

// echoed is err, or an error unless answer is the echo model's prediction
// of the instance 42.
func echoed(answer string, err error) error {
	if err == nil && !strings.Contains(strings.ReplaceAll(answer, " ", ""), `"predictions":[42]`) {
		return fmt.Errorf("the endpoint answered %s, want the prediction 42", answer)
	}
	return err
}

// TestIAMEnforcementCloudSQLMLServiceAccount (#3432): Cloud SQL calls the
// Agent Platform as the instance's service account ("grant the Cloud SQL
// service account" the Vertex AI User role,
// https://docs.cloud.google.com/sql/docs/postgres/integrate-cloud-sql-with-vertex-ai).
// ml_predict_row on a deployed endpoint, through the official connector,
// is refused aiplatform.endpoints.predict until the account the official
// client reads in serviceAccountEmailAddress has roles/aiplatform.user.
// covers: sql.instances.insert, sql.instances.get, google.cloud.aiplatform.v1.PredictionService/Predict
func TestIAMEnforcementCloudSQLMLServiceAccount(t *testing.T) {
	h := New(t)
	requireIAMEnforcement(t)
	h, _ = agentHarness(t, h, "iesqlml-")
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Minute)
	t.Cleanup(cancel)
	endpoint := deployedEcho(ctx, t, h)
	svc := sqlAdminService(t, h)
	project := h.Project()
	name := fmt.Sprintf("agent-%d", time.Now().UnixNano()%1e6)
	op, err := svc.Instances.Insert(project, &sqladmin.DatabaseInstance{Name: name, DatabaseVersion: "POSTGRES_17",
		Region: "us-central1", RootPassword: "Root-pass1",
		Settings: &sqladmin.Settings{Tier: "db-custom-2-7680", EnableGoogleMlIntegration: true,
			DatabaseFlags: []*sqladmin.DatabaseFlags{{Name: "cloudsql.enable_google_ml_integration", Value: "on"}}}}).Do()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if d, err := svc.Instances.Delete(project, name).Do(); err == nil {
			waitSQLOp(t, svc, project, d)
		}
	})
	waitSQLOp(t, svc, project, op)
	in, err := svc.Instances.Get(project, name).Do()
	if err != nil {
		t.Fatal(err)
	}
	if in.ServiceAccountEmailAddress == "" {
		t.Fatal("the instance has no serviceAccountEmailAddress")
	}
	drv := "cloudsql-" + name
	cleanup, err := pgxv5.RegisterDriver(drv, connectorOptions(h)...)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cleanup() }()
	db, err := sql.Open(drv, fmt.Sprintf("host=%s user=postgres password=Root-pass1 dbname=postgres sslmode=disable", in.ConnectionName))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	if _, err := db.ExecContext(ctx, "CREATE EXTENSION IF NOT EXISTS google_ml_integration CASCADE"); err != nil {
		t.Fatal(err)
	}
	agentNeedsRole(t, h, project, in.ServiceAccountEmailAddress, "roles/aiplatform.user", "aiplatform.endpoints.predict", func() error {
		var answer string
		err := db.QueryRowContext(ctx, "SELECT ml_predict_row($1, '{\"instances\": [42]}')::text", endpoint).Scan(&answer)
		return echoed(answer, err)
	})
}

// TestIAMEnforcementAlloyDBServiceAgent (#3432): AlloyDB calls the Agent
// Platform as the project's AlloyDB service agent, which is granted
// roles/aiplatform.user
// (https://docs.cloud.google.com/alloydb/docs/ai/configure-vertex-ai), and
// bigquery_fdw reads BigQuery as the cluster's service account, which is
// granted BigQuery's roles
// (https://docs.cloud.google.com/alloydb/docs/configure-access-real-time-data).
// Each is refused without its role. The BigQuery project is the instance's
// own, not the cluster's.
// covers: google.cloud.alloydb.v1.AlloyDBAdmin/CreateCluster, google.cloud.alloydb.v1.AlloyDBAdmin/CreateInstance, google.cloud.aiplatform.v1.PredictionService/Predict
func TestIAMEnforcementAlloyDBServiceAgent(t *testing.T) {
	h := New(t)
	requireIAMEnforcement(t)
	bqEndpoint := h.Endpoint(EnvBigQuery)
	bqProject := strings.TrimSpace(os.Getenv(EnvBigQueryProject))
	if bqProject == "" {
		t.Skipf("%s is not set: BigQuery serves the instance's project", EnvBigQueryProject)
	}
	c := alloyDBClients(t, h)["grpc"]
	h, number := agentHarness(t, h, "iealloy-")
	agent := "service-" + number + "@gcp-sa-alloydb.iam.gserviceaccount.com"
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Minute)
	t.Cleanup(cancel)
	_, primary := alloyDBCluster(ctx, t, h, c, "us-central1", "agent", &alloydbpb.Instance{})
	pg := alloyDBConn(ctx, t, alloyDBDialer(t, h), primary.GetName(), "postgres", "burrow-pw")

	t.Run("agent platform", func(t *testing.T) {
		h := h.For(t)
		endpoint := deployedEcho(ctx, t, h)
		alloyDBExec(ctx, t, pg, "CREATE EXTENSION IF NOT EXISTS google_ml_integration")
		agentNeedsRole(t, h, h.Project(), agent, "roles/aiplatform.user", "aiplatform.endpoints.predict", func() error {
			var answer string
			err := pg.QueryRow(ctx, "SELECT ml_predict_row($1, '{\"instances\": [42]}')::text", endpoint).Scan(&answer)
			return echoed(answer, err)
		})
	})
	t.Run("bigquery_fdw", func(t *testing.T) {
		h := h.For(t)
		bq, err := bigquery.NewClient(ctx, bqProject, option.WithEndpoint(bqEndpoint), instanceREST())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = bq.Close() })
		ds := bq.Dataset(strings.ReplaceAll("fdw_"+h.Project(), "-", "_"))
		if err := ds.Create(ctx, &bigquery.DatasetMetadata{Location: "US"}); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = ds.DeleteWithContents(context.Background()) })
		q := bq.Query("CREATE TABLE `" + bqProject + "." + ds.DatasetID + ".burrows` AS SELECT 'warren' AS name")
		q.Location = "US"
		if j, err := q.Run(ctx); err != nil {
			t.Fatal(err)
		} else if st, err := j.Wait(ctx); err != nil || st.Err() != nil {
			t.Fatalf("CREATE TABLE: %v %v", err, st.Err())
		}
		alloyDBExec(ctx, t, pg, "CREATE EXTENSION IF NOT EXISTS bigquery_fdw",
			"CREATE SERVER bq FOREIGN DATA WRAPPER bigquery_fdw OPTIONS (runtime_project '"+bqProject+"')",
			"CREATE USER MAPPING FOR postgres SERVER bq",
			"CREATE FOREIGN TABLE burrows (name text) SERVER bq OPTIONS (project '"+bqProject+"', dataset '"+ds.DatasetID+"', table 'burrows')")
		read := func() error {
			var name string
			err := pg.QueryRow(ctx, "SELECT name FROM burrows").Scan(&name)
			if err == nil && name != "warren" {
				err = fmt.Errorf("the foreign table's row is %q", name)
			}
			return err
		}
		if err := read(); !refusedBy("bigquery.jobs.create")(err) {
			t.Fatalf("a foreign scan without a role = %v; want a refusal naming bigquery.jobs.create", err)
		}
		change := projectRoles(t, h, bqProject, "serviceAccount:"+agent)
		t.Cleanup(func() { change("roles/bigquery.jobUser", false) })
		change("roles/bigquery.jobUser", true)
		// A Job User alone reads no table; a Data Viewer too does.
		waitAgent(t, "a foreign scan as a Job User alone", read, refusedBy("bigquery.tables.getData"))
		agentNeedsRole(t, h, bqProject, agent, "roles/bigquery.dataViewer", "bigquery.tables.getData", read)
	})
}

// TestIAMEnforcementPipelineTemplateAccount (#3432): a pipeline job's
// template_uri in Cloud Storage is read as the account the job runs as: the
// one it names, and with none the project's Compute Engine default service
// account ("If not specified, the Compute Engine default service account in
// the project will be used", PipelineJob.service_account). The caller is
// the instance's owner, who may read the object, so a refusal is the
// account's. The job without an account then runs, and writes its
// artifacts, with the default account's Storage Object Admin.
// covers: google.cloud.aiplatform.v1.PipelineService/CreatePipelineJob, google.cloud.aiplatform.v1.PipelineService/GetPipelineJob
func TestIAMEnforcementPipelineTemplateAccount(t *testing.T) {
	h := New(t)
	requireIAMEnforcement(t)
	endpoint := h.Endpoint(EnvLocalAI)
	image := pipelineImage(t)
	gcs := dataformStorage(t, h)
	h, number := agentHarness(t, h, "ietmpl-")
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Minute)
	t.Cleanup(cancel)
	bucket := fmt.Sprintf("ietmpl-%d", time.Now().UnixNano()%1e8)
	dataformBucket(ctx, t, gcs, h.Project(), bucket)
	// The compiled pipeline as JSON, which is YAML.
	spec, err := protojson.Marshal(pipelineSpec2173(t, image))
	if err != nil {
		t.Fatal(err)
	}
	w := gcs.Bucket(bucket).Object("templates/pipeline.yaml").NewWriter(ctx)
	_, _ = w.Write(spec)
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	pc := pipelineClient(t, h, endpoint, "")
	var job *aiplatformpb.PipelineJob
	create := func(account string) func() error {
		return func() (err error) {
			job, err = pc.CreatePipelineJob(ctx, &aiplatformpb.CreatePipelineJobRequest{Parent: runParent(h), PipelineJob: &aiplatformpb.PipelineJob{
				TemplateUri: "https://storage.googleapis.com/" + bucket + "/templates/pipeline.yaml", ServiceAccount: account,
				RuntimeConfig: &aiplatformpb.PipelineJob_RuntimeConfig{GcsOutputDirectory: "gs://" + bucket + "/root",
					ParameterValues: map[string]*structpb.Value{"greeting": structpb.NewStringValue("hi")}}}})
			return err
		}
	}
	runner := newServiceAccount(t, h, h.Project(), "tmplrunner").GetEmail()
	agentNeedsRole(t, h, h.Project(), runner, "roles/storage.objectAdmin", "storage.objects.get", create(runner))

	standard := number + "-compute@developer.gserviceaccount.com"
	if err := create("")(); !refusedBy("storage.objects.get")(err) || !strings.Contains(err.Error(), standard) {
		t.Fatalf("a job with no account and a template %s cannot read = %v; want a refusal naming it and storage.objects.get", standard, err)
	}
	change := projectRoles(t, h, h.Project(), "serviceAccount:"+standard)
	t.Cleanup(func() { change("roles/storage.objectAdmin", false) })
	change("roles/storage.objectAdmin", true)
	waitAgent(t, "a job with no account", create(""), succeeded)
	if j := waitPipelineJob(ctx, t, pc, job.GetName()); j.GetState() != aiplatformpb.PipelineState_PIPELINE_STATE_SUCCEEDED {
		t.Errorf("the run as the default account = %v %v", j.GetState(), j.GetError())
	}
}
