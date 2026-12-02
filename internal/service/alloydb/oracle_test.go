package alloydb

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	alloydbpb "cloud.google.com/go/alloydb/apiv1/alloydbpb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

// Without acceptance (#2316) a cluster's servers have no oracle_fdw, as
// before: no record, no spec; a header value other than Y is
// INVALID_ARGUMENT naming Oracle's terms, and makes no cluster.
func TestOracleFDWNotAcceptedByDefault(t *testing.T) {
	f := newFixture(t, Options{})
	if err := createOmni(context.Background(), f, "plain", alloydbpb.DatabaseVersion_POSTGRES_16); err != nil {
		t.Fatal(err)
	}
	if spec := startPrimary(t, f, "plain"); spec.OracleFDW != nil {
		t.Errorf("no acceptance: %+v", spec.OracleFDW)
	}
	if a := f.s.OracleOf(loc + "/clusters/plain"); a != nil {
		t.Errorf("OracleOf with no acceptance: %+v", a)
	}
	for _, v := range []string{"yes", "y", "1", "true", "N"} {
		ctx := metadata.NewIncomingContext(context.Background(), metadata.Pairs(strings.ToLower(OracleTermsHeader), v))
		err := createOmni(ctx, f, "bad-"+strings.ToLower(v), alloydbpb.DatabaseVersion_POSTGRES_16)
		if status.Code(err) != codes.InvalidArgument || !strings.Contains(err.Error(), OracleTermsURL) {
			t.Errorf("%s: %s: %v, want INVALID_ARGUMENT naming the terms", OracleTermsHeader, v, err)
		}
		if _, ok := f.s.clusters[loc+"/clusters/bad-"+strings.ToLower(v)]; ok {
			t.Errorf("%s: %s made a cluster", OracleTermsHeader, v)
		}
	}
	// The Omni terms are not Oracle's.
	if err := createOmni(WithOmniTermsAccepted(context.Background()), f, "omni", alloydbpb.DatabaseVersion_POSTGRES_16); err != nil {
		t.Fatal(err)
	}
	if spec := startPrimary(t, f, "omni"); spec.OracleFDW != nil {
		t.Errorf("Omni's acceptance gave oracle_fdw: %+v", spec.OracleFDW)
	}
}

// `up`'s acceptance: every cluster created after it has it, recorded with
// the cluster, carried in each server's spec (primary, read pool,
// secondary), kept across a restart and dropped with the cluster; a
// cluster made before keeps none. The console's (request header's)
// acceptance is the local user's, now, for its one cluster, and goes with
// the Omni checkbox's.
func TestOracleFDWAccepted(t *testing.T) {
	f := newFixture(t, Options{})
	if err := createOmni(context.Background(), f, "before", alloydbpb.DatabaseVersion_POSTGRES_16); err != nil {
		t.Fatal(err)
	}
	up := &OracleAcceptance{AcceptedBy: "dev", AcceptedAt: "2026-12-01T10:00:00Z", Via: OracleViaFlag}
	f.s.AcceptOracleTerms(up)
	if err := createOmni(context.Background(), f, "after", alloydbpb.DatabaseVersion_POSTGRES_18); err != nil {
		t.Fatal(err)
	}
	if spec := startPrimary(t, f, "after"); spec.OracleFDW == nil || *spec.OracleFDW != *up {
		t.Errorf("after up's acceptance: %+v, want %+v", spec.OracleFDW, up)
	}
	if spec := startPrimary(t, f, "before"); spec.OracleFDW != nil {
		t.Errorf("a cluster made before the acceptance: %+v", spec.OracleFDW)
	}
	op, err := f.s.CreateInstance(context.Background(), &alloydbpb.CreateInstanceRequest{Parent: loc + "/clusters/after", InstanceId: "pool",
		Instance: &alloydbpb.Instance{InstanceType: alloydbpb.Instance_READ_POOL, ReadPoolConfig: &alloydbpb.Instance_ReadPoolConfig{NodeCount: 1},
			MachineConfig: &alloydbpb.Instance_MachineConfig{CpuCount: 2}}})
	wait(t, f.s, op, err)
	f.eng.mu.Lock()
	pools := 0
	for name, spec := range f.eng.running {
		if spec.ReplicaOf == "" {
			continue
		}
		pools++
		if spec.OracleFDW == nil || *spec.OracleFDW != *up {
			t.Errorf("read pool %s: %+v", name, spec.OracleFDW)
		}
	}
	f.eng.mu.Unlock()
	if pools == 0 {
		t.Error("no read pool server ran")
	}
	sop, err := f.s.CreateSecondaryCluster(context.Background(), &alloydbpb.CreateSecondaryClusterRequest{Parent: "projects/p1/locations/us-east1",
		ClusterId: "sec", Cluster: &alloydbpb.Cluster{NetworkConfig: &alloydbpb.Cluster_NetworkConfig{Network: network},
			SecondaryConfig: &alloydbpb.Cluster_SecondaryConfig{PrimaryClusterName: loc + "/clusters/after"}}})
	wait(t, f.s, sop, err)
	if a := f.s.OracleOf("projects/p1/locations/us-east1/clusters/sec"); a == nil || *a != *up {
		t.Errorf("the secondary: %+v", a)
	}
	// `up` withdrawn: new clusters have none, recorded ones keep theirs.
	f.s.AcceptOracleTerms(nil)
	if err := createOmni(context.Background(), f, "withdrawn", alloydbpb.DatabaseVersion_POSTGRES_16); err != nil {
		t.Fatal(err)
	}
	if a := f.s.OracleOf(loc + "/clusters/withdrawn"); a != nil {
		t.Errorf("after up withdrew it: %+v", a)
	}
	// The console's checkbox, with Omni's too.
	ctx := WithOmniTermsAccepted(WithOracleTermsAccepted(context.Background()))
	if err := createOmni(ctx, f, "console", alloydbpb.DatabaseVersion_POSTGRES_17); err != nil {
		t.Fatal(err)
	}
	if spec := startPrimary(t, f, "console"); !spec.OracleFDW.Accepted() || spec.OracleFDW.Via != OracleViaConsole || !spec.Omni.Accepted() {
		t.Errorf("the console's acceptance: %+v %+v", spec.OracleFDW, spec.Omni)
	}
	again, err := NewServer(filepath.Join(f.dir, "alloydb.json"), filepath.Join(f.dir, "ca.json"), Options{Engine: f.eng, ConnectorHost: "127.0.0.1"})
	if err != nil {
		t.Fatal(err)
	}
	if a := again.OracleOf(loc + "/clusters/after"); a == nil || *a != *up {
		t.Errorf("after a restart: %+v", a)
	}
	dop, err := f.s.DeleteCluster(context.Background(), &alloydbpb.DeleteClusterRequest{Name: loc + "/clusters/console", Force: true})
	wait(t, f.s, dop, err)
	if a := f.s.OracleOf(loc + "/clusters/console"); a != nil {
		t.Errorf("a deleted cluster's record: %+v", a)
	}
}
