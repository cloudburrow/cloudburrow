package repo

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// TestCloudSQLMLPartMajors3342: compat_part_cloudsql_majors gives a part
// every PostgreSQL version its tests name, including after a raw string
// whose own "}" is at column 0 (a Terraform module's), as CI's Cloud SQL
// parts now build no image themselves
// (CLOUDBURROW_CLOUDSQL_ML_PREBUILT_IMAGES, #3342): until #3342 such a "}"
// ended the function, and TestTerraformSQLDatabaseVersion's POSTGRES_14
// and POSTGRES_15 and TestTerraformSQLPostgres12Upgrade's POSTGRES_12 and
// POSTGRES_13 were missed (their instances built the images at test time).
func TestCloudSQLMLPartMajors3342(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("no bash")
	}
	items := filepath.Join(t.TempDir(), "items")
	if err := os.WriteFile(items, []byte("c\tTestTerraformSQLDatabaseVersion\nc\tTestTerraformSQLPostgres12Upgrade\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct{ services, want string }{
		{"cloudsql", "12 13 14 15 17"},
		{"cloudsql,cloudsql-mysql", "12 13 14 15 17 mysql-8.4"},
	} {
		cmd := exec.Command("bash", "--noprofile", "--norc", "-c", `. scripts/compat-shards.sh >/dev/null && compat_part_cloudsql_majors "$1" "$2"`, "_", items, c.services)
		cmd.Dir = filepath.Join("..", "..")
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("compat_part_cloudsql_majors: %v", err)
		}
		if got := strings.TrimSpace(string(out)); got != c.want {
			t.Errorf("services %s: majors %q, want %q", c.services, got, c.want)
		}
	}
}

// TestCloudSQLMLPrebuiltWiring3342: the load action sets
// CLOUDBURROW_CLOUDSQL_ML_PREBUILT_IMAGES, which the CLI reads, and the
// provisioner's Start fails when the image cannot be had, so CI's Cloud
// SQL parts never build an ML image at test time and no server starts
// without its extension (#3342).
func TestCloudSQLMLPrebuiltWiring3342(t *testing.T) {
	read := func(p ...string) string {
		t.Helper()
		b, err := os.ReadFile(filepath.Join(append([]string{"..", ".."}, p...)...))
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	if a := read(".github", "actions", "load-cloudsql-ml-images", "action.yml"); !strings.Contains(a, `echo "CLOUDBURROW_CLOUDSQL_ML_PREBUILT_IMAGES=1" >> "$GITHUB_ENV"`) {
		t.Error("load-cloudsql-ml-images does not set CLOUDBURROW_CLOUDSQL_ML_PREBUILT_IMAGES")
	}
	ml := read("cmd", "cloudburrow", "cloudsqlml.go")
	for _, want := range []string{
		`const cloudSQLMLPrebuiltEnv = "CLOUDBURROW_CLOUDSQL_ML_PREBUILT_IMAGES"`,
		"prebuilt: cloudSQLMLPrebuiltFromEnv()",
		"sqladmin.Errorf(http.StatusPreconditionFailed,",
		"sqladmin.Errorf(http.StatusServiceUnavailable,",
	} {
		if !strings.Contains(ml, want) {
			t.Errorf("cmd/cloudburrow/cloudsqlml.go does not contain %q", want)
		}
	}
	if !strings.Contains(read("cmd", "cloudburrow", "sqlinstances.go"), "if err := sqlML.ensure(ctx, spec); err != nil {\n\t\treturn err") {
		t.Error("cmd/cloudburrow/sqlinstances.go's Start does not fail when the ML image cannot be had (#3342)")
	}
	if ci := read(".github", "workflows", "ci.yml"); !strings.Contains(ci, "(needs.cloudsql-ml-images.result == 'success' || needs.cloudsql-ml-images.result == 'failure') &&") {
		t.Error("ci.yml's compat condition does not name cloudsql-ml-images")
	}
}
