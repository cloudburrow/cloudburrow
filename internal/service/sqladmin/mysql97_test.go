package sqladmin

import (
	"context"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"google.golang.org/api/option"
	sqladmin "google.golang.org/api/sqladmin/v1"

	"github.com/cloudburrow/cloudburrow/internal/apiauth/apiauthtest"
)

// TestMySQL97Version2829: through the official Go client a MYSQL_9_7
// instance is created on its own maintenance version, Enterprise Plus by
// default, with no newer version to upgrade to; its flags are 8.4's less
// those MySQL 9.7 removed, with those it added; and its vector search,
// Vertex AI integration and skip_character_set_client_handshake are taken
// (#3027).
func TestMySQL97Version2829(t *testing.T) {
	prov := newFakeProv()
	srv := NewServer("", newFake(), namedFake{fake: newFake(), name: "my", version: "MYSQL_8_4"})
	srv.EnableInstanceWrites(prov, filepath.Join(t.TempDir(), "instances.json"))
	ts := serve(t, srv)
	svc, err := sqladmin.NewService(context.Background(), option.WithEndpoint(ts.URL+"/"), apiauthtest.REST())
	if err != nil {
		t.Fatal(err)
	}
	op, err := svc.Instances.Insert("proj", &sqladmin.DatabaseInstance{Name: "nine", DatabaseVersion: "MYSQL_9_7",
		Settings: &sqladmin.Settings{Tier: "db-perf-optimized-N-2",
			DatabaseFlags: []*sqladmin.DatabaseFlags{{Name: "activate_mandatory_roles", Value: "off"}}}}).Do()
	if err != nil {
		t.Fatal(err)
	}
	if got := wait(t, svc, "proj", op); got.Error != nil {
		t.Fatalf("create: %+v", got.Error.Errors[0])
	}
	in, err := svc.Instances.Get("proj", "nine").Do()
	if err != nil {
		t.Fatal(err)
	}
	if in.DatabaseVersion != "MYSQL_9_7" || in.MaintenanceVersion != "MYSQL_9_7_4.R20261214.00_00" || len(in.UpgradableDatabaseVersions) != 0 {
		t.Errorf("instance: version %s maintenance %s upgradable %d", in.DatabaseVersion, in.MaintenanceVersion, len(in.UpgradableDatabaseVersions))
	}
	if editionOf(Spec{DatabaseVersion: "MYSQL_9_7"}) != "ENTERPRISE_PLUS" {
		t.Error("MYSQL_9_7's default edition is not ENTERPRISE_PLUS")
	}

	insert := func(version string, f ...*sqladmin.DatabaseFlags) error {
		_, err := svc.Instances.Insert("proj", &sqladmin.DatabaseInstance{Name: "bad", DatabaseVersion: version,
			Settings: &sqladmin.Settings{Tier: "db-perf-optimized-N-2", DatabaseFlags: f}}).Do()
		return err
	}
	for _, c := range []struct {
		what string
		err  error
		want string
	}{
		{"innodb_log_file_size on 9.7, which removed it", insert("MYSQL_9_7", &sqladmin.DatabaseFlags{Name: "innodb_log_file_size", Value: "4194304"}), "404"},
		{"replica_parallel_workers on 9.7", insert("MYSQL_9_7", &sqladmin.DatabaseFlags{Name: "replica_parallel_workers", Value: "4"}), "404"},
		{"activate_mandatory_roles on 8.4, which lacks it", insert("MYSQL_8_4", &sqladmin.DatabaseFlags{Name: "activate_mandatory_roles", Value: "on"}), "404"},
	} {
		if c.err == nil || !strings.Contains(c.err.Error(), c.want) {
			t.Errorf("%s: %v, want %s", c.what, c.err, c.want)
		}
	}
	// #3027: taken on 9.7, as on 8.4.
	for name, in := range map[string]*sqladmin.DatabaseInstance{
		"hs": {Settings: &sqladmin.Settings{DatabaseFlags: []*sqladmin.DatabaseFlags{{Name: "skip_character_set_client_handshake", Value: "on"}}}},
		"vec": {Settings: &sqladmin.Settings{DatabaseFlags: []*sqladmin.DatabaseFlags{{Name: "cloudsql_vector", Value: "on"},
			{Name: "cloudsql_vector_iterative_filtering", Value: "on"}}}},
		"ml": {Settings: &sqladmin.Settings{EnableGoogleMlIntegration: true}},
	} {
		in.Name, in.DatabaseVersion, in.Settings.Tier = name, "MYSQL_9_7", "db-perf-optimized-N-2"
		op, err := svc.Instances.Insert("proj", in).Do()
		if err != nil {
			t.Errorf("%s on 9.7: %v", name, err)
			continue
		}
		if got := wait(t, svc, "proj", op); got.Error != nil {
			t.Errorf("%s on 9.7: %+v", name, got.Error.Errors[0])
		}
	}

	names := func(version string) []string {
		fl, err := svc.Flags.List().DatabaseVersion(version).Do()
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, f := range fl.Items {
			out = append(out, f.Name)
		}
		return out
	}
	f97, f84 := names("MYSQL_9_7"), names("MYSQL_8_4")
	for _, n := range []string{"activate_mandatory_roles", "innodb_native_foreign_keys", "table_open_cache_triggers", "caching_sha2_password_storage_format",
		"connection_memory_status_limit", "performance_schema_max_logger_classes", "max_connections", "cloudsql_vector", "skip_character_set_client_handshake"} {
		if !slices.Contains(f97, n) {
			t.Errorf("flags.list MYSQL_9_7 has no %s", n)
		}
	}
	for _, n := range []string{"innodb_log_file_size", "replica_parallel_type", "replica_parallel_workers", "default_authentication_plugin"} {
		if slices.Contains(f97, n) {
			t.Errorf("flags.list MYSQL_9_7 has %s, which MySQL 9.7 removed", n)
		}
		if n != "default_authentication_plugin" && !slices.Contains(f84, n) {
			t.Errorf("flags.list MYSQL_8_4 has no %s", n)
		}
	}
	if slices.Contains(f84, "activate_mandatory_roles") {
		t.Error("flags.list MYSQL_8_4 has activate_mandatory_roles, a MySQL 9.7 flag")
	}
}

// MySQL 9.7 is upgraded to from 8.4, not from 8.0 (#2829), and not with
// a flag it removed.
func TestMySQL97Upgrade2829(t *testing.T) {
	s := &Server{writes: &instances{byName: map[string]*created{}, prov: upgraderProv{newFakeProv()}}}
	from84 := &created{spec: Spec{Name: "a", Project: "p", DatabaseVersion: "MYSQL_8_4"}}
	if err := s.checkUpgrade(from84, "MYSQL_9_7", false); err != nil {
		t.Errorf("8.4 to 9.7: %v", err)
	}
	from80 := &created{spec: Spec{Name: "b", Project: "p", DatabaseVersion: "MYSQL_8_0"}}
	if err := s.checkUpgrade(from80, "MYSQL_9_7", false); err == nil || statusOf(err) != http.StatusBadRequest ||
		!strings.Contains(err.Error(), "upgrade it to MYSQL_8_4 first") {
		t.Errorf("8.0 to 9.7: %v, want 400", err)
	}
	from97 := &created{spec: Spec{Name: "c", Project: "p", DatabaseVersion: "MYSQL_9_7"}}
	if err := s.checkUpgrade(from97, "MYSQL_8_4", false); err == nil || statusOf(err) != http.StatusBadRequest {
		t.Errorf("9.7 to 8.4: %v, want 400", err)
	}
	flagged := &created{spec: Spec{Name: "d", Project: "p", DatabaseVersion: "MYSQL_8_4",
		Flags: []Flag{{Name: "innodb_log_file_size", Value: "4194304"}, {Name: "max_connections", Value: "100"}}}}
	if err := s.checkUpgrade(flagged, "MYSQL_9_7", false); err == nil || statusOf(err) != http.StatusBadRequest ||
		!strings.Contains(err.Error(), "innodb_log_file_size") || strings.Contains(err.Error(), "max_connections") {
		t.Errorf("8.4 with innodb_log_file_size to 9.7: %v, want 400 naming it", err)
	}
	// The precheck of a server it cannot read the accounts of finds
	// nothing about them on another engine.
	if got := mysql97PrecheckFindings(context.Background(), namedFake{fake: newFake(), name: "x", version: "MYSQL_8_4"}, "MYSQL_9_7", true); got != nil {
		t.Errorf("findings on a fake engine: %v", got)
	}
}
