package sqladmin

// Maintenance versions and self-service maintenance (#2416).
//
// maintenanceVersion is "the current software version on the instance",
// availableMaintenanceVersions "all maintenance versions applicable on the
// instance" (the sqladmin v1 reference, google.golang.org/api v0.314.0's
// discovery document). Google's self-service-maintenance pages (postgres,
// mysql, sqlserver, read 2026-12-03) document:
//
//   - `gcloud sql instances describe` shows the installed version "next to
//     the maintenanceVersion attribute" and the target "next to the
//     availableMaintenanceVersions attribute";
//   - `gcloud sql instances patch --maintenance-version`, or PATCH with
//     {"maintenanceVersion": ...}, performs the update;
//   - on a primary, "Cloud SQL automatically applies the maintenance update
//     to all its read replicas" and "As the final step, the maintenance
//     update is applied to the primary instance"; a read replica can be
//     updated on its own;
//   - "You can't update to a version earlier than the current maintenance
//     version";
//   - "Can't apply maintenance update to a stopped instance";
//   - "You can't use self-service maintenance to upgrade the database major
//     version of an instance", and on MySQL nor "the database minor
//     version".
//
// An instance's releases are components.CloudSQLMaintenanceReleases: each
// a digest-pinned image. The update restarts the instance's servers (a
// REGIONAL instance's standby too, a read pool's every node) on the
// target's image, keeping their data, in an operation of type
// SELF_SERVICE_MAINTENANCE, "initiated as a self-service request by using
// SSM" (the Operation enum). UNVERIFIED (re-read 2026-12-03, the pages
// above): the self-service page's sample response shows operationType
// UPDATE, the enum SELF_SERVICE_MAINTENANCE, which is answered here; the
// HTTP status (400) and the wording around each documented refusal; and
// the refusal of a version the instance has not, which Google does not
// document. A maintenance event (maintenance.go), Google's own update,
// moves the instance to its newest release.

import (
	"net/http"
	"strings"

	"github.com/cloudburrow/cloudburrow/internal/components"
)

// maintenanceVersion is the instance's maintenance version: the release
// it was given, or its version's newest when it has none of its version
// (an instance kept from before #2416, or a stale one).
func (s Spec) maintenanceVersion() string {
	if components.CloudSQLMaintenanceImage(s.DatabaseVersion, s.MaintenanceVersion) != "" {
		return s.MaintenanceVersion
	}
	return components.CloudSQLLatestMaintenance(s.DatabaseVersion)
}

// releaseIndex is mv's place among version's releases, -1 for none.
func releaseIndex(version, mv string) int {
	for i, r := range components.CloudSQLMaintenanceReleases[version] {
		if r.MaintenanceVersion == mv {
			return i
		}
	}
	return -1
}

// availableMaintenance are the maintenance versions newer than spec's.
func availableMaintenance(spec Spec) []string {
	rs := components.CloudSQLMaintenanceReleases[spec.DatabaseVersion]
	var out []string
	for _, r := range rs[releaseIndex(spec.DatabaseVersion, spec.maintenanceVersion())+1:] {
		out = append(out, r.MaintenanceVersion)
	}
	return out
}

// maintenanceVersionJSON sets in's maintenanceVersion and
// availableMaintenanceVersions, for a version that has releases.
func maintenanceVersionJSON(in map[string]any, spec Spec) {
	mv := spec.maintenanceVersion()
	if mv == "" {
		return
	}
	in["maintenanceVersion"] = mv
	if av := availableMaintenance(spec); len(av) > 0 {
		list := make([]any, len(av))
		for i, v := range av {
			list[i] = v
		}
		in["availableMaintenanceVersions"] = list
	}
}

// upMaintenanceVersion is the maintenance version of a server `up` runs,
// whose installed version is installed: the release of its version with
// that minor version, "" for none.
func upMaintenanceVersion(version, installed string) string {
	rs := components.CloudSQLMaintenanceReleases[version]
	for i := len(rs) - 1; i >= 0; i-- {
		if components.CloudSQLMaintenanceMinor(rs[i].MaintenanceVersion) == installed {
			return rs[i].MaintenanceVersion
		}
	}
	return ""
}

// releaseDate is mv's release, the part after its minor version.
func releaseDate(mv string) string {
	_, r, _ := strings.Cut(mv, ".R")
	return r
}

// checkMaintenanceTarget checks a self-service maintenance update of spec
// to target.
func checkMaintenanceTarget(spec Spec, target string) error {
	cur := spec.maintenanceVersion()
	if cur == "" {
		return unimplemented("maintenanceVersion "+target, "CloudBurrow runs no maintenance versions of "+spec.DatabaseVersion+
			"")
	}
	if spec.Stopped() {
		return Errorf(http.StatusBadRequest, "Invalid request: Can't apply maintenance update to a stopped instance. "+
			"Start the instance before you perform the self-service maintenance update.")
	}
	minor := components.CloudSQLMaintenanceMinor(target)
	if !strings.HasPrefix(minor, spec.DatabaseVersion+"_") || !strings.Contains(target, ".R") {
		return Errorf(http.StatusBadRequest, "Invalid request: maintenance version %s is not one of %s: "+
			"you can't use self-service maintenance to upgrade the database major version of an instance.", target, spec.DatabaseVersion)
	}
	ti, ci := releaseIndex(spec.DatabaseVersion, target), releaseIndex(spec.DatabaseVersion, cur)
	if (ti >= 0 && ti < ci) || (ti < 0 && releaseDate(target) < releaseDate(cur)) {
		return Errorf(http.StatusBadRequest, "Invalid request: maintenance version %s is earlier than the instance's, %s: "+
			"you can't update to a version earlier than the current maintenance version.", target, cur)
	}
	if spec.MySQL() && minor != components.CloudSQLMaintenanceMinor(cur) {
		return Errorf(http.StatusBadRequest, "Invalid request: maintenance version %s is of another minor version than the instance's, %s: "+
			"you can't use self-service maintenance to upgrade the database minor version of an instance.", target, cur)
	}
	if ti < 0 {
		av := availableMaintenance(spec)
		why := "it has no newer maintenance version"
		if len(av) > 0 {
			why = "its available maintenance versions are " + strings.Join(av, ", ")
		}
		return Errorf(http.StatusBadRequest, "Invalid request: maintenance version %s is not available for this instance; %s.", target, why)
	}
	return nil
}

// selfServiceMaintenance is instances.patch with a new maintenanceVersion,
// target: the instance's read replicas, then the instance, restarted on
// target's image. b's other settings are applied with it.
func (s *Server) selfServiceMaintenance(base, project, name string, c *created, b instanceBody, target string, replace bool) (any, error) {
	s.emu.Lock()
	if c.state != "RUNNABLE" && c.state != "FAILED" {
		st := c.state
		s.emu.Unlock()
		return nil, Errorf(http.StatusConflict, "Operation failed because another operation was already in progress (the instance is %s).", st)
	}
	if c.scaling || c.repairing {
		s.emu.Unlock()
		return nil, busyErr()
	}
	if err := checkMaintenanceTarget(c.spec, target); err != nil {
		s.emu.Unlock()
		return nil, err
	}
	var replicas []string
	if c.spec.MasterInstanceName == "" {
		for _, rn := range s.replicaNamesLocked(project, name) {
			rc := s.writes.byName[rn]
			if rc == nil || rc.spec.Stopped() || releaseIndex(rc.spec.DatabaseVersion, target) < 0 {
				continue
			}
			if releaseIndex(rc.spec.DatabaseVersion, rc.spec.maintenanceVersion()) >= releaseIndex(rc.spec.DatabaseVersion, target) {
				// Already on it, or a newer one, updated on its own.
				continue
			}
			if rc.state != "RUNNABLE" || rc.scaling || rc.repairing {
				s.emu.Unlock()
				return nil, Errorf(http.StatusConflict, "Operation failed because another operation was already in progress (read replica %s is %s).", rn, rc.state)
			}
			replicas = append(replicas, rn)
		}
	}
	next := c.spec
	b.apply(&next, replace)
	next.MaintenanceVersion = target
	next.SettingsVersion++
	c.spec = next
	c.state = "MAINTENANCE"
	for _, rn := range replicas {
		rc := s.writes.byName[rn]
		rs := rc.spec
		rs.MaintenanceVersion = target
		rc.spec = rs
		rc.state = "MAINTENANCE"
	}
	err := s.saveLocked()
	s.emu.Unlock()
	if err != nil {
		return nil, err
	}
	op := s.pending(base, project, name, "SELF_SERVICE_MAINTENANCE")
	opID := op["name"].(string)
	s.goOperation(opID, func() {
		for _, rn := range replicas {
			s.bringUp(rn, "")
		}
		s.bringUp(name, opID)
	})
	return op, nil
}

// engineMaintenanceVersion is e's maintenance version: a created
// instance's own, else the newest of its version, which the servers `up`
// runs are (their images are each version's newest release).
func (s *Server) engineMaintenanceVersion(e Engine) string {
	if s.writes != nil {
		s.emu.RLock()
		c := s.writes.byName[e.Instance()]
		var spec Spec
		if c != nil {
			spec = c.spec
		}
		s.emu.RUnlock()
		if c != nil {
			return spec.maintenanceVersion()
		}
	}
	return components.CloudSQLLatestMaintenance(e.DatabaseVersion())
}

// restoreMaintenanceRefusal is restoreBackup's refusal of a target whose
// maintenance version is older than the backup's source's (#2432): the
// sqladmin v1 reference's ignoreMaintenanceVersion, "If true, the restore
// operation proceeds even if the target instance's maintenance version is
// older than the source instance's maintenance version" (read
// 2026-12-03). The source's is the one it ran when the backup was taken.
// Only releases of one databaseVersion are compared.
// UNVERIFIED (re-read 2026-12-03, the reference above and the restoring-backups pages, none
// given): the status and wording, whether a backup of another
// databaseVersion is compared by its release date, and whether the
// source's version is read at the backup or at the restore.
func (s *Server) restoreMaintenanceRefusal(run BackupRun, e Engine) error {
	if run.MaintenanceVersion == "" || run.DatabaseVersion != e.DatabaseVersion() {
		return nil
	}
	target := s.engineMaintenanceVersion(e)
	ti, si := releaseIndex(run.DatabaseVersion, target), releaseIndex(run.DatabaseVersion, run.MaintenanceVersion)
	if ti < 0 || si < 0 || ti >= si {
		return nil
	}
	return Errorf(http.StatusBadRequest, "Invalid request: the target instance's maintenance version, %s, is older than the source "+
		"instance's, %s. Update the target instance's maintenance version first, or set ignoreMaintenanceVersion to restore anyway.",
		target, run.MaintenanceVersion)
}

// eventTarget is the release a maintenance event moves spec's instance
// to (#2432): its version's newest, "The latest maintenance version is
// applied in the next scheduled maintenance update" (postgres/maintenance,
// read 2026-12-03). A MySQL instance keeps its minor version, as its
// self-service maintenance does. "" for a version with no releases (SQL
// Server's), whose event only restarts the instance.
func eventTarget(spec Spec) string {
	cur := spec.maintenanceVersion()
	if cur == "" {
		return ""
	}
	rs := components.CloudSQLMaintenanceReleases[spec.DatabaseVersion]
	for i := len(rs) - 1; i >= 0; i-- {
		mv := rs[i].MaintenanceVersion
		if !spec.MySQL() || components.CloudSQLMaintenanceMinor(mv) == components.CloudSQLMaintenanceMinor(cur) {
			if releaseIndex(spec.DatabaseVersion, mv) < releaseIndex(spec.DatabaseVersion, cur) {
				return cur
			}
			return mv
		}
	}
	return cur
}
