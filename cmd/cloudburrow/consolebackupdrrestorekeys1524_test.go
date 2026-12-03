package main

import "testing"

// TestConsoleBackupDRRestoreEncryption1524: Restore's Encryption choice
// becomes the restore body's clearOverridesFieldMask or keys (#1524).
func TestConsoleBackupDRRestoreEncryption1524(t *testing.T) {
	const key = "projects/p/locations/us-central1/keyRings/r/cryptoKeys/k"
	body, props := map[string]any{}, map[string]any{}
	if err := restoreEncryption(map[string]string{"encryption": "source"}, body, props, "diskRestoreProperties", nil); err != nil || len(body)+len(props) != 0 {
		t.Errorf("Same as the source disk: %v %v %v", body, props, err)
	}
	if err := restoreEncryption(map[string]string{"encryption": "google"}, body, props, "diskRestoreProperties", nil); err != nil ||
		body["clearOverridesFieldMask"] != "diskRestoreProperties.disk_encryption_key" {
		t.Errorf("Google-managed, a disk: %v %v", body, err)
	}
	body = map[string]any{}
	if err := restoreEncryption(map[string]string{"encryption": "google"}, body, props, "computeInstanceRestoreProperties", nil); err != nil ||
		body["clearOverridesFieldMask"] != "computeInstanceRestoreProperties.disks.*.disk_encryption_key" {
		t.Errorf("Google-managed, a VM: %v %v", body, err)
	}
	if err := restoreEncryption(map[string]string{"encryption": "cmek"}, body, props, "diskRestoreProperties", nil); err == nil {
		t.Error("CMEK with no key: accepted")
	}
	props = map[string]any{}
	if err := restoreEncryption(map[string]string{"encryption": "cmek", "kmsKeyName": key}, body, props, "diskRestoreProperties", nil); err != nil {
		t.Fatal(err)
	}
	if k, _ := props["diskEncryptionKey"].(map[string]any); k["kmsKeyName"] != key {
		t.Errorf("CMEK, a disk: %v", props)
	}
	props = map[string]any{}
	if err := restoreEncryption(map[string]string{"encryption": "cmek", "kmsKeyName": key}, body, props, "computeInstanceRestoreProperties",
		[]string{"boot", "data"}); err != nil {
		t.Fatal(err)
	}
	if l, _ := props["disks"].([]any); len(l) != 2 {
		t.Errorf("CMEK, a VM: %v", props)
	}
}
