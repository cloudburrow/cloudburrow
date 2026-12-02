package compute

import (
	"time"
)

// A managed instance group's all-instances configuration (#2319), as
// compute/docs/instance-groups/set-mig-aic and instanceGroupManagers
// (allInstancesConfig, status.allInstancesConfig) document it (read
// 2026-12-02):
//
//   - allInstancesConfig.properties carries metadata and labels, each a map,
//     that override the instance template's: "If you set the same property
//     using both the MIG's instance template and its all-instances
//     configuration, the MIG prioritizes the value from the all-instances
//     configuration". A key it does not set keeps the template's value, and
//     a key it drops is "re-inherited" from the template.
//   - Set on insert or patch. Patch merges it as a JSON merge patch: a key
//     set to null is deleted ("metadata": {"KEY1": null}), and several keys
//     are created, updated and deleted in one request.
//   - Each change is a new revision (status.allInstancesConfig
//     .currentRevision, RFC3339). New VMs, and a VM the group re-creates,
//     get it at once; existing VMs get it through the update policy: a
//     PROACTIVE group applies it ("automatically to all VMs in the group
//     based on the settings in the group's update policy"), an
//     OPPORTUNISTIC one leaves it to applyUpdatesToInstances. Applying it
//     takes REFRESH: metadata and labels are set in place, the VM is not
//     restarted. status.allInstancesConfig.effective is whether every VM
//     has the current revision, each VM's own listed as
//     listManagedInstances' allInstancesConfig.revision.
//   - "you cannot set the same property in any per-instance configuration
//     and at the same time in the group's all-instances configuration":
//     a metadata key in both is refused, whichever is set second.
//   - "You cannot canary update an all-instances configuration": there is
//     one per group, not per version.
//
// Not documented, so CloudBurrow's choices (docs/gaps.md): the error
// texts (the "Invalid value for field" form); metadata's limits are
// instances' (keys [a-zA-Z0-9-_]{1,128}, 256 KB a value, 512 KB in all)
// and labels' (64, their key and value rules); the keys created-by and
// instance-template, which the group itself sets on each VM, are refused.
// properties.exposeHostTopology ("exposes the hashed physical host ID") is
// taken when false; true answers 501, every VM here running on one host.

// aicProps are a manager's allInstancesConfig.properties.
func aicProps(m obj) obj { return objOf(objOf(m["allInstancesConfig"])["properties"]) }

// aicRevision is the revision of a manager's all-instances
// configuration, "" when it never had one.
func aicRevision(m obj) string { return str(m, "_aicRev") }

// aicPending is whether managed VM o lacks its group's current
// all-instances configuration.
func aicPending(m, o obj) bool {
	return o != nil && aicRevision(m) != "" && str(o, "_aicRev") != aicRevision(m)
}

// aicReservedKeys are the metadata keys a group sets on its VMs itself.
var aicReservedKeys = map[string]bool{"created-by": true, "instance-template": true}

// mergeAIC applies an allInstancesConfig given on insert (cur nil) or
// patch to cur: the result, nil for none, and whether it changed.
func (s *Server) mergeAIC(m obj, in any) (obj, bool, error) {
	const f = "resource.allInstancesConfig"
	cur := aicProps(m)
	md, lb := obj{}, obj{}
	for k, v := range objOf(cur["metadata"]) {
		md[k] = v
	}
	for k, v := range objOf(cur["labels"]) {
		lb[k] = v
	}
	expose := cur["exposeHostTopology"]
	if in == nil {
		md, lb, expose = obj{}, obj{}, nil
	} else {
		im, ok := in.(map[string]any)
		if !ok {
			return nil, false, invalid("Invalid value for field '%s': must be an object.", f)
		}
		pv, given := im["properties"]
		if given && pv == nil {
			md, lb, expose = obj{}, obj{}, nil
		} else if given {
			pm, ok := pv.(map[string]any)
			if !ok {
				return nil, false, invalid("Invalid value for field '%s.properties': must be an object.", f)
			}
			for k := range pm {
				if k != "metadata" && k != "labels" && k != "exposeHostTopology" {
					return nil, false, invalid("Invalid value for field '%s.properties.%s': an all-instances configuration overrides metadata and labels only.", f, k)
				}
			}
			for _, part := range []struct {
				key string
				dst obj
			}{{"metadata", md}, {"labels", lb}} {
				v, ok := pm[part.key]
				if !ok {
					continue
				}
				if v == nil {
					for k := range part.dst {
						delete(part.dst, k)
					}
					continue
				}
				vm, ok := v.(map[string]any)
				if !ok {
					return nil, false, invalid("Invalid value for field '%s.properties.%s': must be a map.", f, part.key)
				}
				for k, val := range vm {
					if val == nil {
						delete(part.dst, k)
						continue
					}
					sv, ok := val.(string)
					if !ok {
						return nil, false, invalid("Invalid value for field '%s.properties.%s[%s]': must be a string.", f, part.key, k)
					}
					part.dst[k] = sv
				}
			}
			if v, ok := pm["exposeHostTopology"]; ok {
				if v != nil && v != false && v != true {
					return nil, false, invalid("Invalid value for field '%s.properties.exposeHostTopology': must be a boolean.", f)
				}
				expose = v
			}
		}
	}
	// Metadata as an instance's, labels as a resource's.
	var items []any
	for _, k := range sortedKeys(md) {
		if aicReservedKeys[k] {
			return nil, false, invalid("Invalid value for field '%s.properties.metadata[%s]': the key is set by the managed instance group on each of its VMs.", f, k)
		}
		items = append(items, map[string]any{"key": k, "value": md[k]})
	}
	if _, err := checkMetadata(f+".properties.metadata", map[string]any{"items": items}); err != nil {
		return nil, false, err
	}
	if err := checkLabels(f+".properties.labels", lb); err != nil {
		return nil, false, err
	}
	if expose == true {
		return nil, false, unimplemented("allInstancesConfig.properties.exposeHostTopology true is not served: every VM here runs on this one machine, which has no physical host ID to expose")
	}
	// Not both here and in a per-instance config.
	for _, k := range sortedKeys(md) {
		if vm := picWithMetadataKey(m, k); vm != "" {
			return nil, false, invalid("Invalid value for field '%s.properties.metadata[%s]': the per-instance config of '%s' sets the same metadata key; a property cannot be set in both a per-instance config and the all-instances configuration.", f, k, vm)
		}
	}
	props := obj{}
	if len(md) > 0 {
		props["metadata"] = md
	}
	if len(lb) > 0 {
		props["labels"] = lb
	}
	if expose != nil {
		props["exposeHostTopology"] = expose
	}
	var out obj
	if len(props) > 0 {
		out = obj{"properties": props}
	}
	return out, !equalJSON(map[string]any(out), map[string]any(objOf(m["allInstancesConfig"]))), nil
}

// picWithMetadataKey is the name of a VM whose per-instance config
// sets metadata key k, "" when none does.
func picWithMetadataKey(m obj, k string) string {
	for _, name := range sortedKeys(objOf(m["_pics"])) {
		if _, ok := objOf(picDesired(picOf(m, name))["metadata"])[k]; ok {
			return name
		}
	}
	return ""
}

// aicMetadataConflict is the all-instances configuration's metadata key a
// per-instance config's metadata md also sets, "" when none.
func aicMetadataConflict(m obj, md map[string]any) string {
	am := objOf(aicProps(m)["metadata"])
	for _, k := range sortedKeys(obj(md)) {
		if _, ok := am[k]; ok {
			return k
		}
	}
	return ""
}

// setAICLocked gives a manager its all-instances configuration aic (nil
// for none), a new revision when it changed.
func (s *Server) setAICLocked(m obj, aic obj, changed bool) {
	if !changed {
		return
	}
	if aic == nil {
		delete(m, "allInstancesConfig")
	} else {
		m["allInstancesConfig"] = aic
	}
	// A revision is the time of the change, later than the last one.
	at := s.opts.Now().UTC()
	if prev, err := time.Parse(time.RFC3339Nano, aicRevision(m)); err == nil && !at.After(prev) {
		at = prev.Add(time.Microsecond)
	}
	m["_aicRev"] = at.Format(time.RFC3339Nano)
}

// applyAICToMetadata sets a manager's all-instances metadata over the
// template's metadata items.
func applyAICToMetadata(m obj, items []any) []any {
	md := objOf(aicProps(m)["metadata"])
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
	return items
}

// aicLabels are template tpl's labels with a manager's all-instances
// labels over them; nil when there are none.
func (s *Server) aicLabels(m obj, tpl string) map[string]any {
	out := map[string]any{}
	for k, v := range objOf(objOf(s.res[tpl]["properties"])["labels"]) {
		out[k] = v
	}
	for k, v := range objOf(aicProps(m)["labels"]) {
		out[k] = v
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// refreshAICLabelsLocked gives managed VM o its template's labels with the
// group's all-instances labels over them, and records the revision it
// now has.
func (s *Server) refreshAICLabelsLocked(m, o obj, tpl string) {
	if aicRevision(m) == "" {
		return
	}
	l := s.aicLabels(m, tpl)
	if l == nil {
		delete(o, "labels")
	} else {
		o["labels"] = l
	}
	o["labelFingerprint"] = labelFingerprint(l)
	o["_aicRev"] = aicRevision(m)
}

// aicStatus is a manager's status.allInstancesConfig: whether each of its
// live VMs has the current revision, and that revision.
func (s *Server) aicStatus(m obj, live []string) obj {
	st := obj{"effective": true}
	for _, vm := range live {
		if aicPending(m, s.res[vm]) {
			st["effective"] = false
		}
	}
	if r := aicRevision(m); r != "" {
		st["currentRevision"] = r
	}
	return st
}
