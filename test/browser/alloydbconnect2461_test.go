//go:build browser

package browser

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/chromedp/chromedp"
)

// AlloyDB's Create cluster on an instance that serves Compute Engine
// (#2461): the cluster's network needs private services access, or AlloyDB
// refuses it with NETWORK_NOT_PEERED (#2455), and Google's create page has
// Set up connection for a network that has none. A test's project is new,
// so its default network has none until the first cluster's Set up
// connection allocates the range.

// alloyDBSubmitCluster fills Create cluster with values and submits it,
// taking Set up connection first where the page shows it, with its
// automatically allocated range, as someone creating the cluster on
// Google must.
func alloyDBSubmitCluster(p *tab, values map[string]string) {
	p.t.Helper()
	p.waitFor(`document.getElementById("f-clusterId") !== null && document.getElementById("f-network") !== null`)
	for id, v := range values {
		p.setField("#f-"+id, v)
	}
	alloyDBSetUpConnection(p)
	p.submitForm(nil, "clusterId")
}

// alloyDBSetUpConnection takes Create cluster's Set up connection, ending
// in Create connection, when the chosen network has no private services
// access (the button is drawn only then); it reports whether it did.
// Without Compute Engine there is no such button.
func alloyDBSetUpConnection(p *tab) bool {
	p.t.Helper()
	const btn = "#panel-set-up-connection"
	var shown bool
	p.eval(fmt.Sprintf(`(() => { const b = document.querySelector(%q); return !!b && b.getClientRects().length > 0; })()`, btn), &shown)
	if !shown {
		return false
	}
	// Clicked in the page: on a multi-step form (Advanced encryption
	// options open) the button sits in a step above the one showing.
	p.eval(fmt.Sprintf(`(() => { const b = document.querySelector(%q); b.scrollIntoView({ block: "center" }); b.click(); return true; })()`, btn), nil)
	p.waitFor(`(() => { const m = document.querySelector(".modal.is-open"); return !!m && !!m.querySelector("h2") &&
		m.querySelector("h2").textContent === "Set up connection"; })()`)
	p.clickText(".modal.is-open button", "Create connection")
	p.waitFor(`document.querySelector(".modal.is-open") === null`)
	return true
}

// psaRangesAndPeering are the names of network's internal addresses (the
// private services access ranges among them) in project, through the
// console API, and whether VPC network peering lists network's active
// Service Networking peering (servicenetworking-googleapis-com, #2466).
func psaRangesAndPeering(t *testing.T, project, netName string) (map[string]string, bool) {
	t.Helper()
	q := "?project=" + url.QueryEscape(project)
	code, body := consoleDo(t, http.MethodGet, "/api/resources/vpc-addresses-internal"+q, "")
	var l struct {
		Items []struct {
			Name   string
			Fields map[string]string
		}
	}
	if err := json.Unmarshal([]byte(body), &l); code != http.StatusOK || err != nil {
		t.Fatalf("list the internal addresses = %d %v: %s", code, err, body)
	}
	out := map[string]string{}
	for _, it := range l.Items {
		out[it.Name] = fmt.Sprint(it.Fields)
	}
	// VPC network peering lists it, as Google's does.
	code, body = consoleDo(t, http.MethodGet, "/api/resources/vpc-peering"+q, "")
	var pl struct {
		Items []struct {
			Name   string
			Fields map[string]string
		}
	}
	if err := json.Unmarshal([]byte(body), &pl); code != http.StatusOK || err != nil {
		t.Fatalf("list the peerings = %d %v: %s", code, err, body)
	}
	peered := false
	for _, it := range pl.Items {
		if it.Name == "servicenetworking-googleapis-com" && it.Fields["Your VPC network"] == netName && it.Fields["Status"] == "Active" {
			peered = true
		}
	}
	return out, peered
}

// TestAlloyDBSetUpConnectionThroughThePage2461, in the sql shard: on a VPC
// network with no private services access, Create cluster shows Set up
// connection and will not create until it is taken; Create connection with
// a named range (Select one or more existing IP ranges or create a new
// one) allocates that VPC_PEERING range on the network and creates Service
// Networking's connection there and then (#2466), as Google's does, before
// the cluster is created; the cluster is on the network, and Show
// allocated IP range option then lists the range for the next cluster.
func TestAlloyDBSetUpConnectionThroughThePage2461(t *testing.T) {
	needService(t, "alloydb")
	needService(t, "vpc-networks")
	project := uniqueProject(t)
	q := "?project=" + url.QueryEscape(project)
	netName := fmt.Sprintf("psa-%d", uniqueSuffix()%1e6)
	if code, body := consoleDo(t, http.MethodPost, "/api/resources/vpc-networks"+q,
		fmt.Sprintf(`{"name":%q,"subnetName":%q,"subnetRegion":"us-central1","subnetRange":"10.70.0.0/24"}`, netName, netName+"-sub")); code != http.StatusOK {
		t.Fatalf("create the network through the console API = %d: %s", code, body)
	}
	network := "projects/" + project + "/global/networks/" + netName
	cluster := "projects/" + project + "/locations/us-central1/clusters/psa-cl"
	t.Cleanup(func() {
		b, _ := json.Marshal(map[string]any{"Path": []string{cluster}, "Action": "delete", "Values": map[string]string{"force": "true"}})
		consoleDo(t, http.MethodPost, "/api/actions/alloydb"+q, string(b))
	})

	p := open(t)
	p.navigate("/alloydb/clusters/create" + q)
	p.waitFor(`document.getElementById("f-clusterId") !== null && document.querySelector("select#f-network") !== null`)
	for id, v := range map[string]string{"clusterId": "psa-cl", "password": "burrow-pw", "instanceId": "primary", "network": network} {
		p.setField("#f-"+id, v)
	}
	// The connection is required: the note stands beside Set up connection,
	// and Create cluster opens it instead of creating.
	p.waitFor(`(() => { const b = document.querySelector("#panel-set-up-connection"); return !!b && b.getClientRects().length > 0; })()`)
	var note string
	p.eval(`document.getElementById("panel-set-up-connection-note").textContent`, &note)
	if !strings.Contains(note, "Private service connection required") {
		t.Errorf("the note beside Set up connection reads %q", note)
	}
	p.eval(`(() => { document.querySelectorAll("[data-cb-click]").forEach((n) => n.removeAttribute("data-cb-click"));
		document.querySelector("#f-clusterId").form.querySelector('button[type="submit"]').setAttribute("data-cb-click", ""); return true; })()`, nil)
	p.run(chromedp.Click(chromedp.CSS(`[data-cb-click]`)))
	p.waitFor(`(() => { const m = document.querySelector(".modal.is-open h2"); return !!m && m.textContent === "Set up connection"; })()`)
	var labels []string
	p.eval(`[...document.querySelectorAll(".modal.is-open label, .modal.is-open legend, .modal.is-open button")].map((n) => n.textContent.trim())`, &labels)
	for _, want := range []string{"Allocate an IP range", "Use an automatically allocated IP range in your network",
		"Select one or more existing IP ranges or create a new one", "Cancel", "Create connection"} {
		if !strings.Contains(strings.Join(labels, "|"), want) {
			t.Errorf("Set up connection has no %q: %v", want, labels)
		}
	}
	p.run(chromedp.Click(chromedp.CSS(`.modal.is-open input[type="radio"][value="custom"]`)))
	p.setField(".modal.is-open #f-psaRangeName", "psa-cl-range")
	p.setField(".modal.is-open #f-psaRange", "10.90.0.0/20")
	p.clickText(".modal.is-open button", "Create connection")
	p.waitFor(`document.querySelector(".modal.is-open") === null`)
	p.eval(`document.getElementById("panel-set-up-connection-note").textContent`, &note)
	if want := "Private service connection for network " + netName + " has been successfully created"; note != want {
		t.Errorf("after Create connection the note reads %q, want %q", note, want)
	}
	// Made at Create connection, before Create cluster: the range is the
	// network's, VPC_PEERING, 10.90.0.0/20, and the network is peered with
	// Service Networking.
	ranges, peered := psaRangesAndPeering(t, project, netName)
	if f, ok := ranges["psa-cl-range"]; !ok || !strings.Contains(f, "10.90.0.0") || !strings.Contains(f, netName) {
		t.Errorf("after Create connection the internal addresses are %v", ranges)
	}
	if !peered {
		t.Error("after Create connection the network has no servicenetworking-googleapis-com peering")
	}
	p.submitForm(nil, "clusterId")
	p.waitForWithin(listedRow("/alloydb/clusters", "psa-cl"), 3*time.Minute)
	qc := url.Values{"project": {project}, "name": {cluster}}
	if code, body := consoleDo(t, http.MethodGet, "/api/detail/alloydb?"+qc.Encode(), ""); code != http.StatusOK || !strings.Contains(body, netName) {
		t.Errorf("the cluster reads %d: %s", code, body)
	}

	// The network now has the range: no Set up connection, and Show
	// allocated IP range option offers it.
	p.navigate("/alloydb/clusters/create" + q)
	p.waitFor(`document.querySelector("select#f-network") !== null`)
	p.setField("#f-network", network)
	p.waitFor(`(() => { const b = document.querySelector("#panel-show-allocated-ip-range-option"); return !!b && b.getClientRects().length > 0; })()`)
	var setup bool
	p.eval(`(() => { const b = document.querySelector("#panel-set-up-connection"); return !!b && b.getClientRects().length > 0; })()`, &setup)
	if setup {
		t.Error("Set up connection is still drawn for a network with private services access")
	}
	var offered []string
	p.eval(`[...document.querySelectorAll("#f-allocatedIpRange option")].map((o) => o.value)`, &offered)
	if !strings.Contains(strings.Join(offered, ","), "psa-cl-range") {
		t.Errorf("Allocated IP range offers %v, want psa-cl-range", offered)
	}
	auditScreens(t, []a11yPage{screen("create cluster", "/alloydb/clusters/create", project)})
}

// TestDataMigrationAlloyDBSetUpConnectionThroughThePage2466, in the sql
// shard: Database Migration Service's AlloyDB destination profile has
// Create cluster's Network, one of the project's VPC networks, and its Set
// up connection on a network with no private services access, shown for
// the AlloyDB destination only; Create profile opens it until it is taken,
// and Create connection with the automatically allocated range allocates
// google-managed-services-NETWORK and peers the network with Service
// Networking there and then. The form meets WCAG 2.1 AA.
func TestDataMigrationAlloyDBSetUpConnectionThroughThePage2466(t *testing.T) {
	needService(t, "alloydb")
	needService(t, "datamigration")
	needService(t, "vpc-networks")
	project := uniqueProject(t)
	q := "?project=" + url.QueryEscape(project)
	netName := fmt.Sprintf("dms-%d", uniqueSuffix()%1e6)
	if code, body := consoleDo(t, http.MethodPost, "/api/resources/vpc-networks"+q,
		fmt.Sprintf(`{"name":%q,"subnetName":%q,"subnetRegion":"us-central1","subnetRange":"10.71.0.0/24"}`, netName, netName+"-sub")); code != http.StatusOK {
		t.Fatalf("create the network through the console API = %d: %s", code, body)
	}
	network := "projects/" + project + "/global/networks/" + netName
	shown := `(() => { const b = document.querySelector("#panel-set-up-connection"); return !!b && b.getClientRects().length > 0; })()`

	p := open(t)
	p.navigate("/dbmigrate/connection-profiles/create" + q)
	p.waitFor(`document.getElementById("f-kind") !== null && document.querySelector("select#f-network") !== null`)
	// A source profile has no Set up connection.
	p.setField("#f-kind", "postgresql")
	var on bool
	p.eval(shown, &on)
	if on {
		t.Error("Set up connection is drawn for a PostgreSQL source profile")
	}
	for id, v := range map[string]string{"kind": "alloydb", "profileId": "dms-psa", "adbPassword": "Adb-pass1", "primaryId": "primary", "network": network} {
		p.setField("#f-"+id, v)
	}
	p.waitFor(shown)
	var note string
	p.eval(`document.getElementById("panel-set-up-connection-note").textContent`, &note)
	if !strings.HasPrefix(note, "Private service connection required.") {
		t.Errorf("the note beside Set up connection reads %q", note)
	}
	// Create profile opens Set up connection instead of creating.
	p.eval(`(() => { document.querySelectorAll("[data-cb-click]").forEach((n) => n.removeAttribute("data-cb-click"));
		document.querySelector("#f-profileId").form.querySelector('button[type="submit"]').setAttribute("data-cb-click", ""); return true; })()`, nil)
	p.run(chromedp.Click(chromedp.CSS(`[data-cb-click]`)))
	p.waitFor(`(() => { const m = document.querySelector(".modal.is-open h2"); return !!m && m.textContent === "Set up connection"; })()`)
	if ranges, peered := psaRangesAndPeering(t, project, netName); len(ranges) != 0 || peered {
		t.Fatalf("before Create connection: ranges %v, peered %v", ranges, peered)
	}
	p.clickText(".modal.is-open button", "Create connection")
	p.waitFor(`document.querySelector(".modal.is-open") === null`)
	p.eval(`document.getElementById("panel-set-up-connection-note").textContent`, &note)
	if want := "Private service connection for network " + netName + " has been successfully created"; note != want {
		t.Errorf("after Create connection the note reads %q, want %q", note, want)
	}
	ranges, peered := psaRangesAndPeering(t, project, netName)
	if f, ok := ranges["google-managed-services-"+netName]; !ok || !strings.Contains(f, netName) {
		t.Errorf("after Create connection the internal addresses are %v", ranges)
	}
	if !peered {
		t.Error("after Create connection the network has no servicenetworking-googleapis-com peering")
	}
	auditScreens(t, []a11yPage{screen("create an AlloyDB destination profile", "/dbmigrate/connection-profiles/create", project)})
}
