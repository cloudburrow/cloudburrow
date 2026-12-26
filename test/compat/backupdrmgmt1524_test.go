//go:build compat

package compat

import (
	"fmt"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	backupdr "google.golang.org/api/backupdr/v1"
)

// TestBackupDRManagementServersAndInitialize1524 (#1524), one test because
// a project has a single management server: through the official
// backupdr/v1 client, a management server is created (type BACKUP_RESTORE,
// its one network peered by PRIVATE_SERVICE_ACCESS, READY), got, listed in
// its location and in "-", its IAM policy set and read back, a second one
// in the project is ALREADY_EXISTS, two networks are INVALID_ARGUMENT, its
// console's managementUri answers 501, and it is deleted;
// serviceConfig.initialize makes Google's default vault and plan of Cloud
// SQL Enterprise Plus in the multi-region "us" (the plan
// default-csql-instance-ep-plan-us-central1-bv-us, daily between 00:00 and
// 06:00, kept 8 days; the vault's minimum enforced retention one day),
// answers the same names again, validates only with validateOnly, and the
// plan protects a Cloud SQL instance. Then `gcloud backup-dr
// management-servers` and `service-config init`, and Terraform's
// google_backup_dr_management_server and google_backup_dr_service_config,
// do the same where the tools container has them.
// covers: backupdr.projects.locations.managementServers.create, backupdr.projects.locations.managementServers.get, backupdr.projects.locations.managementServers.list, backupdr.projects.locations.managementServers.delete, backupdr.projects.locations.managementServers.getIamPolicy, backupdr.projects.locations.managementServers.setIamPolicy, backupdr.projects.locations.managementServers.testIamPermissions, backupdr.projects.locations.serviceConfig.initialize
func TestBackupDRManagementServersAndInitialize1524(t *testing.T) {
	h := New(t)
	if os.Getenv(EnvBackupDR) == "" {
		t.Skip("needs --services backupdr")
	}
	bdr := backupDRService(t, h)
	project := h.Project()
	loc := "projects/" + project + "/locations/us-central1"
	l := bdr.Projects.Locations
	n := time.Now().UnixNano() % 1e6
	network := "projects/" + project + "/global/networks/default"
	// PRIVATE_SERVICE_ACCESS needs the network's Service Networking
	// connection where Compute Engine is served (#2488).
	backupDRConnectDefault(t, h, project)

	t.Run("client", func(t *testing.T) {
		wait := backupDRWaiter(t, bdr)
		id := fmt.Sprintf("ms-%d", n)
		name := loc + "/managementServers/" + id
		_, err := l.ManagementServers.Create(loc, &backupdr.ManagementServer{Type: "BACKUP_RESTORE",
			Networks: []*backupdr.NetworkConfig{{Network: network}, {Network: "projects/" + project + "/global/networks/other"}}}).ManagementServerId(id).Do()
		wantBackupDRCode(t, "two networks", err, http.StatusBadRequest, "single network")
		op := wait(l.ManagementServers.Create(loc, &backupdr.ManagementServer{Description: "local", Type: "BACKUP_RESTORE",
			Networks: []*backupdr.NetworkConfig{{Network: network, PeeringMode: "PRIVATE_SERVICE_ACCESS"}}}).ManagementServerId(id).Do())
		defer func() {
			if _, err := l.ManagementServers.Get(name).Do(); err == nil {
				wait(l.ManagementServers.Delete(name).Do())
			}
		}()
		if op.Error != nil {
			t.Fatalf("create: %+v", op.Error)
		}
		ms, err := l.ManagementServers.Get(name).Do()
		if err != nil || ms.State != "READY" || ms.Type != "BACKUP_RESTORE" || ms.Description != "local" || len(ms.Networks) != 1 ||
			ms.Networks[0].Network != network || ms.Networks[0].PeeringMode != "PRIVATE_SERVICE_ACCESS" || ms.ManagementUri == nil {
			t.Fatalf("get: %+v %v", ms, err)
		}
		for _, parent := range []string{loc, "projects/" + project + "/locations/-"} {
			list, err := l.ManagementServers.List(parent).Do()
			if err != nil || len(list.ManagementServers) != 1 || list.ManagementServers[0].Name != name {
				t.Errorf("list %s: %+v %v", parent, list, err)
			}
		}
		_, err = l.ManagementServers.Create("projects/"+project+"/locations/us-east1", &backupdr.ManagementServer{}).ManagementServerId(id + "b").Do()
		wantBackupDRCode(t, "a second management server", err, http.StatusConflict, "single management console")
		resp, err := instanceHTTP.Get(ms.ManagementUri.WebUi)
		if err != nil {
			t.Errorf("the console: %v", err)
		} else {
			resp.Body.Close()
			if resp.StatusCode != http.StatusNotImplemented {
				t.Errorf("the console at %s answered %d, want 501", ms.ManagementUri.WebUi, resp.StatusCode)
			}
		}
		pol, err := l.ManagementServers.GetIamPolicy(name).Do()
		if err != nil {
			t.Fatalf("getIamPolicy: %v", err)
		}
		pol.Bindings = []*backupdr.Binding{{Role: "roles/backupdr.viewer", Members: []string{"user:viewer@example.com"}}}
		if _, err := l.ManagementServers.SetIamPolicy(name, &backupdr.SetIamPolicyRequest{Policy: pol}).Do(); err != nil {
			t.Fatalf("setIamPolicy: %v", err)
		}
		if got, err := l.ManagementServers.GetIamPolicy(name).Do(); err != nil || len(got.Bindings) != 1 || got.Bindings[0].Role != "roles/backupdr.viewer" {
			t.Errorf("getIamPolicy after set: %+v %v", got, err)
		}
		if tp, err := l.ManagementServers.TestIamPermissions(name, &backupdr.TestIamPermissionsRequest{
			Permissions: []string{"backupdr.managementServers.get"}}).Do(); err != nil || len(tp.Permissions) != 1 {
			t.Errorf("testIamPermissions: %+v %v", tp, err)
		}
		if d := wait(l.ManagementServers.Delete(name).Do()); d.Error != nil {
			t.Errorf("delete: %+v", d.Error)
		}
		_, err = l.ManagementServers.Get(name).Do()
		wantBackupDRCode(t, "get after delete", err, http.StatusNotFound, "does not exist")

		// serviceConfig.initialize.
		us := "projects/" + project + "/locations/us"
		_, err = l.ServiceConfig.Initialize(us+"/serviceConfig", &backupdr.InitializeServiceRequest{ResourceType: "sqladmin.googleapis.com/Instance",
			CloudSqlInstanceInitializationConfig: &backupdr.CloudSqlInstanceInitializationConfig{Edition: "ENTERPRISE_PLUS"}}).Do()
		wantBackupDRCode(t, "a multi-region without backupPlanLocation", err, http.StatusBadRequest, "backupPlanLocation")
		_, err = l.ServiceConfig.Initialize(loc+"/serviceConfig", &backupdr.InitializeServiceRequest{ResourceType: "sqladmin.googleapis.com/Instance"}).Do()
		wantBackupDRCode(t, "Cloud SQL without an edition", err, http.StatusBadRequest, "edition")
		req := &backupdr.InitializeServiceRequest{ResourceType: "sqladmin.googleapis.com/Instance", BackupPlanLocation: "us-central1",
			CloudSqlInstanceInitializationConfig: &backupdr.CloudSqlInstanceInitializationConfig{Edition: "ENTERPRISE_PLUS"}}
		vop := wait(l.ServiceConfig.Initialize(us+"/serviceConfig", &backupdr.InitializeServiceRequest{ResourceType: req.ResourceType,
			BackupPlanLocation: "us-central1", CloudSqlInstanceInitializationConfig: req.CloudSqlInstanceInitializationConfig, ValidateOnly: true}).Do())
		planName := loc + "/backupPlans/default-csql-instance-ep-plan-us-central1-bv-us"
		vaultName := us + "/backupVaults/default-backup-vault-us"
		if vop.Error != nil {
			t.Fatalf("validateOnly: %+v", vop.Error)
		}
		if _, err := l.BackupPlans.Get(planName).Do(); err == nil {
			t.Fatalf("validateOnly made the plan")
		}
		iop := wait(l.ServiceConfig.Initialize(us+"/serviceConfig", req).Do())
		defer func() {
			wait(l.BackupPlans.Delete(planName).Do())
			wait(l.BackupVaults.Delete(vaultName).Force(true).Do())
		}()
		if iop.Error != nil || !strings.Contains(string(iop.Response), planName) || !strings.Contains(string(iop.Response), vaultName) {
			t.Fatalf("initialize: %s %+v", iop.Response, iop.Error)
		}
		p, err := l.BackupPlans.Get(planName).Do()
		if err != nil || p.BackupVault != vaultName || len(p.BackupRules) != 1 || p.BackupRules[0].BackupRetentionDays != 8 ||
			p.BackupRules[0].StandardSchedule.RecurrenceType != "DAILY" || p.BackupRules[0].StandardSchedule.BackupWindow.EndHourOfDay != 6 ||
			p.BackupRules[0].StandardSchedule.TimeZone != "America/Chicago" {
			t.Fatalf("the default plan: %+v %v", p, err)
		}
		if v, err := l.BackupVaults.Get(vaultName).Do(); err != nil || v.BackupMinimumEnforcedRetentionDuration != "86400s" {
			t.Errorf("the default vault: %+v %v", v, err)
		}
		if again := wait(l.ServiceConfig.Initialize(us+"/serviceConfig", req).Do()); again.Error != nil || !strings.Contains(string(again.Response), planName) {
			t.Errorf("initialize again: %s %+v", again.Response, again.Error)
		}
		instance := ""
		switch {
		case os.Getenv(EnvCloudSQL) != "":
			instance = "postgres"
		case os.Getenv(EnvMySQL) != "":
			instance = "mysql"
		}
		if instance == "" {
			return
		}
		assoc := loc + "/backupPlanAssociations/" + fmt.Sprintf("defa-%d", n)
		aop := wait(l.BackupPlanAssociations.Create(loc, &backupdr.BackupPlanAssociation{BackupPlan: planName,
			Resource: "projects/" + project + "/instances/" + instance, ResourceType: "sqladmin.googleapis.com/Instance"}).
			BackupPlanAssociationId(fmt.Sprintf("defa-%d", n)).Do())
		if aop.Error != nil {
			t.Fatalf("an association with the default plan: %+v", aop.Error)
		}
		wait(l.BackupPlanAssociations.Delete(assoc).Do())
	})

	t.Run("gcloud", func(t *testing.T) {
		wait := backupDRWaiter(t, bdr)
		g := newGcloudSession(t, h)
		id := fmt.Sprintf("gms-%d", n)
		h := h.For(t)
		if g.project != project {
			backupDRConnectDefault(t, h, g.project)
		}
		flags := []string{"--location", "us-central1", "--project", g.project, "--quiet"}
		run := func(args ...string) string {
			t.Helper()
			out, err := g.run(nil, append(append([]string{"backup-dr"}, args...), flags...)...)
			if err != nil {
				t.Fatalf("gcloud backup-dr %s: %v\n%s", strings.Join(args, " "), err, out)
			}
			return out
		}
		run("management-servers", "create", id, "--network", network)
		defer g.run(nil, append([]string{"backup-dr", "management-servers", "delete", id}, flags...)...)
		if out := run("management-servers", "describe", id, "--format", "value(state,type)"); !strings.Contains(out, "READY") || !strings.Contains(out, "BACKUP_RESTORE") {
			t.Errorf("management-servers describe: %s", out)
		}
		if out := run("management-servers", "list", "--format", "value(name)"); !strings.Contains(out, id) {
			t.Errorf("management-servers list: %s", out)
		}
		run("management-servers", "delete", id)
		run("service-config", "init", "--resource-type", "compute.googleapis.com/Instance")
		plan := "projects/" + g.project + "/locations/us-central1/backupPlans/default-compute-instance-plan-us-central1"
		defer func() {
			wait(l.BackupPlans.Delete(plan).Do())
			wait(l.BackupVaults.Delete("projects/" + g.project + "/locations/us-central1/backupVaults/default-backup-vault-us-central1").Force(true).Do())
		}()
		if p, err := l.BackupPlans.Get(plan).Do(); err != nil || p.BackupRules[0].BackupRetentionDays != 14 {
			t.Errorf("the default Compute Engine plan: %+v %v", p, err)
		}
	})

	t.Run("terraform", func(t *testing.T) {
		wait := backupDRWaiter(t, bdr)
		m := newTFModule(t)
		id := fmt.Sprintf("tfms-%d", n)
		h := h.For(t)
		if m.project != project {
			backupDRConnectDefault(t, h, m.project)
		}
		m.write(fmt.Sprintf(`
resource "google_backup_dr_management_server" "ms" {
  project  = %[1]q
  location = "us-central1"
  name     = %[2]q
  type     = "BACKUP_RESTORE"
  networks {
    network      = %[3]q
    peering_mode = "PRIVATE_SERVICE_ACCESS"
  }
}
resource "google_backup_dr_service_config" "filestore" {
  project       = %[1]q
  location      = "us-central1"
  resource_type = "file.googleapis.com/Instance"
}
`, m.project, id, "projects/"+m.project+"/global/networks/default"))
		m.must("init", "-input=false", "-no-color")
		m.apply()
		plan := "projects/" + m.project + "/locations/us-central1/backupPlans/default-filestore-plan-us-central1"
		defer func() {
			wait(l.BackupPlans.Delete(plan).Do())
			wait(l.BackupVaults.Delete("projects/" + m.project + "/locations/us-central1/backupVaults/default-backup-vault-us-central1").Force(true).Do())
		}()
		if ms, err := l.ManagementServers.Get("projects/" + m.project + "/locations/us-central1/managementServers/" + id).Do(); err != nil || ms.State != "READY" {
			t.Errorf("the management server Terraform made: %+v %v", ms, err)
		}
		if _, err := l.BackupPlans.Get(plan).Do(); err != nil {
			t.Errorf("the default Filestore plan: %v", err)
		}
		m.planClean()
		m.must("destroy", "-auto-approve", "-input=false", "-no-color")
		if _, err := l.ManagementServers.Get("projects/" + m.project + "/locations/us-central1/managementServers/" + id).Do(); err == nil {
			t.Errorf("the management server survived destroy")
		}
	})
}
