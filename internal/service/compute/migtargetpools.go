package compute

import (
	"net/http"
	"sort"
	"strings"
)

// Managed instance groups' target pools (#2319), zonal and regional, as
// Google documents them (instanceGroupManagers and its setTargetPools and
// patch, regionInstanceGroupManagers.setTargetPools, add-remove-vms-in-mig,
// load-balancing/docs/target-pools and gcloud compute instance-groups
// managed set-target-pools and create --target-pool, all read 2026-12-02):
//
//   - targetPools[]: "The URLs for all TargetPool resources to which
//     instances in the instanceGroup field are added. The target pools
//     automatically apply to all of the instances in the managed instance
//     group." It is taken on insert, patch and setTargetPools; each pool
//     must exist and, as "all instances must reside in the same region as
//     the target pool", be of the group's region;
//   - setTargetPools "Modifies the target pools to which all instances in
//     this managed instance group are assigned ... Existing instances and
//     new instances in the group all receive these target pool settings";
//     "This operation is marked DONE when you make the request"; its
//     fingerprint is optional, a stale one refused with 412; an empty list
//     clears the pools ("To clear the set of Target Pools pass in an empty
//     list"). The regional reference alone says "Existing instances in the
//     group are not affected", against the resource's "automatically apply
//     to all of the instances": the regional group's existing VMs follow
//     too here (docs/gaps.md);
//   - deleting a VM "removes the compute instance from any target pools of
//     which they are a member";
//   - abandoning one removes it from the group's load balancers, but
//     "Target pools that were manually assigned to specific individual
//     instances are not removed": only the pools the group added it to.
//
// _poolAdds on the manager records, by pool, the VMs the group added
// (those already in the pool were assigned by hand and stay its).

// checkManagerTargetPoolsLocked is a manager's targetPools field: target
// pools of its region, by URL or partial URL, each once.
func (s *Server) checkManagerTargetPoolsLocked(project, region, field string, v any) ([]any, error) {
	if v == nil {
		return nil, nil
	}
	l, ok := v.([]any)
	if !ok {
		return nil, invalid("Invalid value for field '%s': a list of target pool URLs.", field)
	}
	x := lbCtx{project: project, scope: "regions/" + region, region: region}
	var out []any
	seen := map[string]bool{}
	for i, e := range l {
		ref, _ := e.(string)
		f := field + "[" + itoa(i) + "]"
		rel, _, err := s.lbRef(x, f, ref, "targetPools")
		if err != nil {
			return nil, err
		}
		if scopeOf(rel) != "regions/"+region {
			return nil, invalid("Invalid value for field '%s': '%s'. The target pool must be in region '%s', the group's.", f, ref, region)
		}
		if !seen[rel] {
			seen[rel] = true
			out = append(out, rel)
		}
	}
	return out, nil
}

// setManagerTargetPoolsLocked sets a manager's target pools and brings its
// VMs into them (and out of those it no longer has).
func (s *Server) setManagerTargetPoolsLocked(rel string, m obj, pools []any) {
	if len(pools) == 0 {
		delete(m, "targetPools")
	} else {
		m["targetPools"] = pools
	}
	m["fingerprint"] = newFingerprint()
	s.syncManagerPoolsLocked(rel, m)
}

// setTargetPoolsLocked is a manager's setTargetPools.
func (s *Server) setTargetPoolsLocked(c call, l igLoc, rel string, m obj) (obj, error) {
	if fp := str(c.body, "fingerprint"); fp != "" && !sameFingerprint(fp, str(m, "fingerprint")) {
		return nil, errf(http.StatusPreconditionFailed, "conditionNotMet",
			"Supplied fingerprint does not match current metadata fingerprint.")
	}
	pools, err := s.checkManagerTargetPoolsLocked(c.project, l.region, "targetPools", c.body["targetPools"])
	if err != nil {
		return nil, err
	}
	s.setManagerTargetPoolsLocked(rel, m, pools)
	return s.done(c.project, l.scope, "setTargetPools", rel, m["id"])
}

// poolAdds is a manager's record of the VMs it added, by pool.
func poolAdds(m obj) map[string]any {
	a, _ := m["_poolAdds"].(map[string]any)
	if a == nil {
		a = map[string]any{}
		m["_poolAdds"] = a
	}
	return a
}

// poolHas reports whether target pool p lists vm.
func poolHas(p obj, vm string) bool { return indexOf(strs(p, "instances"), vm) >= 0 }

// poolMemberSetLocked adds vm to target pool p, or removes it.
func (s *Server) poolMemberSetLocked(p obj, vm string, in bool) {
	have := strs(p, "instances")
	i := indexOf(have, vm)
	switch {
	case in && i < 0:
		have = append(have, vm)
	case !in && i >= 0:
		have = append(have[:i], have[i+1:]...)
	default:
		return
	}
	if len(have) == 0 {
		delete(p, "instances")
	} else {
		p["instances"] = toAny(have)
	}
	s.lbChangedLocked()
}

// joinManagerPoolsLocked adds one of a manager's VMs to its target pools.
func (s *Server) joinManagerPoolsLocked(m obj, vm string) bool {
	did := false
	adds := poolAdds(m)
	for _, pr := range strs(m, "targetPools") {
		p := s.res[pr]
		if p == nil {
			continue
		}
		// One already listed is the group's from before (a VM made again
		// by name) or was assigned by hand: left as it is.
		if poolHas(p, vm) {
			continue
		}
		s.poolMemberSetLocked(p, vm, true)
		did = true
		adds[pr] = toAny(append(strsAny(adds[pr]), vm))
	}
	return did
}

// syncManagerPoolsLocked brings a manager's VMs into its target pools, and
// takes them out of the pools it no longer has; it reports whether it
// changed any pool.
func (s *Server) syncManagerPoolsLocked(rel string, m obj) bool {
	did := false
	want := map[string]bool{}
	for _, pr := range strs(m, "targetPools") {
		want[pr] = true
	}
	adds := poolAdds(m)
	prs := make([]string, 0, len(adds))
	for pr := range adds {
		prs = append(prs, pr)
	}
	sort.Strings(prs)
	for _, pr := range prs {
		if want[pr] && s.res[pr] != nil {
			continue
		}
		if p := s.res[pr]; p != nil {
			for _, vm := range strsAny(adds[pr]) {
				if poolHas(p, vm) {
					s.poolMemberSetLocked(p, vm, false)
					did = true
				}
			}
		}
		delete(adds, pr)
	}
	if len(want) > 0 {
		for _, vm := range s.managedLocked(rel) {
			if o := s.res[vm]; o == nil || o["_deleting"] == true {
				continue
			}
			if s.joinManagerPoolsLocked(m, vm) {
				did = true
			}
		}
	}
	if len(adds) == 0 {
		delete(m, "_poolAdds")
	}
	return did
}

// leaveManagerPoolsLocked takes vm out of the target pools its manager
// added it to (abandonInstances).
func (s *Server) leaveManagerPoolsLocked(m obj, vm string) {
	if m == nil {
		return
	}
	adds, _ := m["_poolAdds"].(map[string]any)
	for pr, l := range adds {
		mine := strsAny(l)
		if !hasStr(mine, vm) {
			continue
		}
		if p := s.res[pr]; p != nil {
			s.poolMemberSetLocked(p, vm, false)
		}
		adds[pr] = toAny(without(mine, vm))
	}
}

// leaveAllPoolsLocked takes a VM a manager deletes out of every target
// pool that lists it.
func (s *Server) leaveAllPoolsLocked(m obj, vm string) {
	s.leaveManagerPoolsLocked(m, vm)
	for k, p := range s.res {
		if strings.Contains(k, "/targetPools/") && poolHas(p, vm) {
			s.poolMemberSetLocked(p, vm, false)
		}
	}
}

// syncAllManagerPoolsLocked keeps every manager's VMs in its target pools
// (VMs made again, by name, after a recreate or repair); it reports
// whether it changed any pool.
func (s *Server) syncAllManagerPoolsLocked() bool {
	did := false
	for k, m := range s.res {
		if strings.Contains(k, "/instanceGroupManagers/") && (m["targetPools"] != nil || m["_poolAdds"] != nil) {
			if s.syncManagerPoolsLocked(k, m) {
				did = true
			}
		}
	}
	return did
}
