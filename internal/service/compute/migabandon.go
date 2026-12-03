package compute

import (
	"time"
)

// Managed instance groups' abandonInstances (#2319), zonal and regional,
// as Google documents it (instanceGroupManagers.abandonInstances,
// regionInstanceGroupManagers.abandonInstances,
// instance-groups/add-remove-vms-in-mig and gcloud compute instance-groups
// managed abandon-instances, all read 2026-11-30):
//
//   - "Flags the specified instances to be removed from the managed
//     instance group. Abandoning an instance does not delete the
//     instance": the VM keeps running, outside the group, its disks,
//     addresses and metadata kept ("the state of the VM, including
//     stateful metadata, IP addresses, and disks, remains on the instance
//     outside of the MIG", preserved-state); it leaves the group's load
//     balancers, and can't be added back to the group;
//   - "This method reduces the targetSize of the managed instance group by
//     the number of instances that you abandon";
//   - "This operation is marked as DONE when the action is scheduled even
//     if the instances have not yet been removed from the group": until
//     then listManagedInstances lists the VM with currentAction
//     ABANDONING (and targetStatus ABANDONED, "will eventually be
//     ABANDONED, i.e. dissociated from the managed instance group"); with
//     connection draining on a backend service it is removed once
//     draining ends ("up to 60 seconds after the connection draining
//     duration has elapsed");
//   - "You can specify a maximum of 1000 instances with this method per
//     request"; each must be one of the group's;
//   - it "doesn't change autoscaler settings": an autoscaled group makes
//     VMs again to its recommended size.
//
// A VM of the group's standby pool lowers the pool's target
// (targetStoppedSize or targetSuspendedSize), not targetSize, as
// deleteInstances does (#2275): targetSize counts the running VMs only.
// An abandoned VM's per-instance config is deleted, the VM keeping its
// stateful disks (not auto-deleted), IPs and metadata (migstateful.go).

// abandonDelay is how long an abandoned VM is listed ABANDONING, when no
// backend service of its group drains connections, before it leaves the
// group: Google's operation is DONE as the action is scheduled, the VM
// removed after.
var abandonDelay = 3 * time.Second

// abandonMax is the most instances one abandonInstances request takes.
const abandonMax = 1000

// abandonInstancesLocked is a manager's abandonInstances.
func (s *Server) abandonInstancesLocked(c call, l igLoc, rel string, m obj) (obj, error) {
	if n := len(strsAny(c.body["instances"])); n > abandonMax {
		return nil, invalid("Invalid value for field 'instances': you can specify at most %d instances per request, %d given.", abandonMax, n)
	}
	targets, err := s.managedTargetsLocked(c, rel)
	if err != nil {
		return nil, err
	}
	now := s.opts.Now()
	seen := map[string]bool{}
	running := 0
	for _, vm := range targets {
		if seen[vm] {
			continue
		}
		seen[vm] = true
		o := s.res[vm]
		if !dropHeldSize(m, s.poolMemberLocked(m, vm)) {
			running++
		}
		// One the group is still making is no longer its to make: the
		// VM made stays outside the group.
		dropPendingLocked(m, vm)
		// Its per-instance config is deleted; its preserved state stays on
		// the VM (preserved-state: abandoning) (#2319).
		dropStateLocked(m, vm)
		// Not stopped or suspended for the pool after its initial delay.
		delete(o, "_standby")
		delete(o, "_standbyAt")
		o["_abandoning"] = true
		if !s.beginDrainLocked(vm, o, "ABANDONING", obj{"do": "abandon"}) {
			o["_abandonAt"] = float64(now.Add(abandonDelay).UnixNano())
		}
	}
	size, _ := m["targetSize"].(float64)
	m["targetSize"] = max(0, size-float64(running))
	syncVersionSizes(m)
	_ = s.syncGroupSizeLocked(m)
	return s.done(c.project, l.scope, "abandonInstances", rel, m["id"])
}

// abandoning is whether a managed VM is being abandoned.
func abandoning(o obj) bool { return o != nil && o["_abandoning"] == true }

// finishAbandonsLocked takes the VMs being abandoned whose time has come
// out of their groups; it reports whether it took any.
func (s *Server) finishAbandonsLocked() bool {
	now := float64(s.opts.Now().UnixNano())
	did := false
	for k, o := range s.res {
		if !abandoning(o) || o["_drain"] != nil || vpcFloat(o["_abandonAt"]) > now {
			continue
		}
		s.abandonNowLocked(k, o)
		did = true
	}
	return did
}

// abandonNowLocked takes a VM out of its group: its created-by metadata
// (what makes it the group's) is removed, the rest of the VM kept as it
// is, running.
func (s *Server) abandonNowLocked(vm string, o obj) {
	// It leaves the target pools the group added it to, not those it was
	// assigned to by hand (add-remove-vms-in-mig, migtargetpools.go).
	s.leaveManagerPoolsLocked(s.res[managerOfVM(o)], vm)
	if md, ok := o["metadata"].(map[string]any); ok {
		var keep []any
		for _, it := range listOf(md["items"]) {
			if im, _ := it.(map[string]any); str(im, "key") == "created-by" {
				continue
			}
			keep = append(keep, it)
		}
		md["items"] = keep
		if keep == nil {
			delete(md, "items")
		}
		md["fingerprint"] = metadataFingerprint(keep)
	}
	for _, f := range []string{"_abandoning", "_abandonAt", "_mgrAction", "_mgrHeld", "_standby", "_standbyAt",
		"_ahSince", "_ahVerified", "_ahVerifying", "_ahWasHealthy", "_repair"} {
		delete(o, f)
	}
	s.lbChangedLocked()
}
