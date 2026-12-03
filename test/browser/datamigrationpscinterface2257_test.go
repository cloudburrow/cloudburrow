//go:build browser

package browser

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"testing"
	"time"
)

// TestDataMigrationPSCInterfaceThroughThePage (#2257 round 6), in the sql
// shard:
//   - Private Service Connect's Network attachments tab: Create network
//     attachment on the default network's us-central1 subnet, with Accept
//     connections for selected projects; the attachment is listed;
//   - Database Migration Service's Create configuration, Connectivity
//     method PSC interfaces, offers the attachment and creates the
//     configuration, listed as PSC interfaces;
//   - the attachment's page then shows the producer project among its
//     Accepted projects, and its Connected projects tab lists that
//     project's connection, Accepted, with its address;
//   - each screen passes the accessibility audit.
func TestDataMigrationPSCInterfaceThroughThePage(t *testing.T) {
	needService(t, "datamigration")
	needService(t, "netservices-psc-attachments")
	project := uniqueProject(t)
	n := time.Now().UnixNano() % 1e6
	attName, cfgID := fmt.Sprintf("br-att-%d", n), fmt.Sprintf("br-psc-%d", n)
	link := "projects/" + project + "/regions/us-central1/networkAttachments/" + attName
	cfg := "projects/" + project + "/locations/us-central1/privateConnections/" + cfgID
	t.Cleanup(func() {
		b, _ := json.Marshal(map[string]any{"Path": []string{cfg}, "Action": "delete", "Values": map[string]string{}})
		consoleDo(t, http.MethodPost, "/api/actions/datamigration-private?project="+url.QueryEscape(project), string(b))
		b, _ = json.Marshal(map[string]any{"Path": []string{"us-central1", attName}, "Action": "delete", "Values": map[string]string{}})
		consoleDo(t, http.MethodPost, "/api/actions/netservices-psc-attachments?project="+url.QueryEscape(project), string(b))
	})
	attachments := "/net-services/psc/list/networkAttachments"
	t.Run("WCAG network attachments", func(t *testing.T) {
		auditScreens(t, listAndCreate("Network attachments", attachments, project))
	})
	p := open(t)
	p.navigate(attachments + "/create?project=" + url.QueryEscape(project))
	p.waitFor(`[...document.querySelectorAll("#f-subnetwork option")].some((o) => o.value === "default/us-central1/default")`)
	manual := `(() => { const r = [...document.querySelectorAll('#view input[type=radio][name="f-connectionPreference-choice"]')].find((r) => r.value === "ACCEPT_MANUAL");
		if (!r) return false; r.click(); const f = document.querySelector("#f-accepted"); return !!f && f.getClientRects().length > 0; })()`
	p.waitFor(manual)
	p.submitForm(map[string]string{"name": attName, "subnetwork": "default/us-central1/default", "accepted": "partner-project"}, "name")
	p.waitForWithin(listedRow(attachments, attName), time.Minute)
	p.waitFor(fmt.Sprintf(`[...document.querySelectorAll("#view tbody tr")].some((r) => r.textContent.includes(%q) && r.textContent.includes("Accept connections for selected projects"))`, attName))

	// Database Migration Service's Create configuration, PSC interfaces.
	create := "/dbmigrate/private-connections/create?project=" + url.QueryEscape(project)
	choosePSC := fmt.Sprintf(`(() => { const r = [...document.querySelectorAll('#view input[type=radio][name="f-method-choice"]')].find((r) => r.value === "psc");
		if (!r) return false; r.click(); const f = document.querySelector("#f-networkAttachment"); if (!f || f.getClientRects().length === 0) return false;
		const v = document.querySelector("#f-vpc"); return (!v || v.getClientRects().length === 0) && [...f.options].some((o) => o.value === %q); })()`, link)
	t.Run("WCAG create configuration", func(t *testing.T) {
		auditScreens(t, []a11yPage{{"Create configuration, PSC interfaces", create, settled + ` && document.querySelector("#f-id") !== null`, choosePSC}})
	})
	p.navigate(create)
	p.waitFor(choosePSC)
	p.submitForm(map[string]string{"id": cfgID, "displayName": "Browser PSC", "networkAttachment": link}, "id")
	p.waitForWithin(listedRow("/dbmigrate/private-connections", cfgID), time.Minute)
	p.waitFor(fmt.Sprintf(`[...document.querySelectorAll("#view tbody tr")].some((r) => r.textContent.includes(%q) && r.textContent.includes("PSC interfaces"))`, cfgID))

	// The attachment's page lists the tenant project's connection.
	detail := attachments + "/us-central1/" + attName
	p.navigate(detail + "?project=" + url.QueryEscape(project))
	p.waitFor(`(() => { const v = document.querySelector("#view"); return !!v && v.textContent.includes("Accepted projects") && v.textContent.includes("dms-tp-"); })()`)
	p.waitForWithin(`(() => { const t = [...document.querySelectorAll("#view [role=tab]")].find((t) => t.textContent.trim() === "Connected projects");
		if (!t) return false; if (t.getAttribute("aria-selected") !== "true") t.click();
		return [...document.querySelectorAll("#view tbody tr")].some((r) => r.textContent.includes("dms-tp-") && r.textContent.includes("Accepted") && r.textContent.includes("10.128.0.")); })()`, time.Minute)
	t.Run("WCAG attachment page", func(t *testing.T) {
		auditScreens(t, []a11yPage{screen("Network attachment details", detail, project)})
	})
}
