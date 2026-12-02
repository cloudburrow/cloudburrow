//go:build compat

package compat

// Parameterized secure views (#2317), AlloyDB's parameterized_views
// extension (docs.cloud.google.com/alloydb/docs/manage-application-data-
// security-parameterized-secure-views and secure-app-data-parameterized-
// secure-views, read 2026-12-01), on CloudBurrow's PostgreSQL engine:
// Google's $@NAME, PREPARE ... AS RESTRICTED and EXECUTE ... WITH VIEW
// PARAMETERS syntax sent as it is through the official Go connector and
// ExecuteSql.

import (
	"context"
	"strings"
	"testing"

	"cloud.google.com/go/alloydb/apiv1/alloydbpb"
	"github.com/jackc/pgx/v5"
)

// alloyDBPSVRows runs q on tx (or conn) over PostgreSQL's simple query
// protocol, whose Query message the instance rewrites as it does a
// Parse's, and answers its rows' text values, each row's joined by " | ".
func alloyDBPSVRows(ctx context.Context, t *testing.T, tx pgx.Tx, conn *pgx.Conn, q string) (string, error) {
	t.Helper()
	var rows pgx.Rows
	var err error
	if tx != nil {
		rows, err = tx.Query(ctx, q, pgx.QueryExecModeSimpleProtocol)
	} else {
		rows, err = conn.Query(ctx, q, pgx.QueryExecModeSimpleProtocol)
	}
	if err != nil {
		return "", err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var cols []string
		for _, v := range rows.RawValues() {
			if v == nil {
				cols = append(cols, "NULL")
				continue
			}
			cols = append(cols, string(v))
		}
		out = append(out, strings.Join(cols, " | "))
	}
	return strings.Join(out, "\n"), rows.Err()
}

// alloyDBCheckParameterizedViews follows Google's tutorial on pg (as
// postgres, a member of alloydbsuperuser) on primary, a primary of
// version whose parameterized_views.enabled flag is on: CREATE EXTENSION
// parameterized_secure_views (the extensions page's name, which makes
// parameterized_views); the view secure_checked_items declared with
// $@app_end_userid, listed by all_parameterized_views with it; a user the
// official client makes, granted the view and refused the table; the
// JSON API's rows; a type mismatch's error; the CURSOR API in a
// transaction; PREPARE ... AS RESTRICTED and EXECUTE ... WITH VIEW
// PARAMETERS; the view queried directly, a DELETE and a nested call
// refused; and ExecuteSql (AlloyDB Studio) declaring and querying a view
// with Google's syntax.
func alloyDBCheckParameterizedViews(ctx context.Context, t *testing.T, h *Harness, pg *pgx.Conn, primary string, version alloydbpb.DatabaseVersion) {
	for _, ext := range []string{"parameterized_views", "parameterized_secure_views"} {
		if v := alloyDBScalar(ctx, t, pg, "SELECT coalesce(max(default_version), 'none') FROM pg_available_extensions WHERE name = '"+ext+"'"); v != "1.0" {
			t.Errorf("%s: %s %s, want 1.0", version, ext, v)
		}
	}
	alloyDBExec(ctx, t, pg, "CREATE EXTENSION parameterized_secure_views")
	if v := alloyDBScalar(ctx, t, pg, "SELECT string_agg(extname || ' ' || extversion, ', ' ORDER BY extname) FROM pg_extension WHERE extname LIKE 'parameterized%'"); v != "parameterized_secure_views 1.0, parameterized_views 1.0" {
		t.Errorf("CREATE EXTENSION parameterized_secure_views made %s", v)
	}

	c := alloyDBClients(t, h)["grpc"]
	cluster := primary[:strings.LastIndex(primary, "/instances/")]
	if _, err := c.CreateUser(ctx, &alloydbpb.CreateUserRequest{Parent: cluster, UserId: "psv_user", User: &alloydbpb.User{
		UserType: alloydbpb.User_ALLOYDB_BUILT_IN, Password: "psv-pw"}}); err != nil {
		t.Fatal(err)
	}
	alloyDBExec(ctx, t, pg, "CREATE SCHEMA psv",
		"CREATE TABLE psv.checked_items(bag_id INT,timestamp TIMESTAMP, loc_code CHAR(3), scan_type CHAR(1), location TEXT, customer_id INT)",
		`INSERT INTO psv.checked_items (bag_id, timestamp, loc_code, scan_type, location, customer_id) VALUES
		(101, '2023-10-26 10:00:00', 'ABC', 'I', 'Warehouse A', 123),
		(102, '2023-10-26 10:15:30', 'DEF', 'O', 'Loading Dock B', 456),
		(103, '2023-10-26 10:30:45', 'GHI', 'I', 'Conveyor Belt 1', 789),
		(104, '2023-10-26 11:00:00', 'JKL', 'O', 'Shipping Area C', 101),
		(105, '2023-10-26 11:45:15', 'MNO', 'I', 'Sorting Station D', 202),
		(106, '2023-10-26 12:00:00', 'PQR', 'O', 'Truck Bay E', 303)`,
		// Google's view, its parameter in Google's syntax.
		`CREATE VIEW psv.secure_checked_items WITH (security_barrier) AS
		SELECT bag_id, timestamp, location
		FROM psv.checked_items t
		WHERE customer_id = $@app_end_userid`,
		"GRANT SELECT ON psv.secure_checked_items TO psv_user",
		"GRANT USAGE ON SCHEMA psv TO psv_user",
		"REVOKE ALL PRIVILEGES ON psv.checked_items FROM psv_user")
	if v := alloyDBScalar(ctx, t, pg, "SELECT viewname || ' ' || regexp_replace(definition, '\\s+', ' ', 'g') FROM parameterized_views.all_parameterized_views WHERE schemaname = 'psv'"); !strings.HasSuffix(v, "= $@app_end_userid);") || !strings.HasPrefix(v, "secure_checked_items ") {
		t.Errorf("all_parameterized_views: %s", v)
	}

	app := alloyDBConn(ctx, t, alloyDBDialer(t, h), primary, "psv_user", "psv-pw")
	if _, err := app.Exec(ctx, "SELECT * FROM psv.checked_items"); err == nil || !strings.Contains(err.Error(), "permission denied for table checked_items") {
		t.Errorf("the base table as psv_user: %v", err)
	}
	if _, err := alloyDBPSVRows(ctx, t, nil, app, "SELECT * FROM psv.secure_checked_items"); err == nil || !strings.Contains(err.Error(), "app_end_userid") {
		t.Errorf("the view queried directly: %v, want refused for its parameter", err)
	}
	json := `SELECT * FROM parameterized_views.execute_parameterized_query(
		query => 'SELECT * from psv.secure_checked_items',
		param_names => ARRAY ['app_end_userid'],
		param_values => ARRAY ['303'])`
	if v, err := alloyDBPSVRows(ctx, t, nil, app, json); err != nil || v != `{"bag_id":106,"timestamp":"2023-10-26T12:00:00","location":"Truck Bay E"}` {
		t.Errorf("execute_parameterized_query: %q, %v", v, err)
	}
	if _, err := alloyDBPSVRows(ctx, t, nil, app, strings.Replace(json, "'303'", "'abc'", 1)); err == nil || !strings.Contains(err.Error(), `invalid input syntax for type integer: "abc"`) {
		t.Errorf("a type mismatch: %v", err)
	}
	if _, err := alloyDBPSVRows(ctx, t, nil, app, strings.Replace(json, "SELECT * from", "DELETE FROM", 1)); err == nil || !strings.Contains(err.Error(), "DELETE is not allowed") {
		t.Errorf("a DELETE: %v", err)
	}
	nested := `SELECT * FROM parameterized_views.execute_parameterized_query(query => $q$` + json + `$q$, param_names => ARRAY['app_end_userid'], param_values => ARRAY['303'])`
	if _, err := alloyDBPSVRows(ctx, t, nil, app, nested); err == nil || !strings.Contains(err.Error(), "cannot be nested") {
		t.Errorf("a nested call: %v", err)
	}

	// CURSOR API, in a transaction.
	tx, err := app.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if v, err := alloyDBPSVRows(ctx, t, tx, nil, `SELECT * FROM parameterized_views.execute_parameterized_query(
		query => 'SELECT bag_id, location FROM psv.secure_checked_items',
		cursor_name => 'mycursor',
		param_names => ARRAY ['app_end_userid'],
		param_values => ARRAY ['456'])`); err != nil || v != "mycursor" {
		t.Errorf("the CURSOR API: %q, %v", v, err)
	}
	if v, err := alloyDBPSVRows(ctx, t, tx, nil, "FETCH ALL FROM mycursor"); err != nil || v != "102 | Loading Dock B" {
		t.Errorf("FETCH ALL FROM mycursor: %q, %v", v, err)
	}
	_ = tx.Rollback(ctx)

	// PREPARE ... AS RESTRICTED and EXECUTE ... WITH VIEW PARAMETERS.
	alloyDBExec(ctx, t, app, "PREPARE pquery (timestamp) AS RESTRICTED SELECT * FROM psv.secure_checked_items WHERE timestamp > $1")
	if v, err := alloyDBPSVRows(ctx, t, nil, app, "EXECUTE pquery ('2023-10-26 09:00:00') WITH VIEW PARAMETERS (app_end_userid = 101)"); err != nil || !strings.HasPrefix(v, "104 | ") || !strings.HasSuffix(v, " | Shipping Area C") {
		t.Errorf("EXECUTE pquery WITH VIEW PARAMETERS (app_end_userid = 101): %q, %v", v, err)
	}
	if v, err := alloyDBPSVRows(ctx, t, nil, app, "EXECUTE pquery ('2023-10-26 10:20:00') WITH VIEW PARAMETERS (app_end_userid = 123)"); err != nil || v != "" {
		t.Errorf("EXECUTE pquery after 10:20 WITH VIEW PARAMETERS (app_end_userid = 123): %q, %v, want no rows", v, err)
	}
	alloyDBExec(ctx, t, app, "PREPARE plain AS SELECT * FROM psv.secure_checked_items")
	if _, err := alloyDBPSVRows(ctx, t, nil, app, "EXECUTE plain WITH VIEW PARAMETERS (app_end_userid = 101)"); err == nil || !strings.Contains(err.Error(), "RESTRICTED") {
		t.Errorf("a statement not prepared AS RESTRICTED: %v", err)
	}

	// AlloyDB Studio's ExecuteSql takes the syntax too.
	res, err := c.ExecuteSql(ctx, &alloydbpb.ExecuteSqlRequest{Instance: primary, Database: "postgres", User: "postgres",
		UserCredential: &alloydbpb.ExecuteSqlRequest_Password{Password: "burrow-pw"},
		SqlStatement: "CREATE VIEW psv.by_location WITH (security_barrier) AS SELECT bag_id FROM psv.checked_items WHERE location = $@Where; " +
			"SELECT * FROM parameterized_views.execute_parameterized_query(query => 'SELECT * FROM psv.by_location', param_names => ARRAY['Where'], param_values => ARRAY['Warehouse A'])"})
	if err != nil || res.GetMetadata().GetStatus() != alloydbpb.ExecuteSqlMetadata_OK || len(res.GetSqlResults()) == 0 {
		t.Fatalf("ExecuteSql: %v, %v", res, err)
	}
	last := res.GetSqlResults()[len(res.GetSqlResults())-1]
	if len(last.GetRows()) != 1 || last.GetRows()[0].GetValues()[0].GetValue() != `{"bag_id":101}` {
		t.Errorf("ExecuteSql's execute_parameterized_query: %v", last)
	}
}
