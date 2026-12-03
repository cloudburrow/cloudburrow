package main

import (
	"fmt"
	"strings"

	"github.com/cloudburrow/cloudburrow/internal/console"
)

// A managed instance group's target pools in the console (#2319): the
// group's Details list them under Target pools, and Set target pools
// picks them from the target pools of the group's region (an empty pick
// clears them), as instanceGroupManagers.setTargetPools and gcloud's
// set-target-pools take them. Google documents no console steps for a
// group's target pools (target pool-based load balancers are set up with
// gcloud or the API), so this is CloudBurrow's layout of the API's field
// (docs/gaps.md).

// groupRegionOf is a manager's region: its own, or its zone's.
func groupRegionOf(mgr map[string]any) string {
	if r := vpcLast(vpcStr(mgr, "region")); r != "" {
		return r
	}
	return regionOfZone(vpcLast(vpcStr(mgr, "zone")))
}

// targetPoolNames are a manager's target pools, by name.
func targetPoolNames(mgr map[string]any) []string {
	l, _ := mgr["targetPools"].([]any)
	var out []string
	for _, e := range l {
		if s, ok := e.(string); ok {
			out = append(out, vpcLast(s))
		}
	}
	return out
}

// targetPoolsAction is Set target pools.
func (p computeGroupsProvider) targetPoolsAction(project string, mgr map[string]any) console.Action {
	region := groupRegionOf(mgr)
	var opts []string
	if l, err := p.list(project, "regions/"+region+"/targetPools"); err == nil {
		for _, o := range l {
			opts = append(opts, vpcStr(o, "name"))
		}
	}
	return console.Action{ID: "settargetpools", Label: "Set target pools", Submit: "Save", Fields: []console.Field{
		{Name: "targetPools", Label: "Target pools", Type: "multiselect", Options: opts, Default: strings.Join(targetPoolNames(mgr), "\n"),
			Help: "The target pools of " + region + " the group's VMs are added to, existing and new VMs alike. Clear every pool to take the group's VMs out of them; a VM added to a pool by hand stays."}}}
}

// setTargetPools is Set target pools' call: setTargetPools with the
// group's fingerprint.
func (p computeGroupsProvider) setTargetPools(project, mg string, values map[string]string) error {
	mgr, err := p.call("GET", project, mg, nil, nil)
	if err != nil {
		return err
	}
	region := groupRegionOf(mgr)
	pools := []any{}
	for _, n := range splitLines(values["targetPools"]) {
		if strings.Contains(n, "/") {
			return fmt.Errorf("%s: pick target pools of %s by name", n, region)
		}
		pools = append(pools, "regions/"+region+"/targetPools/"+n)
	}
	_, err = p.call("POST", project, mg+"/setTargetPools", nil, map[string]any{"targetPools": pools, "fingerprint": vpcStr(mgr, "fingerprint")})
	return err
}
