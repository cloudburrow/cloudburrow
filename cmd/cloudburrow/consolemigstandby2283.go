package main

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/cloudburrow/cloudburrow/internal/console"
)

// A managed instance group's standby pool in the console (#2283), as
// Google's has it (compute/docs/instance-groups/accelerate-mig-scale-out-
// with-standby-pools, read 2026-11-29): the group's Edit page's Standby
// pool section, where "select Scale-out" and enter "the number of seconds
// that the MIG should wait before suspending or stopping a VM" in Initial
// delay, and "enter the new sizes in the Suspended VMs and Stopped VMs
// fields". Details show the same under Standby pool.

// standbyModeLabels are standbyPolicy.mode's console names.
var standbyModeLabels = map[string]string{"MANUAL": "Manual", "SCALE_OUT_POOL": "Scale-out"}

func standbyPolicyMap(mgr map[string]any) map[string]any {
	sp := vmMap(mgr, "standbyPolicy")
	if sp == nil {
		sp = map[string]any{}
	}
	return sp
}

// standbyProps are a managed group's standby pool: its mode, initial
// delay and stopped and suspended VMs' targets (#2275, #2283).
func standbyProps(mgr map[string]any) []console.Property {
	sp := standbyPolicyMap(mgr)
	return []console.Property{
		{Label: "Mode", Value: standbyModeLabels[vpcOr(vpcStr(sp, "mode"), "MANUAL")]},
		{Label: "Initial delay", Value: strconv.Itoa(int(vpcNum(sp, "initialDelaySec"))) + " seconds"},
		{Label: "Suspended VMs", Value: strconv.Itoa(int(vpcNum(mgr, "targetSuspendedSize")))},
		{Label: "Stopped VMs", Value: strconv.Itoa(int(vpcNum(mgr, "targetStoppedSize")))},
	}
}

// standbyAction is the group's Standby pool edit.
func standbyAction(mgr map[string]any) console.Action {
	sp := standbyPolicyMap(mgr)
	const section = "Standby pool"
	return console.Action{ID: "editstandby", Label: "Edit standby pool", Submit: "Save", Fields: []console.Field{
		{Name: "standbyMode", Label: "Mode", Type: "radio", Section: section, Options: []string{"Manual", "Scale-out"},
			Default: standbyModeLabels[vpcOr(vpcStr(sp, "mode"), "MANUAL")],
			Help:    "Manual: the group does not resume or start VMs in the standby pool when it scales out. Scale-out: the group resumes or starts VMs in the standby pool when it scales out, and replenishes the standby pool afterwards."},
		{Name: "initialDelay", Label: "Initial delay", Type: "text", Section: section, Pattern: `^[0-9]{1,4}$`, Required: true,
			Default: strconv.Itoa(int(vpcNum(sp, "initialDelaySec"))),
			Help:    "The number of seconds that the MIG should wait before suspending or stopping a VM. The initial delay gives the initialization script the time to prepare your VM for quick scale out. 0 to 3600."},
		{Name: "suspendedSize", Label: "Suspended VMs", Type: "text", Section: section, Pattern: `^[0-9]{1,4}$`, Required: true,
			Default: strconv.Itoa(int(vpcNum(mgr, "targetSuspendedSize")))},
		{Name: "stoppedSize", Label: "Stopped VMs", Type: "text", Section: section, Pattern: `^[0-9]{1,4}$`, Required: true,
			Default: strconv.Itoa(int(vpcNum(mgr, "targetStoppedSize")))},
	}}
}

// standbyBody is the patch of Edit standby pool's values.
func standbyBody(values map[string]string) (map[string]any, error) {
	num := func(field, label string) (float64, error) {
		n, err := strconv.Atoi(strings.TrimSpace(values[field]))
		if err != nil || n < 0 {
			return 0, fmt.Errorf("%s must be a non-negative whole number", label)
		}
		return float64(n), nil
	}
	delay, err := num("initialDelay", "Initial delay")
	if err != nil {
		return nil, err
	}
	if delay > 3600 {
		return nil, fmt.Errorf("Initial delay must be between 0 and 3600 seconds")
	}
	suspended, err := num("suspendedSize", "Suspended VMs")
	if err != nil {
		return nil, err
	}
	stopped, err := num("stoppedSize", "Stopped VMs")
	if err != nil {
		return nil, err
	}
	mode := "MANUAL"
	if values["standbyMode"] == "Scale-out" {
		mode = "SCALE_OUT_POOL"
	}
	return map[string]any{"standbyPolicy": map[string]any{"mode": mode, "initialDelaySec": delay},
		"targetSuspendedSize": suspended, "targetStoppedSize": stopped}, nil
}
