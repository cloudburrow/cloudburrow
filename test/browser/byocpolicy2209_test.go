//go:build browser

package browser

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/chromedp/chromedp"
	"github.com/chromedp/chromedp/kb"

	"github.com/cloudburrow/cloudburrow/internal/byoc/awsprov"
	"github.com/cloudburrow/cloudburrow/internal/byoc/azureprov"
	"github.com/cloudburrow/cloudburrow/internal/byoc/azureprov/azurefake"
)

// TestByocPermissionsForTheAdministrator (#2209): the least-privilege grant
// CloudBurrow ships is reachable from the console. Each Connect card opens
// it (the IAM policy, the Azure custom role): how to apply it, the
// document to download or copy, and each action with why. When the Create
// wizard finds a permission missing, it offers the grant for that
// connection's subscription; with exactly the shipped role granted (the
// fake's GrantOnly), the wizard's check passes.
func TestByocPermissionsForTheAdministrator(t *testing.T) {
	b := openByoc(t)
	p := b.p
	b.signIn()

	type shown struct {
		Title, Doc, Download string
		Steps, Rows          int
	}
	read := func() shown {
		var s shown
		p.waitFor(`document.getElementById("compute-policy-permissions") !== null`)
		p.eval(`({ Title: document.getElementById("compute-policy-title").textContent,
			Doc: document.querySelector("#compute-policy-document pre").textContent,
			Download: document.getElementById("compute-policy-download").textContent,
			Steps: document.querySelectorAll("#compute-policy-steps li").length,
			Rows: document.querySelectorAll("#compute-policy-permissions tbody tr").length })`, &s)
		return s
	}

	p.run(chromedp.Click(chromedp.CSS(`#compute-aws-policy`)))
	s := read()
	if !strings.Contains(s.Title, "AWS") || s.Download != "Download cloudburrow-aws-policy.json" || s.Steps < 3 ||
		s.Rows != len(awsprov.Permissions()) || strings.TrimSpace(s.Doc) != strings.TrimSpace(string(awsprov.PolicyDocument())) {
		t.Fatalf("the AWS policy dialog: %+v", s)
	}
	t.Run("Keyboard", func(t *testing.T) {
		for _, f := range p.dialogFailures(true) {
			t.Error(f)
		}
		p.run(chromedp.KeyEvent(kb.Escape))
		p.waitFor(`document.querySelector(".modal.is-open") === null`)
		var back bool
		p.eval(`document.activeElement === document.getElementById("compute-aws-policy")`, &back)
		if !back {
			t.Error("Escape did not return focus to the button that opened the dialog")
		}
	})

	p.run(chromedp.Click(chromedp.CSS(`#compute-azure-policy`)))
	s = read()
	if !strings.Contains(s.Title, "Azure") || s.Rows != len(azureprov.Permissions()) || !strings.Contains(s.Doc, "/subscriptions/SUBSCRIPTION_ID") {
		t.Fatalf("the Azure role dialog: %+v", s)
	}
	t.Run("WCAG", func(t *testing.T) {
		// The dialog's fade-in over, so its colours are its own.
		p.waitFor(`document.querySelector(".modal.is-open") !== null && document.getAnimations().every((a) => a.playState !== "running")`)
		for _, u := range p.unnamedControls() {
			t.Errorf("the policy dialog: an unnamed %s", u)
		}
		for _, c := range p.contrastFailures() {
			t.Errorf("the policy dialog: %s", c)
		}
	})
	p.run(chromedp.Click(chromedp.CSS(`#compute-policy-close`)))
	p.waitFor(`document.querySelector(".modal.is-open") === null`)

	// A role without the network interface's join action: the wizard
	// names it and offers the role for this subscription.
	b.connectAzure()
	var role struct {
		Properties struct {
			Permissions []struct {
				Actions []string `json:"actions"`
			} `json:"permissions"`
		} `json:"properties"`
	}
	if err := json.Unmarshal(azureprov.RoleDefinition(azurefake.Subscription2), &role); err != nil {
		t.Fatal(err)
	}
	all := role.Properties.Permissions[0].Actions
	var short []string
	for _, a := range all {
		if a != "Microsoft.Network/networkInterfaces/join/action" {
			short = append(short, a)
		}
	}
	b.az.GrantOnly(short)
	p.navigate("/settings/compute/create")
	p.waitFor(`document.getElementById("compute-permissions-missing") !== null && document.getElementById("compute-permissions-policy") !== null`)
	var missing string
	p.eval(`document.getElementById("compute-permissions-missing").textContent`, &missing)
	if !strings.Contains(missing, "Microsoft.Network/networkInterfaces/join/action") || !strings.Contains(missing, "custom role") {
		t.Fatalf("the missing permission reads %q", missing)
	}
	p.run(chromedp.Click(chromedp.CSS(`#compute-permissions-policy`)))
	s = read()
	if !strings.Contains(s.Doc, "/subscriptions/"+azurefake.Subscription2) {
		t.Fatalf("the connection's role is not for its subscription: %+v", s)
	}
	var scope string
	p.eval(`document.getElementById("compute-policy").textContent`, &scope)
	if !strings.Contains(scope, "subscription "+azurefake.Subscription2) {
		t.Errorf("the dialog does not name the subscription: %q", scope)
	}
	p.run(chromedp.Click(chromedp.CSS(`#compute-policy-close`)))

	// The role applied as shipped: the check finds nothing missing.
	b.az.GrantOnly(all)
	p.navigate("/settings/compute")
	p.navigate("/settings/compute/create")
	p.waitFor(`document.getElementById("compute-permissions-ok") !== null`)
}
