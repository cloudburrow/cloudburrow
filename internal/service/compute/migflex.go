package compute

import (
	"math"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Managed instance groups' instance flexibility, target distribution
// shapes and target size policy (#2319).
//
// Instance flexibility, as compute/docs/instance-groups/about-instance-
// flexibility, configure-instance-flexibility and instanceGroupManagers
// (instanceFlexibilityPolicy, ManagedInstance.propertiesFromFlexibilityPolicy)
// document it (read 2026-12-02):
//
//   - instanceFlexibilityPolicy.instanceSelections names selections of
//     machine types, each with a rank ("Lower number means higher
//     preference", 0 when omitted). "The instanceSelections.machineTypes
//     field overrides the machineType field in your instance template."
//   - "Zonal MIGs don't support instance flexibility", nor does the EVEN
//     target distribution shape; "You must specify unique machine types
//     across all instance selections". Nor do canary updates (two
//     versions), automatic (PROACTIVE) updates of VM configuration, or
//     stopping and suspending VMs (a standby pool, stopInstances,
//     suspendInstances).
//   - A new VM gets the most preferred machine type, falling back to the
//     next "based on availability": here a type whose creation fails is
//     left for the next in rank order at the group's next attempt.
//     Existing VMs keep their type when the selections change; a VM made
//     again (recreate, repair) keeps it too, unless a repair with
//     instanceLifecyclePolicy.forceUpdateOnRepair YES, which picks again.
//   - listManagedInstances gives each VM's propertiesFromFlexibilityPolicy
//     .machineType; a scale in deletes the lower-ranked types first.
//   - Patch replaces a named selection whole ("you must always specify all
//     instance selection properties"); a selection set to null is removed.
//
// Not served (501): a selection's minCpuPlatform other than AUTOMATIC (VMs
// here have no CPU platform: cpuPlatform is "Unknown CPU Platform") and
// its disks overrides (#2319, docs/gaps.md).
//
// Target distribution shapes (regional-mig-distribution-shape, read
// 2026-12-02): patch changes distributionPolicy.targetShape ("After you
// choose specific zones during creation, you can't change or update the
// zones later", so a different zone list is refused); EVEN keeps retrying
// a VM in its zone, BALANCED and ANY make it in another zone of the
// distribution once its zone has failed it twice, and ANY_SINGLE_ZONE,
// before it has any VM, moves all of its VMs to another zone; a scale in
// of a BALANCED, ANY or ANY_SINGLE_ZONE group deletes the VMs that are not
// running first.
//
// The target size policy (targetSizePolicy.mode, gcloud
// --target-size-policy-mode): INDIVIDUAL (the default) makes the VMs it
// can and retries the rest; BULK "creates VMs all at once. If the MIG
// cannot create any VM to meet the specified size, then the MIG waits
// until the resources become available to create all VMs": a VM of a
// scale out failing, the VMs of that scale out already made are deleted
// and retried with it. status.bulkInstanceOperation.inProgress is true
// while a scale out is under way, lastProgressCheck its time and last
// errors.

// flexSelections are a manager's instance selections, nil for none.
func flexSelections(m obj) obj {
	sel := objOf(objOf(m["instanceFlexibilityPolicy"])["instanceSelections"])
	if len(sel) == 0 {
		return nil
	}
	return sel
}

// flexOrder are a manager's flexible machine types, most preferred first:
// by rank, then selection name, then as listed.
func flexOrder(m obj) []string {
	sel := flexSelections(m)
	names := sortedKeys(sel)
	sort.SliceStable(names, func(i, j int) bool {
		return vpcFloat(objOf(sel[names[i]])["rank"]) < vpcFloat(objOf(sel[names[j]])["rank"])
	})
	var out []string
	for _, n := range names {
		for _, mt := range strsAny(objOf(sel[n])["machineTypes"]) {
			if !hasStr(out, lastSeg(mt)) {
				out = append(out, lastSeg(mt))
			}
		}
	}
	return out
}

// flexRank is machine type mt's rank in a manager's selections, a large
// number when none has it.
func flexRank(m obj, mt string) float64 {
	best := math.MaxFloat64
	for _, v := range flexSelections(m) {
		for _, t := range strsAny(objOf(v)["machineTypes"]) {
			if lastSeg(t) == mt {
				best = math.Min(best, vpcFloat(objOf(v)["rank"]))
			}
		}
	}
	return best
}

// checkFlexPolicy merges an instanceFlexibilityPolicy given on insert
// (cur nil) or patch into cur: the result, nil for none.
func checkFlexPolicy(cur obj, in any) (obj, error) {
	const f = "resource.instanceFlexibilityPolicy"
	sel := obj{}
	for k, v := range objOf(objOf(cur)["instanceSelections"]) {
		sel[k] = v
	}
	if in == nil {
		return nil, nil
	}
	im, ok := in.(map[string]any)
	if !ok {
		return nil, invalid("Invalid value for field '%s': must be an object.", f)
	}
	if v, ok := im["instanceSelections"]; ok {
		if v == nil {
			sel = obj{}
		} else {
			vm, ok := v.(map[string]any)
			if !ok {
				return nil, invalid("Invalid value for field '%s.instanceSelections': must be a map.", f)
			}
			for name, sv := range vm {
				if sv == nil {
					delete(sel, name)
					continue
				}
				if err := checkName(f+".instanceSelections", name); err != nil {
					return nil, err
				}
				s, ok := sv.(map[string]any)
				if !ok {
					return nil, invalid("Invalid value for field '%s.instanceSelections[%s]': must be an object.", f, name)
				}
				out := obj{}
				for k := range s {
					switch k {
					case "machineTypes", "rank", "minCpuPlatform", "disks":
					default:
						return nil, invalid("Invalid value for field '%s.instanceSelections[%s].%s': unknown field.", f, name, k)
					}
				}
				mts := strsAny(s["machineTypes"])
				if len(mts) == 0 {
					return nil, invalid("Invalid value for field '%s.instanceSelections[%s].machineTypes': at least one machine type is required.", f, name)
				}
				var l []any
				for _, mt := range mts {
					l = append(l, lastSeg(mt))
				}
				out["machineTypes"] = l
				if r, ok := s["rank"]; ok && r != nil {
					rf, isNum := r.(float64)
					switch v := r.(type) {
					case int:
						rf, isNum = float64(v), true
					case string:
						// An int32 may come as a JSON string too.
						if n, err := strconv.Atoi(v); err == nil {
							rf, isNum = float64(n), true
						}
					}
					if !isNum || rf < 0 || rf != math.Trunc(rf) {
						return nil, invalid("Invalid value for field '%s.instanceSelections[%s].rank': '%v'. Must be a non-negative integer.", f, name, r)
					}
					out["rank"] = rf
				}
				if p := str(s, "minCpuPlatform"); p != "" {
					if p != "AUTOMATIC" {
						return nil, unimplemented("instanceFlexibilityPolicy.instanceSelections[%s].minCpuPlatform %q is not served: VMs here have no CPU platform to choose (cpuPlatform \"Unknown CPU Platform\")", name, p)
					}
					out["minCpuPlatform"] = p
				}
				if len(listOf(s["disks"])) > 0 {
					return nil, unimplemented("instanceFlexibilityPolicy.instanceSelections[%s].disks overrides are not served", name)
				}
				sel[name] = out
			}
		}
	}
	// "You must specify unique machine types across all instance
	// selections."
	seen := map[string]string{}
	for _, name := range sortedKeys(sel) {
		for _, mt := range strsAny(objOf(sel[name])["machineTypes"]) {
			if prev, dup := seen[mt]; dup {
				return nil, invalid("Invalid value for field '%s.instanceSelections[%s].machineTypes': '%s'. The machine type is also in instance selection '%s': machine types must be unique across all instance selections.", f, name, mt, prev)
			}
			seen[mt] = name
		}
	}
	if len(sel) == 0 {
		return nil, nil
	}
	return obj{"instanceSelections": sel}, nil
}

// checkFlexFit refuses what instance flexibility does not support, for a
// manager with selections sel.
func checkFlexFit(regional bool, sel obj, shape string, versions int, up obj, stopped, suspended float64) error {
	if len(sel) == 0 {
		return nil
	}
	const f = "resource.instanceFlexibilityPolicy"
	switch {
	case !regional:
		return invalid("Invalid value for field '%s': zonal managed instance groups don't support instance flexibility; use a regional managed instance group with the ANY_SINGLE_ZONE target distribution shape.", f)
	case shape == "EVEN":
		return invalid("Invalid value for field '%s': instance flexibility doesn't support the EVEN target distribution shape; use BALANCED, ANY or ANY_SINGLE_ZONE.", f)
	case versions > 1:
		return invalid("Invalid value for field 'resource.versions': instance flexibility doesn't support canary updates (more than one version).")
	case str(up, "type") == "PROACTIVE":
		return invalid("Invalid value for field 'resource.updatePolicy.type': 'PROACTIVE'. Instance flexibility doesn't support automatic updates of VM configuration: use OPPORTUNISTIC.")
	case stopped > 0 || suspended > 0:
		return invalid("Invalid value for field 'resource.targetStoppedSize': instance flexibility doesn't support stopped or suspended VMs (a standby pool).")
	}
	return nil
}

// checkTargetSizePolicy is a targetSizePolicy given on insert or patch:
// nil for none (INDIVIDUAL).
func checkTargetSizePolicy(in any) (obj, error) {
	if in == nil {
		return nil, nil
	}
	im, ok := in.(map[string]any)
	if !ok {
		return nil, invalid("Invalid value for field 'resource.targetSizePolicy': must be an object.")
	}
	mode := str(im, "mode")
	switch mode {
	case "", "UNSPECIFIED_MODE":
		return nil, nil
	case "INDIVIDUAL", "BULK":
		return obj{"mode": mode}, nil
	}
	return nil, invalid("Invalid value for field 'resource.targetSizePolicy.mode': '%s'. Must be one of INDIVIDUAL or BULK.", mode)
}

func bulkMode(m obj) bool { return str(objOf(m["targetSizePolicy"]), "mode") == "BULK" }

// checkFlexInsertLocked reads an insert's instanceFlexibilityPolicy and
// targetSizePolicy into m.
func (s *Server) checkFlexInsertLocked(l igLoc, b, m obj) error {
	flex, err := checkFlexPolicy(nil, b["instanceFlexibilityPolicy"])
	if err != nil {
		return err
	}
	shape := ""
	if l.regional() {
		shape = targetShapeOf(m)
	}
	if err := checkFlexFit(l.regional(), objOf(flex["instanceSelections"]), shape, len(listOf(b["versions"])), objOf(m["updatePolicy"]),
		vpcFloat(m["targetStoppedSize"]), vpcFloat(m["targetSuspendedSize"])); err != nil {
		return err
	}
	if flex != nil {
		m["instanceFlexibilityPolicy"] = flex
	}
	tsp, err := checkTargetSizePolicy(b["targetSizePolicy"])
	if err != nil {
		return err
	}
	if tsp != nil {
		m["targetSizePolicy"] = tsp
	}
	return nil
}

// flexPatch is what a patch changes of a manager's instance flexibility,
// distribution shape and target size policy.
type flexPatch struct {
	flex, tsp, dp            obj
	flexGiven, tspGiven, dpG bool
}

// checkFlexPatchLocked reads a patch's instanceFlexibilityPolicy,
// distributionPolicy and targetSizePolicy, checked against the group as
// the patch leaves it (versions vs, update policy up, standby sizes).
func (s *Server) checkFlexPatchLocked(l igLoc, b, m obj, vs []any, up obj, standby standbySpec) (flexPatch, error) {
	var fp flexPatch
	fp.flex = objOf(m["instanceFlexibilityPolicy"])
	if v, ok := b["instanceFlexibilityPolicy"]; ok {
		f, err := checkFlexPolicy(fp.flex, v)
		if err != nil {
			return fp, err
		}
		fp.flex, fp.flexGiven = f, true
	}
	shape := ""
	if l.regional() {
		shape = targetShapeOf(m)
	}
	if v, ok := b["distributionPolicy"]; ok && v != nil {
		if !l.regional() {
			return fp, invalid("Invalid value for field 'resource.distributionPolicy': a zonal managed instance group has no distribution policy.")
		}
		dm, _ := v.(map[string]any)
		if zs := listOf(dm["zones"]); len(zs) > 0 {
			var want, have []string
			for _, e := range zs {
				want = append(want, lastSeg(str(objOf(e), "zone")))
			}
			have = managerZones(m)
			sort.Strings(want)
			sort.Strings(have)
			if !equalJSON(want, have) {
				return fp, invalid("Invalid value for field 'resource.distributionPolicy.zones': the zones of a regional managed instance group can't be changed after it is created.")
			}
		}
		if t := str(dm, "targetShape"); t != "" {
			if !targetShapes[t] {
				return fp, invalid("Invalid value for field 'resource.distributionPolicy.targetShape': '%s'. Must be one of EVEN, BALANCED, ANY or ANY_SINGLE_ZONE.", t)
			}
			if t != "EVEN" && str(up, "instanceRedistributionType") == "PROACTIVE" {
				return fp, invalid("Invalid value for field 'resource.updatePolicy.instanceRedistributionType': 'PROACTIVE'. Proactive instance redistribution is supported only with the EVEN target distribution shape: set it to NONE.")
			}
			if t != "EVEN" && len(vs) > 1 {
				return fp, invalid("Invalid value for field 'resource.distributionPolicy.targetShape': '%s'. Canary updates (more than one version) need the EVEN target distribution shape.", t)
			}
			shape = t
			fp.dp = obj{"zones": deepCopy(objOf(m["distributionPolicy"])["zones"]), "targetShape": t}
			fp.dpG = true
		}
	}
	if err := checkFlexFit(l.regional(), objOf(fp.flex["instanceSelections"]), shape, len(vs), up, standby.stopped, standby.suspended); err != nil {
		return fp, err
	}
	fp.tsp = objOf(m["targetSizePolicy"])
	if v, ok := b["targetSizePolicy"]; ok {
		t, err := checkTargetSizePolicy(v)
		if err != nil {
			return fp, err
		}
		fp.tsp, fp.tspGiven = t, true
	}
	return fp, nil
}

// applyFlexPatch writes a checked flexPatch to m.
func applyFlexPatch(m obj, fp flexPatch) {
	if fp.flexGiven {
		if fp.flex == nil {
			delete(m, "instanceFlexibilityPolicy")
		} else {
			m["instanceFlexibilityPolicy"] = fp.flex
		}
	}
	if fp.dpG {
		m["distributionPolicy"] = norm(fp.dp)
	}
	if fp.tspGiven {
		if fp.tsp == nil {
			delete(m, "targetSizePolicy")
		} else {
			m["targetSizePolicy"] = fp.tsp
		}
	}
}

// flexMachineTypeLocked is the machine type instance flexibility gives the
// VM a manager is about to make, "" when the group has no selections (the
// template's): the type it had before, unless a repair forced to update;
// after a failed attempt the next type in rank order; else the most
// preferred.
func (s *Server) flexMachineTypeLocked(m obj, vm string) string {
	order := flexOrder(m)
	if len(order) == 0 {
		return ""
	}
	rec := objOf(m["_flexMT"])
	if rec == nil {
		rec = obj{}
	}
	e := pendingEntry(m, vm)
	choice := order[0]
	last := str(e, "flexMT")
	switch {
	case last != "" && len(listOf(e["errors"])) > 0:
		// "If a higher-preference type is unavailable, it picks a lower
		// one."
		i := 0
		for j, mt := range order {
			if mt == last {
				i = j + 1
			}
		}
		choice = order[i%len(order)]
	case str(rec, vm) != "" && !(e["repair"] == true && str(lifecycleOf(m), "forceUpdateOnRepair") == "YES"):
		choice = str(rec, vm)
	}
	if e != nil {
		e["flexMT"] = choice
	}
	rec[vm] = choice
	m["_flexMT"] = rec
	return choice
}

// pruneFlexLocked forgets the machine types of VMs a manager no longer
// has.
func (s *Server) pruneFlexLocked(m obj, members []string) {
	rec := objOf(m["_flexMT"])
	for vm := range rec {
		if !hasStr(members, vm) {
			delete(rec, vm)
		}
	}
	if len(rec) == 0 {
		delete(m, "_flexMT")
	}
}

// changeShapeZoneLocked moves a VM whose creation its zone has failed
// twice to another zone of a regional group's distribution, as the
// BALANCED and ANY shapes make VMs "where resources are available";
// ANY_SINGLE_ZONE moves all of its VMs, before it has made any. EVEN
// keeps retrying in the zone.
func (s *Server) changeShapeZoneLocked(m obj, vm string, e obj) {
	shape := targetShapeOf(m)
	if str(m, "region") == "" || shape == "EVEN" || e["repair"] == true || vpcFloat(e["zoneFailures"]) < 2 || len(managerZones(m)) < 2 {
		return
	}
	if _, exists := s.res[vm]; exists || s.zonePinnedLocked(m, vm) {
		return
	}
	rel := str(m, "selfLink")
	cur := str(e, "zone")
	zones := managerZones(m)
	next := ""
	for i, z := range zones {
		if z == cur {
			next = zones[(i+1)%len(zones)]
		}
	}
	if next == "" {
		next = zones[0]
	}
	move := []string{vm}
	if shape == "ANY_SINGLE_ZONE" {
		if len(s.liveManagedLocked(rel)) > 0 {
			return // it keeps its zone once it has VMs
		}
		move = nil
		for p := range pendingOf(m) {
			if _, made := s.res[p]; !made && zoneOfRel(p) == cur {
				move = append(move, p)
			}
		}
		sort.Strings(move)
	}
	project := projectOfRel(vm)
	for _, from := range move {
		pe := pendingEntry(m, from)
		if pe == nil || (from != vm && pe["inFlight"] == true) {
			continue
		}
		to := zoneRel(project, next, "instances", str(pe, "name"))
		if _, taken := s.res[to]; taken || pendingEntry(m, to) != nil {
			continue
		}
		// Tried at once in its new zone.
		pe["zone"], pe["zoneFailures"], pe["next"] = next, 0.0, float64(s.opts.Now().UnixNano())
		delete(pe, "op")
		p := pendingOf(m)
		delete(p, from)
		p[to] = map[string]any(pe)
		if rec := objOf(m["_flexMT"]); rec != nil && rec[from] != nil {
			rec[to] = rec[from]
			delete(rec, from)
		}
	}
}

// --- BULK -------------------------------------------------------------------

// bulkBatch are the VMs of a BULK group's scale out under way.
func bulkBatch(m obj) []string { return strsAny(m["_bulkBatch"]) }

// bulkAddLocked counts a VM a BULK group is making into its scale out.
func bulkAddLocked(m obj, vm string) {
	if !bulkMode(m) {
		return
	}
	b := bulkBatch(m)
	if !hasStr(b, vm) {
		b = append(b, vm)
	}
	var l []any
	for _, v := range b {
		l = append(l, v)
	}
	m["_bulkBatch"] = l
}

// bulkOnceLocked keeps a BULK group's scale out all or nothing: when a
// VM of it failed, the ones already made are deleted and retried with it;
// the scale out ends once none is pending. It reports whether it changed
// anything.
func (s *Server) bulkOnceLocked() bool {
	did := false
	for rel, m := range s.res {
		if !isManagerRel(rel) || len(bulkBatch(m)) == 0 {
			continue
		}
		if !bulkMode(m) {
			delete(m, "_bulkBatch")
			continue
		}
		batch := bulkBatch(m)
		var failed obj
		pendingLeft := false
		for _, vm := range batch {
			e := pendingEntry(m, vm)
			if e == nil {
				continue
			}
			// Pending until made: its entry is dropped once it is.
			pendingLeft = true
			if e["inFlight"] != true && len(listOf(e["errors"])) > 0 {
				failed = e
			}
		}
		if !pendingLeft {
			delete(m, "_bulkBatch")
			did = true
			continue
		}
		if failed == nil {
			continue
		}
		for _, vm := range batch {
			o := s.res[vm]
			if o == nil || s.queued[vm] > 0 || o["_deleting"] == true || pendingEntry(m, vm) != nil {
				continue
			}
			// Made, while another VM of the scale out could not be: deleted,
			// and pending again with it.
			tpl := instanceTemplateOf(o)
			if _, err := s.deleteInstance(projectOfRel(rel), "zones/"+zoneOfRel(vm), vm, o); err != nil {
				continue
			}
			o["_deleting"] = true
			if m["_pending"] == nil {
				m["_pending"] = map[string]any{}
			}
			pendingOf(m)[vm] = map[string]any{"zone": zoneOfRel(vm), "name": lastSeg(vm), "action": "CREATING", "template": tpl,
				"attempts": 1.0, "errors": deepCopy(failed["errors"]), "next": failed["next"]}
			did = true
		}
	}
	return did
}

// isManagerRel is whether rel names a managed instance group.
func isManagerRel(rel string) bool { return strings.Contains(rel, "/instanceGroupManagers/") }

// bulkStatusLocked sets a BULK group's status.bulkInstanceOperation.
func (s *Server) bulkStatusLocked(m, st obj) {
	if !bulkMode(m) {
		return
	}
	check := obj{"timestamp": s.opts.Now().UTC().Format(time.RFC3339Nano)}
	var errs []any
	inProgress := false
	for _, vm := range bulkBatch(m) {
		if e := pendingEntry(m, vm); e != nil {
			inProgress = true
			errs = append(errs, listOf(e["errors"])...)
		}
	}
	if len(errs) > 0 {
		check["error"] = obj{"errors": errs}
	}
	st["bulkInstanceOperation"] = obj{"inProgress": inProgress, "lastProgressCheck": check}
}
