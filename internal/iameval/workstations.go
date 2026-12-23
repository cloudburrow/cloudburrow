package iameval

import (
	"fmt"
	"strings"
)

// Workstations is Cloud Workstations' table (#3374): the permission each
// method's REST reference names
// (https://docs.cloud.google.com/workstations/docs/reference/rest/v1,
// read 2026-12-23; start and stop take workstations.workstations.start and
// .stop, generateAccessToken workstations.workstations.use), spelled as
// IAM's Cloud Workstations permissions spell them
// (https://docs.cloud.google.com/iam/docs/roles-permissions/workstations).
// Workstation configurations and workstations keep their own policies, as
// workstations_v1.yaml binds IAMPolicy to them; a workstation's checks
// read its configuration's and the project's too. listUsable is not
// checked on its parent: Google answers the resources the caller holds
// workstations.workstations.create (configurations) or .use (workstations)
// on, and the instance answers all of them (UNVERIFIED, re-read 2026-12-23:
// https://docs.cloud.google.com/workstations/docs/reference/rest/v1 states no
// filter; the filtering is open work, #3375). GetOperation and
// ListOperations take workstations.operations.get and .list, the two
// operations permissions IAM lists (https://docs.cloud.google.com/iam/docs/roles-permissions/workstations,
// read 2026-12-23). Delete and cancel take .delete and .cancel as the other
// services' do; IAM lists neither (UNVERIFIED, re-read 2026-12-23:
// https://docs.cloud.google.com/iam/docs/roles-permissions/workstations). The denial's wording is
// UNVERIFIED (re-read 2026-12-23: https://docs.cloud.google.com/workstations/docs/reference/rest/v1 names none): the newer
// APIs' "Permission 'P' denied on resource 'R' (or it may not exist).".
var Workstations = &Service{
	Name:              "workstations.googleapis.com",
	PolicyCollections: []string{"workstationConfigs", "workstations"},
	Types: map[string]string{"workstationClusters": "workstations.googleapis.com/WorkstationCluster",
		"workstationConfigs": "workstations.googleapis.com/WorkstationConfig",
		"workstations":       "workstations.googleapis.com/Workstation"},
	Methods: func() map[string]Method {
		m := sm(map[string][2]string{
			"CreateWorkstationCluster": {"workstations.workstationClusters.create", "parent"},
			"GetWorkstationCluster":    {"workstations.workstationClusters.get", "name"},
			"ListWorkstationClusters":  {"workstations.workstationClusters.list", "parent"},
			"UpdateWorkstationCluster": {"workstations.workstationClusters.update", "workstation_cluster.name"},
			"DeleteWorkstationCluster": {"workstations.workstationClusters.delete", "name"},
			"CreateWorkstationConfig":  {"workstations.workstationConfigs.create", "parent"},
			"GetWorkstationConfig":     {"workstations.workstationConfigs.get", "name"},
			"ListWorkstationConfigs":   {"workstations.workstationConfigs.list", "parent"},
			"UpdateWorkstationConfig":  {"workstations.workstationConfigs.update", "workstation_config.name"},
			"DeleteWorkstationConfig":  {"workstations.workstationConfigs.delete", "name"},
			"CreateWorkstation":        {"workstations.workstations.create", "parent"},
			"GetWorkstation":           {"workstations.workstations.get", "name"},
			"ListWorkstations":         {"workstations.workstations.list", "parent"},
			"UpdateWorkstation":        {"workstations.workstations.update", "workstation.name"},
			"DeleteWorkstation":        {"workstations.workstations.delete", "name"},
			"StartWorkstation":         {"workstations.workstations.start", "name"},
			"StopWorkstation":          {"workstations.workstations.stop", "name"},
			"GenerateAccessToken":      {"workstations.workstations.use", "workstation"},
		}, "/google.cloud.workstations.v1.Workstations/")
		for k, v := range sm(map[string][2]string{
			"GetOperation":    {"workstations.operations.get", "name"},
			"ListOperations":  {"workstations.operations.list", "name"},
			"DeleteOperation": {"workstations.operations.delete", "name"},
			"CancelOperation": {"workstations.operations.cancel", "name"},
		}, "/google.longrunning.Operations/") {
			m[k] = v
		}
		for _, verb := range []string{"GetIamPolicy", "SetIamPolicy"} {
			perm := "getIamPolicy"
			if verb == "SetIamPolicy" {
				perm = "setIamPolicy"
			}
			m["/google.iam.v1.IAMPolicy/"+verb] = Method{Field: "resource", PermissionFor: func(resource string) string {
				return "workstations." + workstationsCollection(resource) + "." + perm
			}}
		}
		return m
	}(),
	Deny: func(permission, resource string) error {
		return grpcDenied(fmt.Sprintf("Permission '%s' denied on resource '%s' (or it may not exist).", permission, resource),
			permission, resource, true)
	},
}

// workstationsCollection is a resource name's collection: workstations
// for a workstation, workstationConfigs for a configuration.
func workstationsCollection(resource string) string {
	parts := strings.Split(resource, "/")
	if len(parts) >= 2 && parts[len(parts)-2] == "workstations" {
		return "workstations"
	}
	return "workstationConfigs"
}
