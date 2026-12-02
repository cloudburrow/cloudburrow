package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cloudburrow/cloudburrow/internal/byoc/awsprov"
	"github.com/cloudburrow/cloudburrow/internal/byoc/azureprov"
	"github.com/cloudburrow/cloudburrow/internal/byoc/azureprov/azurefake"
)

// TestCloudCLIPolicy (#2209): `cloudburrow cloud policy` prints the
// least-privilege grant an administrator applies: the document, each
// action with why, and the steps; for Azure, scoped to a connection's or
// --subscription's subscription; --out writes the document alone.
func TestCloudCLIPolicy(t *testing.T) {
	newCloudFixture(t)
	out, err := cloudRun(t, "policy", "aws")
	if err != nil {
		t.Fatalf("policy aws: %v\n%s", err, out)
	}
	if !strings.Contains(out, string(awsprov.PolicyDocument())) || !strings.Contains(out, "ec2:RunInstances") ||
		!strings.Contains(out, "create the VM and its disk") || !strings.Contains(out, "How to apply it:") ||
		!strings.Contains(out, "Permission sets") {
		t.Errorf("policy aws printed:\n%s", out)
	}
	out, err = cloudRun(t, "policy", "azure", "--subscription", "00000000-1111-2222-3333-444444444444")
	if err != nil || !strings.Contains(out, string(azureprov.RoleDefinition("00000000-1111-2222-3333-444444444444"))) ||
		!strings.Contains(out, "Microsoft.Network/networkInterfaces/join/action") || !strings.Contains(out, "Add custom role") {
		t.Errorf("policy azure --subscription: %v\n%s", err, out)
	}
	// After connecting, the connection's subscription.
	if out, err := cloudRun(t, "connect", "azure", "--subscription", azurefake.Subscription); err != nil {
		t.Fatalf("connect: %v\n%s", err, out)
	}
	file := filepath.Join(t.TempDir(), "role.json")
	out, err = cloudRun(t, "policy", "--connection", "azure-"+azurefake.Subscription, "--out", file)
	if err != nil || !strings.Contains(out, "Wrote the Azure custom role") {
		t.Fatalf("policy --connection --out: %v\n%s", err, out)
	}
	b, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	var role struct {
		Properties struct {
			AssignableScopes []string `json:"assignableScopes"`
		} `json:"properties"`
	}
	if err := json.Unmarshal(b, &role); err != nil || len(role.Properties.AssignableScopes) != 1 ||
		role.Properties.AssignableScopes[0] != "/subscriptions/"+azurefake.Subscription {
		t.Errorf("the file: %v\n%s", err, b)
	}
	for _, bad := range [][]string{{"policy"}, {"policy", "gcp"}, {"policy", "aws", "--subscription", "x"},
		{"policy", "--connection", "azure-" + azurefake.Subscription, "--subscription", "x"}, {"policy", "--connection", "aws-nope"}} {
		if out, err := cloudRun(t, bad...); err == nil {
			t.Errorf("%v succeeded:\n%s", bad, out)
		}
	}
}
