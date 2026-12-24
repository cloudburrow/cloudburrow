package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	cloudtaskspb "cloud.google.com/go/cloudtasks/apiv2/cloudtaskspb"
	"cloud.google.com/go/eventarc/apiv1/eventarcpb"
	"cloud.google.com/go/functions/apiv2/functionspb"
	runpb "cloud.google.com/go/run/apiv2/runpb"
	schedulerpb "cloud.google.com/go/scheduler/apiv1/schedulerpb"
	workflowspb "cloud.google.com/go/workflows/apiv1/workflowspb"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	grpcmd "google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/cloudburrow/cloudburrow/internal/metadata"
)

func ownerCreds(t *testing.T) *metadata.Credentials {
	t.Helper()
	creds, err := metadata.LoadOrCreate(t.TempDir(), "owner-proj", "http://127.0.0.1:1/token")
	if err != nil {
		t.Fatal(err)
	}
	return creds
}

// TestOwnerAccountIsFoundInConfigurations (#3386): a service account field
// naming the instance's own account is found at any depth, by email,
// resource name or "-", in each configuration that mints its tokens; other
// accounts and other fields are not.
func TestOwnerAccountIsFoundInConfigurations(t *testing.T) {
	const owner = "cloudburrow-local@p.iam.gserviceaccount.com"
	for _, tc := range []struct {
		name string
		msg  proto.Message
		want bool
	}{
		{"task oidc", &cloudtaskspb.CreateTaskRequest{Task: &cloudtaskspb.Task{MessageType: &cloudtaskspb.Task_HttpRequest{HttpRequest: &cloudtaskspb.HttpRequest{
			AuthorizationHeader: &cloudtaskspb.HttpRequest_OidcToken{OidcToken: &cloudtaskspb.OidcToken{ServiceAccountEmail: owner}}}}}}, true},
		{"task oauth upper case", &cloudtaskspb.CreateTaskRequest{Task: &cloudtaskspb.Task{MessageType: &cloudtaskspb.Task_HttpRequest{HttpRequest: &cloudtaskspb.HttpRequest{
			AuthorizationHeader: &cloudtaskspb.HttpRequest_OauthToken{OauthToken: &cloudtaskspb.OAuthToken{ServiceAccountEmail: strings.ToUpper(owner)}}}}}}, true},
		{"task other account", &cloudtaskspb.CreateTaskRequest{Task: &cloudtaskspb.Task{MessageType: &cloudtaskspb.Task_HttpRequest{HttpRequest: &cloudtaskspb.HttpRequest{
			AuthorizationHeader: &cloudtaskspb.HttpRequest_OidcToken{OidcToken: &cloudtaskspb.OidcToken{ServiceAccountEmail: "worker@p.iam.gserviceaccount.com"}}}}}}, false},
		{"task owner in a body, not an account field", &cloudtaskspb.CreateTaskRequest{Task: &cloudtaskspb.Task{MessageType: &cloudtaskspb.Task_HttpRequest{HttpRequest: &cloudtaskspb.HttpRequest{
			Url: "http://x/" + owner, Headers: map[string]string{"x": owner}}}}}, false},
		{"scheduler oidc", &schedulerpb.CreateJobRequest{Job: &schedulerpb.Job{Target: &schedulerpb.Job_HttpTarget{HttpTarget: &schedulerpb.HttpTarget{
			AuthorizationHeader: &schedulerpb.HttpTarget_OidcToken{OidcToken: &schedulerpb.OidcToken{ServiceAccountEmail: owner}}}}}}, true},
		{"workflow resource name", &workflowspb.CreateWorkflowRequest{Workflow: &workflowspb.Workflow{ServiceAccount: "projects/p/serviceAccounts/" + owner}}, true},
		{"workflow '-'", &workflowspb.CreateWorkflowRequest{Workflow: &workflowspb.Workflow{ServiceAccount: "projects/p/serviceAccounts/-"}}, true},
		{"eventarc trigger", &eventarcpb.CreateTriggerRequest{Trigger: &eventarcpb.Trigger{ServiceAccount: owner}}, true},
		{"function", &functionspb.CreateFunctionRequest{Function: &functionspb.Function{ServiceConfig: &functionspb.ServiceConfig{ServiceAccountEmail: owner}}}, true},
		{"function event trigger", &functionspb.CreateFunctionRequest{Function: &functionspb.Function{EventTrigger: &functionspb.EventTrigger{ServiceAccountEmail: owner}}}, true},
		{"run service", &runpb.CreateServiceRequest{Service: &runpb.Service{Template: &runpb.RevisionTemplate{ServiceAccount: owner}}}, true},
		{"run service, another account", &runpb.CreateServiceRequest{Service: &runpb.Service{Template: &runpb.RevisionTemplate{ServiceAccount: "svc@p.iam.gserviceaccount.com"}}}, false},
	} {
		if got := protoOwnerAccount(tc.msg.ProtoReflect(), owner, false) != ""; got != tc.want {
			t.Errorf("%s: found = %v; want %v", tc.name, got, tc.want)
		}
	}
	for body, want := range map[string]bool{
		`{"httpRequest":{"oidcToken":{"serviceAccountEmail":"` + owner + `"}}}`:                    true,
		`{"spec":{"template":{"spec":{"serviceAccountName":"` + owner + `"}}}}`:                    true,
		`{"serviceAccounts":[{"email":"` + owner + `","scopes":["x"]}]}`:                           true,
		`{"serviceAccount":"projects/-/serviceAccounts/` + owner + `"}`:                            true,
		`{"httpRequest":{"url":"http://x/` + owner + `"}}`:                                         false,
		`{"httpRequest":{"oidcToken":{"serviceAccountEmail":"worker@p.iam.gserviceaccount.com"}}}`: false,
	} {
		v := ownerJSON(t, body)
		if got := jsonOwnerAccount(v, owner, false) != ""; got != want {
			t.Errorf("%s: found = %v; want %v", body, got, want)
		}
	}
}

// TestOwnerActAsGuard (#3386): a call naming the owner's account is
// PERMISSION_DENIED without a credential, with a foreign token, and with a
// token the instance minted for another account; the owner's token, and a
// call naming another account, are served. JSON alike.
func TestOwnerActAsGuard(t *testing.T) {
	creds := ownerCreds(t)
	ownerTok := creds.MintOwnerAccessToken(metadata.TokenTTL)
	otherTok := creds.MintAccessTokenFor("worker@owner-proj.iam.gserviceaccount.com", metadata.TokenTTL)
	// A token minted for the owner's email other than by the owner mint
	// is not the owner's (#3402).
	ownerEmailTok := creds.MintAccessTokenFor(creds.Email, metadata.TokenTTL)
	in := ownerActAsGuard(creds)
	naming := func(account string) *cloudtaskspb.CreateTaskRequest {
		return &cloudtaskspb.CreateTaskRequest{Task: &cloudtaskspb.Task{MessageType: &cloudtaskspb.Task_HttpRequest{HttpRequest: &cloudtaskspb.HttpRequest{
			AuthorizationHeader: &cloudtaskspb.HttpRequest_OidcToken{OidcToken: &cloudtaskspb.OidcToken{ServiceAccountEmail: account}}}}}}
	}
	call := func(req any, auth string) error {
		ctx := context.Background()
		if auth != "" {
			ctx = grpcmd.NewIncomingContext(ctx, grpcmd.Pairs("authorization", auth))
		}
		_, err := in(ctx, req, &grpc.UnaryServerInfo{FullMethod: "/google.cloud.tasks.v2.CloudTasks/CreateTask"},
			func(context.Context, any) (any, error) { return "served", nil })
		return err
	}
	for _, auth := range []string{"", "Bearer ya29.foreign", "Bearer " + otherTok, "Bearer " + ownerEmailTok} {
		err := call(naming(creds.Email), auth)
		if status.Code(err) != codes.PermissionDenied || !strings.Contains(status.Convert(err).Message(), "iam.serviceAccounts.actAs") {
			t.Errorf("naming the owner with %q = %v; want PERMISSION_DENIED (actAs)", auth, err)
		}
	}
	if err := call(naming(creds.Email), "Bearer "+ownerTok); err != nil {
		t.Errorf("naming the owner with its token = %v; want served", err)
	}
	if err := call(naming("worker@owner-proj.iam.gserviceaccount.com"), ""); err != nil {
		t.Errorf("naming another account without a credential = %v; want served", err)
	}

	served := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) })
	h := ownerActAsGuardJSON(creds, served)
	do := func(body, auth, query string) int {
		r := httptest.NewRequest(http.MethodPost, "/v2/projects/p/locations/l/queues/q/tasks"+query, strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		if auth != "" {
			r.Header.Set("Authorization", auth)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w.Code
	}
	ownerBody := `{"task":{"httpRequest":{"oidcToken":{"serviceAccountEmail":"` + creds.Email + `"}}}}`
	if c := do(ownerBody, "", ""); c != http.StatusForbidden {
		t.Errorf("JSON naming the owner without a credential: HTTP %d; want 403", c)
	}
	if c := do(ownerBody, "Bearer "+ownerTok, ""); c != http.StatusOK {
		t.Errorf("JSON naming the owner with its token: HTTP %d; want 200", c)
	}
	if c := do(ownerBody, "", "?access_token="+ownerTok); c != http.StatusOK {
		t.Errorf("JSON naming the owner with its access_token: HTTP %d; want 200", c)
	}
	if c := do(`{"task":{"httpRequest":{"url":"http://x"}}}`, "", ""); c != http.StatusOK {
		t.Errorf("JSON naming no account: HTTP %d; want 200", c)
	}

	allow := mayActAs(creds)
	if allow("", creds.Email) || allow(ownerEmailTok, creds.Email) || !allow(ownerTok, creds.Email) || !allow("", "worker@owner-proj.iam.gserviceaccount.com") {
		t.Error("mayActAs: want the owner's account only for its token, any other account for anyone")
	}
}

func ownerJSON(t *testing.T, body string) any {
	t.Helper()
	var v any
	if err := json.Unmarshal([]byte(body), &v); err != nil {
		t.Fatal(err)
	}
	return v
}
