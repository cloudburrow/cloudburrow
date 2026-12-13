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

// TestGKEServedRollbackThroughTheBrowser (#2076), in the served shard: a
// Standard zonal cluster whose control plane runs the newer served version
// and whose two-node default-pool runs the older (made through the API,
// with a "no upgrades" exclusion so no automatic upgrade races) has its
// pool's upgrade started and cancelled through the API, one node upgraded.
// Through the pages alone, the Operations tab shows the cancelled upgrade
// as Cancelled, and the node pool's Roll back (Respect pod disruption
// budgets checked) rolls it back: the API reads the pool on the older
// version and Running, and the Operations tab lists the rollback's Upgrade
// nodes. Roll back is then disabled with the reason, as nothing is left to
// roll back. On the clusters list, Advance Kubernetes Engine clock
// (CloudBurrow extension), confirmed, moves the API's clock an hour. The
// Roll back and Advance clock dialogs are audited for WCAG.
func TestGKEServedRollbackThroughTheBrowser(t *testing.T) {
	needService(t, "gkeclusters")
	gkeAddr := endpoint(t, envGKE)
	project := uniqueProject(t)
	name := fmt.Sprintf("gkerb-%d", time.Now().UnixNano()%1e6)
	const zone = "us-central1-a"
	loc := "http://" + gkeAddr + "/v1/projects/" + project + "/locations/" + zone
	base := loc + "/clusters/" + name
	code, body := do(t, http.MethodGet, loc+"/serverConfig", "", "")
	if code != http.StatusOK {
		t.Fatalf("serverConfig: %d %s", code, body)
	}
	var cfg struct{ ValidMasterVersions []string }
	if err := json.Unmarshal([]byte(body), &cfg); err != nil {
		t.Fatal(err)
	}
	if len(cfg.ValidMasterVersions) < 2 {
		t.Skipf("one version is served (%v): nothing to roll back", cfg.ValidMasterVersions)
	}
	older, newer := cfg.ValidMasterVersions[1], cfg.ValidMasterVersions[0]
	t.Cleanup(func() {
		deadline := time.Now().Add(4 * time.Minute)
		for time.Now().Before(deadline) {
			if code, _ := do(t, http.MethodGet, base, "", ""); code == http.StatusNotFound {
				return
			}
			do(t, http.MethodDelete, base, "", "")
			time.Sleep(3 * time.Second)
		}
		t.Errorf("cluster %s survived its cleanup", name)
	})
	now := time.Now().UTC()
	create := fmt.Sprintf(`{"cluster": {"name": %q, "initialClusterVersion": %q,
		"nodePools": [{"name": "default-pool", "initialNodeCount": 2, "version": %q}],
		"maintenancePolicy": {"window": {"maintenanceExclusions": {"freeze": {"startTime": %q, "endTime": %q,
			"maintenanceExclusionOptions": {"scope": "NO_UPGRADES"}}}}}}}`,
		name, newer, older, now.Add(-time.Hour).Format(time.RFC3339), now.Add(29*24*time.Hour).Format(time.RFC3339))
	if code, body := do(t, http.MethodPost, loc+"/clusters", create, ""); code != http.StatusOK {
		t.Fatalf("create the cluster: %d %s", code, body)
	}
	gkeIdle(t, project, name, 10*time.Minute)

	// The upgrade, cancelled at once: the node it started completes.
	code, body = do(t, http.MethodPut, base+"/nodePools/default-pool", fmt.Sprintf(`{"nodeVersion": %q, "imageType": "COS_CONTAINERD"}`, newer), "")
	if code != http.StatusOK {
		t.Fatalf("upgrade the node pool: %d %s", code, body)
	}
	var op struct{ Name string }
	if err := json.Unmarshal([]byte(body), &op); err != nil || op.Name == "" {
		t.Fatalf("the upgrade's operation: %v %s", err, body)
	}
	if code, body := do(t, http.MethodPost, loc+"/operations/"+op.Name+":cancel", `{}`, ""); code != http.StatusOK {
		t.Fatalf("cancel the upgrade: %d %s", code, body)
	}
	gkeIdle(t, project, name, 10*time.Minute)
	if _, pools := gkeClusterVersions(t, base); pools["default-pool"] != older {
		t.Fatalf("the cancelled pool's version = %s, want %s", pools["default-pool"], older)
	}

	p := open(t)
	p.navigate("/kubernetes/clusters/" + name + "?project=" + project + "&tab=operations")
	p.waitFor(`[...document.querySelectorAll("#view tbody tr")].some((r) => r.textContent.includes("Upgrade nodes"))`)
	var cancelled bool
	p.eval(`[...document.querySelectorAll("#view tbody tr")].some((r) => r.textContent.includes("Upgrade nodes") && r.textContent.includes("Cancelled"))`, &cancelled)
	if !cancelled {
		var rows string
		p.eval(`[...document.querySelectorAll("#view tbody tr")].map((r) => r.textContent).join("|")`, &rows)
		t.Errorf("the Operations tab shows no cancelled Upgrade nodes: %s", rows)
	}

	poolsTab := "/kubernetes/clusters/" + name + "?project=" + project + "&tab=nodepools"
	poolRow := `[...document.querySelectorAll("#view tbody tr")].find((r) => [...r.querySelectorAll("td, th")].some((c) => c.textContent.trim() === "default-pool"))`
	openRollback := poolRow + `.querySelector(".overflow-trigger").click(); [...document.querySelectorAll(".overflow-item")].find((b) => b.textContent.trim() === "Roll back").click()`
	auditScreens(t, []a11yPage{{"Roll back node pool upgrade dialog", poolsTab, poolRow + ` !== undefined`, openRollback}})

	p = open(t)
	p.navigate(poolsTab)
	p.waitFor(poolRow + ` !== undefined`)
	p.rowAction("Node pools", "default-pool", "Roll back", map[string]string{"respectPdb": "true"}, "")
	gkeIdle(t, project, name, 15*time.Minute)
	if _, pools := gkeClusterVersions(t, base); pools["default-pool"] != older {
		t.Errorf("after Roll back: default-pool %s, want %s", pools["default-pool"], older)
	}
	code, body = do(t, http.MethodGet, base+"/nodePools/default-pool", "", "")
	if code != http.StatusOK || !strings.Contains(body, `"RUNNING"`) {
		t.Errorf("default-pool after Roll back: %d %s", code, body)
	}
	p = open(t)
	p.navigate("/kubernetes/clusters/" + name + "?project=" + project + "&tab=operations")
	p.waitFor(`[...document.querySelectorAll("#view tbody tr")].filter((r) => r.textContent.includes("Upgrade nodes")).length >= 2`)
	// Nothing is left to roll back: Roll back says why.
	p.navigate(poolsTab)
	p.waitFor(poolRow + ` !== undefined`)
	p.eval(poolRow+`.querySelector(".overflow-trigger").click()`, nil)
	var off bool
	p.eval(`[...document.querySelectorAll(".overflow-item")].some((b) => b.textContent.trim() === "Roll back" && (b.disabled || b.getAttribute("aria-disabled") === "true") &&
		((b.title || "") + (b.getAttribute("aria-description") || "") + (b.closest("[title]") ? b.closest("[title]").title : "")).includes("no incomplete upgrade"))`, &off)
	if !off {
		var items string
		p.eval(`[...document.querySelectorAll(".overflow-item")].map((b) => b.outerHTML).join("\n")`, &items)
		t.Errorf("Roll back after the rollback is not disabled with its reason:\n%s", items)
	}

	// The clock, from the clusters list.
	list := "/kubernetes/clusters?project=" + project
	auditScreens(t, []a11yPage{{"Advance Kubernetes Engine clock dialog", list, `document.querySelector("#list-action-advance-gke-clock") !== null`,
		`document.querySelector("#list-action-advance-gke-clock").click()`}})
	clock := func() time.Time {
		code, body := do(t, http.MethodPost, "http://"+gkeAddr+"/cloudburrow/v1/clock:advance", `{"duration": "0s"}`, "")
		var c struct{ Now string }
		if code != http.StatusOK || json.Unmarshal([]byte(body), &c) != nil {
			t.Fatalf("read the clock: %d %s", code, body)
		}
		at, err := time.Parse(time.RFC3339Nano, c.Now)
		if err != nil {
			t.Fatal(err)
		}
		return at
	}
	before := clock()
	p = open(t)
	p.navigate(list)
	rows := p.listAction("advance-gke-clock", map[string]string{"duration": "1h"})
	if !strings.Contains(rows, "Kubernetes Engine clock") {
		t.Errorf("Advance Kubernetes Engine clock answered %q", rows)
	}
	if d := clock().Sub(before); d < time.Hour || d > time.Hour+5*time.Minute {
		t.Errorf("the clock moved %s, want an hour", d)
	}
}

// TestGKEServedRepairDelayThroughTheBrowser2538 (#2538), in the served
// shard: the clusters list's Set auto-repair delay (CloudBurrow extension)
// (#2499; Google has no such setting: GKE repairs a node NotReady for
// "approximately 10 minutes", kubernetes-engine/docs/how-to/
// node-auto-repair). Its dialog says it is CloudBurrow's and offers 0s;
// confirmed with 45s it answers a result row of 45s and the API's GET of
// /cloudburrow/v1/autoRepair:setDelay reads 45s; set to 0s it answers
// GKE's ten minutes, and the API reads 600s again. The dialog is audited
// for WCAG.
func TestGKEServedRepairDelayThroughTheBrowser2538(t *testing.T) {
	needService(t, "gkeclusters")
	gkeAddr := endpoint(t, envGKE)
	project := uniqueProject(t)
	delayURL := "http://" + gkeAddr + "/cloudburrow/v1/autoRepair:setDelay"
	read := func() (string, string) {
		t.Helper()
		code, body := do(t, http.MethodGet, delayURL, "", "")
		var d struct{ RepairAfter, Default string }
		if code != http.StatusOK || json.Unmarshal([]byte(body), &d) != nil {
			t.Fatalf("read the repair delay: %d %s", code, body)
		}
		return d.RepairAfter, d.Default
	}
	if now, def := read(); now != "600s" || def != "600s" {
		t.Fatalf("the instance's repair delay is %s (default %s), want GKE's 600s", now, def)
	}
	t.Cleanup(func() {
		if code, body := do(t, http.MethodPost, delayURL, `{"delay": "0s"}`, ""); code != http.StatusOK {
			t.Errorf("put the repair delay back: %d %s", code, body)
		}
	})

	list := "/kubernetes/clusters?project=" + project
	const btn = `document.querySelector("#list-action-set-gke-repair-delay")`
	auditScreens(t, []a11yPage{{"Set auto-repair delay dialog", list, btn + ` !== null`, btn + `.click()`}})

	p := open(t)
	p.navigate(list)
	p.waitFor(btn + ` !== null && ` + btn + `.textContent.trim() === "Set auto-repair delay (CloudBurrow extension)"`)
	p.eval(btn+`.click()`, nil)
	p.waitFor(`document.querySelector(".modal.is-open form #f-delay") !== null`)
	var form struct {
		Value, Text string
		Required    bool
	}
	p.eval(`(() => { const m = document.querySelector(".modal.is-open"); const f = m.querySelector("#f-delay");
		return { Value: f.value, Text: m.textContent, Required: f.required }; })()`, &form)
	if form.Value != "0s" || !form.Required {
		t.Errorf("the dialog's delay field is %q (required %v), want 0s, required", form.Value, form.Required)
	}
	for _, want := range []string{"Set auto-repair delay (CloudBurrow extension)", "Repair after NotReady for", "0s is GKE's ten minutes",
		"Google's Kubernetes Engine has no such call"} {
		if !strings.Contains(form.Text, want) {
			t.Errorf("the dialog does not say %q: %s", want, form.Text)
		}
	}
	p.clickText(".modal.is-open .modal-actions button", "Cancel")
	p.waitFor(`document.querySelector(".modal") === null`)
	if now, _ := read(); now != "600s" {
		t.Errorf("after Cancel the API reads a repair delay of %s, want 600s", now)
	}

	rows := p.listAction("set-gke-repair-delay", map[string]string{"delay": "45s"})
	if !strings.Contains(rows, "Auto-repair delay") || !strings.Contains(rows, "45s") {
		t.Errorf("Set auto-repair delay 45s answered %q", rows)
	}
	if now, _ := read(); now != "45s" {
		t.Errorf("after 45s the API reads a repair delay of %s", now)
	}
	rows = p.listAction("set-gke-repair-delay", map[string]string{"delay": "0s"})
	if !strings.Contains(rows, "Auto-repair delay") || !strings.Contains(rows, "10m") || strings.Contains(rows, "45s") {
		t.Errorf("Set auto-repair delay 0s answered %q, want GKE's ten minutes", rows)
	}
	if now, def := read(); now != "600s" || def != "600s" {
		t.Errorf("after 0s the API reads a repair delay of %s (default %s), want GKE's 600s", now, def)
	}
}
