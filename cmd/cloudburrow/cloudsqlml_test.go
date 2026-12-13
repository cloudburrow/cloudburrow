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
// MySQL without the setting are left alone.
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
	for _, v := range []string{"POSTGRES_11", "MYSQL_8_0"} {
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
		build: func(ctx context.Context, _ string) (string, error) {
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
	g.build = func(context.Context, string) (string, error) { builds++; return "", context.DeadlineExceeded }
	g.ensure(context.Background(), other)
	g.ensure(context.Background(), other)
	if builds != 3 || !g.failed["MYSQL_8_4"] {
		t.Errorf("a build failing on its own: %d builds, failed %v; want 3 and failed", builds, g.failed["MYSQL_8_4"])
	}
}
