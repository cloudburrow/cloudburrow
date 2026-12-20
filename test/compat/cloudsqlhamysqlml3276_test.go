//go:build compat

package compat

import (
	"context"
	"database/sql"
	"fmt"
	"math"
	"os"
	"strings"
	"testing"
	"time"

	cloudsqlmysql "cloud.google.com/go/cloudsqlconn/mysql/mysql"
	sqladmin "google.golang.org/api/sqladmin/v1"
)

// TestCloudSQLMySQLHighAvailabilityML3276 (#3276): a high-availability
// (REGIONAL) MYSQL_8_4 instance created through the official Go client
// with settings.enableGoogleMlIntegration, the
// cloudsql.enable_google_ml_integration flag and cloudsql_vector on keeps
// the Agent Platform integration's functions and the vector functions on
// whichever server is its primary, as Google's do: after
// instances.failover, and after a second one back to the first zone (whose
// server was rebuilt as the standby meanwhile), mysql.ml_embedding reaches
// Cloud SQL's model gateway through the official connector (it returns a
// vector where the local Agent Platform endpoint runs, and otherwise the
// gateway answers that the endpoint is not running), and string_to_vector,
// vector_to_string and l2_squared_distance answer over the rows written
// before the failovers. Before the fix the standby's command skipped the
// image's entrypoint, which makes those functions at every start, so the
// promoted standby had none of them.
// covers: sql.instances.insert, sql.instances.get, sql.instances.failover, sql.instances.delete, sql.connect.get, sql.connect.generateEphemeral
func TestCloudSQLMySQLHighAvailabilityML3276(t *testing.T) {
	h := New(t)
	if os.Getenv(EnvCloudSQL) == "" || os.Getenv(EnvMySQL) == "" {
		t.Skip("needs --services cloudsql,cloudsql-mysql")
	}
	svc := sqlAdminService(t, h)
	project := h.Project()
	sfx := fmt.Sprint(time.Now().UnixNano() % 1e6)
	name := "myml-ha-" + sfx
	in := createSQLInstance(t, svc, project, &sqladmin.DatabaseInstance{Name: name, DatabaseVersion: "MYSQL_8_4",
		Region: "us-central1", RootPassword: "Root-pass1", Settings: &sqladmin.Settings{Tier: "db-custom-2-7680",
			AvailabilityType: "REGIONAL", EnableGoogleMlIntegration: true,
			DatabaseFlags: []*sqladmin.DatabaseFlags{{Name: "cloudsql.enable_google_ml_integration", Value: "on"},
				{Name: "cloudsql_vector", Value: "on"}}}})
	if in.State != "RUNNABLE" || in.Settings.AvailabilityType != "REGIONAL" || !in.Settings.EnableGoogleMlIntegration ||
		in.SecondaryGceZone == "" || in.SecondaryGceZone == in.GceZone {
		t.Fatalf("instance: state %s, %s, enableGoogleMlIntegration %v, zones %s and %s", in.State,
			in.Settings.AvailabilityType, in.Settings.EnableGoogleMlIntegration, in.GceZone, in.SecondaryGceZone)
	}

	drv := "cloudsql-myml-ha-" + sfx
	cleanup, err := cloudsqlmysql.RegisterDriver(drv, connectorOptions(h)...)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cleanup() }()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Minute)
	defer cancel()
	open := func() *sql.DB {
		t.Helper()
		db, err := sql.Open(drv, fmt.Sprintf("root:Root-pass1@%s(%s)/", drv, in.ConnectionName))
		if err != nil {
			t.Fatal(err)
		}
		db.SetMaxOpenConns(1)
		t.Cleanup(func() { _ = db.Close() })
		return db
	}
	db := open()
	for _, q := range []string{"CREATE DATABASE vec",
		"CREATE TABLE vec.books (id INT PRIMARY KEY, embedding VECTOR(3) USING VARBINARY)",
		"INSERT INTO vec.books VALUES (1, string_to_vector('[1,2,3]')), (2, string_to_vector('[-1,0.5,4]'))"} {
		if _, err := db.ExecContext(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}

	// functions checks, on the instance's primary, the integration's two
	// functions and the vector functions.
	functions := func(db *sql.DB, what string) {
		t.Helper()
		var n int
		if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM information_schema.ROUTINES WHERE ROUTINE_SCHEMA = 'mysql' "+
			"AND ROUTINE_NAME IN ('ml_embedding', 'ml_predict_row')").Scan(&n); err != nil || n != 2 {
			t.Errorf("%s: %d of the integration's two functions, %v", what, n, err)
		}
		var vec []byte
		err := db.QueryRowContext(ctx, "SELECT mysql.ml_embedding(?, ?)", embeddingModel, "A burrow keeps the colony dry.").Scan(&vec)
		if os.Getenv(EnvLocalAI) == "" {
			// No local endpoint: the call reached the gateway, which says so.
			if err == nil || !strings.Contains(err.Error(), "local Agent Platform endpoint, which is not running") {
				t.Errorf("%s: ml_embedding without the local endpoint: %d bytes, %v", what, len(vec), err)
			}
		} else if err != nil || len(vec) == 0 || len(vec)%4 != 0 {
			t.Errorf("%s: ml_embedding: %d bytes, %v", what, len(vec), err)
		}
		var s sql.NullString
		if err := db.QueryRowContext(ctx, "SELECT vector_to_string(embedding) FROM vec.books WHERE id = 2").Scan(&s); err != nil || s.String != "[-1,0.5,4]" {
			t.Errorf("%s: vector_to_string = %v, %v", what, s, err)
		}
		var d float64
		// [1,2,3] to [1,2,2]: 1; [-1,0.5,4] to [1,2,2]: 4 + 2.25 + 4.
		for id, want := range map[int]float64{1: 1, 2: 10.25} {
			if err := db.QueryRowContext(ctx, "SELECT l2_squared_distance(embedding, string_to_vector('[1,2,2]')) FROM vec.books WHERE id = ?", id).Scan(&d); err != nil ||
				math.Abs(d-want) > 1e-6 {
				t.Errorf("%s: l2_squared_distance of row %d = %v, %v; want %v", what, id, d, err, want)
			}
		}
	}
	functions(db, "the first primary")

	zone := in.GceZone
	for i, what := range []string{"the promoted standby", "the first server, rebuilt as the standby and promoted again"} {
		// The standby is synchronous again before each failover.
		deadline := time.Now().Add(3 * time.Minute)
		for {
			var yes string
			err := db.QueryRowContext(ctx, haMySQL.synchronous).Scan(&yes)
			if err == nil && yes == "yes" {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("failover %d: the primary's standby is not synchronous: %q %v", i+1, yes, err)
			}
			time.Sleep(time.Second)
		}
		cur, err := svc.Instances.Get(project, name).Do()
		if err != nil {
			t.Fatal(err)
		}
		op, err := svc.Instances.Failover(project, name, &sqladmin.InstancesFailoverRequest{
			FailoverContext: &sqladmin.FailoverContext{SettingsVersion: cur.Settings.SettingsVersion}}).Do()
		if err != nil {
			t.Fatal(err)
		}
		if got := waitSQLOpDone(t, svc, project, op); got.Error != nil || got.OperationType != "FAILOVER" {
			t.Fatalf("failover %d: %+v %+v", i+1, got, got.Error)
		}
		after, err := svc.Instances.Get(project, name).Do()
		if err != nil {
			t.Fatal(err)
		}
		if after.State != "RUNNABLE" || after.GceZone == zone || after.SecondaryGceZone != zone {
			t.Errorf("after failover %d: state %s, zones %s and %s (was %s)", i+1, after.State, after.GceZone, after.SecondaryGceZone, zone)
		}
		zone = after.GceZone
		db = open()
		deadline = time.Now().Add(3 * time.Minute)
		for {
			var writable bool
			err := db.QueryRowContext(ctx, haMySQL.writable).Scan(&writable)
			if err == nil && writable {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("after failover %d the primary is not writable: %v", i+1, err)
			}
			time.Sleep(time.Second)
		}
		functions(db, what)
	}
}
