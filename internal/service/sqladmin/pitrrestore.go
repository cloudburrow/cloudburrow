package sqladmin

// instances.pointInTimeRestore (#1425): "Point in time restore for an
// instance managed by Google Cloud Backup and Disaster Recovery". Its
// datasource is a Backup and DR Service datasource,
// projects/{project}/locations/{region}/backupVaults/{vault}/dataSources/{datasource},
// which exists once a backup plan association enrolls an instance in a
// backup vault (internal/service/backupdr, #1433). The request is checked as
// Google checks it; the datasource is resolved to the instance it protects,
// and the target is made by instances.clone's path to a point in time
// (pitr.go). Without the Backup and DR Service the call is 501.

import (
	"net/http"
	"regexp"
	"strings"
	"time"
)

// datasourceRE is a Backup and DR datasource name.
var datasourceRE = regexp.MustCompile(`^projects/[^/]+/locations/[^/]+/backupVaults/[^/]+/dataSources/[^/]+$`)

// pointInTimeRestore serves POST projects/{project}:pointInTimeRestore,
// whose body is a PointInTimeRestoreContext.
func (s *Server) pointInTimeRestore(r *http.Request, base, project string) (any, error) {
	var body struct {
		Datasource             string `json:"datasource"`
		TargetInstance         string `json:"targetInstance"`
		PointInTime            string `json:"pointInTime"`
		PreferredZone          string `json:"preferredZone"`
		PreferredSecondaryZone string `json:"preferredSecondaryZone"`
		PrivateNetwork         string `json:"privateNetwork"`
		AllocatedIPRange       string `json:"allocatedIpRange"`
	}
	if err := decode(r, &body); err != nil {
		return nil, err
	}
	switch {
	case body.Datasource == "":
		return nil, Errorf(http.StatusBadRequest, "Invalid request: pointInTimeRestoreContext.datasource is required.")
	case !datasourceRE.MatchString(body.Datasource):
		return nil, Errorf(http.StatusBadRequest, "Invalid request: pointInTimeRestoreContext.datasource %q is not a Backup and DR "+
			"datasource: the format is projects/{project}/locations/{region}/backupVaults/{backupvault}/dataSources/{datasource}.",
			body.Datasource)
	case body.TargetInstance == "":
		return nil, Errorf(http.StatusBadRequest, "Invalid request: pointInTimeRestoreContext.targetInstance is required.")
	case !instanceNameRE.MatchString(body.TargetInstance) || len(body.TargetInstance) > maxInstanceName:
		return nil, Errorf(http.StatusBadRequest, "Invalid request: instance name %q must be lowercase letters, digits and hyphens, "+
			"start with a letter, not end with a hyphen, and be at most %d characters in CloudBurrow.", body.TargetInstance, maxInstanceName)
	case body.PointInTime == "":
		return nil, Errorf(http.StatusBadRequest, "Invalid request: pointInTimeRestoreContext.pointInTime is required.")
	case body.PreferredZone != "" && strings.EqualFold(body.PreferredZone, body.PreferredSecondaryZone):
		return nil, Errorf(http.StatusBadRequest, "Invalid request: pointInTimeRestoreContext.preferredSecondaryZone cannot be the "+
			"same as preferredZone.")
	}
	if _, err := time.Parse(time.RFC3339Nano, body.PointInTime); err != nil {
		return nil, Errorf(http.StatusBadRequest, "Invalid request: pointInTimeRestoreContext.pointInTime %q is not an RFC 3339 time.",
			body.PointInTime)
	}
	bdr := s.backupDR()
	if bdr == nil {
		return nil, unimplemented("instances.pointInTimeRestore from "+body.Datasource, "the Backup and DR Service "+
			"(backupdr.googleapis.com) is not served by this instance, so no instance is managed by it; start it with "+
			"--services backupdr (docs/backupdr.md), or recover to a point in time with instances.clone and "+
			"cloneContext.pointInTime (docs/cloudsql.md)")
	}
	srcProject, instance, err := bdr.DataSourceInstance(body.Datasource)
	if err != nil {
		return nil, Errorf(http.StatusNotFound, "%s", err.Error())
	}
	e := s.engine(instance)
	if e == nil || (s.createdNamed(srcProject, instance) == nil && s.engineIsCreated(instance)) {
		return nil, Errorf(http.StatusNotFound, "The Cloud SQL instance %s the datasource %s protects no longer exists; restore one of "+
			"its backups with instances.restoreBackup and backupdrBackup.", instance, body.Datasource)
	}
	// The clone-to-a-time path (#1330): a new instance with the source's
	// settings, recovered to pointInTime from its bases and its log.
	if body.PrivateNetwork != "" {
		if err := s.checkPrivateNetwork(project, map[string]any{"ipConfiguration": map[string]any{"privateNetwork": body.PrivateNetwork}}); err != nil {
			return nil, err
		}
	}
	// The target is created in the parent project, which may be another
	// than the datasource's (#1524): "The parent resource where you
	// created this instance" (PointInTimeRestore's parent), and its
	// network is pointInTimeRestoreContext.privateNetwork, "the VPC
	// network from which the Cloud SQL instance is accessible for private
	// IP", with allocatedIpRange, preferredZone and preferredSecondaryZone.
	adjust := func(spec *Spec) error {
		return pitrTargetNetworking(spec, srcProject, body.PrivateNetwork, body.AllocatedIPRange, body.PreferredZone, body.PreferredSecondaryZone)
	}
	out, err := s.cloneInstanceWith(cloneRequest(body.TargetInstance, body.PointInTime), base, project, e, adjust)
	if op, ok := out.(map[string]any); ok && err == nil {
		if id, _ := op["name"].(string); id != "" {
			s.logRestore(id, "PITR", body.Datasource, project, body.TargetInstance, body.PointInTime)
		}
	}
	return out, err
}

// engineIsCreated is whether instance is a created instance (of any project).
func (s *Server) engineIsCreated(instance string) bool {
	s.emu.RLock()
	defer s.emu.RUnlock()
	return s.writes != nil && s.writes.byName[instance] != nil
}

// pitrTargetNetworking sets a pointInTimeRestore target's networking and
// zones (#1524), from the source's settings, spec, now the target's. A
// target in another project than the source's (srcProject) does not keep
// the source's private network, allocated range or Private Service
// Connect configuration, which name the source project's resources: it is
// reached by public IP unless privateNetwork, a network of its own
// project, is given.
func pitrTargetNetworking(spec *Spec, srcProject, privateNetwork, allocatedRange, zone, secondary string) error {
	settings := map[string]any{}
	for k, v := range spec.Settings {
		settings[k] = v
	}
	ic := map[string]any{}
	for k, v := range spec.ipConfig() {
		ic[k] = v
	}
	if spec.Project != srcProject {
		delete(ic, "privateNetwork")
		delete(ic, "allocatedIpRange")
		delete(ic, "pscConfig")
		spec.PrivateNetwork, spec.PrivateIP = "", ""
		if privateNetwork == "" {
			ic["ipv4Enabled"] = true
		}
	}
	if privateNetwork != "" {
		ic["privateNetwork"] = privateNetwork
		delete(ic, "allocatedIpRange")
	}
	if allocatedRange != "" {
		ic["allocatedIpRange"] = allocatedRange
	}
	settings["ipConfiguration"] = ic
	if zone != "" || secondary != "" {
		lp := map[string]any{}
		if old, ok := settings["locationPreference"].(map[string]any); ok {
			for k, v := range old {
				lp[k] = v
			}
		}
		if zone != "" {
			lp["zone"] = zone
		}
		if secondary != "" {
			lp["secondaryZone"] = secondary
		}
		settings["locationPreference"] = lp
	}
	spec.Settings = settings
	return nil
}
