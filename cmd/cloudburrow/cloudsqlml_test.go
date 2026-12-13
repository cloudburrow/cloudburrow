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
// once this instance has built it for its version (the extension stays,
// with no model gateway and nothing preloaded), is never built an image
// of its own, and the gateway does not answer it; PostgreSQL 11 and
// MySQL 5.7 without the setting are left alone (MySQL 8.0.36+'s is
// TestCloudSQLMySQLMLWithoutTheSetting2454).
func TestCloudSQLMLWithoutTheSetting2429(t *testing.T) {
	built := 0
	present := ""
	g := &cloudSQLML{servers: map[string]bool{}, images: map[string]string{}, failed: map[string]bool{}, url: "http://gw/tok",
		build:   func(context.Context, string) (string, error) { built++; return "dev.local/ml:17", nil },
		present: func(context.Context, string) string { return present }}
	off := sqladmin.Spec{Name: "a", Project: "p", DatabaseVersion: "POSTGRES_17", Tier: "db-custom-2-7680"}
	b := components.Backend{Image: "postgres:17", Args: []string{"postgres", "-c", "shared_preload_libraries=pg_stat_statements"}}
	g.ensure(context.Background(), off)
	if got := g.with(b, off); built != 0 || got.Image != "postgres:17" {
		t.Fatalf("before any image: built %d, image %s", built, got.Image)
	}
	present = "dev.local/ml:17"
	g.ensure(context.Background(), off)
	got := g.with(b, off)
	if built != 0 || got.Image != "dev.local/ml:17" || got.PullPolicy != "Never" ||
		strings.Contains(strings.Join(got.Args, " "), "google_ml_integration") || strings.Contains(strings.Join(got.Args, " "), "ml_gateway") {
		t.Errorf("with the image built: built %d, %s %v", built, got.Image, got.Args)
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

// TestCloudSQLMySQLMLWithoutTheSetting2454: a MySQL 8.0.36+ server without
// settings.enableGoogleMlIntegration (never set, or turned off) runs its
// version's image once this instance has built it, without the model
// gateway, so mysql.ml_embedding and mysql.ml_predict_row stay and fail
// "Failed to connect to remote host: Connection refused."; it is never
// built an image of its own, and the gateway does not answer it.
func TestCloudSQLMySQLMLWithoutTheSetting2454(t *testing.T) {
	built := 0
	present := ""
	g := &cloudSQLML{servers: map[string]bool{}, images: map[string]string{}, failed: map[string]bool{}, url: "http://gw/tok",
		build:   func(context.Context, string) (string, error) { built++; return "dev.local/myml:8.4", nil },
		present: func(context.Context, string) string { return present }}
	on := sqladmin.Spec{Name: "m", Project: "p", DatabaseVersion: "MYSQL_8_4", Tier: "db-custom-2-7680",
		Settings: map[string]any{"enableGoogleMlIntegration": true}, Flags: []sqladmin.Flag{{Name: sqladmin.MLIntegrationFlag, Value: "on"}}}
	off := on
	off.Settings, off.Flags = nil, nil
	b := components.Backend{Image: "mysql:8.4", Env: map[string]string{}}
	if !g.mysqlOff(off) || g.mysqlOff(on) {
		t.Fatalf("mysqlOff: off %v, on %v", g.mysqlOff(off), g.mysqlOff(on))
	}
	g.ensure(context.Background(), off)
	if got := g.with(b, off); built != 0 || got.Image != "mysql:8.4" {
		t.Fatalf("before any image: built %d, image %s", built, got.Image)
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
