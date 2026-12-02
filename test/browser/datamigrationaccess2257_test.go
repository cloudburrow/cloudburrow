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

	sqladmin "google.golang.org/api/sqladmin/v1"
)

// TestDataMigrationRegionalPSCAndScriptThroughThePage (#2257), in the sql
// shard:
//   - Create connection profile's Cloud SQL destination takes Google's
//     "Multiple zones (Highly available)" with a primary and a secondary
//     zone; the instance it creates is REGIONAL in those zones, and the
//     profile's page says so;
//   - a migration job's View script (the reverse-SSH step's) writes
//     generateSshScript's script for a VM to create, shown to copy;
//   - an existing Cloud SQL for PostgreSQL instance created with Private
//     Service Connect enabled takes a destination profile with
//     Connectivity method Private IP (its dnsName and service attachment)
//     and IAM database authentication, whose page shows the attachment and
//     the service agent as its username;
//   - each screen passes the accessibility audit.
func TestDataMigrationRegionalPSCAndScriptThroughThePage(t *testing.T) {
	needService(t, "datamigration")
	needService(t, "cloudsql-instances")
	project := uniqueProject(t)
	svc := sqlAdminSDK(t)
	n := time.Now().UnixNano() % 1e6
	srcID, dstID, jobID, pscID := fmt.Sprintf("br-src-%d", n), fmt.Sprintf("br-ha-%d", n), fmt.Sprintf("br-job-%d", n), fmt.Sprintf("br-psc-%d", n)
	inst := fmt.Sprintf("br-pscinst-%d", n)
	parent := "projects/" + project + "/locations/us-central1"
	ip, psql := dmsBrowserSourceDB(t)
	psql("postgres", "SELECT 1")
	t.Cleanup(func() {
		act := func(service, name, action string, values map[string]string) {
			b, _ := json.Marshal(map[string]any{"Path": []string{name}, "Action": action, "Values": values})
			consoleDo(t, http.MethodPost, "/api/actions/"+service+"?project="+url.QueryEscape(project), string(b))
		}
		act("datamigration", parent+"/migrationJobs/"+jobID, "delete", map[string]string{"force": "true"})
		for _, id := range []string{dstID, pscID, srcID} {
			act("datamigration-profiles", parent+"/connectionProfiles/"+id, "delete", map[string]string{})
		}
		for _, i := range []string{dstID, inst} {
			if d, err := svc.Instances.Delete(project, i).Do(); err == nil {
				waitSQL(t, svc, project, d, 5*time.Minute)
			}
		}
	})
	// The PSC instance, made while the HA destination is created.
	op, err := svc.Instances.Insert(project, &sqladmin.DatabaseInstance{Name: inst, DatabaseVersion: "POSTGRES_16", RootPassword: "Root-pass1", Region: "us-central1",
		Settings: &sqladmin.Settings{Tier: "db-custom-1-3840", DatabaseFlags: []*sqladmin.DatabaseFlags{{Name: "cloudsql.iam_authentication", Value: "on"}},
			IpConfiguration: &sqladmin.IpConfiguration{Ipv4Enabled: true, PscConfig: &sqladmin.PscConfig{PscEnabled: true, AllowedConsumerProjects: []string{project}}}}}).Do()
	if err != nil {
		t.Fatal(err)
	}

	profiles := "/dbmigrate/connection-profiles/create?project=" + url.QueryEscape(project)
	p := open(t)
	p.navigate(profiles)
	p.submitForm(map[string]string{"kind": "postgresql", "profileId": srcID, "host": ip, "port": "5432",
		"username": "postgres", "password": "Src-pass1"}, "profileId")
	p.waitForWithin(listedRow("/dbmigrate/connection-profiles", srcID), time.Minute)

	// Multiple zones (Highly available), chosen as a person would.
	chooseHA := fmt.Sprintf(`(() => { const k = document.querySelector("#f-kind"); if (!k) return false;
		if (k.value !== "cloudsql") { k.value = "cloudsql"; k.dispatchEvent(new Event("change", { bubbles: true })); }
		const r = [...document.querySelectorAll('#view input[type=radio][name="f-availability-choice"]')].find((r) => r.value === "REGIONAL");
		if (!r) return false; r.click(); const s = document.querySelector("#f-secondaryZone"); return !!s && s.getClientRects().length > 0; })()`)
	t.Run("WCAG form", func(t *testing.T) {
		auditScreens(t, []a11yPage{{"Create connection profile, Multiple zones (Highly available)", profiles,
			settled + ` && document.querySelector("#f-kind") !== null`, chooseHA}})
	})
	p.navigate(profiles)
	p.waitFor(chooseHA)
	p.submitForm(map[string]string{"profileId": dstID, "sourceId": parent + "/connectionProfiles/" + srcID, "version": "POSTGRES_15",
		"tier": "db-custom-1-3840", "rootPassword": "Root-pass1", "zone": "us-central1-a", "secondaryZone": "us-central1-c"}, "profileId")
	p.waitForWithin(listedRow("/dbmigrate/connection-profiles", dstID), time.Minute)
	ready := func(id string) {
		for deadline := time.Now().Add(8 * time.Minute); ; {
			q := url.Values{"project": {project}, "name": {parent + "/connectionProfiles/" + id}}
			code, body := consoleDo(t, http.MethodGet, "/api/detail/datamigration-profiles?"+q.Encode(), "")
			if code == http.StatusOK && strings.Contains(body, `"READY"`) {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("the profile %s is not ready: %d %s", id, code, body)
			}
			time.Sleep(3 * time.Second)
		}
	}
	ready(dstID)
	in, err := svc.Instances.Get(project, dstID).Do()
	if err != nil || in.Settings.AvailabilityType != "REGIONAL" || in.GceZone != "us-central1-a" || in.SecondaryGceZone != "us-central1-c" {
		t.Fatalf("the destination instance: %+v %v", in, err)
	}
	p.navigate("/dbmigrate/connection-profiles/" + url.PathEscape(parent+"/connectionProfiles/"+dstID) + "?project=" + url.QueryEscape(project))
	p.waitFor(`document.querySelector("#view").textContent.includes("Multiple zones (Highly available): primary us-central1-a, secondary us-central1-c")`)

	// View script on a job not started.
	p.navigate("/dbmigrate/migrations/create?project=" + url.QueryEscape(project))
	p.waitFor(fmt.Sprintf(`[...document.querySelectorAll("#f-destination option")].some((o) => o.value === %q)`, parent+"/connectionProfiles/"+dstID))
	p.submitForm(map[string]string{"jobId": jobID, "source": parent + "/connectionProfiles/" + srcID,
		"destination": parent + "/connectionProfiles/" + dstID, "connectivity": "reverse", "vm": "dms-bastion", "vmIp": "10.128.0.9", "vmPort": "2222"}, "jobId")
	p.waitForWithin(listedRow("/dbmigrate/migrations", jobID), time.Minute)
	jobPath := "/dbmigrate/migrations/" + url.PathEscape(parent+"/migrationJobs/"+jobID) + "?project=" + url.QueryEscape(project)
	openScript := `(() => { if (document.querySelector(".modal.is-open #f-vmPort")) return true;
		const b = [...document.querySelectorAll("#view button, .page-actions button, [role=menuitem]")].find((b) => b.textContent.trim() === "View script");
		if (b) b.click(); return false; })()`
	t.Run("WCAG dialog", func(t *testing.T) {
		auditScreens(t, []a11yPage{{"a migration job's View script dialog", jobPath, settled, openScript}})
	})
	p.navigate(jobPath)
	where := p.findAction("View script")
	if where == "" {
		t.Fatal("the job's page offers no View script")
	}
	p.clickText(where, "View script")
	p.submitForm(map[string]string{"vm": "dms-bastion", "vmMachineType": "e2-micro", "vmZone": "us-central1-a", "subnet": "default", "vmPort": "2222"}, "vm")
	p.waitFor(`document.querySelector("#action-result-text") !== null ||
		[...document.querySelectorAll(".modal.is-open .form-error")].some((e) => !e.hidden && e.textContent)`)
	var script string
	p.eval(`(() => { const x = document.querySelector("#action-result-text"); return x ? x.textContent :
		[...document.querySelectorAll(".modal.is-open .form-error")].map((e) => e.textContent).join(" "); })()`, &script)
	for _, w := range []string{"gcloud compute instances create", "export VM_PORT=2222", "export SOURCE_DB_LOCAL_IP='" + ip + "'", "GatewayPorts yes", "VM server IP"} {
		if !strings.Contains(script, w) {
			t.Errorf("the View script answer lacks %q: %s", w, script)
		}
	}

	// Private IP and IAM database authentication on an existing instance.
	waitSQL(t, svc, project, op, 10*time.Minute)
	pin, err := svc.Instances.Get(project, inst).Do()
	if err != nil || pin.PscServiceAttachmentLink == "" || pin.DnsName == "" {
		t.Fatalf("the PSC instance: %+v %v", pin, err)
	}
	p.navigate(profiles)
	p.waitFor(`document.querySelector("#f-kind") !== null`)
	p.setField("#f-kind", "cloudsql-existing")
	p.setField("#f-dstConnectivity", "psc")
	p.submitForm(map[string]string{"profileId": pscID, "existingId": inst, "existingEngine": "postgresql", "dstHost": pin.DnsName,
		"serviceAttachment": pin.PscServiceAttachmentLink, "iamAuth": "true"}, "profileId")
	p.waitForWithin(listedRow("/dbmigrate/connection-profiles", pscID), time.Minute)
	ready(pscID)
	pscPath := "/dbmigrate/connection-profiles/" + url.PathEscape(parent+"/connectionProfiles/"+pscID) + "?project=" + url.QueryEscape(project)
	p.navigate(pscPath)
	p.waitFor(`document.querySelector("#view").textContent.includes("IAM database authentication")`)
	var text string
	p.eval(`document.querySelector("#view").textContent`, &text)
	for _, w := range []string{"Private IP", pin.PscServiceAttachmentLink, "@gcp-sa-datamigration.iam.gserviceaccount.com"} {
		if !strings.Contains(text, w) {
			t.Errorf("the PSC profile's page lacks %q", w)
		}
	}
	t.Run("WCAG profile", func(t *testing.T) {
		auditScreens(t, []a11yPage{{"a Private IP, IAM-authenticated destination profile", pscPath,
			settled + ` && document.querySelector("#view").textContent.includes("IAM database authentication")`, ""}})
	})
}
