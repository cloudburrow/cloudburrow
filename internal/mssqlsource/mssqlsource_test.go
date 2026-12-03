package mssqlsource

import (
	"strings"
	"testing"

	"github.com/cloudburrow/cloudburrow/internal/service/datamigration"
)

// TestSelectList: each type is read as PostgreSQL's text input of it.
func TestSelectList(t *testing.T) {
	got := selectList([]datamigration.MSRead{{Name: "a]b", Type: "bit"}, {Name: "d", Type: "datetime2"}, {Name: "v", Type: "varbinary"},
		{Name: "m", Type: "money"}, {Name: "f", Type: "float"}, {Name: "g", Type: "geography", Skip: true}, {Name: "n", Type: "nvarchar"}})
	for _, want := range []string{"[a]]b] = 1 THEN 'true'", "CONVERT(varchar(40), [d], 126)", `'\x' + CONVERT(varchar(max), CONVERT(varbinary(max), [v]), 2)`,
		"CONVERT(varchar(40), [m], 2)", "CONVERT(varchar(40), [f], 3)", "CONVERT(nvarchar(max), NULL)", "CONVERT(nvarchar(max), [n])"} {
		if !strings.Contains(got, want) {
			t.Errorf("the select list lacks %q: %s", want, got)
		}
	}
}
