package azureprov_test

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/cloudburrow/cloudburrow/internal/byoc"
	"github.com/cloudburrow/cloudburrow/internal/byoc/azureprov"
	"github.com/cloudburrow/cloudburrow/internal/byoc/azureprov/azurefake"
)

type roleDoc struct {
	Properties struct {
		RoleName         string   `json:"roleName"`
		Description      string   `json:"description"`
		AssignableScopes []string `json:"assignableScopes"`
		Permissions      []struct {
			Actions        []string `json:"actions"`
			NotActions     []string `json:"notActions"`
			DataActions    []string `json:"dataActions"`
			NotDataActions []string `json:"notDataActions"`
		} `json:"permissions"`
	} `json:"properties"`
}

func parseRole(t *testing.T, b []byte) roleDoc {
	t.Helper()
	var d roleDoc
	dec := json.NewDecoder(strings.NewReader(string(b)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&d); err != nil {
		t.Fatalf("the role definition is not the portal's JSON form: %v\n%s", err, b)
	}
	return d
}

// TestRoleDefinitionIsTheChecksList: the shipped custom role grants
// exactly what the permission check asks for, plus Permissions - List,
// with no wildcard, assignable at the subscription only.
func TestRoleDefinitionIsTheChecksList(t *testing.T) {
	d := parseRole(t, azureprov.RoleDefinition(azurefake.Subscription))
	p := d.Properties
	if p.RoleName != azureprov.RoleName || p.Description == "" || len(p.Permissions) != 1 ||
		len(p.AssignableScopes) != 1 || p.AssignableScopes[0] != "/subscriptions/"+azurefake.Subscription {
		t.Fatalf("role = %+v", p)
	}
	got := map[string]bool{}
	for _, a := range p.Permissions[0].Actions {
		if strings.Contains(a, "*") {
			t.Errorf("wildcard action %s", a)
		}
		if got[a] {
			t.Errorf("%s twice", a)
		}
		got[a] = true
	}
	for _, q := range azureprov.Permissions() {
		if !got[q.Action] {
			t.Errorf("%s is not in the role", q.Action)
		}
		if q.Why == "" {
			t.Errorf("%s has no why", q.Action)
		}
		delete(got, q.Action)
	}
	for a := range got {
		t.Errorf("the role grants %s, which Permissions does not list", a)
	}
	if len(p.Permissions[0].NotActions) != 0 || len(p.Permissions[0].DataActions) != 0 {
		t.Errorf("permissions = %+v", p.Permissions[0])
	}
	if s := parseRole(t, azureprov.RoleDefinition("")).Properties.AssignableScopes; s[0] != "/subscriptions/SUBSCRIPTION_ID" {
		t.Errorf("no subscription: scopes %v", s)
	}
}

// TestRoleDefinitionIsEnough runs every Azure call CloudBurrow makes as a
// user whose only role is the shipped custom role (azurefake.GrantOnly, with
// Azure's linked access checks on the subnet, address, firewall and network
// interface a write refers to): the permission check finds nothing missing,
// and connect, regions, create (with auto-stop's role assignment), status,
// stop, start, resize, the firewall following the user's address, a
// VM-to-VM move's rule, the resource list and delete all succeed with
// nothing refused.
func TestRoleDefinitionIsEnough(t *testing.T) {
	f := fake(t)
	p := open(t, f)
	f.GrantOnly(parseRole(t, azureprov.RoleDefinition(azurefake.Subscription)).Properties.Permissions[0].Actions)
	c := ctx(t)
	step := func(what string, err error) {
		t.Helper()
		if err != nil {
			t.Fatalf("%s: %v (refused: %v)", what, err, f.Refused())
		}
	}
	rep, err := p.CheckPermissions(c, "eastus")
	step("CheckPermissions", err)
	if !rep.Checked || !rep.OK() {
		t.Fatalf("the check with the shipped role: %+v", rep)
	}
	_, err = p.Connect(c)
	step("Connect", err)
	_, err = p.Regions(c)
	step("Regions", err)
	_, err = p.Sizes(c, "eastus")
	step("Sizes", err)
	m, err := p.Create(c, spec("least"), nil)
	step("Create", err)
	if m.IDs["principal"] == "" || len(f.RoleAssignments()) != 1 {
		t.Errorf("auto-stop's role assignment was not made: %+v", f.RoleAssignments())
	}
	m, err = p.Status(c, m)
	step("Status", err)
	m, err = p.Stop(c, m)
	step("Stop", err)
	m, err = p.Start(c, m)
	step("Start", err)
	m, err = p.Resize(c, m, "Standard_D16s_v5", nil)
	step("Resize", err)
	m, err = p.UpdateSourceAddress(c, m, "198.51.100.77/32")
	step("UpdateSourceAddress", err)
	step("AdmitMoveSource", p.AdmitMoveSource(c, m, "192.0.2.50/32"))
	step("RevokeMoveSource", p.RevokeMoveSource(c, m))
	rs, err := p.ListResources(c, "least", "eastus")
	step("ListResources", err)
	if len(rs) == 0 {
		t.Error("ListResources found nothing")
	}
	step("Delete", p.Delete(c, "least", "eastus", nil))
	if r := f.Refused(); len(r) != 0 {
		t.Errorf("refused %v", r)
	}
	if ids := f.IDs(); len(ids) != 0 {
		t.Errorf("left after Delete: %v", ids)
	}
}

// TestCheckNamesALinkedAccessAction: a role without a join action Azure's
// linked access check needs is caught by the permission check, not first
// by a failed Create.
func TestCheckNamesALinkedAccessAction(t *testing.T) {
	f := fake(t)
	p := open(t, f)
	var actions []string
	for _, q := range azureprov.Permissions() {
		if q.Action != "Microsoft.Network/networkInterfaces/join/action" {
			actions = append(actions, q.Action)
		}
	}
	f.GrantOnly(actions)
	rep, err := p.CheckPermissions(ctx(t), "eastus")
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Missing) != 1 || rep.Missing[0].Action != "Microsoft.Network/networkInterfaces/join/action" {
		t.Fatalf("missing = %+v", rep.Missing)
	}
	_, err = p.Create(ctx(t), spec("nojoin"), nil)
	var pe *byoc.PermissionError
	if !errors.As(err, &pe) {
		t.Fatalf("Create without the join action = %v, want a permission error", err)
	}
	if ids := f.IDs(); len(ids) != 0 {
		t.Errorf("left after the refused create: %v", ids)
	}
}

// TestDriverPolicy: the console's and the CLI's document, for a chosen
// subscription and for none.
func TestDriverPolicy(t *testing.T) {
	d := azureprov.New(azureprov.Options{})
	pol, err := d.Policy(azurefake.Subscription)
	if err != nil {
		t.Fatal(err)
	}
	if pol.Cloud != byoc.Azure || pol.Filename != "cloudburrow-azure-role.json" || pol.Scope != azurefake.Subscription ||
		len(pol.Steps) < 3 || len(pol.Permissions) != len(azureprov.Permissions()) ||
		parseRole(t, pol.Document).Properties.AssignableScopes[0] != "/subscriptions/"+azurefake.Subscription {
		t.Errorf("policy = %+v", pol)
	}
	pol, _ = d.Policy("")
	if !strings.Contains(strings.Join(pol.Steps, " "), "SUBSCRIPTION_ID") {
		t.Errorf("steps without a subscription = %v", pol.Steps)
	}
}
