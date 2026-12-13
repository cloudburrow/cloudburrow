//go:build compat

package compat

import (
	"context"
	"database/sql"
	"encoding/binary"
	"fmt"
	"math"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/aiplatform/apiv1/aiplatformpb"
	cloudsqlmysql "cloud.google.com/go/cloudsqlconn/mysql/mysql"
	sqladmin "google.golang.org/api/sqladmin/v1"
	"google.golang.org/protobuf/types/known/structpb"
)

// TestCloudSQLMySQLMLIntegration2428 (#2428): Cloud SQL for MySQL's
// Vertex AI integration, as docs.cloud.google.com/sql/docs/mysql/
// integrate-cloud-sql-with-vertex-ai and invoke-online-predictions give it
// (read 2026-12-03, re-read 2026-12-12), on MySQL 8.0: see
// testCloudSQLMySQLML. The official sqladmin client refuses
// settings.enableGoogleMlIntegration on MySQL 5.7 with Google's message.
// covers: sql.instances.insert, sql.instances.get, sql.instances.patch, sql.instances.delete
func TestCloudSQLMySQLMLIntegration2428(t *testing.T) {
	testCloudSQLMySQLML(t, "MYSQL_8_0", true)
}

// TestCloudSQLMySQLMLIntegration84_2454 (#2454): the same on MySQL 8.4,
// whose image builds the loadable function against 8.4's mysqld (its
// mangled my_message among them): Google's pages give "MySQL version
// 8.0.36 or above" (re-read 2026-12-12), which 8.4 is.
// covers: sql.instances.insert, sql.instances.get, sql.instances.patch, sql.instances.delete
func TestCloudSQLMySQLMLIntegration84_2454(t *testing.T) {
	testCloudSQLMySQLML(t, "MYSQL_8_4", false)
}

// testCloudSQLMySQLML creates a version instance with
// settings.enableGoogleMlIntegration and the
// cloudsql.enable_google_ml_integration flag; gcloud describes the setting
// and refuses a shared-core tier for it. Through the official Go
// connector, a user without EXECUTE on mysql.* is refused
// mysql.ml_embedding with MySQL's message, and mysql.ml_embedding reaches
// CloudBurrow's model gateway: where the local Agent Platform endpoint
// serves embeddings (LOCALAI, the alloydbai shard since #2454), it returns
// the vector the official PredictionClient gets for the same text, as
// float32 values; elsewhere the gateway answers that the endpoint is not
// running. A model in another region than the instance's is refused with
// Google's message (#2454). With the flag patched off, both functions are
// refused with Google's message, and nothing is sent; with the setting
// patched off (#2454) the functions stay, and fail "Failed to connect to
// remote host: Connection refused.", Google's troubleshooting answer.
// old also checks the refusal before MySQL 8.0.36.
func testCloudSQLMySQLML(t *testing.T, version string, old bool) {
	h := New(t)
	if os.Getenv(EnvCloudSQL) == "" || os.Getenv(EnvMySQL) == "" {
		t.Skip("needs --services cloudsql,cloudsql-mysql")
	}
	svc := sqlAdminService(t, h)
	project := h.Project()
	g := newGcloudSession(t, h)
	sfx := fmt.Sprint(time.Now().UnixNano() % 1e6)

	// Before MySQL 8.0.36: Google's troubleshooting table's message.
	if old {
		_, err := svc.Instances.Insert(project, &sqladmin.DatabaseInstance{Name: "myml-old-" + sfx, DatabaseVersion: "MYSQL_5_7",
			Region: "us-central1", RootPassword: "Root-pass1",
			Settings: &sqladmin.Settings{Tier: "db-custom-2-7680", EnableGoogleMlIntegration: true}}).Do()
		wantHTTP(t, "enableGoogleMlIntegration on MYSQL_5_7", err, http.StatusBadRequest)
		if err == nil || !strings.Contains(err.Error(), "Google ML integration API is supported only on MySQL version 8.0.36 or above.") {
			t.Errorf("MYSQL_5_7's refusal: %v", err)
		}
	}

	name := "myml-" + strings.ToLower(strings.ReplaceAll(strings.TrimPrefix(version, "MYSQL_"), "_", "")) + "-" + sfx
	op, err := svc.Instances.Insert(project, &sqladmin.DatabaseInstance{Name: name, DatabaseVersion: version,
		Region: "us-central1", RootPassword: "Root-pass1",
		Settings: &sqladmin.Settings{Tier: "db-custom-2-7680", EnableGoogleMlIntegration: true,
			DatabaseFlags: []*sqladmin.DatabaseFlags{{Name: "cloudsql.enable_google_ml_integration", Value: "on"}}}}).Do()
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
	if out, err := g.run(nil, "sql", "instances", "patch", name, "--project", project, "--tier=db-g1-small", "--quiet"); err == nil ||
		!strings.Contains(out, "Google ML Integration API is not supported on shared core instance. Please upsize your machine type.") {
		t.Errorf("gcloud patch --tier=db-g1-small: %v %s", err, out)
	}

	drv := "cloudsql-myml-" + sfx
	cleanup, err := cloudsqlmysql.RegisterDriver(drv, connectorOptions(h)...)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cleanup() }()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	open := func(user, password string) *sql.DB {
		t.Helper()
		db, err := sql.Open(drv, fmt.Sprintf("%s:%s@%s(%s)/", user, password, drv, in.ConnectionName))
		if err != nil {
			t.Fatal(err)
		}
		db.SetMaxOpenConns(1)
		t.Cleanup(func() { _ = db.Close() })
		return db
	}
	root := open("root", "Root-pass1")
	if _, err := root.ExecContext(ctx, "CREATE USER 'noexec'@'%' IDENTIFIED BY 'Noexec-pass1'"); err != nil {
		t.Fatal(err)
	}
	if _, err := open("noexec", "Noexec-pass1").ExecContext(ctx, "SELECT mysql.ml_embedding('text-embedding-005', 'x')"); err == nil ||
		!strings.Contains(err.Error(), "execute command denied to user 'noexec'@'%' for routine 'mysql.ml_embedding'") {
		t.Errorf("ml_embedding without EXECUTE: %v", err)
	}

	const text = "A burrow keeps the colony dry through the winter."
	var vec []byte
	err = root.QueryRowContext(ctx, "SELECT mysql.ml_embedding(?, ?)", embeddingModel, text).Scan(&vec)
	if os.Getenv(EnvLocalAI) == "" {
		// No local endpoint: the call reached the gateway, which says so.
		if err == nil || !strings.Contains(err.Error(), "local Agent Platform endpoint, which is not running") {
			t.Errorf("ml_embedding without the local endpoint: %d bytes, %v", len(vec), err)
		}
	} else {
		if err != nil {
			t.Fatalf("ml_embedding: %v", err)
		}
		pc := predictionClientAt(t, h, EnvLocalAI)
		inst, _ := structpb.NewValue(map[string]any{"content": text})
		resp, err := pc.Predict(ctx, &aiplatformpb.PredictRequest{
			Endpoint:  "projects/" + project + "/locations/us-central1/publishers/google/models/" + embeddingModel,
			Instances: []*structpb.Value{inst}})
		if err != nil {
			t.Fatal(err)
		}
		want := resp.GetPredictions()[0].GetStructValue().GetFields()["embeddings"].GetStructValue().GetFields()["values"].GetListValue().GetValues()
		if len(want) == 0 || len(vec) != 4*len(want) {
			t.Fatalf("ml_embedding: %d bytes, the PredictionClient's %d values", len(vec), len(want))
		}
		for i, w := range want {
			got := math.Float32frombits(binary.LittleEndian.Uint32(vec[4*i:]))
			if math.Abs(float64(got)-w.GetNumberValue()) > 1e-5 {
				t.Fatalf("value %d = %v, the PredictionClient's %v", i, got, w.GetNumberValue())
			}
		}
		t.Logf("ml_embedding: %d values, the PredictionClient's", len(want))
	}

	// A model in another region than the instance's (us-central1).
	other := "projects/" + project + "/locations/europe-west4/publishers/google/models/" + embeddingModel
	if err := root.QueryRowContext(ctx, "SELECT mysql.ml_embedding(?, 'x')", other).Scan(&vec); err == nil ||
		!strings.Contains(err.Error(), "Cloud SQL attempts to send a request to Vertex AI. However, the instance is in the us-central1 region, "+
			"but the Vertex AI endpoint is in the europe-west4 region. Make sure the instance and endpoint are in the same region.") {
		t.Errorf("ml_embedding of another region's model: %d bytes, %v", len(vec), err)
	}

	// The flag off: the server restarts, and every call is refused with
	// Google's message ("Cannot invoke ml_predict_row if
	// 'cloudsql.enable_google_ml_integration' is off.").
	pop, err := svc.Instances.Patch(project, name, &sqladmin.DatabaseInstance{Settings: &sqladmin.Settings{
		DatabaseFlags: []*sqladmin.DatabaseFlags{{Name: "cloudsql.enable_google_ml_integration", Value: "off"}}}}).Do()
	if err != nil {
		t.Fatal(err)
	}
	waitSQLOp(t, svc, project, pop)
	off := open("root", "Root-pass1")
	var reply sql.NullString
	if err := off.QueryRowContext(ctx, "SELECT mysql.ml_predict_row('publishers/google/models/gemini-2.0-flash:generateContent', '{\"contents\":[]}')").Scan(&reply); err == nil ||
		!strings.Contains(err.Error(), "Cannot invoke ml_predict_row if 'cloudsql.enable_google_ml_integration' is off.") {
		t.Errorf("ml_predict_row with the flag off: %v %v", reply, err)
	}
	if err := off.QueryRowContext(ctx, "SELECT mysql.ml_embedding(?, 'x')", embeddingModel).Scan(&vec); err == nil ||
		!strings.Contains(err.Error(), "Cannot invoke ml_embedding if 'cloudsql.enable_google_ml_integration' is off.") {
		t.Errorf("ml_embedding with the flag off: %d bytes, %v", len(vec), err)
	}

	// The setting off (#2454): the server restarts on the same image
	// without the gateway; the functions stay, and a call cannot connect.
	pop, err = svc.Instances.Patch(project, name, &sqladmin.DatabaseInstance{Settings: &sqladmin.Settings{
		EnableGoogleMlIntegration: false, ForceSendFields: []string{"EnableGoogleMlIntegration"}}}).Do()
	if err != nil {
		t.Fatal(err)
	}
	waitSQLOp(t, svc, project, pop)
	unset := open("root", "Root-pass1")
	var n int
	if err := unset.QueryRowContext(ctx, "SELECT COUNT(*) FROM information_schema.ROUTINES WHERE ROUTINE_SCHEMA = 'mysql' AND ROUTINE_NAME IN ('ml_embedding', 'ml_predict_row')").Scan(&n); err != nil || n != 2 {
		t.Errorf("the functions with the setting off: %d, %v", n, err)
	}
	for _, q := range []string{"SELECT mysql.ml_embedding('" + embeddingModel + "', 'x')", "SELECT mysql.ml_predict_row('publishers/google/models/gemini-2.0-flash:generateContent', '{}')"} {
		if err := unset.QueryRowContext(ctx, q).Scan(&reply); err == nil || !strings.Contains(err.Error(), "Failed to connect to remote host: Connection refused.") {
			t.Errorf("%s with the setting off: %v %v", q, reply, err)
		}
	}
}
