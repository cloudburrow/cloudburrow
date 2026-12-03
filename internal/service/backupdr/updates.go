package backupdr

// Updates (patch on vaults, plans, associations, data sources and
// backups), plan revisions, the fetch and reference views, operation
// cancel and delete (#1462), and the reasons the rest is refused.

import (
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// Why the methods that need something CloudBurrow does not run are
// refused, each naming what is missing.
const (
	// applianceWhy (re-read 2026-12-01): the reference marks initiateBackup,
	// finalizeBackup, abandonBackup and fetchAccessToken "Internal only",
	// and none of the six is in googleapis' public backupdr/v1 protos;
	// fetchAccessToken hands an appliance "the downscoped token" for a
	// readLocation and writeLocation whose storage protocol Google does not
	// document, and the appliance itself is a Google-built image deployed
	// only by the console's setup wizard or Google's Terraform module
	// ("Creating backup/recovery appliances using gcloud CLI is not
	// supported"), whose data path (iSCSI, NFS) is documented in fragments
	// only. No local appliance could speak it as Google's does.
	applianceWhy = "this is the Backup and DR backup/recovery appliance's internal protocol (the reference marks initiateBackup, " +
		"finalizeBackup, abandonBackup and fetchAccessToken \"Internal only\", and none of the six methods is in the public " +
		"backupdr/v1 protos): an appliance writes a backup's generations to a storage location with a downscoped token whose " +
		"protocol Google does not document, and the appliance is a Google-built image deployed only by Google's console wizard or " +
		"Terraform module, so CloudBurrow runs none; backup vaults and plans protect Cloud SQL, Compute Engine, AlloyDB and " +
		"Filestore without one (docs/backupdr.md)"
	hierarchyWhy = "fetching resource backup configs for a folder or an organization answers every project under it, " +
		"and this Backup and DR Service was started without Resource Manager's folders and organization (`up` " +
		"wires them in), so it cannot tell which projects are under one; fetch each project's with " +
		"projects.locations.resourceBackupConfigs.fetch (docs/backupdr.md)"
	inventoryWhy = "resource backup configs inventory every resource of a project (Compute Engine instances and " +
		"disks, Cloud Storage buckets, Cloud SQL instances) through Cloud Asset Inventory, which CloudBurrow does not " +
		"run; a Cloud SQL instance's protection is its backup plan association and data source (docs/backupdr.md)"
)

// --- revisions --------------------------------------------------------

func (p *plan) revisionID() string { return "v" + strconv.Itoa(p.Revision) }

func (p *plan) revisionName() string { return p.Name + "/revisions/" + p.revisionID() }

// planRevision is the current revision of the plan named name, with s.mu
// held; v0 for a plan that is gone.
func (s *Server) planRevision(name string) string {
	if p := s.st.Plans[name]; p != nil {
		return p.revisionID()
	}
	return "v0"
}

func (b *backup) revision() string {
	if b.Revision == "" {
		return "v0"
	}
	return b.Revision
}

func (b *backup) enforcedEnd() string {
	if b.EnforcedEnd == "" {
		return b.ExpireTime
	}
	return b.EnforcedEnd
}

// addRevisionLocked records the plan as it now is as its current
// revision, with s.mu held.
func (s *Server) addRevisionLocked(p *plan) {
	s.backfillRevisionsLocked(p)
	if n := len(p.Revisions); n > 0 && p.Revisions[n-1].ID == p.revisionID() {
		return
	}
	p.Revisions = append(p.Revisions, planRevision{ID: p.revisionID(), CreateTime: p.UpdateTime, Snapshot: s.planJSON(p)})
}

// backfillRevisionsLocked gives a plan recorded before revisions were
// kept its v0.
func (s *Server) backfillRevisionsLocked(p *plan) {
	if len(p.Revisions) == 0 && p.Revision == 0 {
		p.Revisions = []planRevision{{ID: "v0", CreateTime: p.CreateTime, Snapshot: s.planJSON(p)}}
	}
}

func (s *Server) revisionJSON(p *plan, r planRevision) map[string]any {
	state := "INACTIVE"
	if r.ID == p.revisionID() {
		state = "ACTIVE"
	}
	return map[string]any{"name": p.Name + "/revisions/" + r.ID, "revisionId": r.ID, "state": state,
		"createTime": r.CreateTime, "backupPlanSnapshot": r.Snapshot}
}

func (s *Server) listRevisions(planName string) (any, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	p := s.st.Plans[planName]
	if p == nil {
		return nil, notFound("Backup plan %s does not exist.", planName)
	}
	s.backfillRevisionsLocked(p)
	out := []any{}
	// Newest first, as Google lists them.
	for i := len(p.Revisions) - 1; i >= 0; i-- {
		out = append(out, s.revisionJSON(p, p.Revisions[i]))
	}
	return map[string]any{"backupPlanRevisions": out}, nil
}

func (s *Server) getRevision(planName, id string) (any, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	p := s.st.Plans[planName]
	if p == nil {
		return nil, notFound("Backup plan %s does not exist.", planName)
	}
	s.backfillRevisionsLocked(p)
	for _, r := range p.Revisions {
		if r.ID == id {
			return s.revisionJSON(p, r), nil
		}
	}
	return nil, notFound("Backup plan revision %s/revisions/%s does not exist.", planName, id)
}

// --- patch ------------------------------------------------------------

// updateMask is the request's updateMask as camelCase field names; it is
// required on every patch.
func updateMask(r *http.Request, allowed ...string) ([]string, error) {
	raw := param(r, "updateMask")
	if raw == "" {
		return nil, invalid("updateMask is required.")
	}
	ok := map[string]bool{}
	for _, a := range allowed {
		ok[a] = true
	}
	var out []string
	for _, f := range strings.Split(raw, ",") {
		f = camel(strings.TrimSpace(f))
		// labels.key masks the one label; it overwrites labels whole here.
		if top, _, found := strings.Cut(f, "."); found && top == "labels" {
			f = top
		}
		if !ok[f] {
			return nil, invalid("updateMask field %q cannot be updated; the fields that can are %s.", f, strings.Join(allowed, ", "))
		}
		out = append(out, f)
	}
	return out, nil
}

// camel turns backup_rules into backupRules.
func camel(s string) string {
	var b strings.Builder
	up := false
	for _, c := range s {
		switch {
		case c == '_':
			up = true
		case up:
			b.WriteString(strings.ToUpper(string(c)))
			up = false
		default:
			b.WriteRune(c)
		}
	}
	return b.String()
}

func (s *Server) patchVault(r *http.Request, name string) (any, error) {
	mask, err := updateMask(r, "description", "labels", "backupMinimumEnforcedRetentionDuration", "accessRestriction", "effectiveTime",
		"backupRetentionInheritance")
	if err != nil {
		return nil, err
	}
	var body struct {
		Description       string            `json:"description"`
		Labels            map[string]string `json:"labels"`
		MinRetention      string            `json:"backupMinimumEnforcedRetentionDuration"`
		AccessRestriction string            `json:"accessRestriction"`
		EffectiveTime     string            `json:"effectiveTime"`
		Inheritance       string            `json:"backupRetentionInheritance"`
	}
	if err := decode(r, &body); err != nil {
		return nil, err
	}
	loc := name[:strings.Index(name, "/backupVaults/")]
	s.mu.Lock()
	defer s.mu.Unlock()
	v := s.st.Vaults[name]
	if v == nil {
		return nil, notFound("Backup vault %s does not exist.", name)
	}
	next := *v
	for _, f := range mask {
		switch f {
		case "description":
			next.Description = body.Description
		case "labels":
			next.Labels = body.Labels
		case "backupMinimumEnforcedRetentionDuration":
			if err := checkMinRetention(body.MinRetention); err != nil {
				return nil, err
			}
			// A locked retention can only be increased (#1921).
			if s.locked(v) {
				was, _ := parseDuration(v.MinRetention)
				if d, _ := parseDuration(body.MinRetention); d < was {
					return nil, precondition("Backup vault %s's minimum enforced retention is locked since %s: it can be increased, "+
						"not reduced below %s.", name, v.EffectiveTime, v.MinRetention)
				}
			}
			next.MinRetention = body.MinRetention
		case "accessRestriction":
			switch body.AccessRestriction {
			case "WITHIN_PROJECT", "WITHIN_ORGANIZATION", "UNRESTRICTED", "WITHIN_ORG_BUT_UNRESTRICTED_FOR_BA":
			default:
				return nil, invalid("backupVault.accessRestriction %q is not one of WITHIN_PROJECT, WITHIN_ORGANIZATION, UNRESTRICTED.", body.AccessRestriction)
			}
			next.AccessRestriction = body.AccessRestriction
		case "effectiveTime":
			// The retention lock's date (#1921). Before it, the lock can
			// be moved or removed (an empty effectiveTime, or the zero
			// time 0001-01-01T00:00:00Z that `gcloud backup-dr
			// backup-vaults update --unlock-backup-min-enforced-retention`
			// sends); from it on, it cannot.
			if t, err := time.Parse(time.RFC3339Nano, body.EffectiveTime); err == nil && t.Year() <= 1 {
				body.EffectiveTime = ""
			}
			if s.locked(v) {
				if body.EffectiveTime == "" {
					return nil, precondition("Backup vault %s's retention lock took effect on %s and cannot be removed.", name, v.EffectiveTime)
				}
				if t, err := time.Parse(time.RFC3339Nano, body.EffectiveTime); err != nil || !t.Equal(mustTime(v.EffectiveTime)) {
					return nil, precondition("Backup vault %s's retention lock took effect on %s and cannot be changed.", name, v.EffectiveTime)
				}
				continue
			}
			if body.EffectiveTime == "" {
				next.EffectiveTime = ""
				continue
			}
			t, err := s.checkLockTime(body.EffectiveTime)
			if err != nil {
				return nil, err
			}
			next.EffectiveTime = t
		case "backupRetentionInheritance":
			// Set at creation; "Once set, it cannot be changed."
			if body.Inheritance != v.Inheritance && !(v.Inheritance == "" && body.Inheritance == "INHERIT_VAULT_RETENTION") {
				return nil, invalid("backupVault.backupRetentionInheritance cannot be changed after the backup vault is created.")
			}
		}
	}
	if param(r, "validateOnly") == "true" {
		return s.opDoneLocked(loc, "update", name, s.vaultJSON(&next), "google.cloud.backupdr.v1.BackupVault", nil), nil
	}
	next.UpdateTime = s.stamp()
	*v = next
	if err := s.saveLocked(); err != nil {
		return nil, err
	}
	return s.opDoneLocked(loc, "update", name, s.vaultJSON(v), "google.cloud.backupdr.v1.BackupVault", nil), nil
}

func (s *Server) patchPlan(r *http.Request, name string) (any, error) {
	mask, err := updateMask(r, "description", "labels", "backupRules", "logRetentionDays", "maxCustomOnDemandRetentionDays")
	if err != nil {
		return nil, err
	}
	var body struct {
		Description      string            `json:"description"`
		Labels           map[string]string `json:"labels"`
		Rules            []rule            `json:"backupRules"`
		LogRetentionDays json.RawMessage   `json:"logRetentionDays"`
		MaxOnDemandDays  int64             `json:"maxCustomOnDemandRetentionDays"`
	}
	if err := decode(r, &body); err != nil {
		return nil, err
	}
	loc := name[:strings.Index(name, "/backupPlans/")]
	s.mu.Lock()
	defer s.mu.Unlock()
	p := s.st.Plans[name]
	if p == nil {
		return nil, notFound("Backup plan %s does not exist.", name)
	}
	s.backfillRevisionsLocked(p)
	next := *p
	for _, f := range mask {
		switch f {
		case "description":
			next.Description = body.Description
		case "labels":
			next.Labels = body.Labels
		case "backupRules":
			next.Rules = body.Rules
		case "maxCustomOnDemandRetentionDays":
			next.MaxOnDemandDays = body.MaxOnDemandDays
		case "logRetentionDays":
			n, err := parseLogDays(body.LogRetentionDays)
			if err != nil {
				return nil, err
			}
			if n > 0 && !logRetentionType(p.ResourceType) {
				return nil, invalid("backupPlan.logRetentionDays applies to Cloud SQL and AlloyDB plans only, not %s.", p.ResourceType)
			}
			next.LogRetentionDays = n
		}
	}
	if v := s.st.Vaults[p.Vault]; v != nil {
		if err := checkPlanRetention(next.Rules, next.LogRetentionDays, next.MaxOnDemandDays, v, next.ResourceType); err != nil {
			return nil, err
		}
	}
	prev := *p
	next.Revision++
	next.UpdateTime = s.stamp()
	*p = next
	s.addRevisionLocked(p)
	s.planJobLocked("UPDATE_BACKUP_PLAN", name, &prev, p, nil, nil)
	if prev.LogRetentionDays != p.LogRetentionDays {
		s.reprotectLocked(name)
	}
	if err := s.saveLocked(); err != nil {
		return nil, err
	}
	return s.opDoneLocked(loc, "update", name, s.planJSON(p), "google.cloud.backupdr.v1.BackupPlan", nil), nil
}

// patchAssociation moves an association to another plan (backupPlan is
// the one field Google lets a patch change). A plan in another vault
// gives the instance a data source there, as a new association would.
func (s *Server) patchAssociation(r *http.Request, name string) (any, error) {
	if _, err := updateMask(r, "backupPlan"); err != nil {
		return nil, err
	}
	var body struct {
		Plan string `json:"backupPlan"`
	}
	if err := decode(r, &body); err != nil {
		return nil, err
	}
	loc := name[:strings.Index(name, "/backupPlanAssociations/")]
	s.mu.Lock()
	defer s.mu.Unlock()
	a := s.st.Associations[name]
	if a == nil {
		return nil, notFound("Backup plan association %s does not exist.", name)
	}
	p := s.st.Plans[body.Plan]
	switch {
	case body.Plan == "":
		return nil, invalid("backupPlanAssociation.backupPlan is required.")
	case p == nil:
		return nil, invalid("backupPlanAssociation.backupPlan %s does not exist.", body.Plan)
	case p.ResourceType != a.ResourceType:
		return nil, invalid("Backup plan %s protects %s, not %s.", p.Name, p.ResourceType, a.ResourceType)
	case isWorkload(a.ResourceType) && s.st.Plans[a.Plan] != nil && s.st.Plans[a.Plan].Vault != p.Vault:
		// "The new plan must use the same backup vault and be in the same
		// region" (the AlloyDB and Filestore backup guides).
		return nil, invalid("Backup plan %s uses backup vault %s: the new backup plan of %s must use the same backup vault, %s.",
			p.Name, p.Vault, a.Resource, s.st.Plans[a.Plan].Vault)
	}
	now := s.stamp()
	if old := s.st.DataSources[a.DataSource]; old == nil || !strings.HasPrefix(old.Name, p.Vault+"/") {
		project, instance, _ := sqlResource(a.Resource)
		kind, zone := "", ""
		if old != nil {
			project, instance, kind, zone = old.Project, old.Instance, old.Kind, old.Zone
		}
		var ds *dataSource
		for _, d := range s.st.DataSources {
			if d.Kind == kind && d.Zone == zone && d.Project == project && d.Instance == instance && strings.HasPrefix(d.Name, p.Vault+"/") {
				ds = d
			}
		}
		if ds == nil {
			ds = &dataSource{Name: p.Vault + "/dataSources/ds-" + newID()[:20], Project: project, Instance: instance, CreateTime: now,
				Kind: kind, Zone: zone}
			if old != nil {
				ds.Info, ds.Props = old.Info, old.Props
			}
			s.st.DataSources[ds.Name] = ds
		}
		if old != nil {
			old.Association, old.UpdateTime = "", now
		}
		ds.Association, ds.UpdateTime = name, now
		a.DataSource = ds.Name
	}
	s.planJobLocked("UPDATE_BACKUP_PLAN_ASSOCIATION", name, s.st.Plans[a.Plan], p, a, nil)
	a.Plan, a.UpdateTime = p.Name, now
	// The new plan's rules start over.
	a.LastBackup = map[string]lastBackup{}
	if isWorkload(a.ResourceType) {
		s.reprotectLocked(p.Name)
	}
	if err := s.saveLocked(); err != nil {
		return nil, err
	}
	return s.opDoneLocked(loc, "update", name, s.associationJSON(a), "google.cloud.backupdr.v1.BackupPlanAssociation", nil), nil
}

func (s *Server) patchDataSource(r *http.Request, name string) (any, error) {
	mask, err := updateMask(r, "labels")
	if err != nil {
		return nil, err
	}
	if err := checkRequestID(param(r, "requestId")); err != nil {
		return nil, err
	}
	var body struct {
		Labels map[string]string `json:"labels"`
	}
	if err := decode(r, &body); err != nil {
		return nil, err
	}
	loc := name[:strings.Index(name, "/backupVaults/")]
	s.mu.Lock()
	defer s.mu.Unlock()
	d := s.st.DataSources[name]
	now := s.stamp()
	if d == nil {
		if param(r, "allowMissing") != "true" {
			return nil, notFound("Data source %s does not exist.", name)
		}
		// allowMissing: "Enable upsert" (#2413). The data source is made
		// in its vault, which must exist, with the mask's fields from the
		// body. Nothing protects it, as only a backup plan association
		// (or the appliance) points one at a resource: its configState is
		// PASSIVE, "no longer protected (but may have backups under it)",
		// and it names no resource (dataSourceGcpResource's
		// gcpResourcename is output only).
		vault := name[:strings.Index(name, "/dataSources/")]
		if s.st.Vaults[vault] == nil {
			return nil, notFound("Backup vault %s does not exist.", vault)
		}
		if err := checkID("data source ID", lastSeg(name)); err != nil {
			return nil, err
		}
		d = &dataSource{Name: name, CreateTime: now, Upserted: true}
		s.st.DataSources[name] = d
	}
	for range mask {
		d.Labels = body.Labels
	}
	d.UpdateTime = now
	if err := s.saveLocked(); err != nil {
		return nil, err
	}
	return s.opDoneLocked(loc, "update", name, s.dataSourceJSON(d), "google.cloud.backupdr.v1.DataSource", nil), nil
}

// patchBackup changes a backup's expiry and enforced retention: the
// enforced retention can be extended, never shortened, and the backup
// cannot expire before it ends.
func (s *Server) patchBackup(r *http.Request, name string) (any, error) {
	mask, err := updateMask(r, "expireTime", "enforcedRetentionEndTime", "labels", "description")
	if err != nil {
		return nil, err
	}
	var body struct {
		ExpireTime  string            `json:"expireTime"`
		EnforcedEnd string            `json:"enforcedRetentionEndTime"`
		Labels      map[string]string `json:"labels"`
		Description string            `json:"description"`
	}
	if err := decode(r, &body); err != nil {
		return nil, err
	}
	loc := name[:strings.Index(name, "/backupVaults/")]
	s.mu.Lock()
	defer s.mu.Unlock()
	b := s.st.Backups[name]
	if b == nil {
		return nil, notFound("Backup %s does not exist.", name)
	}
	next := *b
	enforced, expire := b.enforcedEnd(), b.ExpireTime
	for _, f := range mask {
		switch f {
		case "expireTime":
			expire = body.ExpireTime
		case "enforcedRetentionEndTime":
			enforced = body.EnforcedEnd
		case "labels":
			next.Labels = body.Labels
		case "description":
			next.Description = body.Description
		}
	}
	te, err1 := time.Parse(time.RFC3339Nano, expire)
	tf, err2 := time.Parse(time.RFC3339Nano, enforced)
	old, _ := time.Parse(time.RFC3339Nano, b.enforcedEnd())
	switch {
	case err1 != nil:
		return nil, invalid("backup.expireTime %q is not an RFC 3339 time.", expire)
	case err2 != nil:
		return nil, invalid("backup.enforcedRetentionEndTime %q is not an RFC 3339 time.", enforced)
	case tf.Before(old):
		return nil, invalid("backup.enforcedRetentionEndTime %s is before the current one, %s: enforced retention can be extended, not reduced.", enforced, b.enforcedEnd())
	case te.Before(tf):
		return nil, invalid("backup.expireTime %s is before its enforcedRetentionEndTime %s.", expire, enforced)
	}
	next.ExpireTime = te.UTC().Format(time.RFC3339Nano)
	next.EnforcedEnd = tf.UTC().Format(time.RFC3339Nano)
	if next.EnforcedEnd == next.ExpireTime {
		next.EnforcedEnd = ""
	}
	next.UpdateTime = s.stamp()
	*b = next
	if err := s.saveLocked(); err != nil {
		return nil, err
	}
	return s.opDoneLocked(loc, "update", name, s.backupJSON(b), "google.cloud.backupdr.v1.Backup", nil), nil
}

// opDoneLocked is opDone with s.mu held.
func (s *Server) opDoneLocked(loc, verb, target string, resp map[string]any, typ string, err error) map[string]any {
	name, op := s.newOp(loc, verb, target)
	s.finishOp(op, resp, typ, err)
	s.ops[name] = op
	return copyMap(op)
}

// --- fetch views ------------------------------------------------------

func resourceType(r *http.Request) (string, error) {
	t := param(r, "resourceType")
	if t == "" {
		return "", invalid("resourceType is required.")
	}
	return t, nil
}

func (s *Server) fetchAssociations(r *http.Request, loc string) (any, error) {
	typ, err := resourceType(r)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	out := []any{}
	for _, n := range sortedKeys(s.st.Associations) {
		if a := s.st.Associations[n]; under(n, loc, "/backupPlanAssociations/") && a.ResourceType == typ {
			out = append(out, s.associationJSON(a))
		}
	}
	return map[string]any{"backupPlanAssociations": out}, nil
}

func (s *Server) fetchBackups(r *http.Request, dsName string) (any, error) {
	typ, err := resourceType(r)
	if err != nil {
		return nil, err
	}
	all, err := s.listBackups(dsName)
	if err != nil {
		return nil, err
	}
	out := []any{}
	for _, b := range all.(map[string]any)["backups"].([]any) {
		if g, _ := b.(map[string]any)["gcpResource"].(map[string]any); g["type"] == typ {
			out = append(out, b)
		}
	}
	return map[string]any{"backups": out}, nil
}

// A data source reference is a project's location-level view of a data
// source, named by the data source's ID.
func (s *Server) referenceJSON(loc string, d *dataSource) map[string]any {
	ds := s.dataSourceJSON(d)
	cfg, _ := ds["backupConfigInfo"].(map[string]any)
	info := map[string]any{"lastBackupState": cfg["lastBackupState"]}
	if t, ok := cfg["lastSuccessfulBackupConsistencyTime"]; ok {
		info["lastSuccessfulBackupConsistencyTime"] = t
	}
	res := "projects/" + d.Project + "/instances/" + d.Instance
	gcp := map[string]any{"gcpResourcename": "//sqladmin.googleapis.com/" + res,
		"location": d.Info.Region, "type": CloudSQLResourceType, "cloudSqlInstanceProperties": map[string]any{
			"name": res, "databaseInstalledVersion": d.Info.DatabaseVersion, "instanceCreateTime": d.Info.CreateTime,
			"instanceTier": d.Info.Tier}}
	if d.Kind != "" {
		g := d.gcpResource()
		gcp = map[string]any{"gcpResourcename": g["gcpResourcename"], "location": g["location"], "type": g["type"]}
		switch d.Kind {
		case AlloyDBResourceType:
			gcp["alloyDbClusterProperties"] = map[string]any{"name": d.Instance}
		case FilestoreResourceType:
			gcp["filestoreInstanceProperties"] = map[string]any{"name": d.Instance, "instanceCreateTime": str(d.Props, "instanceCreateTime")}
		}
	}
	return map[string]any{"name": loc + "/dataSourceReferences/" + d.Name[strings.LastIndex(d.Name, "/")+1:],
		"dataSource": d.Name, "createTime": d.CreateTime, "dataSourceBackupConfigState": ds["configState"],
		"dataSourceBackupCount": ds["backupCount"], "dataSourceBackupConfigInfo": info, "totalStoredBytes": "0",
		"dataSourceGcpResourceInfo": gcp}
}

// referencesLocked are the location's data source references, by name.
func (s *Server) referencesLocked(loc string) []map[string]any {
	var out []map[string]any
	for _, n := range sortedKeys(s.st.DataSources) {
		vaultName := n[:strings.Index(n, "/dataSources/")]
		if match(loc, vaultName[:strings.Index(vaultName, "/backupVaults/")]) {
			vloc := vaultName[:strings.Index(vaultName, "/backupVaults/")]
			out = append(out, s.referenceJSON(vloc, s.st.DataSources[n]))
		}
	}
	return out
}

func (s *Server) listReferences(loc string) any {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := []any{}
	for _, r := range s.referencesLocked(loc) {
		out = append(out, r)
	}
	return map[string]any{"dataSourceReferences": out}
}

func (s *Server) getReference(name string) (any, error) {
	loc := name[:strings.Index(name, "/dataSourceReferences/")]
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, r := range s.referencesLocked(loc) {
		if r["name"] == name {
			return r, nil
		}
	}
	return nil, notFound("Data source reference %s does not exist.", name)
}

func (s *Server) fetchReferences(r *http.Request, loc string) (any, error) {
	typ, err := resourceType(r)
	if err != nil {
		return nil, err
	}
	out := []any{}
	for _, ref := range s.listReferences(loc).(map[string]any)["dataSourceReferences"].([]any) {
		if g, _ := ref.(map[string]any)["dataSourceGcpResourceInfo"].(map[string]any); g["type"] == typ {
			out = append(out, ref)
		}
	}
	return map[string]any{"dataSourceReferences": out}, nil
}

// testVaultPermissions answers every requested permission, as every
// CloudBurrow service does: nothing is enforced, so nothing is denied
// (internal/iampolicy).
func (s *Server) testVaultPermissions(r *http.Request, name string) (any, error) {
	var body struct {
		Permissions []string `json:"permissions"`
	}
	if err := decode(r, &body); err != nil {
		return nil, err
	}
	s.mu.Lock()
	v := s.st.Vaults[name]
	s.mu.Unlock()
	if v == nil {
		return nil, notFound("Backup vault %s does not exist.", name)
	}
	out := map[string]any{}
	if len(body.Permissions) > 0 {
		out["permissions"] = body.Permissions
	}
	return out, nil
}

// --- operations -------------------------------------------------------

// cancelOperation asks for an operation's cancellation: a running one is
// marked requestedCancellation and runs to its end, since a backup the
// Cloud SQL Admin API is taking cannot be stopped; a finished one is left
// as it is. Both answer google.protobuf.Empty, as google.longrunning's
// best-effort cancel does.
func (s *Server) cancelOperation(name string) (any, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	op, ok := s.ops[name]
	if !ok {
		return nil, notFound("Operation %s does not exist.", name)
	}
	if op["done"] != true {
		op["metadata"].(map[string]any)["requestedCancellation"] = true
	}
	return map[string]any{}, nil
}

// deleteOperation forgets an operation; its work is not affected.
func (s *Server) deleteOperation(name string) (any, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.ops[name]; !ok {
		return nil, notFound("Operation %s does not exist.", name)
	}
	delete(s.ops, name)
	return map[string]any{}, nil
}

func mustTime(v string) time.Time {
	t, _ := time.Parse(time.RFC3339Nano, v)
	return t
}
