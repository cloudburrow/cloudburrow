package sqladmin

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"
)

// msStudioServer is a SQL Server instance's server on a TDS stand-in,
// whose app user signs in with "Right1!".
func msStudioServer(t *testing.T) (*tdsFake, *SQLServer) {
	f := newTDSFake(t)
	f.users["app"] = "Right1!"
	f.users["sqlserver"] = "Root1!"
	return f, &SQLServer{Name: "ms", Version: "SQLSERVER_2022_STANDARD", SAPassword: "unused", HostAddr: f.addr}
}

// TestSQLServerRunSQL (#1916): a SQL Server instance runs a batch as the
// user given, through the driver over TLS, as SQL Server answers it: a
// wrong password is the server's "Login failed" refusal (an authError);
// each result set is a result with its columns' types and its values as
// SQL Server writes them as text (binary as 0x and hex digits), each
// statement without rows "(N rows affected)"; PRINT's message is not a
// result; the first error ends the batch, the results before it kept;
// rowLimit cuts a result and marks it.
func TestSQLServerRunSQL(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	f, m := msStudioServer(t)

	_, err := m.RunSQL(ctx, "app", "wrong", "shop", "SELECT 1", 0)
	var ae authError
	if !errors.As(err, &ae) {
		t.Fatalf("a wrong password: %v", err)
	}
	if got := studioServerError(ae.error).Error(); got != "Login failed for user 'app'." {
		t.Errorf("the refusal in the server's words is %q", got)
	}

	when := time.Date(2026, 12, 1, 9, 30, 15, 123456700, time.UTC)
	guid := []byte{0x33, 0x22, 0x11, 0x00, 0x55, 0x44, 0x77, 0x66, 0x88, 0x99, 0xAA, 0xBB, 0xCC, 0xDD, 0xEE, 0xFF}
	script := "INSERT INTO t VALUES (1, N'burrow'), (2, NULL);\nPRINT 'done';\nSELECT * FROM t;"
	f.batches[script] = []tdsStep{
		{affected: 2},
		{info: "done"},
		{cols: []tdsCol{{"id", "int"}, {"name", "nvarchar"}, {"blob", "varbinary"}, {"ok", "bit"}, {"at", "datetime2"},
			{"g", "uniqueidentifier"}, {"price", "decimal"}},
			rows: [][]any{{1, "burrow", []byte{0xCA, 0xFE}, true, when, guid, 1999}, {2, nil, nil, false, nil, nil, -5}}},
	}
	res, err := m.RunSQL(ctx, "app", "Right1!", "shop", script, 0)
	if err != nil {
		t.Fatalf("the batch: %v", err)
	}
	if len(res) != 2 || res[0].Message != "(2 rows affected)" || len(res[0].Columns) != 0 {
		t.Fatalf("the batch's results: %+v", res)
	}
	var cols, types []string
	for _, c := range res[1].Columns {
		cols, types = append(cols, c["name"].(string)), append(types, c["type"].(string))
	}
	if strings.Join(cols, ",") != "id,name,blob,ok,at,g,price" ||
		strings.Join(types, ",") != "INT,NVARCHAR,VARBINARY,BIT,DATETIME2,UNIQUEIDENTIFIER,DECIMAL" {
		t.Errorf("the columns: %v %v", cols, types)
	}
	text := func(row []*string) string {
		var s []string
		for _, v := range row {
			if v == nil {
				s = append(s, "NULL")
			} else {
				s = append(s, *v)
			}
		}
		return strings.Join(s, "|")
	}
	if got, want := text(res[1].Rows[0]), "1|burrow|0xCAFE|1|2026-12-01 09:30:15.1234567|00112233-4455-6677-8899-AABBCCDDEEFF|19.99"; got != want {
		t.Errorf("row 1 is %s; want %s", got, want)
	}
	if got, want := text(res[1].Rows[1]), "2|NULL|NULL|0|NULL|NULL|-0.05"; got != want {
		t.Errorf("row 2 is %s; want %s", got, want)
	}
	if f.logins[len(f.logins)-1] != "app/shop" {
		t.Errorf("signed in as %v", f.logins)
	}

	// The first error ends the batch.
	f.batches["SELECT 1 AS n; SELECT * FROM nope; SELECT 2"] = []tdsStep{
		{cols: []tdsCol{{"n", "int"}}, rows: [][]any{{1}}},
		{errNum: 208, errMsg: "Invalid object name 'nope'."},
		{cols: []tdsCol{{"n", "int"}}, rows: [][]any{{2}}},
	}
	res, err = m.RunSQL(ctx, "app", "Right1!", "shop", "SELECT 1 AS n; SELECT * FROM nope; SELECT 2", 0)
	if err == nil || studioServerError(err).Error() != "Invalid object name 'nope'." || errors.As(err, &ae) {
		t.Errorf("a failing statement: %v", err)
	}
	if len(res) != 1 || *res[0].Rows[0][0] != "1" {
		t.Errorf("the results before the error: %+v", res)
	}

	// GO is sqlcmd's, not T-SQL: alone, the server takes it for a stored
	// procedure's name, as a batch's first statement may be.
	_, err = m.RunSQL(ctx, "app", "Right1!", "shop", "GO", 0)
	if err == nil || studioServerError(err).Error() != "Could not find stored procedure 'GO'." {
		t.Errorf("GO: %v", err)
	}

	// rowLimit.
	f.batches["SELECT n FROM nums"] = []tdsStep{{cols: []tdsCol{{"n", "int"}}, rows: [][]any{{1}, {2}, {3}}}}
	res, err = m.RunSQL(ctx, "app", "Right1!", "shop", "SELECT n FROM nums", 2)
	if err != nil || len(res) != 1 || len(res[0].Rows) != 2 || !res[0].More {
		t.Errorf("rowLimit 2 of 3 rows: %+v %v", res, err)
	}
}

// TestStudioSQLServer (#1916): Cloud SQL Studio on a SQL Server instance
// signs in with built-in database authentication only, refuses an IAM
// sign-in before it reaches the server, answers the server's own refusal
// of a wrong password, and runs at most 5 statements at once on an
// instance under 10 GB of memory (10 at 10 GB or more).
func TestStudioSQLServer(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	f, m := msStudioServer(t)
	srv := NewServer("", m)
	if got := srv.StudioEngine("p", "ms"); got != "SQLSERVER" {
		t.Errorf("StudioEngine = %q", got)
	}
	login := StudioLogin{Project: "p", Instance: "ms", Database: "shop", User: "app", Password: "nope"}
	_, _, err := srv.StudioSQL(ctx, login, "SELECT SUSER_SNAME()", 10)
	var signIn ErrStudioSignIn
	if !errors.As(err, &signIn) || err.Error() != "Login failed for user 'app'." {
		t.Errorf("a wrong password: %v", err)
	}
	_, _, err = srv.StudioSQL(ctx, StudioLogin{Project: "p", Instance: "ms", Database: "shop", IAMEmail: "me@example.com"}, "SELECT 1", 10)
	if !errors.As(err, &signIn) || !strings.Contains(err.Error(), "Cloud SQL Studio doesn't support Active Directory authentication") {
		t.Errorf("an IAM sign-in: %v", err)
	}
	if n := len(f.logins); n != 1 {
		t.Errorf("the IAM sign-in reached the server: %v", f.logins)
	}

	f.batches["SELECT SUSER_SNAME()"] = []tdsStep{{cols: []tdsCol{{"", "nvarchar"}}, rows: [][]any{{"app"}}}}
	login.Password = "Right1!"
	res, role, err := srv.StudioSQL(ctx, login, "SELECT SUSER_SNAME()", 10)
	if err != nil || role != "app" || len(res) != 1 || *res[0].Rows[0][0] != "app" || res[0].Types[0] != "NVARCHAR" {
		t.Fatalf("the right password: %+v %q %v", res, role, err)
	}
	if _, _, err := srv.StudioSQL(ctx, login, "SELECT * FROM nope", 10); err == nil || err.Error() != "Incorrect syntax near 'SELECT * FROM nope'." {
		t.Errorf("a refused statement: %v", err)
	}

	// The 6th concurrent run on an instance under 10 GB is refused.
	f.mu.Lock()
	f.block = make(chan struct{})
	f.mu.Unlock()
	before := len(f.ran)
	var wg sync.WaitGroup
	for range 5 {
		wg.Add(1)
		go func() { defer wg.Done(); _, _, _ = srv.StudioSQL(ctx, login, "SELECT SUSER_SNAME()", 10) }()
	}
	for {
		f.mu.Lock()
		n := len(f.ran)
		f.mu.Unlock()
		if n >= before+5 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	_, _, err = srv.StudioSQL(ctx, login, "SELECT SUSER_SNAME()", 10)
	if err == nil || err.Error() != "At most '5' concurrent queries may be run on this instance. Try again later." {
		t.Errorf("the 6th concurrent run: %v", err)
	}
	f.mu.Lock()
	close(f.block)
	f.block = nil
	f.mu.Unlock()
	wg.Wait()

	for tier, want := range map[string]int{"": 5, "db-custom-2-8192": 5, "db-custom-4-10240": 10, "db-custom-8-32768": 10} {
		if got := studioSQLServerLimit(tier); got != want {
			t.Errorf("the limit on %q is %d; want %d", tier, got, want)
		}
	}
}
