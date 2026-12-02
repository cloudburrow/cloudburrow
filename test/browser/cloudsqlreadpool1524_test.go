//go:build browser

package browser

import (
	"fmt"
	"testing"
	"time"

	"github.com/chromedp/chromedp"
	sqladmin "google.golang.org/api/sqladmin/v1"
)

// TestCloudSQLConsoleReadPool (#1524), in the sql shard: on an Enterprise
// Plus PostgreSQL primary's page, Create read pool with one node makes a
// READ_POOL_INSTANCE the API answers with its node; the pool's page lists
// that node on its Read pool nodes page and offers none of what Google
// refuses on a pool (Restart, Clone, Export, Import, Upgrade); and Edit read pool's Node count scales
// it to two, which the API answers with two nodes.
func TestCloudSQLConsoleReadPool(t *testing.T) {
	needService(t, "cloudsql-instances")
	svc := sqlAdminSDK(t)
	project := servedProject(t)
	suffix := time.Now().UnixNano() % 1e6
	prim, pool := fmt.Sprintf("browser-rpp-%d", suffix), fmt.Sprintf("browser-rp-%d", suffix)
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

	p := open(t)
	p.navigate("/cloudsql-instances/" + prim + "?project=" + project)
	where := p.findAction("Create read pool")
	p.clickText(where, "Create read pool")
	p.waitFor(`document.querySelector(".modal.is-open #f-pool") !== null`)
	p.setField(".modal.is-open #f-pool", pool)
	p.setField(".modal.is-open #f-nodeCount", "1")
	p.run(chromedp.Click(chromedp.CSS(`.modal.is-open button[type="submit"]`)))
	p.waitFor(`document.querySelector(".modal") === null`)
	waitSQLInstance(t, svc, project, pool, "a RUNNABLE read pool with one node", func(in *sqladmin.DatabaseInstance) bool {
		return in.InstanceType == "READ_POOL_INSTANCE" && in.State == "RUNNABLE" && len(in.Nodes) == 1 && in.Nodes[0].State == "RUNNABLE"
	})

	page := "/cloudsql-instances/" + pool + "?project=" + project
	nodesShown := func(node string) {
		t.Helper()
		p.navigate(page)
		p.clickText("#view [role=tab]", "Read pool nodes")
		p.waitFor(`document.querySelector("#view").innerText.includes(` + fmt.Sprintf("%q", node) + `)`)
	}
	nodesShown(pool + "-node-01")
	// What Google does not support on a read pool is not offered.
	p.navigate(page)
	p.waitFor(`[...document.querySelectorAll("#view .page-actions button")].some((b) => b.textContent.trim() === "Delete")`)
	var offered []string
	p.eval(`[...document.querySelectorAll("#view .page-actions button, #view .section-actions button")].map((b) => b.textContent.trim())`, &offered)
	for _, refused := range []string{"Restart", "Clone", "Export", "Import", "Upgrade", "Promote replica"} {
		for _, o := range offered {
			if o == refused {
				t.Errorf("the pool's page offers %s", refused)
			}
		}
	}
	where = p.findAction("Edit read pool")
	p.clickText(where, "Edit read pool")
	p.waitFor(`document.querySelector(".modal.is-open #f-nodeCount") !== null`)
	var count string
	p.eval(`document.querySelector(".modal.is-open #f-nodeCount").value`, &count)
	if count != "1" {
		t.Errorf("Edit read pool's Node count starts at %q, want 1", count)
	}
	p.setField(".modal.is-open #f-nodeCount", "2")
	p.run(chromedp.Click(chromedp.CSS(`.modal.is-open button[type="submit"]`)))
	p.waitFor(`document.querySelector(".modal") === null`)
	waitSQLInstance(t, svc, project, pool, "two RUNNABLE nodes", func(in *sqladmin.DatabaseInstance) bool {
		return in.NodeCount == 2 && len(in.Nodes) == 2 && in.Nodes[1].State == "RUNNABLE" && in.State == "RUNNABLE"
	})
	nodesShown(pool + "-node-02")
}
