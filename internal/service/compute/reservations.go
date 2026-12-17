package compute

import (
	"context"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/orgpolicy"
	"github.com/cloudburrow/cloudburrow/internal/resource"
)

// Reservations (#3053): zonal reservations of Compute Engine capacity
// and the VMs that consume them, as Google documents them
// (compute/docs/reference/rest/v1/reservations,
// compute/docs/instances/reservations-overview, reservations-consume,
// reservations-single-project, reservations-shared, reservations-modify,
// reservations-delete; read 2026-12-16):
//   - reservations insert, get, list, aggregatedList, delete, resize and
//     update (shareSettings' projects, the auto-delete time and
//     reservationSharingPolicy), and IAM;
//   - a reservation reserves specificReservation.count VMs of one set of
//     properties (instanceProperties, or a sourceInstanceTemplate's), in
//     its project (LOCAL) or shared with other projects
//     (SPECIFIC_PROJECTS); specificReservationRequired keeps it for VMs
//     that name it;
//   - a VM's reservationAffinity: ANY_RESERVATION (the default) consumes
//     a matching automatically consumed reservation when one has room,
//     else the VM runs on demand; SPECIFIC_RESERVATION names one
//     (key compute.googleapis.com/reservation-name), refused when it does
//     not exist, is not shared with the VM's project, does not match or is
//     full; NO_RESERVATION consumes none. A VM consumes while it runs:
//     stopping, suspending or deleting it releases its slot, and starting
//     or resuming it consumes again. inUseCount is the VMs consuming.
//
// Nothing is held back on this machine for a reservation: it is
// accounting, the capacity Compute Engine promises being whatever the host
// has. performMaintenance (GPU reservations' maintenance) is 501: no
// reservation here has hosts to maintain.

// reservationNameKey is the key a SPECIFIC_RESERVATION affinity names a
// reservation by; the API reference also gives googleapis.com/reservation-name.
const reservationNameKey = "compute.googleapis.com/reservation-name"

// reservationKey is the field of an instance that holds the reservation it
// consumes.
const reservationKey = "_reservation"

// maxShareProjects is the number of consumer projects a shared reservation
// takes: "You can share a reservation with up to 100 consumer projects"
// (reservations-shared).
const maxShareProjects = 100

// reservations serves zones/Z/reservations.
func (s *Server) reservations(c call, zone string) (obj, error) {
	p, n := c.parts, len(c.parts)
	coll := "projects/" + c.project + "/zones/" + zone + "/reservations"
	scope := "zones/" + zone
	s.expireReservationsLocked()
	switch {
	case n == 3 && c.method == http.MethodGet:
		out, err := s.listOut("compute#reservationList", coll, s.res, c.query)
		if err == nil {
			for _, it := range out["items"].([]obj) {
				s.refreshReservationLocked(it)
			}
		}
		return out, err
	case n == 3 && c.method == http.MethodPost:
		return s.insertReservation(c, zone)
	}
	if n < 4 {
		return nil, unimplemented("%s on reservations", c.method)
	}
	if n == 5 && p[4] == "performMaintenance" {
		return nil, unimplemented("reservations.performMaintenance is not served (#3053): it maintains GPU reservations' hosts, and no reservation here has hosts")
	}
	rel := coll + "/" + p[3]
	o, ok := s.res[rel]
	if !ok {
		return nil, notFound(rel)
	}
	switch {
	case n == 4 && c.method == http.MethodGet:
		s.refreshReservationLocked(o)
		return o, nil
	case n == 4 && c.method == http.MethodDelete:
		// "You can only delete a specifically targeted reservation if no
		// VMs consume it"; "You can delete an automatically consumed
		// reservation without stopping or suspending VMs": they keep
		// running, on demand (reservations-delete).
		users := s.reservationConsumersLocked(rel, true)
		if o["specificReservationRequired"] == true && len(users) > 0 {
			return nil, inUse("reservation", rel, users[0])
		}
		for _, vm := range s.reservationConsumersLocked(rel, false) {
			s.releaseReservationLocked(s.res[vm])
		}
		delete(s.res, rel)
		return s.done(c.project, scope, "delete", rel, o["id"])
	case n == 4 && c.method == http.MethodPatch:
		return s.updateReservation(c, scope, rel, o)
	case n == 5 && c.method == http.MethodPost && p[4] == "resize":
		return s.resizeReservation(c, scope, rel, o)
	}
	return nil, unimplemented("%s on reservations/%s is not served (#3053): reservations are served with insert, get, list, aggregatedList, delete, resize, update and IAM",
		c.method, strings.Join(p[3:], "/"))
}

// reservationFields are the Reservation fields insert takes: the rest are
// output only, or are GPU, TPU and AI Hypercomputer settings (aggregate
// reservations, dense deployment, maintenance scheduling, compact
// placement) that no machine type served here takes.
var reservationFields = map[string]bool{"name": true, "description": true, "zone": true, "specificReservation": true,
	"specificReservationRequired": true, "shareSettings": true, "deleteAtTime": true, "deleteAfterDuration": true,
	"reservationSharingPolicy": true,
	// Output only: ignored on insert, as Google ignores them.
	"kind": true, "id": true, "selfLink": true, "creationTimestamp": true, "status": true, "commitment": true,
	"satisfiesPzs": true, "resourceStatus": true, "linkedCommitments": true, "resourceMetadata": true, "selfLinkWithId": true}

// maxReservationCount is a reservation's most VMs: "Must be less than or
// equal to 1000" (troubleshooting-reservation-creation); resize's
// "minimum = 1 and maximum = 1000".
const maxReservationCount = 1000

func checkReservationCount(field string, v any) (int64, error) {
	n, ok, err := intField(v, field)
	if err != nil {
		return 0, err
	}
	if !ok {
		return 0, required(field)
	}
	if n < 1 {
		return 0, invalid("Invalid value for field '%s': %d. Must be greater than or equal to 1", field, n)
	}
	if n > maxReservationCount {
		return 0, invalid("Invalid value for field '%s': %d. Must be less than or equal to %d", field, n, maxReservationCount)
	}
	return n, nil
}

func (s *Server) insertReservation(c call, zone string) (obj, error) {
	b := c.body
	name := str(b, "name")
	if err := checkName("resource.name", name); err != nil {
		return nil, err
	}
	rel := zoneRel(c.project, zone, "reservations", name)
	if _, ok := s.res[rel]; ok {
		return nil, errf(http.StatusConflict, "alreadyExists", "The resource '%s' already exists", rel)
	}
	var extra []string
	for k, v := range b {
		if !reservationFields[k] && v != nil {
			extra = append(extra, k)
		}
	}
	if len(extra) > 0 {
		sort.Strings(extra)
		return nil, unimplemented("reservations with %s are not served (#3053): those are GPU, TPU and AI Hypercomputer reservations' settings, for machine types this machine does not run",
			strings.Join(extra, ", "))
	}
	if z := str(b, "zone"); z != "" && lastSeg(z) != zone {
		return nil, invalid("Invalid value for field 'resource.zone': '%s'. The zone of the reservation must be the zone of the request ('%s').", z, zone)
	}
	sr := objOf(b["specificReservation"])
	if sr == nil {
		return nil, required("resource.specificReservation")
	}
	spec, props, err := s.reservationSpecLocked(c.project, zone, sr)
	if err != nil {
		return nil, err
	}
	share, err := s.checkShareSettingsLocked(c.project, objOf(b["shareSettings"]), "resource.shareSettings")
	if err != nil {
		return nil, err
	}
	o := obj{"kind": "compute#reservation", "id": newID(), "name": name, "zone": "projects/" + c.project + "/zones/" + zone,
		"selfLink": rel, "creationTimestamp": s.stamp(), "status": "READY", "specificReservation": spec,
		"specificReservationRequired": b["specificReservationRequired"] == true, "shareSettings": share,
		"satisfiesPzs": false, "_props": props}
	if d := str(b, "description"); d != "" {
		o["description"] = d
	}
	if t := str(spec, "sourceInstanceTemplate"); t != "" {
		// resourceStatus.specificSkuAllocation.sourceInstanceTemplateId:
		// the template the reservation was made from.
		o["resourceStatus"] = obj{"specificSkuAllocation": obj{"sourceInstanceTemplateId": str(s.res[t], "id")}}
	}
	if err := s.applyReservationDeletionLocked(o, b, "resource"); err != nil {
		return nil, err
	}
	if rsp := objOf(b["reservationSharingPolicy"]); rsp != nil {
		v, err := checkSharingPolicy(rsp, "resource.reservationSharingPolicy")
		if err != nil {
			return nil, err
		}
		o["reservationSharingPolicy"] = v
	}
	s.res[rel] = norm(o)
	return s.done(c.project, "zones/"+zone, "insert", rel, o["id"])
}

// reservationSpecLocked checks a specificReservation: a count of 1 to 1000,
// and the VMs' properties (instanceProperties) or the instance template of
// the project they are taken from (sourceInstanceTemplate), not both. It
// returns the stored specificReservation and the properties VMs are
// matched on.
func (s *Server) reservationSpecLocked(project, zone string, sr obj) (obj, obj, error) {
	const f = "resource.specificReservation"
	count, err := checkReservationCount(f+".count", sr["count"])
	if err != nil {
		return nil, nil, err
	}
	ip := objOf(sr["instanceProperties"])
	tpl := str(sr, "sourceInstanceTemplate")
	switch {
	case ip != nil && tpl != "":
		return nil, nil, invalid("Reservation cannot override properties populated by source resource.")
	case ip == nil && tpl == "":
		return nil, nil, required(f + ".instanceProperties")
	}
	spec := obj{"count": strconv.FormatInt(count, 10), "inUseCount": "0"}
	var props obj
	if tpl != "" {
		rel := Rel(tpl, project)
		if !strings.HasPrefix(rel, "projects/") {
			rel = "projects/" + project + "/" + strings.TrimPrefix(rel, "/")
		}
		if strings.Split(rel, "/")[1] != project {
			return nil, nil, invalid("Cross project referencing is not allowed for this resource.")
		}
		t, ok := s.res[rel]
		if !ok || !strings.Contains(rel, "/instanceTemplates/") {
			return nil, nil, invalid("Source resource reference provided invalid.")
		}
		if r := lastSeg(str(t, "region")); r != "" && r != regionOfZone(zone) {
			return nil, nil, invalid("Reservation cannot be created outside the zone/region of source resource.")
		}
		tp := objOf(t["properties"])
		props = obj{"machineType": lastSeg(str(tp, "machineType"))}
		if mcp := str(tp, "minCpuPlatform"); mcp != "" {
			props["minCpuPlatform"] = mcp
		}
		if l := listOf(tp["guestAccelerators"]); len(l) > 0 {
			props["guestAccelerators"] = l
		}
		spec["sourceInstanceTemplate"] = rel
		return spec, props, nil
	}
	mt := lastSeg(str(ip, "machineType"))
	if mt == "" {
		return nil, nil, required(f + ".instanceProperties.machineType")
	}
	if _, ok := LookupMachineType(mt); !ok {
		return nil, nil, invalid("Invalid value for field '%s.instanceProperties.machineType': '%s'. Machine type with name '%s' does not exist in zone '%s'.",
			f, str(ip, "machineType"), mt, zone)
	}
	props = obj{"machineType": mt}
	if mcp := str(ip, "minCpuPlatform"); mcp != "" {
		props["minCpuPlatform"] = mcp
	}
	for i, e := range listOf(ip["guestAccelerators"]) {
		a := objOf(e)
		n, _, err := intField(a["acceleratorCount"], fmt.Sprintf("%s.instanceProperties.guestAccelerators[%d].acceleratorCount", f, i))
		if err != nil {
			return nil, nil, err
		}
		if str(a, "acceleratorType") == "" || n < 1 {
			return nil, nil, invalid("Invalid value for field '%s.instanceProperties.guestAccelerators[%d]': an accelerator needs an acceleratorType and an acceleratorCount of at least 1.", f, i)
		}
	}
	if l := listOf(ip["guestAccelerators"]); len(l) > 0 {
		props["guestAccelerators"] = l
	}
	var ssds []any
	for i, e := range listOf(ip["localSsds"]) {
		d := objOf(e)
		g, _, _ := intField(d["diskSizeGb"], "")
		if g <= 0 {
			return nil, nil, invalid("Invalid value for field '%s.instanceProperties.localSsds[%d].diskSizeGb': '%v'. A Local SSD disk has a size.", f, i, d["diskSizeGb"])
		}
		// "Specifies the disk interface ... either SCSI or NVME. The
		// default is SCSI."
		in := vpcOrStr(str(d, "interface"), "SCSI")
		if in != "SCSI" && in != "NVME" {
			return nil, nil, invalid("Invalid value for field '%s.instanceProperties.localSsds[%d].interface': '%s'. Must be SCSI or NVME.", f, i, in)
		}
		ssds = append(ssds, obj{"diskSizeGb": strconv.FormatInt(g, 10), "interface": in})
	}
	if len(ssds) > 0 {
		props["localSsds"] = ssds
	}
	if lh := str(ip, "locationHint"); lh != "" {
		props["locationHint"] = lh
	}
	spec["instanceProperties"] = deepCopy(props)
	return spec, props, nil
}

// SharedReservationsOwnerProjects is the list constraint naming the
// projects that may own shared reservations: "This allowlist is empty by
// default, so you can't create shared reservations until your
// organization grants this permission to one or more projects"
// (reservations-shared).
const SharedReservationsOwnerProjects = "compute.sharedReservationsOwnerProjects"

// checkShareSettingsLocked checks a reservation's shareSettings: LOCAL
// (the default), SPECIFIC_PROJECTS with a projectMap of 1 to 100 consumer
// projects of the owner's organization, not the owner, or ORGANIZATION
// (every project of the owner's organization). A shared reservation's
// owner must be in an organization, and allowed by
// compute.sharedReservationsOwnerProjects. The messages are Google's
// (troubleshooting-reservation-creation).
func (s *Server) checkShareSettingsLocked(owner string, ss obj, field string) (obj, error) {
	st := vpcOrStr(str(ss, "shareType"), "LOCAL")
	if st == "SHARE_TYPE_UNSPECIFIED" {
		st = "LOCAL"
	}
	pm := objOf(ss["projectMap"])
	switch st {
	case "LOCAL":
		if len(pm) > 0 {
			return nil, invalid("Invalid value for field '%s.projectMap': projectMap is only valid when shareType is SPECIFIC_PROJECTS.", field)
		}
		return obj{"shareType": "LOCAL"}, nil
	case "SPECIFIC_PROJECTS", "ORGANIZATION":
	default:
		return nil, invalid("Invalid value for field '%s.shareType': '%s'. Must be LOCAL, SPECIFIC_PROJECTS or ORGANIZATION.", field, st)
	}
	if err := s.checkSharedOwner(owner); err != nil {
		return nil, err
	}
	if st == "ORGANIZATION" {
		if len(pm) > 0 {
			return nil, invalid("Invalid value for field '%s.projectMap': projectMap is only valid when shareType is SPECIFIC_PROJECTS.", field)
		}
		return obj{"shareType": "ORGANIZATION"}, nil
	}
	if len(pm) == 0 {
		return nil, invalid("Have to share with at least 1 project.")
	}
	if len(pm) > maxShareProjects {
		return nil, invalid("Can only share with at most %d projects.", maxShareProjects)
	}
	out := obj{}
	for k, v := range pm {
		id := str(objOf(v), "projectId")
		if id == "" {
			id = k
		}
		if id != k {
			return nil, invalid("Invalid value for field '%s.projectMap.%s.projectId': '%s'. The project ID should be the same as the key of this project config in the parent map.", field, k, id)
		}
		if id == owner {
			return nil, invalid("Project %s which is the owner project of this reservation is always included in the share projects, please do not add it.", id)
		}
		if !s.sameOrganization(owner, id) {
			return nil, invalid("Project %s doesn't exist or doesn't belong to the same organization of the current project.", id)
		}
		out[id] = obj{"projectId": id}
	}
	return obj{"shareType": "SPECIFIC_PROJECTS", "projectMap": out}, nil
}

// checkSharedOwner refuses a shared reservation of a project outside an
// organization, or one compute.sharedReservationsOwnerProjects does not
// allow (its values: projects/NUMBER or projects/ID, or
// under:organizations/N of the project's organization).
func (s *Server) checkSharedOwner(owner string) error {
	if s.opts.ProjectOrganization != nil {
		if org, known := s.opts.ProjectOrganization(owner); known && org == "" {
			return invalid("Cannot create Shared Reservations in a project that does not belong to an organization.")
		}
	}
	if !orgpolicy.SourceSet() {
		return nil
	}
	number := strconv.FormatInt(resource.ProjectNumber(owner), 10)
	org := orgpolicy.Customer.OrgNumber
	if s.opts.ProjectOrganization != nil {
		if o, _ := s.opts.ProjectOrganization(owner); o != "" {
			org = strings.TrimPrefix(o, "organizations/")
		}
	}
	match := func(pv, _ string) bool {
		pv = strings.TrimPrefix(pv, "is:")
		switch pv {
		case "projects/" + number, "projects/" + owner, "under:projects/" + number, "under:projects/" + owner,
			"under:organizations/" + org:
			return true
		}
		return false
	}
	if !orgpolicy.ListAllowsOn(context.Background(), "projects/"+owner, SharedReservationsOwnerProjects, "projects/"+number, match, false) {
		return errf(http.StatusPreconditionFailed, "conditionNotMet",
			"Constraint constraints/%s violated for project projects/%s.", SharedReservationsOwnerProjects, number)
	}
	return nil
}

// sameOrganization is whether project id exists and is in owner's
// organization.
func (s *Server) sameOrganization(owner, id string) bool {
	if s.opts.ProjectOrganization == nil {
		return true
	}
	org, known := s.opts.ProjectOrganization(id)
	oo, _ := s.opts.ProjectOrganization(owner)
	return known && org == oo
}

// checkSharingPolicy checks reservationSharingPolicy.serviceShareType:
// whether Google Cloud services (Vertex AI and the like) may use the
// reservation.
func checkSharingPolicy(rsp obj, field string) (obj, error) {
	t := vpcOrStr(str(rsp, "serviceShareType"), "SERVICE_SHARE_TYPE_UNSPECIFIED")
	switch t {
	case "ALLOW_ALL", "DISALLOW_ALL", "SERVICE_SHARE_TYPE_UNSPECIFIED":
		return obj{"serviceShareType": t}, nil
	}
	return nil, invalid("Invalid value for field '%s.serviceShareType': '%s'. Must be ALLOW_ALL or DISALLOW_ALL.", field, t)
}

// applyReservationDeletionLocked sets deleteAtTime from the body's
// deleteAtTime (RFC 3339) or deleteAfterDuration (from now): at most one
// of the two, in the future.
func (s *Server) applyReservationDeletionLocked(o, b obj, field string) error {
	at, after := str(b, "deleteAtTime"), objOf(b["deleteAfterDuration"])
	if at != "" && after != nil {
		return invalid("Invalid value for field '%s': at most one of deleteAtTime and deleteAfterDuration may be set.", field)
	}
	now := s.opts.Now()
	switch {
	case at != "":
		t, err := time.Parse(time.RFC3339Nano, at)
		if err != nil {
			return invalid("Invalid value for field '%s.deleteAtTime': '%s'. Must be an RFC 3339 timestamp.", field, at)
		}
		if !t.After(now) {
			return invalid("Invalid value for field '%s.deleteAtTime': '%s'. The time must be in the future.", field, at)
		}
		o["deleteAtTime"] = t.UTC().Format(time.RFC3339Nano)
		delete(o, "deleteAfterDuration")
	case after != nil:
		secs, _, err := intField(after["seconds"], field+".deleteAfterDuration.seconds")
		if err != nil {
			return err
		}
		nanos, _, err := intField(after["nanos"], field+".deleteAfterDuration.nanos")
		if err != nil {
			return err
		}
		d := time.Duration(secs)*time.Second + time.Duration(nanos)
		if d <= 0 {
			return invalid("Invalid value for field '%s.deleteAfterDuration': the duration must be positive.", field)
		}
		o["deleteAtTime"] = now.Add(d).UTC().Format(time.RFC3339Nano)
		o["deleteAfterDuration"] = obj{"seconds": strconv.FormatInt(secs, 10), "nanos": nanos}
	}
	return nil
}

// expireReservationsLocked deletes the reservations whose deleteAtTime has
// passed: the reservation is deleted at that time (reservations-delete's
// auto-delete), its VMs running on.
func (s *Server) expireReservationsLocked() {
	now := s.opts.Now()
	for k, o := range s.res {
		at := str(o, "deleteAtTime")
		if at == "" || !strings.Contains(k, "/reservations/") {
			continue
		}
		if t, err := time.Parse(time.RFC3339Nano, at); err == nil && !t.After(now) {
			for _, vm := range s.reservationConsumersLocked(k, false) {
				s.releaseReservationLocked(s.res[vm])
			}
			delete(s.res, k)
		}
	}
}

// resizeReservation is reservations.resize: specificSkuCount VMs, 1 to
// 1000. A specifically targeted reservation can't be made smaller than its
// VMs consuming it (reservations-modify: "verify that the number of
// compute instances that consume the reservation doesn't exceed the new,
// smaller number"); an automatically consumed one can, its last VMs
// running on, on demand.
func (s *Server) resizeReservation(c call, scope, rel string, o obj) (obj, error) {
	n, err := checkReservationCount("specificSkuCount", c.body["specificSkuCount"])
	if err != nil {
		return nil, err
	}
	used := s.reservationConsumersLocked(rel, true)
	if int64(len(used)) > n {
		if o["specificReservationRequired"] == true {
			return nil, invalid("Invalid value for field 'specificSkuCount': %d. %d VMs consume the specifically targeted reservation '%s': stop, suspend or delete VMs first.", n, len(used), rel)
		}
		for _, vm := range used[n:] {
			s.releaseReservationLocked(s.res[vm])
		}
	}
	objOf(o["specificReservation"])["count"] = strconv.FormatInt(n, 10)
	return s.done(c.project, scope, "compute.reservations.resize", rel, o["id"])
}

// updateReservation is reservations.update, of the fields its paths (or
// updateMask) name, as reservations-modify documents them:
// specificReservationRequired (refused while VMs consume the
// reservation), shareSettings.shareType, shareSettings.projectMap.P (the
// project added when the body has it, removed when not; projectMap or
// shareSettings names them all), reservationSharingPolicy(.serviceShareType)
// and deleteAtTime or deleteAfterDuration (both named with neither in the
// body turns auto-delete off). "For any other property you must create a
// new reservation"; the count changes with resize.
func (s *Server) updateReservation(c call, scope, rel string, o obj) (obj, error) {
	var paths []string
	for _, k := range []string{"paths", "updateMask"} {
		for _, p := range c.query[k] {
			for _, e := range strings.Split(p, ",") {
				if e = strings.TrimSpace(e); e != "" {
					paths = append(paths, e)
				}
			}
		}
	}
	if len(paths) == 0 {
		return nil, invalid("Invalid value for field 'paths': ''. Name at least one field to update.")
	}
	owner := strings.Split(rel, "/")[1]
	b := c.body
	next := deepCopy(o).(obj)
	share := objOf(next["shareSettings"])
	bShare := objOf(b["shareSettings"])
	bMap := objOf(bShare["projectMap"])
	pm := obj{}
	for k, v := range objOf(share["projectMap"]) {
		pm[k] = v
	}
	shareType := str(share, "shareType")
	shareChanged, deletionDone := false, false
	for _, p := range paths {
		switch {
		case p == "specificReservationRequired":
			// "You must stop, suspend, or delete all compute instances that
			// consume the reservation. Otherwise, modifying the reservation
			// fails."
			if users := s.reservationConsumersLocked(rel, true); len(users) > 0 {
				return nil, errf(http.StatusBadRequest, "resourceInUseByAnotherResource",
					"The reservation '%s' is consumed by %s: stop, suspend or delete the VMs that consume it before changing how it is consumed.", rel, users[0])
			}
			next["specificReservationRequired"] = b["specificReservationRequired"] == true
		case p == "shareSettings.shareType":
			shareType, shareChanged = vpcOrStr(str(bShare, "shareType"), "LOCAL"), true
		case p == "shareSettings" || p == "shareSettings.projectMap":
			shareType, shareChanged = vpcOrStr(str(bShare, "shareType"), shareType), true
			pm = obj{}
			for k := range bMap {
				pm[k] = obj{"projectId": k}
			}
		case strings.HasPrefix(p, "shareSettings.projectMap."):
			id := strings.TrimPrefix(p, "shareSettings.projectMap.")
			if _, add := bMap[id]; add {
				pm[id] = obj{"projectId": id}
			} else {
				delete(pm, id)
			}
			shareChanged = true
		case p == "reservationSharingPolicy" || p == "reservationSharingPolicy.serviceShareType":
			v, err := checkSharingPolicy(objOf(b["reservationSharingPolicy"]), "resource.reservationSharingPolicy")
			if err != nil {
				return nil, err
			}
			next["reservationSharingPolicy"] = v
		case p == "deleteAtTime" || p == "deleteAfterDuration" || strings.HasPrefix(p, "deleteAfterDuration."):
			if deletionDone {
				continue
			}
			deletionDone = true
			delete(next, "deleteAtTime")
			delete(next, "deleteAfterDuration")
			if err := s.applyReservationDeletionLocked(next, b, "resource"); err != nil {
				return nil, err
			}
		default:
			return nil, invalid("Invalid value for field 'paths': '%s'. reservations.update changes specificReservationRequired, shareSettings, reservationSharingPolicy and the auto-delete time: for any other property, create a new reservation (the count changes with resize).", p)
		}
	}
	if shareChanged {
		if shareType != "SPECIFIC_PROJECTS" {
			pm = nil
		}
		ss, err := s.checkShareSettingsLocked(owner, obj{"shareType": shareType, "projectMap": pm}, "resource.shareSettings")
		if err != nil {
			return nil, err
		}
		next["shareSettings"] = ss
	}
	// A project the reservation is no longer shared with stops consuming
	// it: its VMs run on, on demand.
	for _, vm := range s.reservationConsumersLocked(rel, false) {
		if !sharedWith(next, owner, strings.Split(vm, "/")[1], s.sameOrganization) {
			s.releaseReservationLocked(s.res[vm])
		}
	}
	props := o["_props"]
	for k := range o {
		delete(o, k)
	}
	for k, v := range norm(next) {
		o[k] = v
	}
	o["_props"] = props
	return s.done(c.project, scope, "compute.reservations.update", rel, o["id"])
}

// consumingStatus is whether a VM of status st consumes its reservation: a
// stopped or suspended VM does not.
func consumingStatus(st string) bool {
	return st != stTerminated && st != stSuspended && st != ""
}

// reservationConsumersLocked are the VMs that hold rel, only those that
// consume it now when consuming.
func (s *Server) reservationConsumersLocked(rel string, consuming bool) []string {
	var out []string
	for k, o := range s.res {
		if str(o, reservationKey) == rel && strings.Contains(k, "/instances/") && (!consuming || consumingStatus(str(o, "status"))) {
			out = append(out, k)
		}
	}
	sort.Strings(out)
	return out
}

// refreshReservationLocked sets specificReservation.inUseCount.
func (s *Server) refreshReservationLocked(o obj) {
	if sr := objOf(o["specificReservation"]); sr != nil {
		sr["inUseCount"] = strconv.Itoa(len(s.reservationConsumersLocked(str(o, "selfLink"), true)))
	}
}

// releaseReservationLocked stops o consuming its reservation.
func (s *Server) releaseReservationLocked(o obj) {
	if o == nil {
		return
	}
	delete(o, reservationKey)
	if rs := objOf(o["resourceStatus"]); rs != nil {
		delete(rs, "reservationConsumptionInfo")
		if len(rs) == 0 {
			delete(o, "resourceStatus")
		}
	}
}

// checkReservationAffinity checks a reservationAffinity and returns it as
// stored: ANY_RESERVATION when it is absent.
func checkReservationAffinity(v any, field string) (obj, error) {
	a := objOf(v)
	t := vpcOrStr(str(a, "consumeReservationType"), "ANY_RESERVATION")
	if t == "UNSPECIFIED" {
		t = "ANY_RESERVATION"
	}
	key, values := str(a, "key"), strs(a, "values")
	switch t {
	case "ANY_RESERVATION", "NO_RESERVATION":
		if key != "" || len(values) > 0 {
			return nil, invalid("Invalid value for field '%s.key': '%s'. key and values are set only with consumeReservationType SPECIFIC_RESERVATION.", field, key)
		}
		return obj{"consumeReservationType": t}, nil
	case "SPECIFIC_RESERVATION":
	default:
		return nil, invalid("Invalid value for field '%s.consumeReservationType': '%s'. Must be ANY_RESERVATION, SPECIFIC_RESERVATION or NO_RESERVATION.", field, t)
	}
	if key != reservationNameKey && key != "googleapis.com/reservation-name" {
		return nil, invalid("Invalid value for field '%s.key': '%s'. A SPECIFIC_RESERVATION affinity names its reservation with the key %s.", field, key, reservationNameKey)
	}
	if len(values) != 1 || values[0] == "" {
		return nil, invalid("Invalid value for field '%s.values': a SPECIFIC_RESERVATION affinity names exactly one reservation.", field)
	}
	return obj{"consumeReservationType": t, "key": key, "values": []any{values[0]}}, nil
}

// specificReservationRel is the reservation a SPECIFIC_RESERVATION value
// names, in zone: a name of the VM's project, or
// projects/OWNER/reservations/NAME (a shared reservation of another
// project), or a full zonal name.
func specificReservationRel(project, zone, v string) string {
	v = Rel(v, project)
	parts := strings.Split(v, "/")
	switch {
	case len(parts) == 1:
		return zoneRel(project, zone, "reservations", v)
	case len(parts) == 4 && parts[0] == "projects" && parts[2] == "reservations":
		return zoneRel(parts[1], zone, "reservations", parts[3])
	}
	return v
}

// sharedWith is whether reservation r (of project owner) may be consumed
// by project's VMs: its own, a SPECIFIC_PROJECTS reservation's consumer
// projects, or an ORGANIZATION reservation's organization's projects.
func sharedWith(r obj, owner, project string, sameOrg func(owner, id string) bool) bool {
	if owner == project {
		return true
	}
	ss := objOf(r["shareSettings"])
	switch str(ss, "shareType") {
	case "SPECIFIC_PROJECTS":
		_, ok := objOf(ss["projectMap"])[project]
		return ok
	case "ORGANIZATION":
		return sameOrg(owner, project)
	}
	return false
}

// reservationMismatch is why a VM of machine type mt (with guest
// accelerators gpus and minCpuPlatform mcp, and no local SSDs: none is
// served) can't consume r: "a VM must have properties that exactly match
// the reservation's properties" (reservations-consume), "" when it can.
func reservationMismatch(r obj, mt, mcp string) string {
	p := objOf(r["_props"])
	switch {
	case str(p, "machineType") != mt:
		return fmt.Sprintf("the VM's machine type %s is not the reservation's %s", mt, str(p, "machineType"))
	case str(p, "minCpuPlatform") != "" && str(p, "minCpuPlatform") != "Automatic" && str(p, "minCpuPlatform") != mcp:
		return fmt.Sprintf("the VM's minimum CPU platform %q is not the reservation's %q", mcp, str(p, "minCpuPlatform"))
	case len(listOf(p["guestAccelerators"])) > 0:
		return "the reservation reserves GPUs, which the VM has none of"
	case len(listOf(p["localSsds"])) > 0:
		return "the reservation reserves Local SSD disks, which the VM has none of"
	}
	return ""
}

// consumeReservationLocked applies o's reservationAffinity (aff, checked)
// as the VM in project and zone starts: the reservation it consumes, if
// any, is recorded on it. Spot and preemptible VMs consume none ("Spot VMs
// and preemptible VMs can't consume reservations", reservations-overview).
func (s *Server) consumeReservationLocked(project, zone string, o obj, aff obj) error {
	s.expireReservationsLocked()
	s.releaseReservationLocked(o)
	mt := lastSeg(str(o, "machineType"))
	mcp := str(o, "minCpuPlatform")
	sched := objOf(o["scheduling"])
	spot := str(sched, "provisioningModel") == "SPOT" || sched["preemptible"] == true
	self := str(o, "selfLink")
	free := func(rel string, r obj) bool {
		n, _, _ := intField(objOf(r["specificReservation"])["count"], "")
		used := 0
		for _, vm := range s.reservationConsumersLocked(rel, true) {
			if vm != self {
				used++
			}
		}
		return int64(used) < n
	}
	switch str(aff, "consumeReservationType") {
	case "NO_RESERVATION":
		return nil
	case "SPECIFIC_RESERVATION":
		// "Only new VMs that you create can consume this type of
		// reservation", and the VM is not created when it can't: Google's
		// "Invalid value for field 'resource.reservationAffinity': ... No
		// available resources in specified reservations [NAME]."
		// (troubleshooting-vm-creation). Its text for a reservation that
		// does not exist or is not shared with the project is UNVERIFIED
		// (re-read 2026-12-16: docs.cloud.google.com/compute/docs/
		// troubleshooting/troubleshooting-vm-creation does not publish it):
		// the same, with the reason.
		v := strs(aff, "values")[0]
		rel := specificReservationRel(project, zone, v)
		refuse := func(why string) error {
			return invalid("Invalid value for field 'resource.reservationAffinity': '%s'. No available resources in specified reservations [%s]: %s.", v, v, why)
		}
		r, ok := s.res[rel]
		if !ok || !strings.Contains(rel, "/zones/"+zone+"/reservations/") {
			return refuse(fmt.Sprintf("the reservation %s does not exist", rel))
		}
		owner := strings.Split(rel, "/")[1]
		if !sharedWith(r, owner, project, s.sameOrganization) {
			return refuse(fmt.Sprintf("the reservation %s is not shared with project %s", rel, project))
		}
		if spot {
			return refuse("Spot VMs and preemptible VMs can't consume reservations")
		}
		if why := reservationMismatch(r, mt, mcp); why != "" {
			return refuse(why)
		}
		if !free(rel, r) {
			return refuse(fmt.Sprintf("all %s VMs of the reservation are in use", str(objOf(r["specificReservation"]), "count")))
		}
		s.takeReservationLocked(o, rel)
		return nil
	}
	// ANY_RESERVATION: a matching reservation that is consumed
	// automatically (specificReservationRequired false) and has room, the
	// project's own first; else none, and the VM runs on demand.
	if spot {
		return nil
	}
	var own, shared []string
	for k, r := range s.res {
		if !strings.Contains(k, "/zones/"+zone+"/reservations/") || r["specificReservationRequired"] == true {
			continue
		}
		owner := strings.Split(k, "/")[1]
		if !sharedWith(r, owner, project, s.sameOrganization) || reservationMismatch(r, mt, mcp) != "" || !free(k, r) {
			continue
		}
		if owner == project {
			own = append(own, k)
		} else {
			shared = append(shared, k)
		}
	}
	sort.Strings(own)
	sort.Strings(shared)
	if l := append(own, shared...); len(l) > 0 {
		s.takeReservationLocked(o, l[0])
	}
	return nil
}

// takeReservationLocked records that o consumes rel:
// resourceStatus.reservationConsumptionInfo.consumedReservation.
func (s *Server) takeReservationLocked(o obj, rel string) {
	o[reservationKey] = rel
	rs := objOf(o["resourceStatus"])
	if rs == nil {
		rs = obj{}
		o["resourceStatus"] = rs
	}
	rs["reservationConsumptionInfo"] = obj{"consumedReservation": rel}
}
