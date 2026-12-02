//go:build browser

package browser

import (
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/cloudburrow/cloudburrow/internal/console"
)

// msStudioStub is the Cloud SQL instances screen of one SQL Server
// instance, ms, whose Studio is a stand-in for the provider's
// (cmd/cloudburrow's dbStudioBackend over sqladmin.Server.StudioSQL, which
// unit tests check against a TDS stand-in): it answers as that backend
// answers for SQL Server, so the page is driven without Microsoft's image,
// whose licence only the user accepts (#1916).
type msStudioStub struct {
	mu  sync.Mutex
	ran []string
}

func (*msStudioStub) ID() string    { return "cloudsql-instances" }
func (*msStudioStub) Title() string { return "Cloud SQL instances" }
func (*msStudioStub) List(context.Context, string) (console.Listing, error) {
	return console.Listing{Columns: []string{"Database version"}, Items: []console.Resource{
		{Name: "ms", Status: "RUNNABLE", Fields: map[string]string{"Database version": "SQL Server 2022 Standard"}, Link: "/cloudsql-instances/ms"}}}, nil
}
func (*msStudioStub) Detail(_ context.Context, _ string, path []string) (console.Detail, error) {
	if len(path) != 1 || path[0] != "ms" {
		return console.Detail{}, errors.New("no such instance")
	}
	return console.Detail{Sections: []console.Section{
		{ID: "overview", Label: "Overview", Kind: console.KindProperties,
			Groups: []console.PropertyGroup{{Heading: "Instance", Properties: []console.Property{{Label: "Database version", Value: "SQL Server 2022 Standard"}}}}},
		{ID: "studio", Label: "Cloud SQL Studio", Kind: console.KindStudio}}}, nil
}

func (s *msStudioStub) StudioCall(_ context.Context, _ string, call string, body json.RawMessage) (any, error) {
	var req struct {
		Database, User, Password, Session, SQL string
		IAM                                    bool
	}
	_ = json.Unmarshal(body, &req)
	s.mu.Lock()
	defer s.mu.Unlock()
	switch call {
	case "options":
		return map[string]any{"engine": "SQLSERVER", "databases": []string{"shop"}, "builtInOnly": true, "iamPrincipal": "me@example.com",
			"users": []map[string]string{{"name": "sqlserver", "type": "BUILT_IN"}, {"name": "app", "type": "BUILT_IN"}}}, nil
	case "signin":
		if req.IAM {
			return nil, errors.New("Cloud SQL Studio for SQL Server signs in with built-in database authentication only")
		}
		if req.User != "app" || req.Password != "Right1!" {
			return nil, errors.New("Login failed for user '" + req.User + "'.")
		}
		return map[string]string{"session": "s1", "database": req.Database, "user": req.User, "engine": "SQLSERVER"}, nil
	case "signout":
		return map[string]bool{"signedOut": true}, nil
	case "savedqueries":
		return map[string]any{"queries": []any{}}, nil
	case "explorer":
		return map[string]any{"database": "shop", "user": "app", "engine": "SQLSERVER", "schemas": []map[string]any{
			{"name": "dbo", "tables": []map[string]any{{"name": "items", "columns": [][2]string{{"id", "int"}, {"photo", "varbinary"}},
				"indexes": []string{"PK__items__3213E83F"}}},
				"views": []any{}, "sequences": []string{"order_no"}, "functions": []string{"fn_total"}, "procedures": []string{"usp_close"}},
			{"name": "sales", "tables": []any{}, "views": []any{}, "functions": []any{}, "procedures": []any{}}}}, nil
	case "run":
		s.ran = append(s.ran, req.SQL)
		if strings.Contains(req.SQL, "nope") {
			return map[string]any{"error": "Invalid object name 'nope'.", "elapsed": "3ms"}, nil
		}
		one, empty := "1", ""
		return map[string]any{"elapsed": "4ms", "message": "Binary columns can't be displayed: convert them, for example with CONVERT(NVARCHAR(4000), my_binary_column, 1).",
			"results": []map[string]any{{"columns": []string{"id", "photo"}, "types": []string{"INT", "VARBINARY"}, "rows": [][]*string{{&one, &empty}}}}}, nil
	}
	return nil, errors.New("unknown call " + call)
}

// TestCloudSQLStudioSQLServerThroughThePage (#1916): a SQL Server
// instance's Cloud SQL Studio tab, on a console served in process over a
// stand-in Studio: the sign-in dialog offers Built-in database
// authentication only (no IAM sign-in, as Google's "Cloud SQL Studio
// doesn't support Active Directory authentication"); a wrong password
// shows SQL Server's "Login failed"; signed in, the Explorer opens the dbo
// schema with its table (columns, indexes and keys), sequence, function
// and stored procedure, and its View actions write T-SQL (SELECT TOP
// (1000) with [bracketed] names, EXEC for a stored procedure); a run shows
// its rows and Google's note on binary columns; a refused statement shows
// SQL Server's message. Both screens meet WCAG 2.1 AA.
func TestCloudSQLStudioSQLServerThroughThePage(t *testing.T) {
	stub := &msStudioStub{}
	s := console.New("", func(context.Context) console.Status { return console.Status{} }, stub)
	srv := httptest.NewServer(s.Handler())
	t.Cleanup(srv.Close)
	addr := strings.TrimPrefix(srv.URL, "http://")
	page := "/cloudsql-instances/ms?project=p&tab=studio"

	p := openAt(t, addr)
	p.expected = append(p.expected, "/api/", "404")
	p.navigate(page)
	p.waitFor(`document.getElementById("dbs-signin-title") !== null && document.querySelector("#dbs-database option[value='shop']") !== null`)
	var labels []string
	p.eval(`[...document.querySelectorAll(".modal.is-open label, .modal.is-open legend")].map((n) => n.textContent.trim())`, &labels)
	for _, want := range []string{"Database", "Authentication", "Built-in database authentication", "User", "Password"} {
		if !contains(labels, want) {
			t.Errorf("the sign-in dialog's labels %q lack %q", labels, want)
		}
	}
	if contains(labels, "IAM database authentication") {
		t.Errorf("SQL Server's sign-in dialog offers IAM database authentication: %q", labels)
	}
	var iamThere bool
	p.eval(`document.getElementById("dbs-auth-iam") !== null`, &iamThere)
	if iamThere {
		t.Error("the IAM radio is drawn")
	}
	var help string
	p.eval(`document.querySelector(".modal.is-open .form-help").textContent`, &help)
	if help != "Sign in to Cloud SQL Studio using the name of your database, username, and password." {
		t.Errorf("the dialog's help is %q", help)
	}

	p.dbStudioSignIn("shop", "app", "wrong")
	p.waitFor(`(() => { const e = document.getElementById("dbs-signin-error"); return e && !e.hidden && e.textContent.length > 0; })()`)
	var msg string
	p.eval(`document.getElementById("dbs-signin-error").textContent`, &msg)
	if msg != "Login failed for user 'app'." {
		t.Errorf("a wrong password shows %q", msg)
	}

	p.dbStudioSignIn("shop", "app", "Right1!")
	p.waitFor(`document.querySelector("#dbs-explorer #dbs-current") !== null`)
	var current, placeholder string
	p.eval(`document.getElementById("dbs-current").textContent`, &current)
	p.eval(`document.getElementById("dbs-editor").placeholder`, &placeholder)
	if current != "shop · app" || placeholder != "SELECT * FROM dbo.my_table;" {
		t.Errorf("signed in as %q, editor placeholder %q", current, placeholder)
	}
	// dbo is open, sales closed; the groups are SQL Server's.
	var open []string
	p.eval(`[...document.querySelectorAll("#dbs-explorer details.dbs-schema")].map((d) => d.querySelector("summary").textContent + "=" + d.open)`, &open)
	if strings.Join(open, ",") != "dbo=true,sales=false" {
		t.Errorf("the schemas %q", open)
	}
	var groups []string
	p.eval(`[...document.querySelectorAll("#dbs-explorer details.dbs-schema")][0].querySelectorAll(":scope > details > summary").length === 0 ? [] :
		[...[...document.querySelectorAll("#dbs-explorer details.dbs-schema")][0].querySelectorAll(":scope > details > summary")].map((s) => s.textContent)`, &groups)
	if strings.Join(groups, ",") != "Tables (1),Views (0),Sequences (1),Functions (1),Stored procedures (1)" {
		t.Errorf("dbo's groups %q", groups)
	}
	var tree string
	p.eval(`document.getElementById("dbs-explorer").textContent`, &tree)
	for _, want := range []string{"items", "photo", "varbinary", "Indexes and keys", "PK__items__3213E83F", "order_no", "fn_total", "usp_close"} {
		if !strings.Contains(tree, want) {
			t.Errorf("the Explorer lacks %q: %s", want, tree)
		}
	}
	// View actions: SELECT, in T-SQL.
	pick := func(menu, item string) string {
		p.eval(`(() => { const b = [...document.querySelectorAll("#dbs-explorer button")].find((b) => b.getAttribute("aria-label") === `+jsq(menu)+`);
			b.click(); return true; })()`, nil)
		p.waitFor(`[...document.querySelectorAll("[role=menuitem]")].some((m) => m.textContent === ` + jsq(item) + `)`)
		p.eval(`[...document.querySelectorAll("[role=menuitem]")].find((m) => m.textContent === `+jsq(item)+`).click(), true`, nil)
		var sql string
		p.eval(`document.getElementById("dbs-editor").value`, &sql)
		return sql
	}
	if sql := pick("View actions for items", "SELECT"); sql != "SELECT TOP (1000)\n  [id],\n  [photo]\nFROM\n  [dbo].[items];" {
		t.Errorf("SELECT wrote %q", sql)
	}
	if sql := pick("View actions for items", "DELETE"); sql != "DELETE FROM [dbo].[items]\nWHERE\n  /* condition */;" {
		t.Errorf("DELETE wrote %q", sql)
	}
	p.eval(`[...document.querySelectorAll("#dbs-explorer button")].find((b) => b.textContent === "usp_close").click(), true`, nil)
	var exec string
	p.eval(`document.getElementById("dbs-editor").value`, &exec)
	if exec != "EXEC [dbo].[usp_close];" {
		t.Errorf("the stored procedure wrote %q", exec)
	}

	// A run: its rows, and the note on binary columns.
	p.dbStudioRun("SELECT id, photo FROM dbo.items;")
	var cells []string
	p.eval(`[...document.querySelectorAll("#dbs-results-table th, #dbs-results-table td")].map((n) => n.textContent)`, &cells)
	if strings.Join(cells, ",") != "id,photo,1," {
		t.Errorf("the results %q", cells)
	}
	p.eval(`document.getElementById("dbs-message").textContent`, &msg)
	if !strings.Contains(msg, "Binary columns can't be displayed") {
		t.Errorf("the results' message %q", msg)
	}
	p.dbStudioRun("SELECT * FROM nope;")
	p.waitFor(`document.getElementById("dbs-error") !== null`)
	p.eval(`document.getElementById("dbs-error").textContent`, &msg)
	if msg != "Invalid object name 'nope'." {
		t.Errorf("a refused statement shows %q", msg)
	}
	p.forgive()

	auditScreensAt(t, func(t *testing.T) *tab {
		k := openAt(t, addr)
		k.expected = append(k.expected, "/api/", "404")
		return k
	}, []a11yPage{
		{"SQL Server Studio sign-in dialog", page, `document.getElementById("dbs-signin-title") !== null && document.querySelector(".modal.is-open") !== null`, ""},
		{"signed-in SQL Server Studio", page, `document.getElementById("dbs-signin-title") !== null`, dbStudioSignInJS("shop", "app", "Right1!")},
	})
}
