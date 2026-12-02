package main

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"
)

// TestDBStudioSQLServer (#1916): a SQL Server instance's Studio signs in
// with built-in database authentication only (an IAM sign-in is refused
// before any statement runs), probes the sign-in with SUSER_SNAME(), reads
// the Explorer from SQL Server's catalogue (the system schemas left out
// by the catalogue's own query), and shows a result's binary columns
// empty with Google's guidance.
func TestDBStudioSQLServer(t *testing.T) {
	var ran []string
	b := dbStudioBackend{
		product: "Cloud SQL", savedQueries: filepath.Join(t.TempDir(), "saved.json"), iamPrincipal: "me@example.com",
		engine: func(context.Context, string, string) (string, error) { return "SQLSERVER", nil },
		options: func(context.Context, string, string) (map[string]any, error) {
			return map[string]any{"engine": "SQLSERVER", "databases": []string{"shop"}, "builtInOnly": true}, nil
		},
		run: func(_ context.Context, l *dbStudioLogin, sql string) ([]dbStudioResult, error) {
			ran = append(ran, sql)
			l.role = l.user
			if l.password != "Right1!" {
				return nil, errors.New("Login failed for user '" + l.user + "'.")
			}
			switch {
			case strings.HasPrefix(sql, "SELECT name FROM sys.schemas"):
				return []dbStudioResult{
					{Columns: []string{"name"}, Rows: [][]*string{{strp("dbo")}, {strp("sales")}}},
					{Columns: []string{"a", "b", "c"}, Rows: [][]*string{{strp("dbo"), strp("items"), strp("r")}, {strp("dbo"), strp("v1"), strp("v")},
						{strp("sales"), strp("order_no"), strp("S")}}},
					{Columns: []string{"a", "b", "c", "d"}, Rows: [][]*string{{strp("dbo"), strp("items"), strp("id"), strp("int")},
						{strp("dbo"), strp("items"), strp("photo"), strp("varbinary")}}},
					{Columns: []string{"a", "b", "c"}, Rows: [][]*string{{strp("dbo"), strp("items"), strp("PK__items__3213E83F")}}},
					{Columns: []string{"a", "b", "c"}, Rows: [][]*string{{strp("dbo"), strp("fn_total"), strp("FUNCTION")},
						{strp("sales"), strp("usp_close"), strp("PROCEDURE")}}},
				}, nil
			case strings.HasPrefix(sql, "SELECT id, photo"):
				return []dbStudioResult{{Columns: []string{"id", "photo"}, Types: []string{"INT", "VARBINARY"},
					Rows: [][]*string{{strp("1"), strp("0xCAFE")}, {strp("2"), nil}}}}, nil
			}
			return []dbStudioResult{{Columns: []string{""}, Types: []string{"NVARCHAR"}, Rows: [][]*string{{strp(l.user)}}}}, nil
		},
	}
	if _, err := studioCall(t, b, "signin", map[string]any{"instance": "ms", "database": "shop", "iam": true}); err == nil ||
		!strings.Contains(err.Error(), "Cloud SQL Studio doesn't support Active Directory authentication") {
		t.Errorf("an IAM sign-in: %v", err)
	}
	if len(ran) != 0 {
		t.Errorf("the IAM sign-in ran %q", ran)
	}
	if _, err := studioCall(t, b, "signin", map[string]any{"instance": "ms", "database": "shop", "user": "app", "password": "nope"}); err == nil ||
		err.Error() != "Login failed for user 'app'." {
		t.Errorf("a wrong password: %v", err)
	}
	s, err := studioCall(t, b, "signin", map[string]any{"instance": "ms", "database": "shop", "user": "app", "password": "Right1!"})
	if err != nil || s["engine"] != "SQLSERVER" || s["user"] != "app" {
		t.Fatalf("signin = %v, %v", s, err)
	}
	if ran[len(ran)-1] != "SELECT SUSER_SNAME()" {
		t.Errorf("the sign-in probe was %q", ran[len(ran)-1])
	}
	sess := s["session"].(string)
	ex, err := studioCall(t, b, "explorer", map[string]any{"instance": "ms", "session": sess})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(ran[len(ran)-1], dbStudioSQLServerCatalog[:40]) {
		t.Errorf("the explorer ran %q", ran[len(ran)-1])
	}
	j, _ := json.Marshal(ex)
	for _, want := range []string{`"engine":"SQLSERVER"`, `"name":"dbo"`, `"name":"items"`, `["photo","varbinary"]`, `"PK__items__3213E83F"`,
		`"name":"v1"`, `"name":"sales"`, `"sequences":["order_no"]`, `"functions":["fn_total"]`, `"procedures":["usp_close"]`} {
		if !strings.Contains(string(j), want) {
			t.Errorf("the explorer %s lacks %s", j, want)
		}
	}
	r, err := studioCall(t, b, "run", map[string]any{"instance": "ms", "session": sess, "sql": "SELECT id, photo FROM items"})
	if err != nil {
		t.Fatal(err)
	}
	rows, _ := json.Marshal(r["results"])
	if !strings.Contains(string(rows), `"rows":[["1",""],["2",null]]`) || r["message"] != dbStudioBinaryNote {
		t.Errorf("a binary column's run: %s %v", rows, r["message"])
	}
	o, err := studioCall(t, b, "options", map[string]any{"instance": "ms"})
	if err != nil || o["builtInOnly"] != true {
		t.Errorf("options = %v, %v", o, err)
	}
}
