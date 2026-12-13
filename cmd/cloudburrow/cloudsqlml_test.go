package main

import (
	"context"
	"strings"
	"testing"

	"github.com/cloudburrow/cloudburrow/internal/components"
	"github.com/cloudburrow/cloudburrow/internal/service/sqladmin"
)

// TestCloudSQLMLWithoutTheSetting2429: a PostgreSQL 12+ server without
// settings.enableGoogleMlIntegration runs google_ml_integration's image
// (the extension stays, with no model gateway and nothing preloaded), its
// version's built for it when the instance has none yet (#2556) and once
// a version, and the gateway does not answer it; PostgreSQL 11 and MySQL
// before 8.0.36 without the setting are left alone (MySQL 8.0.36+'s is
// TestCloudSQLMySQLMLWithoutTheSetting2454).
func TestCloudSQLMLWithoutTheSetting2429(t *testing.T) {
	built := 0
	g := &cloudSQLML{servers: map[string]bool{}, images: map[string]string{}, failed: map[string]bool{}, url: "http://gw/tok",
		build: func(context.Context, string, string) (string, error) { built++; return "dev.local/ml:17", nil }}
	off := sqladmin.Spec{Name: "a", Project: "p", DatabaseVersion: "POSTGRES_17", Tier: "db-custom-2-7680"}
	b := components.Backend{Image: "postgres:17", Args: []string{"postgres", "-c", "shared_preload_libraries=pg_stat_statements"}}
	g.ensure(context.Background(), off)
	g.ensure(context.Background(), off)
	got := g.with(b, off)
	if built != 1 || got.Image != "dev.local/ml:17" || got.PullPolicy != "Never" ||
		strings.Contains(strings.Join(got.Args, " "), "google_ml_integration") || strings.Contains(strings.Join(got.Args, " "), "ml_gateway") {
		t.Errorf("without the setting: built %d, %s %v", built, got.Image, got.Args)
	}
	if g.known(off.ServerName()) {
		t.Error("the gateway answers a server without the setting")
	}
	for _, v := range []string{"POSTGRES_11", "MYSQL_5_7", "MYSQL_8_0_35"} {
		s := off
		s.DatabaseVersion = v
		if g.pgOff(s) || g.wants(s) {
			t.Errorf("%s without the setting runs the image", v)
		}
	}
	on := off
	on.Settings = map[string]any{"enableGoogleMlIntegration": true}
	on.Flags = []sqladmin.Flag{{Name: sqladmin.MLIntegrationFlag, Value: "on"}}
	if g.pgOff(on) {
		t.Error("a server with the setting is pgOff")
	}
	got = g.with(b, on)
	if !strings.Contains(strings.Join(got.Args, " "), "cloudburrow.ml_gateway=http://gw/tok") || !g.known(on.ServerName()) {
		t.Errorf("with the setting: %v", got.Args)
	}
}

// TestCloudSQLMLImageBuildCutOff2545: a MySQL vector server's image build
// cut off with the call that started it (an operation's deadline) is not
// a failure for good: the next server of the version builds it, while a
// build that fails on its own is not tried again.
func TestCloudSQLMLImageBuildCutOff2545(t *testing.T) {
	builds := 0
	fail := true
	g := &cloudSQLML{servers: map[string]bool{}, images: map[string]string{}, failed: map[string]bool{},
		build: func(ctx context.Context, _, _ string) (string, error) {
			builds++
			if fail {
				return "", ctx.Err()
			}
			return "dev.local/mysql-ml:8.0", nil
		}}
	spec := sqladmin.Spec{Name: "v", Project: "p", DatabaseVersion: "MYSQL_8_0", Flags: []sqladmin.Flag{{Name: sqladmin.VectorFlag, Value: "on"}}}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	g.ensure(ctx, spec)
	if g.failed["MYSQL_8_0"] {
		t.Fatal("a cut-off build is recorded as failed")
	}
	fail = false
	g.ensure(context.Background(), spec)
	if builds != 2 || g.images["MYSQL_8_0"] != "dev.local/mysql-ml:8.0" {
		t.Fatalf("after the cut-off build: %d builds, image %q", builds, g.images["MYSQL_8_0"])
	}
	other := sqladmin.Spec{Name: "w", Project: "p", DatabaseVersion: "MYSQL_8_4", Flags: spec.Flags}
	fail = true
	g.build = func(context.Context, string, string) (string, error) { builds++; return "", context.DeadlineExceeded }
	g.ensure(context.Background(), other)
	g.ensure(context.Background(), other)
	if builds != 3 || !g.failed["MYSQL_8_4"] {
		t.Errorf("a build failing on its own: %d builds, failed %v; want 3 and failed", builds, g.failed["MYSQL_8_4"])
	}
}

// TestCloudSQLMySQLMLWithoutTheSetting2454: a MySQL 8.0.36+ server without
// settings.enableGoogleMlIntegration (never set, or turned off) runs its
// version's image, without the model gateway, so mysql.ml_embedding and
// mysql.ml_predict_row stay and fail "Failed to connect to remote host:
// Connection refused."; its version's image is built once (#2556's rule,
// #2732), and the gateway does not answer it.
func TestCloudSQLMySQLMLWithoutTheSetting2454(t *testing.T) {
	built := 0
	g := &cloudSQLML{servers: map[string]bool{}, images: map[string]string{}, failed: map[string]bool{}, url: "http://gw/tok",
		build: func(context.Context, string, string) (string, error) { built++; return "dev.local/myml:8.4", nil }}
	on := sqladmin.Spec{Name: "m", Project: "p", DatabaseVersion: "MYSQL_8_4", Tier: "db-custom-2-7680",
		Settings: map[string]any{"enableGoogleMlIntegration": true}, Flags: []sqladmin.Flag{{Name: sqladmin.MLIntegrationFlag, Value: "on"}}}
	off := on
	off.Settings, off.Flags = nil, nil
	b := components.Backend{Image: "mysql:8.4", Env: map[string]string{}}
	if !g.mysqlOff(off) || g.mysqlOff(on) {
		t.Fatalf("mysqlOff: off %v, on %v", g.mysqlOff(off), g.mysqlOff(on))
	}
	g.ensure(context.Background(), off)
	if got := g.with(b, off); built != 1 || got.Image != "dev.local/myml:8.4" || got.Env["CLOUDSQL_ML_GATEWAY"] != "" {
		t.Fatalf("never set: built %d, image %s %v", built, got.Image, got.Env)
	}
	g.ensure(context.Background(), on)
	if got := g.with(b, on); built != 1 || got.Env["CLOUDSQL_ML_GATEWAY"] != "http://gw/tok" || !g.known(on.ServerName()) {
		t.Fatalf("with the setting: built %d, %v", built, got.Env)
	}
	// The setting turned off: the same server, on the image, no gateway.
	g.ensure(context.Background(), off)
	got := g.with(b, off)
	if built != 1 || got.Image != "dev.local/myml:8.4" || got.Env["CLOUDSQL_ML_GATEWAY"] != "" || got.Env["CLOUDSQL_VECTOR"] != "off" {
		t.Errorf("turned off: built %d, %s %v", built, got.Image, got.Env)
	}
	if g.known(off.ServerName()) {
		t.Error("the gateway answers a server without the setting")
	}
	// cloudsql_vector on without the setting builds the image itself.
	vec := off
	vec.Flags = []sqladmin.Flag{{Name: "cloudsql_vector", Value: "on"}}
	if g.mysqlOff(vec) || !g.wants(vec) {
		t.Error("cloudsql_vector on is mysqlOff")
	}
}

// TestCloudSQLMySQLMLEveryServer2732: every MySQL 8.0.36+ server that
// never had settings.enableGoogleMlIntegration (MYSQL_8_0, MYSQL_8_0_36,
// MYSQL_8_4) runs its version's image on an instance that has built none,
// as Google's has mysql.ml_embedding and mysql.ml_predict_row on every
// such server; the image is built once a version, the server has no
// gateway, and MySQL before 8.0.36 keeps its own image.
func TestCloudSQLMySQLMLEveryServer2732(t *testing.T) {
	builds := map[string]int{}
	g := &cloudSQLML{servers: map[string]bool{}, images: map[string]string{}, failed: map[string]bool{}, url: "http://gw/tok",
		build: func(_ context.Context, v, _ string) (string, error) { builds[v]++; return "dev.local/myml:" + v, nil }}
	for _, v := range []string{"MYSQL_8_0", "MYSQL_8_0_36", "MYSQL_8_4"} {
		spec := sqladmin.Spec{Name: "fresh-" + strings.ToLower(v), Project: "p", DatabaseVersion: v, Tier: "db-custom-2-7680"}
		b := components.Backend{Image: "mysql:" + v, Env: map[string]string{}}
		g.ensure(context.Background(), spec)
		g.ensure(context.Background(), spec)
		got := g.with(b, spec)
		if builds[v] != 1 || got.Image != "dev.local/myml:"+v || got.PullPolicy != "Never" || got.Env["CLOUDSQL_ML_GATEWAY"] != "" || got.Env["CLOUDSQL_VECTOR"] != "off" {
			t.Errorf("%s without the setting: built %d, %s %s %v", v, builds[v], got.Image, got.PullPolicy, got.Env)
		}
		if g.known(spec.ServerName()) {
			t.Errorf("%s: the gateway answers a server without the setting", v)
		}
	}
	for _, v := range []string{"MYSQL_8_0_35", "MYSQL_5_7"} {
		spec := sqladmin.Spec{Name: "old", Project: "p", DatabaseVersion: v, Tier: "db-custom-2-7680"}
		g.ensure(context.Background(), spec)
		if got := g.with(components.Backend{Image: "mysql:old"}, spec); builds[v] != 0 || got.Image != "mysql:old" {
			t.Errorf("%s: built %d, %s", v, builds[v], got.Image)
		}
	}
}

// TestCloudSQLMLOlderRelease2432: a server on an older maintenance
// version runs the integration's image of that release, not its version's
// newest, so databaseInstalledVersion stays the release's minor version;
// the newest release (or none) keeps the version's image.
func TestCloudSQLMLOlderRelease2432(t *testing.T) {
	type call struct{ v, mv string }
	var calls []call
	g := &cloudSQLML{servers: map[string]bool{}, images: map[string]string{}, failed: map[string]bool{}, url: "http://gw/tok",
		build: func(_ context.Context, v, mv string) (string, error) {
			calls = append(calls, call{v, mv})
			return "dev.local/ml:" + v + "@" + mv, nil
		}}
	for _, v := range []string{"POSTGRES_16", "POSTGRES_17", "POSTGRES_18", "MYSQL_8_4"} {
		rs := components.CloudSQLMaintenanceReleases[v]
		old, cur := rs[0].MaintenanceVersion, rs[len(rs)-1].MaintenanceVersion
		for _, c := range []struct{ mv, want string }{{old, old}, {cur, ""}, {"", ""}} {
			spec := sqladmin.Spec{Name: "a-" + v, Project: "p", DatabaseVersion: v, MaintenanceVersion: c.mv}
			calls = nil
			g.ensure(context.Background(), spec)
			g.ensure(context.Background(), spec)
			got := g.with(components.Backend{Image: components.CloudSQLMaintenanceImage(v, old)}, spec)
			want := "dev.local/ml:" + v + "@" + c.want
			if got.Image != want || len(calls) > 1 || (len(calls) == 1 && calls[0] != call{v, c.want}) {
				t.Errorf("%s on %q: image %s, builds %v; want %s", v, c.mv, got.Image, calls, want)
			}
		}
	}
}
