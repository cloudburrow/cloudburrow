//go:build compat

package compat

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/bigtable"
	dataproc "cloud.google.com/go/dataproc/v2/apiv1"
	"cloud.google.com/go/dataproc/v2/apiv1/dataprocpb"
	mkpb "cloud.google.com/go/managedkafka/apiv1/managedkafkapb"
	pmpb "cloud.google.com/go/parametermanager/apiv1/parametermanagerpb"
	"cloud.google.com/go/security/privateca/apiv1/privatecapb"
	instance "cloud.google.com/go/spanner/admin/instance/apiv1"
	instancepb "cloud.google.com/go/spanner/admin/instance/apiv1/instancepb"
	backupdr "google.golang.org/api/backupdr/v1"
	"google.golang.org/api/option"
	sqladmin "google.golang.org/api/sqladmin/v1"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/fieldmaskpb"
)

// The inventory's sources in the shards that serve their products: each
// test reads Resource Manager under the shard's own name for it.

// TestCloudAsset2366ShardSources (storage, emulators, sql, served):
// Parameter Manager's parameters, Certificate Authority Service's CA pools,
// Spanner's instances, its own instance configurations and instance
// partitions (#2366 round 6), Backup and DR's backup vaults and management
// servers (and, where Cloud SQL is served, its plans and their revisions,
// an association that protects a Cloud SQL instance, its data source and
// data source reference, and a backup, and the Cloud SQL instance's
// project-level backup, round 6's sqladmin Backup), Bigtable's instances, clusters,
// tables, app profiles and backups, and Filestore's instances and backups,
// created through their official clients, are found by ListAssets,
// SearchAllResources and QueryAssets, and their updates and deletions
// reach the history and a feed. Each case skips where its product is not
// served.
// covers: google.cloud.asset.v1.AssetService/ListAssets
func TestCloudAsset2366ShardSources(t *testing.T) {
	h := New(t)
	rm := firstEndpoint(h, EnvResourceManager, "CLOUDBURROW_TEST_SQL_RESOURCEMANAGER", "CLOUDBURROW_TEST_FIRESTORE_RESOURCEMANAGER",
		"CLOUDBURROW_TEST_LOGGING_RESOURCEMANAGER")
	runInventoryCasesAt(t, h, rm, "ar3s-", []invCase{
		{"ParameterManager", invParameterManager}, {"PrivateCA", invPrivateCA}, {"Spanner", invSpanner}, {"SpannerConfigs", invSpannerConfigs},
		{"BackupDR", invBackupDR},
		{"Bigtable", invBigtable}, {"Filestore", invFilestore},
	})
}

// TestDataprocAssetInventory (spark): Dataproc's autoscaling policies, and
// Dataflow's jobs.
// covers: google.cloud.asset.v1.AssetService/ListAssets
func TestDataprocAssetInventory(t *testing.T) {
	h := New(t)
	h.Endpoint(EnvDataproc)
	runInventoryCasesAt(t, h, h.Endpoint(EnvResourceManager), "ar3d-", []invCase{{"Dataproc", invDataproc}, {"Dataflow", invDataflow}})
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
		assets: []invAsset{{n, "parametermanager.googleapis.com/Parameter", false, false}},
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
	// The sql shard serves Certificate Authority Service under its own
	// name, SQL_PRIVATECA, beside SQL_RESOURCEMANAGER: no shard exported
	// PRIVATECA with a Resource Manager this test reads, so the case
	// skipped everywhere (#2366 round 4). shardEndpoint exports it as
	// PRIVATECA for this case alone, as privateCAClients reads.
	shardEndpoint(h, envSQLPrivateCA, EnvPrivateCA)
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
		assets: []invAsset{{n, "privateca.googleapis.com/CaPool", false, false}},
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
		assets: []invAsset{{n, "spanner.googleapis.com/Instance", false, false}},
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
	l := bdr.Projects.Locations
	loc := "projects/" + e.project + "/locations/us-central1"
	vault := loc + "/backupVaults/inv-vault"
	wait(l.BackupVaults.Create(loc, &backupdr.BackupVault{BackupMinimumEnforcedRetentionDuration: "0s",
		Description: "before"}).BackupVaultId("inv-vault").Context(ctx).Do())
	e.later(func() { _, _ = l.BackupVaults.Delete(vault).Force(true).Do() })
	n := "//backupdr.googleapis.com/"
	made := &invMade{
		assets: []invAsset{{n + vault, "backupdr.googleapis.com/BackupVault", false, false}},
		update: func(ctx context.Context) error {
			_, err := l.BackupVaults.Patch(vault, &backupdr.BackupVault{Description: "after"}).UpdateMask("description").Context(ctx).Do()
			return err
		},
		updated: []string{n + vault},
	}
	// A management server, where Compute Engine's default network is
	// served: one a project.
	ms := loc + "/managementServers/inv-ms"
	if os.Getenv(envSQLCompute) != "" || os.Getenv(EnvCompute) != "" {
		// Its PRIVATE_SERVICE_ACCESS network needs the connection (#2488).
		backupDRConnectDefault(t, h, e.project)
		wait(l.ManagementServers.Create(loc, &backupdr.ManagementServer{Type: "BACKUP_RESTORE", Networks: []*backupdr.NetworkConfig{{
			Network: "projects/" + e.project + "/global/networks/default", PeeringMode: "PRIVATE_SERVICE_ACCESS"}}}).
			ManagementServerId("inv-ms").Context(ctx).Do())
		e.later(func() { _, _ = l.ManagementServers.Delete(ms).Do() })
		made.assets = append(made.assets, invAsset{n + ms, "backupdr.googleapis.com/ManagementServer", false, false})
	}
	// A plan and its revision, an association that protects a Cloud SQL
	// instance (its data source and data source reference) and a backup,
	// where Cloud SQL is served.
	version := "POSTGRES_17"
	switch {
	case os.Getenv(EnvCloudSQL) != "":
	case os.Getenv(EnvMySQL) != "":
		version = "MYSQL_8_4"
	default:
		made.remove = func(ctx context.Context) error {
			_, err := l.BackupVaults.Delete(vault).Force(true).Context(ctx).Do()
			return err
		}
		made.removed = []string{n + vault}
		return made
	}
	const sqlType = "sqladmin.googleapis.com/Instance"
	plan := loc + "/backupPlans/inv-plan"
	wait(l.BackupPlans.Create(loc, &backupdr.BackupPlan{BackupVault: vault, ResourceType: sqlType, BackupRules: dailyRule(),
		Description: "before"}).BackupPlanId("inv-plan").Context(ctx).Do())
	e.later(func() { _, _ = l.BackupPlans.Delete(plan).Do() })
	svc := sqlAdminService(e.t, h)
	op, err := svc.Instances.Insert(e.project, &sqladmin.DatabaseInstance{Name: "inv-sql", DatabaseVersion: version, RootPassword: "Root-pass1",
		Settings: &sqladmin.Settings{Tier: "db-custom-1-3840"}}).Context(ctx).Do()
	if err != nil {
		t.Fatalf("insert the Cloud SQL instance: %v", err)
	}
	e.later(func() {
		if d, err := svc.Instances.Delete(e.project, "inv-sql").Do(); err == nil {
			waitSQLOpDone(e.t, svc, e.project, d)
		}
	})
	if op = waitSQLOpDone(t, svc, e.project, op); op.Error != nil {
		t.Fatalf("create the Cloud SQL instance: %+v", op.Error.Errors[0])
	}
	// Round 6: the instance's on-demand backup, a project-level Backup
	// (//cloudsql.googleapis.com/projects/PROJECT_ID/backups/B).
	if op, err = svc.Backups.CreateBackup("projects/"+e.project, &sqladmin.Backup{Instance: "inv-sql", Description: "before"}).Context(ctx).Do(); err != nil {
		t.Fatalf("CreateBackup: %v", err)
	}
	waitSQLOpDone(t, svc, e.project, op)
	sbl, err := svc.Backups.ListBackups("projects/" + e.project).Filter(`instance="inv-sql"`).Context(ctx).Do()
	if err != nil || len(sbl.Backups) == 0 {
		t.Fatalf("ListBackups = %+v, %v", sbl, err)
	}
	sqlBackup := sbl.Backups[0].Name
	assoc := loc + "/backupPlanAssociations/inv-assoc"
	wait(l.BackupPlanAssociations.Create(loc, &backupdr.BackupPlanAssociation{BackupPlan: plan,
		Resource: "projects/" + e.project + "/instances/inv-sql", ResourceType: sqlType}).BackupPlanAssociationId("inv-assoc").Context(ctx).Do())
	e.later(func() { _, _ = l.BackupPlanAssociations.Delete(assoc).Do() })
	wait(l.BackupPlanAssociations.TriggerBackup(assoc, &backupdr.TriggerBackupRequest{RuleId: "daily"}).Context(ctx).Do())
	a, err := l.BackupPlanAssociations.Get(assoc).Context(ctx).Do()
	if err != nil || a.DataSource == "" {
		t.Fatalf("the association = %+v, %v", a, err)
	}
	bks, err := l.BackupVaults.DataSources.Backups.List(a.DataSource).Context(ctx).Do()
	if err != nil || len(bks.Backups) == 0 {
		t.Fatalf("the data source's backups = %+v, %v", bks, err)
	}
	refs, err := l.DataSourceReferences.FetchForResourceType(loc).ResourceType(sqlType).Context(ctx).Do()
	if err != nil || len(refs.DataSourceReferences) == 0 {
		t.Fatalf("the data source references = %+v, %v", refs, err)
	}
	revs, err := l.BackupPlans.Revisions.List(plan).Context(ctx).Do()
	if err != nil || len(revs.BackupPlanRevisions) == 0 {
		t.Fatalf("the plan's revisions = %+v, %v", revs, err)
	}
	bk := bks.Backups[0].Name
	made.assets = append(made.assets, invAsset{n + plan, "backupdr.googleapis.com/BackupPlan", false, false},
		invAsset{n + revs.BackupPlanRevisions[0].Name, "backupdr.googleapis.com/BackupPlanRevision", false, false},
		invAsset{n + assoc, "backupdr.googleapis.com/BackupPlanAssociation", false, false},
		invAsset{n + a.DataSource, "backupdr.googleapis.com/DataSource", false, false},
		invAsset{n + bk, "backupdr.googleapis.com/Backup", false, false},
		invAsset{n + refs.DataSourceReferences[0].Name, "backupdr.googleapis.com/DataSourceReference", false, false},
		invAsset{"//cloudsql.googleapis.com/" + sqlBackup, "sqladmin.googleapis.com/Backup", false, false})
	vaultUpdate := made.update
	made.update = func(ctx context.Context) error {
		if err := vaultUpdate(ctx); err != nil {
			return err
		}
		if _, err := l.BackupPlans.Patch(plan, &backupdr.BackupPlan{Description: "after"}).UpdateMask("description").Context(ctx).Do(); err != nil {
			return err
		}
		if _, err := l.BackupVaults.DataSources.Backups.Patch(bk, &backupdr.Backup{ExpireTime: time.Now().Add(10 * 24 * time.Hour).UTC().Format(time.RFC3339)}).
			UpdateMask("expireTime").Context(ctx).Do(); err != nil {
			return err
		}
		op, err := svc.Backups.UpdateBackup(sqlBackup, &sqladmin.Backup{Description: "after"}).UpdateMask("description").Context(ctx).Do()
		if err == nil {
			waitSQLOpDone(e.t, svc, e.project, op)
		}
		return err
	}
	made.updated = append(made.updated, n+plan, n+bk, "//cloudsql.googleapis.com/"+sqlBackup)
	made.remove = func(ctx context.Context) error {
		if _, err := l.BackupVaults.DataSources.Backups.Delete(bk).Context(ctx).Do(); err != nil {
			return err
		}
		if _, err := l.BackupPlanAssociations.Delete(assoc).Context(ctx).Do(); err != nil {
			return err
		}
		op, err := svc.Backups.DeleteBackup(sqlBackup).Context(ctx).Do()
		if err == nil {
			waitSQLOpDone(e.t, svc, e.project, op)
		}
		return err
	}
	made.removed = []string{n + bk, n + assoc, "//cloudsql.googleapis.com/" + sqlBackup}
	t.Logf("Backup and DR: %d asset types, Cloud SQL's chain included", len(made.assets))
	return made
}

func invBigtable(t *testing.T, h *Harness, ctx context.Context, e invEnv) *invMade {
	e.t.Setenv("BIGTABLE_EMULATOR_HOST", h.Endpoint(EnvBigtable))
	iac, err := bigtable.NewInstanceAdminClient(ctx, e.project, instanceConn(e.t, h.Endpoint(EnvBigtable)))
	if err != nil {
		t.Fatal(err)
	}
	keepClient(e, iac.Close)
	const id = "inv-bt"
	if err := iac.CreateInstance(ctx, &bigtable.InstanceConf{InstanceId: id, DisplayName: "before", ClusterId: id + "-c1",
		Zone: "us-central1-b", NumNodes: 1}); err != nil {
		t.Fatalf("CreateInstance: %v", err)
	}
	e.later(func() { _ = iac.DeleteInstance(context.Background(), id) })
	if _, err := iac.CreateAppProfile(ctx, bigtable.ProfileConf{InstanceID: id, ProfileID: "batch", Description: "before",
		RoutingConfig: &bigtable.SingleClusterRoutingConfig{ClusterID: id + "-c1"}}); err != nil {
		t.Fatalf("CreateAppProfile: %v", err)
	}
	admin, err := bigtable.NewAdminClient(ctx, e.project, id, instanceConn(e.t, h.Endpoint(EnvBigtable)))
	if err != nil {
		t.Fatal(err)
	}
	keepClient(e, admin.Close)
	if err := admin.CreateTable(ctx, "inv-table"); err != nil {
		t.Fatalf("CreateTable: %v", err)
	}
	expire := time.Now().Add(72 * time.Hour)
	if err := admin.CreateBackup(ctx, "inv-table", id+"-c1", "inv-bk", expire); err != nil {
		t.Fatalf("CreateBackup: %v", err)
	}
	b := "//bigtable.googleapis.com/projects/" + e.project + "/instances/" + id
	in, cl, tb, ap, bk := b, b+"/clusters/"+id+"-c1", b+"/tables/inv-table", b+"/appProfiles/batch", b+"/clusters/"+id+"-c1/backups/inv-bk"
	return &invMade{
		assets: []invAsset{{in, "bigtableadmin.googleapis.com/Instance", false, false}, {cl, "bigtableadmin.googleapis.com/Cluster", false, false},
			{tb, "bigtableadmin.googleapis.com/Table", false, false}, {ap, "bigtableadmin.googleapis.com/AppProfile", false, false},
			{bk, "bigtableadmin.googleapis.com/Backup", false, false}},
		update: func(ctx context.Context) error {
			if err := iac.UpdateAppProfile(ctx, id, "batch", bigtable.ProfileAttrsToUpdate{Description: "after"}); err != nil {
				return err
			}
			return admin.UpdateBackup(ctx, id+"-c1", "inv-bk", expire.Add(48*time.Hour))
		},
		updated: []string{ap, bk},
		remove: func(ctx context.Context) error {
			if err := admin.DeleteBackup(ctx, id+"-c1", "inv-bk"); err != nil {
				return err
			}
			if err := admin.DeleteTable(ctx, "inv-table"); err != nil {
				return err
			}
			return iac.DeleteAppProfile(ctx, id, "batch")
		},
		removed: []string{bk, tb, ap},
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
		assets: []invAsset{{n, "dataproc.googleapis.com/AutoscalingPolicy", false, false}},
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
		assets: []invAsset{{n, "managedkafka.googleapis.com/Cluster", false, false}},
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
