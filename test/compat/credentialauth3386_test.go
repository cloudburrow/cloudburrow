//go:build compat

package compat

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"

	adminfs "cloud.google.com/go/firestore/apiv1/admin/adminpb"
	admin "cloud.google.com/go/iam/admin/apiv1"
	"cloud.google.com/go/iam/admin/apiv1/adminpb"
	redispb "cloud.google.com/go/redis/apiv1/redispb"
	wspb "cloud.google.com/go/workstations/apiv1/workstationspb"
	ak "google.golang.org/api/apikeys/v2"
	"google.golang.org/api/googleapi"
	"google.golang.org/api/option"
	sqladmin "google.golang.org/api/sqladmin/v1"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

// The methods that answer credential material (a service account's private
// key, an API key's string, an HMAC secret, a client certificate's private
// key, a Redis AUTH string, a workstation's access token, a Firestore
// user's password) are served only to a credential this instance issued
// (#3386), as Secret Manager's payloads are (#3385). Each test below calls
// one with the official client: without a credential (Google's 401
// CREDENTIALS_MISSING), with a token the instance did not issue (401), and
// with the instance's own token from its metadata server (served). The
// harness's clients present the instance's token (#3413); the calls without
// one are made with noCredential's context.

// foreign is ctx with a bearer token this instance never issued.
func foreign(ctx context.Context) context.Context {
	return metadata.AppendToOutgoingContext(ctx, "authorization", "Bearer ya29.not-issued-here-3386")
}

// wantCredentialRefused checks err is Google's gRPC 401: for no credential
// (missing), CREDENTIALS_MISSING naming service and method.
func wantCredentialRefused(t *testing.T, what string, err error, missing bool, service, method string) {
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
		info.GetMetadata()["service"] != service || info.GetMetadata()["method"] != method {
		t.Errorf("%s ErrorInfo = %v; want CREDENTIALS_MISSING for %s's %s", what, info, service, method)
	}
}

// wantHTTP401 checks err is a REST client's HTTP 401.
func wantHTTP401(t *testing.T, what string, err error) {
	t.Helper()
	var gerr *googleapi.Error
	if !errors.As(err, &gerr) || gerr.Code != http.StatusUnauthorized {
		t.Fatalf("%s = %v; want HTTP 401", what, err)
	}
}

// notRefused checks a call with the instance's token got past the check:
// whatever it answers, it is not UNAUTHENTICATED.
func notRefused(t *testing.T, what string, err error) {
	t.Helper()
	if status.Code(err) == codes.Unauthenticated {
		t.Fatalf("%s with the instance's token = %v; want it past the credential check", what, err)
	}
	var gerr *googleapi.Error
	if errors.As(err, &gerr) && gerr.Code == http.StatusUnauthorized {
		t.Fatalf("%s with the instance's token = %v; want it past the credential check", what, err)
	}
}

// covers: google.iam.admin.v1.IAM/CreateServiceAccountKey
//
// TestServiceAccountKeyNeedsCredential (#3386): keys.create answers the
// key's privateKeyData. Without a credential, and with a token the instance
// did not issue, it is refused with Google's 401 and makes no key; the
// instance's token, and `cloudburrow env`'s ADC fixture, get the key.
func TestServiceAccountKeyNeedsCredential(t *testing.T) {
	h := New(t)
	h.Endpoint(EnvMetadata)
	ctx := h.Context()
	c := iamAdmin(t, h)
	project := iamProject(t, h, "cak-")
	sa := newServiceAccount(t, h, project, "cred")
	req := &adminpb.CreateServiceAccountKeyRequest{Name: sa.GetName()}
	const method = "google.iam.admin.v1.IAM.CreateServiceAccountKey"
	_, err := c.CreateServiceAccountKey(noCredential(ctx), req)
	wantCredentialRefused(t, "CreateServiceAccountKey without a credential", err, true, "iam.googleapis.com", method)
	_, err = c.CreateServiceAccountKey(foreign(ctx), req)
	wantCredentialRefused(t, "CreateServiceAccountKey with a foreign token", err, false, "", "")
	keys, err := c.ListServiceAccountKeys(ctx, &adminpb.ListServiceAccountKeysRequest{Name: sa.GetName(),
		KeyTypes: []adminpb.ListServiceAccountKeysRequest_KeyType{adminpb.ListServiceAccountKeysRequest_USER_MANAGED}})
	if err != nil || len(keys.GetKeys()) != 0 {
		t.Fatalf("user-managed keys after the refusals = %v, %v; want none", keys, err)
	}
	key, err := c.CreateServiceAccountKey(authed(t, h, ctx), req)
	if err != nil || len(key.GetPrivateKeyData()) == 0 {
		t.Fatalf("CreateServiceAccountKey with the instance's token: %v (private key %d bytes)", err, len(key.GetPrivateKeyData()))
	}
	t.Cleanup(func() {
		_ = c.DeleteServiceAccountKey(context.Background(), &adminpb.DeleteServiceAccountKeyRequest{Name: key.GetName()})
	})
	if got, err := c.GetServiceAccountKey(ctx, &adminpb.GetServiceAccountKeyRequest{Name: key.GetName()}); err != nil || len(got.GetPrivateKeyData()) != 0 {
		t.Errorf("GetServiceAccountKey = %v; want served, with no private key", err)
	}

	path := credentialsFixture(t)
	t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", path)
	adc, err := admin.NewIamClient(ctx, option.WithEndpoint(h.Endpoint(EnvResourceManager)),
		option.WithGRPCDialOption(grpc.WithTransportCredentials(insecure.NewCredentials())))
	if err != nil {
		t.Fatal(err)
	}
	defer adc.Close()
	k2, err := adc.CreateServiceAccountKey(ctx, req)
	if err != nil || len(k2.GetPrivateKeyData()) == 0 {
		t.Fatalf("CreateServiceAccountKey with the ADC fixture: %v", err)
	}
	_ = c.DeleteServiceAccountKey(context.Background(), &adminpb.DeleteServiceAccountKeyRequest{Name: k2.GetName()})
}

// covers: apikeys.projects.locations.keys.create, apikeys.projects.locations.keys.getKeyString, apikeys.operations.get
//
// TestAPIKeyStringNeedsCredential (#3386): keys.create's operation and
// keys.getKeyString answer the key's string. Without a credential they are
// HTTP 401, and so is operations.get of a create, and, as every call
// without one is (#3413), list and get; the instance's token reads it.
func TestAPIKeyStringNeedsCredential(t *testing.T) {
	h := New(t)
	ctx := h.Context()
	endpoint := "http://" + h.Endpoint(EnvAPIKeys) + "/"
	open, err := ak.NewService(ctx, option.WithEndpoint(endpoint), option.WithoutAuthentication(),
		option.WithHTTPClient(&http.Client{}))
	if err != nil {
		t.Fatal(err)
	}
	owner := apiKeysClient(t, h)
	project := h.Project()
	parent := "projects/" + project + "/locations/global"
	_, err = open.Projects.Locations.Keys.Create(parent, &ak.V2Key{DisplayName: "no credential"}).KeyId("nocred-3386").Context(ctx).Do()
	wantHTTP401(t, "keys.create without a credential", err)
	op, err := owner.Projects.Locations.Keys.Create(parent, &ak.V2Key{DisplayName: "credential 3386"}).KeyId("cred-3386").Context(ctx).Do()
	if err != nil || !op.Done {
		t.Fatalf("keys.create with the instance's token = %+v, %v", op, err)
	}
	name := parent + "/keys/cred-3386"
	t.Cleanup(func() { _, _ = owner.Projects.Locations.Keys.Delete(name).Context(context.Background()).Do() })
	_, err = open.Projects.Locations.Keys.GetKeyString(name).Context(ctx).Do()
	wantHTTP401(t, "keys.getKeyString without a credential", err)
	_, err = open.Operations.Get(op.Name).Context(ctx).Do()
	wantHTTP401(t, "operations.get of keys.create without a credential", err)
	_, err = open.Projects.Locations.Keys.Get(name).Context(ctx).Do()
	wantHTTP401(t, "keys.get without a credential", err)
	_, err = open.Projects.Locations.Keys.List(parent).Context(ctx).Do()
	wantHTTP401(t, "keys.list without a credential", err)
	if _, err := owner.Projects.Locations.Keys.Get(name).Context(ctx).Do(); err != nil {
		t.Errorf("keys.get with the instance's token: %v", err)
	}
	ks, err := owner.Projects.Locations.Keys.GetKeyString(name).Context(ctx).Do()
	if err != nil || ks.KeyString == "" {
		t.Fatalf("keys.getKeyString with the instance's token: %v", err)
	}
}

// covers: storage.projects.hmacKeys.create
//
// TestHMACSecretNeedsCredential (#3386): hmacKeys.create answers the key's
// secret. Without a credential it is HTTP 401 and makes no key; the
// instance's token gets the secret.
func TestHMACSecretNeedsCredential(t *testing.T) {
	h := New(t)
	ctx := h.Context()
	c := storageClient(t, h)
	sa := "cred3386@" + h.Project() + ".iam.gserviceaccount.com"
	t.Cleanup(func() { deleteHMACKeys(context.Background(), c, h.Project(), sa) })
	_, err := c.CreateHMACKey(noCredential(ctx), h.Project(), sa)
	wantHTTP401(t, "hmacKeys.create without a credential", err)
	k, err := authedStorageClient(t, h).CreateHMACKey(ctx, h.Project(), sa)
	if err != nil || len(k.Secret) != 40 {
		t.Fatalf("hmacKeys.create with the instance's token: %v", err)
	}
}

// covers: sql.sslCerts.insert
//
// TestSSLCertKeyNeedsCredential (#3386): sslCerts.insert answers the
// client certificate's private key. Without a credential it is HTTP 401,
// before the instance is looked up; with the instance's token the call goes
// on (here to Google's 404 for an instance that does not exist).
func TestSSLCertKeyNeedsCredential(t *testing.T) {
	h := New(t)
	svc, err := sqladmin.NewService(h.Context(), option.WithEndpoint("http://"+h.Endpoint(EnvSQLAdmin)+"/"),
		option.WithoutAuthentication(), option.WithHTTPClient(&http.Client{}))
	if err != nil {
		t.Fatal(err)
	}
	req := &sqladmin.SslCertsInsertRequest{CommonName: "cred-3386"}
	_, err = svc.SslCerts.Insert(h.Project(), "no-such-3386", req).Do()
	wantHTTP401(t, "sslCerts.insert without a credential", err)
	_, err = withBearer(t, h, svc.SslCerts.Insert(h.Project(), "no-such-3386", req)).Do()
	notRefused(t, "sslCerts.insert", err)
}

// covers: google.cloud.redis.v1.CloudRedis/GetInstanceAuthString
//
// TestRedisAuthStringNeedsCredential (#3386): GetInstanceAuthString answers
// the instance's AUTH string. Without a credential, or with a token the
// instance did not issue, it is refused with Google's 401; with the
// instance's token the call goes on.
func TestRedisAuthStringNeedsCredential(t *testing.T) {
	h := New(t)
	c, project := memorystoreAdminClient(t, h)
	ctx := h.Context()
	req := &redispb.GetInstanceAuthStringRequest{Name: "projects/" + project + "/locations/us-central1/instances/no-such-3386"}
	_, err := c.GetInstanceAuthString(noCredential(ctx), req)
	wantCredentialRefused(t, "GetInstanceAuthString without a credential", err, true, "redis.googleapis.com",
		"google.cloud.redis.v1.CloudRedis.GetInstanceAuthString")
	_, err = c.GetInstanceAuthString(foreign(ctx), req)
	wantCredentialRefused(t, "GetInstanceAuthString with a foreign token", err, false, "", "")
	_, err = c.GetInstanceAuthString(authed(t, h, ctx), req)
	notRefused(t, "GetInstanceAuthString", err)
}

// covers: google.cloud.workstations.v1.Workstations/GenerateAccessToken
//
// TestWorkstationTokenNeedsCredential (#3386): GenerateAccessToken answers
// a token for the workstation. Without a credential, or with a token the
// instance did not issue, it is refused with Google's 401; with the
// instance's token the call goes on.
func TestWorkstationTokenNeedsCredential(t *testing.T) {
	h := New(t)
	c := wsClient(t, h)
	ctx := h.Context()
	req := &wspb.GenerateAccessTokenRequest{Workstation: "projects/" + h.Project() +
		"/locations/us-central1/workstationClusters/none/workstationConfigs/none/workstations/no-such-3386"}
	_, err := c.GenerateAccessToken(noCredential(ctx), req)
	wantCredentialRefused(t, "GenerateAccessToken without a credential", err, true, "workstations.googleapis.com",
		"google.cloud.workstations.v1.Workstations.GenerateAccessToken")
	_, err = c.GenerateAccessToken(foreign(ctx), req)
	wantCredentialRefused(t, "GenerateAccessToken with a foreign token", err, false, "", "")
	_, err = c.GenerateAccessToken(authed(t, h, ctx), req)
	notRefused(t, "GenerateAccessToken", err)
}

// covers: google.firestore.admin.v1.FirestoreAdmin/CreateUserCreds, google.firestore.admin.v1.FirestoreAdmin/ResetUserPassword
//
// TestFirestoreUserPasswordNeedsCredential (#3386): CreateUserCreds and
// ResetUserPassword answer the user's generated password. Without a
// credential, or with a token the instance did not issue, they are refused
// with Google's 401 (asked of the host by the Firestore front); with the
// instance's token the call goes on.
func TestFirestoreUserPasswordNeedsCredential(t *testing.T) {
	h := New(t)
	c := firestoreAdmin(t, h)
	ctx := h.Context()
	db := "projects/" + h.Project() + "/databases/no-such-3386"
	create := &adminfs.CreateUserCredsRequest{Parent: db, UserCredsId: "cred-user", UserCreds: &adminfs.UserCreds{}}
	_, err := c.CreateUserCreds(noCredential(ctx), create)
	wantCredentialRefused(t, "CreateUserCreds without a credential", err, true, "firestore.googleapis.com",
		"google.firestore.admin.v1.FirestoreAdmin.CreateUserCreds")
	_, err = c.CreateUserCreds(foreign(ctx), create)
	wantCredentialRefused(t, "CreateUserCreds with a foreign token", err, false, "", "")
	reset := &adminfs.ResetUserPasswordRequest{Name: db + "/userCreds/cred-user"}
	_, err = c.ResetUserPassword(noCredential(ctx), reset)
	wantCredentialRefused(t, "ResetUserPassword without a credential", err, true, "firestore.googleapis.com",
		"google.firestore.admin.v1.FirestoreAdmin.ResetUserPassword")
	_, err = c.CreateUserCreds(authed(t, h, ctx), create)
	notRefused(t, "CreateUserCreds", err)
}
