package compute

import (
	"fmt"
	"net"
	"net/http"
	"regexp"
	"strconv"
	"strings"
)

// Stateful managed instance groups (#2319), zonal and regional, as Google
// documents them (instance-groups/stateful-migs, configuring-stateful-
// migs, configuring-stateful-disks-in-migs, configuring-stateful-ip-
// addresses-in-migs, configuring-stateful-metadata-in-migs, preserved-
// state, applying-viewing-removing-stateful-config-in-migs and the
// instanceGroupManagers reference, read 2026-12-01):
//
//   - statefulPolicy.preservedState: disks by device name, internalIPs and
//     externalIPs by network interface name, each with autoDelete NEVER
//     (the default) or ON_PERMANENT_INSTANCE_DELETION. A stateful disk
//     must be one of the instance template's ("Setting a new instance
//     template that omits a disk that is defined in a stateful policy is
//     not allowed"); the policy applies at once to every VM, existing and
//     future, "without disrupting running VMs": the VM's in-use ephemeral
//     IPs are promoted to static addresses, and its stateful disks are
//     no longer auto-deleted with it (instances.disks[].autoDelete false).
//   - Per-instance configs (updatePerInstanceConfigs: insert or replace by
//     name; patchPerInstanceConfigs: insert or merge, null removing a key;
//     deletePerInstanceConfigs; listPerInstanceConfigs): disks by device
//     name with source, mode and autoDelete (a disk outside the template
//     included), metadata, and IPs by address or literal. A config names
//     a VM of the group ("An attempt to create a per-instance configuration
//     for a VM instance that either doesn't exist or is not part of the
//     group will result in an error"); its fingerprint, when given, must
//     be current (412). It is UNAPPLIED until the VM is updated
//     (applyUpdatesToInstances, a recreate), or APPLYING while a PROACTIVE
//     group applies it itself; then EFFECTIVE. A deleted config is
//     UNAPPLIED_DELETION (DELETING when PROACTIVE) until applied, then
//     gone. Metadata, an external IP and a data disk need a REFRESH, a
//     boot disk a RESTART, an internal IP a REPLACE; changing only a delete
//     rule needs nothing.
//   - createInstances makes VMs of given names with their configs,
//     targetSize going up by as many.
//   - A VM recreated (recreateInstances, an update's REPLACE, autohealing,
//     a repair) keeps its name, stateful disks (reattached, not made again
//     from the image), stateful IPs and stateful metadata; its stateless
//     disks are made again from the template.
//   - Deleting a VM for good (deleteInstances, a resize down, the group's
//     deletion) deletes its config, and each stateful disk and IP follows
//     its autoDelete: NEVER detaches the disk / keeps the address reserved,
//     ON_PERMANENT_INSTANCE_DELETION deletes it. Abandoning a VM deletes
//     its config and keeps everything on the VM.
//   - Limits: no autoscaling of a stateful group, the RECREATE replacement
//     method for PROACTIVE updates, and proactive instance redistribution
//     off (NONE) for a regional group. A READ_ONLY disk can't be
//     auto-deleted.
//   - listManagedInstances reports each VM's preservedStateFromPolicy (the
//     policy's, less what its config overrides) and preservedStateFromConfig
//     (the config applied to it); status.stateful hasStatefulConfig and
//     perInstanceConfigs.allEffective.
//
// Google does not document the names of the addresses a group reserves
// for stateful IPs: they are named VM-NIC-int and VM-NIC-ext here.
//
// State kept on the manager: _pics, its per-instance configs by name; _ps,
// by VM, the preserved state recorded from the policy ("policy": a disk's
// source, an IP's address) and the config applied to the VM ("config").

const (
	keepNever       = "NEVER"
	keepTillDeleted = "ON_PERMANENT_INSTANCE_DELETION"

	picUnapplied         = "UNAPPLIED"
	picApplying          = "APPLYING"
	picEffective         = "EFFECTIVE"
	picUnappliedDeletion = "UNAPPLIED_DELETION"
	picDeleting          = "DELETING"
)

var nicNameRE = regexp.MustCompile(`^nic([0-9]|[1-9][0-9])$`)

var statefulKinds = []string{"disks", "internalIPs", "externalIPs"}

// --- state on the manager -------------------------------------------------------

func picsOf(m obj) obj {
	p := objOf(m["_pics"])
	if p == nil {
		p = obj{}
		m["_pics"] = p
	}
	return p
}

// picOf is the per-instance config of a VM named name, nil for none.
func picOf(m obj, name string) obj { return objOf(objOf(m["_pics"])[name]) }

// picDesired is what a config asks for: its preserved state, nil once it
// is deleted.
func picDesired(pic obj) obj {
	if pic == nil || pic["_deleted"] == true {
		return nil
	}
	ps := objOf(pic["preservedState"])
	if ps == nil {
		ps = obj{}
	}
	return ps
}

func picPending(pic obj) bool {
	switch str(pic, "status") {
	case picUnapplied, picApplying, picUnappliedDeletion, picDeleting:
		return true
	}
	return false
}

// vmStateOf is a VM's preserved state record, made when create is set.
func vmStateOf(m obj, vm string, create bool) obj {
	all := objOf(m["_ps"])
	if all == nil {
		if !create {
			return nil
		}
		all = obj{}
		m["_ps"] = all
	}
	st := objOf(all[vm])
	if st == nil && create {
		st = obj{}
		all[vm] = st
	}
	return st
}

// dropStateLocked forgets a VM's config and preserved state record: it
// left the group, deleted or abandoned.
func dropStateLocked(m obj, vm string) {
	if m == nil {
		return
	}
	delete(objOf(m["_pics"]), lastSeg(vm))
	delete(objOf(m["_ps"]), vm)
}

// policyOf is a manager's statefulPolicy.preservedState, nil for none.
func policyOf(m obj) obj { return objOf(objOf(m["statefulPolicy"])["preservedState"]) }

func nonEmptyState(ps obj) bool {
	for _, k := range []string{"disks", "metadata", "internalIPs", "externalIPs"} {
		if len(objOf(ps[k])) > 0 {
			return true
		}
	}
	return false
}

// hasStatefulConfigLocked is status.stateful.hasStatefulConfig: a policy,
// or a non-empty config not deleted.
func hasStatefulConfigLocked(m obj) bool {
	if nonEmptyState(policyOf(m)) {
		return true
	}
	for _, v := range objOf(m["_pics"]) {
		if nonEmptyState(picDesired(objOf(v))) {
			return true
		}
	}
	return false
}

// statefulVMLocked is whether the group keeps state for vm: recreating
// it must preserve that state.
func statefulVMLocked(m obj, vm string) bool {
	if m == nil {
		return false
	}
	return nonEmptyState(policyOf(m)) || picOf(m, lastSeg(vm)) != nil || len(vmStateOf(m, vm, false)) > 0
}

// --- the template's disks --------------------------------------------------------

type tplDisk struct {
	dev        string
	boot       bool
	autoDelete bool
}

// templateDisksLocked are an instance template's disks by device name: a
// disk given none has persistent-disk-N, as Compute Engine names it.
func (s *Server) templateDisksLocked(tpl string) map[string]tplDisk {
	out := map[string]tplDisk{}
	props := objOf(s.res[tpl]["properties"])
	for i, e := range listOf(props["disks"]) {
		d := objOf(e)
		dev := str(d, "deviceName")
		if dev == "" {
			dev = "persistent-disk-" + strconv.Itoa(i)
		}
		boot, _ := d["boot"].(bool)
		if i == 0 && d["boot"] == nil {
			boot = true
		}
		ad := d["initializeParams"] != nil
		if v, ok := d["autoDelete"].(bool); ok {
			ad = v
		}
		out[dev] = tplDisk{dev: dev, boot: boot, autoDelete: ad}
	}
	return out
}

func (s *Server) templateNICsLocked(tpl string) int {
	return len(listOf(objOf(s.res[tpl]["properties"])["networkInterfaces"]))
}

// vmDisk is a VM's attached disk of device name dev, nil for none.
func vmDisk(o obj, dev string) obj {
	for _, e := range listOf(o["disks"]) {
		if ad := objOf(e); str(ad, "deviceName") == dev {
			return ad
		}
	}
	return nil
}

func nicIndex(nic string) int {
	n, _ := strconv.Atoi(strings.TrimPrefix(nic, "nic"))
	return n
}

// vmNIC is a VM's network interface named nic, nil for none.
func vmNIC(o obj, nic string) obj {
	l := listOf(o["networkInterfaces"])
	if i := nicIndex(nic); i < len(l) {
		return objOf(l[i])
	}
	return nil
}

// vmIP is a VM's internal (kind internalIPs) or external IP on nic.
func vmIP(o obj, kind, nic string) string {
	n := vmNIC(o, nic)
	if kind == "internalIPs" {
		return str(n, "networkIP")
	}
	for _, a := range listOf(n["accessConfigs"]) {
		return str(objOf(a), "natIP")
	}
	return ""
}

// --- the stateful policy ---------------------------------------------------------

// mergeStatefulPolicy is a statefulPolicy given to an insert (cur nil) or
// a patch, merged onto cur as a JSON merge patch (null removes an entry,
// a map or the whole policy) and checked: the resulting policy, nil for
// none.
func mergeStatefulPolicy(cur obj, in any) (obj, error) {
	const f = "resource.statefulPolicy.preservedState"
	if in == nil {
		return nil, nil
	}
	pin, ok := in.(map[string]any)
	if !ok {
		return nil, invalid("Invalid value for field 'resource.statefulPolicy': must be an object.")
	}
	ps := objOf(deepCopy(objOf(cur["preservedState"])))
	if ps == nil {
		ps = obj{}
	}
	if v, ok := pin["preservedState"]; ok {
		if v == nil {
			ps = obj{}
		} else if psin, ok := v.(map[string]any); ok {
			for _, k := range statefulKinds {
				kv, given := psin[k]
				if !given {
					continue
				}
				if kv == nil {
					delete(ps, k)
					continue
				}
				entries, ok := kv.(map[string]any)
				if !ok {
					return nil, invalid("Invalid value for field '%s.%s': must be a map.", f, k)
				}
				out := objOf(ps[k])
				if out == nil {
					out = obj{}
				}
				for key, e := range entries {
					field := fmt.Sprintf("%s.%s[%s]", f, k, key)
					if k == "disks" && (!deviceNameRE.MatchString(key) || len(key) > 63) {
						return nil, invalid("Invalid value for field '%s': '%s'. A device name is 1 to 63 lowercase letters, digits and dashes, starting with a letter.", field, key)
					}
					if k != "disks" && !nicNameRE.MatchString(key) {
						return nil, invalid("Invalid value for field '%s': '%s'. The key is a network interface name, such as nic0.", field, key)
					}
					if e == nil {
						delete(out, key)
						continue
					}
					em, ok := e.(map[string]any)
					if !ok {
						return nil, invalid("Invalid value for field '%s': must be an object.", field)
					}
					ad := vpcOrStr(str(em, "autoDelete"), keepNever)
					if ad != keepNever && ad != keepTillDeleted {
						return nil, invalid("Invalid value for field '%s.autoDelete': '%s'. Must be one of [NEVER, ON_PERMANENT_INSTANCE_DELETION].", field, str(em, "autoDelete"))
					}
					out[key] = obj{"autoDelete": ad}
				}
				if len(out) == 0 {
					delete(ps, k)
				} else {
					ps[k] = out
				}
			}
		} else {
			return nil, invalid("Invalid value for field '%s': must be an object.", f)
		}
	}
	if !nonEmptyState(ps) {
		return nil, nil
	}
	return obj{"preservedState": ps}, nil
}

// checkStatefulGroupLocked refuses a group's stateful configuration with
// what Google documents it can't have: a stateful disk its templates lack,
// an interface they lack, an autoscaler, the SUBSTITUTE replacement method
// for PROACTIVE updates, or proactive redistribution (regional).
func (s *Server) checkStatefulGroupLocked(rel string, policy obj, pics bool, tpls []string, up obj, regional bool) error {
	ps := objOf(policy["preservedState"])
	if !nonEmptyState(ps) && !pics {
		return nil
	}
	for _, t := range tpls {
		devs := s.templateDisksLocked(t)
		for _, dev := range sortedKeys(objOf(ps["disks"])) {
			if _, ok := devs[dev]; !ok {
				return invalid("Invalid value for field 'resource.statefulPolicy.preservedState.disks[%s]': '%s'. The instance template '%s' has no disk with device name '%s': a disk in the stateful policy must be defined in the group's instance template.", dev, dev, lastSeg(t), dev)
			}
		}
		n := s.templateNICsLocked(t)
		for _, k := range []string{"internalIPs", "externalIPs"} {
			for _, nic := range sortedKeys(objOf(ps[k])) {
				if nicIndex(nic) >= n {
					return invalid("Invalid value for field 'resource.statefulPolicy.preservedState.%s[%s]': '%s'. The instance template '%s' has no network interface '%s'.", k, nic, nic, lastSeg(t), nic)
				}
			}
		}
	}
	if a := s.autoscalerOfLocked(rel); a != nil && autoscalerMode(a) != "OFF" {
		return invalid("Invalid value for field 'resource.statefulPolicy': a managed instance group with stateful configuration can't be autoscaled: turn off the autoscaler '%s' (mode OFF) or delete it first.", str(a, "selfLink"))
	}
	if str(up, "type") == "PROACTIVE" && vpcOrStr(str(up, "replacementMethod"), "SUBSTITUTE") == "SUBSTITUTE" {
		return invalid("Invalid value for field 'resource.updatePolicy.replacementMethod': 'SUBSTITUTE'. A managed instance group with stateful configuration must use the RECREATE replacement method for automated (PROACTIVE) updates.")
	}
	if regional && str(up, "instanceRedistributionType") != "NONE" {
		return invalid("Invalid value for field 'resource.updatePolicy.instanceRedistributionType': '%s'. A regional managed instance group with stateful configuration must have proactive instance redistribution turned off: set it to NONE.", vpcOrStr(str(up, "instanceRedistributionType"), "PROACTIVE"))
	}
	return nil
}

// checkStatefulAutoscaleLocked refuses autoscaling (a mode other than OFF)
// a group with stateful configuration.
func (s *Server) checkStatefulAutoscaleLocked(target string, pol obj) error {
	m, ok := s.res[target]
	if !ok || vpcOrStr(str(pol, "mode"), "ON") == "OFF" || !hasStatefulConfigLocked(m) {
		return nil
	}
	return invalid("Invalid value for field 'resource.target': '%s'. A managed instance group with stateful configuration can't be autoscaled: autoscaling and scaling schedules can't be used with stateful configuration.", target)
}

// applyStatefulPolicyLocked applies a group's policy to its VMs at once,
// without disrupting them: each VM's stateful disks recorded and kept
// from auto-deletion, its stateful IPs promoted to static addresses; what
// the policy no longer names is stateless again.
func (s *Server) applyStatefulPolicyLocked(rel string, m obj) {
	for _, vm := range s.liveManagedLocked(rel) {
		if o := s.res[vm]; o != nil {
			s.recordPolicyLocked(m, vm, o)
			s.syncDiskAutoDeleteLocked(m, vm, o)
			pruneState(m, vm)
		}
	}
}

// recordPolicyLocked records what the policy preserves of VM vm: its
// stateful disks' sources and its stateful IPs' static addresses (an
// ephemeral one promoted).
func (s *Server) recordPolicyLocked(m obj, vm string, o obj) {
	pol := policyOf(m)
	st := vmStateOf(m, vm, true)
	old := objOf(st["policy"])
	rec := obj{}
	disks := obj{}
	for dev, v := range objOf(pol["disks"]) {
		ad := str(objOf(v), "autoDelete")
		if d := vmDisk(o, dev); d != nil {
			disks[dev] = obj{"source": str(d, "source"), "mode": vpcOrStr(str(d, "mode"), "READ_WRITE"), "autoDelete": ad}
		} else if prev := objOf(objOf(old["disks"])[dev]); prev != nil {
			prev["autoDelete"] = ad
			disks[dev] = prev
		}
	}
	if len(disks) > 0 {
		rec["disks"] = disks
	}
	for _, k := range []string{"internalIPs", "externalIPs"} {
		ips := obj{}
		for nic, v := range objOf(pol[k]) {
			ad := str(objOf(v), "autoDelete")
			addr, err := s.promoteLocked(vm, o, k, nic)
			if err != nil || addr == "" {
				if prev := objOf(objOf(old[k])[nic]); prev != nil {
					prev["autoDelete"] = ad
					ips[nic] = prev
				}
				continue
			}
			ips[nic] = obj{"autoDelete": ad, "ipAddress": obj{"address": addr}}
		}
		if len(ips) > 0 {
			rec[k] = ips
		}
	}
	if len(rec) == 0 {
		delete(st, "policy")
	} else {
		st["policy"] = rec
	}
}

// pruneState drops a VM's empty state record.
func pruneState(m obj, vm string) {
	if st := vmStateOf(m, vm, false); st != nil && len(objOf(st["policy"])) == 0 && len(objOf(st["config"])) == 0 {
		delete(objOf(m["_ps"]), vm)
	}
}

// staticAddressLocked is the static address in region of ip and type
// (INTERNAL or EXTERNAL), "" for none.
func (s *Server) staticAddressLocked(project, region, ip, typ string) string {
	prefix := "projects/" + project + "/regions/" + region + "/addresses/"
	for k, a := range s.res {
		if strings.HasPrefix(k, prefix) && str(a, "address") == ip && vpcOrStr(str(a, "addressType"), "EXTERNAL") == typ {
			return k
		}
	}
	return ""
}

func addrType(kind string) string {
	if kind == "internalIPs" {
		return "INTERNAL"
	}
	return "EXTERNAL"
}

// stateAddressName is the name of an address a group reserves for a VM's
// stateful IP: VM-NIC-int or VM-NIC-ext, a number added if it is taken.
func (s *Server) stateAddressName(project, region, vm, nic, kind string) string {
	base := lastSeg(vm) + "-" + nic + map[string]string{"internalIPs": "-int", "externalIPs": "-ext"}[kind]
	if len(base) > 58 {
		base = base[:58]
	}
	name := base
	for i := 2; ; i++ {
		if _, taken := s.res["projects/"+project+"/regions/"+region+"/addresses/"+name]; !taken {
			return name
		}
		name = base + "-" + strconv.Itoa(i)
	}
}

// promoteLocked is the static address of VM vm's IP of kind on nic: the
// one it holds, or its ephemeral IP promoted to a new one (an external IP
// first given to a VM with no access config, as Google adds "External
// NAT").
func (s *Server) promoteLocked(vm string, o obj, kind, nic string) (string, error) {
	n := vmNIC(o, nic)
	if n == nil {
		return "", nil
	}
	project, region := projectOfRel(vm), regionOfZone(lastSeg(str(o, "zone")))
	if kind == "externalIPs" && len(listOf(n["accessConfigs"])) == 0 {
		ac, static, err := s.accessConfigLocked(project, region, map[string]any{"name": "External NAT", "type": "ONE_TO_ONE_NAT", "networkTier": "PREMIUM"}, "accessConfigs[0]")
		if err != nil {
			return "", err
		}
		n["accessConfigs"] = []any{ac}
		if static != "" {
			s.takeAddressLocked(static, vm)
		}
	}
	ip := vmIP(o, kind, nic)
	if ip == "" {
		return "", nil
	}
	typ := addrType(kind)
	if a := s.staticAddressLocked(project, region, ip, typ); a != "" {
		if hasStr(strs(s.res[a], "users"), vm) || str(s.res[a], "status") == "RESERVED" {
			s.takeAddressLocked(a, vm)
			return a, nil
		}
		return "", nil
	}
	b := obj{"name": s.stateAddressName(project, region, vm, nic, kind), "addressType": typ, "address": ip}
	if typ == "INTERNAL" {
		b["subnetwork"] = str(n, "subnetwork")
	} else {
		for _, a := range listOf(n["accessConfigs"]) {
			b["networkTier"] = vpcOrStr(str(objOf(a), "networkTier"), "PREMIUM")
		}
	}
	if _, err := s.insertAddress(project, region, b); err != nil {
		return "", err
	}
	a := "projects/" + project + "/regions/" + region + "/addresses/" + str(b, "name")
	s.takeAddressLocked(a, vm)
	return a, nil
}

// syncDiskAutoDeleteLocked keeps a VM's stateful disks from being
// auto-deleted with it (instances.disks[].autoDelete false, which an
// abandoned VM keeps), its stateless template disks as their template has
// them.
func (s *Server) syncDiskAutoDeleteLocked(m obj, vm string, o obj) {
	eff := s.effectiveStateLocked(m, vm, s.appliedConfig(m, vm))
	tdisks := s.templateDisksLocked(instanceTemplateOf(o))
	for _, e := range listOf(o["disks"]) {
		ad := objOf(e)
		dev := str(ad, "deviceName")
		if _, ok := objOf(eff["disks"])[dev]; ok {
			ad["autoDelete"] = false
		} else if t, ok := tdisks[dev]; ok {
			ad["autoDelete"] = t.autoDelete
		}
	}
}

func (s *Server) appliedConfig(m obj, vm string) obj {
	return objOf(vmStateOf(m, vm, false)["config"])
}

// effectiveStateLocked is the state a VM is preserved with: the policy's
// (what is recorded of it, a policy disk not yet recorded with no source)
// overlaid by config.
func (s *Server) effectiveStateLocked(m obj, vm string, config obj) obj {
	out := obj{}
	rec := objOf(vmStateOf(m, vm, false)["policy"])
	pol := policyOf(m)
	for _, k := range statefulKinds {
		e := obj{}
		for key, v := range objOf(pol[k]) {
			if r := objOf(objOf(rec[k])[key]); r != nil {
				e[key] = deepCopy(r)
			} else {
				e[key] = deepCopy(v)
			}
		}
		for key, v := range objOf(config[k]) {
			e[key] = deepCopy(v)
		}
		if len(e) > 0 {
			out[k] = e
		}
	}
	if md := objOf(config["metadata"]); len(md) > 0 {
		out["metadata"] = deepCopy(md)
	}
	return out
}

// ipOfLocked is the IP a preserved IP entry names, "" when its address is
// gone.
func (s *Server) ipOfLocked(e obj) string {
	ia := objOf(e["ipAddress"])
	if l := str(ia, "literal"); l != "" {
		return l
	}
	if a := str(ia, "address"); a != "" {
		return str(s.res[a], "address")
	}
	return ""
}

// reserveLocked is the static address of a preserved IP entry for VM vm:
// its address, or the reservation of its literal, made when there is none
// ("If the provided IP address is not yet reserved, the MIG automatically
// creates a corresponding IP address reservation").
func (s *Server) reserveLocked(vm, subnet, kind, nic string, e obj) (string, error) {
	ia := objOf(e["ipAddress"])
	if a := str(ia, "address"); a != "" {
		if _, ok := s.res[a]; !ok {
			return "", notFound(a)
		}
		return a, nil
	}
	lit := str(ia, "literal")
	project, region := projectOfRel(vm), regionOfZone(zoneOfRel(vm))
	if a := s.staticAddressLocked(project, region, lit, addrType(kind)); a != "" {
		return a, nil
	}
	b := obj{"name": s.stateAddressName(project, region, vm, nic, kind), "addressType": addrType(kind), "address": lit}
	if kind == "internalIPs" {
		b["subnetwork"] = subnet
	}
	if _, err := s.insertAddress(project, region, b); err != nil {
		return "", err
	}
	return "projects/" + project + "/regions/" + region + "/addresses/" + str(b, "name"), nil
}

// --- per-instance configs ------------------------------------------------------

// memberNamedLocked is the member VM of a manager named name (made or
// still being made, not being deleted or abandoned), "" for none.
func (s *Server) memberNamedLocked(rel string, m obj, name string) string {
	for _, vm := range s.membersLocked(rel, m) {
		if lastSeg(vm) != name {
			continue
		}
		if o := s.res[vm]; o != nil && (o["_deleting"] == true || abandoning(o)) {
			continue
		}
		return vm
	}
	return ""
}

// checkPreservedStateLocked checks a config's preservedState for VM vm of
// group m, Google's defaults filled in (mode READ_WRITE, autoDelete
// NEVER).
func (s *Server) checkPreservedStateLocked(field string, in any, vm string, m obj) (obj, error) {
	out := obj{}
	if in == nil {
		return out, nil
	}
	ps, ok := in.(map[string]any)
	if !ok {
		return nil, invalid("Invalid value for field '%s': must be an object.", field)
	}
	project, zone := projectOfRel(vm), zoneOfRel(vm)
	region := regionOfZone(zone)
	o := s.res[vm]
	if v, ok := ps["disks"]; ok && v != nil {
		dm, ok := v.(map[string]any)
		if !ok {
			return nil, invalid("Invalid value for field '%s.disks': must be a map.", field)
		}
		disks := obj{}
		used := map[string]string{}
		for _, dev := range sortedKeys(dm) {
			f := fmt.Sprintf("%s.disks[%s]", field, dev)
			if !deviceNameRE.MatchString(dev) || len(dev) > 63 {
				return nil, invalid("Invalid value for field '%s': '%s'. A device name is 1 to 63 lowercase letters, digits and dashes, starting with a letter.", f, dev)
			}
			d, ok := dm[dev].(map[string]any)
			if !ok {
				return nil, invalid("Invalid value for field '%s': must be an object.", f)
			}
			src := str(d, "source")
			if src == "" {
				return nil, required(f + ".source")
			}
			r := Rel(src, project)
			if !strings.Contains(r, "/") {
				r = zoneRel(project, zone, "disks", r)
			}
			disk, ok := s.res[r]
			if !ok || !strings.Contains(r, "/disks/") {
				return nil, notFound(r)
			}
			if isRegional(disk) {
				if !hasStr(replicaZones(disk), zone) {
					return nil, invalid("Invalid value for field '%s.source': '%s'. A regional disk can be attached only to an instance in one of its replica zones (%s); the instance '%s' is in %s.", f, src, strings.Join(replicaZones(disk), ", "), lastSeg(vm), zone)
				}
			} else if lastSeg(str(disk, "zone")) != zone {
				return nil, invalid("Invalid value for field '%s.source': '%s'. Disk must be in the same zone as the instance '%s' (%s).", f, src, lastSeg(vm), zone)
			}
			mode := vpcOrStr(str(d, "mode"), "READ_WRITE")
			if mode != "READ_WRITE" && mode != "READ_ONLY" {
				return nil, invalid("Invalid value for field '%s.mode': '%s'. Must be one of [READ_ONLY, READ_WRITE].", f, str(d, "mode"))
			}
			ad := vpcOrStr(str(d, "autoDelete"), keepNever)
			if ad != keepNever && ad != keepTillDeleted {
				return nil, invalid("Invalid value for field '%s.autoDelete': '%s'. Must be one of [NEVER, ON_PERMANENT_INSTANCE_DELETION].", f, str(d, "autoDelete"))
			}
			if mode == "READ_ONLY" && ad == keepTillDeleted {
				return nil, invalid("Invalid value for field '%s.autoDelete': 'ON_PERMANENT_INSTANCE_DELETION'. A disk in READ_ONLY mode cannot be auto-deleted.", f)
			}
			if prev := used[r]; prev != "" {
				return nil, invalid("Invalid value for field '%s.source': '%s'. The disk is already stateful under device name '%s'.", f, src, prev)
			}
			used[r] = dev
			if mode == "READ_WRITE" && str(disk, "accessMode") != rwMany {
				for _, u := range strs(disk, "users") {
					if u != vm {
						return nil, errf(http.StatusBadRequest, "resourceInUseByAnotherResource", "The disk resource '%s' is already being used by '%s'", r, u)
					}
				}
			}
			disks[dev] = obj{"source": r, "mode": mode, "autoDelete": ad}
		}
		if len(disks) > 0 {
			out["disks"] = disks
		}
	}
	if v, ok := ps["metadata"]; ok && v != nil {
		mm, ok := v.(map[string]any)
		if !ok {
			return nil, invalid("Invalid value for field '%s.metadata': must be a map.", field)
		}
		var items []any
		md := obj{}
		for _, k := range sortedKeys(mm) {
			val, ok := mm[k].(string)
			if !ok {
				return nil, invalid("Invalid value for field '%s.metadata[%s]': must be a string.", field, k)
			}
			items = append(items, map[string]any{"key": k, "value": val})
			md[k] = val
		}
		if _, err := checkMetadata(field+".metadata", map[string]any{"items": items}); err != nil {
			return nil, err
		}
		// Not both here and in the all-instances configuration (#2319,
		// migaic.go).
		if k := aicMetadataConflict(m, md); k != "" {
			return nil, invalid("Invalid value for field '%s.metadata[%s]': the group's all-instances configuration sets the same metadata key; a property cannot be set in both a per-instance config and the all-instances configuration.", field, k)
		}
		if len(md) > 0 {
			out["metadata"] = md
		}
	}
	nics := s.templateNICsLocked(str(m, "instanceTemplate"))
	if o != nil {
		nics = len(listOf(o["networkInterfaces"]))
	}
	for _, k := range []string{"internalIPs", "externalIPs"} {
		v, ok := ps[k]
		if !ok || v == nil {
			continue
		}
		im, ok := v.(map[string]any)
		if !ok {
			return nil, invalid("Invalid value for field '%s.%s': must be a map.", field, k)
		}
		ips := obj{}
		for _, nic := range sortedKeys(im) {
			f := fmt.Sprintf("%s.%s[%s]", field, k, nic)
			if !nicNameRE.MatchString(nic) || nicIndex(nic) >= nics {
				return nil, invalid("Invalid value for field '%s': '%s'. The instance has no network interface '%s'.", f, nic, nic)
			}
			e, ok := im[nic].(map[string]any)
			if !ok {
				return nil, invalid("Invalid value for field '%s': must be an object.", f)
			}
			ad := vpcOrStr(str(e, "autoDelete"), keepNever)
			if ad != keepNever && ad != keepTillDeleted {
				return nil, invalid("Invalid value for field '%s.autoDelete': '%s'. Must be one of [NEVER, ON_PERMANENT_INSTANCE_DELETION].", f, str(e, "autoDelete"))
			}
			ia := objOf(e["ipAddress"])
			addr, lit := str(ia, "address"), str(ia, "literal")
			if (addr == "") == (lit == "") {
				return nil, invalid("Invalid value for field '%s.ipAddress': exactly one of address and literal must be set.", f)
			}
			typ := addrType(k)
			entry := obj{"autoDelete": ad}
			if addr != "" {
				r := Rel(addr, project)
				if !strings.Contains(r, "/") {
					r = "projects/" + project + "/regions/" + region + "/addresses/" + r
				}
				a, ok := s.res[r]
				if !ok || !strings.Contains(r, "/addresses/") {
					return nil, notFound(r)
				}
				if lastSeg(str(a, "region")) != region {
					return nil, invalid("Invalid value for field '%s.ipAddress.address': '%s'. The address must be in the instance's region, %s.", f, addr, region)
				}
				if vpcOrStr(str(a, "addressType"), "EXTERNAL") != typ {
					return nil, invalid("Invalid value for field '%s.ipAddress.address': '%s'. The address must be of type %s.", f, addr, typ)
				}
				if typ == "INTERNAL" && str(a, "purpose") != "" && str(a, "purpose") != "GCE_ENDPOINT" {
					return nil, invalid("Invalid value for field '%s.ipAddress.address': '%s'. An instance's internal address must have the purpose GCE_ENDPOINT.", f, addr)
				}
				for _, u := range strs(a, "users") {
					if u != vm {
						return nil, errf(http.StatusBadRequest, "invalid", "The IP address '%s' is already being used by another resource.", str(a, "address"))
					}
				}
				entry["ipAddress"] = obj{"address": r}
			} else {
				ip := net.ParseIP(lit).To4()
				if ip == nil {
					return nil, invalid("Invalid value for field '%s.ipAddress.literal': '%s'. Must be a valid IPv4 address.", f, lit)
				}
				if a := s.staticAddressLocked(project, region, ip.String(), typ); a != "" {
					for _, u := range strs(s.res[a], "users") {
						if u != vm {
							return nil, errf(http.StatusBadRequest, "invalid", "The IP address '%s' is already being used by another resource.", lit)
						}
					}
				} else if typ == "EXTERNAL" && (o == nil || vmIP(o, k, nic) != ip.String()) {
					return nil, invalid("Invalid value for field '%s.ipAddress.literal': '%s'. The external IP address must be a static address reserved in region %s, or the instance's current external IP address.", f, lit, region)
				}
				entry["ipAddress"] = obj{"literal": ip.String()}
			}
			ips[nic] = entry
		}
		if len(ips) > 0 {
			out[k] = ips
		}
	}
	return out, nil
}

// mergePreservedState is a patchPerInstanceConfigs preservedState merged
// onto cur: null removes a key, or a whole map.
func mergePreservedState(cur obj, in any) any {
	if in == nil {
		return obj{}
	}
	pin, ok := in.(map[string]any)
	if !ok {
		return in
	}
	out := objOf(deepCopy(cur))
	if out == nil {
		out = obj{}
	}
	for _, k := range []string{"disks", "metadata", "internalIPs", "externalIPs"} {
		v, given := pin[k]
		if !given {
			continue
		}
		if v == nil {
			delete(out, k)
			continue
		}
		vm, ok := v.(map[string]any)
		if !ok {
			out[k] = v // refused by the check
			continue
		}
		sub := objOf(out[k])
		if sub == nil {
			sub = obj{}
		}
		for key, e := range vm {
			if e == nil {
				delete(sub, key)
				continue
			}
			em, ok := e.(map[string]any)
			if k == "metadata" || !ok {
				sub[key] = e
				continue
			}
			entry := objOf(deepCopy(objOf(sub[key])))
			if entry == nil {
				entry = obj{}
			}
			for f, fv := range em {
				if fv == nil {
					delete(entry, f)
				} else {
					entry[f] = fv
				}
			}
			sub[key] = entry
		}
		if len(sub) == 0 {
			delete(out, k)
		} else {
			out[k] = sub
		}
	}
	return out
}

// pendingConfigStatus is the status of a config just set (or deleted):
// EFFECTIVE when the VM already has it, APPLYING while the group is to
// apply it itself (PROACTIVE, or a VM not yet made), UNAPPLIED otherwise.
func (s *Server) pendingConfigStatus(m obj, vm string, ps obj, deleting bool) string {
	o := s.res[vm]
	applied := s.appliedConfig(m, vm)
	if !deleting && o != nil && equalJSON(normState(ps), normState(applied)) {
		return picEffective
	}
	proactive := str(objOf(m["updatePolicy"]), "type") == "PROACTIVE" || o == nil
	switch {
	case deleting && proactive:
		return picDeleting
	case deleting:
		return picUnappliedDeletion
	case proactive:
		return picApplying
	}
	return picUnapplied
}

func normState(ps obj) obj {
	out := obj{}
	for k, v := range ps {
		if len(objOf(v)) > 0 {
			out[k] = v
		}
	}
	return out
}

// perInstanceConfigsLocked serves listPerInstanceConfigs,
// updatePerInstanceConfigs, patchPerInstanceConfigs and
// deletePerInstanceConfigs.
func (s *Server) perInstanceConfigsLocked(c call, l igLoc, rel string, m obj, verb string) (obj, error) {
	switch verb {
	case "listPerInstanceConfigs":
		return s.listPerInstanceConfigsLocked(c, m)
	case "deletePerInstanceConfigs":
		names := strsAny(c.body["names"])
		if len(names) == 0 {
			return nil, required("names")
		}
		seen := map[string]bool{}
		for i, n := range names {
			if picOf(m, n) == nil || picOf(m, n)["_deleted"] == true {
				return nil, invalid("Invalid value for field 'names[%d]': '%s'. The managed instance group '%s' has no per-instance config for the instance '%s'.", i, n, lastSeg(rel), n)
			}
			if seen[n] {
				return nil, invalid("Invalid value for field 'names[%d]': '%s'. Duplicate instance name.", i, n)
			}
			seen[n] = true
		}
		for _, n := range names {
			pic := picOf(m, n)
			vm := s.memberNamedLocked(rel, m, n)
			if vm == "" || s.res[vm] == nil || !nonEmptyState(s.appliedConfig(m, vm)) {
				// Nothing of it is on a VM: gone at once.
				delete(picsOf(m), n)
				if vm != "" {
					if st := vmStateOf(m, vm, false); st != nil {
						delete(st, "config")
						pruneState(m, vm)
					}
				}
				continue
			}
			pic["_deleted"] = true
			pic["status"] = s.pendingConfigStatus(m, vm, nil, true)
			pic["fingerprint"] = newFingerprint()
		}
		return s.done(c.project, l.scope, verb, rel, m["id"])
	}
	patch := verb == "patchPerInstanceConfigs"
	list := listOf(c.body["perInstanceConfigs"])
	if len(list) == 0 {
		return nil, required("perInstanceConfigs")
	}
	type staged struct {
		name, vm string
		ps       obj
	}
	var todo []staged
	seen := map[string]bool{}
	stateful := false
	for i, e := range list {
		field := fmt.Sprintf("perInstanceConfigs[%d]", i)
		pc, ok := e.(map[string]any)
		if !ok {
			return nil, invalid("Invalid value for field '%s': must be an object.", field)
		}
		name := str(pc, "name")
		if name == "" {
			return nil, required(field + ".name")
		}
		if seen[name] {
			return nil, invalid("Invalid value for field '%s.name': '%s'. Duplicate per-instance config name.", field, name)
		}
		seen[name] = true
		vm := s.memberNamedLocked(rel, m, name)
		if vm == "" {
			return nil, invalid("Invalid value for field '%s.name': '%s'. The instance '%s' doesn't exist or is not part of the managed instance group '%s': a per-instance config can only be created for a VM instance in the group.", field, name, name, lastSeg(rel))
		}
		cur := picOf(m, name)
		if fp := str(pc, "fingerprint"); fp != "" && cur != nil && !sameFingerprint(fp, str(cur, "fingerprint")) {
			return nil, errf(http.StatusPreconditionFailed, "conditionNotMet",
				"Supplied fingerprint does not match current fingerprint of the per-instance config '%s'.", name)
		}
		in := pc["preservedState"]
		if patch {
			var base obj
			if cur != nil && cur["_deleted"] != true {
				base = objOf(cur["preservedState"])
			}
			if _, given := pc["preservedState"]; !given {
				in = map[string]any(base)
			} else {
				in = mergePreservedState(base, in)
			}
		}
		ps, err := s.checkPreservedStateLocked(field+".preservedState", in, vm, m)
		if err != nil {
			return nil, err
		}
		if nonEmptyState(ps) {
			stateful = true
		}
		todo = append(todo, staged{name, vm, ps})
	}
	if stateful {
		if err := s.checkStatefulGroupLocked(rel, objOf(m["statefulPolicy"]), true, managerTemplates(m), objOf(m["updatePolicy"]), l.regional()); err != nil {
			return nil, err
		}
	}
	for _, t := range todo {
		picsOf(m)[t.name] = obj{"name": t.name, "preservedState": t.ps, "fingerprint": newFingerprint(),
			"status": s.pendingConfigStatus(m, t.vm, t.ps, false)}
	}
	return s.done(c.project, l.scope, verb, rel, m["id"])
}

// picOut is a per-instance config as the API returns it.
func picOut(pic obj) obj {
	ps := objOf(pic["preservedState"])
	if ps == nil {
		ps = obj{}
	}
	return obj{"name": pic["name"], "preservedState": deepCopy(ps), "fingerprint": pic["fingerprint"], "status": pic["status"]}
}

func (s *Server) listPerInstanceConfigsLocked(c call, m obj) (obj, error) {
	if first(c.query, "orderBy") != "" {
		return nil, invalid("Invalid value for field 'orderBy': '%s'. The orderBy query parameter is not supported.", first(c.query, "orderBy"))
	}
	f, err := parseFilter(first(c.query, "filter"))
	if err != nil {
		return nil, err
	}
	pics := objOf(m["_pics"])
	var all []obj
	for _, n := range sortedKeys(pics) {
		if o := picOut(objOf(pics[n])); f.match(o) {
			all = append(all, o)
		}
	}
	items, next, err := page(all, c.query)
	if err != nil {
		return nil, err
	}
	out := obj{}
	if len(items) > 0 {
		out["items"] = items
	}
	if next != "" {
		out["nextPageToken"] = next
	}
	return out, nil
}

// --- createInstances -------------------------------------------------------------

// createInstancesLocked is createInstances: VMs of the given names made
// from the group's current template, each with its per-instance config,
// targetSize up by as many.
func (s *Server) createInstancesLocked(c call, l igLoc, rel string, m obj) (obj, error) {
	list := listOf(c.body["instances"])
	if len(list) == 0 {
		return nil, required("instances")
	}
	type staged struct {
		name, zone string
		ps         obj
	}
	var todo []staged
	seen := map[string]bool{}
	have := s.membersLocked(rel, m)
	stateful := false
	for i, e := range list {
		field := fmt.Sprintf("instances[%d]", i)
		pc, ok := e.(map[string]any)
		if !ok {
			return nil, invalid("Invalid value for field '%s': must be an object.", field)
		}
		name := str(pc, "name")
		if err := checkName(field+".name", name); err != nil {
			return nil, err
		}
		if seen[name] {
			return nil, invalid("Invalid value for field '%s.name': '%s'. Duplicate instance name.", field, name)
		}
		seen[name] = true
		if vm := s.memberNamedLocked(rel, m, name); vm != "" {
			return nil, errf(http.StatusConflict, "alreadyExists", "The resource '%s' already exists", vm)
		}
		zone := l.zone
		if l.regional() {
			// A regional group's VM goes to its stateful zonal disk's zone,
			// else as the group spreads its VMs.
			for _, v := range objOf(objOf(pc["preservedState"])["disks"]) {
				d := s.res[Rel(str(objOf(v), "source"), c.project)]
				if z := lastSeg(str(d, "zone")); z != "" && hasStr(managerZones(m), z) {
					zone = z
					break
				}
			}
			if zone == "" {
				zone = s.nextZoneLocked(m, have)
			}
		}
		vm := zoneRel(c.project, zone, "instances", name)
		if _, taken := s.res[vm]; taken {
			return nil, errf(http.StatusConflict, "alreadyExists", "The resource '%s' already exists", vm)
		}
		ps, err := s.checkPreservedStateLocked(field+".preservedState", pc["preservedState"], vm, m)
		if err != nil {
			return nil, err
		}
		if nonEmptyState(ps) {
			stateful = true
		}
		todo = append(todo, staged{name, zone, ps})
		have = append(have, vm)
	}
	if stateful {
		if err := s.checkStatefulGroupLocked(rel, objOf(m["statefulPolicy"]), true, managerTemplates(m), objOf(m["updatePolicy"]), l.regional()); err != nil {
			return nil, err
		}
	}
	for _, t := range todo {
		if nonEmptyState(t.ps) {
			picsOf(m)[t.name] = obj{"name": t.name, "preservedState": t.ps, "fingerprint": newFingerprint(), "status": picApplying}
		}
		s.createManagedLocked(c.project, rel, m, t.zone, t.name, s.newVMTemplateLocked(rel, m), "CREATING")
	}
	size, _ := m["targetSize"].(float64)
	m["targetSize"] = size + float64(len(todo))
	syncVersionSizes(m)
	_ = s.syncGroupSizeLocked(m)
	return s.done(c.project, l.scope, "createInstances", rel, m["id"])
}

// --- making, updating and deleting VMs -----------------------------------------

// statefulBodyLocked fills an instances.insert body for VM vm of group m
// from template tpl with the state it is to be made with: its stateful
// disks attached (a policy disk not yet made is made from the template,
// not auto-deleted), its stateful metadata, its stateful IPs. A template
// disk with no device name gets Compute Engine's persistent-disk-N.
func (s *Server) statefulBodyLocked(m obj, vm, tpl string, body obj) error {
	props := objOf(s.res[tpl]["properties"])
	disks := objOf(deepCopy(map[string]any{"l": props["disks"]}))["l"]
	dl := listOf(disks)
	if len(dl) == 0 {
		return nil
	}
	tdisks := s.templateDisksLocked(tpl)
	for i, e := range dl {
		d := objOf(e)
		if str(d, "deviceName") == "" {
			d["deviceName"] = "persistent-disk-" + strconv.Itoa(i)
		}
	}
	eff := s.effectiveStateLocked(m, vm, picDesired(picOf(m, lastSeg(vm))))
	if eff == nil || len(eff) == 0 {
		body["disks"] = dl
		return nil
	}
	for _, dev := range sortedKeys(objOf(eff["disks"])) {
		e := objOf(objOf(eff["disks"])[dev])
		idx := -1
		for i, d := range dl {
			if str(objOf(d), "deviceName") == dev {
				idx = i
			}
		}
		src := str(e, "source")
		if src != "" {
			if _, ok := s.res[src]; !ok && idx >= 0 {
				src = "" // the recorded disk is gone: made again from the template
			}
		}
		if src == "" {
			if idx >= 0 {
				objOf(dl[idx])["autoDelete"] = false
			}
			continue
		}
		entry := map[string]any{"source": src, "deviceName": dev, "mode": vpcOrStr(str(e, "mode"), "READ_WRITE"), "autoDelete": false,
			"boot": tdisks[dev].boot}
		if idx >= 0 {
			dl[idx] = entry
		} else {
			dl = append(dl, entry)
		}
	}
	body["disks"] = dl
	if md := objOf(eff["metadata"]); len(md) > 0 {
		bm := objOf(body["metadata"])
		items := listOf(bm["items"])
		for _, k := range sortedKeys(md) {
			set := false
			for _, it := range items {
				if im := objOf(it); str(im, "key") == k {
					im["value"], set = md[k], true
				}
			}
			if !set {
				items = append(items, map[string]any{"key": k, "value": md[k]})
			}
		}
		bm["items"] = items
	}
	nics := listOf(objOf(deepCopy(map[string]any{"l": props["networkInterfaces"]}))["l"])
	touched := false
	for _, k := range []string{"internalIPs", "externalIPs"} {
		for nic, v := range objOf(eff[k]) {
			e := objOf(v)
			if objOf(e["ipAddress"]) == nil || nicIndex(nic) >= len(nics) {
				continue // a policy IP not yet promoted: chosen as usual
			}
			n := objOf(nics[nicIndex(nic)])
			addr, err := s.reserveLocked(vm, str(n, "subnetwork"), k, nic, e)
			if err != nil {
				return err
			}
			ip := str(s.res[addr], "address")
			if k == "internalIPs" {
				n["networkIP"] = ip
			} else {
				n["accessConfigs"] = []any{map[string]any{"name": "External NAT", "type": "ONE_TO_ONE_NAT", "natIP": ip,
					"networkTier": vpcOrStr(str(s.res[addr], "networkTier"), "PREMIUM")}}
			}
			touched = true
		}
	}
	if touched {
		body["networkInterfaces"] = nics
	}
	return nil
}

// statefulMadeLocked records a VM a group has just made: its config
// applied (EFFECTIVE, or gone if it was deleted), what the policy
// preserves of it, and its stateful disks kept from auto-deletion.
func (s *Server) statefulMadeLocked(m obj, vm string) {
	o := s.res[vm]
	if o == nil || m == nil {
		return
	}
	name := lastSeg(vm)
	if pic := picOf(m, name); pic != nil {
		st := vmStateOf(m, vm, true)
		if d := picDesired(pic); d == nil {
			delete(picsOf(m), name)
			delete(st, "config")
		} else {
			st["config"] = deepCopy(d)
			pic["status"] = picEffective
			// A literal IP is now reserved: the VM holds its address.
			for _, k := range []string{"internalIPs", "externalIPs"} {
				for _, v := range objOf(d[k]) {
					if a := s.staticAddressLocked(projectOfRel(vm), regionOfZone(zoneOfRel(vm)), s.ipOfLocked(objOf(v)), addrType(k)); a != "" {
						s.takeAddressLocked(a, vm)
					}
				}
			}
		}
	}
	if nonEmptyState(policyOf(m)) {
		s.recordPolicyLocked(m, vm, o)
	}
	s.syncDiskAutoDeleteLocked(m, vm, o)
	pruneState(m, vm)
}

// permanentDeleteLocked prepares a VM's deletion for good: each stateful
// disk and IP follows its autoDelete (ON_PERMANENT_INSTANCE_DELETION
// deleted with the VM, NEVER kept), and its config is deleted.
func (s *Server) permanentDeleteLocked(m obj, vm string, o obj) {
	if m == nil {
		return
	}
	eff := s.effectiveStateLocked(m, vm, s.appliedConfig(m, vm))
	for dev, v := range objOf(eff["disks"]) {
		if d := vmDisk(o, dev); d != nil {
			d["autoDelete"] = str(objOf(v), "autoDelete") == keepTillDeleted
		}
	}
	for _, k := range []string{"internalIPs", "externalIPs"} {
		for _, v := range objOf(eff[k]) {
			e := objOf(v)
			if str(e, "autoDelete") != keepTillDeleted {
				continue
			}
			a := str(objOf(e["ipAddress"]), "address")
			if a == "" {
				a = s.staticAddressLocked(projectOfRel(vm), regionOfZone(zoneOfRel(vm)), s.ipOfLocked(e), addrType(k))
			}
			if ao, ok := s.res[a]; ok {
				ao["_mgrAutoDelete"] = true // deleted once the VM releases it
			}
		}
	}
	dropStateLocked(m, vm)
}

// zonePinnedLocked is whether a VM's preserved disks keep it in its zone:
// a repair does not move it (#2275).
func (s *Server) zonePinnedLocked(m obj, vm string) bool {
	return len(objOf(s.effectiveStateLocked(m, vm, s.appliedConfig(m, vm))["disks"])) > 0
}

// --- applying configs ------------------------------------------------------------

// configActionLocked is the least disruptive action that applies VM vm's
// pending config, and whether one is pending: NONE for a delete rule
// alone, REFRESH for metadata, a data disk or an external IP, RESTART for
// a boot disk, REPLACE for an internal IP. A VM not yet made gets its
// config as it is made.
func (s *Server) configActionLocked(m obj, vm string, o obj) (string, bool) {
	pic := picOf(m, lastSeg(vm))
	if pic == nil || !picPending(pic) || o == nil {
		return "NONE", false
	}
	want := picDesired(pic)
	have := s.appliedConfig(m, vm)
	a := "NONE"
	up := func(x string) {
		if actionRank[x] > actionRank[a] {
			a = x
		}
	}
	if !equalJSON(normState(obj{"m": objOf(want["metadata"])}), normState(obj{"m": objOf(have["metadata"])})) {
		up("REFRESH")
	}
	tdisks := s.templateDisksLocked(instanceTemplateOf(o))
	for dev, v := range objOf(want["disks"]) {
		e := objOf(v)
		d := vmDisk(o, dev)
		switch {
		case d == nil:
			up("REFRESH")
		case str(d, "source") != str(e, "source"):
			if b, _ := d["boot"].(bool); b {
				up("RESTART")
			} else {
				up("REFRESH")
			}
		case vpcOrStr(str(d, "mode"), "READ_WRITE") != str(e, "mode"):
			up("REFRESH")
		}
	}
	for dev := range objOf(have["disks"]) {
		if _, kept := objOf(want["disks"])[dev]; kept {
			continue
		}
		if _, inTpl := tdisks[dev]; !inTpl && vmDisk(o, dev) != nil {
			up("REFRESH") // detached
		}
	}
	for nic, v := range objOf(want["internalIPs"]) {
		if s.ipOfLocked(objOf(v)) != vmIP(o, "internalIPs", nic) {
			up("REPLACE")
		}
	}
	for nic, v := range objOf(want["externalIPs"]) {
		if s.ipOfLocked(objOf(v)) != vmIP(o, "externalIPs", nic) {
			up("REFRESH")
		}
	}
	return a, true
}

// applyConfigInPlaceLocked applies VM vm's pending config without
// recreating it: disks attached, swapped or detached (the VM's container
// restarted to mount them), metadata set, external IPs assigned. It
// reports whether the VM was restarted.
func (s *Server) applyConfigInPlaceLocked(project, mgr string, m obj, vm string) (bool, error) {
	o := s.res[vm]
	pic := picOf(m, lastSeg(vm))
	if o == nil || pic == nil || !picPending(pic) {
		return false, nil
	}
	want := picDesired(pic)
	st := vmStateOf(m, vm, true)
	have := objOf(st["config"])
	zone := lastSeg(str(o, "zone"))
	old := s.vmSpecLocked(o)
	tdisks := s.templateDisksLocked(instanceTemplateOf(o))
	pol := objOf(policyOf(m)["disks"])
	disks := listOf(o["disks"])
	changed := false
	dropUser := func(src string) {
		d, ok := s.res[src]
		if !ok {
			return
		}
		var keep []any
		for _, u := range strs(d, "users") {
			if u != vm {
				keep = append(keep, u)
			}
		}
		if len(keep) == 0 {
			delete(d, "users")
		} else {
			d["users"] = keep
		}
		d["lastDetachTimestamp"] = s.stamp()
	}
	for _, dev := range sortedKeys(objOf(want["disks"])) {
		e := objOf(objOf(want["disks"])[dev])
		idx := -1
		for i, d := range disks {
			if str(objOf(d), "deviceName") == dev {
				idx = i
			}
		}
		if idx >= 0 && str(objOf(disks[idx]), "source") == str(e, "source") && vpcOrStr(str(objOf(disks[idx]), "mode"), "READ_WRITE") == str(e, "mode") {
			continue
		}
		boot := idx >= 0 && objOf(disks[idx])["boot"] == true
		pos := len(disks)
		if idx >= 0 {
			pos = idx
		}
		ad, _, err := s.attachedDiskLocked(project, zone, str(o, "name"), lastSeg(str(o, "machineType")),
			map[string]any{"source": str(e, "source"), "deviceName": dev, "mode": str(e, "mode"), "autoDelete": false, "boot": boot}, pos, "preservedState.disks["+dev+"]")
		if err != nil {
			return false, err
		}
		if idx >= 0 {
			dropUser(str(objOf(disks[idx]), "source"))
			disks[idx] = norm(ad)
		} else {
			disks = append(disks, norm(ad))
		}
		d := s.res[str(ad, "source")]
		d["users"] = append(toAny(strs(d, "users")), vm)
		d["lastAttachTimestamp"] = s.stamp()
		changed = true
	}
	for _, dev := range sortedKeys(objOf(have["disks"])) {
		if _, kept := objOf(want["disks"])[dev]; kept {
			continue
		}
		if _, inTpl := tdisks[dev]; inTpl {
			continue // stateless again, still attached
		}
		if _, inPol := pol[dev]; inPol {
			continue
		}
		// A disk outside the template is detached, and kept "regardless
		// of the auto-delete rule".
		var keep []any
		for _, d := range disks {
			if str(objOf(d), "deviceName") == dev {
				dropUser(str(objOf(d), "source"))
				changed = true
				continue
			}
			keep = append(keep, d)
		}
		disks = keep
	}
	o["disks"] = disks
	region := regionOfZone(zone)
	for _, nic := range sortedKeys(objOf(want["externalIPs"])) {
		e := objOf(objOf(want["externalIPs"])[nic])
		n := vmNIC(o, nic)
		if n == nil || s.ipOfLocked(e) == vmIP(o, "externalIPs", nic) && len(listOf(n["accessConfigs"])) > 0 {
			if n != nil {
				if a, err := s.reserveLocked(vm, "", "externalIPs", nic, e); err == nil {
					s.takeAddressLocked(a, vm)
				}
			}
			continue
		}
		a, err := s.reserveLocked(vm, "", "externalIPs", nic, e)
		if err != nil {
			return false, err
		}
		if cur := vmIP(o, "externalIPs", nic); cur != "" {
			s.releaseAddressOfLocked(vm, cur)
		}
		ip := str(s.res[a], "address")
		n["accessConfigs"] = []any{obj{"kind": "compute#accessConfig", "type": "ONE_TO_ONE_NAT", "name": "External NAT", "natIP": ip,
			"networkTier": vpcOrStr(str(s.res[a], "networkTier"), "PREMIUM")}}
		s.takeAddressLocked(a, vm)
		_ = region
	}
	for _, nic := range sortedKeys(objOf(want["internalIPs"])) {
		// Already the VM's (a REPLACE makes it so otherwise): its
		// reservation, made if need be, is held by it.
		e := objOf(objOf(want["internalIPs"])[nic])
		if s.ipOfLocked(e) == vmIP(o, "internalIPs", nic) {
			if a, err := s.reserveLocked(vm, str(vmNIC(o, nic), "subnetwork"), "internalIPs", nic, e); err == nil {
				s.takeAddressLocked(a, vm)
			}
		}
	}
	if want == nil {
		delete(st, "config")
		delete(picsOf(m), lastSeg(vm))
	} else {
		st["config"] = deepCopy(want)
		pic["status"] = picEffective
	}
	s.syncDiskAutoDeleteLocked(m, vm, o)
	pruneState(m, vm)
	s.refreshManagedLocked(mgr, o, instanceTemplateOf(o))
	mgrAction(o, "REFRESHING")
	if changed {
		if _, err := s.remount(project, "zones/"+zone, "applyUpdatesToInstances", vm, o, old); err != nil {
			return false, err
		}
		return str(o, "status") == stRunning, nil
	}
	return false, nil
}

// markApplyingLocked marks VM vm's pending config as being applied by a
// recreation (APPLYING or DELETING until it is made).
func markApplyingLocked(m obj, vm string) {
	pic := picOf(m, lastSeg(vm))
	if pic == nil || !picPending(pic) {
		return
	}
	if pic["_deleted"] == true {
		pic["status"] = picDeleting
	} else {
		pic["status"] = picApplying
	}
}

// configsBusy is whether a group is applying a config itself.
func configsBusy(m obj) bool {
	for _, v := range objOf(m["_pics"]) {
		if st := str(objOf(v), "status"); st == picApplying || st == picDeleting {
			return true
		}
	}
	return false
}

// allConfigsEffective is status.stateful.perInstanceConfigs.allEffective.
func allConfigsEffective(m obj) bool {
	for _, v := range objOf(m["_pics"]) {
		if str(objOf(v), "status") != picEffective {
			return false
		}
	}
	return true
}

// preservedFromPolicyLocked is a VM's preservedStateFromPolicy: the
// policy's state of it, less what its applied config overrides.
func (s *Server) preservedFromPolicyLocked(m obj, vm string) obj {
	rec := objOf(vmStateOf(m, vm, false)["policy"])
	cfg := s.appliedConfig(m, vm)
	out := obj{}
	for _, k := range statefulKinds {
		e := obj{}
		for key, v := range objOf(rec[k]) {
			if _, over := objOf(cfg[k])[key]; !over {
				e[key] = deepCopy(v)
			}
		}
		if len(e) > 0 {
			out[k] = e
		}
	}
	return out
}
