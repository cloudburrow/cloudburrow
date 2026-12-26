//go:build compat

package compat

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	cloudbuild "cloud.google.com/go/cloudbuild/apiv1/v2"
	cbpb "cloud.google.com/go/cloudbuild/apiv1/v2/cloudbuildpb"
	cloudbuildv2 "cloud.google.com/go/cloudbuild/apiv2"
	cb2pb "cloud.google.com/go/cloudbuild/apiv2/cloudbuildpb"
	dataform "cloud.google.com/go/dataform/apiv1"
	dfpb "cloud.google.com/go/dataform/apiv1/dataformpb"
	datastream "cloud.google.com/go/datastream/apiv1"
	dspb "cloud.google.com/go/datastream/apiv1/datastreampb"
	functions "cloud.google.com/go/functions/apiv2"
	functionspb "cloud.google.com/go/functions/apiv2/functionspb"
	managedkafka "cloud.google.com/go/managedkafka/apiv1"
	mkpb "cloud.google.com/go/managedkafka/apiv1/managedkafkapb"
	run "cloud.google.com/go/run/apiv2"
	runpb "cloud.google.com/go/run/apiv2/runpb"
	"cloud.google.com/go/secretmanager/apiv1/secretmanagerpb"
	workflows "cloud.google.com/go/workflows/apiv1"
	workflowspb "cloud.google.com/go/workflows/apiv1/workflowspb"
	executions "cloud.google.com/go/workflows/executions/apiv1"
	executionspb "cloud.google.com/go/workflows/executions/apiv1/executionspb"
	"github.com/google/uuid"
	"google.golang.org/api/option"
	sqladmin "google.golang.org/api/sqladmin/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/protobuf/proto"
)

// Having the instance read a secret needs a credential it issued (#3393).
// A create, update or run method whose request, or whose stored
// configuration, references a Secret Manager secret (a build's
// availableSecrets, a Cloud Run or Cloud Functions secret reference, a
// Dataform repository's git token, a Datastream profile's stored password,
// a Managed Kafka Connect cluster's secret files, a Cloud Build connection's
// tokens, a workflow calling Secret Manager, executeSql's
// passwordSecretVersion) is refused with Google's 401 to the official
// client without a credential, and with a token the instance did not issue;
// the instance's own token gets past the check. The same calls without a
// secret are refused without a credential too, as every call is (#3413),
// and served with the instance's token. Every secret here holds dummy
// data, and no payload is read.

// dummySecretVersion makes a secret with one version of dummy data, deleted
// afterwards, and is the version's name.
func dummySecretVersion(t *testing.T, h *Harness, id string) string {
	t.Helper()
	sm := secretsClient(t, h)
	ctx := h.Context()
	parent := secretsParent(h)
	if _, err := sm.CreateSecret(ctx, &secretmanagerpb.CreateSecretRequest{Parent: parent, SecretId: id,
		Secret: &secretmanagerpb.Secret{Replication: &secretmanagerpb.Replication{
			Replication: &secretmanagerpb.Replication_Automatic_{Automatic: &secretmanagerpb.Replication_Automatic{}}}}}); err != nil {
		t.Fatalf("CreateSecret: %v", err)
	}
	t.Cleanup(func() {
		_ = sm.DeleteSecret(context.Background(), &secretmanagerpb.DeleteSecretRequest{Name: parent + "/secrets/" + id})
	})
	v, err := sm.AddSecretVersion(ctx, &secretmanagerpb.AddSecretVersionRequest{Parent: parent + "/secrets/" + id,
		Payload: &secretmanagerpb.SecretPayload{Data: []byte("dummy-3393")}})
	if err != nil {
		t.Fatalf("AddSecretVersion: %v", err)
	}
	return v.GetName()
}

// tokenlessRunOptions are a Cloud Run port client's options with no
// credential at all (runClientOptions presents the instance's).
func tokenlessRunOptions(h *Harness) []option.ClientOption {
	return []option.ClientOption{option.WithEndpoint(h.Endpoint(EnvRun)), option.WithoutAuthentication(),
		option.WithGRPCDialOption(grpc.WithTransportCredentials(insecure.NewCredentials()))}
}

// jsonCall sends a JSON request to addr with auth as its Authorization
// ("" for none), and is its status and body.
func jsonCall(t *testing.T, method, url, auth string, body any) (int, string) {
	t.Helper()
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, url, rd)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	if auth != "" {
		req.Header.Set("Authorization", auth)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, url, err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(raw)
}

// wantJSON401 checks a JSON answer is Google's 401 for a call with no
// credential, CREDENTIALS_MISSING naming service and method.
func wantJSON401(t *testing.T, what string, code int, body, service, method string) {
	t.Helper()
	if code != http.StatusUnauthorized || !strings.Contains(body, `"UNAUTHENTICATED"`) || !strings.Contains(body, "CREDENTIALS_MISSING") ||
		!strings.Contains(body, service) || !strings.Contains(body, method) {
		t.Errorf("%s = %d %s; want 401 CREDENTIALS_MISSING for %s's %s", what, code, body, service, method)
	}
}

// covers: google.cloud.run.v2.Services/CreateService, google.cloud.run.v2.Jobs/CreateJob, google.cloud.run.v2.Jobs/RunJob, google.cloud.run.v2.Jobs/UpdateJob
//
// TestRunSecretRefsNeedCredential3393: a Cloud Run service or job with a
// secret environment variable or volume, over gRPC, over JSON and over the
// v1 (Knative) API; and a job that has one, run or updated.
func TestRunSecretRefsNeedCredential3393(t *testing.T) {
	h := New(t)
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()
	suffix := uuid.NewString()[:8]
	version := dummySecretVersion(t, h, "run-3393-"+suffix)
	secretID := strings.Split(version, "/")[3]
	sc, err := run.NewServicesClient(ctx, tokenlessRunOptions(h)...)
	if err != nil {
		t.Fatal(err)
	}
	defer sc.Close()
	secretEnv := &runpb.EnvVar{Name: "TOKEN", Values: &runpb.EnvVar_ValueSource{ValueSource: &runpb.EnvVarSource{
		SecretKeyRef: &runpb.SecretKeySelector{Secret: secretID, Version: "1"}}}}
	withSecret := func(id string) *runpb.CreateServiceRequest {
		return &runpb.CreateServiceRequest{Parent: runParent(h), ServiceId: id, ValidateOnly: true, Service: &runpb.Service{
			Template: &runpb.RevisionTemplate{Containers: []*runpb.Container{{Image: jobImage, Env: []*runpb.EnvVar{secretEnv}}}}}}
	}
	const runAPI, createService = "run.googleapis.com", "google.cloud.run.v2.Services.CreateService"
	_, err = sc.CreateService(ctx, withSecret("s3393-"+suffix))
	wantCredentialRefused(t, "CreateService with a secret env, no credential", err, true, runAPI, createService)
	_, err = sc.CreateService(foreign(ctx), withSecret("s3393-"+suffix))
	wantCredentialRefused(t, "CreateService with a secret env, a foreign token", err, false, runAPI, createService)
	vol := withSecret("v3393-" + suffix)
	vol.Service.Template.Containers[0].Env = nil
	vol.Service.Template.Volumes = []*runpb.Volume{{Name: "s", VolumeType: &runpb.Volume_Secret{Secret: &runpb.SecretVolumeSource{Secret: secretID}}}}
	_, err = sc.CreateService(ctx, vol)
	wantCredentialRefused(t, "CreateService with a secret volume, no credential", err, true, runAPI, createService)
	_, err = sc.CreateService(authed(t, h, ctx), withSecret("s3393-"+suffix))
	notRefused(t, "CreateService with a secret env (validateOnly)", err)
	plain := withSecret("p3393-" + suffix)
	plain.Service.Template.Containers[0].Env = nil
	_, err = sc.CreateService(ctx, plain)
	wantCredentialRefused(t, "CreateService naming no secret, no credential", err, true, runAPI, createService)
	if _, err := sc.CreateService(authed(t, h, ctx), plain); err != nil {
		t.Errorf("CreateService naming no secret, the instance's token (validateOnly) = %v; want it served", err)
	}

	// Over JSON, as REST clients and Terraform send it.
	base := "http://" + h.Endpoint(EnvRun)
	body := map[string]any{"template": map[string]any{"containers": []any{map[string]any{"image": jobImage,
		"env": []any{map[string]any{"name": "TOKEN", "valueSource": map[string]any{"secretKeyRef": map[string]any{"secret": secretID, "version": "1"}}}}}}}}
	u := base + "/v2/" + runParent(h) + "/services?serviceId=j3393-" + suffix + "&validateOnly=true"
	code, out := jsonCall(t, http.MethodPost, u, "", body)
	wantJSON401(t, "JSON CreateService with a secret env", code, out, runAPI, createService)
	if code, out = jsonCall(t, http.MethodPost, u, bearerHeader(t, h), body); code == http.StatusUnauthorized {
		t.Errorf("JSON CreateService with the instance's token = %d %s", code, out)
	}
	// The v1 (Knative) API gcloud run deploy calls.
	knative := map[string]any{"apiVersion": "serving.knative.dev/v1", "kind": "Service",
		"metadata": map[string]any{"name": "k3393-" + suffix, "namespace": h.Project()},
		"spec": map[string]any{"template": map[string]any{"spec": map[string]any{"containers": []any{map[string]any{"image": jobImage,
			"env": []any{map[string]any{"name": "TOKEN", "valueFrom": map[string]any{"secretKeyRef": map[string]any{"name": secretID, "key": "1"}}}}}}}}}}
	code, out = jsonCall(t, http.MethodPost, base+"/apis/serving.knative.dev/v1/namespaces/"+h.Project()+"/services?dryRun=all", "", knative)
	wantJSON401(t, "v1 services.create with a secret env", code, out, runAPI, "google.cloud.run.v1.Services.CreateService")

	// A job that has one cannot be run or updated without a credential.
	jc, err := run.NewJobsClient(ctx, tokenlessRunOptions(h)...)
	if err != nil {
		t.Fatal(err)
	}
	defer jc.Close()
	job := func() *runpb.Job {
		return &runpb.Job{Template: &runpb.ExecutionTemplate{Template: &runpb.TaskTemplate{
			Containers: []*runpb.Container{{Image: jobImage, Command: []string{"true"}, Env: []*runpb.EnvVar{secretEnv}}}}}}
	}
	jobID := "j3393-" + suffix
	_, err = jc.CreateJob(ctx, &runpb.CreateJobRequest{Parent: runParent(h), JobId: jobID, Job: job()})
	wantCredentialRefused(t, "CreateJob with a secret env, no credential", err, true, runAPI, "google.cloud.run.v2.Jobs.CreateJob")
	op, err := jc.CreateJob(authed(t, h, ctx), &runpb.CreateJobRequest{Parent: runParent(h), JobId: jobID, Job: job()})
	if err != nil {
		t.Fatalf("CreateJob with a secret env, the instance's token: %v", err)
	}
	created, err := op.Wait(ctx)
	if err != nil {
		t.Fatalf("CreateJob: %v", err)
	}
	t.Cleanup(func() {
		if op, err := jc.DeleteJob(authed(t, h, context.Background()), &runpb.DeleteJobRequest{Name: created.GetName()}); err == nil {
			_, _ = op.Wait(authed(t, h, context.Background()))
		}
	})
	_, err = jc.RunJob(ctx, &runpb.RunJobRequest{Name: created.GetName()})
	wantCredentialRefused(t, "RunJob of a job with a secret, no credential", err, true, runAPI, "google.cloud.run.v2.Jobs.RunJob")
	_, err = jc.RunJob(foreign(ctx), &runpb.RunJobRequest{Name: created.GetName()})
	wantCredentialRefused(t, "RunJob of a job with a secret, a foreign token", err, false, runAPI, "google.cloud.run.v2.Jobs.RunJob")
	upd := job()
	upd.Name = created.GetName()
	upd.Template.Template.Containers[0].Env = nil
	upd.Template.Template.Containers[0].Command = []string{"env"}
	_, err = jc.UpdateJob(ctx, &runpb.UpdateJobRequest{Job: upd})
	wantCredentialRefused(t, "UpdateJob of a job with a secret, no credential", err, true, runAPI, "google.cloud.run.v2.Jobs.UpdateJob")
	_, err = jc.GetJob(ctx, &runpb.GetJobRequest{Name: created.GetName()})
	wantCredentialRefused(t, "GetJob, no credential", err, true, runAPI, "google.cloud.run.v2.Jobs.GetJob")
	if _, err := jc.GetJob(authed(t, h, ctx), &runpb.GetJobRequest{Name: created.GetName()}); err != nil {
		t.Errorf("GetJob, the instance's token = %v; want it served", err)
	}
}

// covers: google.devtools.cloudbuild.v1.CloudBuild/CreateBuild, google.devtools.cloudbuild.v1.CloudBuild/CreateBuildTrigger, google.devtools.cloudbuild.v1.CloudBuild/RunBuildTrigger, google.devtools.cloudbuild.v1.CloudBuild/UpdateBuildTrigger
//
// TestCloudBuildSecretRefsNeedCredential3393: a build with availableSecrets
// or secretEnv, a trigger whose build has them, and a run or update of one.
func TestCloudBuildSecretRefsNeedCredential3393(t *testing.T) {
	h := New(t)
	runShardEndpoint(h, "CLOUDBURROW_TEST_RUN_STORAGE", EnvStorage) // for uploadSource
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	suffix := uuid.NewString()[:8]
	version := dummySecretVersion(t, h, "build-3393-"+suffix)
	cb, err := cloudbuild.NewClient(ctx, tokenlessRunOptions(h)...)
	if err != nil {
		t.Fatal(err)
	}
	defer cb.Close()
	const api = "cloudbuild.googleapis.com"
	secretBuild := func() *cbpb.Build {
		return &cbpb.Build{Steps: []*cbpb.BuildStep{{Name: jobImage, Entrypoint: "sh", Args: []string{"-c", "true"}, SecretEnv: []string{"TOKEN"}}},
			AvailableSecrets: &cbpb.Secrets{SecretManager: []*cbpb.SecretManagerSecret{{VersionName: version, Env: "TOKEN"}}}}
	}
	_, err = cb.CreateBuild(ctx, &cbpb.CreateBuildRequest{ProjectId: h.Project(), Build: secretBuild()})
	wantCredentialRefused(t, "CreateBuild with availableSecrets, no credential", err, true, api, "google.devtools.cloudbuild.v1.CloudBuild.CreateBuild")
	_, err = cb.CreateBuild(foreign(ctx), &cbpb.CreateBuildRequest{ProjectId: h.Project(), Build: secretBuild()})
	wantCredentialRefused(t, "CreateBuild with availableSecrets, a foreign token", err, false, api, "google.devtools.cloudbuild.v1.CloudBuild.CreateBuild")
	// secretEnv without availableSecrets is refused as Google refuses it,
	// once past the check: nothing runs.
	stepOnly := secretBuild()
	stepOnly.AvailableSecrets = nil
	_, err = cb.CreateBuild(ctx, &cbpb.CreateBuildRequest{ProjectId: h.Project(), Build: stepOnly})
	wantCredentialRefused(t, "CreateBuild with a step's secretEnv, no credential", err, true, api, "google.devtools.cloudbuild.v1.CloudBuild.CreateBuild")
	_, err = cb.CreateBuild(authed(t, h, ctx), &cbpb.CreateBuildRequest{ProjectId: h.Project(), Build: stepOnly})
	notRefused(t, "CreateBuild with a step's secretEnv", err)

	// A trigger with an inline build from a Cloud Storage archive, the kind
	// CloudBurrow runs; it is never run here with a credential.
	bucket := uploadSource(ctx, t, h, "s3393.tar.gz", argSource(t, ""))
	inline := secretBuild()
	inline.Source = &cbpb.Source{Source: &cbpb.Source_StorageSource{StorageSource: &cbpb.StorageSource{Bucket: bucket, Object: "s3393.tar.gz"}}}
	trigger := &cbpb.BuildTrigger{Name: "t3393-" + suffix, BuildTemplate: &cbpb.BuildTrigger_Build{Build: inline}}
	_, err = cb.CreateBuildTrigger(ctx, &cbpb.CreateBuildTriggerRequest{ProjectId: h.Project(), Trigger: trigger})
	wantCredentialRefused(t, "CreateBuildTrigger with availableSecrets, no credential", err, true, api, "google.devtools.cloudbuild.v1.CloudBuild.CreateBuildTrigger")
	tr, err := cb.CreateBuildTrigger(authed(t, h, ctx), &cbpb.CreateBuildTriggerRequest{ProjectId: h.Project(), Trigger: trigger})
	if err != nil {
		t.Fatalf("CreateBuildTrigger with availableSecrets, the instance's token: %v", err)
	}
	t.Cleanup(func() {
		_ = cb.DeleteBuildTrigger(authed(t, h, context.Background()), &cbpb.DeleteBuildTriggerRequest{ProjectId: h.Project(), TriggerId: tr.GetId()})
	})
	_, err = cb.RunBuildTrigger(ctx, &cbpb.RunBuildTriggerRequest{ProjectId: h.Project(), TriggerId: tr.GetId()})
	wantCredentialRefused(t, "RunBuildTrigger of a trigger with availableSecrets, no credential", err, true, api, "google.devtools.cloudbuild.v1.CloudBuild.RunBuildTrigger")
	// An update dropping the secrets is still an update of a trigger that
	// has them (it could point its build anywhere).
	upd := proto.Clone(tr).(*cbpb.BuildTrigger)
	upd.GetBuild().AvailableSecrets = nil
	upd.GetBuild().GetSteps()[0].SecretEnv = nil
	_, err = cb.UpdateBuildTrigger(ctx, &cbpb.UpdateBuildTriggerRequest{ProjectId: h.Project(), TriggerId: tr.GetId(), Trigger: upd})
	wantCredentialRefused(t, "UpdateBuildTrigger of a trigger with availableSecrets, no credential", err, true, api, "google.devtools.cloudbuild.v1.CloudBuild.UpdateBuildTrigger")
	_, err = cb.GetBuildTrigger(ctx, &cbpb.GetBuildTriggerRequest{ProjectId: h.Project(), TriggerId: tr.GetId()})
	wantCredentialRefused(t, "GetBuildTrigger, no credential", err, true, api, "google.devtools.cloudbuild.v1.CloudBuild.GetBuildTrigger")
	if _, err := cb.GetBuildTrigger(authed(t, h, ctx), &cbpb.GetBuildTriggerRequest{ProjectId: h.Project(), TriggerId: tr.GetId()}); err != nil {
		t.Errorf("GetBuildTrigger, the instance's token = %v; want it served", err)
	}
	// Over JSON.
	code, out := jsonCall(t, http.MethodPost, "http://"+h.Endpoint(EnvRun)+"/v1/projects/"+h.Project()+"/triggers/"+tr.GetId()+":run", "", map[string]any{})
	wantJSON401(t, "JSON triggers.run", code, out, api, "google.devtools.cloudbuild.v1.CloudBuild.RunBuildTrigger")
}

// covers: google.devtools.cloudbuild.v2.RepositoryManager/CreateConnection
//
// TestCloudBuildConnectionSecretsNeedCredential3393: a 2nd-gen connection
// whose tokens and webhook secret are secret versions.
func TestCloudBuildConnectionSecretsNeedCredential3393(t *testing.T) {
	h := New(t)
	ctx := h.Context()
	version := dummySecretVersion(t, h, "conn-3393-"+uuid.NewString()[:8])
	rm, err := cloudbuildv2.NewRepositoryManagerClient(ctx, tokenlessRunOptions(h)...)
	if err != nil {
		t.Fatal(err)
	}
	defer rm.Close()
	req := &cb2pb.CreateConnectionRequest{Parent: runParent(h), ConnectionId: "Not_A_Valid_Id",
		Connection: &cb2pb.Connection{ConnectionConfig: &cb2pb.Connection_GitlabConfig{GitlabConfig: &cb2pb.GitLabConfig{
			HostUri: "http://127.0.0.1", WebhookSecretSecretVersion: version,
			ReadAuthorizerCredential: &cb2pb.UserCredential{UserTokenSecretVersion: version},
			AuthorizerCredential:     &cb2pb.UserCredential{UserTokenSecretVersion: version}}}}}
	_, err = rm.CreateConnection(ctx, req)
	wantCredentialRefused(t, "CreateConnection with token versions, no credential", err, true,
		"cloudbuild.googleapis.com", "google.devtools.cloudbuild.v2.RepositoryManager.CreateConnection")
	_, err = rm.CreateConnection(authed(t, h, ctx), req)
	notRefused(t, "CreateConnection with token versions (an invalid id)", err)
}

// covers: google.cloud.functions.v2.FunctionService/CreateFunction, google.cloud.functions.v1.CloudFunctionsService/CreateFunction
//
// TestCloudFunctionsSecretRefsNeedCredential3393: a function's secret
// environment variables, 2nd gen over gRPC and 1st gen over JSON.
func TestCloudFunctionsSecretRefsNeedCredential3393(t *testing.T) {
	h := New(t)
	ctx := h.Context()
	fc, err := functions.NewFunctionClient(ctx, tokenlessRunOptions(h)...)
	if err != nil {
		t.Fatal(err)
	}
	defer fc.Close()
	// No build configuration: refused as Google refuses it once past the
	// check, so nothing is built.
	req := &functionspb.CreateFunctionRequest{Parent: runParent(h), FunctionId: "f3393", Function: &functionspb.Function{
		ServiceConfig: &functionspb.ServiceConfig{SecretEnvironmentVariables: []*functionspb.SecretEnvVar{
			{Key: "TOKEN", ProjectId: h.Project(), Secret: "missing-3393", Version: "1"}}}}}
	_, err = fc.CreateFunction(ctx, req)
	wantCredentialRefused(t, "CreateFunction with a secret env, no credential", err, true,
		"cloudfunctions.googleapis.com", "google.cloud.functions.v2.FunctionService.CreateFunction")
	_, err = fc.CreateFunction(authed(t, h, ctx), req)
	notRefused(t, "CreateFunction with a secret env", err)
	body := map[string]any{"name": runParent(h) + "/functions/f3393v1", "runtime": "go121", "entryPoint": "F",
		"secretEnvironmentVariables": []any{map[string]any{"key": "TOKEN", "secret": "missing-3393", "version": "1"}}}
	code, out := jsonCall(t, http.MethodPost, "http://"+h.Endpoint(EnvRun)+"/v1/"+runParent(h)+"/functions", "", body)
	wantJSON401(t, "v1 functions.create with a secret env", code, out, "cloudfunctions.googleapis.com",
		"google.cloud.functions.v1.CloudFunctionsService.CreateFunction")
}

// covers: google.cloud.workflows.v1.Workflows/CreateWorkflow, google.cloud.workflows.executions.v1.Executions/CreateExecution
//
// TestWorkflowsSecretConnectorNeedsCredential3393: a workflow that calls
// Secret Manager, and an execution of one; a workflow that does not is
// created and run with the instance's token, and, as every call (#3413),
// refused without one.
func TestWorkflowsSecretConnectorNeedsCredential3393(t *testing.T) {
	h := New(t)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	addr := h.Endpoint(EnvWorkflows)
	opts := []option.ClientOption{option.WithEndpoint(addr), option.WithoutAuthentication(),
		option.WithGRPCDialOption(grpc.WithTransportCredentials(insecure.NewCredentials()))}
	wf, err := workflows.NewClient(ctx, opts...)
	if err != nil {
		t.Fatal(err)
	}
	defer wf.Close()
	ex, err := executions.NewClient(ctx, opts...)
	if err != nil {
		t.Fatal(err)
	}
	defer ex.Close()
	suffix := uuid.NewString()[:8]
	parent := workflowsParent(h)
	// The connector step is never taken: no payload is read.
	src := "main:\n  steps:\n    - pick:\n        switch:\n          - condition: ${false}\n            next: read\n        next: done\n" +
		"    - read:\n        call: googleapis.secretmanager.v1.projects.secrets.versions.accessString\n        args:\n" +
		"          secret_id: missing-3393\n          project_id: " + h.Project() + "\n        result: s\n" +
		"    - done:\n        return: ok\n"
	create := func(ctx context.Context, id, src string) (*workflowspb.Workflow, error) {
		op, err := wf.CreateWorkflow(ctx, &workflowspb.CreateWorkflowRequest{Parent: parent, WorkflowId: id,
			Workflow: &workflowspb.Workflow{SourceCode: &workflowspb.Workflow_SourceContents{SourceContents: src}}})
		if err != nil {
			return nil, err
		}
		got, err := op.Wait(ctx)
		if err == nil {
			t.Cleanup(func() {
				if op, err := wf.DeleteWorkflow(authed(t, h, context.Background()), &workflowspb.DeleteWorkflowRequest{Name: got.GetName()}); err == nil {
					_ = op.Wait(authed(t, h, context.Background()))
				}
			})
		}
		return got, err
	}
	_, err = create(ctx, "w3393-"+suffix, src)
	wantCredentialRefused(t, "CreateWorkflow calling Secret Manager, no credential", err, true,
		"workflows.googleapis.com", "google.cloud.workflows.v1.Workflows.CreateWorkflow")
	w, err := create(authed(t, h, ctx), "w3393-"+suffix, src)
	if err != nil {
		t.Fatalf("CreateWorkflow calling Secret Manager, the instance's token: %v", err)
	}
	_, err = ex.CreateExecution(ctx, &executionspb.CreateExecutionRequest{Parent: w.GetName()})
	wantCredentialRefused(t, "CreateExecution of it, no credential", err, true,
		"workflowexecutions.googleapis.com", "google.cloud.workflows.executions.v1.Executions.CreateExecution")
	if _, err := ex.CreateExecution(authed(t, h, ctx), &executionspb.CreateExecutionRequest{Parent: w.GetName()}); err != nil {
		t.Errorf("CreateExecution of it, the instance's token: %v", err)
	}
	_, err = create(ctx, "p3393-"+suffix, "main:\n  steps:\n    - done:\n        return: ok\n")
	wantCredentialRefused(t, "CreateWorkflow calling nothing, no credential", err, true,
		"workflows.googleapis.com", "google.cloud.workflows.v1.Workflows.CreateWorkflow")
	p, err := create(authed(t, h, ctx), "p3393-"+suffix, "main:\n  steps:\n    - done:\n        return: ok\n")
	if err != nil {
		t.Fatalf("CreateWorkflow calling nothing, the instance's token: %v", err)
	}
	_, err = ex.CreateExecution(ctx, &executionspb.CreateExecutionRequest{Parent: p.GetName()})
	wantCredentialRefused(t, "CreateExecution of a workflow calling nothing, no credential", err, true,
		"workflowexecutions.googleapis.com", "google.cloud.workflows.executions.v1.Executions.CreateExecution")
	if _, err := ex.CreateExecution(authed(t, h, ctx), &executionspb.CreateExecutionRequest{Parent: p.GetName()}); err != nil {
		t.Errorf("CreateExecution of a workflow calling nothing, the instance's token: %v", err)
	}
}

// covers: google.cloud.dataform.v1.Dataform/CreateRepository, google.cloud.dataform.v1.Dataform/FetchRemoteBranches
//
// TestDataformGitTokenNeedsCredential3393: a repository whose git remote's
// token, or whose .npmrc variables, are a secret version, and a call that
// reaches such a repository's remote.
func TestDataformGitTokenNeedsCredential3393(t *testing.T) {
	h := New(t)
	ctx := h.Context()
	addr := h.Endpoint(EnvDataform)
	version := dummySecretVersion(t, h, "df-3393-"+uuid.NewString()[:8])
	c, err := dataform.NewClient(ctx, option.WithEndpoint(addr), option.WithoutAuthentication(),
		option.WithGRPCDialOption(grpc.WithTransportCredentials(insecure.NewCredentials())))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	const api = "dataform.googleapis.com"
	parent := "projects/" + h.Project() + "/locations/us-central1"
	id := "r3393-" + uuid.NewString()[:8]
	// The remote is checked once past the credential check (it must be a
	// Secure Source Manager repository of this instance): no clone happens.
	remote := &dfpb.Repository{GitRemoteSettings: &dfpb.Repository_GitRemoteSettings{Url: "https://example.invalid/r.git",
		DefaultBranch: "main", AuthenticationTokenSecretVersion: version}}
	_, err = c.CreateRepository(ctx, &dfpb.CreateRepositoryRequest{Parent: parent, RepositoryId: id, Repository: remote})
	wantCredentialRefused(t, "CreateRepository with a git token, no credential", err, true, api, "google.cloud.dataform.v1.Dataform.CreateRepository")
	_, err = c.CreateRepository(foreign(ctx), &dfpb.CreateRepositoryRequest{Parent: parent, RepositoryId: id, Repository: remote})
	wantCredentialRefused(t, "CreateRepository with a git token, a foreign token", err, false, api, "google.cloud.dataform.v1.Dataform.CreateRepository")
	_, err = c.CreateRepository(authed(t, h, ctx), &dfpb.CreateRepositoryRequest{Parent: parent, RepositoryId: id, Repository: remote})
	notRefused(t, "CreateRepository with a git token", err)

	npmrc := &dfpb.Repository{NpmrcEnvironmentVariablesSecretVersion: version}
	_, err = c.CreateRepository(ctx, &dfpb.CreateRepositoryRequest{Parent: parent, RepositoryId: id, Repository: npmrc})
	wantCredentialRefused(t, "CreateRepository with .npmrc variables, no credential", err, true, api, "google.cloud.dataform.v1.Dataform.CreateRepository")
	got, err := c.CreateRepository(authed(t, h, ctx), &dfpb.CreateRepositoryRequest{Parent: parent, RepositoryId: id, Repository: npmrc})
	if err != nil {
		t.Fatalf("CreateRepository with .npmrc variables, the instance's token: %v", err)
	}
	t.Cleanup(func() {
		_ = c.DeleteRepository(authed(t, h, context.Background()), &dfpb.DeleteRepositoryRequest{Name: got.GetName(), Force: true})
	})
	_, err = c.FetchRemoteBranches(ctx, &dfpb.FetchRemoteBranchesRequest{Name: got.GetName()})
	wantCredentialRefused(t, "FetchRemoteBranches of it, no credential", err, true, api, "google.cloud.dataform.v1.Dataform.FetchRemoteBranches")
	_, err = c.FetchRemoteBranches(authed(t, h, ctx), &dfpb.FetchRemoteBranchesRequest{Name: got.GetName()})
	notRefused(t, "FetchRemoteBranches of it", err)
	_, err = c.GetRepository(ctx, &dfpb.GetRepositoryRequest{Name: got.GetName()})
	wantCredentialRefused(t, "GetRepository, no credential", err, true, api, "google.cloud.dataform.v1.Dataform.GetRepository")
	if _, err := c.GetRepository(authed(t, h, ctx), &dfpb.GetRepositoryRequest{Name: got.GetName()}); err != nil {
		t.Errorf("GetRepository, the instance's token = %v; want it served", err)
	}
	_, err = c.CreateRepository(ctx, &dfpb.CreateRepositoryRequest{Parent: parent, RepositoryId: id + "-p"})
	wantCredentialRefused(t, "CreateRepository naming no secret, no credential", err, true, api, "google.cloud.dataform.v1.Dataform.CreateRepository")
	plain, err := c.CreateRepository(authed(t, h, ctx), &dfpb.CreateRepositoryRequest{Parent: parent, RepositoryId: id + "-p"})
	if err != nil {
		t.Fatalf("CreateRepository naming no secret, the instance's token = %v; want it served", err)
	}
	_ = c.DeleteRepository(authed(t, h, ctx), &dfpb.DeleteRepositoryRequest{Name: plain.GetName(), Force: true})
}

// covers: google.cloud.datastream.v1.Datastream/CreateConnectionProfile
//
// TestDatastreamStoredPasswordNeedsCredential3393: a connection profile
// whose password is a secret version.
func TestDatastreamStoredPasswordNeedsCredential3393(t *testing.T) {
	h := New(t)
	ctx := h.Context()
	c, err := datastream.NewClient(ctx, option.WithEndpoint(h.Endpoint(EnvDatastream)), option.WithoutAuthentication(),
		option.WithGRPCDialOption(grpc.WithTransportCredentials(insecure.NewCredentials())))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	req := &dspb.CreateConnectionProfileRequest{Parent: "projects/" + h.Project() + "/locations/us-central1",
		ConnectionProfileId: "p3393", ValidateOnly: true, ConnectionProfile: &dspb.ConnectionProfile{DisplayName: "p",
			Profile: &dspb.ConnectionProfile_PostgresqlProfile{PostgresqlProfile: &dspb.PostgresqlProfile{Hostname: "127.0.0.1", Port: 5432,
				Username: "u", Database: "d", SecretManagerStoredPassword: "projects/" + h.Project() + "/secrets/missing-3393/versions/1"}}}}
	_, err = c.CreateConnectionProfile(ctx, req)
	wantCredentialRefused(t, "CreateConnectionProfile with a stored password, no credential", err, true,
		"datastream.googleapis.com", "google.cloud.datastream.v1.Datastream.CreateConnectionProfile")
	_, err = c.CreateConnectionProfile(authed(t, h, ctx), req)
	notRefused(t, "CreateConnectionProfile with a stored password (validateOnly)", err)
}

// covers: google.cloud.managedkafka.v1.ManagedKafkaConnect/CreateConnectCluster
//
// TestManagedKafkaConnectSecretsNeedCredential3393: a Connect cluster with
// secret files.
func TestManagedKafkaConnectSecretsNeedCredential3393(t *testing.T) {
	h := New(t)
	ctx := h.Context()
	c, err := managedkafka.NewManagedKafkaConnectClient(ctx, option.WithEndpoint(h.Endpoint(EnvManagedKafka)), option.WithoutAuthentication(),
		option.WithGRPCDialOption(grpc.WithTransportCredentials(insecure.NewCredentials())))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	parent := "projects/" + h.Project() + "/locations/us-central1"
	req := &mkpb.CreateConnectClusterRequest{Parent: parent, ConnectClusterId: "c3393", ConnectCluster: &mkpb.ConnectCluster{
		KafkaCluster:   parent + "/clusters/missing-3393",
		PlatformConfig: &mkpb.ConnectCluster_GcpConfig{GcpConfig: &mkpb.ConnectGcpConfig{SecretPaths: []string{"projects/" + h.Project() + "/secrets/missing-3393/versions/1"}}},
		CapacityConfig: &mkpb.CapacityConfig{VcpuCount: 3, MemoryBytes: 3 << 30}}}
	_, err = c.CreateConnectCluster(ctx, req)
	wantCredentialRefused(t, "CreateConnectCluster with secret files, no credential", err, true,
		"managedkafka.googleapis.com", "google.cloud.managedkafka.v1.ManagedKafkaConnect.CreateConnectCluster")
	_, err = c.CreateConnectCluster(authed(t, h, ctx), req)
	notRefused(t, "CreateConnectCluster with secret files (no such Kafka cluster)", err)
}

// covers: sql.instances.executeSql
//
// TestExecuteSQLPasswordSecretNeedsCredential3393: executeSql's
// passwordSecretVersion, checked before the instance.
func TestExecuteSQLPasswordSecretNeedsCredential3393(t *testing.T) {
	h := New(t)
	svc, err := sqladmin.NewService(h.Context(), option.WithEndpoint("http://"+h.Endpoint(EnvSQLAdmin)+"/"),
		option.WithoutAuthentication(), option.WithHTTPClient(&http.Client{}))
	if err != nil {
		t.Fatal(err)
	}
	req := &sqladmin.ExecuteSqlPayload{User: "u", Database: "d", SqlStatement: "SELECT 1",
		PasswordSecretVersion: fmt.Sprintf("projects/%s/secrets/missing-3393/versions/1", h.Project())}
	_, err = svc.Instances.ExecuteSql(h.Project(), "no-such-3393", req).Do()
	wantHTTP401(t, "executeSql with passwordSecretVersion, no credential", err)
	_, err = withBearer(t, h, svc.Instances.ExecuteSql(h.Project(), "no-such-3393", req)).Do()
	notRefused(t, "executeSql with passwordSecretVersion", err)
}
