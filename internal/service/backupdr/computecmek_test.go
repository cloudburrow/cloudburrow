package backupdr

import (
	"bytes"
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/cloudburrow/cloudburrow/internal/service/compute"
)

// keyVMs is a compute.VMBackend whose storage is a string with the data
// key it is sealed with, so a test sees what a backup was sealed with and
// a restore refuses the wrong key.
type keyVMs struct {
	memVMs
	kmu  sync.Mutex
	keys map[string][]byte
}

func (m *keyVMs) open(storage string, key []byte) error {
	m.kmu.Lock()
	defer m.kmu.Unlock()
	if !bytes.Equal(m.keys[storage], key) {
		return fmt.Errorf("%s is sealed with %x, not %x", storage, m.keys[storage], key)
	}
	return nil
}

func (m *keyVMs) seal(storage string, key []byte) {
	m.kmu.Lock()
	m.keys[storage] = append([]byte(nil), key...)
	m.kmu.Unlock()
}

func (m *keyVMs) CreateDisk(ctx context.Context, d compute.DiskSpec) error {
	if d.SourceSnapshot != "" {
		if err := m.open(d.SourceSnapshot, d.SourceDataKey); err != nil {
			return err
		}
	}
	m.seal(d.Key, d.DataKey)
	return m.memVMs.CreateDisk(ctx, d)
}

func (m *keyVMs) Snapshot(ctx context.Context, d compute.DiskSpec, key string) error {
	if err := m.open(d.Key, d.DataKey); err != nil {
		return err
	}
	to := d.DataKey
	if d.SnapshotDataKey != nil {
		to = d.SnapshotDataKey
	}
	m.seal(key, to)
	return m.memVMs.Snapshot(ctx, d, key)
}

// TestComputeVMBackupSealedWithTheVaultKey (#2321): a VM's backup into a
// vault with a customer-managed key is sealed under the vault's key
// ("Compute Engine instance | Backup vault CMEK", concepts/cmek): each
// disk's snapshot has a data key of its own, wrapped by the key Backup
// and DR derives from the vault's, and only a restore given that key opens
// it. While the vault's key cannot be used the backup and the restore are
// refused FAILED_PRECONDITION; enabled again, the VM restores with the
// original data on disks of Google default encryption. A disk's backups
// keep the source disk's key, in a vault without one: a disk plan in a
// vault with a key is refused.
func TestComputeVMBackupSealedWithTheVaultKey(t *testing.T) {
	if compute.VaultSnapshotKey != VaultSnapshotKeyField || compute.VaultSnapshot != VaultSnapshotQuery {
		t.Fatalf("the vault snapshot fields differ: %q %q", compute.VaultSnapshotKey, compute.VaultSnapshot)
	}
	mem := &keyVMs{memVMs: memVMs{data: map[string]string{}}, keys: map[string][]byte{}}
	api, err := compute.New(compute.Options{VMs: mem})
	if err != nil {
		t.Fatal(err)
	}
	s := NewServer("", &fakeSQL{runs: map[string]Run{}}, "")
	kms := &fakeKMS{disabled: map[string]bool{}}
	s.UseKMS(kms)
	s.SetCompute(func() Compute { return api })
	const zone = "us-central1-a"
	op, err := api.Call("POST", "p", "zones/"+zone+"/disks", nil, map[string]any{"name": "data", "sizeGb": "10"})
	computeWait(t, api, "p", zone, op, err)
	op, err = api.Call("POST", "p", "zones/"+zone+"/instances", nil, map[string]any{"name": "vm", "machineType": "zones/" + zone + "/machineTypes/e2-small",
		"disks": []any{map[string]any{"boot": true, "initializeParams": map[string]any{"sourceImage": "projects/debian-cloud/global/images/family/debian-12"}},
			map[string]any{"source": "zones/" + zone + "/disks/data", "deviceName": "data"}},
		"networkInterfaces": []any{map[string]any{"network": "global/networks/default"}}})
	computeWait(t, api, "p", zone, op, err)
	mem.data[diskKey(t, api, "p", zone, "data")] = "original"

	key := "projects/p/locations/us-central1/keyRings/r/cryptoKeys/vault"
	if code, out := call(t, s, "POST", loc+"/backupVaults?backupVaultId=v",
		`{"backupMinimumEnforcedRetentionDuration":"86400s","encryptionConfig":{"kmsKeyName":"`+key+`"}}`); code != 200 {
		t.Fatalf("vault: %d %v", code, out)
	}
	plan := func(typ string) string {
		return strings.Replace(strings.Replace(planBody, "sqladmin.googleapis.com/Instance", "compute.googleapis.com/"+typ, 1), `,"logRetentionDays":"7"`, "", 1)
	}
	for _, typ := range []string{"Disk", "RegionDisk"} {
		if code, out := call(t, s, "POST", loc+"/backupPlans?backupPlanId=disk", plan(typ)); code != 400 || !strings.Contains(fmt.Sprint(out), key) {
			t.Errorf("a %s plan in a vault with a customer-managed key: %d %v, want 400 naming the key", typ, code, out)
		}
	}
	if code, out := call(t, s, "POST", loc+"/backupPlans?backupPlanId=instance", plan("Instance")); code != 200 {
		t.Fatalf("plan: %d %v", code, out)
	}
	if code, out := call(t, s, "POST", loc+"/backupPlanAssociations?backupPlanAssociationId=vm",
		`{"backupPlan":"projects/p/locations/us-central1/backupPlans/instance","resourceType":"compute.googleapis.com/Instance","resource":"projects/p/zones/`+zone+`/instances/vm"}`); code != 200 {
		t.Fatalf("association: %d %v", code, out)
	}
	code, op2 := call(t, s, "POST", loc+"/backupPlanAssociations/vm:triggerBackup", `{"ruleId":"daily"}`)
	if code != 200 {
		t.Fatalf("triggerBackup: %d %v", code, op2)
	}
	if out := waitOp(t, s, op2); out["error"] != nil {
		t.Fatalf("backup: %v", out["error"])
	}
	_, a := call(t, s, "GET", loc+"/backupPlanAssociations/vm", "")
	_, list := call(t, s, "GET", "/v1/"+a["dataSource"].(string)+"/backups", "")
	b := list["backups"].([]any)[0].(map[string]any)
	name := b["name"].(string)

	// Each snapshot is sealed with a data key of its own, which the
	// vault's key wraps.
	vk, err := s.VaultKeyFor(name)
	if err != nil || len(vk) != 32 {
		t.Fatalf("VaultKeyFor: %x, %v", vk, err)
	}
	s.mu.Lock()
	run := *s.st.ComputeRuns[s.st.Backups[name].RunID]
	s.mu.Unlock()
	if !run.VaultSealed || len(run.Disks) != 2 {
		t.Fatalf("the run: %+v", run)
	}
	var snapKeys [][]byte
	for _, dk := range run.Disks {
		sn, err := api.Call("GET", "p", "global/snapshots/"+dk.Snapshot, map[string][]string{VaultSnapshotQuery: {"1"}}, nil)
		if err != nil {
			t.Fatal(err)
		}
		if ek, _ := sn["snapshotEncryptionKey"].(map[string]any); ek == nil || ek["sha256"] == nil || ek["rawKey"] != nil {
			t.Errorf("snapshot %s's key: %v", dk.Snapshot, sn["snapshotEncryptionKey"])
		}
		k := mem.keys["snap-"+sn["id"].(string)]
		if len(k) != 32 || bytes.Equal(k, vk) {
			t.Errorf("snapshot %s is sealed with %x (the vault's key %x)", dk.Snapshot, k, vk)
		}
		for _, o := range snapKeys {
			if bytes.Equal(o, k) {
				t.Errorf("two snapshots share a data key")
			}
		}
		snapKeys = append(snapKeys, k)
		// Without the vault's key no disk is made from it.
		op, err := api.Call("POST", "p", "zones/"+zone+"/disks", nil, map[string]any{"name": "steal-" + dk.DeviceName, "sourceSnapshot": "global/snapshots/" + dk.Snapshot})
		if err == nil {
			_, err = api.Call("POST", "p", "zones/"+zone+"/operations/"+op["name"].(string)+"/wait", nil, nil)
		}
		if err == nil {
			t.Errorf("a disk was made from vault snapshot %s without its key", dk.Snapshot)
		}
	}

	restore := `{"computeInstanceTargetEnvironment":{"project":"p","zone":"us-central1-b"},"computeInstanceRestoreProperties":{"name":"vm2"}}`
	kms.mu.Lock()
	kms.disabled[key] = true
	kms.mu.Unlock()
	if code, out := call(t, s, "POST", "/v1/"+name+":restore", restore); code != 400 || !strings.Contains(fmt.Sprint(out), "FAILED_PRECONDITION") {
		t.Errorf("a restore with the vault's key disabled: %d %v", code, out)
	}
	if code, out := call(t, s, "POST", loc+"/backupPlanAssociations/vm:triggerBackup", `{"ruleId":"daily"}`); code != 400 || !strings.Contains(fmt.Sprint(out), key) {
		t.Errorf("a backup with the vault's key disabled: %d %v", code, out)
	}
	kms.mu.Lock()
	kms.disabled[key] = false
	kms.mu.Unlock()
	mem.data[diskKey(t, api, "p", zone, "data")] = "changed"
	code, rop := call(t, s, "POST", "/v1/"+name+":restore", restore)
	if code != 200 {
		t.Fatalf("restore: %d %v", code, rop)
	}
	if out := waitOp(t, s, rop); out["error"] != nil {
		t.Fatalf("restore: %v", out["error"])
	}
	if got := mem.data[diskKey(t, api, "p", "us-central1-b", "vm2-1")]; got != "original" {
		t.Errorf("the restored data disk holds %q", got)
	}
	if k := mem.keys[diskKey(t, api, "p", "us-central1-b", "vm2-1")]; k != nil {
		t.Errorf("the restored disk is sealed with %x, want Google default encryption", k)
	}
	// One disk of the VM's backup, restored on its own, opens too.
	code, rop = call(t, s, "POST", "/v1/"+name+":restore", `{"diskTargetEnvironment":{"project":"p","zone":"us-central1-a"},
		"diskRestoreProperties":{"name":"data3","instanceBackupSource":{"sourceDeviceName":"data"}}}`)
	if code != 200 {
		t.Fatalf("disk restore: %d %v", code, rop)
	}
	if out := waitOp(t, s, rop); out["error"] != nil {
		t.Fatalf("disk restore: %v", out["error"])
	}
	if got := mem.data[diskKey(t, api, "p", "us-central1-a", "data3")]; got != "original" {
		t.Errorf("the disk restored from the VM's backup holds %q", got)
	}
}
