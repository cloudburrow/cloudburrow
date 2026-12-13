//go:build browser

package browser

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"
)

// TestGKEServedPodRanges2665 (#2665): Create cluster's Networking takes
// Google's Cluster Pod IPv4 ranges (additional), the subnet's secondary
// ranges by name, beside the default range; the cluster's Details show
// them with their utilization and the default range's. Add node pool's
// Networking gives a pool a range of its own, an existing secondary range
// or one GKE creates, and the Node pools tab shows each pool's range and
// its utilization; Edit additional Cluster Pod IPv4 ranges removes one.
func TestGKEServedPodRanges2665(t *testing.T) {
	needService(t, "gkeclusters")
	gkeAddr := endpoint(t, envGKE)
	caddr := endpoint(t, envBDRCompute)
	project := uniqueProject(t)
	sfx := time.Now().UnixNano() % 1e6
	name, net, sub := fmt.Sprintf("gkpr-%d", sfx), fmt.Sprintf("gkpr-net-%d", sfx), fmt.Sprintf("gkpr-sub-%d", sfx)
	const zone, region = "us-central1-a", "us-central1"
	const pods, more, extra = "10.92.0.0/22", "10.93.0.0/22", "10.94.0.0/22"
	cbase := "http://" + caddr + "/compute/v1/projects/" + project
	computeWait := func(what, body string) {
		t.Helper()
		var op struct{ Name, Status, Region string }
		if err := json.Unmarshal([]byte(body), &op); err != nil || op.Name == "" {
			t.Fatalf("%s: %s", what, body)
		}
		u := cbase + "/global/operations/" + op.Name
		if op.Region != "" {
			u = cbase + "/regions/" + region + "/operations/" + op.Name
		}
		for i := 0; op.Status != "DONE"; i++ {
			if i > 120 {
				t.Fatalf("%s: operation %s did not end", what, op.Name)
			}
			time.Sleep(time.Second)
			_, b := do(t, http.MethodGet, u, "", "")
			_ = json.Unmarshal([]byte(b), &op)
		}
	}
	if code, body := do(t, http.MethodPost, cbase+"/global/networks", `{"name":"`+net+`","autoCreateSubnetworks":false}`, ""); code != http.StatusOK {
		t.Fatalf("the network: %d %s", code, body)
	} else {
		computeWait("the network", body)
	}
	if code, body := do(t, http.MethodPost, cbase+"/regions/"+region+"/subnetworks", `{"name":"`+sub+`","network":"global/networks/`+net+
		`","ipCidrRange":"10.95.0.0/24","secondaryIpRanges":[{"rangeName":"pods","ipCidrRange":"`+pods+`"},{"rangeName":"more","ipCidrRange":"`+
		more+`"},{"rangeName":"extra","ipCidrRange":"`+extra+`"}]}`, ""); code != http.StatusOK {
		t.Fatalf("the subnetwork: %d %s", code, body)
	} else {
		computeWait("the subnetwork", body)
	}
	api := "http://" + gkeAddr + "/v1/projects/" + project + "/locations/" + zone + "/clusters/" + name
	t.Cleanup(func() {
		deadline := time.Now().Add(4 * time.Minute)
		for time.Now().Before(deadline) {
			if code, _ := do(t, http.MethodGet, api, "", ""); code == http.StatusNotFound {
				do(t, http.MethodDelete, cbase+"/regions/"+region+"/subnetworks/"+sub, "", "")
				time.Sleep(3 * time.Second)
				do(t, http.MethodDelete, cbase+"/global/networks/"+net, "", "")
				return
			}
			do(t, http.MethodDelete, api, "", "")
			time.Sleep(3 * time.Second)
		}
		t.Errorf("cluster %s survived its cleanup", name)
	})

	p := open(t)
	p.navigate("/kubernetes/clusters/create?project=" + project)
	p.waitFor(`document.querySelector("#view form.create-page") !== null &&
		[...document.querySelectorAll("#view input[type=radio][name=f-mode-choice]")].length === 2`)
	p.eval(`(() => { document.querySelector("#view input[type=radio][name=f-mode-choice][value=Standard]").click(); return true; })()`, nil)
	p.waitFor(`document.querySelector("#f-nodes") !== null && document.querySelector("#f-nodes").getClientRects().length > 0`)
	p.eval(`(() => { document.querySelector("#view input[type=radio][name=f-locationType-choice][value=Zonal]").click(); return true; })()`, nil)
	p.waitFor(`document.querySelector("#f-zone") !== null && document.querySelector("#f-zone").getClientRects().length > 0`)
	var label string
	p.eval(`(() => { const l = document.querySelector("label[for=f-additionalRanges]"); return l ? l.textContent.trim() : ""; })()`, &label)
	if label != "Cluster Pod IPv4 ranges (additional)" {
		t.Errorf("Create cluster's additional ranges field is %q", label)
	}
	p.eval(`(() => { document.querySelector("#f-autoRanges").click(); return true; })()`, nil)
	p.waitFor(`document.querySelector("#f-podRangeName") !== null && document.querySelector("#f-podRangeName").getClientRects().length > 0`)
	p.setField("#f-name", name)
	p.setField("#f-zone", zone)
	p.setField("#f-network", net)
	p.setField("#f-subnet", sub)
	p.setField("#f-nodes", "1")
	p.setField("#f-podRangeName", "pods")
	p.setField("#f-additionalRanges", "more")
	auditScreens(t, []a11yPage{{"Create cluster, Standard, additional Pod ranges", "/kubernetes/clusters/create?project=" + project,
		`document.querySelector("#view form.create-page") !== null`,
		`document.querySelector("#view input[type=radio][name=f-mode-choice][value=Standard]").click();
		 document.querySelector("#f-autoRanges").click()`}})
	p.eval(`(() => { [...document.querySelectorAll("#view form.create-page button")].find((b) => b.textContent.trim() === "Create").click(); return true; })()`, nil)
	p.waitFor(`location.pathname !== "/kubernetes/clusters/create"`)

	props := func(d gkeServedDetail) map[string]string {
		out := map[string]string{}
		for _, s := range d.Sections {
			for _, g := range s.Groups {
				for _, pr := range g.Properties {
					out[pr.Label] = pr.Value
				}
			}
		}
		return out
	}
	pool := func(d gkeServedDetail, name string) map[string]string {
		for _, s := range d.Sections {
			if s.ID == "nodepools" {
				for _, it := range s.Listing.Items {
					if it.Name == name {
						return it.Fields
					}
				}
			}
		}
		return nil
	}
	d := gkeIdle(t, project, name, 8*time.Minute)
	pr := props(d)
	// One node's /24 of the /22.
	if pr["Cluster Pod IPv4 ranges (additional)"] != "more (0% used)" || pr["Default Pod IPv4 range utilization"] != "25%" {
		t.Errorf("the cluster's Networking: additional %q, default utilization %q", pr["Cluster Pod IPv4 ranges (additional)"], pr["Default Pod IPv4 range utilization"])
	}
	if f := pool(d, "default-pool"); f["Pod IPv4 address range"] != "pods ("+pods+")" || f["Pod IPv4 range utilization"] != "25%" {
		t.Errorf("default-pool's range %v", f)
	}

	// Add node pool on the existing range extra, then on a range GKE
	// creates.
	page := "/kubernetes/clusters/" + name + "?project=" + project
	p.navigate(page + "&tab=nodepools")
	p.pageActionWithin("Add node pool", map[string]string{"name": "extra-pool", "nodes": "1", "ownRange": "true",
		"rangeMode": "Use an existing secondary range", "podRange": "extra"}, "", 3*time.Minute)
	d = gkeIdle(t, project, name, 4*time.Minute)
	if f := pool(d, "extra-pool"); f["Pod IPv4 address range"] != "extra ("+extra+")" || f["Pod IPv4 range utilization"] != "25%" {
		t.Errorf("extra-pool's range %v", f)
	}
	p.navigate(page + "&tab=nodepools")
	p.pageActionWithin("Add node pool", map[string]string{"name": "made-pool", "nodes": "1", "ownRange": "true",
		"rangeMode": "Create a new secondary range", "newRangeName": "made-pods", "podCidr": "10.91.0.0/24"}, "", 3*time.Minute)
	d = gkeIdle(t, project, name, 4*time.Minute)
	code, body := do(t, http.MethodGet, api+"/nodePools/made-pool", "", "")
	if code != http.StatusOK || !strings.Contains(body, `"createPodRange": true`) && !strings.Contains(body, `"createPodRange":true`) {
		t.Errorf("made-pool through the API: %d %s", code, body)
	}
	if f := pool(d, "made-pool"); !strings.HasPrefix(f["Pod IPv4 address range"], "made-pods (") || f["Pod IPv4 range utilization"] != "100%" {
		t.Errorf("made-pool's range %v", f)
	}
	if _, b := do(t, http.MethodGet, cbase+"/regions/"+region+"/subnetworks/"+sub, "", ""); !strings.Contains(b, "made-pods") {
		t.Errorf("the subnet lacks the range GKE made: %s", b)
	}

	// Edit additional Cluster Pod IPv4 ranges: remove more.
	detailReady := `document.querySelector("#view h1") && document.querySelector("#view h1").textContent === "Cluster details" &&
		[...document.querySelectorAll("#view button")].some((b) => b.textContent.trim() === "Edit additional Cluster Pod IPv4 ranges")`
	auditScreens(t, []a11yPage{{"Edit additional Cluster Pod IPv4 ranges dialog", page, detailReady,
		`[...document.querySelectorAll("#view button")].find((b) => b.textContent.trim() === "Edit additional Cluster Pod IPv4 ranges").click()`}})
	p = open(t)
	p.navigate(page)
	p.waitFor(detailReady)
	p.pageActionWithin("Edit additional Cluster Pod IPv4 ranges", map[string]string{"ranges": ""}, "", 3*time.Minute)
	if v := props(gkeIdle(t, project, name, 4*time.Minute))["Cluster Pod IPv4 ranges (additional)"]; v != "None" {
		t.Errorf("the additional ranges after the removal %q, want None", v)
	}
	p.navigate(page)
	p.clickAction("Delete", name)
	deadline := time.Now().Add(4 * time.Minute)
	for {
		if _, ok := gkeServedCluster(t, project, name); !ok {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("cluster %s is still listed 4 minutes after Delete", name)
		}
		time.Sleep(3 * time.Second)
	}
}
