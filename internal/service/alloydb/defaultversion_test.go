package alloydb

import (
	"context"
	"strconv"
	"strings"
	"testing"

	alloydbpb "cloud.google.com/go/alloydb/apiv1/alloydbpb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// A cluster that names no version is POSTGRES_18, Google's default
// (#2291), and its primary runs PostgreSQL 18.
func TestDefaultVersionIs18(t *testing.T) {
	if DefaultVersion != alloydbpb.DatabaseVersion_POSTGRES_18 {
		t.Fatalf("DefaultVersion = %s, want POSTGRES_18", DefaultVersion)
	}
	f := newFixture(t, Options{})
	if err := createOmni(context.Background(), f, "plain", alloydbpb.DatabaseVersion_DATABASE_VERSION_UNSPECIFIED); err != nil {
		t.Fatal(err)
	}
	c, err := f.s.GetCluster(context.Background(), &alloydbpb.GetClusterRequest{Name: loc + "/clusters/plain"})
	if err != nil || c.GetDatabaseVersion() != alloydbpb.DatabaseVersion_POSTGRES_18 {
		t.Fatalf("the default cluster: %v, %v", c, err)
	}
	if spec := startPrimary(t, f, "plain"); spec.Version != "POSTGRES_18" || spec.Omni != nil {
		t.Errorf("its primary: %+v, want PostgreSQL 18", spec)
	}
}

// The Omni engine's default (#2291): an explicit Omni request naming no
// version is OmniDefaultVersion, POSTGRES_16 (google/alloydbomni:latest);
// without an explicit request, `up`'s acceptance leaves a default cluster
// on POSTGRES_18, which runs PostgreSQL; an explicit request still needs
// an acceptance.
func TestOmniDefaultVersion(t *testing.T) {
	f := newFixture(t, Options{})
	get := func(id string) *alloydbpb.Cluster {
		t.Helper()
		c, err := f.s.GetCluster(context.Background(), &alloydbpb.GetClusterRequest{Name: loc + "/clusters/" + id})
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	none := alloydbpb.DatabaseVersion_DATABASE_VERSION_UNSPECIFIED
	if err := createOmni(engineCtx("OMNI"), f, "refused", none); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("OMNI with no acceptance and no version: %v, want FAILED_PRECONDITION", err)
	}
	// The console's checkbox: accepted by the request.
	if err := createOmni(WithOmniTermsAccepted(context.Background()), f, "console", none); err != nil {
		t.Fatal(err)
	}
	if OmniDefaultVersion != alloydbpb.DatabaseVersion_POSTGRES_16 {
		t.Errorf("OmniDefaultVersion = %s, want POSTGRES_16", OmniDefaultVersion)
	}
	if v := get("console").GetDatabaseVersion(); v != OmniDefaultVersion {
		t.Errorf("Omni accepted by the request, no version: %s, want POSTGRES_16", v)
	}
	if spec := startPrimary(t, f, "console"); spec.Omni == nil || spec.Version != "POSTGRES_16" {
		t.Errorf("its primary: %+v, want Omni 16", spec)
	}
	up := &OmniAcceptance{AcceptedBy: "dev", AcceptedAt: "2026-11-29T10:00:00Z", Via: OmniViaFlag}
	f.s.AcceptOmniTerms(up)
	if err := createOmni(engineCtx("omni"), f, "header", none); err != nil {
		t.Fatal(err)
	}
	if v := get("header").GetDatabaseVersion(); v != alloydbpb.DatabaseVersion_POSTGRES_16 {
		t.Errorf("OMNI under up's acceptance, no version: %s, want POSTGRES_16", v)
	}
	if spec := startPrimary(t, f, "header"); spec.Omni == nil || *spec.Omni != *up {
		t.Errorf("its primary: %+v, want Omni under %+v", spec, up)
	}
	if err := createOmni(context.Background(), f, "implicit", none); err != nil {
		t.Fatal(err)
	}
	if v := get("implicit").GetDatabaseVersion(); v != alloydbpb.DatabaseVersion_POSTGRES_18 {
		t.Errorf("no header under up's acceptance, no version: %s, want POSTGRES_18", v)
	}
	if spec := startPrimary(t, f, "implicit"); spec.Omni != nil || spec.Version != "POSTGRES_18" {
		t.Errorf("its primary: %+v, want PostgreSQL 18", spec)
	}
	if err := createOmni(engineCtx("POSTGRES"), f, "pg", none); err != nil {
		t.Fatal(err)
	}
	if v := get("pg").GetDatabaseVersion(); v != alloydbpb.DatabaseVersion_POSTGRES_18 {
		t.Errorf("POSTGRES, no version: %s, want POSTGRES_18", v)
	}
	// An explicit Omni request for 18 names a version no Omni image serves.
	if err := createOmni(engineCtx("OMNI"), f, "omni18", alloydbpb.DatabaseVersion_POSTGRES_18); status.Code(err) != codes.InvalidArgument {
		t.Errorf("OMNI for POSTGRES_18: %v, want INVALID_ARGUMENT", err)
	}
}

// The in-place upgrade paths Google documents (#2291): every later version
// from each, nothing else; a secondary cluster and a primary with one are
// refused.
func TestUpgradePaths(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t, Options{})
	versions := []alloydbpb.DatabaseVersion{alloydbpb.DatabaseVersion_POSTGRES_14, alloydbpb.DatabaseVersion_POSTGRES_15,
		alloydbpb.DatabaseVersion_POSTGRES_16, alloydbpb.DatabaseVersion_POSTGRES_17, alloydbpb.DatabaseVersion_POSTGRES_18}
	for _, from := range versions {
		id := "u" + strings.TrimPrefix(strings.ToLower(from.String()), "postgres_")
		if err := createOmni(ctx, f, id, from); err != nil {
			t.Fatal(err)
		}
		for _, to := range append([]alloydbpb.DatabaseVersion{alloydbpb.DatabaseVersion_DATABASE_VERSION_UNSPECIFIED}, versions...) {
			_, err := f.s.UpgradeCluster(ctx, &alloydbpb.UpgradeClusterRequest{Name: loc + "/clusters/" + id, Version: to, ValidateOnly: true})
			if to > from {
				if err != nil {
					t.Errorf("%s to %s: %v, want allowed", from, to, err)
				}
			} else if status.Code(err) != codes.InvalidArgument {
				t.Errorf("%s to %s: %v, want INVALID_ARGUMENT", from, to, err)
			}
		}
	}
	// 14 straight to 18, a cluster with no instance.
	op, err := f.s.UpgradeCluster(ctx, &alloydbpb.UpgradeClusterRequest{Name: loc + "/clusters/u14", Version: alloydbpb.DatabaseVersion_POSTGRES_18})
	wait(t, f.s, op, err)
	if c, _ := f.s.GetCluster(ctx, &alloydbpb.GetClusterRequest{Name: loc + "/clusters/u14"}); c.GetDatabaseVersion() != alloydbpb.DatabaseVersion_POSTGRES_18 {
		t.Errorf("after 14 to 18: %v", c)
	}

	f.cluster(t, false)
	f.primary(t)
	f.secondary(t)
	if _, err := f.s.UpgradeCluster(ctx, &alloydbpb.UpgradeClusterRequest{Name: secondary, Version: alloydbpb.DatabaseVersion_POSTGRES_18}); status.Code(err) != codes.FailedPrecondition ||
		!strings.Contains(err.Error(), "secondary cluster") {
		t.Errorf("upgrading a secondary: %v, want FAILED_PRECONDITION", err)
	}
	p, _ := f.s.GetCluster(ctx, &alloydbpb.GetClusterRequest{Name: cluster})
	if p.GetDatabaseVersion() != alloydbpb.DatabaseVersion_POSTGRES_18 {
		t.Fatalf("the default primary cluster: %v", p)
	}
}

// A primary cluster with a secondary cannot be upgraded in place.
func TestUpgradeRefusedWithCrossRegionReplica(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t, Options{})
	if err := createOmni(ctx, f, "c1", alloydbpb.DatabaseVersion_POSTGRES_16); err != nil {
		t.Fatal(err)
	}
	f.primary(t)
	f.secondary(t)
	if _, err := f.s.UpgradeCluster(ctx, &alloydbpb.UpgradeClusterRequest{Name: cluster, Version: alloydbpb.DatabaseVersion_POSTGRES_17}); status.Code(err) != codes.FailedPrecondition ||
		!strings.Contains(err.Error(), secondary) {
		t.Errorf("upgrading a primary with a secondary: %v, want FAILED_PRECONDITION naming it", err)
	}
	if s, _ := f.s.GetCluster(ctx, &alloydbpb.GetClusterRequest{Name: secondary}); s.GetDatabaseVersion() != alloydbpb.DatabaseVersion_POSTGRES_16 {
		t.Errorf("the secondary takes its primary's version: %v", s)
	}
}

// sampleValue is a value f accepts.
func sampleValue(f flag) string {
	switch {
	case len(f.values) > 0:
		return f.values[0]
	case f.typ == alloydbpb.SupportedDatabaseFlag_INTEGER:
		if f.min <= 128 && f.max >= 128 {
			return "128"
		}
		return strconv.FormatInt(f.min, 10)
	case f.name == "vacuum_max_eager_freeze_failure_rate":
		return "0.05"
	}
	return "X25519"
}

// The flags the flags page notes as PostgreSQL 16, 17 or 18 or later
// (#2291): accepted from that version, refused before it, and listed with
// those versions.
func TestVersionedFlags(t *testing.T) {
	want := map[alloydbpb.DatabaseVersion]int{pg16: 12, pg17: 12, pg18: 14}
	got := map[alloydbpb.DatabaseVersion]int{}
	seen := map[string]bool{}
	for _, f := range supportedFlags {
		if seen[f.name] {
			t.Errorf("%s is listed twice", f.name)
		}
		seen[f.name] = true
		if f.since == 0 {
			continue
		}
		got[f.since]++
		v := sampleValue(f)
		if err := checkFlags(map[string]string{f.name: v}, f.since); err != nil {
			t.Errorf("%s=%s on %s: %v", f.name, v, f.since, err)
		}
		if err := checkFlags(map[string]string{f.name: v}, alloydbpb.DatabaseVersion_POSTGRES_18); err != nil {
			t.Errorf("%s=%s on POSTGRES_18: %v", f.name, v, err)
		}
		before := f.since - 1
		if err := checkFlags(map[string]string{f.name: v}, before); status.Code(err) != codes.InvalidArgument || !strings.Contains(err.Error(), sinceLabel(f.since)) {
			t.Errorf("%s on %s: %v, want INVALID_ARGUMENT naming %s", f.name, before, err, sinceLabel(f.since))
		}
	}
	for v, n := range want {
		if got[v] != n {
			t.Errorf("%d flags from %s, want %d", got[v], v, n)
		}
	}
	for name, v := range map[string]string{"io_method": "io_uring", "createrole_self_grant": "set,grant", "debug_io_direct": "data,disk",
		"vacuum_buffer_usage_limit": "64", "vacuum_max_eager_freeze_failure_rate": "1.5", "io_max_combine_limit": "129"} {
		if err := checkFlags(map[string]string{name: v}, alloydbpb.DatabaseVersion_POSTGRES_18); status.Code(err) != codes.InvalidArgument {
			t.Errorf("%s=%s: %v, want INVALID_ARGUMENT", name, v, err)
		}
	}
	for name, v := range map[string]string{"createrole_self_grant": "set,inherit", "debug_io_direct": "", "vacuum_buffer_usage_limit": "0"} {
		if err := checkFlags(map[string]string{name: v}, alloydbpb.DatabaseVersion_POSTGRES_18); err != nil {
			t.Errorf("%s=%q: %v", name, v, err)
		}
	}

	f := newFixture(t, Options{})
	resp, err := f.s.ListSupportedDatabaseFlags(context.Background(), &alloydbpb.ListSupportedDatabaseFlagsRequest{Parent: loc, PageSize: 1000})
	if err != nil {
		t.Fatal(err)
	}
	listed := map[string]*alloydbpb.SupportedDatabaseFlag{}
	for _, x := range resp.GetSupportedDatabaseFlags() {
		listed[x.GetFlagName()] = x
	}
	for name, first := range map[string]alloydbpb.DatabaseVersion{"io_method": pg18, "transaction_timeout": pg17, "scram_iterations": pg16,
		"work_mem": alloydbpb.DatabaseVersion_POSTGRES_14} {
		x := listed[name]
		if x == nil || len(x.GetSupportedDbVersions()) == 0 || x.GetSupportedDbVersions()[0] != first ||
			x.GetSupportedDbVersions()[len(x.GetSupportedDbVersions())-1] != alloydbpb.DatabaseVersion_POSTGRES_18 {
			t.Errorf("%s listed as %v, want from %s to POSTGRES_18", name, x, first)
		}
	}
	if x := listed["io_method"]; !x.GetRequiresDbRestart() || strings.Join(x.GetStringRestrictions().GetAllowedValues(), ",") != "sync,worker" {
		t.Errorf("io_method: %v", x)
	}
}
