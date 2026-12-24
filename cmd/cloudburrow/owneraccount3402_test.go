package main

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/iam/admin/apiv1/adminpb"

	"github.com/cloudburrow/cloudburrow/internal/metadata"
	"github.com/cloudburrow/cloudburrow/internal/resource"
	"github.com/cloudburrow/cloudburrow/internal/service/resourcemanager"
	"github.com/cloudburrow/cloudburrow/internal/store"
)

// olderStateWithOwnerIDAccount is a registry holding a service account
// with the owner's ID in project, as a release before #3402 let a user
// create one: created under another ID, then its stored record given the
// owner's.
func olderStateWithOwnerIDAccount(t *testing.T, project string) *resourcemanager.Registry {
	t.Helper()
	st := store.NewMemory()
	reg := resourcemanager.New(st)
	if _, err := reg.Create(resourcemanager.Project{ProjectID: project}); err != nil {
		t.Fatal(err)
	}
	sa, err := reg.CreateServiceAccount(&adminpb.CreateServiceAccountRequest{Name: "projects/" + project, AccountId: "seeded-account"})
	if err != nil {
		t.Fatal(err)
	}
	key := "resourcemanager/serviceaccounts/" + project + "/" + sa.GetUniqueId()
	b, err := st.Get(key)
	if err != nil {
		t.Fatal(err)
	}
	var rec map[string]any
	if err := json.Unmarshal(b, &rec); err != nil {
		t.Fatal(err)
	}
	rec["accountId"] = resource.OwnerServiceAccountID
	b, _ = json.Marshal(rec)
	if err := st.Put(key, b); err != nil {
		t.Fatal(err)
	}
	return reg
}

// On up, older state's account with the owner's ID (#3402) is named in a
// warning, the earlier release's tokens for that email are revoked, and the
// account resolves for nothing: the IAM directory, Cloud Run's and
// Workbench's minting (mintRunToken), and IAM enforcement, which takes a
// token minted for the account's email as no one and the owner's own as
// the owner.
func TestUpRefusesOwnerRightsToAnOwnerIDAccountFromOlderState3402(t *testing.T) {
	dir := t.TempDir()
	creds, err := metadata.LoadOrCreate(dir, "demo-local", "")
	if err != nil {
		t.Fatal(err)
	}
	reg := olderStateWithOwnerIDAccount(t, "demo-local")
	creds.SetServiceAccounts(serviceAccountDirectory{reg: reg})
	if got, _, _ := strings.Cut(creds.Email, "@"); got != resource.OwnerServiceAccountID {
		t.Fatalf("the instance's account is %s", creds.Email)
	}

	var out bytes.Buffer
	accts := warnOwnerIDAccounts(&out, creds, reg)
	if len(accts) != 1 || accts[0] != creds.Email {
		t.Fatalf("warnOwnerIDAccounts = %v, want [%s]", accts, creds.Email)
	}
	if msg := out.String(); !strings.Contains(msg, "warning") || !strings.Contains(msg, creds.Email) || !strings.Contains(msg, "#3402") {
		t.Errorf("warning = %q", msg)
	}

	if a, ok := (serviceAccountDirectory{reg: reg}).Account(creds.Email); ok {
		t.Errorf("the directory resolves the colliding account: %+v", a)
	}
	if _, err := mintRunToken(creds, func() *resourcemanager.Registry { return reg }, "serviceAccount:"+creds.Email); err == nil {
		t.Error("mintRunToken minted for the colliding account")
	}
	if _, err := mintRunIDToken(creds, func() *resourcemanager.Registry { return reg }, creds.Email, map[string]any{"email": creds.Email}); err == nil {
		t.Error("mintRunIDToken minted for the colliding account")
	}
	for _, it := range creds.LiveTokens(time.Now()) {
		if strings.EqualFold(it.Email, creds.Email) {
			t.Errorf("a token was minted for the colliding account")
		}
	}

	notOwner := creds.MintAccessTokenFor(creds.Email, time.Hour)
	if c := tokenCaller(creds, notOwner); !c.Invalid || c.Owner {
		t.Errorf("tokenCaller(a token for the owner's email not minted as the owner's) = %+v, want invalid", c)
	}
	if c := tokenCaller(creds, creds.MintOwnerAccessToken(time.Hour)); !c.Owner || c.Email != creds.Email {
		t.Errorf("tokenCaller(the owner's token) = %+v, want the owner", c)
	}
}

// With no colliding account, up warns of nothing and revokes nothing.
func TestUpIsQuietWithoutOwnerIDAccounts3402(t *testing.T) {
	creds, err := metadata.LoadOrCreate(t.TempDir(), "demo-local", "")
	if err != nil {
		t.Fatal(err)
	}
	reg := resourcemanager.New(store.NewMemory())
	own := creds.MintOwnerAccessToken(time.Hour)
	var out bytes.Buffer
	if accts := warnOwnerIDAccounts(&out, creds, reg); len(accts) != 0 || out.Len() != 0 {
		t.Errorf("warnOwnerIDAccounts = %v %q", accts, out.String())
	}
	if !creds.TokenOwner(own, time.Now()) {
		t.Error("the owner's token was revoked")
	}
}
