package sqladmin

import (
	"net/http"
	"strconv"
	"strings"
)

// Cloud SQL's integration with Vertex AI (#2420), as
// docs.cloud.google.com/sql/docs/postgres/integrate-cloud-sql-with-vertex-ai
// gives it (read 2026-12-03): settings.enableGoogleMlIntegration on a
// PostgreSQL 12 or later instance, with the database flag
// cloudsql.enable_google_ml_integration on, lets the google_ml_integration
// extension call models. CloudBurrow's server answers those calls from the
// instance's local Agent Platform models through the model gateway it
// shares with AlloyDB (internal/service/alloydb/ml.go); nothing reaches
// Google.

// MLIntegrationFlag is the database flag the extension's model calls need
// on: "Cannot invoke ml_predict_row if 'cloudsql.enable_google_ml_integration'
// is off."
const MLIntegrationFlag = "cloudsql.enable_google_ml_integration"

// MLModelSupportFlag turns on model endpoint management (google_ml.*,
// model-endpoint-register-model).
const MLModelSupportFlag = "google_ml_integration.enable_model_support"

// mlFlags are the integration's flags, which the server itself is given.
var mlFlags = map[string]bool{MLIntegrationFlag: true, MLModelSupportFlag: true}

// GoogleMLIntegration reports whether spec's settings.enableGoogleMlIntegration
// is true.
func (s Spec) GoogleMLIntegration() bool {
	v, _ := s.Settings["enableGoogleMlIntegration"].(bool)
	return v
}

// mlIntegrationRefusal refuses enableGoogleMlIntegration where Cloud SQL
// does: before PostgreSQL 12 ("Google ML integration API is supported only
// on Postgres version 12 or above.") and on a shared-core tier ("Google ML
// Integration API is not supported on shared core instance."), both
// quoted from the page's troubleshooting table; MySQL's (#2428) as
// mysqlMLIntegrationRefusal gives it. SQL Server's is not built: 501.
func mlIntegrationRefusal(spec Spec) error {
	if !spec.GoogleMLIntegration() {
		return nil
	}
	v := spec.DatabaseVersion
	if spec.MySQL() {
		return mysqlMLIntegrationRefusal(spec)
	}
	if !strings.HasPrefix(v, "POSTGRES_") {
		return unimplemented("settings.enableGoogleMlIntegration on "+v,
			"only Cloud SQL for PostgreSQL's and MySQL's Vertex AI integrations are built (#2420, #2428)")
	}
	if major, _ := strconv.Atoi(strings.SplitN(strings.TrimPrefix(v, "POSTGRES_"), "_", 2)[0]); major < 12 {
		return Errorf(http.StatusBadRequest, "Google ML integration API is supported only on Postgres version 12 or above.")
	}
	if spec.Tier == "db-f1-micro" || spec.Tier == "db-g1-small" {
		return Errorf(http.StatusBadRequest, "Google ML Integration API is not supported on shared core instance.")
	}
	return nil
}

// MLIntegrationOn reports whether spec's server answers model calls: the
// setting true and its flag on. The extension is present whenever the
// setting is; with the flag off its calls are refused as Cloud SQL
// refuses them.
func (s Spec) MLIntegrationOn() bool {
	if !s.GoogleMLIntegration() {
		return false
	}
	for _, f := range s.Flags {
		if f.Name == MLIntegrationFlag {
			return strings.EqualFold(f.Value, "on")
		}
	}
	return false
}

// MySQLMLVersion reports whether spec is a MySQL server of a version with
// mysql.ml_embedding and mysql.ml_predict_row: 8.0.36 and later (#2454).
func (s Spec) MySQLMLVersion() bool { return s.MySQL() && mysql8036(s.DatabaseVersion) }

// MLRegion is the region the server's google_ml_integration names in
// Vertex AI's URLs: the instance's ("both the instance and endpoint must
// be in the same region").
func (s Spec) MLRegion() string { return s.region() }

// mysqlMLIntegrationRefusal refuses enableGoogleMlIntegration where Cloud
// SQL for MySQL does, in the words of
// docs.cloud.google.com/sql/docs/mysql/integrate-cloud-sql-with-vertex-ai's
// troubleshooting table (read 2026-12-03): before MySQL 8.0.36, and on a
// shared-core tier. MYSQL_8_0 is 8.0.46 here (components.CloudSQLMySQL80Image),
// and every maintenance version this emulator runs is past the
// R20240130 the page asks for.
func mysqlMLIntegrationRefusal(spec Spec) error {
	v := spec.DatabaseVersion
	// MySQL 9.7 (#3027) is past 8.0.36: its server runs the integration's
	// image as 8.0's and 8.4's do.
	supported := v == "MYSQL_8_0" || v == "MYSQL_8_4" || strings.HasPrefix(v, "MYSQL_8_4_") || mysql97(v)
	if minor, ok := strings.CutPrefix(v, "MYSQL_8_0_"); ok {
		n, err := strconv.Atoi(minor)
		supported = err == nil && n >= 36
	}
	if !supported {
		return Errorf(http.StatusBadRequest, "Google ML integration API is supported only on MySQL version 8.0.36 or above.")
	}
	if spec.Tier == "db-f1-micro" || spec.Tier == "db-g1-small" {
		return Errorf(http.StatusBadRequest, "Google ML Integration API is not supported on shared core instance. Please upsize your machine type.")
	}
	return nil
}
