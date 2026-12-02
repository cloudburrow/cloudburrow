//go:build compat

package compat

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	dataproc "cloud.google.com/go/dataproc/v2/apiv1"
	"cloud.google.com/go/dataproc/v2/apiv1/dataprocpb"
	mkpb "cloud.google.com/go/managedkafka/apiv1/managedkafkapb"
	pmpb "cloud.google.com/go/parametermanager/apiv1/parametermanagerpb"
	"cloud.google.com/go/security/privateca/apiv1/privatecapb"
	instance "cloud.google.com/go/spanner/admin/instance/apiv1"
	instancepb "cloud.google.com/go/spanner/admin/instance/apiv1/instancepb"
	backupdr "google.golang.org/api/backupdr/v1"
	"google.golang.org/api/option"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/fieldmaskpb"
)

// The inventory's sources in the shards that serve their products: each
// test reads Resource Manager under the shard's own name for it.

// TestCloudAsset2366ShardSources (storage, emulators, sql): Parameter
// Manager's parameters, Certificate Authority Service's CA pools,
// Spanner's instances and Backup and DR's backup vaults, created through
// their official clients, are found by ListAssets, SearchAllResources and
// QueryAssets, and their updates and deletions reach the history and a
// feed. Each case skips where its product is not served.
// covers: google.cloud.asset.v1.AssetService/ListAssets
func TestCloudAsset2366ShardSources(t *testing.T) {
	h := New(t)
	rm := firstEndpoint(h, EnvResourceManager, "CLOUDBURROW_TEST_SQL_RESOURCEMANAGER", "CLOUDBURROW_TEST_FIRESTORE_RESOURCEMANAGER")
	runInventoryCasesAt(t, h, rm, "ar3s-", []invCase{
		{"ParameterManager", invParameterManager}, {"PrivateCA", invPrivateCA}, {"Spanner", invSpanner}, {"BackupDR", invBackupDR},
	})
}

// TestDataprocAssetInventory (spark): Dataproc's autoscaling policies.
// covers: google.cloud.asset.v1.AssetService/ListAssets
func TestDataprocAssetInventory(t *testing.T) {
	h := New(t)
	h.Endpoint(EnvDataproc)
	runInventoryCasesAt(t, h, h.Endpoint(EnvResourceManager), "ar3d-", []invCase{{"Dataproc", invDataproc}})
}

// TestManagedKafkaAssetInventory (managedkafka): Managed Kafka's
// clusters.
// covers: google.cloud.asset.v1.AssetService/ListAssets
func TestManagedKafkaAssetInventory(t *testing.T) {
	h := New(t)
	h.Endpoint(EnvManagedKafka)
	runInventoryCasesAt(t, h, h.Endpoint(EnvResourceManager), "ar3k-", []invCase{{"ManagedKafka", invManagedKafka}})
}

// firstEndpoint is the first of names that is set; it skips without any.
func firstEndpoint(h *Harness, names ...string) string {
	h.t.Helper()
	for _, n := range names[1:] {
		if strings.TrimSpace(os.Getenv(n)) != "" {
			return h.Endpoint(n)
		}
	}
	return h.Endpoint(names[0])
}

func invParameterManager(t *testing.T, h *Harness, ctx context.Context, e invEnv) *invMade {
	c := parameterManagerClients(e.t, h)["grpc"]
	parent := "projects/" + e.project + "/locations/global"
	p, err := c.CreateParameter(ctx, &pmpb.CreateParameterRequest{Parent: parent, ParameterId: "inv-param",
		Parameter: &pmpb.Parameter{Labels: map[string]string{"stage": "before"}}})
	if err != nil {
		t.Fatalf("CreateParameter: %v", err)
	}
	e.later(func() { _ = c.DeleteParameter(context.Background(), &pmpb.DeleteParameterRequest{Name: p.GetName()}) })
	n := "//parametermanager.googleapis.com/" + p.GetName()
	return &invMade{
		assets: []invAsset{{n, "parametermanager.googleapis.com/Parameter", false}},
		update: func(ctx context.Context) error {
			_, err := c.UpdateParameter(ctx, &pmpb.UpdateParameterRequest{Parameter: &pmpb.Parameter{Name: p.GetName(),
				Labels: map[string]string{"stage": "after"}}, UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"labels"}}})
			return err
		},
		updated: []string{n},
		remove: func(ctx context.Context) error {
			return c.DeleteParameter(ctx, &pmpb.DeleteParameterRequest{Name: p.GetName()})
		},
		removed: []string{n},
	}
}

func invPrivateCA(t *testing.T, h *Harness, ctx context.Context, e invEnv) *invMade {
	c := privateCAClients(e.t, h)["grpc"]
	loc := "projects/" + e.project + "/locations/us-central1"
	op, err := c.CreateCaPool(ctx, &privatecapb.CreateCaPoolRequest{Parent: loc, CaPoolId: "inv-pool",
		CaPool: &privatecapb.CaPool{Tier: privatecapb.CaPool_DEVOPS, Labels: map[string]string{"stage": "before"}}})
	if err != nil {
		t.Fatalf("CreateCaPool: %v", err)
	}
	pool, err := op.Wait(ctx)
	if err != nil {
		t.Fatalf("CreateCaPool: %v", err)
	}
	e.later(func() {
		if op, err := c.DeleteCaPool(context.Background(), &privatecapb.DeleteCaPoolRequest{Name: pool.GetName()}); err == nil {
			_ = op.Wait(context.Background())
		}
	})
	n := "//privateca.googleapis.com/" + pool.GetName()
	return &invMade{
		assets: []invAsset{{n, "privateca.googleapis.com/CaPool", false}},
		update: func(ctx context.Context) error {
			op, err := c.UpdateCaPool(ctx, &privatecapb.UpdateCaPoolRequest{CaPool: &privatecapb.CaPool{Name: pool.GetName(),
				Labels: map[string]string{"stage": "after"}}, UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"labels"}}})
			if err == nil {
				_, err = op.Wait(ctx)
			}
			return err
		},
		updated: []string{n},
		remove: func(ctx context.Context) error {
			op, err := c.DeleteCaPool(ctx, &privatecapb.DeleteCaPoolRequest{Name: pool.GetName()})
			if err == nil {
				err = op.Wait(ctx)
			}
			return err
		},
		removed: []string{n},
	}
}

func invSpanner(t *testing.T, h *Harness, ctx context.Context, e invEnv) *invMade {
	addr := h.Endpoint(EnvSpanner)
	ia, err := instance.NewInstanceAdminClient(ctx, spannerOpts(addr)...)
	if err != nil {
		t.Fatal(err)
	}
	keepClient(e, ia.Close)
	name := "projects/" + e.project + "/instances/inv-inst"
	op, err := ia.CreateInstance(ctx, &instancepb.CreateInstanceRequest{Parent: "projects/" + e.project, InstanceId: "inv-inst",
		Instance: &instancepb.Instance{Config: fmt.Sprintf("projects/%s/instanceConfigs/emulator-config", e.project), DisplayName: "before",
			NodeCount: 1}})
	if err == nil {
		_, err = op.Wait(ctx)
	}
	if err != nil {
		t.Fatalf("CreateInstance: %v", err)
	}
	e.later(func() { _ = ia.DeleteInstance(context.Background(), &instancepb.DeleteInstanceRequest{Name: name}) })
	n := "//spanner.googleapis.com/" + name
	return &invMade{
		assets: []invAsset{{n, "spanner.googleapis.com/Instance", false}},
		update: func(ctx context.Context) error {
			op, err := ia.UpdateInstance(ctx, &instancepb.UpdateInstanceRequest{Instance: &instancepb.Instance{Name: name, DisplayName: "after"},
				FieldMask: &fieldmaskpb.FieldMask{Paths: []string{"display_name"}}})
			if err == nil {
				_, err = op.Wait(ctx)
			}
			return err
		},
		updated: []string{n},
		remove: func(ctx context.Context) error {
			return ia.DeleteInstance(ctx, &instancepb.DeleteInstanceRequest{Name: name})
		},
		removed: []string{n},
	}
}

func invBackupDR(t *testing.T, h *Harness, ctx context.Context, e invEnv) *invMade {
	bdr := backupDRService(e.t, h)
	wait := backupDRWaiter(t, bdr)
	loc := "projects/" + e.project + "/locations/us-central1"
	vault := loc + "/backupVaults/inv-vault"
	wait(bdr.Projects.Locations.BackupVaults.Create(loc, &backupdr.BackupVault{BackupMinimumEnforcedRetentionDuration: "0s",
		Description: "before"}).BackupVaultId("inv-vault").Context(ctx).Do())
	e.later(func() { _, _ = bdr.Projects.Locations.BackupVaults.Delete(vault).Force(true).Do() })
	n := "//backupdr.googleapis.com/" + vault
	return &invMade{
		assets: []invAsset{{n, "backupdr.googleapis.com/BackupVault", false}},
		update: func(ctx context.Context) error {
			_, err := bdr.Projects.Locations.BackupVaults.Patch(vault, &backupdr.BackupVault{Description: "after"}).UpdateMask("description").Context(ctx).Do()
			return err
		},
		updated: []string{n},
		remove: func(ctx context.Context) error {
			_, err := bdr.Projects.Locations.BackupVaults.Delete(vault).Force(true).Context(ctx).Do()
			return err
		},
		removed: []string{n},
	}
}

func invDataproc(t *testing.T, h *Harness, ctx context.Context, e invEnv) *invMade {
	addr := h.Endpoint(EnvDataproc)
	pc, err := dataproc.NewAutoscalingPolicyClient(ctx, append(dataprocGRPC(), option.WithEndpoint(addr))...)
	if err != nil {
		t.Fatal(err)
	}
	keepClient(e, pc.Close)
	parent := "projects/" + e.project + "/regions/us-central1"
	policy := func(max int32) *dataprocpb.AutoscalingPolicy {
		return &dataprocpb.AutoscalingPolicy{Id: "inv-pol", WorkerConfig: &dataprocpb.InstanceGroupAutoscalingPolicyConfig{MinInstances: 2, MaxInstances: max},
			Algorithm: &dataprocpb.AutoscalingPolicy_BasicAlgorithm{BasicAlgorithm: &dataprocpb.BasicAutoscalingAlgorithm{
				Config: &dataprocpb.BasicAutoscalingAlgorithm_YarnConfig{YarnConfig: &dataprocpb.BasicYarnAutoscalingConfig{
					GracefulDecommissionTimeout: durationpb.New(time.Hour), ScaleUpFactor: 0.5, ScaleDownFactor: 1}}}}}
	}
	pol, err := pc.CreateAutoscalingPolicy(ctx, &dataprocpb.CreateAutoscalingPolicyRequest{Parent: parent, Policy: policy(4)})
	if err != nil {
		t.Fatalf("CreateAutoscalingPolicy: %v", err)
	}
	e.later(func() {
		_ = pc.DeleteAutoscalingPolicy(context.Background(), &dataprocpb.DeleteAutoscalingPolicyRequest{Name: pol.GetName()})
	})
	n := "//dataproc.googleapis.com/" + pol.GetName()
	return &invMade{
		assets: []invAsset{{n, "dataproc.googleapis.com/AutoscalingPolicy", false}},
		update: func(ctx context.Context) error {
			p := policy(6)
			p.Name = pol.GetName()
			_, err := pc.UpdateAutoscalingPolicy(ctx, &dataprocpb.UpdateAutoscalingPolicyRequest{Policy: p})
			return err
		},
		updated: []string{n},
		remove: func(ctx context.Context) error {
			return pc.DeleteAutoscalingPolicy(ctx, &dataprocpb.DeleteAutoscalingPolicyRequest{Name: pol.GetName()})
		},
		removed: []string{n},
	}
}

func invManagedKafka(t *testing.T, h *Harness, ctx context.Context, e invEnv) *invMade {
	c := mkClients(e.t, h)["grpc"]
	parent := "projects/" + e.project + "/locations/us-central1"
	op, err := c.CreateCluster(ctx, &mkpb.CreateClusterRequest{Parent: parent, ClusterId: "inv-kafka",
		Cluster: mkCluster(e.project, map[string]string{"stage": "before"})})
	if err != nil {
		t.Fatalf("CreateCluster: %v", err)
	}
	wctx, cancel := context.WithTimeout(ctx, 8*time.Minute)
	defer cancel()
	cl, err := op.Wait(wctx)
	if err != nil {
		t.Fatalf("CreateCluster: %v", err)
	}
	e.later(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
		defer cancel()
		if op, err := c.DeleteCluster(ctx, &mkpb.DeleteClusterRequest{Name: cl.GetName()}); err == nil {
			_ = op.Wait(ctx)
		}
	})
	n := "//managedkafka.googleapis.com/" + cl.GetName()
	return &invMade{
		assets: []invAsset{{n, "managedkafka.googleapis.com/Cluster", false}},
		update: func(ctx context.Context) error {
			op, err := c.UpdateCluster(ctx, &mkpb.UpdateClusterRequest{Cluster: &mkpb.Cluster{Name: cl.GetName(),
				Labels: map[string]string{"stage": "after"}}, UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"labels"}}})
			if err == nil {
				_, err = op.Wait(ctx)
			}
			return err
		},
		updated: []string{n},
		remove: func(ctx context.Context) error {
			op, err := c.DeleteCluster(ctx, &mkpb.DeleteClusterRequest{Name: cl.GetName()})
			if err == nil {
				err = op.Wait(ctx)
			}
			return err
		},
		removed: []string{n},
	}
}
