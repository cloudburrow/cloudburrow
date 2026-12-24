package resourcemanager

import (
	"context"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/iam/admin/apiv1/adminpb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/cloudburrow/cloudburrow/internal/resource"
)

// The owner account's ID is kept in every project (#3402): create refuses
// it through the official client, in the instance's project and any other.
func TestCreateRefusesTheOwnerAccountID3402(t *testing.T) {
	reg, _, c := startIAMAdmin(t)
	ctx := context.Background()
	for _, p := range []string{"demo-local", "other-project"} {
		if _, err := reg.Create(Project{ProjectID: p}); err != nil {
			t.Fatal(err)
		}
		_, err := c.CreateServiceAccount(ctx, &adminpb.CreateServiceAccountRequest{Name: "projects/" + p, AccountId: resource.OwnerServiceAccountID})
		if status.Code(err) != codes.AlreadyExists || !strings.Contains(err.Error(), "Service account cloudburrow-local already exists within project projects/"+p+".") {
			t.Errorf("CreateServiceAccount(%s, cloudburrow-local) = %v, want ALREADY_EXISTS", p, err)
		}
		list, err := c.ListServiceAccounts(ctx, &adminpb.ListServiceAccountsRequest{Name: "projects/" + p}).Next()
		if err == nil {
			t.Errorf("%s lists %v after the refused create", p, list.GetEmail())
		}
	}
	// A near miss is an ordinary ID.
	if _, err := c.CreateServiceAccount(ctx, &adminpb.CreateServiceAccountRequest{Name: "projects/demo-local", AccountId: "cloudburrow-local2"}); err != nil {
		t.Errorf("CreateServiceAccount(cloudburrow-local2) = %v", err)
	}
}

// seedOwnerIDAccount gives the registry an account with the owner's ID,
// as a release before #3402 let a user create one, with a user-managed key.
func seedOwnerIDAccount(t *testing.T, reg *Registry, project string) (email, uniqueID, keyID string) {
	t.Helper()
	sa, err := reg.CreateServiceAccount(&adminpb.CreateServiceAccountRequest{Name: "projects/" + project, AccountId: "seeded-account"})
	if err != nil {
		t.Fatal(err)
	}
	k, err := reg.CreateServiceAccountKey(&adminpb.CreateServiceAccountKeyRequest{Name: sa.GetName()})
	if err != nil {
		t.Fatal(err)
	}
	reg.mu.Lock()
	a, err := reg.loadSALocked(project, sa.GetUniqueId())
	if err == nil {
		a.AccountID = resource.OwnerServiceAccountID
		err = reg.putSALocked(a)
	}
	reg.unlock()
	if err != nil {
		t.Fatal(err)
	}
	_, keyID, _ = strings.Cut(k.GetName(), "/keys/")
	return resource.OwnerServiceAccountID + "@" + project + ".iam.gserviceaccount.com", sa.GetUniqueId(), keyID
}

// An account with the owner's ID that older state holds (#3402) is listed,
// read and deletable, but resolves for no credential: not as an account
// IAM Credentials or a workload mints for, not as a signer, not by its
// keys or certificates, and it cannot be undeleted.
func TestOwnerIDAccountFromOlderStateGetsNoCredentials3402(t *testing.T) {
	reg, _, c := startIAMAdmin(t)
	ctx := context.Background()
	if _, err := reg.Create(Project{ProjectID: "demo-local"}); err != nil {
		t.Fatal(err)
	}
	email, uid, keyID := seedOwnerIDAccount(t, reg, "demo-local")
	if got := reg.OwnerIDAccounts(); len(got) != 1 || got[0] != email {
		t.Fatalf("OwnerIDAccounts = %v, want [%s]", got, email)
	}
	if got, err := c.GetServiceAccount(ctx, &adminpb.GetServiceAccountRequest{Name: "projects/-/serviceAccounts/" + email}); err != nil || got.GetEmail() != email {
		t.Errorf("GetServiceAccount = %v, %v; want it readable so it can be deleted", got, err)
	}
	for _, name := range []string{email, uid, "projects/-/serviceAccounts/" + email} {
		if a, ok := reg.ServiceAccountByName(name); ok {
			t.Errorf("ServiceAccountByName(%s) = %+v, want not found", name, a)
		}
		if _, _, err := reg.ServiceAccountSigner(name); err == nil {
			t.Errorf("ServiceAccountSigner(%s) signs", name)
		}
	}
	if certs, ok := reg.ServiceAccountPublicCerts(email); ok {
		t.Errorf("ServiceAccountPublicCerts = %d certs, want none", len(certs))
	}
	if _, kEmail, known, usable := reg.ServiceAccountKeyState(keyID, time.Now()); !known || usable {
		t.Errorf("ServiceAccountKeyState(%s) = %s known=%v usable=%v, want known and unusable", keyID, kEmail, known, usable)
	}
	if err := c.DeleteServiceAccount(ctx, &adminpb.DeleteServiceAccountRequest{Name: "projects/-/serviceAccounts/" + email}); err != nil {
		t.Fatalf("DeleteServiceAccount = %v", err)
	}
	if got := reg.OwnerIDAccounts(); len(got) != 0 {
		t.Errorf("OwnerIDAccounts after delete = %v", got)
	}
	_, err := c.UndeleteServiceAccount(ctx, &adminpb.UndeleteServiceAccountRequest{Name: "projects/-/serviceAccounts/" + uid})
	if status.Code(err) != codes.AlreadyExists {
		t.Errorf("UndeleteServiceAccount = %v, want ALREADY_EXISTS", err)
	}
}
