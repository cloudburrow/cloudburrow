package backupdr

import (
	"net/http"
)

// serviceConfig.initialize (#1524): it creates the default backup vault
// and backup plan of a resource type and answers their names
// (InitializeServiceResponse.backupVaultName, backupPlanName), as the
// reference says (re-read 2026-12-01:
// https://docs.cloud.google.com/backup-disaster-recovery/docs/reference/rest/v1/projects.locations.serviceConfig/initialize):
// the name's location "must be the location of the BackupVault", and
// backupPlanLocation is "required for multi-region BackupVaults and is
// optional for regional BackupVaults", the plan otherwise in the name's
// location; cloudSqlInstanceInitializationConfig.edition is required for
// Cloud SQL ("Required only for Cloud SQL instances, ignored otherwise",
// gcloud backup-dr service-config init --cloudsql-edition);
// validateOnly "validates the request ... but does not actually run it".
//
// The default plans are Google's "Default backup plan" page's (re-read
// 2026-12-01:
// https://docs.cloud.google.com/backup-disaster-recovery/docs/cloud-console/compute/backup-plan-default):
// default-compute-instance-plan-REGION, default-filestore-plan-REGION,
// default-alloydb-plan-REGION, default-csql-instance-ep-plan-REGION and
// default-csql-instance-e-plan-REGION (Enterprise Plus and Enterprise),
// with -bv-MULTI_REGION after a Cloud SQL plan whose vault is a
// multi-region one; a daily backup "between 00:00 and 06:00 in the local
// timezone for the region"; retention 14 days, 8 for Cloud SQL and
// AlloyDB; the vault's minimum enforced retention one day, not locked;
// Compute Engine, Filestore and AlloyDB in a regional vault. One default
// plan per region: initializing again answers the vault and plan already
// made.
//
// UNVERIFIED (re-read 2026-12-01, neither page gives them): the default
// vault's name (default-backup-vault-LOCATION here), the rule's ID
// (default-daily-rule), each region's time zone (defaultTimeZones), that
// a second initialize answers the existing vault and plan, AlloyDB's
// retention (the page gives both 14 and 8 days; 8 here), that a
// multi-region vault is refused for the types the page puts in a
// regional one, and every refusal's wording. Google's page also says the
// default plan "cannot be modified after creation" and that users "can
// change the schedule in the backup plan": the plan is an ordinary one
// here, patched like any other.

// defaultPlanPrefixes are the default plans' name prefixes, by type.
var defaultPlanPrefixes = map[string]string{
	ComputeInstanceResourceType: "default-compute-instance-plan",
	FilestoreResourceType:       "default-filestore-plan",
	AlloyDBResourceType:         "default-alloydb-plan",
}

// defaultTimeZones are the local time zones of the served regions.
var defaultTimeZones = map[string]string{
	"us-central1": "America/Chicago", "us-east1": "America/New_York", "us-west1": "America/Los_Angeles",
	"europe-west1": "Europe/Brussels", "asia-east1": "Asia/Taipei",
}

const defaultRuleID = "default-daily-rule"

func (s *Server) initializeService(r *http.Request, project, location string) (any, error) {
	var body struct {
		ResourceType string `json:"resourceType"`
		RequestID    string `json:"requestId"`
		PlanLocation string `json:"backupPlanLocation"`
		ValidateOnly bool   `json:"validateOnly"`
		CloudSQL     *struct {
			Edition string `json:"edition"`
		} `json:"cloudSqlInstanceInitializationConfig"`
	}
	if err := decode(r, &body); err != nil {
		return nil, err
	}
	if err := checkRequestID(body.RequestID); err != nil {
		return nil, err
	}
	if body.ResourceType == "" {
		return nil, invalid("resourceType is required.")
	}
	if !isRegion(location) && !IsMultiRegion(location) {
		return nil, invalid("Location %q is not a Backup and DR location.", location)
	}
	multi := IsMultiRegion(location)
	planLoc := body.PlanLocation
	switch {
	case planLoc == "" && multi:
		return nil, invalid("backupPlanLocation is required when the backup vault's location, %s, is a multi-region.", location)
	case planLoc == "":
		planLoc = location
	case !isRegion(planLoc) || !vaultServes(location, planLoc):
		return nil, invalid("backupPlanLocation %q must be a region in the backup vault's location, %s.", planLoc, location)
	}
	retention := int64(14)
	var prefix string
	switch typ := body.ResourceType; {
	case typ == CloudSQLResourceType:
		ed := ""
		if body.CloudSQL != nil {
			ed = body.CloudSQL.Edition
		}
		switch ed {
		case "ENTERPRISE":
			prefix = "default-csql-instance-e-plan"
		case "ENTERPRISE_PLUS":
			prefix = "default-csql-instance-ep-plan"
		default:
			return nil, invalid("cloudSqlInstanceInitializationConfig.edition is required for %s: ENTERPRISE or ENTERPRISE_PLUS.", typ)
		}
		retention = 8
	case defaultPlanPrefixes[typ] != "":
		prefix = defaultPlanPrefixes[typ]
		if typ == AlloyDBResourceType {
			retention = 8
		}
		if multi {
			return nil, invalid("The default backup plan for %s keeps its backups in a regional backup vault, not in the multi-region %s.", typ, location)
		}
	case servedType(typ):
		return nil, invalid("Backup and DR has no default backup plan for %s: create a backup vault and a backup plan for it.", typ)
	default:
		return nil, unimplemented("a default backup plan for "+typ, workloadWhy(typ))
	}
	loc := "projects/" + project + "/locations/" + location
	vaultName := loc + "/backupVaults/default-backup-vault-" + location
	planID := prefix + "-" + planLoc
	if multi {
		planID += "-bv-" + location
	}
	planName := "projects/" + project + "/locations/" + planLoc + "/backupPlans/" + planID
	target := loc + "/serviceConfig"
	const respType = "google.cloud.backupdr.v1.InitializeServiceResponse"
	if body.ValidateOnly {
		return s.opDone(loc, "initialize", target, map[string]any{}, respType, nil), nil
	}
	s.mu.Lock()
	now := s.stamp()
	v := s.st.Vaults[vaultName]
	newVault := v == nil
	if newVault {
		v = &vault{Name: vaultName, CreateTime: now, UpdateTime: now, UID: newID(), MinRetention: "86400s",
			AccessRestriction: "WITHIN_ORGANIZATION", Inheritance: "INHERIT_VAULT_RETENTION"}
	}
	if p := s.st.Plans[planName]; p != nil {
		if p.ResourceType != body.ResourceType || p.Vault != vaultName {
			s.mu.Unlock()
			return nil, errorf(http.StatusConflict, "ALREADY_EXISTS", "Backup plan %s already exists and is not the default plan of %s in %s.",
				planName, body.ResourceType, vaultName)
		}
		s.mu.Unlock()
		return s.opDone(loc, "initialize", target, map[string]any{"backupVaultName": vaultName, "backupPlanName": planName}, respType, nil), nil
	}
	tz := defaultTimeZones[planLoc]
	if tz == "" {
		tz = "UTC"
	}
	rules := []rule{{RuleID: defaultRuleID, RetentionDays: retention, Schedule: map[string]any{
		"recurrenceType": "DAILY", "timeZone": tz,
		"backupWindow": map[string]any{"startHourOfDay": float64(0), "endHourOfDay": float64(6)}}}}
	if err := checkPlanRetention(rules, 0, 0, v, body.ResourceType); err != nil {
		s.mu.Unlock()
		return nil, err
	}
	if newVault {
		s.st.Vaults[vaultName] = v
	}
	p := &plan{Name: planName, Vault: vaultName, ResourceType: body.ResourceType, Rules: rules, CreateTime: now, UpdateTime: now}
	s.st.Plans[planName] = p
	s.addRevisionLocked(p)
	s.planJobLocked("CREATE_BACKUP_PLAN", planName, nil, p, nil, nil)
	err := s.saveLocked()
	s.mu.Unlock()
	if err != nil {
		return nil, err
	}
	return s.opDone(loc, "initialize", target, map[string]any{"backupVaultName": vaultName, "backupPlanName": planName}, respType, nil), nil
}
