//go:build browser

package browser

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/bigtable"
	"github.com/chromedp/chromedp"
	"github.com/chromedp/chromedp/kb"
)

// Manage queries from every database Studio (#2347). Google's how-to pages
// for Spanner, Bigtable, Cloud SQL and AlloyDB Studio each say the same
// (<https://docs.cloud.google.com/bigtable/docs/create-manage-saved-queries>,
// <https://docs.cloud.google.com/sql/docs/postgres/create-manage-saved-queries>,
// <https://docs.cloud.google.com/alloydb/docs/create-manage-saved-queries>,
// read 2026-11-30): in the Explorer pane's Queries section, "Click View
// actions next to a saved query. Then, click Manage queries. The Saved
// queries page opens. This page lists all the saved queries in this
// project, including saved queries for other Google Cloud products";
// "a saved query is a child of a project".

// studioSaveQuery saves a query through the call a Studio's Save query
// dialog makes (POST /api/studio/{service}?call=savequery), as the page
// does, and returns its ID.
func studioSaveQuery(t *testing.T, service, project string, body map[string]any) string {
	t.Helper()
	b, _ := json.Marshal(body)
	code, out := consoleDo(t, http.MethodPost, "/api/studio/"+service+"?project="+url.QueryEscape(project)+"&call=savequery", string(b))
	var q struct{ ID, Product string }
	if code != http.StatusOK || json.Unmarshal([]byte(out), &q) != nil || q.ID == "" {
		t.Fatalf("savequery through %s = %d: %s", service, code, out)
	}
	return q.ID
}

// savedQueriesRows are the Saved queries page's rows: each one's name,
// product and region.
func savedQueriesRows(p *tab) []string {
	var rows []string
	p.eval(`[...document.querySelectorAll("#saved-queries-table tbody tr")].map((r) =>
		[...r.querySelectorAll("td")].slice(0, 3).map((c) => c.textContent).join("/"))`, &rows)
	return rows
}

// dbStudioManageQueries (#2347) is a signed-in Cloud SQL or AlloyDB
// Studio's saved query, name, in its Explorer's Queries section: a click
// opens it in a new editor tab; View actions has Open query, Manage queries
// and Delete query; Manage queries opens the project's Saved queries page,
// which lists it as product's; Delete query in the Studio deletes it, and
// the page no longer lists it. The Studio's View actions are used from
// the keyboard, and the Studio with the menu open and the Saved queries
// page meet WCAG 2.1 AA.
func dbStudioManageQueries(t *testing.T, p *tab, page, product, database, user, password, name, sql string) {
	t.Helper()
	project := currentProjectOf(p)
	// Google's section is Queries.
	var summary string
	p.eval(`document.querySelector("#dbs-explorer-saved summary").textContent`, &summary)
	if !strings.HasPrefix(summary, "Queries (") {
		t.Errorf("the Explorer's saved queries section is %q; want Google's Queries", summary)
	}
	// Its View actions, by its name: the project may hold another Studio
	// test's.
	openMenu := fmt.Sprintf(`(() => { document.querySelector(%s).click(); return true })()`,
		jsString(`#dbs-explorer-saved [aria-label="View actions for `+name+`"]`))
	// A click opens it in a new editor tab.
	p.eval(`document.querySelector("#dbs-editor").value = ""; true`, nil)
	p.eval(openMenu, nil)
	var items []string
	p.eval(`[...document.querySelectorAll(".bq-menu:not([hidden]) [role=menuitem]")].map((b) => b.textContent.trim())`, &items)
	if strings.Join(items, ",") != "Open query,Manage queries,Delete query" {
		t.Errorf("a saved query's View actions are %v; want Open query, Manage queries and Delete query", items)
	}
	p.clickText(".bq-menu:not([hidden]) button", "Open query")
	p.waitFor(`document.querySelector("#dbs-editor").value === ` + jsString(sql))

	// Manage queries: the Saved queries page, which lists it as product's.
	p.eval(openMenu, nil)
	p.clickText(".bq-menu:not([hidden]) button", "Manage queries")
	p.waitFor(fmt.Sprintf(`location.pathname === "/saved-queries" && [...document.querySelectorAll("#saved-queries-table tr")].some((r) => r.dataset.query === %s)`, jsString(name)))
	if got := savedQueriesRows(p); !contains(got, name+"/"+product+"/Default") {
		t.Errorf("the Saved queries page lists %v; want %s as %s's", got, name, product)
	}

	t.Run("keyboard", func(t *testing.T) {
		k := open(t)
		k.run(reducedMotion())
		k.navigate(page)
		k.waitFor(`document.getElementById("dbs-signin-title") !== null && document.querySelector("#dbs-database option[value='` + database + `']") !== null`)
		k.dbStudioSignIn(database, user, password)
		k.waitFor(fmt.Sprintf(`[...document.querySelectorAll("#dbs-explorer-saved button")].some((b) => b.textContent === %q)`, name))
		// View actions, then Manage queries, by the keyboard.
		k.tabTo(fmt.Sprintf(`a.getAttribute("aria-label") === %q`, "View actions for "+name))
		k.run(chromedp.KeyEvent(kb.Enter))
		k.waitFor(`document.querySelector(".bq-menu:not([hidden])") !== null`)
		k.tabTo(`a.getAttribute("role") === "menuitem" && a.textContent.trim() === "Manage queries"`)
		k.run(chromedp.KeyEvent(kb.Enter))
		k.waitFor(fmt.Sprintf(`location.pathname === "/saved-queries" && [...document.querySelectorAll("#saved-queries-table tr")].some((r) => r.dataset.query === %s)`, jsString(name)))
	})

	menu := openMenu
	auditScreens(t, []a11yPage{
		{product + " Studio with a saved query's View actions", page, `document.getElementById("dbs-signin-title") !== null`,
			dbStudioSignInJS(database, user, password) + `;
			await new Promise((r) => { const end = Date.now() + 20000; const look = () =>
				(document.querySelector(` + jsString(`#dbs-explorer-saved [aria-label="View actions for `+name+`"]`) + `) || Date.now() > end) ? r() : setTimeout(look, 50); look(); });
			` + menu},
		{"The Saved queries page with " + product + "'s query", "/saved-queries?project=" + url.QueryEscape(project),
			settled + ` && document.querySelector("#saved-queries-table") !== null`, ""},
	})

	// Delete query, in the Studio: gone from Queries and from the page.
	d := open2(t, page, database, user, password, name)
	d.eval(openMenu, nil)
	d.clickText(".bq-menu:not([hidden]) button", "Delete query")
	d.waitFor(`document.querySelector(".modal.is-open #confirm-title")?.textContent === "Delete query"`)
	d.run(chromedp.Click(chromedp.CSS(`.modal.is-open button[type="submit"]`)))
	d.waitFor(fmt.Sprintf(`document.querySelector(".modal") === null && ![...document.querySelectorAll("#dbs-explorer-saved button")].some((b) => b.textContent === %q)`, name))
	d.navigate("/saved-queries?project=" + url.QueryEscape(project))
	d.waitFor(fmt.Sprintf(`document.querySelector("#saved-queries-empty") !== null || (document.querySelector("#saved-queries-table") !== null &&
		![...document.querySelectorAll("#saved-queries-table tr")].some((r) => r.dataset.query === %s))`, jsString(name)))
}

// open2 is a fresh tab signed in to the Studio at page, its saved query
// name listed.
func open2(t *testing.T, page, database, user, password, name string) *tab {
	t.Helper()
	d := open(t)
	d.navigate(page)
	d.dbStudioSignIn(database, user, password)
	d.waitFor(fmt.Sprintf(`[...document.querySelectorAll("#dbs-explorer-saved button")].some((b) => b.textContent === %q)`, name))
	return d
}

// currentProjectOf is the project in the tab's address.
func currentProjectOf(p *tab) string {
	var project string
	p.eval(`new URLSearchParams(location.search).get("project") || ""`, &project)
	return project
}

// TestCloudSQLSavedQueriesPageWithoutSpanner (#2347), in the sql shard,
// whose instance serves neither Spanner nor Bigtable: the Saved queries
// page is still served, as Google's is the project's. A Cloud SQL Studio
// and an AlloyDB Studio query, saved through the calls their Save query
// dialogs make, are both listed with their products; the product filter
// offers every Studio's; a search and a filter narrow the list; View shows
// the text read-only; the address #2342 gave the page leads to it; and
// the page is searched, filtered, viewed and a query deleted by the
// keyboard alone. The page meets WCAG 2.1 AA, with a query viewed.
func TestCloudSQLSavedQueriesPageWithoutSpanner(t *testing.T) {
	needService(t, "saved-queries")
	needService(t, "cloudsql-instances")
	needService(t, "alloydb")
	code, body := consoleDo(t, http.MethodGet, "/api/services", "")
	if code != http.StatusOK {
		t.Fatalf("list the console's services = %d: %s", code, body)
	}
	var services struct {
		Services []struct {
			ID string `json:"id"`
		}
	}
	if err := json.Unmarshal([]byte(body), &services); err != nil {
		t.Fatalf("decode the console's services: %v", err)
	}
	for _, s := range services.Services {
		if s.ID == "spanner" || s.ID == "bigtable-instances" {
			t.Skipf("this instance serves %s: the test holds the page on an instance without Spanner (the sql shard's)", s.ID)
		}
	}
	project := uniqueProject(t)
	studioSaveQuery(t, "cloudsql-instances", project, map[string]any{"instance": "pg", "name": "Invoices by month", "sql": "SELECT 1;"})
	studioSaveQuery(t, "alloydb", project, map[string]any{"instance": "projects/" + project + "/locations/us-central1/clusters/c1",
		"name": "Accounts overdue", "sql": "SELECT 2;"})
	page := "/saved-queries?project=" + url.QueryEscape(project)

	p := open(t)
	// #2342's address for the page leads to it.
	p.navigate("/spanner-saved-queries?project=" + url.QueryEscape(project))
	p.waitFor(`location.pathname === "/saved-queries" && document.querySelector("#saved-queries-table") !== null`)
	if got := strings.Join(savedQueriesRows(p), "|"); got != "Accounts overdue/AlloyDB/Default|Invoices by month/Cloud SQL/Default" {
		t.Errorf("the Saved queries page lists %s; want both Studios' queries, by name", got)
	}
	var products []string
	p.eval(`[...document.querySelectorAll("#saved-queries-product option")].map((o) => o.textContent)`, &products)
	if strings.Join(products, ",") != "All products,Spanner,Bigtable,Cloud SQL,AlloyDB" {
		t.Errorf("the product filter offers %v", products)
	}
	countOf := func() string {
		var c string
		p.eval(`document.querySelector("#saved-queries-count").textContent`, &c)
		return c
	}
	p.setField("#saved-queries-product", "AlloyDB")
	if c := countOf(); c != "1 of 2 saved queries" {
		t.Errorf("filtered to AlloyDB the page shows %q; want 1 of 2", c)
	}
	p.setField("#saved-queries-product", "")
	p.setField("#saved-queries-search", "invoices")
	if c := countOf(); c != "1 of 2 saved queries" {
		t.Errorf("searching invoices shows %q; want 1 of 2", c)
	}
	p.setField("#saved-queries-search", "")
	p.clickText("#saved-queries-table button.link-button", "Invoices by month")
	p.waitFor(`!document.querySelector("#saved-query-view").hidden`)
	var view struct {
		Product  string
		Text     string
		ReadOnly bool
	}
	p.eval(`(() => { const a = document.querySelector("#saved-query-view-text");
		return { Product: document.querySelector("#saved-query-view dd").textContent, Text: a.value, ReadOnly: a.readOnly }; })()`, &view)
	if view.Product != "Cloud SQL" || view.Text != "SELECT 1;" || !view.ReadOnly {
		t.Errorf("View shows %+v; want Cloud SQL's text, read-only", view)
	}

	t.Run("keyboard", func(t *testing.T) {
		k := open(t)
		k.run(reducedMotion())
		k.navigate(page)
		k.waitFor(`document.querySelector("#saved-queries-table tr[data-query='Accounts overdue']") !== null`)
		k.tabTo(`a.id === "saved-queries-search"`)
		k.run(chromedp.SendKeys(`#saved-queries-search`, "overdue"))
		k.waitFor(`document.querySelector("#saved-queries-count").textContent === "1 of 2 saved queries"`)
		// View query, then Close, by the keyboard.
		k.tabTo(`a.getAttribute("aria-label") === "View actions for Accounts overdue"`)
		k.run(chromedp.KeyEvent(kb.Enter))
		k.waitFor(`document.querySelector(".bq-menu:not([hidden])") !== null`)
		k.tabTo(`a.getAttribute("role") === "menuitem" && a.textContent.trim() === "View query"`)
		k.run(chromedp.KeyEvent(kb.Enter))
		k.waitFor(`!document.querySelector("#saved-query-view").hidden && document.activeElement?.id === "saved-query-view-close"`)
		k.run(chromedp.KeyEvent(kb.Enter))
		k.waitFor(`document.querySelector("#saved-query-view").hidden`)
		// Delete query, then Delete.
		k.tabTo(`a.getAttribute("aria-label") === "View actions for Accounts overdue"`)
		k.run(chromedp.KeyEvent(kb.Enter))
		k.waitFor(`document.querySelector(".bq-menu:not([hidden])") !== null`)
		k.tabTo(`a.getAttribute("role") === "menuitem" && a.textContent.trim() === "Delete query"`)
		k.run(chromedp.KeyEvent(kb.Enter))
		k.confirmOnlyDialog()
		k.tabTo(`a.classList.contains("danger") && a.closest(".modal.is-open") !== null`)
		k.run(chromedp.KeyEvent(kb.Enter))
		k.waitFor(`document.querySelector(".modal") === null && document.querySelector("#saved-queries-table tr[data-query='Accounts overdue']") === null`)
	})
	// AlloyDB Studio no longer lists it; Cloud SQL Studio still lists its own.
	for _, s := range []struct{ service, instance, want string }{
		{"alloydb", "projects/" + project + "/locations/us-central1/clusters/c1", ""},
		{"cloudsql-instances", "pg", "Invoices by month"},
	} {
		b, _ := json.Marshal(map[string]string{"instance": s.instance})
		code, out := consoleDo(t, http.MethodPost, "/api/studio/"+s.service+"?project="+url.QueryEscape(project)+"&call=savedqueries", string(b))
		var res struct{ Queries []struct{ Name string } }
		if code != http.StatusOK || json.Unmarshal([]byte(out), &res) != nil {
			t.Fatalf("%s savedqueries = %d: %s", s.service, code, out)
		}
		var names []string
		for _, q := range res.Queries {
			names = append(names, q.Name)
		}
		if strings.Join(names, ",") != s.want {
			t.Errorf("after the delete %s Studio lists %v; want %q", s.service, names, s.want)
		}
	}

	auditScreens(t, []a11yPage{
		{"The Saved queries page without Spanner", page, settled + ` && document.querySelector("#saved-queries-table") !== null`, ""},
		{"The Saved queries page viewing a query", page, settled + ` && document.querySelector("#saved-queries-table") !== null`,
			`(() => { document.querySelector("#saved-queries-table button.link-button").click(); return true })()`},
	})
}

// TestBigtableStudioManageQueries2347 (#2347), in the emulators shard:
// Bigtable Studio's Manage queries, drawn unavailable until #2347, opens
// the project's Saved queries page, which lists the Bigtable query with
// the project's Spanner Studio query (saved through the call Spanner
// Studio's Save query makes): every Studio's on one page. The page deletes
// the Bigtable query, and Bigtable Studio's Queries no longer lists it.
// Manage queries is reached by the keyboard alone, and the Studio with
// the View actions open meets WCAG 2.1 AA.
func TestBigtableStudioManageQueries2347(t *testing.T) {
	needService(t, "bigtable-instances")
	needService(t, "spanner")
	addr := strings.TrimPrefix(strings.TrimSpace(os.Getenv(envBigtable)), "http://")
	if addr == "" {
		t.Skipf("%s is not set: the instance is made through the admin API", envBigtable)
	}
	t.Setenv("BIGTABLE_EMULATOR_HOST", addr)
	ctx := context.Background()
	project := uniqueProject(t)
	iac, err := bigtable.NewInstanceAdminClient(ctx, project, instanceEmulator(t, "BIGTABLE_EMULATOR_HOST"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = iac.Close() })
	id := fmt.Sprintf("br-mq-%d", time.Now().UnixNano()%1e8)
	if err := iac.CreateInstance(ctx, &bigtable.InstanceConf{InstanceId: id, DisplayName: "Manage",
		ClusterId: id + "-c1", Zone: "us-central1-b", NumNodes: 1, StorageType: bigtable.SSD}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = iac.DeleteInstance(context.Background(), id) })
	admin, err := bigtable.NewAdminClient(ctx, project, id, instanceEmulator(t, "BIGTABLE_EMULATOR_HOST"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = admin.Close() })
	if err := admin.CreateTable(ctx, "orders"); err != nil {
		t.Fatal(err)
	}
	// Spanner Studio's query: a child of the project, so no database.
	studioSaveQuery(t, "spanner", project, map[string]any{"name": "Singers by name", "sql": "SELECT 1", "region": "europe-west1"})

	q := "?project=" + project
	studio := "/bigtable-instances/" + id + q + "&tab=studio"
	p := open(t)
	p.navigate(studio)
	p.waitFor(`document.querySelector("#bigtable-explorer-queries") !== null && document.querySelector("#bigtable-mode-editor") !== null`)
	p.run(chromedp.Click(chromedp.CSS(`#bigtable-mode-editor`)))
	p.waitFor(`document.querySelector("#bigtable-editor") !== null`)
	sql := "SELECT _key FROM orders LIMIT 1"
	setField(p, "#view", "bigtable-editor", sql)
	p.run(chromedp.Click(chromedp.CSS(`#bigtable-editor-save`)))
	p.waitFor(`document.querySelector(".modal.is-open #bigtable-save-name") !== null`)
	setField(p, ".modal.is-open", "bigtable-save-name", "Orders first")
	p.run(chromedp.Click(chromedp.CSS(`#bigtable-save-submit`)))
	p.waitFor(`document.querySelector(".modal") === null && [...document.querySelectorAll("#bigtable-explorer-queries button")].some((b) => b.textContent === "Orders first")`)
	// Only Bigtable's own are in its Queries section.
	var listed []string
	p.eval(`[...document.querySelectorAll("#bigtable-explorer-queries button.link-button")].map((b) => b.textContent)`, &listed)
	if strings.Join(listed, ",") != "Orders first" {
		t.Errorf("Bigtable Studio's Queries lists %v; want its own query only", listed)
	}

	// Manage queries: no longer unavailable, it opens the page.
	p.run(chromedp.Click(chromedp.CSS(`#bigtable-explorer-queries .bq-node-menu`)))
	var manage struct {
		Disabled bool
		Title    string
	}
	p.eval(`(() => { const b = [...document.querySelectorAll(".bq-menu:not([hidden]) button")].find((b) => b.textContent.trim() === "Manage queries");
		return { Disabled: b.disabled || b.getAttribute("aria-disabled") === "true", Title: b.title || "" }; })()`, &manage)
	if manage.Disabled {
		t.Errorf("Manage queries is drawn unavailable (%q)", manage.Title)
	}
	p.clickText(".bq-menu:not([hidden]) button", "Manage queries")
	p.waitFor(`location.pathname === "/saved-queries" && document.querySelector("#saved-queries-table tr[data-query='Orders first']") !== null`)
	if got := strings.Join(savedQueriesRows(p), "|"); got != "Orders first/Bigtable/Default|Singers by name/Spanner/europe-west1" {
		t.Errorf("the Saved queries page lists %s; want the Bigtable and the Spanner query", got)
	}

	t.Run("keyboard", func(t *testing.T) {
		k := open(t)
		k.run(reducedMotion())
		k.navigate(studio)
		k.waitFor(`[...document.querySelectorAll("#bigtable-explorer-queries button")].some((b) => b.textContent === "Orders first")`)
		k.tabTo(`a.getAttribute("aria-label") === "View actions for Orders first"`)
		k.run(chromedp.KeyEvent(kb.Enter))
		k.waitFor(`document.querySelector(".bq-menu:not([hidden])") !== null`)
		k.tabTo(`a.getAttribute("role") === "menuitem" && a.textContent.trim() === "Manage queries"`)
		k.run(chromedp.KeyEvent(kb.Enter))
		k.waitFor(`location.pathname === "/saved-queries" && document.querySelector("#saved-queries-table tr[data-query='Orders first']") !== null`)
	})

	auditScreens(t, []a11yPage{
		{"Bigtable Studio with a saved query's View actions", studio,
			settled + ` && [...document.querySelectorAll("#bigtable-explorer-queries button")].some((b) => b.textContent === "Orders first")`,
			`(() => { document.querySelector("#bigtable-explorer-queries .bq-node-menu").click(); return true })()`},
		{"The Saved queries page with Bigtable and Spanner queries", "/saved-queries" + q,
			settled + ` && document.querySelector("#saved-queries-table") !== null`, ""},
	})

	// The page deletes the Bigtable query; the Studio no longer lists it.
	d := open(t)
	d.navigate("/saved-queries" + q)
	d.waitFor(`document.querySelector("#saved-queries-table tr[data-query='Orders first']") !== null`)
	d.run(chromedp.Click(chromedp.CSS(`#saved-queries-table tr[data-query='Orders first'] .bq-node-menu`)))
	d.clickText(".bq-menu:not([hidden]) button", "Delete query")
	d.waitFor(`document.querySelector(".modal.is-open #confirm-title")?.textContent === "Delete query"`)
	d.run(chromedp.Click(chromedp.CSS(`.modal.is-open button[type="submit"]`)))
	d.waitFor(`document.querySelector(".modal") === null && document.querySelector("#saved-queries-table tr[data-query='Orders first']") === null`)
	if got := strings.Join(savedQueriesRows(d), "|"); got != "Singers by name/Spanner/europe-west1" {
		t.Errorf("after the delete the page lists %s; want the Spanner query", got)
	}
	d.navigate(studio)
	d.waitFor(`document.querySelector("#bigtable-explorer-queries") !== null && document.querySelector("#bigtable-explorer-queries").textContent.length > 0`)
	d.waitFor(`![...document.querySelectorAll("#bigtable-explorer-queries button")].some((b) => b.textContent === "Orders first")`)
}
