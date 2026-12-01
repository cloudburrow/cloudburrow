package awsprov

import (
	"encoding/json"
	"sort"
	"strings"

	"github.com/cloudburrow/cloudburrow/internal/byoc"
)

// PolicyName is the name the shipped IAM policy suggests.
const PolicyName = "CloudBurrowCompute"

// checkPermissions are the actions CheckPermissions itself calls, so it
// can say in advance what is missing, beside iam:GetRole (in permissions:
// an IAM Identity Center role's policies are the role's). Without them the check says it could not run, and a missing
// permission is named when a step needs it.
var checkPermissions = []byoc.Permission{
	{Action: "iam:SimulatePrincipalPolicy", Why: "check in advance, before anything is made, that every permission here is granted"},
}

// Resources the Session Manager role statements are limited to: the role
// and instance profile CloudBurrow makes are named cloudburrow-<name>-ssm
// (roleName), with no path.
const (
	roleResource    = "arn:aws:iam::*:role/cloudburrow-*-ssm"
	profileResource = "arn:aws:iam::*:instance-profile/cloudburrow-*-ssm"
)

// roleActions are the IAM actions on CloudBurrow's own Session Manager
// role and instance profile, limited to those resources.
var roleActions = map[string]bool{
	"iam:CreateRole": true, "iam:TagRole": true, "iam:DeleteRole": true,
	"iam:CreateInstanceProfile": true, "iam:TagInstanceProfile": true, "iam:GetInstanceProfile": true,
	"iam:AddRoleToInstanceProfile": true, "iam:RemoveRoleFromInstanceProfile": true, "iam:DeleteInstanceProfile": true,
}

// policyActions are the actions the role is given only for AWS's
// AmazonSSMManagedInstanceCore managed policy.
var policyActions = map[string]bool{"iam:AttachRolePolicy": true, "iam:DetachRolePolicy": true}

type statement struct {
	Sid       string         `json:"Sid"`
	Effect    string         `json:"Effect"`
	Action    []string       `json:"Action"`
	Resource  any            `json:"Resource"`
	Condition map[string]any `json:"Condition,omitempty"`
}

// PolicyDocument is the least-privilege IAM policy: every action in
// Permissions, with the IAM ones limited to CloudBurrow's own Session
// Manager role and instance profile, iam:PassRole to EC2 only, and the
// managed policy attached limited to AmazonSSMManagedInstanceCore.
func PolicyDocument() []byte {
	var compute, roles, managed []string
	for _, p := range permissions {
		switch {
		case roleActions[p.Action]:
			roles = append(roles, p.Action)
		case policyActions[p.Action]:
			managed = append(managed, p.Action)
		case p.Action == "iam:PassRole", p.Action == "iam:GetRole":
		case strings.HasPrefix(p.Action, "iam:"):
			// A new IAM action must be placed in a statement on purpose.
			panic("awsprov: IAM action " + p.Action + " has no statement in PolicyDocument")
		default:
			compute = append(compute, p.Action)
		}
	}
	check := []string{"iam:GetRole"}
	for _, p := range checkPermissions {
		check = append(check, p.Action)
	}
	for _, s := range [][]string{compute, roles, managed, check} {
		sort.Strings(s)
	}
	doc := struct {
		Version   string      `json:"Version"`
		Statement []statement `json:"Statement"`
	}{Version: "2012-10-17", Statement: []statement{
		{Sid: "CloudBurrowComputeVM", Effect: "Allow", Action: compute, Resource: "*"},
		{Sid: "CloudBurrowSessionManagerRole", Effect: "Allow", Action: roles, Resource: []string{roleResource, profileResource}},
		{Sid: "CloudBurrowSessionManagerPolicy", Effect: "Allow", Action: managed, Resource: roleResource,
			Condition: map[string]any{"ArnEquals": map[string]string{"iam:PolicyARN": ssmCorePolicy}}},
		{Sid: "CloudBurrowPassRoleToEC2", Effect: "Allow", Action: []string{"iam:PassRole"}, Resource: roleResource,
			Condition: map[string]any{"StringEquals": map[string]string{"iam:PassedToService": "ec2.amazonaws.com"}}},
		{Sid: "CloudBurrowPermissionCheck", Effect: "Allow", Action: check, Resource: "*"},
	}}
	b, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		panic(err)
	}
	return append(b, '\n')
}

// Policy implements byoc.PolicyDriver.
func (d *Driver) Policy(account string) (byoc.Policy, error) {
	where := "the IAM Identity Center permission set you sign in with (IAM Identity Center > Permission sets > the set > Inline policy), " +
		"or the IAM user whose access key you use (IAM > Users > the user > Add permissions > Create inline policy)"
	return byoc.Policy{
		Cloud: byoc.AWS, Kind: "IAM policy", Name: PolicyName, Filename: "cloudburrow-aws-policy.json",
		Document: PolicyDocument(), Permissions: Permissions(), Scope: account,
		Steps: []string{
			"Sign in to the AWS console as an administrator" + map[bool]string{true: " of account " + account, false: ""}[account != ""] + ".",
			"Give this policy to " + where + ": on its JSON tab, replace the text with this document, then save it as " + PolicyName + ".",
			"In CloudBurrow, open Create VM again: the permission check then says every permission is granted.",
		},
	}, nil
}
