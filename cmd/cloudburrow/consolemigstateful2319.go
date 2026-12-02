package main

// Stateful managed instance groups in the console (#2319), as Google's
// console has them (configuring-stateful-disks-in-migs, configuring-
// stateful-ip-addresses-in-migs, read 2026-12-01): the Create instance
// group page's "New managed instance group (stateful)" with its Stateful
// configuration (each stateful disk by device name, Detach disk or Delete
// disk on permanent instance deletion; the internal and external IPs,
// Detach IP or Delete IP); the group page's "Stateful & per-instance
// configuration" edit of the group config; per-instance configs listed,
// set, deleted, and VMs added by name with theirs (createInstances).

import (
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/cloudburrow/cloudburrow/internal/console"
)

const (
	groupStateful = "New managed instance group (stateful)"

	// The On permanent instance deletion choices, Google's words.
	statefulDetachDisk = "Detach disk"
	statefulDeleteDisk = "Delete disk"
	statefulDetachIP   = "Detach IP"
	statefulDeleteIP   = "Delete IP"

	// picsField carries the per-instance configs checked on a group's page.
	picsField = "configs"
)

// statefulAutoDelete is an On permanent instance deletion choice's
// autoDelete.
func statefulAutoDelete(choice string) string {
	if choice == statefulDeleteDisk || choice == statefulDeleteIP {
		return "ON_PERMANENT_INSTANCE_DELETION"
	}
	return "NEVER"
}

func statefulChoice(autoDelete string, disk bool) string {
	switch {
	case disk && autoDelete == "ON_PERMANENT_INSTANCE_DELETION":
		return statefulDeleteDisk
	case disk:
		return statefulDetachDisk
	case autoDelete == "ON_PERMANENT_INSTANCE_DELETION":
		return statefulDeleteIP
	}
	return statefulDetachIP
}

// statefulConfigFields are the Stateful configuration fields: the
// stateful disks' rows, nic0's internal and external IPs. mgr, when set,
// gives their current values.
func statefulConfigFields(mgr map[string]any, section string, when map[string]string) []console.Field {
	ps := vmMap(vmMap(mgr, "statefulPolicy"), "preservedState")
	var rows []map[string]string
	disks := vmMap(ps, "disks")
	for _, dev := range sortedMapKeys(disks) {
		rows = append(rows, map[string]string{"deviceName": dev, "onDelete": statefulChoice(vpcStr(vmMap(disks, dev), "autoDelete"), true)})
	}
	ip := func(kind, label string) []console.Field {
		cur := vmMap(vmMap(ps, kind), "nic0")
		on := "false"
		if cur != nil {
			on = "true"
		}
		return []console.Field{
			{Name: kind, Label: label, Type: "checkbox", Default: on, Section: section, VisibleWhen: when,
				Help: "Keep nic0's " + map[string]string{"internalIPs": "internal", "externalIPs": "external"}[kind] + " IP address when the group recreates, repairs or updates the VM: an ephemeral address is promoted to a static one."},
			{Name: kind + "OnDelete", Label: "On permanent instance deletion", Type: "radio", Section: section, VisibleWhen: when, ShowWhen: kind,
				Options: []string{statefulDetachIP, statefulDeleteIP}, Default: statefulChoice(vpcStr(cur, "autoDelete"), false)},
		}
	}
	fields := []console.Field{{Name: "statefulDisks", Label: "Stateful disks", Type: console.GroupFieldType, Section: section, VisibleWhen: when,
		AddLabel: "Add stateful disk", Default: console.FormatGroup(rows),
		Help: "A disk of the instance template, by its device name (the boot disk's is persistent-disk-0 unless the template names it), kept when the group recreates, repairs or updates the VM.",
		Group: []console.Field{
			{Name: "deviceName", Label: "Device name", Type: "text", Required: true, Pattern: computeNamePattern},
			{Name: "onDelete", Label: "On permanent instance deletion", Type: "select", Options: []string{statefulDetachDisk, statefulDeleteDisk}, Default: statefulDetachDisk},
		}}}
	fields = append(fields, ip("internalIPs", "Internal IP")...)
	return append(fields, ip("externalIPs", "External IP")...)
}

func sortedMapKeys(m map[string]any) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// statefulPolicyOf is the Stateful configuration's values as a
// statefulPolicy, nil for none. cur, when set, is the group's policy: what
// it has and the values drop is null (a JSON merge patch's removal).
func statefulPolicyOf(values map[string]string, cur map[string]any) (map[string]any, error) {
	rows, err := console.ParseGroup(values["statefulDisks"])
	if err != nil {
		return nil, fmt.Errorf("stateful disks: %w", err)
	}
	disks := map[string]any{}
	for _, r := range rows {
		dev := strings.TrimSpace(r["deviceName"])
		if dev == "" {
			return nil, errors.New("stateful disks: each needs a device name")
		}
		if _, dup := disks[dev]; dup {
			return nil, fmt.Errorf("stateful disks: %s is listed twice", dev)
		}
		disks[dev] = map[string]any{"autoDelete": statefulAutoDelete(vpcOr(r["onDelete"], statefulDetachDisk))}
	}
	ps := map[string]any{}
	old := vmMap(vmMap(cur, "statefulPolicy"), "preservedState")
	for dev := range vmMap(old, "disks") {
		if _, kept := disks[dev]; !kept {
			disks[dev] = nil
		}
	}
	if len(disks) > 0 {
		ps["disks"] = disks
	}
	for _, kind := range []string{"internalIPs", "externalIPs"} {
		switch {
		case values[kind] == "true":
			ps[kind] = map[string]any{"nic0": map[string]any{"autoDelete": statefulAutoDelete(vpcOr(values[kind+"OnDelete"], statefulDetachIP))}}
		case vmMap(vmMap(old, kind), "nic0") != nil:
			ps[kind] = map[string]any{"nic0": nil}
		}
	}
	if len(ps) == 0 {
		return nil, nil
	}
	return map[string]any{"preservedState": ps}, nil
}

// statefulProps are the group page's Stateful configuration: its
// stateful disks and IPs, and whether its per-instance configs are all
// applied.
func statefulProps(mgr map[string]any) []console.Property {
	ps := vmMap(vmMap(mgr, "statefulPolicy"), "preservedState")
	var disks []string
	for _, dev := range sortedMapKeys(vmMap(ps, "disks")) {
		disks = append(disks, dev+" ("+statefulChoice(vpcStr(vmMap(vmMap(ps, "disks"), dev), "autoDelete"), true)+")")
	}
	ip := func(kind string) string {
		if n := vmMap(vmMap(ps, kind), "nic0"); n != nil {
			return "nic0 (" + statefulChoice(vpcStr(n, "autoDelete"), false) + ")"
		}
		return "—"
	}
	st := vmMap(vmMap(mgr, "status"), "stateful")
	applied := "Yes"
	if v, ok := vmMap(st, "perInstanceConfigs")["allEffective"].(bool); ok && !v {
		applied = "No: some per-instance configs are not applied yet"
	}
	return []console.Property{
		{Label: "Stateful disks", Value: vpcDash(strings.Join(disks, ", "))},
		{Label: "Stateful internal IP", Value: ip("internalIPs")},
		{Label: "Stateful external IP", Value: ip("externalIPs")},
		{Label: "Per-instance configs applied", Value: applied},
	}
}

// hasStatefulConfig is the group's status.stateful.hasStatefulConfig.
func hasStatefulConfig(mgr map[string]any) bool {
	v, _ := vmMap(vmMap(mgr, "status"), "stateful")["hasStatefulConfig"].(bool)
	return v
}

// statefulAction is the group page's "Stateful & per-instance
// configuration": the group config.
func statefulAction(mgr map[string]any) console.Action {
	return console.Action{ID: "editstateful", Label: "Stateful & per-instance configuration", Submit: "Save",
		Fields: statefulConfigFields(mgr, "Group config", nil)}
}

// picFields are a per-instance config's fields: its VM (name), its
// stateful disks (device name, source, mode, On permanent instance
// deletion), metadata and nic0's IPs.
func picFields(nameLabel, nameHelp string) []console.Field {
	return []console.Field{
		{Name: "instance", Label: nameLabel, Type: "text", Required: true, Pattern: computeNamePattern, Help: nameHelp},
		{Name: "picDisks", Label: "Stateful disks", Type: console.GroupFieldType, AddLabel: "Add disk", Section: "Per-instance config",
			Help: "An existing disk the VM keeps, by device name: a zonal disk of the VM's zone, or a regional disk with a replica there.",
			Group: []console.Field{
				{Name: "deviceName", Label: "Device name", Type: "text", Required: true, Pattern: computeNamePattern},
				{Name: "source", Label: "Disk", Type: "text", Required: true, Help: "zones/ZONE/disks/NAME or regions/REGION/disks/NAME"},
				{Name: "mode", Label: "Mode", Type: "select", Options: []string{"READ_WRITE", "READ_ONLY"}, Default: "READ_WRITE",
					OptionLabels: map[string]string{"READ_WRITE": "Read/write", "READ_ONLY": "Read only"}},
				{Name: "onDelete", Label: "On permanent instance deletion", Type: "select", Options: []string{statefulDetachDisk, statefulDeleteDisk}, Default: statefulDetachDisk},
			}},
		{Name: "picMetadata", Label: "Metadata", Type: console.GroupFieldType, AddLabel: "Add item", Section: "Per-instance config",
			Group: []console.Field{
				{Name: "key", Label: "Key", Type: "text", Required: true},
				{Name: "value", Label: "Value", Type: "text"},
			}},
		{Name: "picInternalIP", Label: "Internal IP", Type: "text", Section: "Per-instance config",
			Help: "Optional: nic0's internal IP, an address (10.128.0.5) or a reserved static address (regions/REGION/addresses/NAME)."},
		{Name: "picExternalIP", Label: "External IP", Type: "text", Section: "Per-instance config",
			Help: "Optional: nic0's external IP, a reserved static address (its IP or regions/REGION/addresses/NAME)."},
	}
}

// picOf is a per-instance config's values as a perInstanceConfig.
func picOf(values map[string]string) (map[string]any, error) {
	name := strings.TrimSpace(values["instance"])
	if name == "" {
		return nil, errors.New("name the VM")
	}
	ps := map[string]any{}
	rows, err := console.ParseGroup(values["picDisks"])
	if err != nil {
		return nil, fmt.Errorf("stateful disks: %w", err)
	}
	if len(rows) > 0 {
		disks := map[string]any{}
		for _, r := range rows {
			disks[strings.TrimSpace(r["deviceName"])] = map[string]any{"source": strings.TrimSpace(r["source"]),
				"mode": vpcOr(r["mode"], "READ_WRITE"), "autoDelete": statefulAutoDelete(vpcOr(r["onDelete"], statefulDetachDisk))}
		}
		ps["disks"] = disks
	}
	md, err := console.ParseGroup(values["picMetadata"])
	if err != nil {
		return nil, fmt.Errorf("metadata: %w", err)
	}
	if len(md) > 0 {
		m := map[string]any{}
		for _, r := range md {
			m[strings.TrimSpace(r["key"])] = r["value"]
		}
		ps["metadata"] = m
	}
	for field, kind := range map[string]string{"picInternalIP": "internalIPs", "picExternalIP": "externalIPs"} {
		v := strings.TrimSpace(values[field])
		if v == "" {
			continue
		}
		ia := map[string]any{"literal": v}
		if strings.Contains(v, "/addresses/") {
			ia = map[string]any{"address": v}
		}
		ps[kind] = map[string]any{"nic0": map[string]any{"ipAddress": ia}}
	}
	pic := map[string]any{"name": name}
	if len(ps) > 0 {
		pic["preservedState"] = ps
	}
	return pic, nil
}

// picActions are a managed group's per-instance config actions: Add
// instance (createInstances), Set per-instance config, and Delete of the
// checked configs.
func picActions() []console.Action {
	return []console.Action{
		{ID: "createvm", Label: "Add instance", Submit: "Create", Fields: picFields("Name", "The new VM's name: the group's target size goes up by one.")},
		{ID: "setpic", Label: "Set per-instance config", Submit: "Save", Fields: picFields("VM instance", "A VM of the group. Its config replaces any it has; the group applies it as its update policy says.")},
	}
}

func picSelectActions() []console.Action {
	return []console.Action{{ID: "deletepics", Label: "Delete", SelectionField: picsField, Fields: []console.Field{{Name: picsField, Type: "hidden"}},
		ConfirmStyle: console.DeleteConfirmClick, Destructive: true, ConfirmTitle: "Delete per-instance configs?",
		Confirm: "The checked per-instance configs are deleted once the group applies the change: their disks are detached, and their IPs and metadata are no longer kept."}}
}

// picsSection is the group page's Per-instance configs: each config's
// status and preserved state.
func (p computeGroupsProvider) picsSection(project, mg string) console.Section {
	l := console.Listing{Columns: []string{"Status", "Disks", "Internal IP", "External IP", "Metadata"}, Noun: "per-instance configs", SelectActions: picSelectActions()}
	out, err := p.call("POST", project, mg+"/listPerInstanceConfigs", nil, map[string]any{})
	if err != nil {
		l.Unavailable = err.Error()
	}
	ipOf := func(ps map[string]any, kind string) string {
		ia := vmMap(vmMap(vmMap(ps, kind), "nic0"), "ipAddress")
		if a := vpcStr(ia, "address"); a != "" {
			return vpcLast(a)
		}
		return vpcDash(vpcStr(ia, "literal"))
	}
	for _, it := range vmMaps(out, "items") {
		ps := vmMap(it, "preservedState")
		var disks, md []string
		for _, dev := range sortedMapKeys(vmMap(ps, "disks")) {
			disks = append(disks, dev+": "+vpcLast(vpcStr(vmMap(vmMap(ps, "disks"), dev), "source")))
		}
		for _, k := range sortedMapKeys(vmMap(ps, "metadata")) {
			md = append(md, k+"="+vpcStr(vmMap(ps, "metadata"), k))
		}
		l.Items = append(l.Items, console.Resource{Name: vpcStr(it, "name"), Selectable: true, Fields: map[string]string{
			"Status": picStatusLabel(vpcStr(it, "status")), "Disks": vpcDash(strings.Join(disks, ", ")),
			"Internal IP": ipOf(ps, "internalIPs"), "External IP": ipOf(ps, "externalIPs"), "Metadata": vpcDash(strings.Join(md, ", "))}})
	}
	l.Total = len(l.Items)
	return console.Section{ID: "configs", Label: "Per-instance configs", Listing: l}
}

func picStatusLabel(s string) string {
	if l, ok := map[string]string{"EFFECTIVE": "Effective", "UNAPPLIED": "Not applied", "APPLYING": "Applying",
		"UNAPPLIED_DELETION": "Deletion not applied", "DELETING": "Deleting"}[s]; ok {
		return l
	}
	return vpcDash(s)
}

// actStateful runs the stateful actions; ok false for another action.
func (p computeGroupsProvider) actStateful(project, mg string, action string, values map[string]string) (bool, error) {
	switch action {
	case "editstateful":
		mgr, err := p.call("GET", project, mg, nil, nil)
		if err != nil {
			return true, err
		}
		pol, err := statefulPolicyOf(values, mgr)
		if err != nil {
			return true, err
		}
		var body any = pol
		if pol == nil {
			body = nil
		}
		_, err = p.call("PATCH", project, mg, nil, map[string]any{"statefulPolicy": body})
		return true, err
	case "createvm":
		pic, err := picOf(values)
		if err != nil {
			return true, err
		}
		_, err = p.call("POST", project, mg+"/createInstances", nil, map[string]any{"instances": []any{pic}})
		return true, err
	case "setpic":
		pic, err := picOf(values)
		if err != nil {
			return true, err
		}
		_, err = p.call("POST", project, mg+"/updatePerInstanceConfigs", nil, map[string]any{"perInstanceConfigs": []any{pic}})
		return true, err
	case "deletepics":
		names := vpcList(values[picsField])
		if len(names) == 0 {
			return true, errors.New("check one or more per-instance configs first")
		}
		_, err := p.call("POST", project, mg+"/deletePerInstanceConfigs", nil, map[string]any{"names": names})
		return true, err
	}
	return false, nil
}
