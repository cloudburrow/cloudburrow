package awsprov_test

import (
	"encoding/json"
	"errors"
	"path"
	"strings"
	"testing"

	"github.com/cloudburrow/cloudburrow/internal/byoc"
	"github.com/cloudburrow/cloudburrow/internal/byoc/awsprov"
	"github.com/cloudburrow/cloudburrow/internal/byoc/awsprov/awsfake"
)

type policyDoc struct {
	Version   string `json:"Version"`
	Statement []struct {
		Sid       string                       `json:"Sid"`
		Effect    string                       `json:"Effect"`
		Action    []string                     `json:"Action"`
		Resource  json.RawMessage              `json:"Resource"`
		Condition map[string]map[string]string `json:"Condition"`
	} `json:"Statement"`
}

func parsePolicy(t *testing.T) policyDoc {
	t.Helper()
	var d policyDoc
	dec := json.NewDecoder(strings.NewReader(string(awsprov.PolicyDocument())))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&d); err != nil {
		t.Fatalf("the policy is not an IAM policy document: %v", err)
	}
	return d
}

func (d policyDoc) actions() []string {
	var out []string
	for _, s := range d.Statement {
		out = append(out, s.Action...)
	}
	return out
}

func resources(t *testing.T, raw json.RawMessage) []string {
	t.Helper()
	var one string
	if json.Unmarshal(raw, &one) == nil {
		return []string{one}
	}
	var many []string
	if err := json.Unmarshal(raw, &many); err != nil {
		t.Fatalf("Resource %s", raw)
	}
	return many
}

// TestPolicyDocumentIsTheChecksList: the shipped policy grants exactly the
// actions Permissions lists (the permission check's own included), each
// once, Allow only, with no wildcard action, and limits the IAM actions to
// CloudBurrow's own role and instance profile, iam:PassRole to EC2, and the
// managed policy to AmazonSSMManagedInstanceCore.
func TestPolicyDocumentIsTheChecksList(t *testing.T) {
	d := parsePolicy(t)
	if d.Version != "2012-10-17" {
		t.Errorf("Version %q", d.Version)
	}
	got := map[string]bool{}
	for _, a := range d.actions() {
		if strings.Contains(a, "*") {
			t.Errorf("wildcard action %s", a)
		}
		if got[a] {
			t.Errorf("%s twice", a)
		}
		got[a] = true
	}
	for _, q := range awsprov.Permissions() {
		if !got[q.Action] {
			t.Errorf("%s is not in the policy", q.Action)
		}
		if q.Why == "" {
			t.Errorf("%s has no why", q.Action)
		}
		delete(got, q.Action)
	}
	for a := range got {
		t.Errorf("the policy grants %s, which Permissions does not list", a)
	}
	for _, s := range d.Statement {
		if s.Effect != "Allow" || s.Sid == "" || len(s.Action) == 0 {
			t.Errorf("statement %+v", s)
		}
		res := resources(t, s.Resource)
		for _, a := range s.Action {
			if !strings.HasPrefix(a, "iam:") || a == "iam:GetRole" || a == "iam:SimulatePrincipalPolicy" {
				continue
			}
			for _, r := range res {
				if !strings.HasPrefix(r, "arn:aws:iam::*:role/cloudburrow-") && !strings.HasPrefix(r, "arn:aws:iam::*:instance-profile/cloudburrow-") {
					t.Errorf("%s is granted on %s, not only CloudBurrow's own role", a, r)
				}
			}
		}
		switch s.Sid {
		case "CloudBurrowPassRoleToEC2":
			if s.Condition["StringEquals"]["iam:PassedToService"] != "ec2.amazonaws.com" {
				t.Errorf("PassRole condition %v", s.Condition)
			}
		case "CloudBurrowSessionManagerPolicy":
			if s.Condition["ArnEquals"]["iam:PolicyARN"] != awsfake.SSMCorePolicy {
				t.Errorf("AttachRolePolicy condition %v", s.Condition)
			}
		}
	}
}

// TestPolicyDocumentIsEnough runs every AWS call CloudBurrow makes as an
// identity whose only policy is the shipped one (awsfake.GrantOnly, with
// EC2's tag-on-create and iam:PassRole checks): the permission check finds
// nothing missing, and a Session Manager VM (its role, profile and tunnel)
// and an SSH VM (its firewall following the user's address and a
// VM-to-VM move's rule) are created, stopped, started, resized, listed and
// deleted with nothing refused; the role and profile made fall within the
// policy's IAM resources.
func TestPolicyDocumentIsEnough(t *testing.T) {
	f, d := fake(t)
	p := keyProvider(t, f, d)
	doc := parsePolicy(t)
	f.GrantOnly(doc.actions())
	f.SetSSMTarget(echoServer(t))
	c := ctx(t)
	step := func(what string, err error) {
		t.Helper()
		if err != nil {
			t.Fatalf("%s: %v (refused: %v)", what, err, f.Refused())
		}
	}
	rep, err := p.CheckPermissions(c, "us-east-1")
	step("CheckPermissions", err)
	if !rep.Checked || !rep.OK() {
		t.Fatalf("the check with the shipped policy: %+v", rep)
	}
	_, err = p.Connect(c)
	step("Connect", err)
	_, err = p.Regions(c)
	step("Regions", err)
	_, err = p.Sizes(c, "us-east-1")
	step("Sizes", err)

	sp := spec("least")
	sp.ConnectMode, sp.SourceCIDR = byoc.ConnectSSM, ""
	m, err := p.Create(c, sp, nil)
	step("Create (Session Manager)", err)
	var roleRes []string
	for _, s := range doc.Statement {
		if s.Sid == "CloudBurrowSessionManagerRole" {
			roleRes = resources(t, s.Resource)
		}
	}
	for _, r := range f.Live() {
		var arn string
		switch r.Kind {
		case "iam-role":
			arn = "arn:aws:iam::" + awsfake.DefaultAccount + ":role/" + strings.TrimPrefix(r.ID, "role:")
		case "instance-profile":
			arn = "arn:aws:iam::" + awsfake.DefaultAccount + ":instance-profile/" + strings.TrimPrefix(r.ID, "profile:")
		default:
			continue
		}
		ok := false
		for _, g := range roleRes {
			if matched, _ := path.Match(strings.ReplaceAll(g, "::*:", "::"+awsfake.DefaultAccount+":"), arn); matched {
				ok = true
			}
		}
		if !ok {
			t.Errorf("%s is outside the policy's role resources %v", arn, roleRes)
		}
	}
	tp := p.(byoc.Tunneler)
	tun, err := tp.OpenTunnel(c, m, 22, nil)
	step("OpenTunnel", err)
	_ = tun.Close()
	m, err = p.Stop(c, m)
	step("Stop", err)
	m, err = p.Start(c, m)
	step("Start", err)
	_, err = p.Resize(c, m, "m7i.4xlarge", nil)
	step("Resize", err)
	_, err = p.ListResources(c, "least", "us-east-1")
	step("ListResources", err)
	step("Delete (Session Manager)", p.Delete(c, "least", "us-east-1", nil))

	m, err = p.Create(c, spec("leastssh"), nil)
	step("Create (SSH)", err)
	m, err = p.UpdateSourceAddress(c, m, "198.51.100.77/32")
	step("UpdateSourceAddress", err)
	ma := p.(byoc.MoveAdmitter)
	step("AdmitMoveSource", ma.AdmitMoveSource(c, m, "192.0.2.50/32"))
	step("RevokeMoveSource", ma.RevokeMoveSource(c, m))
	step("Delete (SSH)", p.Delete(c, "leastssh", "us-east-1", nil))

	if r := f.Refused(); len(r) != 0 {
		t.Errorf("refused %v", r)
	}
	if left := f.Live(); len(left) != 0 {
		t.Errorf("left after Delete: %+v", left)
	}
}

// TestCheckNamesPassRole: a policy without iam:PassRole, which EC2 checks
// only when it launches the VM with its role, is caught by the permission
// check, and a create without it rolls back.
func TestCheckNamesPassRole(t *testing.T) {
	f, d := fake(t)
	p := keyProvider(t, f, d)
	var actions []string
	for _, a := range parsePolicy(t).actions() {
		if a != "iam:PassRole" {
			actions = append(actions, a)
		}
	}
	f.GrantOnly(actions)
	f.SetSSMTarget(echoServer(t))
	rep, err := p.CheckPermissions(ctx(t), "us-east-1")
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Missing) != 1 || rep.Missing[0].Action != "iam:PassRole" {
		t.Fatalf("missing = %+v", rep.Missing)
	}
	sp := spec("nopass")
	sp.ConnectMode, sp.SourceCIDR = byoc.ConnectSSM, ""
	_, err = p.Create(ctx(t), sp, nil)
	var pe *byoc.PermissionError
	if !errors.As(err, &pe) {
		t.Fatalf("Create without iam:PassRole = %v, want a permission error", err)
	}
	if left := f.Live(); len(left) != 0 {
		t.Errorf("left after the refused create: %+v", left)
	}
}

func TestDriverPolicy(t *testing.T) {
	_, d := fake(t)
	pol, err := d.Policy(awsfake.DefaultAccount)
	if err != nil {
		t.Fatal(err)
	}
	if pol.Cloud != byoc.AWS || pol.Filename != "cloudburrow-aws-policy.json" || pol.Name != awsprov.PolicyName ||
		len(pol.Steps) < 3 || !strings.Contains(pol.Steps[0], awsfake.DefaultAccount) ||
		string(pol.Document) != string(awsprov.PolicyDocument()) || len(pol.Permissions) != len(awsprov.Permissions()) {
		t.Errorf("policy = %+v", pol)
	}
}
