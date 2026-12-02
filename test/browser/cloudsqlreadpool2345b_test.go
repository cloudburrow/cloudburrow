//go:build browser

package browser

import (
	"fmt"
	"testing"
	"time"

	sqladmin "google.golang.org/api/sqladmin/v1"
)

// TestCloudSQLConsoleReadPoolOperations (#2345), in the sql shard: a read
// pool made through the official Go client shows, on its Operations page,
// its create as a CREATE_READ_POOL operation (the type the Admin API
// answers for a read pool's create, which a repair's REPAIR_READ_POOL
// operation joins there), and its Read pool nodes page each node RUNNABLE.
func TestCloudSQLConsoleReadPoolOperations(t *testing.T) {
	needService(t, "cloudsql-instances")
	svc := sqlAdminSDK(t)
	project := servedProject(t)
	suffix := time.Now().UnixNano() % 1e6
	prim, pool := fmt.Sprintf("browser-rpo-p-%d", suffix), fmt.Sprintf("browser-rpo-%d", suffix)
	op, err := svc.Instances.Insert(project, &sqladmin.DatabaseInstance{Name: prim, DatabaseVersion: "POSTGRES_17", RootPassword: "Root-pass1",
		Settings: &sqladmin.Settings{Tier: "db-perf-optimized-N-2", Edition: "ENTERPRISE_PLUS"}}).Do()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		for _, n := range []string{pool, prim} {
			if d, err := svc.Instances.Delete(project, n).Do(); err == nil {
				waitSQL(t, svc, project, d, 5*time.Minute)
			}
		}
	})
	waitSQL(t, svc, project, op, 10*time.Minute)
	op, err = svc.Instances.Insert(project, &sqladmin.DatabaseInstance{Name: pool, MasterInstanceName: prim, InstanceType: "READ_POOL_INSTANCE",
		NodeCount: 1, Settings: &sqladmin.Settings{Tier: "db-perf-optimized-N-2", Edition: "ENTERPRISE_PLUS"}}).Do()
	if err != nil {
		t.Fatal(err)
	}
	waitSQL(t, svc, project, op, 10*time.Minute)
	waitSQLInstance(t, svc, project, pool, "a RUNNABLE read pool with one node", func(in *sqladmin.DatabaseInstance) bool {
		return in.State == "RUNNABLE" && len(in.Nodes) == 1 && in.Nodes[0].State == "RUNNABLE"
	})

	p := open(t)
	page := "/cloudsql-instances/" + pool + "?project=" + project
	p.navigate(page)
	p.clickText("#view [role=tab]", "Operations")
	p.waitFor(`document.querySelector("#view").innerText.includes("CREATE_READ_POOL")`)
	p.navigate(page)
	p.clickText("#view [role=tab]", "Read pool nodes")
	p.waitFor(`document.querySelector("#view").innerText.includes(` + fmt.Sprintf("%q", pool+"-node-01") + `)`)
	p.waitFor(`document.querySelector("#view").innerText.includes("RUNNABLE")`)
}
