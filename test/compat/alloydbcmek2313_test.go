//go:build compat

package compat

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	alloydb "cloud.google.com/go/alloydb/apiv1"
	"cloud.google.com/go/alloydb/apiv1/alloydbpb"
	"cloud.google.com/go/kms/apiv1/kmspb"
	"google.golang.org/grpc/codes"
)

// alloyDBAgent is the project's AlloyDB service agent, which uses a
// cluster's customer-managed key (docs.cloud.google.com/alloydb/docs/cmek).
func alloyDBAgent(project string) string {
	return aiServiceAgent(project, "gcp-sa-alloydb.iam.gserviceaccount.com")
}

// alloyDBWaitState polls the cluster until it is want.
func alloyDBWaitState(ctx context.Context, t *testing.T, c *alloydb.AlloyDBAdminClient, name string, want alloydbpb.Cluster_State, within time.Duration) {
	t.Helper()
	deadline := time.Now().Add(within)
	var got *alloydbpb.Cluster
	var err error
	for time.Now().Before(deadline) {
		if got, err = c.GetCluster(ctx, &alloydbpb.GetClusterRequest{Name: name}); err == nil && got.GetState() == want {
			return
		}
		time.Sleep(3 * time.Second)
	}
	t.Fatalf("the cluster is %v (%v) after %v, want %v", got.GetState(), err, within, want)
}

// TestAlloyDBCMEK (#2313): a cluster with a customer-managed key, through
// the official AlloyDB and Cloud KMS Go clients. A key in another region
// is INVALID_ARGUMENT; the cluster's encryption_info names the key version.
// On the cluster's node the primary's data is a dm-crypt image whose bytes
// never hold a row written through the connector, though the open volume
// does. With the version disabled the cluster and its primary go STOPPED,
// the volume closed and connections refused; enabled, they come back READY
// with the rows. A backup with its own key reports it; while that key's
// version is disabled the backup is not restored, and enabled it restores
// into a cluster of Google's default encryption, whose primary has the
// rows.
//
// covers: google.cloud.alloydb.v1.AlloyDBAdmin/CreateCluster, google.cloud.alloydb.v1.AlloyDBAdmin/GetCluster, google.cloud.alloydb.v1.AlloyDBAdmin/CreateBackup, google.cloud.alloydb.v1.AlloyDBAdmin/GetBackup, google.cloud.alloydb.v1.AlloyDBAdmin/RestoreCluster
func TestAlloyDBCMEK(t *testing.T) {
	h := New(t)
	cs := alloyDBClients(t, h)
	c, rc := cs["grpc"], cs["rest"]
	// The sql shard's Cloud KMS, which it exports as CMEK_KMS.
	shardEndpoint(h, envCMEKKMS, EnvKMS)
	k := kmsClients(t, h)["grpc"]
	node := fsNode(t)
	// The keys are checked every --alloydb-key-check-interval (10s in the
	// alloydb shard; Google's five minutes by default).
	ctx, cancel0 := context.WithTimeout(context.Background(), 25*time.Minute)
	t.Cleanup(cancel0)
	project := h.Project()
	loc := "projects/" + project + "/locations/us-central1"
	network := "projects/" + project + "/global/networks/default"
	alloyDBPeered(t, h, project)
	suffix := time.Now().UnixNano() % 1e6
	agent := alloyDBAgent(project)
	key := aiCMEKKey(t, h, k, "us-central1", fmt.Sprintf("adb-%d", suffix), agent)
	backupKey := aiCMEKKey(t, h, k, "us-central1", fmt.Sprintf("adb-b-%d", suffix), agent)
	away := aiCMEKKey(t, h, k, "europe-west1", fmt.Sprintf("adb-eu-%d", suffix), agent)
	id := fmt.Sprintf("cmek-%d", suffix)
	name := loc + "/clusters/" + id
	restored := loc + "/clusters/" + id + "-r"
	t.Cleanup(func() {
		for _, n := range []string{restored, name} {
			if op, err := c.DeleteCluster(context.Background(), &alloydbpb.DeleteClusterRequest{Name: n, Force: true}); err == nil {
				_ = op.Wait(alloyDBWait(t))
			}
		}
		_, _ = c.DeleteBackup(context.Background(), &alloydbpb.DeleteBackupRequest{Name: loc + "/backups/" + id + "-b"})
	})
	cluster := func(key string) *alloydbpb.Cluster {
		return &alloydbpb.Cluster{NetworkConfig: &alloydbpb.Cluster_NetworkConfig{Network: network},
			InitialUser:      &alloydbpb.UserPassword{User: "postgres", Password: "burrow-pw"},
			EncryptionConfig: &alloydbpb.EncryptionConfig{KmsKeyName: key}}
	}
	if _, err := c.CreateCluster(ctx, &alloydbpb.CreateClusterRequest{Parent: loc, ClusterId: id + "-eu", Cluster: cluster(away)}); alloyDBCode(err) != codes.InvalidArgument {
		t.Errorf("a key in another region: %v, want INVALID_ARGUMENT", err)
	}
	op, err := c.CreateCluster(ctx, &alloydbpb.CreateClusterRequest{Parent: loc, ClusterId: id, Cluster: cluster(key)})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := waitLRO(ctx, op); err != nil {
		t.Fatal(err)
	}
	v1 := key + "/cryptoKeyVersions/1"
	got, err := rc.GetCluster(ctx, &alloydbpb.GetClusterRequest{Name: name})
	if err != nil || got.GetEncryptionConfig().GetKmsKeyName() != key ||
		got.GetEncryptionInfo().GetEncryptionType() != alloydbpb.EncryptionInfo_CUSTOMER_MANAGED_ENCRYPTION ||
		strings.Join(got.GetEncryptionInfo().GetKmsKeyVersions(), ",") != v1 {
		t.Fatalf("GetCluster over REST: %v, %v; want encryption_info with %s", got.GetEncryptionInfo(), err, v1)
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
	marker := fmt.Sprintf("cmek-marker-%d-burrow", suffix)
	d := alloyDBDialer(t, h)
	pg := alloyDBConn(ctx, t, d, primary.GetName(), "postgres", "burrow-pw")
	for _, q := range []string{"CREATE TABLE secrets (id int PRIMARY KEY, v text)", "INSERT INTO secrets VALUES (1, '" + marker + "')", "CHECKPOINT"} {
		if _, err := pg.Exec(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	_ = pg.Close(ctx)

	// The node: the rows through the open volume, never in an image.
	sctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	out, _ := dockerSh(sctx, node, `m=`+marker+`; grep -r -l -a -F "$m" /var/lib/cloudburrow-crypt/*-adb-* 2>/dev/null | head -1; echo ---; `+
		`grep -r -l -a -F "$m" /var/lib/cloudburrow-alloydb 2>/dev/null; echo ---; ls -A /var/lib/cloudburrow-alloydb/*/ | sort -u`)
	parts := strings.Split(out, "---")
	if len(parts) != 3 || strings.TrimSpace(parts[0]) == "" {
		t.Fatalf("the marker is not on any open encrypted volume: %q", out)
	}
	if strings.TrimSpace(parts[1]) != "" {
		t.Errorf("the marker is in the clear on the node: %q", parts[1])
	}
	if files := strings.Fields(parts[2]); len(files) != 1 || files[0] != ".cloudburrow-crypt" {
		t.Errorf("the encrypted volumes' directories hold %q, want .cloudburrow-crypt alone", files)
	}
	openVol := strings.TrimSpace(parts[0])
	openVol = openVol[:strings.Index(openVol[len("/var/lib/cloudburrow-crypt/"):], "/")+len("/var/lib/cloudburrow-crypt/")]

	// The version disabled: the cluster stops, its volume is closed.
	setVersionState(t, h, k, v1, kmspb.CryptoKeyVersion_DISABLED)
	alloyDBWaitState(ctx, t, c, name, alloydbpb.Cluster_STOPPED, 7*time.Minute)
	if in, err := c.GetInstance(ctx, &alloydbpb.GetInstanceRequest{Name: primary.GetName()}); err != nil || in.GetState() != alloydbpb.Instance_STOPPED {
		t.Errorf("with the version disabled, the primary: %v, %v; want STOPPED", in.GetState(), err)
	}
	// A context of its own: the volume search's two minutes may have run
	// out while the cluster stopped, and an exec under it prints nothing
	// (nightly run 47539155241: `is still mounted: ""`).
	mctx, mcancel := context.WithTimeout(ctx, time.Minute)
	if out, err := dockerSh(mctx, node, `grep -c " `+openVol+` " /proc/mounts || true`); err != nil || strings.TrimSpace(out) != "0" {
		t.Errorf("with the version disabled, %s is still mounted: %q (%v)", openVol, out, err)
	}
	mcancel()
	cctx, ccancel := context.WithTimeout(ctx, 20*time.Second)
	if conn, err := alloyDBConnErr(cctx, d, primary.GetName(), "postgres", "burrow-pw"); err == nil {
		_ = conn.Close(ctx)
		t.Error("with the version disabled, the primary takes connections")
	}
	ccancel()
	if _, err := c.CreateBackup(ctx, &alloydbpb.CreateBackupRequest{Parent: loc, BackupId: id + "-x", Backup: &alloydbpb.Backup{ClusterName: name}}); alloyDBCode(err) != codes.FailedPrecondition {
		t.Errorf("a backup with the version disabled: %v, want FAILED_PRECONDITION", err)
	}

	// Enabled again: READY, the rows back.
	setVersionState(t, h, k, v1, kmspb.CryptoKeyVersion_ENABLED)
	alloyDBWaitState(ctx, t, c, name, alloydbpb.Cluster_READY, 8*time.Minute)
	pg = alloyDBConn(ctx, t, d, primary.GetName(), "postgres", "burrow-pw")
	var v string
	if err := pg.QueryRow(ctx, "SELECT v FROM secrets WHERE id = 1").Scan(&v); err != nil || v != marker {
		t.Fatalf("after the version was enabled: %q, %v", v, err)
	}
	_ = pg.Close(ctx)

	// A backup with its own key.
	bop, err := c.CreateBackup(ctx, &alloydbpb.CreateBackupRequest{Parent: loc, BackupId: id + "-b", Backup: &alloydbpb.Backup{ClusterName: name,
		EncryptionConfig: &alloydbpb.EncryptionConfig{KmsKeyName: backupKey}}})
	if err != nil {
		t.Fatal(err)
	}
	b, err := waitLRO(ctx, bop)
	if err != nil {
		t.Fatal(err)
	}
	bv1 := backupKey + "/cryptoKeyVersions/1"
	if b, err = rc.GetBackup(ctx, &alloydbpb.GetBackupRequest{Name: b.GetName()}); err != nil || b.GetEncryptionConfig().GetKmsKeyName() != backupKey ||
		b.GetEncryptionInfo().GetEncryptionType() != alloydbpb.EncryptionInfo_CUSTOMER_MANAGED_ENCRYPTION ||
		strings.Join(b.GetEncryptionInfo().GetKmsKeyVersions(), ",") != bv1 {
		t.Fatalf("the backup over REST: %v %v, %v; want its own key at %s", b.GetEncryptionConfig(), b.GetEncryptionInfo(), err, bv1)
	}
	restore := func() (*alloydbpb.Cluster, error) {
		op, err := c.RestoreCluster(ctx, &alloydbpb.RestoreClusterRequest{Parent: loc, ClusterId: id + "-r",
			Cluster: &alloydbpb.Cluster{NetworkConfig: &alloydbpb.Cluster_NetworkConfig{Network: network}},
			Source:  &alloydbpb.RestoreClusterRequest_BackupSource{BackupSource: &alloydbpb.BackupSource{BackupName: b.GetName()}}})
		if err != nil {
			return nil, err
		}
		return waitLRO(ctx, op)
	}
	setVersionState(t, h, k, bv1, kmspb.CryptoKeyVersion_DISABLED)
	if _, err := restore(); alloyDBCode(err) != codes.FailedPrecondition {
		t.Errorf("a restore with the backup's version disabled: %v, want FAILED_PRECONDITION", err)
	}
	setVersionState(t, h, k, bv1, kmspb.CryptoKeyVersion_ENABLED)
	rcl, err := restore()
	if err != nil {
		t.Fatalf("the restore with the version enabled: %v", err)
	}
	if rcl.GetEncryptionInfo().GetEncryptionType() != alloydbpb.EncryptionInfo_GOOGLE_DEFAULT_ENCRYPTION {
		t.Errorf("the restored cluster's encryption_info = %v, want Google's default", rcl.GetEncryptionInfo())
	}
	rop, err := c.CreateInstance(ctx, &alloydbpb.CreateInstanceRequest{Parent: restored, InstanceId: "primary", Instance: alloyDBPublic(&alloydbpb.Instance{
		InstanceType: alloydbpb.Instance_PRIMARY, MachineConfig: &alloydbpb.Instance_MachineConfig{CpuCount: 2}})})
	if err != nil {
		t.Fatal(err)
	}
	rp, err := waitLRO(ctx, rop)
	if err != nil {
		t.Fatal(err)
	}
	pg = alloyDBConn(ctx, t, d, rp.GetName(), "postgres", "burrow-pw")
	if err := pg.QueryRow(ctx, "SELECT v FROM secrets WHERE id = 1").Scan(&v); err != nil || v != marker {
		t.Errorf("the restored primary: %q, %v", v, err)
	}
}

// TestGcloudAlloyDBCMEK (#2313): gcloud alloydb clusters create --kms-key
// makes a cluster with the key, which describe reports with the version in
// use; a key in another region is refused.
func TestGcloudAlloyDBCMEK(t *testing.T) {
	h := New(t)
	c := alloyDBClients(t, h)["grpc"]
	// The sql shard's Cloud KMS, which it exports as CMEK_KMS.
	shardEndpoint(h, envCMEKKMS, EnvKMS)
	k := kmsClients(t, h)["grpc"]
	ctx := alloyDBWait(t)
	g := newGcloudSession(t, h)
	suffix := time.Now().UnixNano() % 1e6
	agent := alloyDBAgent(g.project)
	key := aiCMEKKey(t, h, k, "us-central1", fmt.Sprintf("gadb-%d", suffix), agent)
	away := aiCMEKKey(t, h, k, "europe-west1", fmt.Sprintf("gadb-eu-%d", suffix), agent)
	id := fmt.Sprintf("gcmek-%d", suffix)
	name := "projects/" + g.project + "/locations/us-central1/clusters/" + id
	t.Cleanup(func() {
		if op, err := c.DeleteCluster(h.Context(), &alloydbpb.DeleteClusterRequest{Name: name, Force: true}); err == nil {
			_ = op.Wait(alloyDBWait(t))
		}
	})
	run := func(a ...string) (string, error) {
		return g.run(nil, append(append([]string{"alloydb"}, a...), "--project", g.project, "--quiet")...)
	}
	alloyDBPeered(t, h, g.project)
	if out, err := run("clusters", "create", id+"-eu", "--region", "us-central1", "--password", "burrow-pw", "--network", "default",
		"--kms-key", away); err == nil || !strings.Contains(out, "INVALID_ARGUMENT") && !strings.Contains(out, "location") {
		t.Errorf("gcloud with a key in another region: %v\n%s", err, out)
	}
	if out, err := run("clusters", "create", id, "--region", "us-central1", "--password", "burrow-pw", "--network", "default",
		"--kms-key", key); err != nil {
		t.Fatalf("gcloud alloydb clusters create --kms-key: %v\n%s", err, out)
	}
	out, err := run("clusters", "describe", id, "--region", "us-central1",
		"--format", "value(encryptionConfig.kmsKeyName,encryptionInfo.encryptionType,encryptionInfo.kmsKeyVersions)")
	if err != nil || !strings.Contains(out, key) || !strings.Contains(out, "CUSTOMER_MANAGED_ENCRYPTION") || !strings.Contains(out, key+"/cryptoKeyVersions/1") {
		t.Errorf("gcloud alloydb clusters describe: %v\n%s", err, out)
	}
	if cl, err := c.GetCluster(ctx, &alloydbpb.GetClusterRequest{Name: name}); err != nil || cl.GetEncryptionConfig().GetKmsKeyName() != key {
		t.Errorf("the cluster gcloud created: %v, %v", cl.GetEncryptionConfig(), err)
	}
	if out, err := run("clusters", "delete", id, "--region", "us-central1"); err != nil {
		t.Errorf("gcloud alloydb clusters delete: %v\n%s", err, out)
	}
}
