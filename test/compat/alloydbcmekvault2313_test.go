//go:build compat

package compat

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/alloydb/apiv1/alloydbpb"
	backupdr "cloud.google.com/go/backupdr/apiv1"
	"cloud.google.com/go/backupdr/apiv1/backupdrpb"
	"cloud.google.com/go/kms/apiv1/kmspb"
	adbrest "google.golang.org/api/alloydb/v1"
	"google.golang.org/api/option"
	"google.golang.org/protobuf/types/known/durationpb"
)

// TestBackupDRAlloyDBCMEKVault (#2313): a cluster with a customer-managed
// key protected by a plan whose backup vault has a key of its own, through
// the official Backup and DR, AlloyDB and Cloud KMS Go clients. As Backup
// and DR's AlloyDB guide says, "AlloyDB cluster backups use the Backup and
// DR backup vault key to encrypt the backup, rather than the source
// cluster key": the backup's files in the instance's state directory are
// sealed, and no file of any vault backup holds the row written through
// the connector. While the vault key's version is disabled the backup is
// not restored; enabled, it restores into a cluster whose primary has the
// row.
//
// covers: backupdr.projects.locations.backupVaults.create, backupdr.projects.locations.backupPlanAssociations.triggerBackup, google.cloud.alloydb.v1.AlloyDBAdmin/RestoreCluster
func TestBackupDRAlloyDBCMEKVault(t *testing.T) {
	h := New(t)
	if h.Endpoint(EnvBackupDR) == "" {
		t.Fatal("no Backup and DR endpoint")
	}
	shardEndpoint(h, envCMEKKMS, EnvKMS)
	k := kmsClients(t, h)["grpc"]
	c := alloyDBClients(t, h)["grpc"]
	rest := alloyDBREST(t, h)
	instDir := instanceDirFrom(t, cliArgs())
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Minute)
	t.Cleanup(cancel)
	bdr, err := backupdr.NewRESTClient(ctx, option.WithEndpoint("http://"+h.Endpoint(EnvBackupDR)), option.WithoutAuthentication())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = bdr.Close() })
	project := h.Project()
	loc := "projects/" + project + "/locations/us-central1"
	network := "projects/" + project + "/global/networks/default"
	alloyDBPeered(t, h, project)
	sfx := fmt.Sprintf("%d", time.Now().UnixNano()%1e6)
	clusterKey := aiCMEKKey(t, h, k, "us-central1", "bdv-c-"+sfx, alloyDBAgent(project))
	vaultKey := aiCMEKKey(t, h, k, "us-central1", "bdv-v-"+sfx, aiServiceAgent(project, "gcp-sa-backupdr.iam.gserviceaccount.com"))
	id, vault, plan, assoc := "bdv-"+sfx, "bdv-v-"+sfx, "bdv-p-"+sfx, "bdv-a-"+sfx
	name := loc + "/clusters/" + id
	created := []string{name}
	t.Cleanup(func() {
		c0 := context.Background()
		if op, err := bdr.DeleteBackupPlanAssociation(c0, &backupdrpb.DeleteBackupPlanAssociationRequest{Name: loc + "/backupPlanAssociations/" + assoc}); err == nil {
			_ = op.Wait(c0)
		}
		for _, n := range created {
			if op, err := c.DeleteCluster(c0, &alloydbpb.DeleteClusterRequest{Name: n, Force: true}); err == nil {
				_ = op.Wait(c0)
			}
		}
		if op, err := bdr.DeleteBackupPlan(c0, &backupdrpb.DeleteBackupPlanRequest{Name: loc + "/backupPlans/" + plan}); err == nil {
			_ = op.Wait(c0)
		}
		if op, err := bdr.DeleteBackupVault(c0, &backupdrpb.DeleteBackupVaultRequest{Name: loc + "/backupVaults/" + vault, Force: true}); err == nil {
			_ = op.Wait(c0)
		}
	})

	op, err := c.CreateCluster(ctx, &alloydbpb.CreateClusterRequest{Parent: loc, ClusterId: id, Cluster: &alloydbpb.Cluster{
		NetworkConfig:    &alloydbpb.Cluster_NetworkConfig{Network: network},
		InitialUser:      &alloydbpb.UserPassword{User: "postgres", Password: "burrow-pw"},
		EncryptionConfig: &alloydbpb.EncryptionConfig{KmsKeyName: clusterKey}}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := waitLRO(ctx, op); err != nil {
		t.Fatal(err)
	}
	iop, err := c.CreateInstance(ctx, &alloydbpb.CreateInstanceRequest{Parent: name, InstanceId: "primary", Instance: alloyDBPublic(&alloydbpb.Instance{
		InstanceType: alloydbpb.Instance_PRIMARY, MachineConfig: &alloydbpb.Instance_MachineConfig{CpuCount: 2}})})
	if err != nil {
		t.Fatal(err)
	}
	primary, err := waitLRO(ctx, iop)
	if err != nil {
		t.Fatal(err)
	}
	marker := "vault-marker-" + sfx + "-burrow"
	d := alloyDBDialer(t, h)
	pg := alloyDBConn(ctx, t, d, primary.GetName(), "postgres", "burrow-pw")
	for _, q := range []string{"CREATE TABLE orders (id int PRIMARY KEY, item text)", "INSERT INTO orders VALUES (1, '" + marker + "'), (2, 'tunnel')"} {
		if _, err := pg.Exec(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	_ = pg.Close(ctx)

	vop, err := bdr.CreateBackupVault(ctx, &backupdrpb.CreateBackupVaultRequest{Parent: loc, BackupVaultId: vault,
		BackupVault: &backupdrpb.BackupVault{BackupMinimumEnforcedRetentionDuration: durationpb.New(0),
			EncryptionConfig: &backupdrpb.BackupVault_EncryptionConfig{KmsKeyName: &vaultKey}}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := vop.Wait(ctx); err != nil {
		t.Fatal(err)
	}
	ws, we := idleBackupWindow()
	pop, err := bdr.CreateBackupPlan(ctx, &backupdrpb.CreateBackupPlanRequest{Parent: loc, BackupPlanId: plan, BackupPlan: &backupdrpb.BackupPlan{
		BackupVault: loc + "/backupVaults/" + vault, ResourceType: "alloydb.googleapis.com/Cluster", LogRetentionDays: 7,
		BackupRules: []*backupdrpb.BackupRule{{RuleId: "daily", BackupRetentionDays: 7, BackupScheduleOneof: &backupdrpb.BackupRule_StandardSchedule{
			StandardSchedule: &backupdrpb.StandardSchedule{RecurrenceType: backupdrpb.StandardSchedule_DAILY, TimeZone: "UTC",
				BackupWindow: &backupdrpb.BackupWindow{StartHourOfDay: int32(ws), EndHourOfDay: int32(we)}}}}}}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pop.Wait(ctx); err != nil {
		t.Fatal(err)
	}
	aop, err := bdr.CreateBackupPlanAssociation(ctx, &backupdrpb.CreateBackupPlanAssociationRequest{Parent: loc, BackupPlanAssociationId: assoc,
		BackupPlanAssociation: &backupdrpb.BackupPlanAssociation{BackupPlan: loc + "/backupPlans/" + plan,
			ResourceType: "alloydb.googleapis.com/Cluster", Resource: name}})
	if err != nil {
		t.Fatal(err)
	}
	a, err := aop.Wait(ctx)
	if err != nil {
		t.Fatal(err)
	}
	top, err := bdr.TriggerBackup(ctx, &backupdrpb.TriggerBackupRequest{Name: a.GetName(), RuleId: "daily"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := top.Wait(ctx); err != nil {
		t.Fatal(err)
	}
	b, err := bdr.ListBackups(ctx, &backupdrpb.ListBackupsRequest{Parent: a.GetDataSource()}).Next()
	if err != nil || b.GetState() != backupdrpb.Backup_ACTIVE {
		t.Fatalf("the backup: %v, %v", b, err)
	}

	// On disk: the newest vault backup is sealed, and no vault backup
	// holds the row.
	root := filepath.Join(instDir, "alloydb-backups", "backupdr")
	runs, err := os.ReadDir(root)
	if err != nil || len(runs) == 0 {
		t.Fatalf("the vault backups in %s: %v", root, err)
	}
	sort.Slice(runs, func(i, j int) bool {
		a, _ := runs[i].Info()
		b, _ := runs[j].Info()
		return a.ModTime().After(b.ModTime())
	})
	newest := filepath.Join(root, runs[0].Name())
	if _, err := os.Stat(filepath.Join(newest, "sealed-with-vault-key")); err != nil {
		t.Errorf("the newest vault backup %s is not marked sealed: %v", newest, err)
	}
	var files int
	_ = filepath.WalkDir(root, func(p string, e os.DirEntry, err error) error {
		if err != nil || e.IsDir() {
			return nil
		}
		raw, err := os.ReadFile(p)
		if err != nil {
			return nil
		}
		if bytes.Contains(raw, []byte(marker)) {
			t.Errorf("%s holds the row in the clear", p)
		}
		if strings.HasPrefix(p, newest+string(filepath.Separator)) && len(raw) > 0 {
			files++
			if !bytes.HasPrefix(raw, []byte("CBADBEN2")) && filepath.Base(p) != "database-version" {
				t.Errorf("%s is not sealed: %q", p, raw[:min(len(raw), 16)])
			}
		}
		return nil
	})
	if files < 2 {
		t.Errorf("the newest vault backup holds %d files", files)
	}

	restore := func(rid string) error {
		op, err := rest.Projects.Locations.Clusters.Restore(loc, &adbrest.RestoreClusterRequest{ClusterId: rid,
			Cluster:              &adbrest.Cluster{NetworkConfig: &adbrest.NetworkConfig{Network: network}},
			BackupdrBackupSource: &adbrest.BackupDrBackupSource{Backup: b.GetName()}}).Context(ctx).Do()
		if err != nil {
			return err
		}
		created = append(created, loc+"/clusters/"+rid)
		alloyDBRESTWait(ctx, t, rest, op, nil)
		return nil
	}
	v1 := vaultKey + "/cryptoKeyVersions/1"
	setVersionState(t, h, k, v1, kmspb.CryptoKeyVersion_DISABLED)
	if err := restore(id + "-x"); httpCodeOf(err) != http.StatusBadRequest {
		t.Errorf("a restore with the vault key's version disabled: %v, want 400 FAILED_PRECONDITION", err)
	} else if !strings.Contains(err.Error(), "FAILED_PRECONDITION") && !strings.Contains(err.Error(), vaultKey) {
		t.Errorf("the refusal: %v", err)
	}
	setVersionState(t, h, k, v1, kmspb.CryptoKeyVersion_ENABLED)
	if err := restore(id + "-r"); err != nil {
		t.Fatal(err)
	}
	rop, err := c.CreateInstance(ctx, &alloydbpb.CreateInstanceRequest{Parent: loc + "/clusters/" + id + "-r", InstanceId: "primary",
		// Public IP, as the first primary has: the host is outside the
		// restored cluster's VPC network (#2455).
		Instance: alloyDBPublic(&alloydbpb.Instance{InstanceType: alloydbpb.Instance_PRIMARY, MachineConfig: &alloydbpb.Instance_MachineConfig{CpuCount: 2}})})
	if err != nil {
		t.Fatal(err)
	}
	rp, err := waitLRO(ctx, rop)
	if err != nil {
		t.Fatalf("the restored primary: %v", err)
	}
	pg = alloyDBConn(ctx, t, d, rp.GetName(), "postgres", "burrow-pw")
	var item string
	if err := pg.QueryRow(ctx, "SELECT item FROM orders WHERE id = 1").Scan(&item); err != nil || item != marker {
		t.Errorf("the restored primary: %q, %v", item, err)
	}
}

// TestAlloyDBCMEKVolumeGrows (#2313): an encrypted server's volume grows
// on its own, as AlloyDB's storage does. On an instance started with a
// small first size (--alloydb-volume-initial-mib, 512 in the alloydb
// shard), rows written through the connector well past that size all
// land, the open volume on the node is larger than it started, and its
// image stays ciphertext.
func TestAlloyDBCMEKVolumeGrows(t *testing.T) {
	h := New(t)
	cs := alloyDBClients(t, h)
	c := cs["grpc"]
	shardEndpoint(h, envCMEKKMS, EnvKMS)
	k := kmsClients(t, h)["grpc"]
	node := fsNode(t)
	ctx := alloyDBWait(t)
	project := h.Project()
	loc := "projects/" + project + "/locations/us-central1"
	sfx := time.Now().UnixNano() % 1e6
	key := aiCMEKKey(t, h, k, "us-central1", fmt.Sprintf("grow-%d", sfx), alloyDBAgent(project))
	id := fmt.Sprintf("grow-%d", sfx)
	name := loc + "/clusters/" + id
	t.Cleanup(func() {
		if op, err := c.DeleteCluster(context.Background(), &alloydbpb.DeleteClusterRequest{Name: name, Force: true}); err == nil {
			_ = op.Wait(alloyDBWait(t))
		}
	})
	alloyDBPeered(t, h, project)
	op, err := c.CreateCluster(ctx, &alloydbpb.CreateClusterRequest{Parent: loc, ClusterId: id, Cluster: &alloydbpb.Cluster{
		NetworkConfig:          &alloydbpb.Cluster_NetworkConfig{Network: "projects/" + project + "/global/networks/default"},
		InitialUser:            &alloydbpb.UserPassword{User: "postgres", Password: "burrow-pw"},
		ContinuousBackupConfig: &alloydbpb.ContinuousBackupConfig{Enabled: boolPtr(false)},
		EncryptionConfig:       &alloydbpb.EncryptionConfig{KmsKeyName: key}}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := waitLRO(ctx, op); err != nil {
		t.Fatal(err)
	}
	iop, err := c.CreateInstance(ctx, &alloydbpb.CreateInstanceRequest{Parent: name, InstanceId: "primary", Instance: alloyDBPublic(&alloydbpb.Instance{
		InstanceType: alloydbpb.Instance_PRIMARY, MachineConfig: &alloydbpb.Instance_MachineConfig{CpuCount: 2}})})
	if err != nil {
		t.Fatal(err)
	}
	primary, err := waitLRO(ctx, iop)
	if err != nil {
		t.Fatal(err)
	}
	d := alloyDBDialer(t, h)
	pg := alloyDBConn(ctx, t, d, primary.GetName(), "postgres", "burrow-pw")
	marker := fmt.Sprintf("grow-marker-%d-burrow", sfx)
	for _, q := range []string{"CREATE TABLE fill (id bigserial PRIMARY KEY, v text)", "INSERT INTO fill (v) VALUES ('" + marker + "')", "CHECKPOINT"} {
		if _, err := pg.Exec(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	// Each look inside the node has its own two minutes: one deadline
	// for all of them also ran through the inserts below, so on a slow
	// runner the later looks read nothing (Landing 173's alloydb 3/10:
	// "the volume is 0 bytes", then an index out of range).
	sh := func(script string) string {
		t.Helper()
		sctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
		defer cancel()
		out, err := dockerSh(sctx, node, script)
		if err != nil {
			t.Fatalf("in the node: %s: %v: %q", script, err, out)
		}
		return out
	}
	// The volume holding the marker, and its size now.
	out := sh(`for m in /var/lib/cloudburrow-crypt/*-adb-*; do grep -r -l -a -q -F ` + marker + ` "$m" 2>/dev/null && { echo "$m"; df -B1 --output=size "$m" | tail -n 1; }; done; true`)
	f := strings.Fields(out)
	if len(f) != 2 {
		t.Fatalf("the cluster's open volume: %q", out)
	}
	mnt := f[0]
	first, _ := strconv.ParseInt(f[1], 10, 64)
	if first > 1<<30 {
		t.Skipf("the instance's first volume size is %d MiB: start it with --alloydb-volume-initial-mib 512 (as the alloydb shard does) to see it grow", first>>20)
	}
	// Rows well past the first size, 8 MiB at a time (text that does not
	// compress, as md5 sums), each batch committed.
	target := 2*first + (64 << 20)
	const batch = 8 << 20
	const rows = batch / 330 // ten md5 sums, 320 bytes, and the row's own
	for written := int64(0); written < target; written += batch {
		if _, err := pg.Exec(ctx, fmt.Sprintf("INSERT INTO fill (v) SELECT string_agg(md5(random()::text), '') FROM generate_series(1, %d) g GROUP BY g %% %d",
			rows*10, rows)); err != nil {
			t.Fatalf("after %d MiB: %v", written>>20, err)
		}
	}
	var total int64
	if err := pg.QueryRow(ctx, "SELECT pg_total_relation_size('fill')").Scan(&total); err != nil || total < 2*first {
		t.Fatalf("the table holds %d bytes, %v; want more than %d", total, err, 2*first)
	}
	var got string
	if err := pg.QueryRow(ctx, "SELECT v FROM fill WHERE id = 1").Scan(&got); err != nil || got != marker {
		t.Errorf("the first row: %q, %v", got, err)
	}
	out = sh(`df -B1 --output=size "` + mnt + `" | tail -n 1`)
	size, _ := strconv.ParseInt(strings.TrimSpace(out), 10, 64)
	if size <= first || size < total {
		t.Errorf("the volume is %d bytes, %d at first, holding %d", size, first, total)
	}
	img := "/var/lib/cloudburrow-alloydb/" + filepath.Base(mnt) + "/.cloudburrow-crypt"
	if out := sh(`stat -c %s ` + img + `; grep -c -a -F ` + marker + ` ` + img + ` || true`); len(strings.Fields(out)) != 2 || strings.Fields(out)[1] != "0" {
		t.Errorf("the image %s: %q, want it larger and without the marker", img, out)
	}
}

func boolPtr(b bool) *bool { return &b }
