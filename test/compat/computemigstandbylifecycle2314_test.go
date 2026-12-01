//go:build compat

package compat

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"testing"
	"time"

	computeapi "cloud.google.com/go/compute/apiv1"
	"cloud.google.com/go/compute/apiv1/computepb"
	"google.golang.org/protobuf/proto"
)

// TestComputeMIGStandbyLifecycle2314 (#2314), the official compute/apiv1
// REST client against a running instance: listManagedInstances'
// targetStatus and currentAction, and the group's status and sizes,
// polled every quarter second through a standby pool's whole lifecycle,
// as Google documents it (all read 2026-11-30):
// suspended-and-stopped-vms-in-mig ("a new VM is created with the
// intended target state of SUSPENDED or TERMINATED"; "the MIG creates new
// VMs, waits until the VMs are initialized, and then suspends or stops
// the VMs"), accelerate-mig-scale-out-with-standby-pools (initialDelaySec;
// a scale out resumes suspended VMs, then starts stopped ones, then
// replenishes the pool), and the v1 ManagedInstance targetStatus enum
// (RUNNING, STOPPED "will eventually reach status TERMINATED", SUSPENDED,
// DELETED "will eventually be DELETED"; "the instance group manager will
// not be identified as stable till each managed instance reaches its
// targetStatus") and currentAction enum.
//
// A zonal group of targetSize 0, targetStoppedSize 1, targetSuspendedSize
// 1 and SCALE_OUT_POOL with initialDelaySec 20 must be seen, in turn:
// being made (PROVISIONING or STAGING, targetStatus STOPPED / SUSPENDED,
// CREATING, the group not stable, targetSize 0); through the initial delay
// (RUNNING, STOPPING / SUSPENDING, not stable;
// UNVERIFIED, re-read 2026-11-30 (suspended-and-stopped-vms-in-mig):
// Google lists no VM in its delay, the emulator's behaviour kept); at rest (TERMINATED / SUSPENDED, NONE, stable, instanceGroups.get
// size 2). A resize to 2 takes both into the running VMs (the suspended
// VM resumed, the stopped one started: targetStatus RUNNING, by name) and
// must be seen making the pool's two replacements, CREATING with
// targetStatus STOPPED / SUSPENDED, the group not stable; then everything
// at rest, sizes 2, 1, 1, instanceGroups.get size 4. targetSuspendedSize 0
// deletes the suspended pool VM; then at rest, sizes 2, 1, 0, size 3.
//
// Every listing, at every step, is checked: DELETING has targetStatus
// DELETED; STARTING and RESUMING RUNNING; STOPPING STOPPED; SUSPENDING
// SUSPENDED; a VM being made for the pool CREATING; while targetSize is 0
// no VM is to run; and a group stable when read has every VM it then
// lists at its targetStatus with no action (no request changes the group
// between the two reads). The transient states (being stopped or
// suspended, STARTING, RESUMING, DELETING) are checked whenever a poll
// sees them and logged; a real VM may pass through them between polls.
// covers: compute.instanceGroupManagers.insert, compute.instanceGroupManagers.get, compute.instanceGroupManagers.patch, compute.instanceGroupManagers.resize, compute.instanceGroupManagers.listManagedInstances, compute.instanceGroupManagers.delete, compute.instanceGroups.get
func TestComputeMIGStandbyLifecycle2314(t *testing.T) {
	h := New(t)
	opts := computeOpts(t, h) // skips without CLOUDBURROW_TEST_COMPUTE
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Minute)
	t.Cleanup(cancel)
	project, zone := h.Project(), "us-central1-a"
	tpls, err := computeapi.NewInstanceTemplatesRESTClient(ctx, opts...)
	if err != nil {
		t.Fatal(err)
	}
	igms, err := computeapi.NewInstanceGroupManagersRESTClient(ctx, opts...)
	if err != nil {
		t.Fatal(err)
	}
	igs, err := computeapi.NewInstanceGroupsRESTClient(ctx, opts...)
	if err != nil {
		t.Fatal(err)
	}
	sfx := time.Now().UnixNano() % 1e6
	tpl, name := fmt.Sprintf("sbl-t-%d", sfx), fmt.Sprintf("sbl-%d", sfx)
	do := func(what string, op *computeapi.Operation, err error) {
		t.Helper()
		if err != nil {
			t.Fatalf("%s: %v", what, err)
		}
		if err := op.Wait(ctx); err != nil {
			t.Fatalf("%s: %v", what, err)
		}
	}
	groupTemplate(t, ctx, tpls, project, tpl, "")
	op, err := igms.Insert(ctx, &computepb.InsertInstanceGroupManagerRequest{Project: project, Zone: zone,
		InstanceGroupManagerResource: &computepb.InstanceGroupManager{Name: proto.String(name), BaseInstanceName: proto.String(name),
			InstanceTemplate: proto.String("global/instanceTemplates/" + tpl), TargetSize: proto.Int32(0),
			TargetStoppedSize: proto.Int32(1), TargetSuspendedSize: proto.Int32(1),
			StandbyPolicy: &computepb.InstanceGroupManagerStandbyPolicy{Mode: proto.String("SCALE_OUT_POOL"), InitialDelaySec: proto.Int32(20)}}})
	do("the group", op, err)
	t.Cleanup(func() {
		c := context.Background()
		if op, err := igms.Delete(c, &computepb.DeleteInstanceGroupManagerRequest{Project: project, Zone: zone, InstanceGroupManager: name}); err == nil {
			_ = op.Wait(c)
		}
	})

	atStatus := map[string]string{"RUNNING": "RUNNING", "STOPPED": "TERMINATED", "SUSPENDED": "SUSPENDED"}
	actionTarget := map[string]string{"DELETING": "DELETED", "STARTING": "RUNNING", "RESUMING": "RUNNING", "STOPPING": "STOPPED", "SUSPENDING": "SUSPENDED"}
	noRunning := true
	seen := map[string]bool{} // the states the polls saw, for the log
	type snap struct {
		g  *computepb.InstanceGroupManager
		ms map[string]*computepb.ManagedInstance
	}
	// poll reads the group, then lists its VMs, and checks both against
	// the lifecycle.
	poll := func() snap {
		t.Helper()
		g, err := igms.Get(ctx, &computepb.GetInstanceGroupManagerRequest{Project: project, Zone: zone, InstanceGroupManager: name})
		if err != nil {
			t.Fatalf("get: %v", err)
		}
		ms := map[string]*computepb.ManagedInstance{}
		it := igms.ListManagedInstances(ctx, &computepb.ListManagedInstancesInstanceGroupManagersRequest{Project: project, Zone: zone, InstanceGroupManager: name})
		for {
			mi, err := it.Next()
			if err != nil {
				break
			}
			ms[mi.GetName()] = mi
		}
		for n, mi := range ms {
			st, ts, act := mi.GetInstanceStatus(), mi.GetTargetStatus(), mi.GetCurrentAction()
			making := st == "" || st == "PROVISIONING" || st == "STAGING"
			if want := actionTarget[act]; want != "" && ts != want {
				t.Fatalf("%s (%s) %s: targetStatus %s, want %s", n, st, act, ts, want)
			}
			if noRunning && ts == "RUNNING" {
				t.Fatalf("%s (%s, %s): targetStatus RUNNING in a group of targetSize 0", n, st, act)
			}
			if making && (ts == "STOPPED" || ts == "SUSPENDED") && act != "CREATING" {
				t.Fatalf("%s being made for the pool (%s): currentAction %s, want CREATING", n, st, act)
			}
			if g.GetStatus().GetIsStable() && (act != "NONE" || st != atStatus[ts]) {
				t.Fatalf("the group stable while %s is %s, %s with targetStatus %s", n, st, act, ts)
			}
			seen[fmt.Sprintf("%s %s %s", st, act, ts)] = true
		}
		return snap{g, ms}
	}
	// until polls every quarter second until ok, at most d.
	until := func(what string, d time.Duration, ok func(snap) bool) snap {
		t.Helper()
		deadline := time.Now().Add(d)
		for {
			s := poll()
			if ok(s) {
				return s
			}
			if time.Now().After(deadline) {
				t.Fatalf("%s: not after %s; last %s", what, d, describeMIG2314(s.g, s.ms))
			}
			time.Sleep(250 * time.Millisecond)
		}
	}
	// count is a snapshot's VMs that are as want has them, by targetStatus.
	count := func(s snap, want func(*computepb.ManagedInstance) bool) map[string]int {
		out := map[string]int{}
		for _, mi := range s.ms {
			if want(mi) {
				out[mi.GetTargetStatus()]++
			}
		}
		return out
	}
	atRest := func(n int) func(snap) bool {
		return func(s snap) bool {
			if len(s.ms) != n || !s.g.GetStatus().GetIsStable() {
				return false
			}
			for _, mi := range s.ms {
				if mi.GetCurrentAction() != "NONE" || mi.GetInstanceStatus() != atStatus[mi.GetTargetStatus()] {
					return false
				}
			}
			return true
		}
	}
	sizes := func(what string, s snap, size, stopped, suspended int32) {
		t.Helper()
		if g := s.g; g.GetTargetSize() != size || g.GetTargetStoppedSize() != stopped || g.GetTargetSuspendedSize() != suspended {
			t.Fatalf("%s: targetSize %d, targetStoppedSize %d, targetSuspendedSize %d; want %d, %d, %d", what, g.GetTargetSize(), g.GetTargetStoppedSize(), g.GetTargetSuspendedSize(), size, stopped, suspended)
		}
		by := count(s, func(*computepb.ManagedInstance) bool { return true })
		if by["RUNNING"] != int(size) || by["STOPPED"] != int(stopped) || by["SUSPENDED"] != int(suspended) {
			t.Fatalf("%s: VMs by targetStatus %v; want %d, %d, %d", what, by, size, stopped, suspended)
		}
		ig, err := igs.Get(ctx, &computepb.GetInstanceGroupRequest{Project: project, Zone: zone, InstanceGroup: name})
		if err != nil || ig.GetSize() != size+stopped+suspended {
			t.Fatalf("%s: instanceGroups.get size %d (%v), want %d", what, ig.GetSize(), err, size+stopped+suspended)
		}
	}

	// Being made: the pool's VMs PROVISIONING or STAGING, targetStatus
	// STOPPED and SUSPENDED, CREATING (#2314: they were RUNNING).
	s := until("the pool VMs listed being made", 3*time.Minute, func(s snap) bool {
		c := count(s, func(mi *computepb.ManagedInstance) bool {
			st := mi.GetInstanceStatus()
			return (st == "" || st == "PROVISIONING" || st == "STAGING") && mi.GetCurrentAction() == "CREATING"
		})
		return c["STOPPED"]+c["SUSPENDED"] >= 1
	})
	if s.g.GetStatus().GetIsStable() || s.g.GetTargetSize() != 0 || s.g.GetTargetStoppedSize() != 1 || s.g.GetTargetSuspendedSize() != 1 {
		t.Fatalf("being made: %s", describeMIG2314(s.g, s.ms))
	}
	// Through the initial delay: RUNNING, to be stopped and suspended.
	s = until("a pool VM running through its initial delay", 10*time.Minute, func(s snap) bool {
		c := count(s, func(mi *computepb.ManagedInstance) bool {
			return mi.GetInstanceStatus() == "RUNNING" && mi.GetCurrentAction() == poolAction2314(mi.GetTargetStatus())
		})
		return c["STOPPED"]+c["SUSPENDED"] >= 1
	})
	if s.g.GetStatus().GetIsStable() {
		t.Fatalf("through the initial delay: the group stable: %s", describeMIG2314(s.g, s.ms))
	}
	// At rest: stopped and suspended, the group stable.
	s = until("the pool at rest", 10*time.Minute, atRest(2))
	sizes("at rest", s, 0, 1, 1)
	var stopped, suspended string
	for n, mi := range s.ms {
		switch mi.GetTargetStatus() {
		case "STOPPED":
			stopped = n
		case "SUSPENDED":
			suspended = n
		}
	}

	// A scale out of 2 takes both pool VMs by name and makes the pool
	// two new VMs, CREATING with their pool's targetStatus.
	noRunning = false
	op, err = igms.Resize(ctx, &computepb.ResizeInstanceGroupManagerRequest{Project: project, Zone: zone, InstanceGroupManager: name, Size: 2})
	do("resize to 2", op, err)
	s = until("the pool's replacements listed being made", 3*time.Minute, func(s snap) bool {
		c := count(s, func(mi *computepb.ManagedInstance) bool {
			return mi.GetName() != stopped && mi.GetName() != suspended && mi.GetCurrentAction() == "CREATING"
		})
		return c["STOPPED"]+c["SUSPENDED"] >= 1 && s.ms[stopped].GetTargetStatus() == "RUNNING" && s.ms[suspended].GetTargetStatus() == "RUNNING"
	})
	if s.g.GetStatus().GetIsStable() || s.g.GetTargetSize() != 2 || s.g.GetTargetStoppedSize() != 1 || s.g.GetTargetSuspendedSize() != 1 {
		t.Fatalf("scaling out: %s", describeMIG2314(s.g, s.ms))
	}
	s = until("scaled out, at rest", 10*time.Minute, atRest(4))
	sizes("scaled out", s, 2, 1, 1)
	if s.ms[stopped].GetTargetStatus() != "RUNNING" || s.ms[suspended].GetTargetStatus() != "RUNNING" {
		t.Fatalf("scaled out: the pool VMs %s and %s not taken: %s", stopped, suspended, describeMIG2314(s.g, s.ms))
	}
	var replacement string
	for n, mi := range s.ms {
		if mi.GetTargetStatus() == "SUSPENDED" {
			replacement = n
		}
	}

	// The suspended pool shrunk to 0: its VM deleted (DELETING with
	// targetStatus DELETED while a poll sees it).
	op, err = igms.Patch(ctx, &computepb.PatchInstanceGroupManagerRequest{Project: project, Zone: zone, InstanceGroupManager: name,
		InstanceGroupManagerResource: &computepb.InstanceGroupManager{TargetSuspendedSize: proto.Int32(0)}})
	do("targetSuspendedSize 0", op, err)
	s = until("the suspended pool's VM deleted", 10*time.Minute, func(s snap) bool {
		_, there := s.ms[replacement]
		return !there && atRest(3)(s)
	})
	sizes("the suspended pool emptied", s, 2, 1, 0)

	var states []string
	for k := range seen {
		states = append(states, k)
	}
	sort.Strings(states)
	t.Logf("states seen (instanceStatus currentAction targetStatus): %s", strings.Join(states, "; "))
}

// poolAction2314 is the currentAction of a pool VM on its way to its
// targetStatus: STOPPING or SUSPENDING.
func poolAction2314(target string) string {
	return map[string]string{"STOPPED": "STOPPING", "SUSPENDED": "SUSPENDING"}[target]
}

// describeMIG2314 is a group's status and sizes and its VMs, for a failure.
func describeMIG2314(g *computepb.InstanceGroupManager, ms map[string]*computepb.ManagedInstance) string {
	var b strings.Builder
	fmt.Fprintf(&b, "stable %v, targetSize %d, targetStoppedSize %d, targetSuspendedSize %d;", g.GetStatus().GetIsStable(), g.GetTargetSize(), g.GetTargetStoppedSize(), g.GetTargetSuspendedSize())
	var names []string
	for n := range ms {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		mi := ms[n]
		fmt.Fprintf(&b, " %s %s/%s/%s", n, mi.GetInstanceStatus(), mi.GetCurrentAction(), mi.GetTargetStatus())
	}
	return b.String()
}
