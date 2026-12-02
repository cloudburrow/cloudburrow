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
			// A regional group's repair in another zone (#2275): NO, the
			// default, keeps a repaired VM in its zone; YES lets the
			// group make it in another zone of its distribution when its
			// own cannot (checkChangingZone).
			r, _ := p[k].(map[string]any)
			switch z, _ := r["allowChangingZone"].(string); z {
			case "":
			case "NO", "YES":
				out["onRepair"] = obj{"allowChangingZone": z}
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

// checkChangingZone refuses onRepair.allowChangingZone YES where Google
// documents it does not apply (compute/docs/instance-groups/repair-vm-in-
// alternate-zone, read 2026-11-28): it is for regional groups, it needs
// forceUpdateOnRepair YES ("Update on repair must be enabled"), and the
// EVEN and ANY_SINGLE_ZONE target distribution shapes do not support it
// (BALANCED and ANY do). shape is "" for a zonal group.
func checkChangingZone(pol obj, regional bool, shape string) error {
	if !allowsChangingZone(pol) {
		return nil
	}
	const f = "Invalid value for field 'resource.instanceLifecyclePolicy.onRepair.allowChangingZone': 'YES'. "
	switch {
	case !regional:
		return invalid(f + "Repairing a VM in another zone is supported only for regional managed instance groups.")
	case str(pol, "forceUpdateOnRepair") != "YES":
		return invalid(f + "Repairing a VM in another zone requires instanceLifecyclePolicy.forceUpdateOnRepair YES.")
	case shape == "EVEN" || shape == "ANY_SINGLE_ZONE":
		return invalid(f+"Repairing a VM in another zone is not supported with the %s target distribution shape: use BALANCED or ANY.", shape)
	}
	return nil
}

// allowsChangingZone is whether a lifecycle policy lets repairs change a
// VM's zone.
func allowsChangingZone(pol obj) bool {
	r, _ := pol["onRepair"].(map[string]any)
	return str(r, "allowChangingZone") == "YES"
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
			o["_repair"] = true // it may change zone (#2275)
			if err := s.remakeManagedLocked(projectOfRel(rel), rel, m, vm, o, s.repairTemplateLocked(rel, m, vm, o)); err == nil {
				changed = true
			}
		}
		// A VM lost while repairs were off (deleted outside the group)
		// is made again: the group keeps its target size.
		if len(s.activeMembersLocked(rel, m)) < int(vpcFloat(m["targetSize"])) {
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
	if !ok || o["_deleting"] == true || abandoning(o) || !repairsFailed(m) || pendingEntry(m, vm) != nil {
		return
	}
	zone, name, tpl := lastSeg(str(o, "zone")), str(o, "name"), s.repairTemplateLocked(rel, m, vm, o)
	if m["_pending"] == nil {
		m["_pending"] = map[string]any{}
	}
	// A repair (it may change zone, #2275); a VM the group had stopped
	// or suspended is stopped or suspended again once made.
	e := map[string]any{"zone": zone, "name": name, "action": "CREATING", "template": tpl, "inFlight": true, "repair": true}
	if h := heldOf(o); h != "" {
		e["hold"] = h
	}
	pendingOf(m)[vm] = e
	mgrAction(o, "DELETING")
	s.queued[vm]++
	go func() {
		s.waitOpDone(context.Background(), opRel)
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

// changeRepairZoneLocked moves a repair the VM's zone failed to make to
// another zone of the group's distribution, when its lifecycle policy
// allows changing zone (#2275, compute/docs/instance-groups/repair-vm-in-
// alternate-zone: "If a MIG can't repair a VM in its original zone, the
// MIG can repair the VM in another zone", choosing it "based on available
// capacity and quota"). The move follows the immediate retry's failure in
// the zone, the point at which the group records the error: the VM keeps
// its name, and its instance URL names the new zone. The zone is the one
// of the group's zones not yet tried for this repair with the fewest of
// its VMs; once every zone has been tried, each is tried again.
func (s *Server) changeRepairZoneLocked(m obj, vm string, e obj) {
	if e["repair"] != true || !allowsChangingZone(lifecycleOf(m)) || str(m, "region") == "" || vpcFloat(e["zoneFailures"]) < 2 {
		return
	}
	if _, exists := s.res[vm]; exists {
		return
	}
	if s.zonePinnedLocked(m, vm) {
		return // its stateful disks are of its zone (#2319)
	}
	project, name, cur := projectOfRel(vm), str(e, "name"), str(e, "zone")
	tried := strsAny(e["triedZones"])
	if !hasStr(tried, cur) {
		tried = append(tried, cur)
	}
	free := func(z string) bool {
		to := zoneRel(project, z, "instances", name)
		_, taken := s.res[to]
		return z != cur && !taken && pendingEntry(m, to) == nil
	}
	var cands []string
	for _, z := range managerZones(m) {
		if free(z) && !hasStr(tried, z) {
			cands = append(cands, z)
		}
	}
	if len(cands) == 0 {
		// Every zone tried: start the round again from this one.
		tried = []string{cur}
		for _, z := range managerZones(m) {
			if free(z) {
				cands = append(cands, z)
			}
		}
	}
	if len(cands) == 0 {
		return
	}
	count := map[string]int{}
	for _, mv := range s.membersLocked(str(m, "selfLink"), m) {
		count[zoneOfRel(mv)]++
	}
	best := cands[0]
	for _, z := range cands[1:] {
		if count[z] < count[best] {
			best = z
		}
	}
	to := zoneRel(project, best, "instances", name)
	var tl []any
	for _, z := range append(tried, best) {
		tl = append(tl, z)
	}
	e["zone"], e["triedZones"], e["zoneFailures"] = best, tl, 0.0
	delete(e, "op")
	p := pendingOf(m)
	delete(p, vm)
	p[to] = map[string]any(e)
}
