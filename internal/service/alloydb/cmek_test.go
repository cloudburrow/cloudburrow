package alloydb

import (
	"bytes"
	"context"
	"crypto/rand"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	alloydbpb "cloud.google.com/go/alloydb/apiv1/alloydbpb"
	"cloud.google.com/go/iam/apiv1/iampb"
	"cloud.google.com/go/kms/apiv1/kmspb"
	"google.golang.org/grpc/codes"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/fieldmaskpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/cloudburrow/cloudburrow/internal/apierror"
	"github.com/cloudburrow/cloudburrow/internal/cmek"
	"github.com/cloudburrow/cloudburrow/internal/iamcheck"
	"github.com/cloudburrow/cloudburrow/internal/service/kms"
	"github.com/cloudburrow/cloudburrow/internal/store"
)

// The fake engine's sealed dumps: a marker file written through
// SealWriter, read back through OpenReader.
func (e *fakeEngine) DumpSealed(_ context.Context, server, dir string, dek []byte) error {
	e.record("dump-sealed " + server)
	return writeSealed(dir, "dump.sql", []byte("-- secret rows of "+server), dek)
}

func (e *fakeEngine) LoadSealed(_ context.Context, server, dir string, dek []byte) error {
	b, err := readSealed(dir, "dump.sql", dek)
	if err != nil {
		return err
	}
	if !bytes.HasPrefix(b, []byte("-- ")) {
		return io.ErrUnexpectedEOF
	}
	e.record("load-sealed " + server)
	return nil
}

func (e *fakeEngine) RecoverToSealed(_ context.Context, server string, at time.Time, dir string, dek []byte) error {
	e.record("recover-sealed " + server)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	return writeSealed(dir, "dump.sql", []byte("-- recovered"), dek)
}

func (e *fakeEngine) spec(server string) (ServerSpec, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	s, ok := e.running[server]
	return s, ok
}

// keyLoc is where the keys are: a project of their own, as a key may be in
// another project than the cluster's.
const keyLoc = "projects/key-project/locations/us-central1"

type kmsFixture struct {
	srv  *kms.Server
	key  string
	keys *cmek.Keys
}

// newKMS is an in-process Cloud KMS with key k in us-central1, which the
// AlloyDB service agent of p1 may use only once granted (grant).
func newKMS(t *testing.T) *kmsFixture {
	t.Helper()
	ctx := context.Background()
	srv := kms.NewServer(store.NewMemory())
	ring, err := srv.CreateKeyRing(ctx, &kmspb.CreateKeyRingRequest{Parent: keyLoc, KeyRingId: "ring"})
	if err != nil {
		t.Fatal(err)
	}
	key, err := srv.CreateCryptoKey(ctx, &kmspb.CreateCryptoKeyRequest{Parent: ring.GetName(), CryptoKeyId: "k",
		CryptoKey: &kmspb.CryptoKey{Purpose: kmspb.CryptoKey_ENCRYPT_DECRYPT}})
	if err != nil {
		t.Fatal(err)
	}
	check := func(_ context.Context, r iamcheck.Request) (iamcheck.Decision, error) {
		for _, p := range r.Own {
			for _, b := range p.Policy.Bindings {
				for _, m := range b.Members {
					if b.Role == "roles/cloudkms.cryptoKeyEncrypterDecrypter" && m == "serviceAccount:"+r.Signer {
						return iamcheck.Decision{Held: r.Permissions}, nil
					}
				}
			}
		}
		return iamcheck.Decision{}, nil
	}
	return &kmsFixture{srv: srv, key: key.GetName(), keys: &cmek.Keys{KMS: func() cmek.KMS { return cmek.InProcess(srv) }, Check: check}}
}

func (k *kmsFixture) grant(t *testing.T) {
	t.Helper()
	if _, err := k.srv.IAMPolicy().SetIamPolicy(context.Background(), &iampb.SetIamPolicyRequest{Resource: keyLoc + "/keyRings/ring", Policy: &iampb.Policy{
		Bindings: []*iampb.Binding{{Role: "roles/cloudkms.cryptoKeyEncrypterDecrypter", Members: []string{"serviceAccount:" + AgentOf("p1")}}}}}); err != nil {
		t.Fatal(err)
	}
}

func (k *kmsFixture) setState(t *testing.T, version string, st kmspb.CryptoKeyVersion_CryptoKeyVersionState) {
	t.Helper()
	if _, err := k.srv.UpdateCryptoKeyVersion(context.Background(), &kmspb.UpdateCryptoKeyVersionRequest{
		CryptoKeyVersion: &kmspb.CryptoKeyVersion{Name: version, State: st},
		UpdateMask:       &fieldmaskpb.FieldMask{Paths: []string{"state"}}}); err != nil {
		t.Fatal(err)
	}
}

// another makes another key of the ring.
func (k *kmsFixture) another(t *testing.T, id string) string {
	t.Helper()
	key, err := k.srv.CreateCryptoKey(context.Background(), &kmspb.CreateCryptoKeyRequest{Parent: keyLoc + "/keyRings/ring", CryptoKeyId: id,
		CryptoKey: &kmspb.CryptoKey{Purpose: kmspb.CryptoKey_ENCRYPT_DECRYPT}})
	if err != nil {
		t.Fatal(err)
	}
	return key.GetName()
}

// rotate makes a new primary version of the key, and returns its name.
func (k *kmsFixture) rotate(t *testing.T) string {
	t.Helper()
	ctx := context.Background()
	v, err := k.srv.CreateCryptoKeyVersion(ctx, &kmspb.CreateCryptoKeyVersionRequest{Parent: k.key, CryptoKeyVersion: &kmspb.CryptoKeyVersion{}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := k.srv.UpdateCryptoKeyPrimaryVersion(ctx, &kmspb.UpdateCryptoKeyPrimaryVersionRequest{Name: k.key,
		CryptoKeyVersionId: v.GetName()[strings.LastIndex(v.GetName(), "/")+1:]}); err != nil {
		t.Fatal(err)
	}
	return v.GetName()
}

func cmekCluster(key string) *alloydbpb.Cluster {
	return &alloydbpb.Cluster{NetworkConfig: &alloydbpb.Cluster_NetworkConfig{Network: network},
		InitialUser:            &alloydbpb.UserPassword{User: "postgres", Password: "pw"},
		ContinuousBackupConfig: &alloydbpb.ContinuousBackupConfig{Enabled: proto.Bool(false)},
		EncryptionConfig:       &alloydbpb.EncryptionConfig{KmsKeyName: key}}
}

// TestCMEKCreateChecksTheKey: a cluster's key must be served by this
// instance's Cloud KMS, in the cluster's location, and usable by the
// project's AlloyDB service agent; encryption_info names the version that
// wrapped the cluster's data key.
func TestCMEKCreateChecksTheKey(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t, Options{})
	k := newKMS(t)
	create := func(id, key string) error {
		_, err := f.s.CreateCluster(ctx, &alloydbpb.CreateClusterRequest{Parent: loc, ClusterId: id, Cluster: cmekCluster(key)})
		return err
	}
	if err := create("nokms", k.key); code(err) != codes.FailedPrecondition {
		t.Errorf("a key without Cloud KMS = %v, want FailedPrecondition", err)
	}
	f.s.SetKeys(k.keys)
	if err := create("away", "projects/key-project/locations/europe-west1/keyRings/ring/cryptoKeys/k"); code(err) != codes.InvalidArgument {
		t.Errorf("a key in another location = %v, want InvalidArgument", err)
	}
	if err := create("missing", keyLoc+"/keyRings/ring/cryptoKeys/none"); code(err) != codes.FailedPrecondition {
		t.Errorf("a key that does not exist = %v, want FailedPrecondition", err)
	}
	if err := create("denied", k.key); code(err) != codes.PermissionDenied || !strings.Contains(err.Error(), "kms_key_name") {
		t.Errorf("a key the agent may not use = %v, want PermissionDenied", err)
	}
	k.grant(t)
	v2 := k.rotate(t)
	op, err := f.s.CreateCluster(ctx, &alloydbpb.CreateClusterRequest{Parent: loc, ClusterId: "c1", Cluster: cmekCluster(k.key)})
	wait(t, f.s, op, err)
	c, err := f.s.GetCluster(ctx, &alloydbpb.GetClusterRequest{Name: cluster})
	if err != nil {
		t.Fatal(err)
	}
	if info := c.GetEncryptionInfo(); info.GetEncryptionType() != alloydbpb.EncryptionInfo_CUSTOMER_MANAGED_ENCRYPTION ||
		len(info.GetKmsKeyVersions()) != 1 || info.GetKmsKeyVersions()[0] != v2 {
		t.Errorf("encryption_info = %v, want the primary version %s", info, v2)
	}
	k.setState(t, v2, kmspb.CryptoKeyVersion_DISABLED)
	if err := create("off", k.key); code(err) != codes.FailedPrecondition {
		t.Errorf("a key whose primary is disabled = %v, want FailedPrecondition", err)
	}
}

// TestCMEKEncryptsTheVolumesAndBackups: the instances' servers get a volume
// key derived from the cluster's data key; a backup with a key, or an
// automated one of the cluster, is sealed with its own data key under the
// key's primary version then, and its dump is never written in the clear;
// an on-demand backup without one has Google's default encryption.
func TestCMEKEncryptsTheVolumesAndBackups(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t, Options{})
	k := newKMS(t)
	k.grant(t)
	f.s.SetKeys(k.keys)
	op, err := f.s.CreateCluster(ctx, &alloydbpb.CreateClusterRequest{Parent: loc, ClusterId: "c1", Cluster: cmekCluster(k.key)})
	wait(t, f.s, op, err)
	f.primary(t)
	spec, ok := f.eng.spec(serverName(cluster + "/instances/primary"))
	if !ok || !spec.Encrypted || len(spec.DataKey) != 32 {
		t.Fatalf("the primary's server was started with %+v, want an encrypted volume", spec)
	}
	v2 := k.rotate(t)

	plain, err := f.s.CreateBackup(ctx, &alloydbpb.CreateBackupRequest{Parent: loc, BackupId: "plain", Backup: &alloydbpb.Backup{ClusterName: cluster}})
	wait(t, f.s, plain, err)
	keyed, err := f.s.CreateBackup(ctx, &alloydbpb.CreateBackupRequest{Parent: loc, BackupId: "keyed", Backup: &alloydbpb.Backup{ClusterName: cluster,
		EncryptionConfig: &alloydbpb.EncryptionConfig{KmsKeyName: k.key}}})
	wait(t, f.s, keyed, err)
	for id, want := range map[string]alloydbpb.EncryptionInfo_Type{"plain": alloydbpb.EncryptionInfo_GOOGLE_DEFAULT_ENCRYPTION,
		"keyed": alloydbpb.EncryptionInfo_CUSTOMER_MANAGED_ENCRYPTION} {
		b, err := f.s.GetBackup(ctx, &alloydbpb.GetBackupRequest{Name: loc + "/backups/" + id})
		if err != nil {
			t.Fatal(err)
		}
		if b.GetEncryptionInfo().GetEncryptionType() != want {
			t.Errorf("backup %s's encryption_info = %v, want %v", id, b.GetEncryptionInfo(), want)
		}
		if id == "keyed" && b.GetEncryptionInfo().GetKmsKeyVersions()[0] != v2 {
			t.Errorf("the keyed backup's version = %v, want the primary at its creation, %s", b.GetEncryptionInfo().GetKmsKeyVersions(), v2)
		}
		dir := f.s.backupDir(b)
		for _, name := range []string{"dump.sql", usersFile} {
			raw, err := os.ReadFile(filepath.Join(dir, name))
			if err != nil {
				t.Fatal(err)
			}
			sealed := bytes.HasPrefix(raw, SealMagic)
			if sealed != (id == "keyed") || (id == "keyed" && (bytes.Contains(raw, []byte("secret rows")) || bytes.Contains(raw, []byte("postgres")))) {
				t.Errorf("backup %s's %s on disk is %q", id, name, raw[:min(len(raw), 40)])
			}
		}
	}
	// An automated backup takes the cluster's key when its policy has none.
	f.s.mu.Lock()
	aop, err := f.s.createBackup(loc+"/backups/auto", &alloydbpb.Backup{Type: alloydbpb.Backup_AUTOMATED, ClusterName: cluster}, "", false)
	f.s.mu.Unlock()
	wait(t, f.s, aop, err)
	if b, _ := f.s.GetBackup(ctx, &alloydbpb.GetBackupRequest{Name: loc + "/backups/auto"}); b.GetEncryptionConfig().GetKmsKeyName() != k.key ||
		b.GetEncryptionInfo().GetKmsKeyVersions()[0] != v2 {
		t.Errorf("the automated backup = %v %v, want the cluster's key at %s", b.GetEncryptionConfig(), b.GetEncryptionInfo(), v2)
	}
}

// TestCMEKDisabledKeyStopsTheCluster: while the version that wrapped the
// cluster's data key is disabled, its instances are stopped (their volumes
// closed by the Engine), the cluster is STOPPED and work on it is refused;
// enabled again, the instances start with their volume key.
func TestCMEKDisabledKeyStopsTheCluster(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t, Options{})
	k := newKMS(t)
	k.grant(t)
	f.s.SetKeys(k.keys)
	op, err := f.s.CreateCluster(ctx, &alloydbpb.CreateClusterRequest{Parent: loc, ClusterId: "c1", Cluster: cmekCluster(k.key)})
	wait(t, f.s, op, err)
	f.primary(t)
	server := serverName(cluster + "/instances/primary")
	v1 := k.key + "/cryptoKeyVersions/1"
	// A rotation does not touch the cluster: its data key stays on v1.
	k.rotate(t)
	f.s.CheckKeys(ctx)
	if c, _ := f.s.GetCluster(ctx, &alloydbpb.GetClusterRequest{Name: cluster}); c.GetState() != alloydbpb.Cluster_READY {
		t.Fatalf("after a rotation the cluster is %v", c.GetState())
	}
	k.setState(t, v1, kmspb.CryptoKeyVersion_DISABLED)
	f.s.CheckKeys(ctx)
	c, _ := f.s.GetCluster(ctx, &alloydbpb.GetClusterRequest{Name: cluster})
	in, _ := f.s.GetInstance(ctx, &alloydbpb.GetInstanceRequest{Name: cluster + "/instances/primary"})
	if c.GetState() != alloydbpb.Cluster_STOPPED || in.GetState() != alloydbpb.Instance_STOPPED {
		t.Fatalf("with the version disabled the cluster is %v and its primary %v, want STOPPED", c.GetState(), in.GetState())
	}
	if _, running := f.eng.spec(server); running || !f.eng.called("stop "+server) {
		t.Error("the primary's server was not stopped")
	}
	if _, err := f.s.CreateBackup(ctx, &alloydbpb.CreateBackupRequest{Parent: loc, BackupId: "b", Backup: &alloydbpb.Backup{ClusterName: cluster}}); code(err) != codes.FailedPrecondition {
		t.Errorf("a backup of the stopped cluster = %v", err)
	}
	if _, err := f.s.UpdateInstance(ctx, &alloydbpb.UpdateInstanceRequest{Instance: &alloydbpb.Instance{Name: cluster + "/instances/primary",
		DisplayName: "x"}, UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"display_name"}}}); code(err) != codes.FailedPrecondition {
		t.Errorf("an update of the stopped primary = %v", err)
	}
	// The state is kept: a restart of CloudBurrow does not start it.
	again, err := NewServer(filepath.Join(f.dir, "alloydb.json"), filepath.Join(f.dir, "ca.json"), Options{Engine: f.eng, BackupsDir: filepath.Join(f.dir, "backups")})
	if err != nil {
		t.Fatal(err)
	}
	again.SetKeys(k.keys)
	f.eng.mu.Lock()
	f.eng.calls = nil
	f.eng.mu.Unlock()
	again.Resume(ctx)
	if f.eng.called("start " + server) {
		t.Error("Resume started a server whose key is disabled")
	}
	k.setState(t, v1, kmspb.CryptoKeyVersion_ENABLED)
	again.CheckKeys(ctx)
	c, _ = again.GetCluster(ctx, &alloydbpb.GetClusterRequest{Name: cluster})
	in, _ = again.GetInstance(ctx, &alloydbpb.GetInstanceRequest{Name: cluster + "/instances/primary"})
	if c.GetState() != alloydbpb.Cluster_READY || in.GetState() != alloydbpb.Instance_READY {
		t.Fatalf("with the version enabled the cluster is %v and its primary %v, want READY", c.GetState(), in.GetState())
	}
	if spec, ok := f.eng.spec(server); !ok || !bytes.Equal(spec.DataKey, VolumeKey(mustOpen(t, again, cluster), server)) {
		t.Errorf("the primary was started again with %+v", spec)
	}
}

func mustOpen(t *testing.T, s *Server, name string) []byte {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	dek, err := s.openNamed(name)
	if err != nil || dek == nil {
		t.Fatalf("open %s: %v", name, err)
	}
	return dek
}

// TestCMEKRestoreNeedsTheBackupsVersion: a backup whose key version is
// disabled cannot be restored; enabled, it restores into a cluster of
// Google's default encryption unless the request gives a key, whose
// primary loads the sealed dump.
func TestCMEKRestoreNeedsTheBackupsVersion(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t, Options{})
	k := newKMS(t)
	k.grant(t)
	f.s.SetKeys(k.keys)
	op, err := f.s.CreateCluster(ctx, &alloydbpb.CreateClusterRequest{Parent: loc, ClusterId: "c1", Cluster: cmekCluster(k.key)})
	wait(t, f.s, op, err)
	f.primary(t)
	v2 := k.rotate(t)
	bop, err := f.s.CreateBackup(ctx, &alloydbpb.CreateBackupRequest{Parent: loc, BackupId: "keyed", Backup: &alloydbpb.Backup{ClusterName: cluster,
		EncryptionConfig: &alloydbpb.EncryptionConfig{KmsKeyName: k.key}}})
	wait(t, f.s, bop, err)
	restore := func(id string, enc *alloydbpb.EncryptionConfig) error {
		op, err := f.s.RestoreCluster(ctx, &alloydbpb.RestoreClusterRequest{Parent: loc, ClusterId: id,
			Cluster: &alloydbpb.Cluster{NetworkConfig: &alloydbpb.Cluster_NetworkConfig{Network: network}, EncryptionConfig: enc},
			Source:  &alloydbpb.RestoreClusterRequest_BackupSource{BackupSource: &alloydbpb.BackupSource{BackupName: loc + "/backups/keyed"}}})
		if err == nil {
			wait(t, f.s, op, nil)
		}
		return err
	}
	k.setState(t, v2, kmspb.CryptoKeyVersion_DISABLED)
	if err := restore("r1", nil); code(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), v2) {
		t.Errorf("a restore with the backup's version disabled = %v, want FailedPrecondition naming %s", err, v2)
	}
	k.setState(t, v2, kmspb.CryptoKeyVersion_ENABLED)
	if err := restore("r1", nil); err != nil {
		t.Fatal(err)
	}
	if err := restore("r2", &alloydbpb.EncryptionConfig{KmsKeyName: k.key}); err != nil {
		t.Fatal(err)
	}
	for id, want := range map[string]alloydbpb.EncryptionInfo_Type{"r1": alloydbpb.EncryptionInfo_GOOGLE_DEFAULT_ENCRYPTION,
		"r2": alloydbpb.EncryptionInfo_CUSTOMER_MANAGED_ENCRYPTION} {
		c, err := f.s.GetCluster(ctx, &alloydbpb.GetClusterRequest{Name: loc + "/clusters/" + id})
		if err != nil {
			t.Fatal(err)
		}
		if c.GetEncryptionInfo().GetEncryptionType() != want {
			t.Errorf("restored cluster %s's encryption = %v, want %v", id, c.GetEncryptionInfo(), want)
		}
	}
	pop, err := f.s.CreateInstance(ctx, &alloydbpb.CreateInstanceRequest{Parent: loc + "/clusters/r1", InstanceId: "p",
		Instance: &alloydbpb.Instance{InstanceType: alloydbpb.Instance_PRIMARY, MachineConfig: &alloydbpb.Instance_MachineConfig{CpuCount: 2}}})
	wait(t, f.s, pop, err)
	if !f.eng.called("load-sealed " + serverName(loc+"/clusters/r1/instances/p")) {
		t.Error("the restored primary did not load the sealed dump")
	}
	if spec, _ := f.eng.spec(serverName(loc + "/clusters/r1/instances/p")); spec.Encrypted {
		t.Error("a cluster restored without a key has an encrypted volume")
	}
}

// TestCMEKContinuousBackupKey: continuous backup takes the cluster's key
// unless its configuration names one; a point-in-time restore is sealed
// with it and refused while its version is disabled.
func TestCMEKContinuousBackupKey(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t, Options{})
	k := newKMS(t)
	k.grant(t)
	f.s.SetKeys(k.keys)
	c := cmekCluster(k.key)
	c.ContinuousBackupConfig = nil
	op, err := f.s.CreateCluster(ctx, &alloydbpb.CreateClusterRequest{Parent: loc, ClusterId: "c1", Cluster: c})
	wait(t, f.s, op, err)
	got, _ := f.s.GetCluster(ctx, &alloydbpb.GetClusterRequest{Name: cluster})
	if v := got.GetContinuousBackupInfo().GetEncryptionInfo().GetKmsKeyVersions(); len(v) != 1 || v[0] != k.key+"/cryptoKeyVersions/1" {
		t.Errorf("continuous backup's encryption_info = %v, want the cluster's key", got.GetContinuousBackupInfo().GetEncryptionInfo())
	}
	f.primary(t)
	other := k.another(t, "continuous")
	v2 := other + "/cryptoKeyVersions/1"
	uop, err := f.s.UpdateCluster(ctx, &alloydbpb.UpdateClusterRequest{Cluster: &alloydbpb.Cluster{Name: cluster,
		ContinuousBackupConfig: &alloydbpb.ContinuousBackupConfig{EncryptionConfig: &alloydbpb.EncryptionConfig{KmsKeyName: other}}},
		UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"continuous_backup_config"}}})
	wait(t, f.s, uop, err)
	got, _ = f.s.GetCluster(ctx, &alloydbpb.GetClusterRequest{Name: cluster})
	if v := got.GetContinuousBackupInfo().GetEncryptionInfo().GetKmsKeyVersions(); len(v) != 1 || v[0] != v2 {
		t.Errorf("after its own key, continuous backup's encryption_info = %v, want %s", got.GetContinuousBackupInfo().GetEncryptionInfo(), v2)
	}
	at := time.Now().Add(2 * time.Second)
	time.Sleep(time.Until(at) + 100*time.Millisecond)
	k.setState(t, v2, kmspb.CryptoKeyVersion_DISABLED)
	pitr := func() error {
		op, err := f.s.RestoreCluster(ctx, &alloydbpb.RestoreClusterRequest{Parent: loc, ClusterId: "pitr",
			Cluster: &alloydbpb.Cluster{NetworkConfig: &alloydbpb.Cluster_NetworkConfig{Network: network}},
			Source: &alloydbpb.RestoreClusterRequest_ContinuousBackupSource{ContinuousBackupSource: &alloydbpb.ContinuousBackupSource{
				Cluster: cluster, PointInTime: timestamppb.New(at)}}})
		if err == nil {
			wait(t, f.s, op, nil)
		}
		return err
	}
	if err := pitr(); code(err) != codes.FailedPrecondition {
		t.Errorf("a point-in-time restore with its version disabled = %v", err)
	}
	k.setState(t, v2, kmspb.CryptoKeyVersion_ENABLED)
	if err := pitr(); err != nil {
		t.Fatal(err)
	}
	if !f.eng.called("recover-sealed ") {
		t.Error("the recovery was not sealed")
	}
}

// TestSealedDumpFiles: a sealed file reads back whole across chunks, and
// one cut off, reordered or read as another file's name does not open.
func TestSealedDumpFiles(t *testing.T) {
	dek := make([]byte, 32)
	_, _ = rand.Read(dek)
	plain := bytes.Repeat([]byte("row of secret data\n"), 3*sealChunk/19+7)
	var buf bytes.Buffer
	w, err := SealWriter(&buf, dek, "db/postgres.dump")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write(plain); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(buf.Bytes(), []byte("secret")) {
		t.Fatal("the sealed file holds its plain text")
	}
	read := func(b []byte, name string) ([]byte, error) {
		r, err := OpenReader(bytes.NewReader(b), dek, name)
		if err != nil {
			return nil, err
		}
		return io.ReadAll(r)
	}
	if got, err := read(buf.Bytes(), "db/postgres.dump"); err != nil || !bytes.Equal(got, plain) {
		t.Fatalf("read back %d bytes, %v", len(got), err)
	}
	if _, err := read(buf.Bytes(), "other"); err == nil {
		t.Error("opened under another file's name")
	}
	if _, err := read(buf.Bytes()[:buf.Len()-100], "db/postgres.dump"); err == nil {
		t.Error("a cut-off file opened")
	}
	// Dropping the last chunk leaves a file that ends early.
	first := len(SealMagic) + sealSalt + 4 + sealChunk + 16
	if _, err := read(buf.Bytes()[:first], "db/postgres.dump"); err == nil {
		t.Error("a file without its last chunk opened")
	}
	// The same key and name seal two files under two keys: no nonce is
	// used twice.
	var again bytes.Buffer
	w2, _ := SealWriter(&again, dek, "db/postgres.dump")
	_, _ = w2.Write(plain)
	_ = w2.Close()
	if bytes.Equal(again.Bytes()[len(SealMagic)+sealSalt:len(SealMagic)+sealSalt+200], buf.Bytes()[len(SealMagic)+sealSalt:len(SealMagic)+sealSalt+200]) {
		t.Error("two files sealed with one key and name share their ciphertext")
	}
	var empty bytes.Buffer
	ew, _ := SealWriter(&empty, dek, "e")
	_ = ew.Close()
	if got, err := read(empty.Bytes(), "e"); err != nil || len(got) != 0 {
		t.Errorf("an empty file reads %q, %v", got, err)
	}
}

// fakeVaults is the Backup and DR Service with one backup, run1 of
// cluster, in a vault whose key is key (nil: none; keyErr: unusable).
type fakeVaults struct {
	key    []byte
	keyErr error
}

func (v *fakeVaults) AlloyDBBackup(string) (string, string, error) { return "run1", cluster, v.keyErr }
func (v *fakeVaults) AlloyDBDataSource(string) (string, error)     { return cluster, v.keyErr }
func (v *fakeVaults) AlloyDBVaultKey(string) ([]byte, error)       { return v.key, v.keyErr }
func (v *fakeVaults) RestoreStarted(string, string, string, string, string) string {
	return "job"
}
func (v *fakeVaults) RestoreFinished(string, error) {}

// TestCMEKBackupDRVaultKey (#2313): a Backup and DR backup into a vault
// with a customer-managed key is sealed with the vault's key, not the
// cluster's (Backup and DR's AlloyDB guide): its dump and users never on
// disk in the clear. A restore from it while the vault's key cannot be
// used is refused; with it, the restored primary loads the sealed dump. A
// vault without a key keeps the dump as it was.
func TestCMEKBackupDRVaultKey(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t, Options{})
	k := newKMS(t)
	k.grant(t)
	f.s.SetKeys(k.keys)
	op, err := f.s.CreateCluster(ctx, &alloydbpb.CreateClusterRequest{Parent: loc, ClusterId: "c1", Cluster: cmekCluster(k.key)})
	wait(t, f.s, op, err)
	f.primary(t)
	vk := make([]byte, 32)
	_, _ = rand.Read(vk)
	vaults := &fakeVaults{key: vk}
	f.s.SetBackupDR(vaults)
	if _, _, err := f.s.BackupDRBackup(ctx, cluster, "run1", vk); err != nil {
		t.Fatal(err)
	}
	dir := f.s.bdrDir("run1")
	for _, name := range []string{"dump.sql", usersFile} {
		raw, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.HasPrefix(raw, SealMagic) || bytes.Contains(raw, []byte("secret rows")) || bytes.Contains(raw, []byte("postgres")) {
			t.Errorf("the vault backup's %s on disk is %q", name, raw[:min(len(raw), 40)])
		}
		if _, err := readSealed(dir, name, mustOpen(t, f.s, cluster)); err == nil {
			t.Errorf("the vault backup's %s opens with the cluster's key", name)
		}
	}
	restore := func(id string) error {
		req := &alloydbpb.RestoreClusterRequest{Parent: loc, ClusterId: id,
			Cluster: &alloydbpb.Cluster{NetworkConfig: &alloydbpb.Cluster_NetworkConfig{Network: network}}}
		if err := setOverlayJSON(req, fieldBDRBackupSource, map[string]any{"backup": "projects/p1/locations/us-central1/backupVaults/v/dataSources/d/backups/b"}); err != nil {
			t.Fatal(err)
		}
		op, err := f.s.RestoreCluster(ctx, req)
		if err == nil {
			wait(t, f.s, op, nil)
		}
		return err
	}
	vaults.keyErr = apierror.FailedPrecondition("The customer-managed encryption key cannot be used")
	if err := restore("r1"); code(err) != codes.FailedPrecondition {
		t.Errorf("a restore with the vault's key unusable = %v", err)
	}
	vaults.keyErr = nil
	if err := restore("r1"); err != nil {
		t.Fatal(err)
	}
	pop, err := f.s.CreateInstance(ctx, &alloydbpb.CreateInstanceRequest{Parent: loc + "/clusters/r1", InstanceId: "p",
		Instance: &alloydbpb.Instance{InstanceType: alloydbpb.Instance_PRIMARY, MachineConfig: &alloydbpb.Instance_MachineConfig{CpuCount: 2}}})
	wait(t, f.s, pop, err)
	if !f.eng.called("load-sealed " + serverName(loc+"/clusters/r1/instances/p")) {
		t.Error("the restored primary did not load the sealed vault dump")
	}
	if _, err := f.s.GetUser(ctx, &alloydbpb.GetUserRequest{Name: loc + "/clusters/r1/users/postgres"}); err != nil {
		t.Errorf("the restored cluster's users, read from the sealed file: %v", err)
	}
	// A vault without a key: the dump as the engine writes it.
	if _, _, err := f.s.BackupDRBackup(ctx, cluster, "run2", nil); err != nil {
		t.Fatal(err)
	}
	if !f.eng.called("dump " + serverName(cluster+"/instances/primary")) {
		t.Error("a backup into a vault without a key was not a plain dump")
	}
}
