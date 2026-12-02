package azureprov

import (
	"encoding/json"
	"sort"

	"github.com/cloudburrow/cloudburrow/internal/byoc"
)

// RoleName is the shipped custom role's name.
const RoleName = "CloudBurrow compute"

// checkNeed is what CheckPermissions itself calls: Permissions - List.
var checkNeed = []byoc.Permission{
	{Action: "Microsoft.Authorization/permissions/read", Why: "to check in advance, before anything is made, that every permission here is granted"},
}

// Permissions is every action the shipped custom role grants, with why.
func Permissions() []byoc.Permission {
	return append(append([]byoc.Permission(nil), need...), checkNeed...)
}

// RoleDefinition is the least-privilege custom role, in the form the Azure
// portal's JSON tab (Access control (IAM) > Add > Add custom role > JSON)
// and the REST API take: every action in Permissions, assignable at the
// subscription only. subscription "" leaves a placeholder to fill in.
func RoleDefinition(subscription string) []byte {
	if subscription == "" {
		subscription = "SUBSCRIPTION_ID"
	}
	var actions []string
	for _, p := range Permissions() {
		actions = append(actions, p.Action)
	}
	sort.Strings(actions)
	type permissionBlock struct {
		Actions        []string `json:"actions"`
		NotActions     []string `json:"notActions"`
		DataActions    []string `json:"dataActions"`
		NotDataActions []string `json:"notDataActions"`
	}
	doc := map[string]any{"properties": map[string]any{
		"roleName": RoleName,
		"description": "What CloudBurrow needs to create, resize, start, stop and delete the VMs that run its instances' compute, " +
			"each in a resource group of its own tagged cloudburrow-instance, and nothing else.",
		"assignableScopes": []string{"/subscriptions/" + subscription},
		"permissions":      []permissionBlock{{Actions: actions, NotActions: []string{}, DataActions: []string{}, NotDataActions: []string{}}},
	}}
	b, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		panic(err)
	}
	return append(b, '\n')
}

// Policy implements byoc.PolicyDriver.
func (d *Driver) Policy(subscription string) (byoc.Policy, error) {
	sub := "the subscription"
	if subscription != "" {
		sub = "subscription " + subscription
	}
	return byoc.Policy{
		Cloud: byoc.Azure, Kind: "Azure custom role", Name: RoleName, Filename: "cloudburrow-azure-role.json",
		Document: RoleDefinition(subscription), Permissions: Permissions(), Scope: subscription,
		Steps: []string{
			"Sign in to the Azure portal as an Owner or User Access Administrator of " + sub + ".",
			"Open " + sub + " > Access control (IAM) > Add > Add custom role, choose Start from JSON, and load this file" +
				map[bool]string{true: "", false: " (first replace SUBSCRIPTION_ID with the subscription's ID)"}[subscription != ""] + "; then Review + create.",
			"Back on Access control (IAM), Add > Add role assignment: the role " + RoleName + ", to the account that signs in to CloudBurrow.",
			"In CloudBurrow, open Create VM again: the permission check then says every permission is granted.",
		},
	}, nil
}
