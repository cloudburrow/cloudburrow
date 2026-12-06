//go:build browser

package browser

import (
	"fmt"
	"testing"
	"time"

	sqladmin "google.golang.org/api/sqladmin/v1"
)

// TestCloudSQLUpgradeEditionThroughThePage2550 (#2550), in the sql shard.
// An Enterprise POSTGRES_15 instance with point-in-time recovery, its log
// on DISK: its page offers Edit's Upgrade edition, whose dialog (Machine
// type, Enable data cache) meets WCAG 2.1 AA; submitted, and confirmed by
// the instance ID typed back, it patches the instance to Enterprise Plus
// on the chosen machine type, and the upgrade switches the log to Cloud
// Storage (SWITCHING_TO_CLOUD_STORAGE), so the page then offers neither
// Upgrade edition nor Switch transaction logs to Cloud Storage.
func TestCloudSQLUpgradeEditionThroughThePage2550(t *testing.T) {
	needService(t, "cloudsql-instances")
	svc := sqlAdminSDK(t)
	project := servedProject(t)
	name := fmt.Sprintf("browser-ed-%d", time.Now().UnixNano()%1e6)
	createSQL(t, svc, project, &sqladmin.DatabaseInstance{Name: name, DatabaseVersion: "POSTGRES_15", RootPassword: "Root-pass1",
		Settings: &sqladmin.Settings{Tier: "db-custom-1-3840", Edition: "ENTERPRISE", BackupConfiguration: &sqladmin.BackupConfiguration{
			Enabled: true, StartTime: "03:00", PointInTimeRecoveryEnabled: true, TransactionLogRetentionDays: 2}}})
	waitSQLInstance(t, svc, project, name, "on DISK", func(in *sqladmin.DatabaseInstance) bool {
		return in.State == "RUNNABLE" && in.Settings.BackupConfiguration.TransactionalLogStorageState == "DISK"
	})

	page := "/cloudsql-instances/" + name + "?project=" + project
	upgrade := `[...document.querySelectorAll("#view .page-actions button")].find((b) => b.textContent.trim() === "Upgrade edition")`
	auditScreens(t, []a11yPage{
		{"Cloud SQL upgrade edition dialog", page, settled + ` && ` + upgrade + ` !== undefined`, upgrade + `.click()`},
	})

	p := open(t)
	p.navigate(page)
	p.waitFor(settled)
	p.pageActionWithin("Upgrade edition", map[string]string{"tier": "db-perf-optimized-N-4", "dataCache": "true"}, name, 5*time.Minute)
	waitSQLInstance(t, svc, project, name, "upgraded to Enterprise Plus", func(in *sqladmin.DatabaseInstance) bool {
		return in.State == "RUNNABLE" && in.Settings.Edition == "ENTERPRISE_PLUS" && in.Settings.Tier == "db-perf-optimized-N-4" &&
			in.Settings.BackupConfiguration.TransactionalLogStorageState == "SWITCHING_TO_CLOUD_STORAGE"
	})
	p.navigate(page)
	p.waitFor(settled + ` && document.querySelector("#view").textContent.includes("SWITCHING_TO_CLOUD_STORAGE")`)
	var offered bool
	p.eval(`[...document.querySelectorAll("#view button")].some((b) => ["Upgrade edition", "Switch transaction logs to Cloud Storage"].includes(b.textContent.trim()))`, &offered)
	if offered {
		t.Error("the upgraded instance still offers Upgrade edition or the switch")
	}
}
