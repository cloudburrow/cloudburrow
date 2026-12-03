package backupdr

import (
	"fmt"
	"testing"
)

// TestVMRestoreHAPerfAndReplicaZones2491 (#2491): a VM restore's
// instances.insert body gives a Hyperdisk Balanced High Availability disk
// its backed-up provisionedIops and provisionedThroughput, whatever
// disks[].diskSizeGb asks; its replica zones are the default ones (the
// VM's zone and the region's next) unless disks[].initializeParams
// .replicaZones (gcloud's --create-disk replica-zones) names others, which
// a zonal disk refuses.
func TestVMRestoreHAPerfAndReplicaZones2491(t *testing.T) {
	run := computeRun{Project: "p", Instance: map[string]any{"machineType": "zones/us-central1-a/machineTypes/c3-standard-4"},
		Disks: []computeDisk{
			{DeviceName: "boot", Snapshot: "s0", Type: "pd-balanced", SizeGb: 10, Boot: true},
			{DeviceName: "ha", Snapshot: "s1", Type: "hyperdisk-balanced-high-availability", SizeGb: 50,
				ReplicaZones: []string{"us-central1-a", "us-central1-f"}, ProvisionedIops: 8000, ProvisionedThroughput: 500},
		}}
	clears := restoreClearMask{instance: map[string]bool{}, disk: map[string]bool{}}
	disk := func(props map[string]any) (map[string]any, error) {
		ins, err := instanceInsert(run, props, "p", "us-central1-a", clears)
		if err != nil {
			return nil, err
		}
		return ins["disks"].([]any)[1].(map[string]any)["initializeParams"].(map[string]any), nil
	}
	ip, err := disk(map[string]any{"name": "vm"})
	if err != nil {
		t.Fatal(err)
	}
	if ip["provisionedIops"] != "8000" || ip["provisionedThroughput"] != "500" || fmt.Sprint(ip["replicaZones"]) != "[zones/us-central1-a zones/us-central1-b]" {
		t.Errorf("as backed up: %v", ip)
	}
	ip, err = disk(map[string]any{"name": "vm", "disks": []any{map[string]any{"deviceName": "ha", "diskSizeGb": "400",
		"initializeParams": map[string]any{"diskName": "big", "replicaZones": []any{"projects/p/zones/us-central1-a", "projects/p/zones/us-central1-c"}}}}})
	if err != nil {
		t.Fatal(err)
	}
	if ip["diskName"] != "big" || ip["diskSizeGb"] != "400" || ip["provisionedIops"] != "8000" || ip["provisionedThroughput"] != "500" ||
		fmt.Sprint(ip["replicaZones"]) != "[zones/us-central1-a zones/us-central1-c]" {
		t.Errorf("grown, with replica zones: %v", ip)
	}
	if _, err := disk(map[string]any{"name": "vm", "disks": []any{map[string]any{"deviceName": "boot",
		"initializeParams": map[string]any{"replicaZones": []any{"zones/us-central1-a", "zones/us-central1-c"}}}}}); err == nil {
		t.Error("replicaZones for a zonal disk: no error")
	}
}
