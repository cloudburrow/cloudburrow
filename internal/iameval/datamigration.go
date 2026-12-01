package iameval

import (
	"fmt"
	"strings"
)

// DataMigration is Database Migration Service's table (#2252): the
// permission each method's REST reference names
// (https://docs.cloud.google.com/database-migration/docs/reference/rest/v1,
// read 2026-11-25), checked on the resource its request names: the
// parent for create and list, the location for fetchStaticIps. Connection
// profiles, migration jobs and private connections keep their own
// policies; getIamPolicy and setIamPolicy take the permission of the
// resource's collection. The permissions are spelled as Google's roles
// spell them (datamigration.connectionprofiles.get). Conversion
// workspaces (#2257) take datamigration.conversionworkspaces.* and
// importing mapping rules datamigration.mappingrules.import, from the
// permissions list (https://docs.cloud.google.com/iam/docs/roles-permissions/datamigration,
// read 2026-11-28); a mapping rule's create and delete take the
// workspace's update, its get and list the workspace's get, and
// describeDatabaseEntities, searchBackgroundJobs and
// describeConversionWorkspaceRevisions the workspace's get (UNVERIFIED:
// the reference pages name no permission for them; mappingrules has only
// getIamPolicy, setIamPolicy and import). Methods CloudBurrow answers
// UNIMPLEMENTED (generateSshScript, generateTcpProxyScript) are not
// checked. Google's wording of a denial
// is UNVERIFIED: its newer APIs' "Permission 'P' denied on resource 'R'
// (or it may not exist).".
// Docs re-read 2026-11-25, still unanswered: https://docs.cloud.google.com/database-migration/docs/access-control
var DataMigration = &Service{
	Name:              "datamigration.googleapis.com",
	PolicyCollections: []string{"connectionProfiles", "migrationJobs", "privateConnections", "conversionWorkspaces"},
	Types: map[string]string{"connectionProfiles": "datamigration.googleapis.com/ConnectionProfile",
		"conversionWorkspaces": "datamigration.googleapis.com/ConversionWorkspace",
		"migrationJobs":        "datamigration.googleapis.com/MigrationJob",
		"privateConnections":   "datamigration.googleapis.com/PrivateConnection"},
	Methods: func() map[string]Method {
		const p = "/google.cloud.clouddms.v1.DataMigrationService/"
		m := sm(map[string][2]string{
			"ListConnectionProfiles":  {"datamigration.connectionprofiles.list", "parent"},
			"GetConnectionProfile":    {"datamigration.connectionprofiles.get", "name"},
			"CreateConnectionProfile": {"datamigration.connectionprofiles.create", "parent"},
			"UpdateConnectionProfile": {"datamigration.connectionprofiles.update", "connection_profile.name"},
			"DeleteConnectionProfile": {"datamigration.connectionprofiles.delete", "name"},
			"ListMigrationJobs":       {"datamigration.migrationjobs.list", "parent"},
			"GetMigrationJob":         {"datamigration.migrationjobs.get", "name"},
			"CreateMigrationJob":      {"datamigration.migrationjobs.create", "parent"},
			"UpdateMigrationJob":      {"datamigration.migrationjobs.update", "migration_job.name"},
			"DeleteMigrationJob":      {"datamigration.migrationjobs.delete", "name"},
			"StartMigrationJob":       {"datamigration.migrationjobs.start", "name"},
			"StopMigrationJob":        {"datamigration.migrationjobs.stop", "name"},
			"ResumeMigrationJob":      {"datamigration.migrationjobs.resume", "name"},
			"PromoteMigrationJob":     {"datamigration.migrationjobs.promote", "name"},
			"VerifyMigrationJob":      {"datamigration.migrationjobs.verify", "name"},
			"RestartMigrationJob":     {"datamigration.migrationjobs.restart", "name"},
			"CreatePrivateConnection": {"datamigration.privateconnections.create", "parent"},
			"GetPrivateConnection":    {"datamigration.privateconnections.get", "name"},
			"ListPrivateConnections":  {"datamigration.privateconnections.list", "parent"},
			"DeletePrivateConnection": {"datamigration.privateconnections.delete", "name"},
			"FetchStaticIps":          {"datamigration.locations.fetchStaticIps", "name"},
			// The JSON API's methods clouddmspb has none for (#2257),
			// from their reference pages (read 2026-11-25).
			"DemoteDestination":        {"datamigration.migrationjobs.demoteDestination", "name"},
			"GenerateSshScript":        {"datamigration.migrationjobs.generateSshScript", "migration_job"},
			"FetchSourceObjects":       {"datamigration.migrationjobs.fetchSourceObjects", "name"},
			"GetMigrationJobObject":    {"datamigration.objects.get", "name"},
			"ListMigrationJobObjects":  {"datamigration.objects.list", "parent"},
			"LookupMigrationJobObject": {"datamigration.objects.list", "parent"},
			// Conversion workspaces and their mapping rules (#2257).
			"ListConversionWorkspaces":             {"datamigration.conversionworkspaces.list", "parent"},
			"GetConversionWorkspace":               {"datamigration.conversionworkspaces.get", "name"},
			"CreateConversionWorkspace":            {"datamigration.conversionworkspaces.create", "parent"},
			"UpdateConversionWorkspace":            {"datamigration.conversionworkspaces.update", "conversion_workspace.name"},
			"DeleteConversionWorkspace":            {"datamigration.conversionworkspaces.delete", "name"},
			"SeedConversionWorkspace":              {"datamigration.conversionworkspaces.seed", "name"},
			"ConvertConversionWorkspace":           {"datamigration.conversionworkspaces.convert", "name"},
			"ApplyConversionWorkspace":             {"datamigration.conversionworkspaces.apply", "name"},
			"CommitConversionWorkspace":            {"datamigration.conversionworkspaces.commit", "name"},
			"RollbackConversionWorkspace":          {"datamigration.conversionworkspaces.rollback", "name"},
			"DescribeDatabaseEntities":             {"datamigration.conversionworkspaces.get", "conversion_workspace"},
			"SearchBackgroundJobs":                 {"datamigration.conversionworkspaces.get", "conversion_workspace"},
			"DescribeConversionWorkspaceRevisions": {"datamigration.conversionworkspaces.get", "conversion_workspace"},
			"ImportMappingRules":                   {"datamigration.mappingrules.import", "parent"},
			"CreateMappingRule":                    {"datamigration.conversionworkspaces.update", "parent"},
			"DeleteMappingRule":                    {"datamigration.conversionworkspaces.update", "name"},
			"GetMappingRule":                       {"datamigration.conversionworkspaces.get", "name"},
			"ListMappingRules":                     {"datamigration.conversionworkspaces.get", "parent"},
		}, p)
		for prefix, rows := range map[string]map[string][2]string{
			"/google.cloud.location.Locations/": {
				"GetLocation":   {"datamigration.locations.get", "name"},
				"ListLocations": {"datamigration.locations.list", "name"},
			},
			"/google.longrunning.Operations/": {
				"GetOperation":    {"datamigration.operations.get", "name"},
				"ListOperations":  {"datamigration.operations.list", "name"},
				"DeleteOperation": {"datamigration.operations.delete", "name"},
				"CancelOperation": {"datamigration.operations.cancel", "name"},
			},
		} {
			for k, v := range sm(rows, prefix) {
				m[k] = v
			}
		}
		for _, verb := range []string{"GetIamPolicy", "SetIamPolicy"} {
			verb := verb
			perm := "getIamPolicy"
			if verb == "SetIamPolicy" {
				perm = "setIamPolicy"
			}
			m["/google.iam.v1.IAMPolicy/"+verb] = Method{Field: "resource", PermissionFor: func(resource string) string {
				return "datamigration." + dmsCollection(resource) + "." + perm
			}}
		}
		return m
	}(),
	Deny: func(permission, resource string) error {
		return grpcDenied(fmt.Sprintf("Permission '%s' denied on resource '%s' (or it may not exist).", permission, resource),
			permission, resource, true)
	},
}

// dmsCollection is a resource name's collection as the permissions spell
// it: connectionprofiles, migrationjobs, privateconnections,
// conversionworkspaces, and a mapping rule's mappingrules.
func dmsCollection(resource string) string {
	parts := strings.Split(resource, "/")
	if len(parts) >= 6 && len(parts)%2 == 0 {
		return strings.ToLower(parts[len(parts)-2])
	}
	return "migrationjobs"
}
