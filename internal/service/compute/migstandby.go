package compute

import "net/http"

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
// Setting targetStoppedSize or targetSuspendedSize directly (the standby
// pool, whose VMs the group makes and then stops or suspends) and a
// standbyPolicy other than MANUAL with no initial delay answer 501
// (#2283).

// stoppedSizeOf and suspendedSizeOf are a manager's targetStoppedSize and
// targetSuspendedSize.
func stoppedSizeOf(m obj) int   { return int(vpcFloat(m["targetStoppedSize"])) }
func suspendedSizeOf(m obj) int { return int(vpcFloat(m["targetSuspendedSize"])) }

// checkStandby refuses what of the standby pool is not served: b, an
// insert's or patch's body, setting targetStoppedSize or
// targetSuspendedSize to other than the group's (cur; nil for an insert,
// whose sizes are 0), or a standbyPolicy other than MANUAL with no initial
// delay.
func checkStandby(b, cur obj) error {
	for _, f := range []string{"targetStoppedSize", "targetSuspendedSize"} {
		v, ok := b[f]
		if !ok || v == nil {
			continue
		}
		n, isNum := v.(float64)
		if !isNum || n < 0 || n != float64(int(n)) {
			return invalid("Invalid value for field 'resource.%s': '%v'. Must be a non-negative integer.", f, v)
		}
		if n != vpcFloat(cur[f]) {
			return unimplemented("%s is set by stopInstances, startInstances, suspendInstances and resumeInstances here: a standby pool the group fills itself is not served (#2283)", f)
		}
	}
	if sp, ok := b["standbyPolicy"].(map[string]any); ok {
		if m := str(sp, "mode"); m != "" && m != "MANUAL" {
			if m != "SCALE_OUT_POOL" {
				return invalid("Invalid value for field 'resource.standbyPolicy.mode': '%s'. Must be one of [MANUAL, SCALE_OUT_POOL].", m)
			}
			return unimplemented("standbyPolicy.mode SCALE_OUT_POOL is not served (#2283)")
		}
		if d := vpcFloat(sp["initialDelaySec"]); d != 0 {
			return unimplemented("standbyPolicy.initialDelaySec is not served (#2283): the group stops or suspends a VM at once")
		}
	}
	return nil
}

// heldOf is what a managed VM its group stopped or suspended is held as
// (STOPPED or SUSPENDED), or "".
func heldOf(o obj) string { return str(o, "_mgrHeld") }

// heldMemberLocked is whether a member of a manager is one it stopped or
// suspended: a VM, or one it is making again to stop or suspend.
func (s *Server) heldMemberLocked(m obj, vm string) bool {
	if o, ok := s.res[vm]; ok {
		return heldOf(o) != ""
	}
	return str(pendingEntry(m, vm), "hold") != ""
}

// activeMembersLocked are a manager's members its targetSize counts:
// those it has not stopped or suspended.
func (s *Server) activeMembersLocked(rel string, m obj) []string {
	var out []string
	for _, vm := range s.membersLocked(rel, m) {
		if !s.heldMemberLocked(m, vm) {
			out = append(out, vm)
		}
	}
	return out
}

// activeOf are the VMs of vms that are not held.
func (s *Server) activeOf(vms []string) []string {
	var out []string
	for _, vm := range vms {
		if heldOf(s.res[vm]) == "" {
			out = append(out, vm)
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
			ok, want = st == stRunning && held == "", "running"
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
