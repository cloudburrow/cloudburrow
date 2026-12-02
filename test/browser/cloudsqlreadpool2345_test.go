//go:build browser

package browser

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/chromedp/chromedp"
	"github.com/chromedp/chromedp/kb"
	sqladmin "google.golang.org/api/sqladmin/v1"
)

// openReadPoolActionJS clicks the page's tabs until label's action button
// shows, and clicks it: Create read pool and Edit read pool are on an
// instance's replica section.
func openReadPoolActionJS(label string) string {
	return fmt.Sprintf(`(() => { const want = %q;
		const find = () => [...document.querySelectorAll("#view .page-actions button, #view .section-actions button")].find((b) => b.textContent.trim() === want && b.getClientRects().length);
		let b = find();
		for (const t of document.querySelectorAll("#view .tab-strip:not(.sub-tab-strip) [role=tab]")) { if (b) break; t.click(); b = find(); }
		b.click(); })()`, label)
}

// TestCloudSQLConsoleReadPoolConnections (#2345), in the sql shard: on an Enterprise Plus PostgreSQL primary's page, Create read pool
// with Enable Private Service Connect (an allowed consumer project) and
// Enable managed connection pooling makes a READ_POOL_INSTANCE the API
// answers with pscConfig enabled, connectionPoolConfig enabled and its
// node's own service attachment; the pool's Read pool nodes page lists
// the node's service attachment; Edit read pool shows pooling on, and
// turning it off is answered by the API. Its keyboard subtest reaches Read
// pool nodes by Tab and the arrow keys, and Create read pool's fields
// by Tab, with Space checking Private Service Connect, which reveals its
// projects field; its WCAG subtest audits the primary's page, the Create
// read pool and Edit read pool dialogs and Read pool nodes.
func TestCloudSQLConsoleReadPoolConnections(t *testing.T) {
	needService(t, "cloudsql-instances")
	svc := sqlAdminSDK(t)
	project := servedProject(t)
	suffix := time.Now().UnixNano() % 1e6
	prim, pool := fmt.Sprintf("browser-rpcp-%d", suffix), fmt.Sprintf("browser-rpc-%d", suffix)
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

	q := "?project=" + project
	primPage, poolPage := "/cloudsql-instances/"+prim+q, "/cloudsql-instances/"+pool+q
	p := open(t)
	p.navigate(primPage)
	where := p.findAction("Create read pool")
	p.clickText(where, "Create read pool")
	p.waitFor(`document.querySelector(".modal.is-open #f-pool") !== null`)
	// Private Service Connect's projects show only once it is checked.
	var shown bool
	p.eval(`(() => { const f = document.querySelector(".modal.is-open #f-pscAllowedProjects"); return !!f && f.getClientRects().length > 0; })()`, &shown)
	if shown {
		t.Error("Allowed consumer projects shows with Private Service Connect off")
	}
	p.setField(".modal.is-open #f-pool", pool)
	p.setField(".modal.is-open #f-nodeCount", "1")
	p.setField(".modal.is-open #f-psc", "true")
	p.waitFor(`document.querySelector(".modal.is-open #f-pscAllowedProjects").getClientRects().length > 0`)
	p.setField(".modal.is-open #f-pscAllowedProjects", project)
	p.setField(".modal.is-open #f-pooling", "true")
	p.run(chromedp.Click(chromedp.CSS(`.modal.is-open button[type="submit"]`)))
	p.waitFor(`document.querySelector(".modal") === null`)
	var attachment string
	waitSQLInstance(t, svc, project, pool, "a RUNNABLE read pool with Private Service Connect and pooling", func(in *sqladmin.DatabaseInstance) bool {
		ok := in.InstanceType == "READ_POOL_INSTANCE" && in.State == "RUNNABLE" && len(in.Nodes) == 1 && in.Nodes[0].State == "RUNNABLE" &&
			in.Settings.IpConfiguration != nil && in.Settings.IpConfiguration.PscConfig != nil && in.Settings.IpConfiguration.PscConfig.PscEnabled &&
			strings.Join(in.Settings.IpConfiguration.PscConfig.AllowedConsumerProjects, ",") == project &&
			in.Settings.ConnectionPoolConfig != nil && in.Settings.ConnectionPoolConfig.ConnectionPoolingEnabled &&
			in.Nodes[0].PscServiceAttachmentLink != ""
		if ok {
			attachment = in.Nodes[0].PscServiceAttachmentLink
		}
		return ok
	})
	nodesReady := settled + ` && document.querySelector("#view").innerText.includes(` + fmt.Sprintf("%q", attachment) + `)`
	p.navigate(poolPage)
	p.clickText("#view [role=tab]", "Read pool nodes")
	p.waitFor(nodesReady)
	p.waitFor(`document.querySelector("#view").innerText.includes("Service attachment")`)

	where = p.findAction("Edit read pool")
	p.clickText(where, "Edit read pool")
	p.waitFor(`document.querySelector(".modal.is-open #f-pooling") !== null`)
	var on bool
	p.eval(`document.querySelector(".modal.is-open #f-pooling").checked`, &on)
	if !on {
		t.Error("Edit read pool shows managed connection pooling off on a pool with it on")
	}
	p.setField(".modal.is-open #f-pooling", "false")
	p.run(chromedp.Click(chromedp.CSS(`.modal.is-open button[type="submit"]`)))
	p.waitFor(`document.querySelector(".modal") === null`)
	waitSQLInstance(t, svc, project, pool, "pooling turned off", func(in *sqladmin.DatabaseInstance) bool {
		return in.State == "RUNNABLE" && (in.Settings.ConnectionPoolConfig == nil || !in.Settings.ConnectionPoolConfig.ConnectionPoolingEnabled) &&
			len(in.Nodes) == 1 && in.Nodes[0].State == "RUNNABLE"
	})
	// A read pool stays RUNNABLE while its nodes start again without the
	// pooler (#1524), so the patch is done only when its operation is: the
	// subtests below opened the pool's Cloud SQL Studio, whose sign-in
	// options read the node, while its server was still being replaced
	// (main CI 46831933133: 400 on call=options).
	waitLatestSQLOp(t, svc, project, pool, "UPDATE")

	t.Run("keyboard", func(t *testing.T) {
		parent := p.t
		p.t = t
		defer func() { p.t = parent }()
		// Tab reaches the tab strip's selected tab (a roving tabindex, as
		// Google's), the arrow keys select Read pool nodes, Enter keeps it.
		p.navigate(poolPage)
		p.waitFor(settled + ` && [...document.querySelectorAll("#view [role=tab]")].some((a) => a.textContent.trim() === "Read pool nodes")`)
		p.tabTo(`a.getAttribute("role") === "tab" && a.getAttribute("aria-selected") === "true"`)
		// Cloud SQL's instance page is a side nav, a vertical tablist.
		var vertical bool
		p.eval(`document.activeElement.closest("[role=tablist]").getAttribute("aria-orientation") === "vertical"`, &vertical)
		next := kb.ArrowRight
		if vertical {
			next = kb.ArrowDown
		}
		for i := 0; i < 20; i++ {
			var at bool
			p.eval(`document.activeElement.textContent.trim() === "Read pool nodes"`, &at)
			if at {
				break
			}
			p.run(chromedp.KeyEvent(next))
		}
		p.run(chromedp.KeyEvent(kb.Enter))
		p.waitFor(nodesReady)
		// Create read pool's Private Service Connect by Tab and Space.
		p.navigate(primPage)
		p.waitFor(settled)
		p.eval(`(async () => { `+openReadPoolActionJS("Create read pool")+`; return true; })()`, nil, awaitPromise)
		p.waitFor(`document.querySelector(".modal.is-open #f-psc") !== null`)
		p.tabTo(`a.id === "f-psc"`)
		p.run(chromedp.KeyEvent(" "))
		p.waitFor(`document.querySelector(".modal.is-open #f-psc").checked && document.querySelector(".modal.is-open #f-pscAllowedProjects").getClientRects().length > 0`)
		p.tabTo(`a.id === "f-pscAllowedProjects"`)
		p.tabTo(`a.id === "f-pooling"`)
		p.run(chromedp.KeyEvent(kb.Escape))
		p.waitFor(`document.querySelector(".modal.is-open") === null`)
	})

	t.Run("WCAG", func(t *testing.T) {
		poolReady := settled + ` && [...document.querySelectorAll("#view .page-actions button, #view [role=tab]")].length > 0`
		auditScreens(t, []a11yPage{
			{"read pool's primary", primPage, settled, ""},
			{"create read pool dialog", primPage, settled, openReadPoolActionJS("Create read pool")},
			{"edit read pool dialog", poolPage, poolReady, openReadPoolActionJS("Edit read pool")},
			{"read pool nodes", "/cloudsql-instances/" + pool + q + "&tab=read-pool-nodes", nodesReady, ""},
		})
	})
}
