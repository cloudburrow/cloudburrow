package main

import (
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"

	"github.com/cloudburrow/cloudburrow/internal/console"
)

// Autohealing on Create instance group and a group's page (#2225), as
// Google's console has it (compute/docs/instance-groups/autohealing-
// instances-in-migs, "Console" steps, read 2026-11-24): an Autohealing
// section whose Health check is "No health check" or one of the project's
// health checks, and an Initial delay in seconds (0 to 3600, 300 in the
// console). The group's page shows the policy in its Details, a Health
// check status column on its VMs, and Edit autohealing.

const noHealthCheck = "No health check"

// healthCheckOptions are the project's health checks as LOCATION/NAME:
// global/NAME, or REGION/NAME for a regional one.
func (p computeGroupsProvider) healthCheckOptions(project string) []string {
	var out []string
	l, err := p.call("GET", project, "aggregated/healthChecks", nil, nil)
	if err != nil {
		return nil
	}
	for scope, v := range vmMap(l, "items") {
		sv, _ := v.(map[string]any)
		for _, hc := range vmMaps(sv, "healthChecks") {
			loc := "global"
			if r, ok := strings.CutPrefix(scope, "regions/"); ok {
				loc = r
			}
			out = append(out, loc+"/"+vpcStr(hc, "name"))
		}
	}
	sort.Strings(out)
	return out
}

// autohealingFields are the Autohealing section, set from the group's
// policy (nil for a new group).
func autohealingFields(mgr map[string]any, hcs []string, section string, when map[string]string) []console.Field {
	hc, delay := noHealthCheck, "300"
	if pols := vmMaps(mgr, "autoHealingPolicies"); len(pols) > 0 {
		hc = healthCheckTarget(vpcStr(pols[0], "healthCheck"))
		delay = strconv.Itoa(int(vpcNum(pols[0], "initialDelaySec")))
	}
	opts := append([]string{noHealthCheck}, hcs...)
	if hc != noHealthCheck && !hasString(opts, hc) {
		opts = append(opts, hc)
	}
	f := []console.Field{
		{Name: "healthCheck", Label: "Health check", Type: "select", Default: hc, Options: opts, Section: section, VisibleWhen: when,
			Help: "The group recreates a VM its health check finds unhealthy. Allow Google's probe ranges, 35.191.0.0/16 and 130.211.0.0/22, on the probed port."},
	}
	if len(opts) > 1 {
		f = append(f, console.Field{Name: "initialDelay", Label: "Initial delay", Type: "text", Default: delay, Pattern: `^[0-9]{1,4}$`,
			Section: section, VisibleWhen: when, ShowWhen: "healthCheck=" + strings.Join(opts[1:], "|"),
			Help: "Seconds a new VM has to start before its health check counts: 0 to 3600."})
	}
	return f
}

// healthCheckTarget is a health check link as LOCATION/NAME.
func healthCheckTarget(link string) string {
	rel := relInProject(link)
	if loc, name, ok := strings.Cut(rel, "/healthChecks/"); ok {
		return strings.TrimPrefix(loc, "regions/") + "/" + name
	}
	return rel
}

// autohealingPolicies reads the Autohealing section: nil for No health
// check.
func autohealingPolicies(values map[string]string) ([]any, error) {
	hc := strings.TrimSpace(vpcOr(values["healthCheck"], noHealthCheck))
	if hc == noHealthCheck {
		return []any{}, nil
	}
	loc, name, ok := strings.Cut(hc, "/")
	if !ok || name == "" {
		return nil, fmt.Errorf("health check: %q is not LOCATION/NAME", hc)
	}
	delay, err := strconv.Atoi(strings.TrimSpace(vpcOr(values["initialDelay"], "300")))
	if err != nil || delay < 0 || delay > 3600 {
		return nil, errors.New("initial delay: must be 0 to 3600 seconds")
	}
	link := "global/healthChecks/" + name
	if loc != "global" {
		link = "regions/" + loc + "/healthChecks/" + name
	}
	return []any{map[string]any{"healthCheck": link, "initialDelaySec": float64(delay)}}, nil
}

// autohealingProps are a group's Autohealing details.
func autohealingProps(mgr map[string]any) []console.Property {
	pols := vmMaps(mgr, "autoHealingPolicies")
	if len(pols) == 0 {
		return []console.Property{{Label: "Health check", Value: noHealthCheck}}
	}
	return []console.Property{{Label: "Health check", Value: healthCheckTarget(vpcStr(pols[0], "healthCheck"))},
		{Label: "Initial delay", Value: strconv.Itoa(int(vpcNum(pols[0], "initialDelaySec"))) + " seconds"}}
}

// healthStatusLabel is a managed instance's Health check status.
func healthStatusLabel(mi map[string]any) string {
	ih := vmMaps(mi, "instanceHealth")
	if len(ih) == 0 {
		return "—"
	}
	s := vpcStr(ih[0], "detailedHealthState")
	return map[string]string{"HEALTHY": "Healthy", "UNHEALTHY": "Unhealthy", "TIMEOUT": "Timeout", "DRAINING": "Draining", "UNKNOWN": "Unknown"}[s]
}

func (p computeGroupsProvider) autohealingAction(project string, mgr map[string]any) console.Action {
	fields := append(autohealingFields(mgr, p.healthCheckOptions(project), "", nil), lifecycleFields(mgr, "", "", nil)...)
	if vpcStr(mgr, "region") != "" {
		fields = append(fields, changingZoneField(mgr, "", nil, ""))
	}
	return console.Action{ID: "editautohealing", Label: "Edit autohealing", Submit: "Save", Fields: fields}
}

// setAutohealing is Edit autohealing: the group patched with the policy,
// or with none.
func (p computeGroupsProvider) setAutohealing(project, mg string, values map[string]string) error {
	pols, err := autohealingPolicies(values)
	if err != nil {
		return err
	}
	body := map[string]any{"autoHealingPolicies": pols}
	if lc := lifecyclePolicy(values); lc != nil {
		body["instanceLifecyclePolicy"] = lc
	}
	if v, ok := values["allowChangingZone"]; ok && strings.HasPrefix(mg, "regions/") {
		lc, _ := body["instanceLifecyclePolicy"].(map[string]any)
		if lc == nil {
			lc = map[string]any{}
		}
		lc["onRepair"] = map[string]any{"allowChangingZone": checkedYesNo(v)}
		body["instanceLifecyclePolicy"] = lc
	}
	_, err = p.call("PATCH", project, mg, nil, body)
	return err
}

// Instance lifecycle (#2220, #2225), as Google's console has it under Edit,
// "Instance lifecycle and autohealing" (compute/docs/instance-groups/turn-
// off-vm-repairs-in-mig and update-on-repair, read 2026-11-28): Action on
// failure's "Default action on failure" (Repair instance or No action),
// Autohealing's "On failed health check" (Default action, Repair instance
// or No action), and "Updates during VM instance repair" (Keep the same
// instance configuration, or Update the instance configuration).

var lifecycleLabels = map[string]map[string]string{
	"defaultActionOnFailure": {"REPAIR": "Repair instance", "DO_NOTHING": "No action"},
	"onFailedHealthCheck":    {"DEFAULT_ACTION": "Default action", "REPAIR": "Repair instance", "DO_NOTHING": "No action"},
	"forceUpdateOnRepair":    {"NO": "Keep the same instance configuration", "YES": "Update the instance configuration"},
}

// lifecycleFields are the instance lifecycle fields, set from the group's
// policy (nil for a new group): On failed health check in healSection
// (first, so that it follows the Autohealing fields), then Default action
// on failure and Updates during VM instance repair in section.
func lifecycleFields(mgr map[string]any, section, healSection string, when map[string]string) []console.Field {
	lc := vmMap(mgr, "instanceLifecyclePolicy")
	def := func(k, d string) string { return vpcOr(vpcStr(lc, k), d) }
	return []console.Field{
		{Name: "onFailedHealthCheck", Label: "On failed health check", Type: "select", Default: def("onFailedHealthCheck", "DEFAULT_ACTION"),
			Options: []string{"DEFAULT_ACTION", "REPAIR", "DO_NOTHING"}, OptionLabels: lifecycleLabels["onFailedHealthCheck"], Section: healSection, VisibleWhen: when,
			Help: "Default action follows Default action on failure."},
		{Name: "defaultActionOnFailure", Label: "Default action on failure", Type: "select", Default: def("defaultActionOnFailure", "REPAIR"),
			Options: []string{"REPAIR", "DO_NOTHING"}, OptionLabels: lifecycleLabels["defaultActionOnFailure"], Section: section, VisibleWhen: when,
			Help: "Repair instance recreates a VM that fails or is stopped or deleted outside the group. Not with autoscaling, or with VMs the group stopped or suspended."},
		{Name: "forceUpdateOnRepair", Label: "Updates during VM instance repair", Type: "radio", Default: def("forceUpdateOnRepair", "NO"),
			Options: []string{"NO", "YES"}, OptionLabels: lifecycleLabels["forceUpdateOnRepair"], Section: section, VisibleWhen: when,
			Help: "Keep the same instance configuration recreates a VM from the template it was made from; Update applies the group's template."},
	}
}

// changingZoneField is a regional group's "Change zone during VM instance
// repair" (#2275), as Google's console has it in VM instance lifecycle
// (compute/docs/instance-groups/repair-vm-in-alternate-zone, read
// 2026-11-28): the checkbox "Allow repair of VMs in an alternate zone",
// which needs Updates during VM instance repair's Update the instance
// configuration and the Balanced or Any shape.
func changingZoneField(mgr map[string]any, section string, when map[string]string, showWhen string) console.Field {
	def := "false"
	if vpcStr(vmMap(vmMap(mgr, "instanceLifecyclePolicy"), "onRepair"), "allowChangingZone") == "YES" {
		def = "true"
	}
	return console.Field{Name: "allowChangingZone", Label: "Allow repair of VMs in an alternate zone", Type: "checkbox", Default: def,
		Section: section, VisibleWhen: when, ShowWhen: showWhen,
		Help: "Change zone during VM instance repair: when a VM cannot be repaired in its zone, the group repairs it in another of its zones. Needs Update the instance configuration and the Balanced or Any shape."}
}

// checkedYesNo is a checkbox's value as YES or NO.
func checkedYesNo(v string) string {
	if v == "true" || v == "on" {
		return "YES"
	}
	return "NO"
}

// lifecyclePolicy reads the instance lifecycle fields: nil when none was
// given.
func lifecyclePolicy(values map[string]string) map[string]any {
	var out map[string]any
	for k, labels := range lifecycleLabels {
		v := strings.TrimSpace(values[k])
		if v == "" {
			continue
		}
		for val, label := range labels {
			if v == label {
				v = val
			}
		}
		if out == nil {
			out = map[string]any{}
		}
		out[k] = v
	}
	return out
}

// lifecycleProps are a group's Instance lifecycle details.
func lifecycleProps(mgr map[string]any) []console.Property {
	lc := vmMap(mgr, "instanceLifecyclePolicy")
	label := func(k, d string) string { return lifecycleLabels[k][vpcOr(vpcStr(lc, k), d)] }
	props := []console.Property{
		{Label: "Default action on failure", Value: label("defaultActionOnFailure", "REPAIR")},
		{Label: "On failed health check", Value: label("onFailedHealthCheck", "DEFAULT_ACTION")},
		{Label: "Updates during VM instance repair", Value: label("forceUpdateOnRepair", "NO")},
	}
	if vpcStr(mgr, "region") != "" {
		v := "Repair in the original zone"
		if vpcStr(vmMap(lc, "onRepair"), "allowChangingZone") == "YES" {
			v = "Allow repair of VMs in an alternate zone"
		}
		props = append(props, console.Property{Label: "Change zone during VM instance repair", Value: v})
	}
	return props
}

// standbyProps are a managed group's stopped and suspended VMs' targets
// (#2275), as Google's console names them under Standby pool.
func standbyProps(mgr map[string]any) []console.Property {
	return []console.Property{
		{Label: "Stopped VMs", Value: strconv.Itoa(int(vpcNum(mgr, "targetStoppedSize")))},
		{Label: "Suspended VMs", Value: strconv.Itoa(int(vpcNum(mgr, "targetSuspendedSize")))},
	}
}
