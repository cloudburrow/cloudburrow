package main

import (
	"context"
	"strings"
	"testing"
)

// TestConsoleComputeReservations3053: Compute Engine > Reservations
// (Create reservation, the list's in-use counts, the reservation's page,
// Resize, Edit use with VM instance, Edit auto-delete time, Delete),
// Create an instance's Advanced > Reservations (automatic, a chosen
// reservation, none) and the instance's Consumed reservation, and Backup
// and DR's Restore offering the same choice.
func TestConsoleComputeReservations3053(t *testing.T) {
	ctx := context.Background()
	s := computeVMConsoleFixture(t)
	const project = "rsv"
	res := computeReservationsProvider{s}
	vms := computeInstancesProvider{s}
	if _, err := res.Create(ctx, project, map[string]string{"name": "auto", "zone": "us-central1-a", "count": "2", "machineType": "e2-small",
		"use": resUseAuto, "shareType": resShareLocal}); err != nil {
		t.Fatal(err)
	}
	if _, err := res.Create(ctx, project, map[string]string{"name": "spec", "zone": "us-central1-a", "count": "1", "machineType": "e2-medium",
		"use": resUseSpecific, "description": "for one VM", "serviceShare": resSvcShare}); err != nil {
		t.Fatal(err)
	}
	if _, err := res.Create(ctx, project, map[string]string{"name": "bad", "zone": "us-central1-a", "count": "1001", "machineType": "e2-small"}); err == nil ||
		!strings.Contains(err.Error(), "Must be less than or equal to 1000") {
		t.Errorf("a count of 1001: %v", err)
	}
	_, fields := vms.CreateForm()
	if f := vpcField(fields, "reservations"); f == nil || f.Section != "Advanced" || f.Default != reservationAuto || len(f.Options) != 3 {
		t.Fatalf("Reservations field = %+v", f)
	}
	for name, v := range map[string]map[string]string{
		"vm-auto": {"machineType": "e2-small"},
		"vm-spec": {"machineType": "e2-medium", "reservations": reservationChoose, "reservation": "spec"},
		"vm-none": {"machineType": "e2-small", "reservations": reservationNone},
	} {
		v["name"], v["zone"] = name, "us-central1-a"
		if _, err := vms.Create(ctx, project, v); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
	}
	settle(t, s, project)
	for name, want := range map[string]string{"vm-auto": "Consumed reservation=auto", "vm-spec": "Consumed reservation=spec\nReservation affinity=Specific: spec",
		"vm-none": "Consumed reservation=—\nReservation affinity=" + reservationNone} {
		d, err := vms.Detail(ctx, project, []string{"us-central1-a", name})
		if err != nil {
			t.Fatal(err)
		}
		if p := c2139Props(d); !strings.Contains(p, want) {
			t.Errorf("%s: no %q in %s", name, want, p)
		}
	}
	l, err := res.List(ctx, project)
	if err != nil {
		t.Fatal(err)
	}
	if len(l.Items) != 2 || l.Items[0].Name != "auto" || l.Items[0].Fields["In use"] != "1" || l.Items[0].Fields["Total VMs"] != "2" ||
		l.Items[1].Fields["Consumption"] != "Specific" {
		t.Fatalf("list: %+v", l.Items)
	}
	d, err := res.Detail(ctx, project, []string{"us-central1-a", "spec"})
	if err != nil {
		t.Fatal(err)
	}
	if p := c2139Props(d); !strings.Contains(p, "VMs consuming it=vm-spec") || !strings.Contains(p, "Share with other Google Cloud services=Share") ||
		!strings.Contains(p, "Description=for one VM") {
		t.Errorf("details: %s", p)
	}
	path := []string{"us-central1-a", "auto"}
	if err := res.ActAt(ctx, project, path, "resize", map[string]string{"count": "5"}); err != nil {
		t.Fatal(err)
	}
	if err := res.ActAt(ctx, project, path, "consumption", map[string]string{"use": resUseSpecific}); err == nil {
		t.Error("changing the consumption type of a consumed reservation succeeded")
	}
	if err := res.ActAt(ctx, project, path, "autodelete", map[string]string{"enable": "true", "at": "2099-01-01T00:00:00Z"}); err != nil {
		t.Fatal(err)
	}
	d, _ = res.Detail(ctx, project, path)
	if p := c2139Props(d); !strings.Contains(p, "Number of VM instances=5") || !strings.Contains(p, "Auto-delete time=2099-01-01T00:00:00Z") {
		t.Errorf("after resize and auto-delete: %s", p)
	}
	if err := res.ActAt(ctx, project, []string{"us-central1-a", "spec"}, "delete", nil); err == nil {
		t.Error("deleting a consumed specifically targeted reservation succeeded")
	}
	if err := res.ActAt(ctx, project, path, "delete", nil); err != nil {
		t.Fatal(err)
	}
	// The reservation's Permissions tab.
	pol, err := res.GetPolicy(ctx, project, []string{"us-central1-a", "spec"})
	if err != nil {
		t.Fatal(err)
	}
	if err := res.SetPolicy(ctx, project, []string{"us-central1-a", "spec"}, pol); err != nil {
		t.Fatal(err)
	}
	if b, err := reservationAffinityBody(reservationChoose, "projects/o/reservations/r"); err != nil || b["values"].([]any)[0] != "projects/o/reservations/r" {
		t.Errorf("chosen reservation: %v %v", b, err)
	}
	if _, err := reservationAffinityBody(reservationChoose, " "); err == nil {
		t.Error("choosing no reservation succeeded")
	}
}
