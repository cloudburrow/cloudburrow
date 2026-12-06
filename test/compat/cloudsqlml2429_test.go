//go:build compat

package compat

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/cloudsqlconn/postgres/pgxv5"
	sqladmin "google.golang.org/api/sqladmin/v1"
)

// TestCloudSQLGoogleMLIntegrationPostgres12_2429 (#2429): Cloud SQL's
// google_ml_integration on PostgreSQL 12, the oldest version Google's
// extensions page gives it on ("PostgreSQL 12 and later use version
// 1.4.3"), with Cloud SQL's 1.4.x surface (model-endpoint-management-reference,
// model-endpoint-register-model, read 2026-12-05). Through the official
// sqladmin client and Go connector: 1.4.2 and 1.4.3 are available, 1.4.3
// by default; CREATE EXTENSION ... VERSION '1.4.2' and ALTER EXTENSION
// ... UPDATE TO '1.4.3' work; there is no ai schema and no AlloyDB-only
// model type; google_ml.embedding(model_id =>, contents =>) returns a
// custom model's vector. With settings.enableGoogleMlIntegration turned
// off the extension stays and a call fails as Google's troubleshooting
// table gives it ("Failed to connect to remote host: Connection
// refused."); turned on again, the call works.
// covers: sql.instances.insert, sql.instances.get, sql.instances.patch, sql.instances.delete
func TestCloudSQLGoogleMLIntegrationPostgres12_2429(t *testing.T) {
	h := New(t)
	if os.Getenv(EnvCloudSQL) == "" {
		t.Skip("needs --services cloudsql")
	}
	svc := sqlAdminService(t, h)
	project := h.Project()
	stub := newMLStub(t)
	name := fmt.Sprint("ml12-", time.Now().UnixNano()%1e6)
	flags := []*sqladmin.DatabaseFlags{{Name: "cloudsql.enable_google_ml_integration", Value: "on"},
		{Name: "google_ml_integration.enable_model_support", Value: "on"}}
	op, err := svc.Instances.Insert(project, &sqladmin.DatabaseInstance{Name: name, DatabaseVersion: "POSTGRES_12",
		Region: "us-central1", RootPassword: "Root-pass1",
		Settings: &sqladmin.Settings{Tier: "db-custom-2-7680", EnableGoogleMlIntegration: true, DatabaseFlags: flags}}).Do()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if d, err := svc.Instances.Delete(project, name).Do(); err == nil {
			waitSQLOp(t, svc, project, d)
		}
	})
	waitSQLOp(t, svc, project, op)
	in, err := svc.Instances.Get(project, name).Do()
	if err != nil {
		t.Fatal(err)
	}
	if in.State != "RUNNABLE" || !in.Settings.EnableGoogleMlIntegration {
		t.Fatalf("instance: state %s, enableGoogleMlIntegration %v", in.State, in.Settings.EnableGoogleMlIntegration)
	}

	drv := "cloudsql-ml12-" + name
	cleanup, err := pgxv5.RegisterDriver(drv, connectorOptions(h)...)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	open := func(dbname string) *sql.DB {
		t.Helper()
		db, err := sql.Open(drv, fmt.Sprintf("host=%s user=postgres password=Root-pass1 dbname=%s sslmode=disable", in.ConnectionName, dbname))
		if err != nil {
			t.Fatal(err)
		}
		db.SetMaxOpenConns(1)
		return db
	}
	db := open("postgres")
	defer db.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Minute)
	defer cancel()
	exec := func(db *sql.DB, q string) {
		t.Helper()
		if _, err := db.ExecContext(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	one := func(db *sql.DB, q string) string {
		t.Helper()
		var s sql.NullString
		if err := db.QueryRowContext(ctx, q).Scan(&s); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		return s.String
	}
	if v := one(db, "SELECT string_agg(version, ',' ORDER BY version) FROM pg_available_extension_versions WHERE name = 'google_ml_integration'"); v != "1.4.2,1.4.3" {
		t.Errorf("google_ml_integration's available versions = %q", v)
	}
	if v := one(db, "SELECT default_version FROM pg_available_extensions WHERE name = 'google_ml_integration'"); v != "1.4.3" {
		t.Errorf("default version = %q", v)
	}
	exec(db, "CREATE EXTENSION IF NOT EXISTS google_ml_integration CASCADE")
	if v := one(db, "SELECT extversion FROM pg_extension WHERE extname = 'google_ml_integration'"); v != "1.4.3" {
		t.Errorf("extversion = %q", v)
	}
	if v := one(db, "SELECT count(*)::text FROM pg_namespace WHERE nspname = 'ai'"); v != "0" {
		t.Errorf("the ai schema exists (%s): it is AlloyDB AI's", v)
	}
	// model-endpoint-register-model's 1.4.2, updated to 1.4.3.
	exec(db, "CREATE DATABASE ml142")
	db2 := open("ml142")
	exec(db2, "CREATE EXTENSION google_ml_integration VERSION '1.4.2'")
	if v := one(db2, "SELECT extversion FROM pg_extension WHERE extname = 'google_ml_integration'"); v != "1.4.2" {
		t.Errorf("CREATE EXTENSION ... VERSION '1.4.2' made %q", v)
	}
	exec(db2, "ALTER EXTENSION google_ml_integration UPDATE TO '1.4.3'")
	if v := one(db2, "SELECT extversion FROM pg_extension WHERE extname = 'google_ml_integration'"); v != "1.4.3" {
		t.Errorf("ALTER EXTENSION ... UPDATE TO '1.4.3' made %q", v)
	}
	db2.Close()

	// model_type is text_embedding or generic on Cloud SQL.
	if _, err := db.ExecContext(ctx, `CALL google_ml.create_model(model_id => 'an-llm', model_request_url => 'https://example.com/v1', model_type => 'llm')`); err == nil {
		t.Error("create_model with model_type llm: no error")
	}
	exec(db, `CREATE FUNCTION embed_in(model_id varchar(100), input_text text) RETURNS json LANGUAGE sql
		AS $$ SELECT json_build_object('text', input_text) $$`)
	exec(db, `CREATE FUNCTION embed_out(model_id varchar(100), response_json json) RETURNS real[] LANGUAGE sql
		AS $$ SELECT array_agg(v::real ORDER BY o) FROM json_array_elements_text(response_json->'vector') WITH ORDINALITY AS e(v, o) $$`)
	exec(db, fmt.Sprintf(`CALL google_ml.create_model(model_id => 'stub-embed', model_request_url => '%s', model_provider => 'custom',
		model_type => 'text_embedding', model_qualified_name => 'stub-embedder',
		model_in_transform_fn => 'embed_in', model_out_transform_fn => 'embed_out')`, stub.url("/embed")))
	embed := "SELECT google_ml.embedding(model_id => 'stub-embed', contents => 'hello twelve')::text"
	if v := one(db, embed); v != "{12,1,2}" {
		t.Fatalf("google_ml.embedding = %q", v)
	}
	db.Close()

	// The setting off: the server restarts, the extension stays, a call
	// cannot reach the model.
	patch := func(on bool) {
		t.Helper()
		op, err := svc.Instances.Patch(project, name, &sqladmin.DatabaseInstance{Settings: &sqladmin.Settings{
			EnableGoogleMlIntegration: on, ForceSendFields: []string{"EnableGoogleMlIntegration"}}}).Do()
		if err != nil {
			t.Fatal(err)
		}
		waitSQLOp(t, svc, project, op)
	}
	patch(false)
	db = open("postgres")
	defer db.Close()
	if v := one(db, "SELECT extversion FROM pg_extension WHERE extname = 'google_ml_integration'"); v != "1.4.3" {
		t.Errorf("without the setting, extversion = %q", v)
	}
	if _, err := db.ExecContext(ctx, embed); err == nil || !strings.Contains(err.Error(), "Failed to connect to remote host: Connection refused.") {
		t.Errorf("google_ml.embedding without the setting: %v", err)
	}
	db.Close()
	patch(true)
	db = open("postgres")
	if v := one(db, embed); v != "{12,1,2}" {
		t.Errorf("google_ml.embedding with the setting on again = %q", v)
	}
	if n := len(stub.requests("/embed")); n != 2 {
		t.Errorf("the model was called %d times, want 2", n)
	}
}
