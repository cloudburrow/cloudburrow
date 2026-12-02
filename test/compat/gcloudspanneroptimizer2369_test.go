//go:build compat

package compat

import (
	"encoding/json"
	"os"
	"os/exec"
	"strings"
	"testing"
)

// TestGcloudSpannerOptimizerOptions2369 (#2369), in the emulators shard:
// the query optimizer's database options and statistics packages through
// gcloud, configured by `cloudburrow gcloud-setup` alone, over Spanner's
// REST API, in both dialects, as Manage the query optimizer gives the
// commands (read 2026-12-01): `gcloud spanner databases ddl update db
// --ddl='ALTER DATABASE db SET OPTIONS ( optimizer_version = 6 )'`
// (PostgreSQL `SET spanner.optimizer_version = 6`), which `ddl describe`
// lists and `execute-sql --query-mode=PROFILE` reports as OPTIMIZER_VERSION,
// a statement hint winning over it; an out-of-range version refused; the
// SUPPORTED_OPTIMIZER_VERSIONS rows; and ANALYZE then ALTER STATISTICS,
// whose package SPANNER_STATISTICS lists and a hint may then name.
//
// covers: google.spanner.admin.database.v1.DatabaseAdmin/UpdateDatabaseDdl, google.spanner.admin.database.v1.DatabaseAdmin/GetDatabaseDdl, google.spanner.v1.Spanner/ExecuteSql
func TestGcloudSpannerOptimizerOptions2369(t *testing.T) {
	f := newSpannerAdmin(t, "gc-opt2369", "gcopt2369") // skips without CLOUDBURROW_TEST_SPANNER
	New(t).Endpoint(EnvSpannerREST)
	gc := gcloudAdminSession(t, f.project, "spanner")
	// gcloud's failures, read rather than fatal
	gcloud := gcloudBinary(t)
	gdir := t.TempDir()
	name := gcloudSetup(t, os.Getenv(EnvCLI), gdir)
	gcFails := func(args ...string) (string, bool) {
		cmd := exec.Command(gcloud, append(args, "--project", f.project, "--quiet")...)
		cmd.Env = append(gcloudTargetEnv(toolEnv()), "CLOUDSDK_CONFIG="+gdir, "CLOUDSDK_ACTIVE_CONFIG_NAME="+name)
		b, err := cmd.CombinedOutput()
		return string(b), err != nil
	}
	inst := strings.TrimPrefix(f.instance, "projects/"+f.project+"/instances/")

	for _, pg := range []bool{false, true} {
		dialect, db := "GoogleSQL", f.database[strings.LastIndex(f.database, "/")+1:]
		if pg {
			dialect, db = "PostgreSQL", "gcopt2369pg"
		}
		t.Run(dialect, func(t *testing.T) {
			sql := "SELECT Name FROM Items"
			if pg {
				gc("spanner", "databases", "create", db, "--instance="+inst, "--database-dialect=POSTGRESQL")
				t.Cleanup(func() { gcFails("spanner", "databases", "delete", db, "--instance="+inst) })
				gc("spanner", "databases", "ddl", "update", db, "--instance="+inst, "--ddl=CREATE TABLE items (id bigint PRIMARY KEY, name varchar)")
				sql = "SELECT name FROM items"
			}
			ddl := func(stmt string) string {
				return gc("spanner", "databases", "ddl", "update", db, "--instance="+inst, "--ddl="+stmt)
			}
			profile := func(q string) map[string]any {
				out := gc("spanner", "databases", "execute-sql", db, "--instance="+inst, "--sql="+q, "--query-mode=PROFILE", "--format=json")
				var r struct {
					Stats struct {
						QueryStats map[string]any `json:"queryStats"`
					} `json:"stats"`
				}
				if err := json.Unmarshal([]byte(out), &r); err != nil {
					t.Fatalf("execute-sql --query-mode=PROFILE --format=json: %v\n%s", err, out)
				}
				return r.Stats.QueryStats
			}
			setVersion := "ALTER DATABASE " + db + " SET OPTIONS ( optimizer_version = 6 )"
			badVersion := "ALTER DATABASE " + db + " SET OPTIONS ( optimizer_version = 10 )"
			h := func(s string) string { return "@{" + s + "} " + sql }
			if pg {
				setVersion = "ALTER DATABASE " + db + " SET spanner.optimizer_version = 6"
				badVersion = "ALTER DATABASE " + db + " SET spanner.optimizer_version = 10"
				h = func(s string) string { return "/*@" + s + "*/ " + sql }
			}
			ddl(setVersion)
			desc := gc("spanner", "databases", "ddl", "describe", db, "--instance="+inst)
			want := "optimizer_version = 6"
			if pg {
				want = `"spanner.optimizer_version" = 6`
			}
			if !strings.Contains(desc, want) {
				t.Errorf("ddl describe has no %q:\n%s", want, desc)
			}
			if v := profile(sql)["optimizer_version"]; v != "6" {
				t.Errorf("PROFILE after the database option 6: optimizer_version %v", v)
			}
			if v := profile(h("OPTIMIZER_VERSION=5"))["optimizer_version"]; v != "5" {
				t.Errorf("PROFILE with the hint 5: optimizer_version %v", v)
			}
			if out, failed := gcFails("spanner", "databases", "ddl", "update", db, "--instance="+inst, "--ddl="+badVersion); !failed ||
				!strings.Contains(out, "Query optimizer version: 10 is not supported") {
				t.Errorf("optimizer_version 10: failed %v:\n%s", failed, out)
			}

			versions := gc("spanner", "databases", "execute-sql", db, "--instance="+inst,
				"--sql=SELECT VERSION, RELEASE_DATE, IS_DEFAULT FROM SPANNER_SYS.SUPPORTED_OPTIMIZER_VERSIONS ORDER BY VERSION")
			for _, w := range []string{"2019-06-18", "2024-10-28", "2026-07-21"} {
				if !strings.Contains(versions, w) {
					t.Errorf("SUPPORTED_OPTIMIZER_VERSIONS has no %s:\n%s", w, versions)
				}
			}
			if strings.Contains(versions, "42") {
				t.Errorf("SUPPORTED_OPTIMIZER_VERSIONS has the engine's placeholder row:\n%s", versions)
			}

			ddl("ANALYZE")
			listSQL := "SELECT PACKAGE_NAME, ALLOW_GC FROM INFORMATION_SCHEMA.SPANNER_STATISTICS"
			if pg {
				listSQL = "SELECT package_name, allow_gc FROM information_schema.spanner_statistics"
			}
			list := func() []string {
				return strings.Fields(gc("spanner", "databases", "execute-sql", db, "--instance="+inst, "--sql="+listSQL))
			}
			// a table: the two headers, then the package and its allow_gc
			prefix, yes, no := "auto_", "True", "False"
			if pg {
				prefix, yes, no = "analyze_", "YES", "NO"
			}
			got := list()
			if len(got) != 4 || !strings.HasPrefix(got[2], prefix) || got[3] != yes {
				t.Fatalf("after ANALYZE, SPANNER_STATISTICS lists %q; want one %s package, allow_gc %s", got, prefix, yes)
			}
			pkg := got[2]
			if out, failed := gcFails("spanner", "databases", "execute-sql", db, "--instance="+inst, "--sql="+h("OPTIMIZER_STATISTICS_PACKAGE="+pkg)); !failed {
				t.Errorf("a collectable package by hint: no failure:\n%s", out)
			}
			if pg {
				ddl(`ALTER STATISTICS spanner."` + pkg + `" SET OPTIONS (allow_gc=false)`)
			} else {
				ddl("ALTER STATISTICS " + pkg + " SET OPTIONS (allow_gc=false)")
			}
			if got := list(); len(got) != 4 || got[3] != no {
				t.Errorf("after ALTER STATISTICS, SPANNER_STATISTICS lists %q; want allow_gc %s", got, no)
			}
			if p := profile(h("OPTIMIZER_STATISTICS_PACKAGE=" + pkg))["optimizer_statistics_package"]; p != pkg {
				t.Errorf("PROFILE with an exempt package's hint: optimizer_statistics_package %v; want %s", p, pkg)
			}
		})
	}
}
