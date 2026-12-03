//go:build browser

package browser

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	kms "cloud.google.com/go/kms/apiv1"
	kmspb "cloud.google.com/go/kms/apiv1/kmspb"
	"github.com/chromedp/chromedp"
)

// TestDataMigrationSelectedDatabasesThroughThePage (#2257), in the sql
// shard: Create connection profile's AlloyDB destination takes Google's
// "Use a customer-managed encryption key (CMEK)" with a key of this
// instance's Cloud KMS, which its page shows; a continuous job of two
// databases reaches its CDC phase; on the job's Databases tab crm is
// checked and the tab's Promote, confirmed in Google's dialog, promotes it
// alone: its row is Completed and the job goes on in CDC; each screen
// passes the accessibility audit.
func TestDataMigrationSelectedDatabasesThroughThePage(t *testing.T) {
	needService(t, "datamigration")
	needService(t, "alloydb")
	kmsOpts := kmsSDKOptions(t)
	ctx := context.Background()
	kc, err := kms.NewKeyManagementClient(ctx, kmsOpts...)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = kc.Close() }()
	project := uniqueProject(t)
	n := time.Now().UnixNano() % 1e6
	ring, err := kc.CreateKeyRing(ctx, &kmspb.CreateKeyRingRequest{Parent: "projects/" + project + "/locations/us-central1", KeyRingId: fmt.Sprintf("dms-%d", n)})
	if err != nil {
		t.Fatal(err)
	}
	ck, err := kc.CreateCryptoKey(ctx, &kmspb.CreateCryptoKeyRequest{Parent: ring.GetName(), CryptoKeyId: "adb",
		CryptoKey: &kmspb.CryptoKey{Purpose: kmspb.CryptoKey_ENCRYPT_DECRYPT}})
	if err != nil {
		t.Fatal(err)
	}
	key := ck.GetName()

	srcID, dstID, jobID := fmt.Sprintf("bs-src-%d", n), fmt.Sprintf("bs-dst-%d", n), fmt.Sprintf("bs-job-%d", n)
	parent := "projects/" + project + "/locations/us-central1"
	ip, psql := dmsBrowserSourceDB(t)
	onSource := func(stmt string) { t.Helper(); psql("shop", stmt) }
	psql("postgres", "CREATE DATABASE crm")
	psql("crm", "CREATE TABLE contacts (id serial PRIMARY KEY, name text)")
	psql("crm", "INSERT INTO contacts (name) SELECT 'c' || g FROM generate_series(1, 5) g")
	t.Cleanup(func() {
		act := func(service, name, action string, values map[string]string) {
			b, _ := json.Marshal(map[string]any{"Path": []string{name}, "Action": action, "Values": values})
			consoleDo(t, http.MethodPost, "/api/actions/"+service+"?project="+url.QueryEscape(project), string(b))
		}
		act("datamigration", parent+"/migrationJobs/"+jobID, "delete", map[string]string{"force": "true"})
		act("datamigration-profiles", parent+"/connectionProfiles/"+dstID, "delete", map[string]string{})
		act("datamigration-profiles", parent+"/connectionProfiles/"+srcID, "delete", map[string]string{})
	})

	p := open(t)
	p.navigate("/dbmigrate/connection-profiles/create?project=" + project)
	p.submitForm(map[string]string{"kind": "postgresql", "profileId": srcID, "displayName": "Two databases", "host": ip, "port": "5432",
		"username": "postgres", "password": "Src-pass1"}, "profileId")
	p.waitForWithin(listedRow("/dbmigrate/connection-profiles", srcID), time.Minute)
	// The destination cluster's network needs private services access
	// (#2461): the form's Set up connection, with Compute Engine (#2466).
	p.navigate("/dbmigrate/connection-profiles/create?project=" + project)
	p.waitFor(`document.getElementById("f-profileId") !== null`)
	network := "default"
	if hasService(t, "vpc-networks") {
		network = "projects/" + project + "/global/networks/default"
	}
	for id, v := range map[string]string{"kind": "alloydb", "profileId": dstID, "adbPassword": "Adb-pass1", "network": network,
		"primaryId": "primary", "cpu": "2", "useCmek": "true", "cmekKey": key} {
		p.setField("#f-"+id, v)
	}
	alloyDBSetUpConnection(p)
	p.submitForm(nil, "profileId")
	p.waitForWithin(listedRow("/dbmigrate/connection-profiles", dstID), 8*time.Minute)
	dstPath := "/dbmigrate/connection-profiles/" + url.PathEscape(parent+"/connectionProfiles/"+dstID) + "?project=" + url.QueryEscape(project)
	for deadline := time.Now().Add(8 * time.Minute); ; {
		q := url.Values{"project": {project}, "name": {parent + "/connectionProfiles/" + dstID}}
		code, body := consoleDo(t, http.MethodGet, "/api/detail/datamigration-profiles?"+q.Encode(), "")
		if code == http.StatusOK && strings.Contains(body, `"READY"`) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the destination profile is not ready: %d %s", code, body)
		}
		time.Sleep(3 * time.Second)
	}
	p.navigate(dstPath)
	p.waitFor(fmt.Sprintf(`document.querySelector("#view").textContent.includes(%q)`, "Customer-managed encryption key: "+key))

	p.navigate("/dbmigrate/migrations/create?project=" + project)
	p.waitFor(fmt.Sprintf(`[...document.querySelectorAll("#f-destination option")].some((o) => o.value === %q)`, parent+"/connectionProfiles/"+dstID))
	p.submitForm(map[string]string{"jobId": jobID, "displayName": "Two databases", "source": parent + "/connectionProfiles/" + srcID,
		"destination": parent + "/connectionProfiles/" + dstID, "native": "true", "startNow": "true"}, "jobId")
	p.waitForWithin(listedRow("/dbmigrate/migrations", jobID), time.Minute)
	job := parent + "/migrationJobs/" + jobID
	for deadline := time.Now().Add(8 * time.Minute); ; {
		body := dmsDetail(t, project, job)
		if strings.Contains(body, "Running (CDC)") {
			break
		}
		if strings.Contains(body, `"Failed"`) || time.Now().After(deadline) {
			t.Fatalf("the job did not reach its CDC phase: %s", body)
		}
		time.Sleep(3 * time.Second)
	}
	jobPath := "/dbmigrate/migrations/" + url.PathEscape(job) + "?project=" + url.QueryEscape(project)
	p.navigate(jobPath)
	p.clickText(p.findAction("Fetch source objects"), "Fetch source objects")
	for deadline := time.Now().Add(3 * time.Minute); !strings.Contains(dmsDetail(t, project, job), `"Database":"crm"`); {
		if time.Now().After(deadline) {
			t.Fatalf("the job's databases after Fetch source objects: %s", dmsDetail(t, project, job))
		}
		time.Sleep(2 * time.Second)
	}

	// The Databases tab: check crm, then its Promote.
	p.navigate(jobPath)
	p.clickText("#view [role=tab]", "Databases")
	p.waitFor(`document.querySelector('#view tbody input[aria-label="Select crm"]') !== null`)
	p.run(chromedp.Click(chromedp.CSS(`#view tbody input[aria-label="Select crm"]`)))
	p.waitFor(`[...document.querySelectorAll("#view button")].some((b) => b.textContent === "Promote" && !b.closest(".page-actions") && !b.disabled)`)
	t.Run("WCAG dialog", func(t *testing.T) {
		auditScreens(t, []a11yPage{{"the Databases tab's Promote dialog", jobPath, settled,
			`(() => { [...document.querySelectorAll("#view [role=tab]")].find((t) => t.textContent.trim() === "Databases").click();
				const c = document.querySelector('#view tbody input[aria-label="Select crm"]'); if (!c) return false; c.click();
				const b = [...document.querySelectorAll("#view button")].find((b) => b.textContent === "Promote" && !b.closest(".page-actions"));
				if (!b || b.disabled) return false; b.click(); return true; })()`}})
	})
	p.navigate(jobPath)
	p.clickText("#view [role=tab]", "Databases")
	p.waitFor(`document.querySelector('#view tbody input[aria-label="Select crm"]') !== null`)
	p.run(chromedp.Click(chromedp.CSS(`#view tbody input[aria-label="Select crm"]`)))
	p.waitFor(`[...document.querySelectorAll("#view button")].some((b) => b.textContent === "Promote" && !b.closest(".page-actions") && !b.disabled)`)
	p.eval(`[...document.querySelectorAll("#view button")].find((b) => b.textContent === "Promote" && !b.closest(".page-actions") && !b.disabled).click()`, nil)
	p.pressConfirm("Promote")
	for deadline := time.Now().Add(5 * time.Minute); ; {
		body := dmsDetail(t, project, job)
		var d struct {
			Sections []struct {
				ID      string
				Listing *struct {
					Items []struct {
						Name   string
						Fields map[string]string
					}
				}
			}
		}
		_ = json.Unmarshal([]byte(body), &d)
		states := map[string]string{}
		for _, s := range d.Sections {
			if s.ID == "objects" && s.Listing != nil {
				for _, it := range s.Listing.Items {
					states[it.Name] = it.Fields["Status"]
				}
			}
		}
		if states["crm"] == "COMPLETED" {
			if !strings.Contains(body, "Running (CDC)") || states["shop"] == "COMPLETED" {
				t.Fatalf("promoting crm alone moved the rest of the job: %v %s", states, body)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("crm was not promoted: %v %s", states, body)
		}
		time.Sleep(3 * time.Second)
	}
	// A row written to shop still arrives; the job is still promotable.
	onSource("INSERT INTO orders (item) VALUES ('after-crm')")
	p.navigate(jobPath)
	p.waitFor(`document.querySelector("#view").textContent.includes("Running (CDC)")`)

	t.Run("WCAG", func(t *testing.T) {
		auditScreens(t, []a11yPage{
			{"create a destination profile with a customer-managed key", "/dbmigrate/connection-profiles/create?project=" + url.QueryEscape(project), settled,
				`(() => { const set = (id, v) => { const f = document.querySelector(id); if (f.type === "checkbox") f.checked = v; else f.value = v; f.dispatchEvent(new Event("change", { bubbles: true })); };
					set("#f-kind", "alloydb"); set("#f-useCmek", true); return true; })()`},
			{"a destination profile with a customer-managed key", dstPath, settled, ""},
			{"a migration job's Databases tab", jobPath, settled,
				`(() => { const t = [...document.querySelectorAll("#view [role=tab]")].find((t) => t.textContent.trim() === "Databases"); if (!t) return false; t.click(); return true; })()`},
		})
	})
}

// dmsObjectStates are a job's Databases tab rows' statuses, by database.
func dmsObjectStates(body string) map[string]string {
	var d struct {
		Sections []struct {
			ID      string
			Listing *struct {
				Items []struct {
					Name   string
					Fields map[string]string
				}
			}
		}
	}
	_ = json.Unmarshal([]byte(body), &d)
	states := map[string]string{}
	for _, s := range d.Sections {
		if s.ID == "objects" && s.Listing != nil {
			for _, it := range s.Listing.Items {
				states[it.Name] = it.Fields["Status"]
			}
		}
	}
	return states
}

// TestDataMigrationCloudSQLSelectedDatabasesThroughThePage (#2257), in
// the sql shard: a continuous job of two databases into a Cloud SQL
// destination reaches its CDC phase; on its Databases tab shop is
// checked and the tab's Restart, confirmed in Google's dialog, copies it
// again alone while the job comes back to CDC; crm is then checked and
// the tab's Promote promotes it alone: its row is Completed and the job
// goes on in CDC; the Restart dialog passes the accessibility audit.
func TestDataMigrationCloudSQLSelectedDatabasesThroughThePage(t *testing.T) {
	needService(t, "datamigration")
	needService(t, "cloudsql")
	project := uniqueProject(t)
	n := time.Now().UnixNano() % 1e6
	srcID, dstID, jobID := fmt.Sprintf("cs-src-%d", n), fmt.Sprintf("cs-dst-%d", n), fmt.Sprintf("cs-job-%d", n)
	parent := "projects/" + project + "/locations/us-central1"
	ip, psql := dmsBrowserSourceDB(t)
	psql("postgres", "CREATE DATABASE crm")
	psql("crm", "CREATE TABLE contacts (id serial PRIMARY KEY, name text)")
	psql("crm", "INSERT INTO contacts (name) SELECT 'c' || g FROM generate_series(1, 5) g")
	t.Cleanup(func() {
		act := func(service, name, action string, values map[string]string) {
			b, _ := json.Marshal(map[string]any{"Path": []string{name}, "Action": action, "Values": values})
			consoleDo(t, http.MethodPost, "/api/actions/"+service+"?project="+url.QueryEscape(project), string(b))
		}
		act("datamigration", parent+"/migrationJobs/"+jobID, "delete", map[string]string{"force": "true"})
		act("datamigration-profiles", parent+"/connectionProfiles/"+dstID, "delete", map[string]string{})
		act("datamigration-profiles", parent+"/connectionProfiles/"+srcID, "delete", map[string]string{})
	})

	p := open(t)
	p.navigate("/dbmigrate/connection-profiles/create?project=" + project)
	p.submitForm(map[string]string{"kind": "postgresql", "profileId": srcID, "displayName": "Two databases", "host": ip, "port": "5432",
		"username": "postgres", "password": "Src-pass1"}, "profileId")
	p.waitForWithin(listedRow("/dbmigrate/connection-profiles", srcID), time.Minute)
	p.navigate("/dbmigrate/connection-profiles/create?project=" + project)
	p.waitFor(fmt.Sprintf(`[...document.querySelectorAll("#f-sourceId option")].some((o) => o.value === %q)`, parent+"/connectionProfiles/"+srcID))
	p.submitForm(map[string]string{"kind": "cloudsql", "profileId": dstID, "sourceId": parent + "/connectionProfiles/" + srcID,
		"version": "POSTGRES_15", "tier": "db-custom-1-3840", "rootPassword": "Root-pass1"}, "profileId")
	p.waitForWithin(listedRow("/dbmigrate/connection-profiles", dstID), 8*time.Minute)
	for deadline := time.Now().Add(8 * time.Minute); ; {
		q := url.Values{"project": {project}, "name": {parent + "/connectionProfiles/" + dstID}}
		code, body := consoleDo(t, http.MethodGet, "/api/detail/datamigration-profiles?"+q.Encode(), "")
		if code == http.StatusOK && strings.Contains(body, `"READY"`) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the destination profile is not ready: %d %s", code, body)
		}
		time.Sleep(3 * time.Second)
	}

	p.navigate("/dbmigrate/migrations/create?project=" + project)
	p.waitFor(fmt.Sprintf(`[...document.querySelectorAll("#f-destination option")].some((o) => o.value === %q)`, parent+"/connectionProfiles/"+dstID))
	p.submitForm(map[string]string{"jobId": jobID, "displayName": "Two databases", "source": parent + "/connectionProfiles/" + srcID,
		"destination": parent + "/connectionProfiles/" + dstID, "native": "true", "startNow": "true"}, "jobId")
	p.waitForWithin(listedRow("/dbmigrate/migrations", jobID), time.Minute)
	job := parent + "/migrationJobs/" + jobID
	waitCDC := func(what string) {
		t.Helper()
		for deadline := time.Now().Add(8 * time.Minute); ; {
			body := dmsDetail(t, project, job)
			if strings.Contains(body, "Running (CDC)") {
				return
			}
			if strings.Contains(body, `"Failed"`) || time.Now().After(deadline) {
				t.Fatalf("%s: the job is not in its CDC phase: %s", what, body)
			}
			time.Sleep(3 * time.Second)
		}
	}
	waitCDC("after its start")
	jobPath := "/dbmigrate/migrations/" + url.PathEscape(job) + "?project=" + url.QueryEscape(project)
	p.navigate(jobPath)
	p.clickText(p.findAction("Fetch source objects"), "Fetch source objects")
	for deadline := time.Now().Add(3 * time.Minute); !strings.Contains(dmsDetail(t, project, job), `"Database":"crm"`); {
		if time.Now().After(deadline) {
			t.Fatalf("the job's databases after Fetch source objects: %s", dmsDetail(t, project, job))
		}
		time.Sleep(2 * time.Second)
	}
	// check selects a database on the Databases tab and waits for the
	// tab's own button (not the page's) to be enabled.
	check := func(db, button string) {
		t.Helper()
		p.navigate(jobPath)
		p.clickText("#view [role=tab]", "Databases")
		p.waitFor(fmt.Sprintf(`document.querySelector('#view tbody input[aria-label="Select %s"]') !== null`, db))
		p.run(chromedp.Click(chromedp.CSS(fmt.Sprintf(`#view tbody input[aria-label="Select %s"]`, db))))
		p.waitFor(fmt.Sprintf(`[...document.querySelectorAll("#view button")].some((b) => b.textContent === %q && !b.closest(".page-actions") && !b.disabled)`, button))
	}

	t.Run("WCAG dialog", func(t *testing.T) {
		auditScreens(t, []a11yPage{{"the Databases tab's Restart dialog", jobPath, settled,
			`(() => { [...document.querySelectorAll("#view [role=tab]")].find((t) => t.textContent.trim() === "Databases").click();
				const c = document.querySelector('#view tbody input[aria-label="Select shop"]'); if (!c) return false; c.click();
				const b = [...document.querySelectorAll("#view button")].find((b) => b.textContent === "Restart" && !b.closest(".page-actions"));
				if (!b || b.disabled) return false; b.click(); return true; })()`}})
	})

	// Restart shop alone: copied again, the job back in CDC.
	check("shop", "Restart")
	p.eval(`[...document.querySelectorAll("#view button")].find((b) => b.textContent === "Restart" && !b.closest(".page-actions") && !b.disabled).click()`, nil)
	p.pressConfirm("Restart")
	// The restart takes the job out of CDC (Restarting, then its full
	// dump) and back; a quick one may be missed between polls.
	for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); time.Sleep(time.Second) {
		if !strings.Contains(dmsDetail(t, project, job), "Running (CDC)") {
			break
		}
	}
	waitCDC("after restarting shop")

	// Promote crm alone.
	check("crm", "Promote")
	p.eval(`[...document.querySelectorAll("#view button")].find((b) => b.textContent === "Promote" && !b.closest(".page-actions") && !b.disabled).click()`, nil)
	p.pressConfirm("Promote")
	for deadline := time.Now().Add(5 * time.Minute); ; {
		body := dmsDetail(t, project, job)
		states := dmsObjectStates(body)
		if states["crm"] == "COMPLETED" {
			if !strings.Contains(body, "Running (CDC)") || states["shop"] == "COMPLETED" {
				t.Fatalf("promoting crm alone moved the rest of the job: %v %s", states, body)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("crm was not promoted: %v %s", states, body)
		}
		time.Sleep(3 * time.Second)
	}
	p.navigate(jobPath)
	p.waitFor(`document.querySelector("#view").textContent.includes("Running (CDC)")`)
}
