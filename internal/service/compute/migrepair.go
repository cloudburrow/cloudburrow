package compute

import (
	"context"
	"sort"
	"strings"
)

// Managed instance group repairs (#2220, #2225), as Google documents them
// (compute/docs/instance-groups/about-repair, turn-off-vm-repairs-in-mig,
// update-on-repair, read 2026-11-28): "a MIG automatically repairs a
// failed VM in the group by recreating that VM". A VM fails through
// causes the MIG did not initiate: a crash, a Spot VM's preemption, a
// maintenance event that terminates it, or a direct action on it such as
// "stopping a VM in the group using the instances.stop method", or
// deleting it. A VM the MIG itself stopped or suspended (stopInstances,
// suspendInstances) is not repaired. Repairing an application-unhealthy
// VM is autohealing (migautoheal.go).
//
// The group's instanceLifecyclePolicy decides: defaultActionOnFailure
// REPAIR (the default) or DO_NOTHING; onFailedHealthCheck DEFAULT_ACTION
// (the default: as defaultActionOnFailure), REPAIR or DO_NOTHING, for
// autohealing; forceUpdateOnRepair NO (the default: "a MIG recreates a VM
// using the original instance template that was used to create the VM")
// or YES (the group's latest template). Repairs cannot be turned off for a
// group with an autoscaler or with VMs it stopped or suspended. With
// repairs off, "failed and unhealthy VMs stay in the group, and targetSize
// doesn't change"; health checks keep running.
//
// A repair deletes the VM and makes it again by the same name (RECREATING),
// through the creation retries of migretry.go; a VM deleted outside the
// group is made again by its name (CREATING).

// lifecycleDefaults are instanceLifecyclePolicy as a group without one
// reports it.
func lifecycleDefaults() obj {
	return obj{"defaultActionOnFailure": "REPAIR", "forceUpdateOnRepair": "NO", "onFailedHealthCheck": "DEFAULT_ACTION"}
}

var lifecycleValues = map[string][]string{
	"defaultActionOnFailure": {"REPAIR", "DO_NOTHING"},
	"forceUpdateOnRepair":    {"NO", "YES"},
	"onFailedHealthCheck":    {"DEFAULT_ACTION", "REPAIR", "DO_NOTHING"},
}

// checkLifecyclePolicy is instanceLifecyclePolicy v as insert or patch
// gives it, over cur (the group's, or the defaults): the fields given
// replace cur's.
func checkLifecyclePolicy(cur obj, v any) (obj, error) {
	out := lifecycleDefaults()
	for k, val := range cur {
		out[k] = val
	}
	if v == nil {
		return out, nil
	}
	p, ok := v.(map[string]any)
	if !ok {
		return nil, invalid("Invalid value for field 'resource.instanceLifecyclePolicy': must be an object.")
	}
	keys := make([]string, 0, len(p))
	for k := range p {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if p[k] == nil {
			continue
		}
		if k == "onRepair" {
			// A regional group's repair in another zone: NO, the default,
			// is what this machine's zones (which never lack capacity)
			// do; YES is not built.
			r, _ := p[k].(map[string]any)
			switch z, _ := r["allowChangingZone"].(string); z {
			case "", "NO":
				if z != "" {
					out["onRepair"] = obj{"allowChangingZone": "NO"}
				}
			case "YES":
				return nil, unimplemented("instanceLifecyclePolicy.onRepair.allowChangingZone YES is not served: a regional group repairs a VM in its own zone")
			default:
				return nil, invalid("Invalid value for field 'resource.instanceLifecyclePolicy.onRepair.allowChangingZone': '%v'. Must be one of [YES, NO].", r["allowChangingZone"])
			}
			continue
		}
		allowed, known := lifecycleValues[k]
		if !known {
			return nil, unimplemented("instanceLifecyclePolicy.%s is not served", k)
		}
		s, _ := p[k].(string)
		if !hasStr(allowed, s) {
			return nil, invalid("Invalid value for field 'resource.instanceLifecyclePolicy.%s': '%v'. Must be one of [%s].", k, p[k], strings.Join(allowed, ", "))
		}
		out[k] = s
	}
	return out, nil
}

// lifecycleOf is a group's instanceLifecyclePolicy, the defaults filled in.
func lifecycleOf(m obj) obj {
	out := lifecycleDefaults()
	if p, ok := m["instanceLifecyclePolicy"].(map[string]any); ok {
		for k, v := range p {
			out[k] = v
		}
	}
	return out
}

// repairsFailed is whether a group repairs its failed VMs.
func repairsFailed(m obj) bool { return str(lifecycleOf(m), "defaultActionOnFailure") != "DO_NOTHING" }

// repairsUnhealthy is whether a group autoheals: recreates the VMs its
// health check finds unhealthy.
func repairsUnhealthy(m obj) bool {
	switch str(lifecycleOf(m), "onFailedHealthCheck") {
	case "REPAIR":
		return true
	case "DO_NOTHING":
		return false
	}
	return repairsFailed(m)
}

// checkRepairsOffLocked refuses turning repairs off for a group with an
// autoscaler, or with VMs it stopped or suspended.
func (s *Server) checkRepairsOffLocked(rel string, pol obj) error {
	if str(pol, "defaultActionOnFailure") != "DO_NOTHING" {
		return nil
	}
	if a := s.autoscalerOfLocked(rel); a != nil {
		return invalid("Invalid value for field 'resource.instanceLifecyclePolicy.defaultActionOnFailure': 'DO_NOTHING'. Repairs cannot be turned off in a managed instance group with an autoscaler: '%s'.", str(a, "selfLink"))
	}
	for _, vm := range s.liveManagedLocked(rel) {
		if h := str(s.res[vm], "_mgrHeld"); h != "" {
			return invalid("Invalid value for field 'resource.instanceLifecyclePolicy.defaultActionOnFailure': 'DO_NOTHING'. Repairs cannot be turned off in a managed instance group with stopped or suspended VMs: '%s' is %s.", vm, h)
		}
	}
	return nil
}

// checkAutoscaledRepairsLocked refuses an autoscaler for a group whose
// repairs are off.
func (s *Server) checkAutoscaledRepairsLocked(target string) error {
	if m, ok := s.res[target]; ok && !repairsFailed(m) {
		return invalid("Invalid value for field 'resource.target': '%s'. A managed instance group with repairs turned off (instanceLifecyclePolicy.defaultActionOnFailure DO_NOTHING) cannot be autoscaled.", target)
	}
	return nil
}

// repairTemplateLocked is the template a repair makes vm again from: its
// own, unless the group forces updates on repair (or its own is gone).
func (s *Server) repairTemplateLocked(rel string, m obj, vm string, o obj) string {
	if str(lifecycleOf(m), "forceUpdateOnRepair") != "YES" {
		if t := instanceTemplateOf(o); t != "" {
			if _, ok := s.res[t]; ok {
				return t
			}
		}
	}
	if t := s.desiredTemplatesLocked(m, s.liveManagedLocked(rel))[vm]; t != "" {
		return t
	}
	return s.newVMTemplateLocked(rel, m)
}

// failedStatus is whether a VM's status is a failure its group repairs:
// stopped (instances.stop, a guest's shutdown, a preemption) or
// terminated by a crash.
func failedStatus(st string) bool { return st == stTerminated || st == "STOPPED" }

// repairLocked takes one repair pass over every group: each VM that failed
// is made again. It reports whether it changed anything.
func (s *Server) repairLocked() bool {
	var mgrs []string
	for k, m := range s.res {
		if strings.Contains(k, "/instanceGroupManagers/") && repairsFailed(m) {
			mgrs = append(mgrs, k)
		}
	}
	sort.Strings(mgrs)
	changed := false
	for _, rel := range mgrs {
		m := s.res[rel]
		for _, vm := range s.liveManagedLocked(rel) {
			o := s.res[vm]
			if !failedStatus(str(o, "status")) || str(o, "_mgrHeld") != "" || s.queued[vm] > 0 ||
				s.baseActionLocked(vm, o) != "NONE" || pendingEntry(m, vm) != nil {
				continue
			}
			if err := s.remakeManagedLocked(projectOfRel(rel), rel, m, vm, o, s.repairTemplateLocked(rel, m, vm, o)); err == nil {
				changed = true
			}
		}
		// A VM lost while repairs were off (deleted outside the group)
		// is made again: the group keeps its target size.
		if len(s.membersLocked(rel, m)) < int(vpcFloat(m["targetSize"])) {
			if err := s.resizeToLocked(projectOfRel(rel), rel, m); err == nil {
				changed = true
			}
		}
	}
	return changed
}

// deletedOutsideLocked is instances.delete of a VM a group made, its
// operation opRel: the group makes it again by its name once it is gone
// (DELETING, then CREATING), unless its repairs are off.
func (s *Server) deletedOutsideLocked(vm string, o obj, opRel string) {
	rel := managerOfVM(o)
	m, ok := s.res[rel]
	if !ok || o["_deleting"] == true || !repairsFailed(m) || pendingEntry(m, vm) != nil {
		return
	}
	zone, name, tpl := lastSeg(str(o, "zone")), str(o, "name"), s.repairTemplateLocked(rel, m, vm, o)
	if m["_pending"] == nil {
		m["_pending"] = map[string]any{}
	}
	pendingOf(m)[vm] = map[string]any{"zone": zone, "name": name, "action": "CREATING", "template": tpl, "inFlight": true}
	mgrAction(o, "DELETING")
	s.queued[vm]++
	go func() {
		s.waitOp(context.Background(), opRel)
		s.mu.Lock()
		defer s.mu.Unlock()
		defer func() {
			if s.queued[vm]--; s.queued[vm] <= 0 {
				delete(s.queued, vm)
			}
		}()
		cur, ok := s.res[rel]
		if !ok || pendingEntry(cur, vm) == nil {
			return
		}
		if _, taken := s.res[vm]; taken {
			dropPendingLocked(cur, vm) // its deletion failed: the VM stays
			return
		}
		s.createManagedLocked(projectOfRel(rel), rel, cur, zone, name, tpl, "CREATING")
		_ = s.saveLocked()
	}()
}

// holdLocked marks a managed VM its group stopped or suspended (verb stop
// or suspend), so it is not repaired; start and resume clear it.
func holdLocked(o obj, verb string) {
	switch verb {
	case "stop":
		o["_mgrHeld"] = "STOPPED"
	case "suspend":
		o["_mgrHeld"] = "SUSPENDED"
	default:
		delete(o, "_mgrHeld")
	}
}
