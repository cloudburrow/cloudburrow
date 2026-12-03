//go:build browser

package browser

import (
	"fmt"
	"net/url"
	"strings"
	"testing"
	"time"

	sqladmin "google.golang.org/api/sqladmin/v1"
)

// TestCloudSQLPSCDNSAutomationFields2348 (#2348), in the sql shard:
// Connections' Private Service Connect offers Create a service connection
// policy automatically, Enable DNS automation and, with it, Enable the
// write endpoint; an instance's Networking Edit shows the instance's own
// settings checked and its Save keeps them; each screen passes the WCAG
// 2.1 AA audit.
func TestCloudSQLPSCDNSAutomationFields2348(t *testing.T) {
	needService(t, "cloudsql-instances")
	project := servedProject(t)
	q := "?project=" + url.QueryEscape(project)

	p := open(t)
	p.navigate("/cloudsql-instances/create" + q)
	p.waitFor(`document.querySelector("#f-privateIp") !== null`)
	p.eval(`document.querySelector("#f-privateIp").click()`, nil)
	p.eval(`document.querySelector('input[name="f-privateMethod-choice"][value="psc"]').click()`, nil)
	p.waitFor(`document.querySelector("#f-pscAutoDns").getClientRects().length > 0 && document.querySelector("#f-pscAutoConnectionPolicy").getClientRects().length > 0`)
	shown := func(id string) bool {
		var v bool
		p.eval(fmt.Sprintf(`document.querySelector("#f-%s").getClientRects().length > 0`, id), &v)
		return v
	}
	if shown("pscWriteEndpointDns") {
		t.Error("Enable the write endpoint is shown without DNS automation")
	}
	p.eval(`document.querySelector("#f-pscAutoDns").click()`, nil)
	p.waitFor(`document.querySelector("#f-pscWriteEndpointDns").getClientRects().length > 0`)
	var labels string
	p.eval(`[...document.querySelectorAll("#view label")].map((l) => l.textContent.trim()).join("|")`, &labels)
	for _, w := range []string{"Create a service connection policy automatically", "Enable DNS automation", "Enable the write endpoint"} {
		if !strings.Contains(labels, w) {
			t.Errorf("Connections lacks %q", w)
		}
	}

	// A PSC instance whose policy is made automatically: its Networking
	// Edit shows it checked, and Save keeps it.
	svc := sqlAdminSDK(t)
	name := fmt.Sprintf("browser-2348-%d", time.Now().UnixNano()%1e6)
	op, err := svc.Instances.Insert(project, &sqladmin.DatabaseInstance{Name: name, DatabaseVersion: "POSTGRES_17", RootPassword: "Root-pass1", Region: "us-central1",
		Settings: &sqladmin.Settings{Tier: "db-custom-1-3840", IpConfiguration: &sqladmin.IpConfiguration{Ipv4Enabled: false, ForceSendFields: []string{"Ipv4Enabled"},
			PscConfig: &sqladmin.PscConfig{PscEnabled: true, AllowedConsumerProjects: []string{project}, PscAutoConnectionPolicyEnabled: true}}}}).Do()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if d, err := svc.Instances.Delete(project, name).Do(); err == nil {
			waitSQL(t, svc, project, d, 5*time.Minute)
		}
	})
	waitSQL(t, svc, project, op, 10*time.Minute)
	page := "/cloudsql-instances/" + name + q
	p.navigate(page + "&tab=connections")
	p.clickText("#view [role=tab]", "Networking")
	p.clickText("#view .section-actions button", "Edit")
	p.waitFor(`document.querySelector(".modal.is-open #f-pscAutoConnectionPolicy") !== null`)
	var state struct{ Policy, DNS bool }
	p.eval(`(() => { const m = document.querySelector(".modal.is-open");
		return { Policy: m.querySelector("#f-pscAutoConnectionPolicy").checked, DNS: m.querySelector("#f-pscAutoDns").checked }; })()`, &state)
	if !state.Policy || state.DNS {
		t.Errorf("Networking's Edit shows %+v; want the policy checked, DNS automation not", state)
	}
	p.clickText(".modal.is-open button", "Save")
	// Changing private IP restarts the instance: typed to confirm.
	p.confirmByName(name)
	p.waitFor(`document.querySelector(".modal.is-open") === null`)
	eventually(t, "Save to keep the PSC settings", func() bool {
		in, err := svc.Instances.Get(project, name).Do()
		return err == nil && in.Settings.IpConfiguration != nil && in.Settings.IpConfiguration.PscConfig != nil &&
			in.Settings.IpConfiguration.PscConfig.PscEnabled && in.Settings.IpConfiguration.PscConfig.PscAutoConnectionPolicyEnabled &&
			len(in.Settings.IpConfiguration.PscConfig.AllowedConsumerProjects) == 1
	})

	auditScreens(t, []a11yPage{
		screen("create instance (PSC DNS automation)", "/cloudsql-instances/create", project),
		{"PSC instance connections", page + "&tab=connections", settled, ""},
	})
}
