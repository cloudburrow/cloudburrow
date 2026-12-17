package backupdr

import (
	"net/http"
	"testing"
)

// TestVMRestoreInstanceEncryptionKey2568 (#2568): a VM restore's
// computeInstanceRestoreProperties.instanceEncryptionKey reaches
// instances.insert as given; without one the restored VM gets none, as a
// backup keeps none. The other settings Compute Engine does not serve yet
// stay 501.
func TestVMRestoreInstanceEncryptionKey2568(t *testing.T) {
	run := computeRun{Project: "p", Instance: map[string]any{"machineType": "zones/us-central1-a/machineTypes/e2-medium"},
		Disks: []computeDisk{{DeviceName: "boot", Snapshot: "s0", Type: "pd-balanced", SizeGb: 10, Boot: true}}}
	clears := restoreClearMask{instance: map[string]bool{}, disk: map[string]bool{}}
	const k = "projects/p/locations/us-central1/keyRings/r/cryptoKeys/vm"
	ins, err := instanceInsert(run, map[string]any{"name": "vm", "instanceEncryptionKey": map[string]any{"kmsKeyName": k}}, "p", "us-central1-a", clears)
	if err != nil {
		t.Fatal(err)
	}
	if ek, _ := ins["instanceEncryptionKey"].(map[string]any); ek["kmsKeyName"] != k {
		t.Errorf("instanceEncryptionKey = %v", ins["instanceEncryptionKey"])
	}
	for _, props := range []map[string]any{{"name": "vm"}, {"name": "vm", "instanceEncryptionKey": map[string]any{"kmsKeyName": ""}}} {
		ins, err := instanceInsert(run, props, "p", "us-central1-a", clears)
		if err != nil {
			t.Fatal(err)
		}
		if _, ok := ins["instanceEncryptionKey"]; ok {
			t.Errorf("%v: instanceEncryptionKey = %v", props, ins["instanceEncryptionKey"])
		}
	}
	_, err = instanceInsert(run, map[string]any{"name": "vm", "guestAccelerators": []any{map[string]any{"acceleratorCount": 1}}}, "p", "us-central1-a", clears)
	if httpStatus(err) != http.StatusNotImplemented {
		t.Errorf("guestAccelerators: %v, want 501", err)
	}
}
