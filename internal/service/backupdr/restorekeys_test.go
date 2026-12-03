package backupdr

import (
	"net/http"
	"testing"
)

func TestRestoreClearsMask1524(t *testing.T) {
	m, err := restoreClears("computeInstanceRestoreProperties.disks.*.disk_encryption_key, computeInstanceRestoreProperties.labels")
	if err != nil || !m.instance["disks.*.diskEncryptionKey"] || !m.instance["labels"] || len(m.disk) != 0 {
		t.Fatalf("instance mask: %+v %v", m, err)
	}
	if err := m.fits(true); err != nil {
		t.Errorf("an instance mask on an instance restore: %v", err)
	}
	if err := m.fits(false); httpStatus(err) != http.StatusBadRequest {
		t.Errorf("an instance mask on a disk restore: %v, want 400", err)
	}
	m, err = restoreClears("diskRestoreProperties.diskEncryptionKey")
	if err != nil || !m.disk["diskEncryptionKey"] {
		t.Fatalf("disk mask: %+v %v", m, err)
	}
	for _, bad := range []string{"name", "diskRestoreProperties.name", "computeInstanceRestoreProperties.machine_type", "foo.bar"} {
		if _, err := restoreClears(bad); httpStatus(err) != http.StatusBadRequest {
			t.Errorf("mask %q: %v, want 400", bad, err)
		}
	}
}

func TestRestoredDiskKey1524(t *testing.T) {
	const k, k2 = "projects/p/locations/us-central1/keyRings/r/cryptoKeys/a", "projects/p/locations/us-central1/keyRings/r/cryptoKeys/b"
	src := computeDisk{KMSKey: k}
	if got := restoredDiskKey(nil, src, false); got["kmsKeyName"] != k {
		t.Errorf("default: %v, want the source disk's key", got)
	}
	if got := restoredDiskKey(nil, src, true); got != nil {
		t.Errorf("cleared: %v, want Google-managed", got)
	}
	if got := restoredDiskKey(map[string]any{"kmsKeyName": k2}, src, true); got["kmsKeyName"] != k2 {
		t.Errorf("override: %v", got)
	}
	if got := restoredDiskKey(map[string]any{"kmsKeyName": ""}, computeDisk{}, false); got != nil {
		t.Errorf("an empty override of a Google-managed disk: %v", got)
	}
	if got := cryptoKeyOf(k + "/cryptoKeyVersions/3"); got != k {
		t.Errorf("cryptoKeyOf: %q", got)
	}
}

func httpStatus(err error) int {
	if e, ok := err.(*apiError); ok {
		return e.code
	}
	return 0
}
