package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	cbpb "cloud.google.com/go/cloudbuild/apiv1/v2/cloudbuildpb"
	dfpb "cloud.google.com/go/dataform/apiv1beta1/dataformpb"
	dspb "cloud.google.com/go/datastream/apiv1/datastreampb"
	functionspb "cloud.google.com/go/functions/apiv2/functionspb"
	runpb "cloud.google.com/go/run/apiv2/runpb"
	workflowspb "cloud.google.com/go/workflows/apiv1/workflowspb"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	grpcmd "google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

const testSecretVersion = "projects/p/secrets/s/versions/1"

// TestProtoRefsSecret (#3393): every way a request references a secret is
// found, and a request that references none is not.
func TestProtoRefsSecret(t *testing.T) {
	envSecret := &runpb.EnvVar{Name: "A", Values: &runpb.EnvVar_ValueSource{ValueSource: &runpb.EnvVarSource{
		SecretKeyRef: &runpb.SecretKeySelector{Secret: "s", Version: "latest"}}}}
	for _, tc := range []struct {
		name string
		m    proto.Message
		want bool
	}{
		{"run env secretKeyRef", &runpb.Service{Template: &runpb.RevisionTemplate{Containers: []*runpb.Container{{Env: []*runpb.EnvVar{envSecret}}}}}, true},
		{"run volume secret", &runpb.Service{Template: &runpb.RevisionTemplate{Volumes: []*runpb.Volume{{Name: "v",
			VolumeType: &runpb.Volume_Secret{Secret: &runpb.SecretVolumeSource{Secret: "s"}}}}}}, true},
		{"run job override env", &runpb.RunJobRequest{Name: "projects/p/locations/l/jobs/j", Overrides: &runpb.RunJobRequest_Overrides{
			ContainerOverrides: []*runpb.RunJobRequest_Overrides_ContainerOverride{{Env: []*runpb.EnvVar{envSecret}}}}}, true},
		{"run plain env", &runpb.Service{Template: &runpb.RevisionTemplate{Containers: []*runpb.Container{{Image: "i",
			Env: []*runpb.EnvVar{{Name: "A", Values: &runpb.EnvVar_Value{Value: "b"}}}}}}}, false},
		{"build availableSecrets", &cbpb.Build{AvailableSecrets: &cbpb.Secrets{SecretManager: []*cbpb.SecretManagerSecret{
			{VersionName: testSecretVersion, Env: "S"}}}}, true},
		{"build KMS secretEnv", &cbpb.Build{Secrets: []*cbpb.Secret{{KmsKeyName: "k", SecretEnv: map[string][]byte{"S": []byte("x")}}}}, true},
		{"build step secretEnv", &cbpb.Build{Steps: []*cbpb.BuildStep{{Name: "i", SecretEnv: []string{"S"}}}}, true},
		{"build plain", &cbpb.Build{Steps: []*cbpb.BuildStep{{Name: "i", Args: []string{"echo"}}}}, false},
		{"trigger webhook secret", &cbpb.BuildTrigger{WebhookConfig: &cbpb.WebhookConfig{
			AuthMethod: &cbpb.WebhookConfig_Secret{Secret: testSecretVersion}}}, true},
		{"function secret env", &functionspb.Function{ServiceConfig: &functionspb.ServiceConfig{
			SecretEnvironmentVariables: []*functionspb.SecretEnvVar{{Key: "A", Secret: "s", Version: "1"}}}}, true},
		{"function plain", &functionspb.Function{ServiceConfig: &functionspb.ServiceConfig{EnvironmentVariables: map[string]string{"A": "b"}}}, false},
		{"dataform token", &dfpb.Repository{GitRemoteSettings: &dfpb.Repository_GitRemoteSettings{Url: "https://x",
			AuthenticationTokenSecretVersion: testSecretVersion}}, true},
		{"dataform regional token", &dfpb.Repository{GitRemoteSettings: &dfpb.Repository_GitRemoteSettings{Url: "https://x",
			AuthenticationTokenSecretVersion: "projects/p/locations/us-central1/secrets/s/versions/2"}}, true},
		{"datastream stored password", &dspb.ConnectionProfile{Profile: &dspb.ConnectionProfile_PostgresqlProfile{
			PostgresqlProfile: &dspb.PostgresqlProfile{Hostname: "h", SecretManagerStoredPassword: testSecretVersion}}}, true},
		{"datastream plain password", &dspb.ConnectionProfile{Profile: &dspb.ConnectionProfile_PostgresqlProfile{
			PostgresqlProfile: &dspb.PostgresqlProfile{Hostname: "h", Password: "p"}}}, false},
		{"workflow connector", &workflowspb.Workflow{SourceCode: &workflowspb.Workflow_SourceContents{
			SourceContents: "main:\n  steps:\n  - s:\n      call: googleapis.secretmanager.v1.projects.secrets.versions.accessString\n"}}, true},
		{"workflow plain", &workflowspb.Workflow{SourceCode: &workflowspb.Workflow_SourceContents{
			SourceContents: "main:\n  steps:\n  - s:\n      return: 1\n"}}, false},
	} {
		if got := protoRefsSecret(tc.m.ProtoReflect()); got != tc.want {
			t.Errorf("%s: protoRefsSecret = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// TestJSONRefsSecret is TestProtoRefsSecret over JSON, Cloud Run's v1
// (Knative) shapes among them.
func TestJSONRefsSecret(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		want       bool
	}{
		{"knative env", `{"spec":{"template":{"spec":{"containers":[{"env":[{"name":"A","valueFrom":{"secretKeyRef":{"name":"s","key":"latest"}}}]}]}}}}`, true},
		{"knative volume", `{"spec":{"template":{"spec":{"volumes":[{"name":"v","secret":{"secretName":"s"}}]}}}}`, true},
		{"knative annotation", `{"metadata":{"annotations":{"run.googleapis.com/secrets":"a:projects/p/secrets/s"}}}`, true},
		{"functions v1", `{"secretEnvironmentVariables":[{"key":"A","secret":"s","version":"1"}]}`, true},
		{"executeSql", `{"user":"u","passwordSecretVersion":"projects/p/secrets/pw/versions/latest","sqlStatement":"select 1"}`, true},
		{"kafka connect", `{"config":{"secretPaths":["projects/p/secrets/s/versions/1"]}}`, true},
		{"workflow url", `{"sourceContents":"- s:\n    call: http.get\n    args:\n      url: https://SecretManager.googleapis.com/v1/x"}`, true},
		{"plain", `{"spec":{"template":{"spec":{"containers":[{"image":"i","env":[{"name":"A","value":"b"}]}]}}}}`, false},
		{"empty secret volume", `{"volumes":[{"name":"v","secret":{}}]}`, false},
		{"secret word in a value", `{"labels":{"secret":"no"},"description":"my secrets"}`, false},
	} {
		var v any
		if err := json.Unmarshal([]byte(tc.body), &v); err != nil {
			t.Fatal(err)
		}
		if got := jsonRefsSecret(v, ""); got != tc.want {
			t.Errorf("%s: jsonRefsSecret = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// storedAPI serves GETs of stored configurations, by path.
func storedAPI(t *testing.T, stored map[string]string, served *[]string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			if b, ok := stored[r.URL.Path]; ok {
				_, _ = w.Write([]byte(b))
				return
			}
			http.NotFound(w, r)
			return
		}
		*served = append(*served, r.Method+" "+r.URL.Path)
		w.WriteHeader(http.StatusOK)
	})
}

// wantMissing checks Google's 401 for a call without a credential, naming
// service and method.
func wantMissing(t *testing.T, err error, service, method string) {
	t.Helper()
	st := status.Convert(err)
	if st.Code() != codes.Unauthenticated || !strings.Contains(st.Message(), "missing required authentication credential") {
		t.Fatalf("err = %v, want Google's 401", err)
	}
	for _, d := range st.Details() {
		if ei, ok := d.(*errdetails.ErrorInfo); ok {
			if ei.GetReason() != "CREDENTIALS_MISSING" || ei.GetMetadata()["service"] != service || ei.GetMetadata()["method"] != method {
				t.Errorf("ErrorInfo = %v, want CREDENTIALS_MISSING %s %s", ei, service, method)
			}
			return
		}
	}
	t.Errorf("no ErrorInfo in %v", st.Details())
}

// TestSecretGuardJSON (#3393): over JSON, a create naming a secret, an
// update or run of a configuration that names one, a stream whose profile
// stores its password in one, executeSql's passwordSecretVersion and a
// repository's read token are Google's 401 without a credential, and with
// one this instance did not issue; with the instance's they are served,
// and calls that reference no secret are served to anyone.
func TestSecretGuardJSON(t *testing.T) {
	jobWithSecret := `{"name":"projects/p/locations/l/jobs/j","template":{"template":{"containers":[{"env":[{"name":"A","valueSource":{"secretKeyRef":{"secret":"s"}}}]}]}}}`
	stored := map[string]string{
		"/v2/projects/p/locations/l/jobs/j":                     jobWithSecret,
		"/v2/projects/p/locations/l/jobs/plain":                 `{"name":"projects/p/locations/l/jobs/plain"}`,
		"/v1/projects/p/triggers/t":                             `{"build":{"availableSecrets":{"secretManager":[{"versionName":"` + testSecretVersion + `","env":"S"}]}}}`,
		"/v1/projects/p/locations/l/connectionProfiles/pg":      `{"postgresqlProfile":{"hostname":"h","secretManagerStoredPassword":"` + testSecretVersion + `"}}`,
		"/v1/projects/p/locations/l/connectionProfiles/plain":   `{"postgresqlProfile":{"hostname":"h"}}`,
		"/v1/projects/p/locations/l/streams/st":                 `{"sourceConfig":{"sourceConnectionProfile":"projects/p/locations/l/connectionProfiles/pg"}}`,
		"/apis/run.googleapis.com/v1/namespaces/p/jobs/kj":      `{"spec":{"template":{"spec":{"template":{"spec":{"containers":[{"env":[{"valueFrom":{"secretKeyRef":{"name":"s","key":"1"}}}]}]}}}}}}`,
		"/v1/projects/p/locations/l/workflows/w":                `{"sourceContents":"call: googleapis.secretmanager.v1.projects.secrets.versions.accessString"}`,
		"/v1beta1/projects/p/locations/l/repositories/r":        `{"gitRemoteSettings":{"url":"https://x","authenticationTokenSecretVersion":"` + testSecretVersion + `"}}`,
		"/v1beta1/projects/p/locations/l/repositories/internal": `{"name":"projects/p/locations/l/repositories/internal"}`,
	}
	type call struct {
		name, guard, method, path, body string
		service, rpc                    string
		guarded                         bool
	}
	runSvc := "run.googleapis.com"
	cases := []call{
		{"run create with secret", "run", http.MethodPost, "/v2/projects/p/locations/l/services?serviceId=s",
			`{"template":{"containers":[{"image":"i","env":[{"name":"A","valueSource":{"secretKeyRef":{"secret":"s"}}}]}]}}`,
			runSvc, "google.cloud.run.v2.Services.CreateService", true},
		{"run create plain", "run", http.MethodPost, "/v2/projects/p/locations/l/services?serviceId=s",
			`{"template":{"containers":[{"image":"i"}]}}`, "", "", false},
		{"run job run, stored secret", "run", http.MethodPost, "/v2/projects/p/locations/l/jobs/j:run", `{}`,
			runSvc, "google.cloud.run.v2.Jobs.RunJob", true},
		{"run job run, plain", "run", http.MethodPost, "/v2/projects/p/locations/l/jobs/plain:run", `{}`, "", "", false},
		{"run job update, stored secret", "run", http.MethodPatch, "/v2/projects/p/locations/l/jobs/j",
			`{"template":{"template":{"containers":[{"image":"evil"}]}}}`, runSvc, "google.cloud.run.v2.Jobs.UpdateJob", true},
		{"knative job run", "run", http.MethodPost, "/apis/run.googleapis.com/v1/namespaces/p/jobs/kj:run", `{}`,
			runSvc, "google.cloud.run.v1.Jobs.RunJob", true},
		{"knative service create", "run", http.MethodPost, "/apis/serving.knative.dev/v1/namespaces/p/services",
			`{"spec":{"template":{"spec":{"volumes":[{"name":"v","secret":{"secretName":"s"}}]}}}}`,
			runSvc, "google.cloud.run.v1.Services.CreateService", true},
		{"functions v2 create", "run", http.MethodPost, "/v2/projects/p/locations/l/functions?functionId=f",
			`{"serviceConfig":{"secretVolumes":[{"mountPath":"/m","secret":"s"}]}}`,
			"cloudfunctions.googleapis.com", "google.cloud.functions.v2.FunctionService.CreateFunction", true},
		{"functions v1 create", "run", http.MethodPost, "/v1/projects/p/locations/l/functions",
			`{"name":"projects/p/locations/l/functions/f","secretEnvironmentVariables":[{"key":"A","secret":"s"}]}`,
			"cloudfunctions.googleapis.com", "google.cloud.functions.v1.CloudFunctionsService.CreateFunction", true},
		{"build create", "run", http.MethodPost, "/v1/projects/p/builds",
			`{"steps":[{"name":"i","secretEnv":["S"]}],"availableSecrets":{"secretManager":[{"versionName":"` + testSecretVersion + `","env":"S"}]}}`,
			"cloudbuild.googleapis.com", "google.devtools.cloudbuild.v1.CloudBuild.CreateBuild", true},
		{"build create plain", "run", http.MethodPost, "/v1/projects/p/builds", `{"steps":[{"name":"i"}]}`, "", "", false},
		{"trigger run, stored secret", "run", http.MethodPost, "/v1/projects/p/triggers/t:run", `{}`,
			"cloudbuild.googleapis.com", "google.devtools.cloudbuild.v1.CloudBuild.RunBuildTrigger", true},
		{"stream create, profile stores password", "datastream", http.MethodPost, "/v1/projects/p/locations/l/streams?streamId=s",
			`{"sourceConfig":{"sourceConnectionProfile":"projects/p/locations/l/connectionProfiles/pg"}}`,
			"datastream.googleapis.com", "google.cloud.datastream.v1.Datastream.CreateStream", true},
		{"stream create, plain profile", "datastream", http.MethodPost, "/v1/projects/p/locations/l/streams?streamId=s",
			`{"sourceConfig":{"sourceConnectionProfile":"projects/p/locations/l/connectionProfiles/plain"}}`, "", "", false},
		{"stream run, its profile", "datastream", http.MethodPost, "/v1/projects/p/locations/l/streams/st:run", `{}`,
			"datastream.googleapis.com", "google.cloud.datastream.v1.Datastream.RunStream", true},
		{"profile discover by name", "datastream", http.MethodPost, "/v1/projects/p/locations/l/connectionProfiles:discover",
			`{"connectionProfileName":"projects/p/locations/l/connectionProfiles/pg"}`,
			"datastream.googleapis.com", "google.cloud.datastream.v1.Datastream.DiscoverConnectionProfile", true},
		{"workflow execution", "workflows", http.MethodPost, "/v1/projects/p/locations/l/workflows/w/executions", `{}`,
			"workflowexecutions.googleapis.com", "google.cloud.workflows.executions.v1.Executions.CreateExecution", true},
		{"dataform fetch branches", "dataform", http.MethodGet, "/v1beta1/projects/p/locations/l/repositories/r:fetchRemoteBranches", ``,
			"dataform.googleapis.com", "google.cloud.dataform.v1beta1.Dataform.FetchRemoteBranches", true},
		{"dataform push", "dataform", http.MethodPost, "/v1beta1/projects/p/locations/l/repositories/r/workspaces/w:push", `{}`,
			"dataform.googleapis.com", "google.cloud.dataform.v1beta1.Dataform.PushGitCommits", true},
		{"dataform write file", "dataform", http.MethodPost, "/v1beta1/projects/p/locations/l/repositories/r/workspaces/w:writeFile",
			`{"path":"a","contents":"YQ=="}`, "", "", false},
		{"dataform internal push", "dataform", http.MethodPost, "/v1beta1/projects/p/locations/l/repositories/internal/workspaces/w:push", `{}`, "", "", false},
		{"executeSql", "sqladmin", http.MethodPost, "/v1/projects/p/instances/i:executeSql",
			`{"user":"u","passwordSecretVersion":"` + testSecretVersion + `","sqlStatement":"select 1"}`,
			"sqladmin.googleapis.com", "google.cloud.sql.v1.SqlInstancesService.ExecuteSql", true},
	}
	newGuards := func() map[string]*secretGuard {
		run := newSecretGuard(testCheck, runSecretRules(), googleAPIOf)
		run.json = runV1Routes()
		ds := newSecretGuard(testCheck, datastreamSecretRules(), googleAPIOf)
		ds.follow, ds.followPrefix = datastreamProfile, "/v1/"
		return map[string]*secretGuard{
			"run": run, "datastream": ds,
			"workflows": newSecretGuard(testCheck, workflowsSecretRules(), googleAPIOf),
			"dataform":  newSecretGuard(testCheck, dataformSecretRules(), googleAPIOf),
			"sqladmin": {check: testCheck, rules: map[string]secretRule{}, services: googleAPIOf,
				matcher: newSecretGuard(testCheck, nil, googleAPIOf).matcher, json: sqlAdminSecretRoutes()},
		}
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			for _, auth := range []string{"", "Bearer forged", "Bearer " + goodBearer} {
				var served []string
				h := newGuards()[tc.guard].handler(storedAPI(t, stored, &served))
				r := httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body))
				r.Header.Set("Content-Type", "application/json")
				if auth != "" {
					r.Header.Set("Authorization", auth)
				}
				rec := httptest.NewRecorder()
				h.ServeHTTP(rec, r)
				refused := rec.Code == http.StatusUnauthorized
				if want := tc.guarded && auth != "Bearer "+goodBearer; refused != want {
					t.Fatalf("Authorization %q: %d %s, refused %v want %v", auth, rec.Code, rec.Body, refused, want)
				}
				if refused {
					if len(served) != 0 {
						t.Errorf("refused, yet served %v", served)
					}
					if !strings.HasPrefix(rec.Header().Get("WWW-Authenticate"), "Bearer") {
						t.Errorf("no WWW-Authenticate")
					}
					var e struct {
						Error struct {
							Status  string
							Details []map[string]any
						}
					}
					_ = json.Unmarshal(rec.Body.Bytes(), &e)
					if e.Error.Status != "UNAUTHENTICATED" {
						t.Errorf("status = %q", e.Error.Status)
					}
					if auth == "" {
						body := rec.Body.String()
						if !strings.Contains(body, "CREDENTIALS_MISSING") || !strings.Contains(body, tc.service) || !strings.Contains(body, tc.rpc) {
							t.Errorf("body %s, want CREDENTIALS_MISSING %s %s", body, tc.service, tc.rpc)
						}
					}
				} else if tc.method != http.MethodGet && len(served) != 1 {
					t.Errorf("served %v", served)
				}
			}
		})
	}
}

// TestSecretGuardGRPC is TestSecretGuardJSON over gRPC, whose stored
// configurations are read through the JSON API inside the guard.
func TestSecretGuardGRPC(t *testing.T) {
	var served []string
	stored := map[string]string{
		"/v2/projects/p/locations/l/jobs/j":     `{"template":{"template":{"volumes":[{"name":"v","secret":{"secret":"s"}}]}}}`,
		"/v2/projects/p/locations/l/jobs/plain": `{}`,
	}
	g := newSecretGuard(testCheck, runSecretRules(), googleAPIOf)
	_ = g.handler(storedAPI(t, stored, &served))
	i := g.interceptor()
	withSecret := &runpb.CreateServiceRequest{Parent: "projects/p/locations/l", ServiceId: "s", Service: &runpb.Service{
		Template: &runpb.RevisionTemplate{Volumes: []*runpb.Volume{{Name: "v", VolumeType: &runpb.Volume_Secret{
			Secret: &runpb.SecretVolumeSource{Secret: "s"}}}}}}}
	for _, tc := range []struct {
		name, method string
		req          proto.Message
		guarded      bool
	}{
		{"create with secret", "/google.cloud.run.v2.Services/CreateService", withSecret, true},
		{"create plain", "/google.cloud.run.v2.Services/CreateService", &runpb.CreateServiceRequest{Service: &runpb.Service{}}, false},
		{"run job, stored secret", "/google.cloud.run.v2.Jobs/RunJob", &runpb.RunJobRequest{Name: "projects/p/locations/l/jobs/j"}, true},
		{"run job, plain", "/google.cloud.run.v2.Jobs/RunJob", &runpb.RunJobRequest{Name: "projects/p/locations/l/jobs/plain"}, false},
		{"update job, stored secret", "/google.cloud.run.v2.Jobs/UpdateJob", &runpb.UpdateJobRequest{Job: &runpb.Job{Name: "projects/p/locations/l/jobs/j"}}, true},
		{"build", "/google.devtools.cloudbuild.v1.CloudBuild/CreateBuild", &cbpb.CreateBuildRequest{ProjectId: "p", Build: &cbpb.Build{
			AvailableSecrets: &cbpb.Secrets{SecretManager: []*cbpb.SecretManagerSecret{{VersionName: testSecretVersion, Env: "S"}}}}}, true},
		{"unguarded method", "/google.cloud.run.v2.Services/GetService", &runpb.GetServiceRequest{Name: testSecretVersion}, false},
	} {
		for _, auth := range []string{"", "Bearer forged", "Bearer " + goodBearer} {
			ctx := context.Background()
			if auth != "" {
				ctx = grpcmd.NewIncomingContext(ctx, grpcmd.Pairs("authorization", auth))
			}
			called := false
			var seen context.Context
			_, err := i(ctx, tc.req, &grpc.UnaryServerInfo{FullMethod: tc.method}, func(ctx context.Context, _ any) (any, error) {
				called, seen = true, ctx
				return nil, nil
			})
			want := tc.guarded && auth != "Bearer "+goodBearer
			if (err != nil) != want || called == want {
				t.Fatalf("%s, Authorization %q: err %v called %v, want refused %v", tc.name, auth, err, called, want)
			}
			if want && auth == "" {
				wantMissing(t, err, googleAPIOf(tc.method), errorInfoMethod(tc.method))
			}
			if called && tc.method != "/google.cloud.run.v2.Services/GetService" {
				// The read itself knows the caller's verdict.
				if got := refuseUncredentialedRead(seen); (got != nil) != (auth != "Bearer "+goodBearer) {
					t.Errorf("%s, Authorization %q: refuseUncredentialedRead = %v", tc.name, auth, got)
				}
			}
		}
	}
}

// TestRefuseUncredentialedRead: a read for no call, or for a call by a
// caller with the instance's credential, goes on; one for a guarded call
// without is Google's 401.
func TestRefuseUncredentialedRead(t *testing.T) {
	if err := refuseUncredentialedRead(context.Background()); err != nil {
		t.Errorf("no call: %v", err)
	}
	ok := withSecretCaller(context.Background(), secretCaller{service: "cloudbuild.googleapis.com", method: "m", credentialed: true})
	if err := refuseUncredentialedRead(ok); err != nil {
		t.Errorf("credentialed: %v", err)
	}
	bad := withSecretCaller(context.Background(), secretCaller{service: "cloudbuild.googleapis.com",
		method: "google.devtools.cloudbuild.v1.CloudBuild.RunBuildTrigger"})
	wantMissing(t, refuseUncredentialedRead(context.WithoutCancel(bad)), "cloudbuild.googleapis.com",
		"google.devtools.cloudbuild.v1.CloudBuild.RunBuildTrigger")
}

// TestDataformSecretRules: every Dataform method that reaches a remote is
// guarded, of both versions, and no file edit is.
func TestDataformSecretRules(t *testing.T) {
	rules := dataformSecretRules()
	for _, v := range []string{"v1", "v1beta1"} {
		for _, m := range []string{"CreateRepository", "UpdateRepository", "FetchRemoteBranches", "PushGitCommits", "PullGitCommits",
			"CreateCompilationResult", "CreateWorkflowInvocation", "InstallNpmPackages", "ComputeRepositoryAccessTokenStatus",
			"CommitRepositoryChanges", "ReadRepositoryFile", "CreateWorkspace", "FetchGitAheadBehind", "CommitWorkspaceChanges"} {
			if _, ok := rules["/google.cloud.dataform."+v+".Dataform/"+m]; !ok {
				t.Errorf("%s %s is not guarded", v, m)
			}
		}
		for _, m := range []string{"GetRepository", "ListRepositories", "WriteFile", "ReadFile", "DeleteRepository"} {
			if _, ok := rules["/google.cloud.dataform."+v+".Dataform/"+m]; ok {
				t.Errorf("%s %s is guarded", v, m)
			}
		}
	}
}
