package main

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"cloud.google.com/go/filestore/apiv1/filestorepb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/cloudburrow/cloudburrow/internal/service/backupdr"
	"github.com/cloudburrow/cloudburrow/internal/service/filestore"
)

// vaultKMS is a Cloud KMS for a vault's key: it wraps by prefixing the
// key's name, and a disabled key refuses both ways.
type vaultKMS struct {
	mu       sync.Mutex
	disabled bool
}

func (k *vaultKMS) Encrypt(_ context.Context, key string, p []byte) ([]byte, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.disabled {
		return nil, errors.New("the key's primary version is DISABLED")
	}
	return append([]byte(key+"|"), p...), nil
}

func (k *vaultKMS) Decrypt(_ context.Context, key string, c []byte) ([]byte, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.disabled {
		return nil, errors.New("the key version is DISABLED")
	}
	p, ok := bytes.CutPrefix(c, []byte(key+"|"))
	if !ok {
		return nil, errors.New("not this key's ciphertext")
	}
	return p, nil
}

func (k *vaultKMS) set(disabled bool) {
	k.mu.Lock()
	k.disabled = disabled
	k.mu.Unlock()
}

// TestFilestoreBackupDRSealedWithTheVaultKey (#2321): a Filestore
// instance's backup into a vault with a customer-managed key is sealed
// with the key Backup and DR derives from the vault's data key
// ("Filestore instance | Backup vault CMEK", concepts/cmek). While the
// vault's key cannot be used, a backup fails and the restore is refused
// FAILED_PRECONDITION before any instance is made; with it enabled again,
// the backup restores into a new instance holding the data. A vault
// without a key keeps Google default encryption.
func TestFilestoreBackupDRSealedWithTheVaultKey(t *testing.T) {
	ctx := context.Background()
	const project = "bdr-fs-cmek"
	be := &filestore.MemoryBackend{}
	fapi, err := filestore.NewServer("", filestore.Options{Backend: be})
	if err != nil {
		t.Fatal(err)
	}
	defer fapi.Close()
	fsvc := &filestoreService{api: fapi, rest: filestore.NewRESTHandler(fapi)}
	srv := backupdr.NewServer("127.0.0.1:0", nil, "")
	kms := &vaultKMS{}
	srv.UseKMS(kms)
	useBackupDRWorkloads(srv, nil, fsvc)
	fapi.SetBackupDR(fsvc.backupDR)
	api := backupDRProvider{bdr: srv}
	do := func(method, path string, body any) map[string]any {
		t.Helper()
		out, err := api.call(ctx, srv, method, "/v1/projects/"+project+"/locations/us-central1"+path, body)
		if err != nil {
			t.Fatalf("%s %s: %v", method, path, err)
		}
		return out
	}
	waitOp := func(op map[string]any) map[string]any {
		t.Helper()
		for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
			out, err := api.call(ctx, srv, http.MethodGet, "/v1/"+str(op, "name"), nil)
			if err == nil && out["done"] == true {
				return out
			}
		}
		t.Fatalf("operation %s never finished", str(op, "name"))
		return nil
	}

	zone := "projects/" + project + "/locations/us-central1-a"
	src := zone + "/instances/files"
	op, err := fapi.CreateInstance(ctx, &filestorepb.CreateInstanceRequest{Parent: zone, InstanceId: "files",
		Instance: &filestorepb.Instance{Tier: filestorepb.Instance_ZONAL, FileShares: []*filestorepb.FileShareConfig{{Name: "vol1", CapacityGb: 1024}},
			Networks: []*filestorepb.NetworkConfig{{Network: "default"}}}})
	if err != nil {
		t.Fatal(err)
	}
	_ = op
	fsWaitReady(t, fapi, src)
	be.Write(fapi.ServerKey(src), "vol1", "original")

	key := "projects/" + project + "/locations/us-central1/keyRings/r/cryptoKeys/vault"
	rule := []any{map[string]any{"ruleId": "daily", "backupRetentionDays": 7, "standardSchedule": map[string]any{"recurrenceType": "DAILY", "timeZone": "UTC",
		"backupWindow": map[string]any{"startHourOfDay": 1, "endHourOfDay": 7}}}}
	backupOf := func(vault, encryption string) string {
		t.Helper()
		v := map[string]any{"backupMinimumEnforcedRetentionDuration": "86400s"}
		if encryption != "" {
			v["encryptionConfig"] = map[string]any{"kmsKeyName": encryption}
		}
		waitOp(do(http.MethodPost, "/backupVaults?backupVaultId="+vault, v))
		waitOp(do(http.MethodPost, "/backupPlans?backupPlanId="+vault+"-plan", map[string]any{"resourceType": backupdr.FilestoreResourceType,
			"backupVault": "projects/" + project + "/locations/us-central1/backupVaults/" + vault, "backupRules": rule}))
		waitOp(do(http.MethodPost, "/backupPlanAssociations?backupPlanAssociationId="+vault+"-a", map[string]any{"resourceType": backupdr.FilestoreResourceType,
			"backupPlan": "projects/" + project + "/locations/us-central1/backupPlans/" + vault + "-plan", "resource": src}))
		if out := waitOp(do(http.MethodPost, "/backupPlanAssociations/"+vault+"-a:triggerBackup", map[string]any{"ruleId": "daily"})); out["error"] != nil {
			t.Fatalf("the backup into %s: %v", vault, out["error"])
		}
		a := do(http.MethodGet, "/backupPlanAssociations/"+vault+"-a", nil)
		out, err := api.call(ctx, srv, http.MethodGet, "/v1/"+str(a, "dataSource")+"/backups", nil)
		if err != nil {
			t.Fatal(err)
		}
		l, _ := out["backups"].([]any)
		if len(l) != 1 {
			t.Fatalf("the backups in %s: %v", vault, out)
		}
		return str(l[0].(map[string]any), "name")
	}
	keyOf := func(before []string) []byte {
		t.Helper()
		for _, b := range be.Backups() {
			if !strings.Contains(","+strings.Join(before, ",")+",", ","+b+",") {
				return be.DataKey(b)
			}
		}
		t.Fatal("no new backup in the backend")
		return nil
	}

	before := be.Backups()
	plain := backupOf("plain", "")
	if k := keyOf(before); k != nil {
		t.Errorf("a backup into a vault without a key was sealed")
	}
	// One association protects an instance: the plain vault's ends, its
	// backup stays.
	waitOp(do(http.MethodDelete, "/backupPlanAssociations/plain-a", nil))
	before = be.Backups()
	sealed := backupOf("keyed", key)
	got := keyOf(before)
	want, err := srv.VaultKeyFor(sealed)
	if err != nil || len(want) != 32 || !bytes.Equal(got, want) {
		t.Fatalf("the backup was sealed with %x, the vault's key is %x (%v)", got, want, err)
	}

	restore := func(id, backup string) error {
		t.Helper()
		fs := &filestorepb.FileShareConfig{Name: "vol1", CapacityGb: 1024}
		if err := filestore.SetSourceBackupDR(fs, backup); err != nil {
			t.Fatal(err)
		}
		_, err := fapi.CreateInstance(ctx, &filestorepb.CreateInstanceRequest{Parent: zone, InstanceId: id,
			Instance: &filestorepb.Instance{Tier: filestorepb.Instance_ZONAL, FileShares: []*filestorepb.FileShareConfig{fs},
				Networks: []*filestorepb.NetworkConfig{{Network: "default"}}}})
		return err
	}
	kms.set(true)
	if err := restore("refused", sealed); status.Code(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), key) {
		t.Errorf("a restore with the vault's key disabled: %v, want FAILED_PRECONDITION naming the key", err)
	}
	if _, err := fapi.GetInstance(ctx, &filestorepb.GetInstanceRequest{Name: zone + "/instances/refused"}); status.Code(err) != codes.NotFound {
		t.Errorf("the refused restore made an instance: %v", err)
	}
	// The backup is refused, FAILED_PRECONDITION naming the key.
	if _, err := api.call(ctx, srv, http.MethodPost, "/v1/projects/"+project+"/locations/us-central1/backupPlanAssociations/keyed-a:triggerBackup",
		map[string]any{"ruleId": "daily"}); err == nil || !strings.Contains(err.Error(), key) {
		t.Errorf("a backup with the vault's key disabled: %v", err)
	}
	// A vault without a key does not depend on Cloud KMS.
	if err := restore("plain-copy", plain); err != nil {
		t.Errorf("a restore from a vault without a key while Cloud KMS refuses: %v", err)
	}
	kms.set(false)
	be.Write(fapi.ServerKey(src), "vol1", "changed")
	if err := restore("copy", sealed); err != nil {
		t.Fatal(err)
	}
	fsWaitReady(t, fapi, zone+"/instances/copy")
	if got := be.Read(fapi.ServerKey(zone+"/instances/copy"), "vol1"); got != "original" {
		t.Errorf("the restored share: %q, want original", got)
	}
}
