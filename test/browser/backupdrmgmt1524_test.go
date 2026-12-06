//go:build browser

package browser

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	backupdr "google.golang.org/api/backupdr/v1"
	"google.golang.org/api/option"
)

// TestBackupDRManagementServerAndDefaultPlanThroughThePage1524 (#1524):
// on the Backup and DR Overview, Set up management server makes the
// project's management server, which backupdr/v1's get answers READY with
// its network; Show management server lists it; Delete management server
// removes it;
// and Apply default backup plan makes Google's default Compute Engine plan
// (serviceConfig.initialize), which the client reads back.
func TestBackupDRManagementServerAndDefaultPlanThroughThePage1524(t *testing.T) {
	needService(t, "backupdr")
	needService(t, "hierarchy")
	bdr, err := backupdr.NewService(context.Background(), option.WithEndpoint("http://"+endpoint(t, envBackupDR)+"/"),
		option.WithoutAuthentication(), option.WithHTTPClient(http.DefaultClient))
	if err != nil {
		t.Fatal(err)
	}
	n := time.Now().UnixNano() % 1e6
	project := fmt.Sprintf("cb-browser-bdrms-%d", n)
	if code, body := consoleDo(t, http.MethodPost, "/api/resources/projects", `{"projectId":"`+project+`","parent":"organizations/100000000001"}`); code != http.StatusOK {
		t.Fatalf("register project %s = %d: %s", project, code, body)
	}
	t.Cleanup(func() { consoleDo(t, http.MethodDelete, "/api/resources/projects?name="+project, "") })
	loc := "projects/" + project + "/locations/us-central1"
	name := loc + "/managementServers/ms-page"
	// The management server's PRIVATE_SERVICE_ACCESS network needs its
	// Service Networking connection where Compute Engine is served
	// (#2488): Create connection on the VPC network page. default is an
	// auto mode network, so the allocated range stays outside
	// 10.128.0.0/9, which Google keeps for auto mode subnets
	// (asia-southeast3's is 10.232.0.0/20).
	psaConnectThroughTheConsole(t, project, "default", "br-bdr-psa", "10.41.0.0", "16")

	p := open(t)
	p.navigate("/backupdr-overview?project=" + project)
	rows := p.listAction("mscreate", map[string]string{"id": "ms-page", "location": "us-central1", "network": "default"})
	ms, err := bdr.Projects.Locations.ManagementServers.Get(name).Do()
	if err != nil || ms.State != "READY" || len(ms.Networks) != 1 || ms.Networks[0].PeeringMode != "PRIVATE_SERVICE_ACCESS" {
		t.Fatalf("the management server Set up management server made: %+v %v", ms, err)
	}
	if !strings.Contains(rows, "ms-page") || !strings.Contains(rows, "READY") {
		t.Errorf("Set up management server answered %q", rows)
	}
	if rows := p.listAction("msshow", map[string]string{"location": "us-central1"}); !strings.Contains(rows, "ms-page") || !strings.Contains(rows, "us-central1") {
		t.Errorf("Show management server answered %q", rows)
	}
	rows = p.listAction("msdelete", map[string]string{"id": "ms-page", "location": "us-central1"})
	if _, err := bdr.Projects.Locations.ManagementServers.Get(name).Do(); err == nil || strings.Contains(rows, "ms-page") {
		t.Errorf("after Delete management server: get %v, rows %q", err, rows)
	}

	rows = p.listAction("defaultplan", map[string]string{"type": "compute.googleapis.com/Instance", "location": "us-central1"})
	plan := loc + "/backupPlans/default-compute-instance-plan-us-central1"
	t.Cleanup(func() {
		_, _ = bdr.Projects.Locations.BackupPlans.Delete(plan).Do()
		_, _ = bdr.Projects.Locations.BackupVaults.Delete(loc + "/backupVaults/default-backup-vault-us-central1").Force(true).Do()
	})
	got, err := bdr.Projects.Locations.BackupPlans.Get(plan).Do()
	if err != nil || len(got.BackupRules) != 1 || got.BackupRules[0].BackupRetentionDays != 14 || got.BackupRules[0].StandardSchedule.RecurrenceType != "DAILY" {
		t.Fatalf("the default plan Apply default backup plan made: %+v %v", got, err)
	}
	if !strings.Contains(rows, "default-compute-instance-plan-us-central1") || !strings.Contains(rows, "default-backup-vault-us-central1") {
		t.Errorf("Apply default backup plan answered %q", rows)
	}
}
