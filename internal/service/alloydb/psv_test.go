package alloydb

import (
	"bytes"
	"encoding/binary"
	"io"
	"testing"
)

func TestRewriteParameterizedViews(t *testing.T) {
	for _, c := range []struct{ in, want string }{
		// Google's examples.
		{"CREATE VIEW secure_checked_items WITH (security_barrier) AS\nSELECT bag_id, timestamp, location\nFROM checked_items t\nWHERE customer_id = $@app_end_userid;",
			"CREATE VIEW secure_checked_items WITH (security_barrier) AS\nSELECT bag_id, timestamp, location\nFROM checked_items t\nWHERE customer_id = parameterized_views.view_parameter('app_end_userid');"},
		{"PREPARE pquery (timestamp) AS RESTRICTED SELECT * FROM secure_checked_items WHERE timestamp > $1;",
			"PREPARE pquery (timestamp) AS /*parameterized_views:restricted*/ SELECT * FROM secure_checked_items WHERE timestamp > $1;"},
		{"EXECUTE pquery (current_date - 1) WITH VIEW PARAMETERS (app_end_userid = 40);",
			"EXECUTE pquery (current_date - 1, parameterized_views.with_view_parameters(\"app_end_userid\" => (40)));"},
		// No positional arguments; several parameters, with a comma inside
		// a value and an operator after "=".
		{"execute q with view parameters (A = f(1, 2), b='x,y', c=-1)",
			"execute q (parameterized_views.with_view_parameters(\"A\" => (f(1, 2)), \"b\" => ('x,y'), \"c\" => (-1)))"},
		{"PREPARE p AS restricted VALUES (1); EXECUTE p WITH VIEW PARAMETERS (x = 1)",
			"PREPARE p AS /*parameterized_views:restricted*/ VALUES (1); EXECUTE p (parameterized_views.with_view_parameters(\"x\" => (1)))"},
		// Case-sensitive, non-Latin and accented names.
		{"SELECT $@Größe_1, $@名前", "SELECT parameterized_views.view_parameter('Größe_1'), parameterized_views.view_parameter('名前')"},
		// Never inside strings, quoted identifiers, dollar quotes or comments.
		{"SELECT '$@a', E'\\'$@a', \"$@a\", $$ $@a $$, $f$ $@a $f$ -- $@a\n /* $@a /* $@a */ */ , $@b",
			"SELECT '$@a', E'\\'$@a', \"$@a\", $$ $@a $$, $f$ $@a $f$ -- $@a\n /* $@a /* $@a */ */ , parameterized_views.view_parameter('b')"},
		// A $ inside an identifier, a $@ not followed by a letter, and the
		// query text given to execute_parameterized_query stay.
		{"SELECT a$@b", "SELECT a$@b"},
		{"SELECT $@1", "SELECT $@1"},
		{"SELECT * FROM parameterized_views.execute_parameterized_query(query => 'SELECT * FROM v WHERE x = $@a', param_names => ARRAY['a'], param_values => ARRAY['1'])",
			"SELECT * FROM parameterized_views.execute_parameterized_query(query => 'SELECT * FROM v WHERE x = $@a', param_names => ARRAY['a'], param_values => ARRAY['1'])"},
		// Plain PREPARE and EXECUTE, and SQL with none of it.
		{"PREPARE p (int) AS SELECT $1; EXECUTE p (1)", "PREPARE p (int) AS SELECT $1; EXECUTE p (1)"},
		{"SELECT 'restricted parameters'", "SELECT 'restricted parameters'"},
		// Not Google's form: left as it is, for PostgreSQL to refuse.
		{"EXECUTE p WITH VIEW PARAMETERS (1)", "EXECUTE p WITH VIEW PARAMETERS (1)"},
	} {
		if got := RewriteParameterizedViews(c.in); got != c.want {
			t.Errorf("RewriteParameterizedViews(%q)\n got %q\nwant %q", c.in, got, c.want)
		}
	}
}

func pgMessage(typ byte, body string) []byte {
	m := []byte{typ, 0, 0, 0, 0}
	binary.BigEndian.PutUint32(m[1:], uint32(len(body)+4))
	return append(m, body...)
}

// TestPSVFrontend: a Query's and a Parse's SQL are rewritten, their
// lengths fixed, and every other message passes as it is.
func TestPSVFrontend(t *testing.T) {
	var in, want bytes.Buffer
	in.Write(pgMessage('p', "secret\x00"))
	want.Write(pgMessage('p', "secret\x00"))
	in.Write(pgMessage('Q', "SELECT $@a\x00"))
	want.Write(pgMessage('Q', "SELECT parameterized_views.view_parameter('a')\x00"))
	in.Write(pgMessage('P', "s1\x00SELECT $@b\x00\x00\x01\x00\x00\x00\x17"))
	want.Write(pgMessage('P', "s1\x00SELECT parameterized_views.view_parameter('b')\x00\x00\x01\x00\x00\x00\x17"))
	big := string(bytes.Repeat([]byte("x"), 200000))
	in.Write(pgMessage('d', big))
	want.Write(pgMessage('d', big))
	in.Write(pgMessage('Q', "SELECT 1\x00"))
	want.Write(pgMessage('Q', "SELECT 1\x00"))
	in.Write(pgMessage('X', ""))
	want.Write(pgMessage('X', ""))
	got, err := io.ReadAll(newPSVFrontend(&in))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want.Bytes()) {
		t.Errorf("rewritten stream differs: got %d bytes, want %d", len(got), want.Len())
	}
}
