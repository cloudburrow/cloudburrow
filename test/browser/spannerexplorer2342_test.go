//go:build browser

package browser

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"cloud.google.com/go/spanner/admin/database/apiv1/databasepb"
	"cloud.google.com/go/spanner/admin/instance/apiv1/instancepb"
	"github.com/chromedp/chromedp"
	"github.com/chromedp/chromedp/kb"
)

// Spanner Studio's Explorer extras (#2342), as Google's console has them
// (<https://docs.cloud.google.com/spanner/docs/manage-data-using-console>,
// read 2026-11-30): "You can use the search field in the Explorer pane to
// search for database objects by name ... The search finds resources that
// directly match, or contain matches"; a table's Columns and Indexes and
// keys; Placements; and Saved queries
// (<https://docs.cloud.google.com/spanner/docs/create-manage-saved-queries>):
// Save with the Save query dialog, the Explorer's Queries section (a click
// opens a query in a new editor tab; View actions Open query, Manage
// queries, Delete query) and the Saved queries page (search, filter, view
// and delete, no editing), which still lists a query once its database is
// gone ("If you delete the instance or database, you can still access saved
// queries in the project").

// explorerList reads the items of the group titled title under the element
// root selects: each item's name (its first .mono, or the item's text) and
// its detail (its .unavailable span, trimmed).
func explorerList(p *tab, root, title string) []string {
	var items []string
	p.eval(fmt.Sprintf(`(() => {
		const g = [...document.querySelector(%q).querySelectorAll(":scope > details.spanner-explorer-group")]
			.find((d) => d.querySelector(":scope > summary").textContent.startsWith(%q + " ("));
		if (!g) return ["(no group)"];
		return [...g.querySelectorAll(":scope > ul > li")].map((li) => {
			const name = (li.querySelector(".mono") || li).textContent;
			const detail = li.querySelector(":scope > .unavailable");
			return detail ? name + " —" + detail.textContent.replace(/^ /, " ") : name;
		}); })()`, root, title), &items)
	return items
}

// visibleObjects are the names of the Explorer's objects the search leaves
// shown.
func visibleObjects(p *tab) []string {
	var names []string
	p.eval(`[...document.querySelectorAll("#spanner-explorer [data-object]")].filter((o) => !o.closest("[hidden]"))
		.map((o) => o.dataset.object)`, &names)
	return names
}

// searchExplorer types term into the Explorer's search field.
func searchExplorer(p *tab, term string) {
	p.eval(fmt.Sprintf(`(() => { const s = document.querySelector("#spanner-explorer-search"); s.value = %q;
		s.dispatchEvent(new Event("input", { bubbles: true })); return true; })()`, term), nil)
}

// TestSpannerExplorerSearchKeysPlacementsAndSavedQueries (#2342), in the
// emulators shard: an Enterprise Plus instance with an instance partition,
// made through the official instance admin client, and a GoogleSQL
// database with Singers, Albums (a descending key column, a foreign key to
// Singers with ON DELETE CASCADE, a unique and a plain index) and
// sch1.Tracks, and a second, geo, with the placement europeplacement on the
// partition (a database with placements can't use named schemas: #2346). The Explorer lists
// Albums' Columns and Indexes and keys, the Placements (the database's
// default placement and europeplacement), and its search shows what matches
// a name, what contains a match and what is inside one; Save keeps a query
// (with a Region), a second Save saves the tab's new text, a click opens it
// in a new editor tab, Manage queries opens the Saved queries page, which
// searches, filters by product and views it, still lists it once the
// database is dropped, and deletes it.
func TestSpannerExplorerSearchKeysPlacementsAndSavedQueries(t *testing.T) {
	f := newSpannerExplorerFixtureEdition(t, "browser-x2342", instancepb.Instance_ENTERPRISE_PLUS)
	ctx := context.Background()
	instName := "projects/" + f.project + "/instances/" + f.inst
	// "Create your Spanner instance partitions and databases" first
	// (https://docs.cloud.google.com/spanner/docs/create-manage-data-placements).
	pop, err := f.ia.CreateInstancePartition(ctx, &instancepb.CreateInstancePartitionRequest{Parent: instName, InstancePartitionId: "europe-partition",
		InstancePartition: &instancepb.InstancePartition{Name: instName + "/instancePartitions/europe-partition",
			Config: "projects/" + f.project + "/instanceConfigs/emulator-config", DisplayName: "Europe",
			ComputeCapacity: &instancepb.InstancePartition_NodeCount{NodeCount: 1}}})
	if err == nil {
		_, err = pop.Wait(ctx)
	}
	if err != nil {
		t.Fatalf("CreateInstancePartition: %v", err)
	}
	q := "?project=" + f.project
	name := f.create(t, "extras", databasepb.DatabaseDialect_GOOGLE_STANDARD_SQL, []string{
		"CREATE TABLE Singers (SingerId INT64 NOT NULL, Name STRING(MAX)) PRIMARY KEY (SingerId)",
		"CREATE TABLE Albums (SingerId INT64 NOT NULL, AlbumId INT64 NOT NULL, AlbumTitle STRING(MAX), ReleaseYear INT64, " +
			"CONSTRAINT FK_AlbumsSingers FOREIGN KEY (SingerId) REFERENCES Singers (SingerId) ON DELETE CASCADE) PRIMARY KEY (SingerId, AlbumId DESC)",
		"CREATE UNIQUE NULL_FILTERED INDEX AlbumsByTitle ON Albums (AlbumTitle DESC)",
		"CREATE INDEX AlbumsByYear ON Albums (ReleaseYear, AlbumTitle)",
		"CREATE SCHEMA sch1",
		"CREATE TABLE sch1.Tracks (TrackId INT64 NOT NULL, Title STRING(MAX)) PRIMARY KEY (TrackId)",
	})
	f.create(t, "geo", databasepb.DatabaseDialect_GOOGLE_STANDARD_SQL, []string{
		"CREATE TABLE Singers (SingerId INT64 NOT NULL, Name STRING(MAX)) PRIMARY KEY (SingerId)",
		// Google's example (create-manage-data-placements).
		"CREATE PLACEMENT europeplacement OPTIONS (instance_partition='europe-partition')",
	})

	studio := "/spanner/" + f.inst + "/extras" + q + "&tab=studio"
	albums := `#spanner-explorer li.spanner-explorer-table[data-object=Albums] > details`
	ready := `document.querySelector("` + albums + `") !== null && document.querySelector("#spanner-explorer-queries") !== null`
	p := open(t)
	p.navigate(studio)
	p.waitFor(ready)

	// The top level, with Placements and Queries.
	var top []string
	p.eval(`[...document.querySelectorAll("#spanner-explorer > details.spanner-explorer-group > summary")].map((s) => s.textContent)`, &top)
	if got, want := strings.Join(top, ", "), "Tables (2), Views (0), Indexes (2), Change streams (0), Sequences (0), Models (0), Graphs (0), "+
		"Roles (3), Placements (0), Schemas (1), Queries (0)"; got != want {
		t.Errorf("the Explorer's top level is\n  %s\nwant\n  %s", got, want)
	}
	// Albums' Columns and Indexes and keys.
	if got, want := strings.Join(explorerList(p, albums, "Columns"), " | "),
		"SingerId — INT64 | AlbumId — INT64 | AlbumTitle — STRING(MAX) | ReleaseYear — INT64"; got != want {
		t.Errorf("Albums' Columns are %q; want %q", got, want)
	}
	if got, want := strings.Join(explorerList(p, albums, "Indexes and keys"), " | "),
		"PRIMARY_KEY — Primary key (SingerId, AlbumId DESC) | AlbumsByTitle — Unique index (AlbumTitle DESC) | "+
			"AlbumsByYear — Index (ReleaseYear, AlbumTitle) | "+
			"FK_AlbumsSingers — Foreign key (SingerId) references Singers (SingerId), ON DELETE CASCADE"; got != want {
		t.Errorf("Albums' Indexes and keys are\n  %q\nwant\n  %q", got, want)
	}

	// Search: a name that matches (AlbumsByTitle, an index and a key), what
	// contains a match (Albums, opened) and nothing else.
	searchExplorer(p, "bytitle")
	if got, want := strings.Join(visibleObjects(p), ","), "Albums,AlbumsByTitle,AlbumsByTitle"; got != want {
		t.Errorf("searching bytitle shows %s; want Albums (holding the key AlbumsByTitle) and the index AlbumsByTitle", got)
	}
	var opened bool
	p.eval(`document.querySelector("`+albums+`").open`, &opened)
	if !opened {
		t.Error("searching bytitle leaves Albums closed; want it opened to show its match")
	}
	// A column's name: both tables, each with only that column; the
	// match counts each column and the key column of nothing else.
	searchExplorer(p, "singerid")
	if got, want := strings.Join(visibleObjects(p), ","), "Albums,SingerId,Singers,SingerId"; got != want {
		t.Errorf("searching singerid shows %s; want %s", got, want)
	}
	// A table's name: the table and everything in it; a named schema's
	// table shows its schema.
	searchExplorer(p, "TRACKS")
	if got, want := strings.Join(visibleObjects(p), ","), "sch1,sch1.Tracks,TrackId,Title,PRIMARY_KEY"; got != want {
		t.Errorf("searching TRACKS shows %s; want %s", got, want)
	}
	searchExplorer(p, "nothing-is-called-this")
	var status string
	p.eval(`document.querySelector("#spanner-explorer-search-status").textContent`, &status)
	if got := visibleObjects(p); len(got) != 0 || status != "No results" {
		t.Errorf("a search nothing matches shows %v and says %q; want nothing and No results", got, status)
	}
	// Cleared, everything is back as it was drawn.
	searchExplorer(p, "")
	p.eval(`document.querySelector("`+albums+`").open`, &opened)
	if got := len(visibleObjects(p)); got < 20 || opened {
		t.Errorf("with the search cleared %d objects show and Albums is open=%v; want all of them, Albums closed", got, opened)
	}

	// geo's Placements: the default placement and europeplacement.
	p.navigate("/spanner/" + f.inst + "/geo" + q + "&tab=studio")
	p.waitFor(`document.querySelector("#spanner-explorer li.spanner-explorer-table[data-object=Singers]") !== null`)
	if got, want := strings.Join(explorerList(p, "#spanner-explorer", "Placements"), " | "),
		"default — Default placement | europeplacement — instance partition europe-partition"; got != want {
		t.Errorf("Placements lists %q; want %q", got, want)
	}
	searchExplorer(p, "europe")
	if got := strings.Join(visibleObjects(p), ","); got != "europeplacement" {
		t.Errorf("searching europe shows %s; want europeplacement", got)
	}
	p.navigate(studio)
	p.waitFor(ready)

	// Save: the Save query dialog's Name and, under Show advanced options,
	// its Region.
	sql := "SELECT AlbumTitle FROM Albums WHERE SingerId = 1"
	setField(p, "#view", "spanner-editor", sql)
	p.run(chromedp.Click(chromedp.CSS(`#spanner-save`)))
	p.waitFor(`document.querySelector(".modal.is-open #bigtable-save-name") !== null`)
	var title string
	p.eval(`document.querySelector(".modal.is-open h2").textContent`, &title)
	if title != "Save query" {
		t.Errorf("Save opens %q; want Save query", title)
	}
	setField(p, ".modal.is-open", "bigtable-save-name", "Albums of singer 1")
	p.run(chromedp.Click(chromedp.CSS(`#bigtable-save-show-advanced`)))
	p.waitFor(`document.querySelector("#bigtable-save-advanced").hidden === false`)
	p.eval(`(() => { const s = document.querySelector("#bigtable-save-region"); s.value = "europe-west1";
		s.dispatchEvent(new Event("change")); return s.value; })()`, nil)
	p.run(chromedp.Click(chromedp.CSS(`#bigtable-save-submit`)))
	p.waitFor(`document.querySelector(".modal") === null`)
	p.waitFor(`[...document.querySelectorAll("#spanner-explorer-queries button.link-button")].some((b) => b.textContent === "Albums of singer 1")`)
	p.waitFor(`[...document.querySelectorAll(".spanner-editor-tabs .tab")].some((b) => b.textContent === "Albums of singer 1") && !document.querySelector("#spanner-saved-note").hidden`)
	// "Modify the query. Click Save": no dialog, the saved query's new text.
	sql2 := "SELECT AlbumTitle, ReleaseYear FROM Albums WHERE SingerId = 1"
	setField(p, "#view", "spanner-editor", sql2)
	p.eval(`(() => { document.querySelectorAll("#snackbars .snackbar").forEach((b) => b.remove()); return true; })()`, nil)
	p.run(chromedp.Click(chromedp.CSS(`#spanner-save`)))
	p.waitFor(`[...document.querySelectorAll("#snackbars .snackbar-text")].some((b) => b.textContent === "Saved query Albums of singer 1")`)
	if p.has(".modal.is-open") {
		t.Error("Save of a tab that holds a saved query opened a dialog; want it saved as it is")
	}

	// A click opens it in a new editor tab, in a fresh page.
	p = open(t)
	p.navigate(studio)
	p.waitFor(ready + ` && [...document.querySelectorAll("#spanner-explorer-queries button.link-button")].some((b) => b.textContent === "Albums of singer 1")`)
	p.eval(`[...document.querySelectorAll("#spanner-explorer-queries button.link-button")].find((b) => b.textContent === "Albums of singer 1").click()`, nil)
	p.waitFor(`document.querySelector("#spanner-editor").value === ` + jsString(sql2))
	var tabs []string
	p.eval(`[...document.querySelectorAll(".spanner-editor-tabs .tab")].map((b) => b.textContent)`, &tabs)
	if strings.Join(tabs, ",") != "Untitled query,Albums of singer 1" {
		t.Errorf("after opening the saved query the editor tabs are %v; want Untitled query and Albums of singer 1", tabs)
	}
	p.run(chromedp.Click(chromedp.CSS(`#spanner-run`)))
	p.waitFor(`(document.querySelector("#spanner-message") || {}).textContent?.startsWith("0 rows")`)

	// Manage queries: the Saved queries page.
	p.run(chromedp.Click(chromedp.CSS(`#spanner-explorer-queries .bq-node-menu`)))
	p.clickText(".bq-menu:not([hidden]) button", "Manage queries")
	p.waitFor(`location.pathname === "/saved-queries" && document.querySelector("#saved-queries-table tr[data-query='Albums of singer 1']") !== null`)
	var row []string
	p.eval(`[...document.querySelectorAll("#saved-queries-table tr[data-query='Albums of singer 1'] td")].slice(0, 3).map((c) => c.textContent)`, &row)
	if strings.Join(row, ",") != "Albums of singer 1,Spanner,europe-west1" {
		t.Errorf("the Saved queries page's row is %v; want its name, Spanner and europe-west1", row)
	}
	countOf := func() string {
		var c string
		p.eval(`document.querySelector("#saved-queries-count").textContent`, &c)
		return c
	}
	p.setField("#saved-queries-search", "singer 1")
	if c := countOf(); c != "1 of 1 saved queries" {
		t.Errorf("searching singer 1 shows %q", c)
	}
	p.setField("#saved-queries-search", "")
	p.setField("#saved-queries-product", "Bigtable")
	if c := countOf(); c != "0 of 1 saved queries" {
		t.Errorf("filtered to Bigtable the page shows %q; want 0 of 1", c)
	}
	p.setField("#saved-queries-product", "Spanner")
	p.clickText("#saved-queries-table button.link-button", "Albums of singer 1")
	p.waitFor(`!document.querySelector("#saved-query-view").hidden`)
	var view struct {
		Text     string
		ReadOnly bool
	}
	p.eval(`(() => { const a = document.querySelector("#saved-query-view-text"); return { Text: a.value, ReadOnly: a.readOnly }; })()`, &view)
	if view.Text != sql2 || !view.ReadOnly {
		t.Errorf("View shows %+v; want the saved text, read-only (\"You can't edit an existing query on the Saved queries page\")", view)
	}

	// The query outlives its database.
	if err := f.db.DropDatabase(ctx, &databasepb.DropDatabaseRequest{Database: name}); err != nil {
		t.Fatalf("DropDatabase: %v", err)
	}
	p.navigate("/saved-queries" + q)
	p.waitFor(`document.querySelector("#saved-queries-table tr[data-query='Albums of singer 1']") !== null`)

	t.Run("keyboard", func(t *testing.T) {
		k := open(t)
		k.navigate("/saved-queries" + q)
		k.waitFor(`document.querySelector("#saved-queries-table tr[data-query='Albums of singer 1']") !== null`)
		// View actions, then Delete query, then Delete, by the keyboard.
		k.tabTo(`a.getAttribute("aria-label") === "View actions for Albums of singer 1"`)
		k.run(chromedp.KeyEvent(kb.Enter))
		k.waitFor(`document.querySelector(".bq-menu:not([hidden])") !== null`)
		k.tabTo(`a.getAttribute("role") === "menuitem" && a.textContent.trim() === "Delete query"`)
		k.run(chromedp.KeyEvent(kb.Enter))
		k.confirmOnlyDialog()
		k.tabTo(`a.classList.contains("danger") && a.closest(".modal.is-open") !== null`)
		k.run(chromedp.KeyEvent(kb.Enter))
		k.waitFor(`document.querySelector("#saved-queries-empty") !== null`)
	})
}

// TestSpannerExplorerSearchByKeyboardAndAudits (#2342), in the emulators
// shard: the Explorer's search field is reached and used by the keyboard
// alone, the match it reveals is reached by Tab, and Save's dialog is
// filled and submitted by the keyboard; the Studio with a search, the Save
// query dialog and the Saved queries page meet the WCAG audit.
func TestSpannerExplorerSearchByKeyboardAndAudits(t *testing.T) {
	f := newSpannerExplorerFixture(t, "browser-k2342")
	q := "?project=" + f.project
	f.create(t, "kbd", databasepb.DatabaseDialect_GOOGLE_STANDARD_SQL, []string{
		"CREATE TABLE Singers (SingerId INT64 NOT NULL, Name STRING(MAX)) PRIMARY KEY (SingerId)",
		"CREATE TABLE Albums (SingerId INT64 NOT NULL, AlbumId INT64 NOT NULL, " +
			"CONSTRAINT FK_AlbumsSingers FOREIGN KEY (SingerId) REFERENCES Singers (SingerId)) PRIMARY KEY (SingerId, AlbumId)",
	})
	studio := "/spanner/" + f.inst + "/kbd" + q + "&tab=studio"
	ready := `document.querySelector("#spanner-explorer li.spanner-explorer-table[data-object=Albums]") !== null && document.querySelector("#spanner-explorer-queries") !== null`

	t.Run("keyboard/search", func(t *testing.T) {
		k := open(t)
		k.navigate(studio)
		k.waitFor(ready)
		k.tabTo(`a.id === "spanner-explorer-search"`)
		k.run(chromedp.SendKeys(`#spanner-explorer-search`, "fk_albums"))
		k.waitFor(`document.querySelector("#spanner-explorer-search-status").textContent === "1 matching object"`)
		// The match is inside Albums, opened: Tab reaches its summary.
		k.tabTo(`a.tagName === "SUMMARY" && a.closest("li[data-object=Albums]") !== null`)
		if got := strings.Join(visibleObjects(k), ","); got != "Albums,FK_AlbumsSingers" {
			t.Errorf("searching fk_albums by the keyboard shows %s; want Albums and FK_AlbumsSingers", got)
		}
	})

	t.Run("keyboard/save", func(t *testing.T) {
		k := open(t)
		k.navigate(studio)
		k.waitFor(ready)
		k.tabTo(`a.id === "spanner-editor"`)
		k.run(chromedp.SendKeys(`#spanner-editor`, "SELECT 1"))
		k.tabTo(`a.id === "spanner-save"`)
		k.run(chromedp.KeyEvent(kb.Enter))
		k.waitFor(`document.activeElement && document.activeElement.id === "bigtable-save-name"`)
		k.run(chromedp.SendKeys(`#bigtable-save-name`, "One by keyboard"+kb.Enter))
		k.waitFor(`document.querySelector(".modal") === null && [...document.querySelectorAll("#spanner-explorer-queries button.link-button")].some((b) => b.textContent === "One by keyboard")`)
	})

	auditScreens(t, []a11yPage{
		{"Spanner Studio's Explorer searching for a key", studio, settled + " && " + ready,
			`(() => { const s = document.querySelector("#spanner-explorer-search"); s.value = "fk_";
				s.dispatchEvent(new Event("input", { bubbles: true })); return true; })()`},
		{"Spanner Studio's Save query dialog", studio, settled + " && " + ready,
			`(() => { document.querySelector("#spanner-editor").value = "SELECT 1";
				document.querySelector("#spanner-editor").dispatchEvent(new Event("input"));
				document.querySelector("#spanner-save").click(); return true; })()`},
		{"The Saved queries page", "/saved-queries" + q, settled + ` && document.querySelector("#saved-queries-table") !== null`, ""},
	})
}

// TestSpannerExplorerKeysPostgreSQLThroughTheAdminClient (#2342), in the
// emulators shard: a PostgreSQL database's table lists its primary key and
// foreign key under Indexes and keys, its Placements are empty (the
// emulator refuses PostgreSQL's CREATE PLACEMENT, docs/gaps.md), and the
// keyboard opens the table's Indexes and keys; the Studio meets the WCAG
// audit with the table open.
func TestSpannerExplorerKeysPostgreSQLThroughTheAdminClient(t *testing.T) {
	f := newSpannerExplorerFixture(t, "browser-pgk2342")
	q := "?project=" + f.project
	f.create(t, "pgkeys", databasepb.DatabaseDialect_POSTGRESQL, []string{
		"CREATE TABLE singers (singer_id bigint PRIMARY KEY, name varchar)",
		"CREATE TABLE albums (singer_id bigint NOT NULL, album_id bigint NOT NULL, title varchar, PRIMARY KEY (singer_id, album_id), " +
			"CONSTRAINT fk_albums_singers FOREIGN KEY (singer_id) REFERENCES singers (singer_id))",
		"CREATE INDEX albums_by_title ON albums (title DESC)",
	})
	studio := "/spanner/" + f.inst + "/pgkeys" + q + "&tab=studio"
	albums := `#spanner-explorer li.spanner-explorer-table[data-object=albums] > details`
	ready := `document.querySelector("` + albums + `") !== null`
	p := open(t)
	p.navigate(studio)
	p.waitFor(ready)
	if got, want := strings.Join(explorerList(p, albums, "Indexes and keys"), " | "),
		"PRIMARY_KEY — Primary key (singer_id, album_id) | albums_by_title — Index (title DESC) | "+
			"fk_albums_singers — Foreign key (singer_id) references singers (singer_id)"; got != want {
		t.Errorf("albums' Indexes and keys are\n  %q\nwant\n  %q", got, want)
	}
	if got := explorerList(p, "#spanner-explorer", "Placements"); len(got) != 0 {
		t.Errorf("the PostgreSQL database lists Placements %v; want none", got)
	}

	t.Run("keyboard/keys", func(t *testing.T) {
		k := open(t)
		k.navigate(studio)
		k.waitFor(ready)
		k.tabTo(`a.tagName === "SUMMARY" && a.parentElement.parentElement.dataset.object === "albums"`)
		k.run(chromedp.KeyEvent(kb.Enter))
		k.waitFor(`document.querySelector("` + albums + `").open`)
		k.tabTo(`a.tagName === "SUMMARY" && a.textContent.startsWith("Indexes and keys")`)
		k.run(chromedp.KeyEvent(kb.Enter))
		k.waitFor(`![...document.querySelectorAll("` + albums + ` details.spanner-explorer-group")].find((d) => d.querySelector("summary").textContent.startsWith("Indexes and keys")).open`)
	})

	auditScreens(t, []a11yPage{
		{"PostgreSQL Spanner Studio with a table's Indexes and keys", studio, settled + " && " + ready,
			`document.querySelector("` + albums + `").open = true`},
	})
}
