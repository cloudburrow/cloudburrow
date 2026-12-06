//go:build compat

package compat

import (
	"context"
	"database/sql"
	"fmt"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/cloudsqlconn/postgres/pgxv5"
	sqladmin "google.golang.org/api/sqladmin/v1"
)

// TestCloudSQLGoogleMLIntegration2420 (#2420): Cloud SQL for PostgreSQL's
// Vertex AI integration, as docs.cloud.google.com/sql/docs/postgres/
// integrate-cloud-sql-with-vertex-ai and model-endpoint-register-model
// give it (read 2026-12-03). The official sqladmin client refuses
// settings.enableGoogleMlIntegration on PostgreSQL 11 with Google's
// message, and creates a PostgreSQL 17 instance with it and the
// cloudsql.enable_google_ml_integration and
// google_ml_integration.enable_model_support flags; gcloud describes the
// setting and refuses a shared-core tier for it. Through the official Go
// connector, CREATE EXTENSION google_ml_integration makes version 1.4.3,
// a custom embedding model on this machine is registered and
// google_ml.embedding returns its vector through CloudBurrow's model
// gateway, and with the flag off a call is refused with Google's message.
// covers: sql.instances.insert, sql.instances.get, sql.instances.patch, sql.instances.delete
func TestCloudSQLGoogleMLIntegration2420(t *testing.T) {
	h := New(t)
	if os.Getenv(EnvCloudSQL) == "" {
		t.Skip("needs --services cloudsql")
	}
	svc := sqlAdminService(t, h)
	project := h.Project()
	g := newGcloudSession(t, h)
	stub := newMLStub(t)
	sfx := fmt.Sprint(time.Now().UnixNano() % 1e6)

	// Before PostgreSQL 12: Google's troubleshooting table's message.
	_, err := svc.Instances.Insert(project, &sqladmin.DatabaseInstance{Name: "ml-old-" + sfx, DatabaseVersion: "POSTGRES_11",
		Region: "us-central1", RootPassword: "Root-pass1",
		Settings: &sqladmin.Settings{Tier: "db-custom-2-7680", EnableGoogleMlIntegration: true}}).Do()
	wantHTTP(t, "enableGoogleMlIntegration on POSTGRES_11", err, http.StatusBadRequest)
	if err == nil || !strings.Contains(err.Error(), "Google ML integration API is supported only on Postgres version 12 or above.") {
		t.Errorf("POSTGRES_11's refusal: %v", err)
	}

	name := "ml-" + sfx
	op, err := svc.Instances.Insert(project, &sqladmin.DatabaseInstance{Name: name, DatabaseVersion: "POSTGRES_17",
		Region: "us-central1", RootPassword: "Root-pass1",
		Settings: &sqladmin.Settings{Tier: "db-custom-2-7680", EnableGoogleMlIntegration: true,
			DatabaseFlags: []*sqladmin.DatabaseFlags{
				{Name: "cloudsql.enable_google_ml_integration", Value: "on"},
				{Name: "google_ml_integration.enable_model_support", Value: "on"}}}}).Do()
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
	if out := g.must("sql", "instances", "describe", name, "--project", project, "--format=value(settings.enableGoogleMlIntegration)"); strings.TrimSpace(out) != "True" {
		t.Errorf("gcloud describe's enableGoogleMlIntegration = %q", out)
	}
	// A shared-core tier: refused, and nothing changes.
	if out, err := g.run(nil, "sql", "instances", "patch", name, "--project", project, "--tier=db-g1-small", "--quiet"); err == nil ||
		!strings.Contains(out, "Google ML Integration API is not supported on shared core instance.") {
		t.Errorf("gcloud patch --tier=db-g1-small: %v %s", err, out)
	}

	drv := "cloudsql-ml-" + sfx
	cleanup, err := pgxv5.RegisterDriver(drv, connectorOptions(h)...)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	db, err := sql.Open(drv, fmt.Sprintf("host=%s user=postgres password=Root-pass1 dbname=postgres sslmode=disable", in.ConnectionName))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	exec := func(q string) {
		t.Helper()
		if _, err := db.ExecContext(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	exec("CREATE EXTENSION IF NOT EXISTS google_ml_integration CASCADE")
	var version string
	if err := db.QueryRowContext(ctx, "SELECT extversion FROM pg_extension WHERE extname = 'google_ml_integration'").Scan(&version); err != nil || version != "1.4.3" {
		t.Fatalf("google_ml_integration's version = %q, %v", version, err)
	}
	exec(`CREATE SCHEMA app`)
	exec(`CREATE FUNCTION app.embed_in(model_id varchar(100), input_text text) RETURNS json LANGUAGE sql
		AS $$ SELECT json_build_object('text', input_text) $$`)
	exec(`CREATE FUNCTION app.embed_out(model_id varchar(100), response_json json) RETURNS real[] LANGUAGE sql
		AS $$ SELECT array_agg(v::real ORDER BY o) FROM json_array_elements_text(response_json->'vector') WITH ORDINALITY AS e(v, o) $$`)
	exec(fmt.Sprintf(`CALL google_ml.create_model(model_id => 'stub-embed', model_request_url => '%s', model_provider => 'custom',
		model_type => 'text_embedding', model_qualified_name => 'stub-embedder',
		model_in_transform_fn => 'app.embed_in', model_out_transform_fn => 'app.embed_out')`, stub.url("/embed")))
	var vec string
	if err := db.QueryRowContext(ctx, "SELECT google_ml.embedding(model_id => 'stub-embed', contents => 'hello burrow')::text").Scan(&vec); err != nil ||
		vec != "{12,1,2}" {
		t.Fatalf("google_ml.embedding = %q, %v", vec, err)
	}
	if rs := stub.requests("/embed"); len(rs) != 1 || rs[0].Body["text"] != "hello burrow" {
		t.Errorf("the embedding request = %+v", rs)
	}
	// The flag off: Google's refusal ("Cannot invoke ml_predict_row if
	// 'cloudsql.enable_google_ml_integration' is off."), here for the
	// session's setting.
	exec("SET cloudsql.enable_google_ml_integration = off")
	if _, err := db.ExecContext(ctx, "SELECT ml_predict_row('publishers/google/models/text-embedding-005', '{}')"); err == nil ||
		!strings.Contains(err.Error(), "Cannot invoke ml_predict_row if 'cloudsql.enable_google_ml_integration' is off.") {
		t.Errorf("ml_predict_row with the flag off: %v", err)
	}
	if _, err := db.ExecContext(ctx, "SELECT google_ml.embedding('stub-embed', 'x')"); err == nil ||
		!strings.Contains(err.Error(), "Cannot invoke embedding if 'cloudsql.enable_google_ml_integration' is off.") {
		t.Errorf("embedding with the flag off: %v", err)
	}
	if n := len(stub.requests("/embed")); n != 1 {
		t.Errorf("the model was called %d times, want 1", n)
	}
}
