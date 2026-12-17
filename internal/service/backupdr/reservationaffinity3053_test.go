package backupdr

import (
	"net/http"
	"testing"
)

// TestVMRestoreReservationAffinity3053 (#3053): a VM restore's
// computeInstanceRestoreProperties.reservationAffinity (an
// AllocationAffinity) reaches instances.insert as Compute Engine's
// reservationAffinity; TYPE_UNSPECIFIED and none leave Compute Engine's
// default; an unknown type is refused.
func TestVMRestoreReservationAffinity3053(t *testing.T) {
	run := computeRun{Project: "p", Instance: map[string]any{"machineType": "zones/us-central1-a/machineTypes/e2-medium"},
		Disks: []computeDisk{{DeviceName: "boot", Snapshot: "s0", Type: "pd-balanced", SizeGb: 10, Boot: true}}}
	clears := restoreClearMask{instance: map[string]bool{}, disk: map[string]bool{}}
	ins, err := instanceInsert(run, map[string]any{"name": "vm", "reservationAffinity": map[string]any{"consumeReservationType": "SPECIFIC_RESERVATION",
		"key": "compute.googleapis.com/reservation-name", "values": []any{"r1"}}}, "p", "us-central1-a", clears)
	if err != nil {
		t.Fatal(err)
	}
	a, _ := ins["reservationAffinity"].(map[string]any)
	if a["consumeReservationType"] != "SPECIFIC_RESERVATION" || a["key"] != "compute.googleapis.com/reservation-name" || len(a["values"].([]any)) != 1 {
		t.Errorf("reservationAffinity = %v", ins["reservationAffinity"])
	}
	// The Go REST client's enum number: 3 is SPECIFIC_RESERVATION.
	ins, err = instanceInsert(run, map[string]any{"name": "vm", "reservationAffinity": map[string]any{"consumeReservationType": float64(3),
		"key": "compute.googleapis.com/reservation-name", "values": []any{"r"}}}, "p", "us-central1-a", clears)
	if err != nil || ins["reservationAffinity"].(map[string]any)["consumeReservationType"] != "SPECIFIC_RESERVATION" {
		t.Fatalf("numeric enum: %v %v", ins, err)
	}
	ins, err = instanceInsert(run, map[string]any{"name": "vm", "reservationAffinity": map[string]any{"consumeReservationType": "NO_RESERVATION"}}, "p", "us-central1-a", clears)
	if err != nil || ins["reservationAffinity"].(map[string]any)["consumeReservationType"] != "NO_RESERVATION" {
		t.Errorf("NO_RESERVATION: %v %v", ins["reservationAffinity"], err)
	}
	for _, props := range []map[string]any{{"name": "vm"}, {"name": "vm", "reservationAffinity": map[string]any{"consumeReservationType": "TYPE_UNSPECIFIED"}}} {
		ins, err := instanceInsert(run, props, "p", "us-central1-a", clears)
		if err != nil {
			t.Fatal(err)
		}
		if _, ok := ins["reservationAffinity"]; ok {
			t.Errorf("%v: reservationAffinity = %v", props, ins["reservationAffinity"])
		}
	}
	_, err = instanceInsert(run, map[string]any{"name": "vm", "reservationAffinity": map[string]any{"consumeReservationType": "SOME"}}, "p", "us-central1-a", clears)
	if httpStatus(err) != http.StatusBadRequest {
		t.Errorf("an unknown type: %v, want 400", err)
	}
}
