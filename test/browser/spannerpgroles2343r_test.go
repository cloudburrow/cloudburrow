//go:build browser

package browser

import (
	"fmt"
	"strings"
	"testing"

	"cloud.google.com/go/spanner/admin/database/apiv1/databasepb"
	"github.com/chromedp/chromedp"
)

// TestSpannerPostgreSQLRolesConsole2343 (#2343), in the emulators shard: a
// PostgreSQL database's roles in the console, made through the official
// database admin client with Google's PostgreSQL statements (CREATE ROLE,
// GRANT ... ON TABLE ... TO, GRANT role TO role, and a REVOKE of part of a
// GRANT). The database page's Roles lists them with the system roles; its
// DDL shows the privileges as they are, in Google's PostgreSQL form (the
// GRANT of what the REVOKE left, no REVOKE); Spanner Studio's Explorer
// lists the roles; and a role statement run in Spanner Studio's editor is
// held to Google's rules (the reserved name public, a role with privileges
// can't be dropped) or, accepted, shows in the Explorer and the Roles.
func TestSpannerPostgreSQLRolesConsole2343(t *testing.T) {
	f := newSpannerExplorerFixture(t, "browser-pgrr")
	q := "?project=" + f.project
	f.create(t, "pgroles2343", databasepb.DatabaseDialect_POSTGRESQL, []string{
		"CREATE TABLE employees (id bigint PRIMARY KEY, name varchar, location varchar)",
		"CREATE TABLE contractors (id bigint PRIMARY KEY, name varchar)",
		"CREATE ROLE hr_analyst",
		"CREATE ROLE hr_manager",
		"GRANT SELECT, INSERT, UPDATE ON TABLE employees, contractors TO hr_analyst",
		"REVOKE INSERT, UPDATE ON TABLE contractors FROM hr_analyst",
		"GRANT SELECT(name), UPDATE(location) ON employees TO hr_manager",
		"GRANT hr_analyst TO hr_manager",
	})
	base := "/spanner/" + f.inst + "/pgroles2343" + q

	p := open(t)
	text := func(sel string) string {
		var s string
		p.eval(fmt.Sprintf(`(document.querySelector(%q) || {}).innerText || ""`, sel), &s)
		return s
	}

	// the database page's DDL
	p.navigate(base + "&tab=ddl")
	p.waitFor(`document.querySelector("#view").innerText.includes("CREATE ROLE hr_manager")`)
	ddl := text("#view")
	for _, want := range []string{
		"CREATE ROLE hr_analyst;",
		"GRANT SELECT, INSERT, UPDATE ON TABLE employees TO hr_analyst;",
		"GRANT SELECT ON TABLE contractors TO hr_analyst;",
		"GRANT SELECT(name), UPDATE(location) ON TABLE employees TO hr_manager;",
		"GRANT hr_analyst TO hr_manager;",
	} {
		if !strings.Contains(ddl, want) {
			t.Errorf("the database page's DDL lacks %q:\n%s", want, ddl)
		}
	}
	if strings.Contains(ddl, "REVOKE") {
		t.Errorf("the database page's DDL shows a REVOKE:\n%s", ddl)
	}

	// the database page's Roles
	rolesTab := func(want string) {
		t.Helper()
		p.navigate(base + "&tab=database-roles")
		p.waitFor(fmt.Sprintf(`document.querySelector("#view").innerText.includes(%q)`, want))
	}
	rolesTab("spanner_sys_reader")
	for _, r := range []string{"hr_analyst", "hr_manager", "public", "spanner_info_reader", "spanner_sys_reader"} {
		if !strings.Contains(text("#view"), r) {
			t.Errorf("the database page's Roles lack %s:\n%s", r, text("#view"))
		}
	}

	// Spanner Studio's Explorer, and role statements in its editor
	p.navigate(base + "&tab=studio")
	p.waitFor(`document.querySelector("#spanner-explorer li.spanner-explorer-table[data-object=employees]") !== null`)
	checkGroups(t, "the PostgreSQL database with roles", explorerGroups(p, "#spanner-explorer"), []string{
		"Tables (2): contractors,employees",
		"Views (0): ",
		"Indexes (0): ",
		"Change streams (0): ",
		"Sequences (0): ",
		"Roles (5): hr_analyst,hr_manager,public,spanner_info_reader,spanner_sys_reader",
		"Placements (0): ",
		"Queries (0): ",
	})
	runSQL := func(sql, want string) {
		t.Helper()
		p.eval(fmt.Sprintf(`(() => { const e = document.querySelector("#spanner-editor"); e.value = %q;
			e.dispatchEvent(new Event("input", { bubbles: true })); return true; })()`, sql), nil)
		p.run(chromedp.Click(chromedp.CSS(`#spanner-run`)))
		p.waitFor(`document.querySelector(".modal.is-open #bq-write-title") !== null`)
		p.run(chromedp.Click(chromedp.CSS(`.modal.is-open button[type="submit"]`)))
		p.waitFor(fmt.Sprintf(`(document.querySelector("#spanner-results") || {}).textContent?.includes(%q)`, want))
	}
	// the two refusals are the run call's 400s
	p.expected = append(p.expected, "status of 400 (Bad Request) http://"+endpoint(t, envConsole)+"/api/studio/spanner?project="+f.project+"&call=run")
	runSQL("CREATE ROLE public", `role name "public" is reserved`)
	runSQL("DROP ROLE hr_analyst", "Role hr_analyst can't be dropped because it has privileges granted to it.")
	runSQL("CREATE ROLE Auditor", "Schema updated")
	p.waitFor(`document.querySelector("#spanner-explorer").textContent.includes("auditor")`)
	if got := strings.Join(explorerList(p, "#spanner-explorer", "Roles"), ","); !strings.Contains(got, "auditor") || strings.Contains(got, "Auditor") {
		t.Errorf("after CREATE ROLE Auditor, the Explorer's Roles are %q; want auditor, folded to lower case", got)
	}
	rolesTab("auditor")
}
