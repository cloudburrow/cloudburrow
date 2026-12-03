package main

import (
	"fmt"
	"sort"
	"strconv"
	"strings"

	"github.com/cloudburrow/cloudburrow/internal/console"
)

// A managed instance group's all-instances configuration, instance
// flexibility, target distribution shape and target size policy in the
// console (#2319).
//
// Google's console (set-mig-aic, read 2026-12-02) edits the all-instances
// configuration under Edit, "Instance template & overrides", "All-instances
// configuration" (Manage metadata, Manage labels), and the group's Details
// show an "All instances configuration" section with Last modified and
// Status, "Applied to all VMs" or "Pending VM update". Here that is the
// action All-instances configuration and the Details section of that name.
// Instance flexibility, the target distribution shape of a regional group
// and the target size policy are edited by Instance flexibility, Target
// distribution shape and Target size policy; Google documents no console
// steps for changing them after creation, so those are CloudBurrow's
// layout of the API's fields (docs/gaps.md).

// kvRows are a map's entries as key/value group rows, sorted by key.
func kvRows(m map[string]any) []map[string]string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var out []map[string]string
	for _, k := range keys {
		v, _ := m[k].(string)
		out = append(out, map[string]string{"key": k, "value": v})
	}
	return out
}

// aicPropsOf are a manager's allInstancesConfig.properties.
func aicPropsOf(mgr map[string]any) map[string]any {
	return vmMap(vmMap(mgr, "allInstancesConfig"), "properties")
}

// aicAction is All-instances configuration.
func aicAction(mgr map[string]any) console.Action {
	const section = "All-instances configuration"
	help := "Overrides the instance template's for every VM of the group. With Automatic updates the group applies a change to its VMs itself; with Selective updates, apply it with Update VMs."
	kv := []console.Field{{Name: "key", Label: "Key", Type: "text", Required: true}, {Name: "value", Label: "Value", Type: "text"}}
	return console.Action{ID: "editaic", Label: "All-instances configuration", Submit: "Save", Fields: []console.Field{
		{Name: "aicMetadata", Label: "Metadata", Type: console.GroupFieldType, AddLabel: "Add item", Section: section, Group: kv,
			Default: console.FormatGroup(kvRows(vmMap(aicPropsOf(mgr), "metadata"))), Help: help},
		{Name: "aicLabels", Label: "Labels", Type: console.GroupFieldType, AddLabel: "Add label", Section: section, Group: kv,
			Default: console.FormatGroup(kvRows(vmMap(aicPropsOf(mgr), "labels")))},
	}}
}

// aicPatch is All-instances configuration's patch: the given entries set,
// the others the group has deleted (null), or the whole configuration
// cleared when none is given.
func aicPatch(mgr map[string]any, values map[string]string) (map[string]any, error) {
	props := map[string]any{}
	empty := true
	for field, key := range map[string]string{"aicMetadata": "metadata", "aicLabels": "labels"} {
		rows, err := console.ParseGroup(values[field])
		if err != nil {
			return nil, fmt.Errorf("%s: %w", key, err)
		}
		want := map[string]any{}
		for _, r := range rows {
			k := strings.TrimSpace(r["key"])
			if k == "" {
				continue
			}
			want[k] = r["value"]
		}
		for k := range vmMap(aicPropsOf(mgr), key) {
			if _, keep := want[k]; !keep {
				want[k] = nil
			}
		}
		for _, v := range want {
			if v != nil {
				empty = false
			}
		}
		props[key] = want
	}
	if empty {
		return map[string]any{"allInstancesConfig": nil}, nil
	}
	return map[string]any{"allInstancesConfig": map[string]any{"properties": props}}, nil
}

// aicProps are Details' All instances configuration section.
func aicDetailProps(mgr map[string]any) []console.Property {
	kv := func(m map[string]any) string {
		var out []string
		for _, r := range kvRows(m) {
			out = append(out, r["key"]+"="+r["value"])
		}
		return vpcDash(strings.Join(out, ", "))
	}
	st := vmMap(vmMap(mgr, "status"), "allInstancesConfig")
	status := "—"
	if vpcStr(st, "currentRevision") != "" {
		status = "Applied to all VMs"
		if st["effective"] == false {
			status = "Pending VM update"
		}
	}
	return []console.Property{
		{Label: "Metadata", Value: kv(vmMap(aicPropsOf(mgr), "metadata"))},
		{Label: "Labels", Value: kv(vmMap(aicPropsOf(mgr), "labels"))},
		{Label: "Last modified", Value: vpcDash(vpcStr(st, "currentRevision"))},
		{Label: "Configuration status", Value: status},
	}
}

// flexRows are a manager's instance selections as group rows, by rank
// then name.
func flexRows(mgr map[string]any) []map[string]string {
	sel := vmMap(vmMap(mgr, "instanceFlexibilityPolicy"), "instanceSelections")
	names := make([]string, 0, len(sel))
	for n := range sel {
		names = append(names, n)
	}
	sort.Slice(names, func(i, j int) bool {
		ri, rj := vpcNum(vmMap(sel, names[i]), "rank"), vpcNum(vmMap(sel, names[j]), "rank")
		if ri != rj {
			return ri < rj
		}
		return names[i] < names[j]
	})
	var out []map[string]string
	for _, n := range names {
		s := vmMap(sel, n)
		var mts []string
		for _, e := range listAny(s["machineTypes"]) {
			if t, ok := e.(string); ok {
				mts = append(mts, vpcLast(t))
			}
		}
		out = append(out, map[string]string{"name": n, "rank": strconv.Itoa(int(vpcNum(s, "rank"))), "machineTypes": strings.Join(mts, ", ")})
	}
	return out
}

// flexSummary is Details' Instance flexibility value.
func flexSummary(mgr map[string]any) string {
	var out []string
	for _, r := range flexRows(mgr) {
		out = append(out, r["name"]+" (rank "+r["rank"]+"): "+r["machineTypes"])
	}
	return vpcDash(strings.Join(out, "; "))
}

// flexAction is Instance flexibility: a regional group's instance
// selections.
func flexAction(mgr map[string]any) console.Action {
	if vpcStr(mgr, "region") == "" {
		return console.Action{ID: "editflex", Label: "Instance flexibility",
			Unavailable: "Zonal managed instance groups don't support instance flexibility: use a regional group with the Any single zone target distribution shape."}
	}
	return console.Action{ID: "editflex", Label: "Instance flexibility", Submit: "Save", Fields: []console.Field{
		{Name: "selections", Label: "Instance selections", Type: console.GroupFieldType, AddLabel: "Add instance selection", Section: "Instance flexibility",
			Default: console.FormatGroup(flexRows(mgr)),
			Help:    "Machine types that override the instance template's. The group makes each new VM with the most preferred type available: rank 0 first. Machine types must be unique across selections. Not with the Even shape, Automatic updates, canary updates or a standby pool.",
			Group: []console.Field{
				{Name: "name", Label: "Name", Type: "text", Required: true, Pattern: computeNamePattern},
				{Name: "rank", Label: "Rank", Type: "text", Pattern: `^[0-9]{0,4}$`},
				{Name: "machineTypes", Label: "Machine types", Type: "text", Required: true, Help: "Comma-separated, such as e2-standard-2, n2-standard-2"},
			}},
	}}
}

// flexPatch is Instance flexibility's patch: the selections given, the
// group's others removed (null); none clears the policy.
func flexPatch(mgr map[string]any, values map[string]string) (map[string]any, error) {
	rows, err := console.ParseGroup(values["selections"])
	if err != nil {
		return nil, fmt.Errorf("instance selections: %w", err)
	}
	sel := map[string]any{}
	for _, r := range rows {
		name := strings.TrimSpace(r["name"])
		if name == "" {
			continue
		}
		var mts []any
		for _, t := range strings.Split(r["machineTypes"], ",") {
			if t = strings.TrimSpace(t); t != "" {
				mts = append(mts, t)
			}
		}
		s := map[string]any{"machineTypes": mts}
		if rk := strings.TrimSpace(r["rank"]); rk != "" {
			n, err := strconv.Atoi(rk)
			if err != nil || n < 0 {
				return nil, fmt.Errorf("%s: the rank must be a non-negative whole number", name)
			}
			s["rank"] = n
		}
		sel[name] = s
	}
	if len(sel) == 0 {
		return map[string]any{"instanceFlexibilityPolicy": nil}, nil
	}
	for n := range vmMap(vmMap(mgr, "instanceFlexibilityPolicy"), "instanceSelections") {
		if _, keep := sel[n]; !keep {
			sel[n] = nil
		}
	}
	return map[string]any{"instanceFlexibilityPolicy": map[string]any{"instanceSelections": sel}}, nil
}

// shapeLabels are the Target distribution shape choices' labels.
var shapeLabels = map[string]string{"EVEN": "Even", "BALANCED": "Balanced", "ANY": "Any", "ANY_SINGLE_ZONE": "Any single zone"}

// shapeAction is Target distribution shape, a regional group's.
func shapeAction(mgr map[string]any) console.Action {
	if vpcStr(mgr, "region") == "" {
		return console.Action{ID: "editshape", Label: "Target distribution shape", Unavailable: "A zonal group's VMs are all in its zone."}
	}
	return console.Action{ID: "editshape", Label: "Target distribution shape", Submit: "Save", Fields: []console.Field{
		{Name: "targetShape", Label: "Target distribution shape", Type: "radio", Options: targetShapes, OptionLabels: shapeLabels,
			Default: vpcOr(vpcStr(vmMap(mgr, "distributionPolicy"), "targetShape"), "EVEN"),
			Help:    "Even keeps the VMs' counts within one of each other in every zone. Balanced spreads them as evenly as resources allow. Any makes them where resources are available. Any single zone keeps all of them in one zone. Only Even works with proactive redistribution; the zones themselves can't be changed."}}}
}

// sizePolicyAction is Target size policy.
func sizePolicyAction(mgr map[string]any) console.Action {
	return console.Action{ID: "editsizepolicy", Label: "Target size policy", Submit: "Save", Fields: []console.Field{
		{Name: "mode", Label: "VM creation", Type: "radio", Options: []string{"INDIVIDUAL", "BULK"},
			OptionLabels: map[string]string{"INDIVIDUAL": "Individually", "BULK": "All at once (bulk)"},
			Default:      vpcOr(vpcStr(vmMap(mgr, "targetSizePolicy"), "mode"), "INDIVIDUAL"),
			Help:         "Individually: the group makes the VMs it can and keeps trying the rest. All at once: if the group can't make every VM of a resize, it makes none and waits until it can make them all."}}}
}

// sizePolicyLabel is Details' Target size policy value.
func sizePolicyLabel(mgr map[string]any) string {
	if vpcStr(vmMap(mgr, "targetSizePolicy"), "mode") == "BULK" {
		return "All at once (bulk)"
	}
	return "Individually"
}

// actMIGConfig runs All-instances configuration, Instance flexibility,
// Target distribution shape and Target size policy on manager mg: whether
// action is one of them, and its error.
func (p computeGroupsProvider) actMIGConfig(project, mg, action string, values map[string]string) (bool, error) {
	switch action {
	case "editaic", "editflex", "editshape", "editsizepolicy":
	default:
		return false, nil
	}
	mgr, err := p.call("GET", project, mg, nil, nil)
	if err != nil {
		return true, err
	}
	var body map[string]any
	switch action {
	case "editaic":
		body, err = aicPatch(mgr, values)
	case "editflex":
		body, err = flexPatch(mgr, values)
	case "editshape":
		body = map[string]any{"distributionPolicy": map[string]any{"targetShape": vpcOr(values["targetShape"], "EVEN")}}
	case "editsizepolicy":
		body = map[string]any{"targetSizePolicy": map[string]any{"mode": vpcOr(values["mode"], "INDIVIDUAL")}}
	}
	if err != nil {
		return true, err
	}
	_, err = p.call("PATCH", project, mg, nil, body)
	return true, err
}
