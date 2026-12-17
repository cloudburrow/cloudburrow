package compute

import (
	"net/http"
	"strings"
)

// unimplementedRoutes are the HTTP method and path, relative to Prefix,
// of each method Methods marks unimplemented, from
// google.golang.org/api/compute/v1's compute-api.json: a 501 for a
// request that matches one names its method (#2623).
var unimplementedRoutes = map[string]route{
	"compute.addresses.move":                                    {"POST", "projects/{project}/regions/{region}/addresses/{address}/move"},
	"compute.addresses.testIamPermissions":                      {"POST", "projects/{project}/regions/{region}/addresses/{resource}/testIamPermissions"},
	"compute.autoscalers.testIamPermissions":                    {"POST", "projects/{project}/zones/{zone}/autoscalers/{resource}/testIamPermissions"},
	"compute.firewalls.testIamPermissions":                      {"POST", "projects/{project}/global/firewalls/{resource}/testIamPermissions"},
	"compute.globalAddresses.move":                              {"POST", "projects/{project}/global/addresses/{address}/move"},
	"compute.globalAddresses.testIamPermissions":                {"POST", "projects/{project}/global/addresses/{resource}/testIamPermissions"},
	"compute.images.getIamPolicy":                               {"GET", "projects/{project}/global/images/{resource}/getIamPolicy"},
	"compute.images.patch":                                      {"PATCH", "projects/{project}/global/images/{image}"},
	"compute.images.setIamPolicy":                               {"POST", "projects/{project}/global/images/{resource}/setIamPolicy"},
	"compute.images.testIamPermissions":                         {"POST", "projects/{project}/global/images/{resource}/testIamPermissions"},
	"compute.instanceGroupManagerResizeRequests.cancel":         {"POST", "projects/{project}/zones/{zone}/instanceGroupManagers/{instanceGroupManager}/resizeRequests/{resizeRequest}/cancel"},
	"compute.instanceGroupManagerResizeRequests.delete":         {"DELETE", "projects/{project}/zones/{zone}/instanceGroupManagers/{instanceGroupManager}/resizeRequests/{resizeRequest}"},
	"compute.instanceGroupManagerResizeRequests.get":            {"GET", "projects/{project}/zones/{zone}/instanceGroupManagers/{instanceGroupManager}/resizeRequests/{resizeRequest}"},
	"compute.instanceGroupManagerResizeRequests.insert":         {"POST", "projects/{project}/zones/{zone}/instanceGroupManagers/{instanceGroupManager}/resizeRequests"},
	"compute.instanceGroupManagerResizeRequests.list":           {"GET", "projects/{project}/zones/{zone}/instanceGroupManagers/{instanceGroupManager}/resizeRequests"},
	"compute.instanceGroups.testIamPermissions":                 {"POST", "projects/{project}/zones/{zone}/instanceGroups/{resource}/testIamPermissions"},
	"compute.instanceTemplates.getIamPolicy":                    {"GET", "projects/{project}/global/instanceTemplates/{resource}/getIamPolicy"},
	"compute.instanceTemplates.setIamPolicy":                    {"POST", "projects/{project}/global/instanceTemplates/{resource}/setIamPolicy"},
	"compute.instanceTemplates.testIamPermissions":              {"POST", "projects/{project}/global/instanceTemplates/{resource}/testIamPermissions"},
	"compute.instances.bulkInsert":                              {"POST", "projects/{project}/zones/{zone}/instances/bulkInsert"},
	"compute.instances.getScreenshot":                           {"GET", "projects/{project}/zones/{zone}/instances/{instance}/screenshot"},
	"compute.instances.performMaintenance":                      {"POST", "projects/{project}/zones/{zone}/instances/{instance}/performMaintenance"},
	"compute.instances.setMinCpuPlatform":                       {"POST", "projects/{project}/zones/{zone}/instances/{instance}/setMinCpuPlatform"},
	"compute.instances.setName":                                 {"POST", "projects/{project}/zones/{zone}/instances/{instance}/setName"},
	"compute.instances.setServiceAccount":                       {"POST", "projects/{project}/zones/{zone}/instances/{instance}/setServiceAccount"},
	"compute.instances.simulateMaintenanceEvent":                {"POST", "projects/{project}/zones/{zone}/instances/{instance}/simulateMaintenanceEvent"},
	"compute.instances.update":                                  {"PUT", "projects/{project}/zones/{zone}/instances/{instance}"},
	"compute.instances.updateAccessConfig":                      {"POST", "projects/{project}/zones/{zone}/instances/{instance}/updateAccessConfig"},
	"compute.instances.updateDisplayDevice":                     {"PATCH", "projects/{project}/zones/{zone}/instances/{instance}/updateDisplayDevice"},
	"compute.instances.updateNetworkInterface":                  {"PATCH", "projects/{project}/zones/{zone}/instances/{instance}/updateNetworkInterface"},
	"compute.interconnectRemoteLocations.get":                   {"GET", "projects/{project}/global/interconnectRemoteLocations/{interconnectRemoteLocation}"},
	"compute.interconnectRemoteLocations.list":                  {"GET", "projects/{project}/global/interconnectRemoteLocations"},
	"compute.interconnects.getMacsecConfig":                     {"GET", "projects/{project}/global/interconnects/{interconnect}/getMacsecConfig"},
	"compute.interconnects.setName":                             {"POST", "projects/{project}/global/interconnects/{interconnect}/setName"},
	"compute.machineImages.getIamPolicy":                        {"GET", "projects/{project}/global/machineImages/{resource}/getIamPolicy"},
	"compute.machineImages.setIamPolicy":                        {"POST", "projects/{project}/global/machineImages/{resource}/setIamPolicy"},
	"compute.machineImages.testIamPermissions":                  {"POST", "projects/{project}/global/machineImages/{resource}/testIamPermissions"},
	"compute.machineTypes.aggregatedList":                       {"GET", "projects/{project}/aggregated/machineTypes"},
	"compute.networkAttachments.getIamPolicy":                   {"GET", "projects/{project}/regions/{region}/networkAttachments/{resource}/getIamPolicy"},
	"compute.networkAttachments.setIamPolicy":                   {"POST", "projects/{project}/regions/{region}/networkAttachments/{resource}/setIamPolicy"},
	"compute.networkAttachments.testIamPermissions":             {"POST", "projects/{project}/regions/{region}/networkAttachments/{resource}/testIamPermissions"},
	"compute.networkFirewallPolicies.addPacketMirroringRule":    {"POST", "projects/{project}/global/firewallPolicies/{firewallPolicy}/addPacketMirroringRule"},
	"compute.networkFirewallPolicies.getPacketMirroringRule":    {"GET", "projects/{project}/global/firewallPolicies/{firewallPolicy}/getPacketMirroringRule"},
	"compute.networkFirewallPolicies.patchPacketMirroringRule":  {"POST", "projects/{project}/global/firewallPolicies/{firewallPolicy}/patchPacketMirroringRule"},
	"compute.networkFirewallPolicies.removePacketMirroringRule": {"POST", "projects/{project}/global/firewallPolicies/{firewallPolicy}/removePacketMirroringRule"},
	"compute.networks.cancelRequestRemovePeering":               {"POST", "projects/{project}/global/networks/{network}/cancelRequestRemovePeering"},
	"compute.networks.listPeeringRoutes":                        {"GET", "projects/{project}/global/networks/{network}/listPeeringRoutes"},
	"compute.networks.requestRemovePeering":                     {"POST", "projects/{project}/global/networks/{network}/requestRemovePeering"},
	"compute.projects.moveDisk":                                 {"POST", "projects/{project}/moveDisk"},
	"compute.projects.moveInstance":                             {"POST", "projects/{project}/moveInstance"},
	"compute.projects.setDefaultNetworkTier":                    {"POST", "projects/{project}/setDefaultNetworkTier"},
	"compute.projects.setUsageExportBucket":                     {"POST", "projects/{project}/setUsageExportBucket"},
	"compute.regionAutoscalers.testIamPermissions":              {"POST", "projects/{project}/regions/{region}/autoscalers/{resource}/testIamPermissions"},
	"compute.regionInstanceGroupManagerResizeRequests.cancel":   {"POST", "projects/{project}/regions/{region}/instanceGroupManagers/{instanceGroupManager}/resizeRequests/{resizeRequest}/cancel"},
	"compute.regionInstanceGroupManagerResizeRequests.delete":   {"DELETE", "projects/{project}/regions/{region}/instanceGroupManagers/{instanceGroupManager}/resizeRequests/{resizeRequest}"},
	"compute.regionInstanceGroupManagerResizeRequests.get":      {"GET", "projects/{project}/regions/{region}/instanceGroupManagers/{instanceGroupManager}/resizeRequests/{resizeRequest}"},
	"compute.regionInstanceGroupManagerResizeRequests.insert":   {"POST", "projects/{project}/regions/{region}/instanceGroupManagers/{instanceGroupManager}/resizeRequests"},
	"compute.regionInstanceGroupManagerResizeRequests.list":     {"GET", "projects/{project}/regions/{region}/instanceGroupManagers/{instanceGroupManager}/resizeRequests"},
	"compute.regionInstanceGroups.testIamPermissions":           {"POST", "projects/{project}/regions/{region}/instanceGroups/{resource}/testIamPermissions"},
	"compute.regionSslPolicies.getIamPolicy":                    {"GET", "projects/{project}/regions/{region}/sslPolicies/{resource}/getIamPolicy"},
	"compute.regionSslPolicies.setIamPolicy":                    {"POST", "projects/{project}/regions/{region}/sslPolicies/{resource}/setIamPolicy"},
	"compute.reservations.performMaintenance":                   {"POST", "projects/{project}/zones/{zone}/reservations/{reservation}/performMaintenance"},
	"compute.resourcePolicies.getIamPolicy":                     {"GET", "projects/{project}/regions/{region}/resourcePolicies/{resource}/getIamPolicy"},
	"compute.resourcePolicies.setIamPolicy":                     {"POST", "projects/{project}/regions/{region}/resourcePolicies/{resource}/setIamPolicy"},
	"compute.resourcePolicies.testIamPermissions":               {"POST", "projects/{project}/regions/{region}/resourcePolicies/{resource}/testIamPermissions"},
	"compute.routes.testIamPermissions":                         {"POST", "projects/{project}/global/routes/{resource}/testIamPermissions"},
	"compute.serviceAttachments.getIamPolicy":                   {"GET", "projects/{project}/regions/{region}/serviceAttachments/{resource}/getIamPolicy"},
	"compute.serviceAttachments.setIamPolicy":                   {"POST", "projects/{project}/regions/{region}/serviceAttachments/{resource}/setIamPolicy"},
	"compute.serviceAttachments.testIamPermissions":             {"POST", "projects/{project}/regions/{region}/serviceAttachments/{resource}/testIamPermissions"},
	"compute.sslPolicies.getIamPolicy":                          {"GET", "projects/{project}/global/sslPolicies/{resource}/getIamPolicy"},
	"compute.sslPolicies.setIamPolicy":                          {"POST", "projects/{project}/global/sslPolicies/{resource}/setIamPolicy"},
}

// route is a discovery method's HTTP method and path template.
type route struct{ method, path string }

// unimplementedMethod is the discovery ID of the unimplemented method a
// request names, or "".
func unimplementedMethod(r *http.Request) string {
	segs := strings.Split(strings.Trim(strings.TrimPrefix(r.URL.Path, Prefix), "/"), "/")
	for id, rt := range unimplementedRoutes {
		if rt.method == r.Method && matchTemplate(rt.path, segs) {
			return id
		}
	}
	return ""
}

// matchTemplate reports whether path segments match a template's, each
// {param} matching one non-empty segment.
func matchTemplate(template string, segs []string) bool {
	ts := strings.Split(template, "/")
	if len(ts) != len(segs) {
		return false
	}
	for i, t := range ts {
		if strings.HasPrefix(t, "{") && strings.HasSuffix(t, "}") {
			if segs[i] == "" {
				return false
			}
		} else if t != segs[i] {
			return false
		}
	}
	return true
}
