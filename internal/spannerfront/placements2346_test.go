package spannerfront

import (
	"context"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/spanner/apiv1/spannerpb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestSplitLeaseTakesReadLeaseRegionsOut(t *testing.T) {
	for _, c := range []struct{ in, rest, value string }{
		{`CREATE PLACEMENT p OPTIONS (instance_partition="x", read_lease_regions="us-east1,us-west1")`, `CREATE PLACEMENT p OPTIONS (instance_partition="x")`, "us-east1,us-west1"},
		{`CREATE PLACEMENT p WITH (read_lease_regions='us-east1', instance_partition='x', default_leader='us-east4')`, `CREATE PLACEMENT p WITH (instance_partition='x', default_leader='us-east4')`, "us-east1"},
		{`CREATE PLACEMENT p OPTIONS (instance_partition="x", read_lease_regions=NULL)`, `CREATE PLACEMENT p OPTIONS (instance_partition="x")`, ""},
	} {
		rest, v, had := splitLease(c.in)
		if !had || rest != c.rest || v != c.value {
			t.Errorf("splitLease(%s) = %q, %q, %v; want %q, %q", c.in, rest, v, had, c.rest, c.value)
		}
	}
	if _, _, had := splitLease(`CREATE PLACEMENT p OPTIONS (instance_partition="x")`); had {
		t.Error("splitLease found a lease in a placement with none")
	}
	stmts, leases := takeLeases([]string{"CREATE TABLE T (A INT64) PRIMARY KEY (A)", `CREATE PLACEMENT Eu OPTIONS (instance_partition="x", read_lease_regions="europe-west4")`})
	if leases["eu"] != "europe-west4" || stmts[1] != `CREATE PLACEMENT Eu OPTIONS (instance_partition="x")` || stmts[0] != "CREATE TABLE T (A INT64) PRIMARY KEY (A)" {
		t.Errorf("takeLeases = %q, %v", stmts, leases)
	}
}

func TestWithLeasesPrintsThemBack(t *testing.T) {
	s := &Instances{leases: map[string]map[string]string{"db": {"eu": "europe-west4"}}}
	got := s.withLeases("db", false, []string{`CREATE PLACEMENT eu OPTIONS (instance_partition="x")`, "CREATE TABLE T (A INT64) PRIMARY KEY (A)"})
	if got[0] != `CREATE PLACEMENT eu OPTIONS (instance_partition="x", read_lease_regions = "europe-west4")` {
		t.Errorf("GoogleSQL: %q", got[0])
	}
	got = s.withLeases("db", false, []string{`CREATE PLACEMENT eu OPTIONS ( instance_partition = 'x' )`})
	if got[0] != `CREATE PLACEMENT eu OPTIONS ( instance_partition = 'x', read_lease_regions = 'europe-west4' )` {
		t.Errorf("GoogleSQL as the emulator prints it: %q", got[0])
	}
	got = s.withLeases("db", true, []string{`CREATE PLACEMENT eu WITH (instance_partition='x')`})
	if got[0] != `CREATE PLACEMENT eu WITH (instance_partition='x', read_lease_regions = 'europe-west4')` {
		t.Errorf("PostgreSQL: %q", got[0])
	}
	s.mu.Lock()
	s.dropLeasesLocked("db")
	s.mu.Unlock()
	if len(s.leases) != 0 {
		t.Errorf("after dropLeasesLocked: %v", s.leases)
	}
}

func TestCheckPlacementRules(t *testing.T) {
	s := &Instances{}
	code := func(existing, stmts []string) codes.Code {
		return status.Code(s.checkPlacementRules("UpdateDatabaseDdl", "db", existing, stmts))
	}
	if c := code(nil, []string{`ALTER PLACEMENT p SET OPTIONS (default_leader="us-east1")`}); c != codes.InvalidArgument {
		t.Errorf("ALTER PLACEMENT = %v", c)
	}
	var many []string
	for i := 0; i < 50; i++ {
		many = append(many, `CREATE PLACEMENT p`+strings.Repeat("x", i)+` OPTIONS (instance_partition="a")`)
	}
	if c := code(nil, many); c != codes.OK {
		t.Errorf("50 placements = %v", c)
	}
	if c := code(many, []string{`CREATE PLACEMENT q OPTIONS (instance_partition="a")`}); c != codes.FailedPrecondition {
		t.Errorf("a 51st placement = %v", c)
	}
	if c := code(many, []string{"DROP PLACEMENT p", `CREATE PLACEMENT q OPTIONS (instance_partition="a")`}); c != codes.OK {
		t.Errorf("a drop then a create at 50 = %v", c)
	}
	if c := code([]string{"CREATE SCHEMA sch"}, []string{`CREATE PLACEMENT q OPTIONS (instance_partition="a")`}); c != codes.FailedPrecondition {
		t.Errorf("a placement in a database with a named schema = %v", c)
	}
	if c := code([]string{`CREATE PLACEMENT q OPTIONS (instance_partition="a")`}, []string{"CREATE SCHEMA sch"}); c != codes.FailedPrecondition {
		t.Errorf("a named schema in a database with a placement = %v", c)
	}
	if c := code(nil, []string{"CREATE TABLE sch.T (A INT64, L STRING(MAX) NOT NULL PLACEMENT KEY) PRIMARY KEY (A)"}); c != codes.InvalidArgument {
		t.Errorf("a placement table in a named schema = %v", c)
	}
}

func TestPlacementTablesFromDDL(t *testing.T) {
	tabs := placementTablesFromDDL([]string{
		"CREATE TABLE Singers (\n  SingerId INT64 NOT NULL,\n  SingerName STRING(1024),\n  Location STRING(MAX) NOT NULL PLACEMENT KEY,\n) PRIMARY KEY(SingerId)",
		"CREATE TABLE plain (\n  id bigint NOT NULL,\n  PRIMARY KEY(id)\n)",
		"CREATE TABLE singers2 (\n  singerid bigint NOT NULL,\n  name character varying(1024),\n  location character varying(1024) NOT NULL PLACEMENT KEY,\n  PRIMARY KEY(singerid)\n)",
	})
	if len(tabs) != 2 {
		t.Fatalf("tables = %v", tabs)
	}
	if s := tabs["singers"]; s == nil || !s.pk["singerid"] || s.pk["location"] || !s.cols["singername"] || s.keyName != "location" {
		t.Errorf("Singers = %+v", tabs["singers"])
	}
	if s := tabs["singers2"]; s == nil || !s.pk["singerid"] || !s.cols["name"] {
		t.Errorf("singers2 = %+v", tabs["singers2"])
	}
}

func TestAnalyzePlacementSQL(t *testing.T) {
	tabs := placementTablesFromDDL([]string{"CREATE TABLE Singers (SingerId INT64 NOT NULL, Name STRING(MAX), Location STRING(MAX) NOT NULL PLACEMENT KEY) PRIMARY KEY(SingerId)"})
	for _, c := range []struct {
		sql            string
		insDel, nonKey string
	}{
		{"SELECT Name FROM Singers WHERE SingerId = 1", "", ""},
		{"SELECT Name FROM Singers WHERE Location = 'eu'", "", "Singers.location"},
		{"SELECT s.Name FROM Singers AS s WHERE s.Name = @n", "", "Singers.name"},
		{"UPDATE Singers s SET s.Location = 'asia' WHERE s.SingerId = 1", "", ""},
		{"UPDATE Singers SET Location = 'asia' WHERE Location = 'eu'", "", "Singers.location"},
		{"INSERT INTO Singers (SingerId, Name, Location) VALUES (1, 'a', 'eu')", "Singers", ""},
		{"DELETE FROM Singers WHERE SingerId = 1", "Singers", ""},
		{"SELECT 1 FROM Other WHERE Name = 'x'", "", ""},
		{"SELECT 1 FROM Other WHERE Id IN (SELECT SingerId FROM Singers WHERE Name = 'x')", "", "Singers.name"},
	} {
		u, ok := analyzePlacementSQL(c.sql, false, tabs)
		if !ok || u.insDel != c.insDel || u.nonKey != c.nonKey {
			t.Errorf("%s: %+v, %v; want insDel %q nonKey %q", c.sql, u, ok, c.insDel, c.nonKey)
		}
	}
}

func TestCheckPlacementStatementsInTransactions(t *testing.T) {
	s := &Instances{}
	s.placementTables.m = map[string]cachedPlacementTables{"projects/p/instances/i/databases/d": {at: time.Now().Add(time.Hour),
		tables: placementTablesFromDDL([]string{"CREATE TABLE Singers (SingerId INT64 NOT NULL, Name STRING(MAX), Location STRING(MAX) NOT NULL PLACEMENT KEY) PRIMARY KEY(SingerId)"})}}
	ctx := context.Background()
	session := "projects/p/instances/i/databases/d/sessions/s"
	rw := &spannerpb.TransactionSelector{Selector: &spannerpb.TransactionSelector_Begin{Begin: &spannerpb.TransactionOptions{Mode: &spannerpb.TransactionOptions_ReadWrite_{ReadWrite: &spannerpb.TransactionOptions_ReadWrite{}}}}}
	ro := &spannerpb.TransactionSelector{Selector: &spannerpb.TransactionSelector_Begin{Begin: &spannerpb.TransactionOptions{Mode: &spannerpb.TransactionOptions_ReadOnly_{ReadOnly: &spannerpb.TransactionOptions_ReadOnly{}}}}}
	id := func(b string) *spannerpb.TransactionSelector {
		return &spannerpb.TransactionSelector{Selector: &spannerpb.TransactionSelector_Id{Id: []byte(b)}}
	}
	run := func(sel *spannerpb.TransactionSelector, began string, sqls ...string) codes.Code {
		note, err := s.checkPlacementStatements(ctx, session, sel, sqls)
		if err == nil {
			note([]byte(began))
		}
		return status.Code(err)
	}
	if c := run(ro, "", "SELECT * FROM Singers WHERE Location = 'eu'"); c != codes.OK {
		t.Errorf("a read-only non-key WHERE = %v", c)
	}
	if c := run(rw, "", "SELECT * FROM Singers WHERE Location = 'eu'"); c != codes.InvalidArgument {
		t.Errorf("a read-write non-key WHERE = %v", c)
	}
	// tx1: an INSERT, then anything else, is refused.
	if c := run(rw, "tx1", "INSERT INTO Singers (SingerId, Name, Location) VALUES (1, 'a', 'default')"); c != codes.OK {
		t.Errorf("an INSERT alone = %v", c)
	}
	if c := run(id("tx1"), "", "UPDATE Singers SET Name = 'b' WHERE SingerId = 1"); c != codes.InvalidArgument {
		t.Errorf("a statement after an INSERT = %v", c)
	}
	// tx2: an UPDATE, then a DELETE, is refused.
	if c := run(rw, "tx2", "UPDATE Singers SET Name = 'b' WHERE SingerId = 1"); c != codes.OK {
		t.Errorf("an UPDATE = %v", c)
	}
	if c := run(id("tx2"), "", "DELETE FROM Singers WHERE SingerId = 1"); c != codes.InvalidArgument {
		t.Errorf("a DELETE after a statement = %v", c)
	}
	// a batch with an INSERT and another statement
	if c := run(rw, "tx3", "INSERT INTO Singers (SingerId, Name, Location) VALUES (2, 'a', 'default')", "UPDATE Singers SET Name = 'c' WHERE SingerId = 1"); c != codes.InvalidArgument {
		t.Errorf("a batch with an INSERT and an UPDATE = %v", c)
	}
	// partitioned DML: a non-key WHERE is allowed
	s.noteBegin(&spannerpb.TransactionOptions{Mode: &spannerpb.TransactionOptions_PartitionedDml_{PartitionedDml: &spannerpb.TransactionOptions_PartitionedDml{}}}, &spannerpb.Transaction{Id: []byte("pdml")})
	if c := run(id("pdml"), "", "UPDATE Singers SET Location = 'asia' WHERE Location = 'eu'"); c != codes.OK {
		t.Errorf("partitioned DML with a non-key WHERE = %v", c)
	}
}
