//go:build compat

package compat

import (
	"context"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	backupdr "cloud.google.com/go/backupdr/apiv1"
	"cloud.google.com/go/backupdr/apiv1/backupdrpb"
	computeapi "cloud.google.com/go/compute/apiv1"
	"cloud.google.com/go/compute/apiv1/computepb"
	rmpb "cloud.google.com/go/resourcemanager/apiv3/resourcemanagerpb"
	"google.golang.org/api/iterator"
	"google.golang.org/api/option"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"
)

// TestComputeReservationsAndBackupDRRestore3053 (#3053): Compute Engine
// reservations and Backup and DR's restore setting for them, through the
// official Compute Engine, Resource Manager, Org Policy and Backup and DR
// Go clients and gcloud, on real VMs:
//   - reservations.insert (and its documented count limit), get, list,
//     aggregatedList, resize, update, delete and IAM;
//   - a VM of the default affinity (ANY_RESERVATION) consumes a matching
//     reservation (resourceStatus.reservationConsumptionInfo, inUseCount),
//     stopping it releases the slot; a SPECIFIC_RESERVATION VM consumes the
//     reservation it names, and one more is refused "No available
//     resources in specified reservations"; a consumed specifically
//     targeted reservation can't be deleted or change how it is consumed;
//   - a shared reservation is refused until compute.sharedReservationsOwnerProjects
//     allows its owner, then a consumer project's VM consumes it by
//     projects/OWNER/reservations/NAME, and a project it is not shared
//     with is refused;
//   - Backup and DR restores a VM's backup with
//     computeInstanceRestoreProperties.reservationAffinity: the restored VM
//     consumes the specific reservation, NO_RESERVATION consumes none, a
//     reservation that does not exist fails the restore; gcloud's
//     --reservation-affinity specific --reservation does the same.
//
// covers: compute.reservations.insert, compute.reservations.get, compute.reservations.list, compute.reservations.aggregatedList, compute.reservations.resize, compute.reservations.update, compute.reservations.delete, compute.reservations.getIamPolicy, compute.reservations.setIamPolicy, compute.reservations.testIamPermissions, compute.instances.insert, compute.instances.get, compute.instances.stop, compute.instances.start, backupdr.projects.locations.backupVaults.dataSources.backups.restore
func TestComputeReservationsAndBackupDRRestore3053(t *testing.T) {
	h := New(t)
	bdrAddr, computeAddr := backupDRComputeFixture(t, h)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
	t.Cleanup(cancel)
	opts := []option.ClientOption{option.WithEndpoint("http://" + computeAddr), option.WithoutAuthentication()}
	rsv, err := computeapi.NewReservationsRESTClient(ctx, opts...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rsv.Close() })
	insts, err := computeapi.NewInstancesRESTClient(ctx, opts...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = insts.Close() })
	bdr, err := backupdr.NewRESTClient(ctx, option.WithEndpoint("http://"+bdrAddr), option.WithoutAuthentication())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = bdr.Close() })

	p := h.Project()
	const zone, region, mt = "us-central1-a", "us-central1", "e2-small"
	loc := "projects/" + p + "/locations/" + region
	sfx := strconv.FormatInt(time.Now().UnixNano()%1e9, 36)
	auto, spec, rRestore, rGcloud := "rva-"+sfx, "rvs-"+sfx, "rvr-"+sfx, "rvg-"+sfx
	vmA, vmS, vmS2 := "rva-vm-"+sfx, "rvs-vm-"+sfx, "rvs-vm2-"+sfx
	wait := func(op *computeapi.Operation, err error) error {
		t.Helper()
		if err != nil {
			return err
		}
		return op.Wait(ctx)
	}
	type vmRef struct{ project, name string }
	var vms []vmRef
	var reservations []vmRef
	t.Cleanup(func() {
		c := context.Background()
		for _, v := range vms {
			if op, err := insts.Delete(c, &computepb.DeleteInstanceRequest{Project: v.project, Zone: zone, Instance: v.name}); err == nil {
				_ = op.Wait(c)
			}
		}
		for _, r := range reservations {
			if op, err := rsv.Delete(c, &computepb.DeleteReservationRequest{Project: r.project, Zone: zone, Reservation: r.name}); err == nil {
				_ = op.Wait(c)
			}
		}
	})
	newReservation := func(project, name string, count int64, specific bool, share *computepb.ShareSettings) error {
		t.Helper()
		reservations = append(reservations, vmRef{project, name})
		return wait(rsv.Insert(ctx, &computepb.InsertReservationRequest{Project: project, Zone: zone, ReservationResource: &computepb.Reservation{
			Name: proto.String(name), SpecificReservationRequired: proto.Bool(specific), ShareSettings: share,
			SpecificReservation: &computepb.AllocationSpecificSKUReservation{Count: proto.Int64(count),
				InstanceProperties: &computepb.AllocationSpecificSKUAllocationReservedInstanceProperties{MachineType: proto.String(mt)}}}}))
	}
	newVM := func(project, name string, aff *computepb.ReservationAffinity) error {
		t.Helper()
		vms = append(vms, vmRef{project, name})
		return wait(insts.Insert(ctx, &computepb.InsertInstanceRequest{Project: project, Zone: zone, InstanceResource: &computepb.Instance{
			Name: proto.String(name), MachineType: proto.String("zones/" + zone + "/machineTypes/" + mt), ReservationAffinity: aff,
			Disks: []*computepb.AttachedDisk{{Boot: proto.Bool(true), AutoDelete: proto.Bool(true),
				InitializeParams: &computepb.AttachedDiskInitializeParams{SourceImage: proto.String("projects/debian-cloud/global/images/family/debian-12")}}},
			NetworkInterfaces: []*computepb.NetworkInterface{{Network: proto.String("global/networks/default")}}}}))
	}
	deleteVM := func(project, name string) {
		t.Helper()
		if err := wait(insts.Delete(ctx, &computepb.DeleteInstanceRequest{Project: project, Zone: zone, Instance: name})); err != nil {
			t.Errorf("delete %s: %v", name, err)
		}
	}
	consumed := func(project, name string) string {
		t.Helper()
		o, err := insts.Get(ctx, &computepb.GetInstanceRequest{Project: project, Zone: zone, Instance: name})
		if err != nil {
			t.Fatalf("instances.get %s: %v", name, err)
		}
		return o.GetResourceStatus().GetReservationConsumptionInfo().GetConsumedReservation()
	}
	get := func(project, name string) *computepb.Reservation {
		t.Helper()
		r, err := rsv.Get(ctx, &computepb.GetReservationRequest{Project: project, Zone: zone, Reservation: name})
		if err != nil {
			t.Fatalf("reservations.get %s: %v", name, err)
		}
		return r
	}
	specificAff := func(v string) *computepb.ReservationAffinity {
		return &computepb.ReservationAffinity{ConsumeReservationType: proto.String("SPECIFIC_RESERVATION"),
			Key: proto.String("compute.googleapis.com/reservation-name"), Values: []string{v}}
	}
	relOf := func(project, name string) string {
		return "projects/" + project + "/zones/" + zone + "/reservations/" + name
	}

	// Insert, its count limit, get, list, aggregatedList.
	err = wait(rsv.Insert(ctx, &computepb.InsertReservationRequest{Project: p, Zone: zone, ReservationResource: &computepb.Reservation{
		Name: proto.String("rv-big-" + sfx), SpecificReservation: &computepb.AllocationSpecificSKUReservation{Count: proto.Int64(1001),
			InstanceProperties: &computepb.AllocationSpecificSKUAllocationReservedInstanceProperties{MachineType: proto.String(mt)}}}}))
	if httpCodeOf(err) != http.StatusBadRequest || !strings.Contains(err.Error(), "Must be less than or equal to 1000") {
		t.Errorf("a count of 1001: %v, want 400 Must be less than or equal to 1000", err)
	}
	if err := newReservation(p, auto, 1, false, nil); err != nil {
		t.Fatalf("reservations.insert: %v", err)
	}
	r := get(p, auto)
	if r.GetStatus() != "READY" || r.GetSpecificReservation().GetCount() != 1 || r.GetSpecificReservation().GetInUseCount() != 0 ||
		r.GetShareSettings().GetShareType() != "LOCAL" || r.GetSpecificReservation().GetInstanceProperties().GetMachineType() != mt {
		t.Fatalf("reservation: %v", r)
	}
	found := false
	for it := rsv.List(ctx, &computepb.ListReservationsRequest{Project: p, Zone: zone}); ; {
		x, err := it.Next()
		if err == iterator.Done {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		found = found || x.GetName() == auto
	}
	if !found {
		t.Error("reservations.list lacks the reservation")
	}
	found = false
	for it := rsv.AggregatedList(ctx, &computepb.AggregatedListReservationsRequest{Project: p}); ; {
		pair, err := it.Next()
		if err == iterator.Done {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		for _, x := range pair.Value.GetReservations() {
			found = found || (pair.Key == "zones/"+zone && x.GetName() == auto)
		}
	}
	if !found {
		t.Error("reservations.aggregatedList lacks the reservation")
	}
	if pol, err := rsv.GetIamPolicy(ctx, &computepb.GetIamPolicyReservationRequest{Project: p, Zone: zone, Resource: auto}); err != nil {
		t.Errorf("reservations.getIamPolicy: %v", err)
	} else if _, err := rsv.SetIamPolicy(ctx, &computepb.SetIamPolicyReservationRequest{Project: p, Zone: zone, Resource: auto,
		ZoneSetPolicyRequestResource: &computepb.ZoneSetPolicyRequest{Policy: pol}}); err != nil {
		t.Errorf("reservations.setIamPolicy: %v", err)
	}
	if _, err := rsv.TestIamPermissions(ctx, &computepb.TestIamPermissionsReservationRequest{Project: p, Zone: zone, Resource: auto,
		TestPermissionsRequestResource: &computepb.TestPermissionsRequest{Permissions: []string{"compute.reservations.get"}}}); err != nil {
		t.Errorf("reservations.testIamPermissions: %v", err)
	}

	// ANY_RESERVATION: consumed while running.
	if err := newVM(p, vmA, nil); err != nil {
		t.Fatalf("a VM of the default affinity: %v", err)
	}
	if got := consumed(p, vmA); got != relOf(p, auto) {
		t.Errorf("%s consumes %q, want %s", vmA, got, relOf(p, auto))
	}
	if n := get(p, auto).GetSpecificReservation().GetInUseCount(); n != 1 {
		t.Errorf("inUseCount = %d, want 1", n)
	}
	if err := wait(insts.Stop(ctx, &computepb.StopInstanceRequest{Project: p, Zone: zone, Instance: vmA})); err != nil {
		t.Fatal(err)
	}
	if n := get(p, auto).GetSpecificReservation().GetInUseCount(); n != 0 || consumed(p, vmA) != "" {
		t.Errorf("stopped: inUseCount %d, the VM consumes %q", n, consumed(p, vmA))
	}
	if err := wait(insts.Start(ctx, &computepb.StartInstanceRequest{Project: p, Zone: zone, Instance: vmA})); err != nil {
		t.Fatal(err)
	}
	if n := get(p, auto).GetSpecificReservation().GetInUseCount(); n != 1 {
		t.Errorf("started again: inUseCount %d", n)
	}
	if err := wait(rsv.Resize(ctx, &computepb.ResizeReservationRequest{Project: p, Zone: zone, Reservation: auto,
		ReservationsResizeRequestResource: &computepb.ReservationsResizeRequest{SpecificSkuCount: proto.Int64(3)}})); err != nil {
		t.Fatalf("reservations.resize: %v", err)
	}
	if n := get(p, auto).GetSpecificReservation().GetCount(); n != 3 {
		t.Errorf("resized: count %d", n)
	}

	// SPECIFIC_RESERVATION.
	if err := newReservation(p, spec, 1, true, nil); err != nil {
		t.Fatal(err)
	}
	if err := newVM(p, vmS, specificAff(spec)); err != nil {
		t.Fatalf("a VM naming its reservation: %v", err)
	}
	if got := consumed(p, vmS); got != relOf(p, spec) {
		t.Errorf("%s consumes %q", vmS, got)
	}
	err = newVM(p, vmS2, specificAff(spec))
	if httpCodeOf(err) != http.StatusBadRequest || !strings.Contains(err.Error(), "No available resources in specified reservations ["+spec+"]") {
		t.Errorf("a second VM for a reservation of one: %v", err)
	}
	if err := wait(rsv.Delete(ctx, &computepb.DeleteReservationRequest{Project: p, Zone: zone, Reservation: spec})); httpCodeOf(err) != http.StatusBadRequest {
		t.Errorf("deleting a consumed specifically targeted reservation: %v, want 400", err)
	}
	err = wait(rsv.Update(ctx, &computepb.UpdateReservationRequest{Project: p, Zone: zone, Reservation: spec, Paths: proto.String("specificReservationRequired"),
		ReservationResource: &computepb.Reservation{SpecificReservationRequired: proto.Bool(false)}}))
	if httpCodeOf(err) != http.StatusBadRequest {
		t.Errorf("changing how a consumed reservation is consumed: %v, want 400", err)
	}
	deleteVM(p, vmS)
	if err := wait(rsv.Update(ctx, &computepb.UpdateReservationRequest{Project: p, Zone: zone, Reservation: spec, Paths: proto.String("specificReservationRequired"),
		ReservationResource: &computepb.Reservation{SpecificReservationRequired: proto.Bool(false)}})); err != nil {
		t.Errorf("reservations.update specificReservationRequired: %v", err)
	} else if get(p, spec).GetSpecificReservationRequired() {
		t.Error("specificReservationRequired is still true")
	}
	if err := wait(rsv.Delete(ctx, &computepb.DeleteReservationRequest{Project: p, Zone: zone, Reservation: spec})); err != nil {
		t.Errorf("reservations.delete: %v", err)
	}

	// Shared reservations, under compute.sharedReservationsOwnerProjects:
	// Resource Manager and Org Policy as the sql shard's
	// SQL_RESOURCEMANAGER (#1568).
	shardEndpoint(h, envSQLResourceManager, EnvResourceManager)
	opc := orgPolicyClients(t, h)["grpc"]
	_, _, pc := foldersClientsAt(t, h, rmOptionsAt(h.Endpoint(EnvResourceManager)))
	owner := orgPolicyProject(t, h, pc, localOrg, "rvo-")
	consumer := orgPolicyProject(t, h, pc, localOrg, "rvc-")
	outsider := orgPolicyProject(t, h, pc, localOrg, "rvx-")
	shared := "rvsh-" + sfx
	share := &computepb.ShareSettings{ShareType: proto.String("SPECIFIC_PROJECTS"),
		ProjectMap: map[string]*computepb.ShareSettingsProjectConfig{consumer: {ProjectId: proto.String(consumer)}}}
	err = newReservation(owner, shared, 1, true, share)
	if err == nil || !strings.Contains(err.Error(), "Constraint constraints/compute.sharedReservationsOwnerProjects violated for project projects/") {
		t.Errorf("a shared reservation of a project the constraint does not allow: %v", err)
	}
	op, err := pc.GetProject(ctx, &rmpb.GetProjectRequest{Name: "projects/" + owner})
	if err != nil {
		t.Fatal(err)
	}
	setOrgPolicy(t, h, opc, "projects/"+owner, "compute.sharedReservationsOwnerProjects", opValues(op.GetName()))
	if err := newReservation(owner, shared, 1, true, share); err != nil {
		t.Fatalf("a shared reservation of an allowed owner: %v", err)
	}
	if got := get(owner, shared).GetShareSettings().GetProjectMap(); got[consumer] == nil {
		t.Errorf("projectMap = %v", got)
	}
	err = newVM(outsider, "rvx-vm-"+sfx, specificAff("projects/"+owner+"/reservations/"+shared))
	if httpCodeOf(err) != http.StatusBadRequest || !strings.Contains(err.Error(), "No available resources in specified reservations") {
		t.Errorf("a project the reservation is not shared with: %v", err)
	}
	cvm := "rvc-vm-" + sfx
	if err := newVM(consumer, cvm, specificAff("projects/"+owner+"/reservations/"+shared)); err != nil {
		t.Fatalf("a consumer project's VM: %v", err)
	}
	if got := consumed(consumer, cvm); got != relOf(owner, shared) {
		t.Errorf("%s consumes %q", cvm, got)
	}
	deleteVM(consumer, cvm)

	// Backup and DR: vmA's backup restored with each affinity.
	for _, n := range []string{rRestore, rGcloud} {
		if err := newReservation(p, n, 1, true, nil); err != nil {
			t.Fatal(err)
		}
	}
	vault, plan := "rv-v-"+sfx, "rv-p-"+sfx
	t.Cleanup(func() {
		c0 := context.Background()
		if op, err := bdr.DeleteBackupPlan(c0, &backupdrpb.DeleteBackupPlanRequest{Name: loc + "/backupPlans/" + plan}); err == nil {
			_ = op.Wait(c0)
		}
		if op, err := bdr.DeleteBackupVault(c0, &backupdrpb.DeleteBackupVaultRequest{Name: loc + "/backupVaults/" + vault, Force: true}); err == nil {
			_ = op.Wait(c0)
		}
	})
	vop, err := bdr.CreateBackupVault(ctx, &backupdrpb.CreateBackupVaultRequest{Parent: loc, BackupVaultId: vault,
		BackupVault: &backupdrpb.BackupVault{BackupMinimumEnforcedRetentionDuration: durationpb.New(0)}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := vop.Wait(ctx); err != nil {
		t.Fatal(err)
	}
	ws, we := idleBackupWindow()
	pop, err := bdr.CreateBackupPlan(ctx, &backupdrpb.CreateBackupPlanRequest{Parent: loc, BackupPlanId: plan, BackupPlan: &backupdrpb.BackupPlan{
		BackupVault: loc + "/backupVaults/" + vault, ResourceType: "compute.googleapis.com/Instance",
		BackupRules: []*backupdrpb.BackupRule{{RuleId: "daily", BackupRetentionDays: 7, BackupScheduleOneof: &backupdrpb.BackupRule_StandardSchedule{
			StandardSchedule: &backupdrpb.StandardSchedule{RecurrenceType: backupdrpb.StandardSchedule_DAILY, TimeZone: "UTC",
				BackupWindow: &backupdrpb.BackupWindow{StartHourOfDay: int32(ws), EndHourOfDay: int32(we)}}}}}}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pop.Wait(ctx); err != nil {
		t.Fatal(err)
	}
	_, ib := bdrAssociateAndBackUp(ctx, t, bdr, loc, "rv-a-"+sfx, loc+"/backupPlans/"+plan, "compute.googleapis.com/Instance",
		"projects/"+p+"/zones/"+zone+"/instances/"+vmA)
	restore := func(name string, aff *backupdrpb.AllocationAffinity) error {
		t.Helper()
		vms = append(vms, vmRef{p, name})
		op, err := bdr.RestoreBackup(ctx, &backupdrpb.RestoreBackupRequest{Name: ib.GetName(),
			TargetEnvironment: &backupdrpb.RestoreBackupRequest_ComputeInstanceTargetEnvironment{
				ComputeInstanceTargetEnvironment: &backupdrpb.ComputeInstanceTargetEnvironment{Project: p, Zone: zone}},
			InstanceProperties: &backupdrpb.RestoreBackupRequest_ComputeInstanceRestoreProperties{
				ComputeInstanceRestoreProperties: &backupdrpb.ComputeInstanceRestoreProperties{Name: proto.String(name), AllocationAffinity: aff}}})
		if err != nil {
			return err
		}
		_, err = op.Wait(ctx)
		return err
	}
	typ := func(v backupdrpb.AllocationAffinity_Type) *backupdrpb.AllocationAffinity_Type { return &v }
	rs, rn, rx := "rv-rs-"+sfx, "rv-rn-"+sfx, "rv-rx-"+sfx
	if err := restore(rs, &backupdrpb.AllocationAffinity{ConsumeAllocationType: typ(backupdrpb.AllocationAffinity_SPECIFIC_RESERVATION),
		Key: proto.String("compute.googleapis.com/reservation-name"), Values: []string{rRestore}}); err != nil {
		t.Fatalf("restore with a specific reservation: %v", err)
	}
	if got := consumed(p, rs); got != relOf(p, rRestore) {
		t.Errorf("the VM restored for %s consumes %q", rRestore, got)
	}
	if err := restore(rn, &backupdrpb.AllocationAffinity{ConsumeAllocationType: typ(backupdrpb.AllocationAffinity_NO_RESERVATION)}); err != nil {
		t.Fatalf("restore with NO_RESERVATION: %v", err)
	}
	if o, err := insts.Get(ctx, &computepb.GetInstanceRequest{Project: p, Zone: zone, Instance: rn}); err != nil ||
		o.GetReservationAffinity().GetConsumeReservationType() != "NO_RESERVATION" || consumed(p, rn) != "" {
		t.Errorf("the VM restored with NO_RESERVATION: %v %v", o.GetReservationAffinity(), err)
	}
	err = restore(rx, &backupdrpb.AllocationAffinity{ConsumeAllocationType: typ(backupdrpb.AllocationAffinity_SPECIFIC_RESERVATION),
		Key: proto.String("compute.googleapis.com/reservation-name"), Values: []string{"rv-none-" + sfx}})
	if err == nil || !strings.Contains(err.Error(), "No available resources in specified reservations") {
		t.Errorf("restore for a reservation that does not exist: %v", err)
	}

	// gcloud's --reservation-affinity specific --reservation.
	g := newGcloudSession(t, h)
	rg := "rv-rg-" + sfx
	vms = append(vms, vmRef{p, rg})
	if out, err := g.run(nil, "backup-dr", "backups", "restore", "compute", ib.GetName(), "--name", rg,
		"--target-zone", zone, "--target-project", p, "--reservation-affinity", "specific", "--reservation", rGcloud, "--quiet"); err != nil {
		t.Errorf("gcloud backup-dr backups restore compute --reservation-affinity specific: %v\n%s", err, out)
	} else if got := consumed(p, rg); got != relOf(p, rGcloud) {
		t.Errorf("gcloud --reservation %s: the VM consumes %q", rGcloud, got)
	}
}
