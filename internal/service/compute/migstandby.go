package compute

import (
	"math"
	"net/http"
	"strings"
	"time"
)

// Stopped and suspended VMs of a managed instance group (#2275), as
// Google's v1 API documents them (compute/docs/reference/rest/v1/
// instanceGroupManagers: stopInstances, startInstances, suspendInstances,
// resumeInstances; compute/docs/instance-groups/suspended-and-stopped-vms-
// in-mig, read 2026-11-28): stopInstances "reduces the targetSize and
// increases the targetStoppedSize of the managed instance group by the
// number of instances that you stop", startInstances "increases the
// targetSize and decreases the targetStoppedSize", and suspendInstances
// and resumeInstances do the same with targetSuspendedSize. Only running
// VMs can be stopped or suspended, only stopped ones started and only
// suspended ones resumed, at most 1000 a request. With repairs turned off
// "you cannot suspend or stop VMs in the MIG", and a regional group of the
// EVEN shape with proactive redistribution cannot stop, suspend, start or
// resume specific VMs.
//
// targetSize counts the group's running VMs, so a resize or the target
// size kept after a repair counts only them: a resize down deletes
// running VMs, not stopped or suspended ones. The instance group's size
// is all of them.
//
// The standby pool (#2283, compute/docs/instance-groups/accelerate-mig-
// scale-out-with-standby-pools and suspended-and-stopped-vms-in-mig, read
// 2026-11-29): setting targetStoppedSize or targetSuspendedSize directly
// (insert or patch) fills the pool: the group makes VMs, lets them
// initialize and then stops or suspends them, after
// standbyPolicy.initialDelaySec ("the number of seconds that the
// MIG should wait to suspend or stop a VM after that VM was created ...
// between 0 and 3600 seconds. The default value is 0"); lowering it
// deletes stopped or suspended VMs. Changing targetSize and a pool's size
// together, the group "attempts to minimize the number of operations": it
// starts or resumes pooled VMs, or stops or suspends running ones, rather
// than deleting some and making others. standbyPolicy.mode MANUAL (the
// default) leaves the pool alone when the group scales out; SCALE_OUT_POOL
// resumes suspended VMs, then starts stopped ones, in the zone it scales
// out in, makes the rest from scratch, and then replenishes the pool. A
// decrease of targetSize deletes running VMs in both modes. Until a VM has
// reached its targetStatus (RUNNING, STOPPED or SUSPENDED) the group is
// not stable. Through a pool VM's lifecycle (#2314, the v1 ManagedInstance
// currentAction and targetStatus enums, read 2026-11-30): targetStatus is
// STOPPED or SUSPENDED from its creation ("a new VM is created with the
// intended target state of SUSPENDED or TERMINATED"), currentAction
// CREATING until the group has made it; STARTING or RESUMING (targetStatus
// RUNNING) as the group takes it into its running VMs; DELETING
// (targetStatus DELETED) as the pool shrinks. UNVERIFIED (re-read 2026-11-30;
// Google documents no listing of a VM in its initial delay, nor of one at
// rest): through the initial delay currentAction is STOPPING or
// SUSPENDING, the action the group has "scheduled for the instance"; once
// stopped or suspended it is NONE, the enum's only value for no action. Scale out pool
// mode is refused with a second instance template (a canary), and the
// pool with repairs turned off. With an autoscaler, stopping or suspending
// VMs keeps targetSize: the group "immediately creates new VMs to maintain
// the recommended size".

// stoppedSizeOf and suspendedSizeOf are a manager's targetStoppedSize and
// targetSuspendedSize.
func stoppedSizeOf(m obj) int   { return int(vpcFloat(m["targetStoppedSize"])) }
func suspendedSizeOf(m obj) int { return int(vpcFloat(m["targetSuspendedSize"])) }

// standbyPolicyOf is a manager's standbyPolicy, MANUAL by default.
func standbyPolicyOf(m obj) obj {
	if sp, ok := m["standbyPolicy"].(map[string]any); ok {
		return obj(sp)
	}
	return obj{"mode": "MANUAL"}
}

// scaleOutPool is whether a manager scales out from its standby pool.
func scaleOutPool(m obj) bool { return str(standbyPolicyOf(m), "mode") == "SCALE_OUT_POOL" }

// standbyDelay is how long a manager's new pool VM runs before it is
// stopped or suspended.
func standbyDelay(m obj) time.Duration {
	return time.Duration(vpcFloat(standbyPolicyOf(m)["initialDelaySec"])) * time.Second
}

// standbySpec is what an insert or a patch sets of the standby pool.
type standbySpec struct {
	stopped, suspended float64
	policy             obj
}

// checkStandbyLocked reads and checks b's (an insert's or patch's body)
// targetStoppedSize, targetSuspendedSize and standbyPolicy over the
// group's (cur; nil for an insert): lc is the group's resulting
// instanceLifecyclePolicy, versions its number of versions and tpls its
// templates.
func (s *Server) checkStandbyLocked(b, cur, lc obj, versions int, tpls []string) (standbySpec, error) {
	sp := standbySpec{stopped: vpcFloat(cur["targetStoppedSize"]), suspended: vpcFloat(cur["targetSuspendedSize"])}
	for _, f := range []string{"targetStoppedSize", "targetSuspendedSize"} {
		v, ok := b[f]
		if !ok || v == nil {
			continue
		}
		n, isNum := v.(float64)
		if !isNum || n < 0 || n != math.Trunc(n) {
			return sp, invalid("Invalid value for field 'resource.%s': '%v'. Must be a non-negative integer.", f, v)
		}
		if f == "targetStoppedSize" {
			sp.stopped = n
		} else {
			sp.suspended = n
		}
	}
	pol := obj{"mode": "MANUAL"}
	if cur != nil {
		pol = obj{}
		for k, v := range standbyPolicyOf(cur) {
			pol[k] = v
		}
	}
	if in, ok := b["standbyPolicy"].(map[string]any); ok {
		if m := str(in, "mode"); m != "" {
			if m != "MANUAL" && m != "SCALE_OUT_POOL" {
				return sp, invalid("Invalid value for field 'resource.standbyPolicy.mode': '%s'. Must be one of [MANUAL, SCALE_OUT_POOL].", m)
			}
			pol["mode"] = m
		}
		if v, ok := in["initialDelaySec"]; ok && v != nil {
			d, isNum := v.(float64)
			if !isNum || d < 0 || d > 3600 || d != math.Trunc(d) {
				return sp, invalid("Invalid value for field 'resource.standbyPolicy.initialDelaySec': '%v'. The value of initial delay must be between 0 and 3600 seconds.", v)
			}
			pol["initialDelaySec"] = d
		}
	}
	sp.policy = pol
	if str(pol, "mode") == "SCALE_OUT_POOL" && versions > 1 {
		return sp, invalid("Invalid value for field 'resource.standbyPolicy.mode': 'SCALE_OUT_POOL'. You cannot use scale out pool mode if you've configured a second instance template for a canary update.")
	}
	if str(lc, "defaultActionOnFailure") == "DO_NOTHING" && sp.stopped+sp.suspended > 0 {
		return sp, invalid("Invalid value for field 'resource.instanceLifecyclePolicy.defaultActionOnFailure': 'DO_NOTHING'. You cannot suspend or stop VMs in a MIG if you've turned off repairs: targetStoppedSize is %v, targetSuspendedSize %v.", sp.stopped, sp.suspended)
	}
	if sp.suspended > 0 {
		for _, t := range tpls {
			props, _ := s.res[t]["properties"].(map[string]any)
			if why := suspendRefusal(obj(props)); why != "" {
				return sp, invalid("Invalid value for field 'resource.targetSuspendedSize': '%v'. The VMs of instance template '%s' cannot be suspended: %s", sp.suspended, t, why)
			}
		}
	}
	return sp, nil
}

// suspendRefusal is why a VM (or an instance template's properties)
// cannot be suspended, as compute/docs/instances/suspend-resume-instance
// lists it, or "".
func suspendRefusal(o obj) string {
	if len(listOf(o["guestAccelerators"])) > 0 {
		return "You can't suspend an instance that uses a GPU."
	}
	cc, _ := o["confidentialInstanceConfig"].(map[string]any)
	if t := str(cc, "confidentialInstanceType"); cc["enableConfidentialCompute"] == true || (t != "" && t != "CONFIDENTIAL_INSTANCE_TYPE_UNSPECIFIED") {
		return "You can't suspend a Confidential VM."
	}
	return ""
}

// applyStandby sets a manager's standby pool to sp.
func applyStandby(m obj, sp standbySpec) {
	m["targetStoppedSize"], m["targetSuspendedSize"], m["standbyPolicy"] = sp.stopped, sp.suspended, sp.policy
}

// heldOf is what a managed VM its group stopped or suspended is held as
// (STOPPED or SUSPENDED), or "".
func heldOf(o obj) string { return str(o, "_mgrHeld") }

// poolOf is what a managed VM is in its group's standby pool as: STOPPED
// or SUSPENDED once the group has stopped or suspended it, or while it
// waits out its initial delay to be (#2283); "" for a running VM.
func poolOf(o obj) string {
	if h := heldOf(o); h != "" {
		return h
	}
	return str(o, "_standby")
}

// poolMemberLocked is what a member of a manager is in its standby pool
// as: a VM, or one it is making (again) to stop or suspend. A VM the
// group is still making for its pool (it exists, PROVISIONING or STAGING,
// but its creation's outcome is not yet seen) is in the pool from the
// start, as "a new VM is created with the intended target state of
// SUSPENDED or TERMINATED" (suspended-and-stopped-vms-in-mig, read
// 2026-11-30): it was listed targetStatus RUNNING and counted among the
// group's running VMs until it booted (#2314).
func (s *Server) poolMemberLocked(m obj, vm string) string {
	e := pendingEntry(m, vm)
	if o, ok := s.res[vm]; ok {
		if h := poolOf(o); h != "" || e == nil {
			return h
		}
	}
	if h := str(e, "hold"); h != "" {
		return h
	}
	return str(e, "standby")
}

// activeMembersLocked are a manager's members its targetSize counts:
// those not in its standby pool.
func (s *Server) activeMembersLocked(rel string, m obj) []string {
	var out []string
	for _, vm := range s.membersLocked(rel, m) {
		if s.poolMemberLocked(m, vm) == "" {
			out = append(out, vm)
		}
	}
	return out
}

// poolMembersLocked are a manager's standby pool's members, STOPPED and
// SUSPENDED.
func (s *Server) poolMembersLocked(rel string, m obj) map[string][]string {
	out := map[string][]string{}
	for _, vm := range s.membersLocked(rel, m) {
		if h := s.poolMemberLocked(m, vm); h != "" {
			out[h] = append(out[h], vm)
		}
	}
	return out
}

// activeOf are the VMs of manager m's vms not in its standby pool. A VM
// the group is still making for its pool counts in the pool from the
// start (poolMemberLocked): it was counted among the running VMs
// targetSize covers from its boot until the group saw its creation finish
// (#2314).
func (s *Server) activeOf(m obj, vms []string) []string {
	var out []string
	for _, vm := range vms {
		if s.poolMemberLocked(m, vm) == "" {
			out = append(out, vm)
		}
	}
	return out
}

// targetStatusOf is a managed VM's targetStatus: the status the group
// brings it to.
func targetStatusOf(pool string) string {
	switch pool {
	case "STOPPED", "SUSPENDED":
		return pool
	}
	return "RUNNING"
}

// targetStatusLocked is listManagedInstances' targetStatus of a manager's
// member vm (o nil while the group has yet to make it), as the v1
// ManagedInstance.targetStatus enum documents it (read 2026-11-30):
// DELETED ("will eventually be DELETED") for a VM the group deletes, a
// standby pool VM it deletes as the pool shrinks among them; STOPPED
// ("will eventually reach status TERMINATED") or SUSPENDED for a pool VM
// from its creation through its initial delay and at rest; RUNNING
// otherwise, a pool VM being started or resumed among them; ABANDONED
// ("will eventually be ABANDONED, i.e. dissociated from the managed
// instance group") for a VM abandonInstances is taking out (#2319).
func (s *Server) targetStatusLocked(m obj, vm string, o obj) string {
	if abandoning(o) {
		return "ABANDONED"
	}
	if o != nil && (o["_deleting"] == true || (o["_drain"] != nil && str(drainOf(o), "action") == "DELETING")) {
		return "DELETED"
	}
	return targetStatusOf(s.poolMemberLocked(m, vm))
}

// memberActionLocked is listManagedInstances' currentAction of a
// manager's VM o: its own (currentActionLocked), or, while the group has
// yet to see the outcome of the creation that made it, that creation's
// (CREATING or RECREATING; "the managed instance group is creating this
// instance"): between the VM's boot and the group taking it for made it
// was listed NONE, a pool VM RUNNING with targetStatus STOPPED or
// SUSPENDED and no action (#2314).
func (s *Server) memberActionLocked(m obj, vm string, o obj) string {
	a := s.currentActionLocked(vm, o)
	if e := pendingEntry(m, vm); a == "NONE" && e != nil && e["inFlight"] == true && str(e, "action") != "" {
		return str(e, "action")
	}
	return a
}

// atTargetStatus is whether a VM's status is its targetStatus t (STOPPED
// is status TERMINATED): "the instance group manager will not be
// identified as stable till each managed instance reaches its
// targetStatus".
func atTargetStatus(status, t string) bool {
	return status == map[string]string{"RUNNING": stRunning, "STOPPED": stTerminated, "SUSPENDED": stSuspended}[t]
}

// atRestLocked is whether a pooled VM has reached its pool's status and
// no operation is on it: one the group can start or resume.
func (s *Server) atRestLocked(vm string) bool {
	o := s.res[vm]
	if o == nil || s.queued[vm] > 0 || o["_deleting"] == true || o["_drain"] != nil {
		return false
	}
	switch heldOf(o) {
	case "STOPPED":
		return str(o, "status") == stTerminated
	case "SUSPENDED":
		return str(o, "status") == stSuspended
	}
	return false
}

// unpoolableLocked is whether the group can take a pool member into its
// running VMs now: a stopped or suspended VM at rest, or (any only) one
// it has yet to make, or that waits out its initial delay.
func (s *Server) unpoolableLocked(m obj, vm string, any bool) bool {
	if s.atRestLocked(vm) {
		return true
	}
	if !any {
		return false
	}
	o := s.res[vm]
	if o == nil {
		return pendingEntry(m, vm) != nil
	}
	return heldOf(o) == "" && str(o, "_standby") != "" && o["_deleting"] != true
}

// unpoolLocked takes a pool member into the group's running VMs: a
// suspended VM resumed, a stopped one started, one not yet stopped or
// suspended (or made) kept running.
func (s *Server) unpoolLocked(project string, m obj, vm string) error {
	o := s.res[vm]
	if o == nil {
		e := pendingEntry(m, vm)
		delete(e, "standby")
		delete(e, "hold")
		return nil
	}
	if heldOf(o) == "" {
		delete(o, "_standby")
		delete(o, "_standbyAt")
		if e := pendingEntry(m, vm); e != nil {
			delete(e, "standby")
		}
		return nil
	}
	iverb := map[string]string{"STOPPED": "start", "SUSPENDED": "resume"}[heldOf(o)]
	z := lastSeg(str(o, "zone"))
	if _, err := s.instances(call{method: http.MethodPost, project: project, parts: []string{"zones", z, "instances", lastSeg(vm), iverb}, body: obj{}}, z); err != nil {
		return err
	}
	mgrAction(o, map[string]string{"start": "STARTING", "resume": "RESUMING"}[iverb])
	holdLocked(o, iverb)
	return nil
}

// toPoolLocked moves one of a manager's running VMs (or one it is making)
// into its standby pool as h (STOPPED or SUSPENDED): it is stopped or
// suspended once its initial delay since its creation has passed.
func (s *Server) toPoolLocked(m obj, vm, h string) {
	o := s.res[vm]
	if o == nil {
		if e := pendingEntry(m, vm); e != nil {
			e["standby"] = h
		}
		return
	}
	at := s.opts.Now()
	if made, err := time.Parse(time.RFC3339Nano, str(o, "creationTimestamp")); err == nil && made.Add(standbyDelay(m)).After(at) {
		at = made.Add(standbyDelay(m))
	}
	o["_standby"], o["_standbyAt"] = h, float64(at.UnixNano())
}

// standbyMadeLocked marks a VM the group made for its standby pool (its
// pending entry e): stopped or suspended once its initial delay passes.
func (s *Server) standbyMadeLocked(m obj, vm string, e obj) {
	h := str(e, "standby")
	o := s.res[vm]
	if h == "" || o == nil || heldOf(o) != "" {
		return
	}
	o["_standby"], o["_standbyAt"] = h, float64(s.opts.Now().Add(standbyDelay(m)).UnixNano())
}

// holdDueLocked stops or suspends a manager's pool VMs whose initial delay
// has passed; it reports whether it did any.
func (s *Server) holdDueLocked(project, rel string, m obj) bool {
	now := float64(s.opts.Now().UnixNano())
	did := false
	for _, vm := range s.liveManagedLocked(rel) {
		o := s.res[vm]
		h := str(o, "_standby")
		if h == "" || heldOf(o) != "" || s.queued[vm] > 0 || o["_drain"] != nil || str(o, "status") != stRunning || vpcFloat(o["_standbyAt"]) > now {
			continue
		}
		iverb := map[string]string{"STOPPED": "stop", "SUSPENDED": "suspend"}[h]
		z := lastSeg(str(o, "zone"))
		if _, err := s.instances(call{method: http.MethodPost, project: project, parts: []string{"zones", z, "instances", lastSeg(vm), iverb}, body: obj{}}, z); err != nil {
			continue
		}
		mgrAction(o, map[string]string{"stop": "STOPPING", "suspend": "SUSPENDING"}[iverb])
		holdLocked(o, iverb)
		delete(o, "_standby")
		delete(o, "_standbyAt")
		did = true
	}
	return did
}

// standbyOnceLocked takes one pass of every group's standby pool: the VMs
// whose initial delay has passed stopped or suspended.
func (s *Server) standbyOnceLocked() bool {
	did := false
	for k, m := range s.res {
		if strings.Contains(k, "/instanceGroupManagers/") && s.holdDueLocked(projectOfRel(k), k, m) {
			did = true
		}
	}
	return did
}

// pickPoolLocked is the pool member a manager scaling out by one VM in
// zone takes into its running VMs, and its pool: a suspended VM, then a
// stopped one, of a pool beyond its target (any member, in zone first),
// or, in scale out pool mode, at rest in zone; "" for none.
func (s *Server) pickPoolLocked(m obj, pool map[string][]string, zone string) (string, string) {
	want := map[string]int{"STOPPED": stoppedSizeOf(m), "SUSPENDED": suspendedSizeOf(m)}
	for _, h := range []string{"SUSPENDED", "STOPPED"} {
		if len(pool[h]) > want[h] {
			for _, inZone := range []bool{true, false} {
				for _, vm := range pool[h] {
					if (zoneOfRel(vm) == zone) == inZone && s.unpoolableLocked(m, vm, true) {
						return vm, h
					}
				}
			}
		}
	}
	if scaleOutPool(m) {
		for _, h := range []string{"SUSPENDED", "STOPPED"} {
			for _, vm := range pool[h] {
				if zoneOfRel(vm) == zone && s.unpoolableLocked(m, vm, false) {
					return vm, h
				}
			}
		}
	}
	return "", ""
}

func without(l []string, x string) []string {
	var out []string
	for _, v := range l {
		if v != x {
			out = append(out, v)
		}
	}
	return out
}

// groupSizeOf is a managed instance group's size: its running VMs' target
// and its stopped and suspended VMs.
func groupSizeOf(m obj) float64 {
	return vpcFloat(m["targetSize"]) + vpcFloat(m["targetStoppedSize"]) + vpcFloat(m["targetSuspendedSize"])
}

// checkStandbyVerbLocked refuses stopInstances, startInstances,
// suspendInstances or resumeInstances (iverb stop, start, suspend,
// resume) of targets where Google refuses it.
func (s *Server) checkStandbyVerbLocked(l igLoc, m obj, iverb string, targets []string) error {
	if len(targets) > 1000 {
		return invalid("Invalid value for field 'instances': you can specify at most 1000 instances per request, %d given.", len(targets))
	}
	up, _ := m["updatePolicy"].(map[string]any)
	if l.regional() && targetShapeOf(m) == "EVEN" && str(up, "instanceRedistributionType") == "PROACTIVE" {
		return invalid("Specific instances cannot be %s in a regional managed instance group with the EVEN target distribution shape and proactive instance redistribution: set updatePolicy.instanceRedistributionType to NONE.", pastOf(iverb))
	}
	if (iverb == "stop" || iverb == "suspend") && flexSelections(m) != nil {
		// Instance flexibility doesn't support suspending or stopping
		// VMs (#2319).
		return invalid("Instances cannot be %s in a managed instance group with instance flexibility.", pastOf(iverb))
	}
	if (iverb == "stop" || iverb == "suspend") && !repairsFailed(m) {
		return invalid("Instances cannot be %s in a managed instance group with repairs turned off (instanceLifecyclePolicy.defaultActionOnFailure DO_NOTHING).", pastOf(iverb))
	}
	for _, vm := range targets {
		o := s.res[vm]
		st, held := str(o, "status"), heldOf(o)
		var ok bool
		var want string
		switch iverb {
		case "stop", "suspend":
			ok, want = st == stRunning && poolOf(o) == "", "running"
		case "start":
			ok, want = st == stTerminated && held != "SUSPENDED", "stopped"
		case "resume":
			ok, want = st == "SUSPENDED", "suspended"
		}
		if !ok {
			return errf(http.StatusBadRequest, "resourceNotReady",
				"The resource '%s' is not ready: only %s instances can be %s, it is %s.", vm, want, pastOf(iverb), st)
		}
	}
	return nil
}

func pastOf(iverb string) string {
	return map[string]string{"stop": "stopped", "start": "started", "suspend": "suspended", "resume": "resumed"}[iverb]
}

// standbySizes moves the VMs a manager stopped, started, suspended
// or resumed (iverb) between its targetSize and its targetStoppedSize or
// targetSuspendedSize; held is what each target was held as before.
func standbySizes(m obj, iverb string, held map[string]string) {
	size := vpcFloat(m["targetSize"])
	for _, h := range held {
		switch iverb {
		case "stop":
			size--
			m["targetStoppedSize"] = vpcFloat(m["targetStoppedSize"]) + 1
		case "suspend":
			size--
			m["targetSuspendedSize"] = vpcFloat(m["targetSuspendedSize"]) + 1
		case "start", "resume":
			// A VM that failed while repairs were off and is started
			// again was counted in targetSize all along.
			switch h {
			case "STOPPED":
				size++
				m["targetStoppedSize"] = max(0, vpcFloat(m["targetStoppedSize"])-1)
			case "SUSPENDED":
				size++
				m["targetSuspendedSize"] = max(0, vpcFloat(m["targetSuspendedSize"])-1)
			}
		}
	}
	m["targetSize"] = max(0, size)
	syncVersionSizes(m)
}

// syncVersionSizes sets a one-version manager's calculated version size
// to its targetSize.
func syncVersionSizes(m obj) {
	if vs := versionsOf(m); len(vs) == 1 {
		vs[0]["targetSize"] = obj{"calculated": m["targetSize"]}
	}
}

// dropHeldSize lowers a manager's stopped or suspended target for a held
// VM deleteInstances deletes; it reports whether the VM was held.
func dropHeldSize(m obj, held string) bool {
	switch held {
	case "STOPPED":
		m["targetStoppedSize"] = max(0, vpcFloat(m["targetStoppedSize"])-1)
	case "SUSPENDED":
		m["targetSuspendedSize"] = max(0, vpcFloat(m["targetSuspendedSize"])-1)
	default:
		return false
	}
	return true
}

// reholdLocked stops or suspends again a VM its group made again by its name
// after it was deleted outside the group while held (pending entry e):
// the stopped and suspended targets are kept.
func (s *Server) reholdLocked(project string, vm string, e obj) {
	h := str(e, "hold")
	o := s.res[vm]
	if h == "" || o == nil {
		return
	}
	iverb := map[string]string{"STOPPED": "stop", "SUSPENDED": "suspend"}[h]
	z := lastSeg(str(o, "zone"))
	if _, err := s.instances(call{method: http.MethodPost, project: project, parts: []string{"zones", z, "instances", lastSeg(vm), iverb}, body: obj{}}, z); err != nil {
		return
	}
	mgrAction(o, map[string]string{"stop": "STOPPING", "suspend": "SUSPENDING"}[iverb])
	holdLocked(o, iverb)
}
