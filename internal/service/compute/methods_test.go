package compute

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/cloudburrow/cloudburrow/internal/apierror"
)

// TestEveryUnservedMethodIsNotImplemented: each method of a served resource
// that the table marks unimplemented answers 501 over HTTP, at its
// discovery document's path, as tools/coverage reports it.
func TestEveryUnservedMethodIsNotImplemented(t *testing.T) {
	s, err := New(Options{VMs: fakeVMs{}})
	if err != nil {
		t.Fatal(err)
	}
	unserved := []struct{ id, method, path string }{
		{"compute.networks.cancelRequestRemovePeering", "POST", "projects/p/global/networks/x/cancelRequestRemovePeering"},
		{"compute.networks.listPeeringRoutes", "GET", "projects/p/global/networks/x/listPeeringRoutes"},
		{"compute.networks.requestRemovePeering", "POST", "projects/p/global/networks/x/requestRemovePeering"},
		{"compute.firewalls.testIamPermissions", "POST", "projects/p/global/firewalls/x/testIamPermissions"},
		{"compute.routes.testIamPermissions", "POST", "projects/p/global/routes/x/testIamPermissions"},
		{"compute.addresses.move", "POST", "projects/p/regions/us-central1/addresses/x/move"},
		{"compute.addresses.testIamPermissions", "POST", "projects/p/regions/us-central1/addresses/x/testIamPermissions"},
		{"compute.globalAddresses.move", "POST", "projects/p/global/addresses/x/move"},
		{"compute.globalAddresses.testIamPermissions", "POST", "projects/p/global/addresses/x/testIamPermissions"},
		{"compute.images.getIamPolicy", "GET", "projects/debian-cloud/global/images/x/getIamPolicy"},
		{"compute.images.patch", "PATCH", "projects/p/global/images/x"},
		{"compute.images.setIamPolicy", "POST", "projects/p/global/images/x/setIamPolicy"},
		{"compute.images.testIamPermissions", "POST", "projects/p/global/images/x/testIamPermissions"},
		{"compute.machineTypes.aggregatedList", "GET", "projects/p/aggregated/machineTypes"},
		{"compute.reservations.performMaintenance", "POST", "projects/p/zones/us-central1-a/reservations/x/performMaintenance"},
		{"compute.resourcePolicies.getIamPolicy", "GET", "projects/p/regions/us-central1/resourcePolicies/x/getIamPolicy"},
		{"compute.resourcePolicies.setIamPolicy", "POST", "projects/p/regions/us-central1/resourcePolicies/x/setIamPolicy"},
		{"compute.resourcePolicies.testIamPermissions", "POST", "projects/p/regions/us-central1/resourcePolicies/x/testIamPermissions"},
		{"compute.instances.getScreenshot", "GET", "projects/p/zones/us-central1-a/instances/x/screenshot"},
		{"compute.instances.performMaintenance", "POST", "projects/p/zones/us-central1-a/instances/x/performMaintenance"},
		{"compute.instances.setMinCpuPlatform", "POST", "projects/p/zones/us-central1-a/instances/x/setMinCpuPlatform"},
		{"compute.instances.setName", "POST", "projects/p/zones/us-central1-a/instances/x/setName"},
		{"compute.instances.setServiceAccount", "POST", "projects/p/zones/us-central1-a/instances/x/setServiceAccount"},
		{"compute.instances.simulateMaintenanceEvent", "POST", "projects/p/zones/us-central1-a/instances/x/simulateMaintenanceEvent"},
		{"compute.instances.updateAccessConfig", "POST", "projects/p/zones/us-central1-a/instances/x/updateAccessConfig"},
		{"compute.instances.updateDisplayDevice", "PATCH", "projects/p/zones/us-central1-a/instances/x/updateDisplayDevice"},
		{"compute.instances.updateNetworkInterface", "PATCH", "projects/p/zones/us-central1-a/instances/x/updateNetworkInterface"},
		{"compute.instances.bulkInsert", "POST", "projects/p/zones/us-central1-a/instances/bulkInsert"},
		{"compute.instances.update", "PUT", "projects/p/zones/us-central1-a/instances/x"},
		{"compute.resourcePolicies.getIamPolicy", "GET", "projects/p/regions/us-central1/resourcePolicies/x/getIamPolicy"},
		{"compute.resourcePolicies.setIamPolicy", "POST", "projects/p/regions/us-central1/resourcePolicies/x/setIamPolicy"},
		{"compute.resourcePolicies.testIamPermissions", "POST", "projects/p/regions/us-central1/resourcePolicies/x/testIamPermissions"},
		{"compute.instanceTemplates.getIamPolicy", "GET", "projects/p/global/instanceTemplates/x/getIamPolicy"},
		{"compute.instanceTemplates.setIamPolicy", "POST", "projects/p/global/instanceTemplates/x/setIamPolicy"},
		{"compute.instanceTemplates.testIamPermissions", "POST", "projects/p/global/instanceTemplates/x/testIamPermissions"},
		{"compute.machineImages.getIamPolicy", "GET", "projects/p/global/machineImages/x/getIamPolicy"},
		{"compute.machineImages.setIamPolicy", "POST", "projects/p/global/machineImages/x/setIamPolicy"},
		{"compute.machineImages.testIamPermissions", "POST", "projects/p/global/machineImages/x/testIamPermissions"},
		{"compute.instanceGroups.testIamPermissions", "POST", "projects/p/zones/us-central1-a/instanceGroups/x/testIamPermissions"},
		{"compute.instanceGroupManagerResizeRequests.cancel", "POST", "projects/p/zones/us-central1-a/instanceGroupManagers/x/resizeRequests/r/cancel"},
		{"compute.instanceGroupManagerResizeRequests.delete", "DELETE", "projects/p/zones/us-central1-a/instanceGroupManagers/x/resizeRequests/r"},
		{"compute.instanceGroupManagerResizeRequests.get", "GET", "projects/p/zones/us-central1-a/instanceGroupManagers/x/resizeRequests/r"},
		{"compute.instanceGroupManagerResizeRequests.insert", "POST", "projects/p/zones/us-central1-a/instanceGroupManagers/x/resizeRequests"},
		{"compute.instanceGroupManagerResizeRequests.list", "GET", "projects/p/zones/us-central1-a/instanceGroupManagers/x/resizeRequests"},
		{"compute.regionInstanceGroupManagerResizeRequests.cancel", "POST", "projects/p/regions/us-central1/instanceGroupManagers/x/resizeRequests/r/cancel"},
		{"compute.regionInstanceGroupManagerResizeRequests.delete", "DELETE", "projects/p/regions/us-central1/instanceGroupManagers/x/resizeRequests/r"},
		{"compute.regionInstanceGroupManagerResizeRequests.get", "GET", "projects/p/regions/us-central1/instanceGroupManagers/x/resizeRequests/r"},
		{"compute.regionInstanceGroupManagerResizeRequests.insert", "POST", "projects/p/regions/us-central1/instanceGroupManagers/x/resizeRequests"},
		{"compute.regionInstanceGroupManagerResizeRequests.list", "GET", "projects/p/regions/us-central1/instanceGroupManagers/x/resizeRequests"},
		{"compute.regionInstanceGroups.testIamPermissions", "POST", "projects/p/regions/us-central1/instanceGroups/x/testIamPermissions"},
		{"compute.autoscalers.testIamPermissions", "POST", "projects/p/zones/us-central1-a/autoscalers/x/testIamPermissions"},
		{"compute.regionAutoscalers.testIamPermissions", "POST", "projects/p/regions/us-central1/autoscalers/x/testIamPermissions"},
		{"compute.projects.moveDisk", "POST", "projects/p/moveDisk"},
		{"compute.serviceAttachments.getIamPolicy", "GET", "projects/p/regions/us-central1/serviceAttachments/x/getIamPolicy"},
		{"compute.serviceAttachments.setIamPolicy", "POST", "projects/p/regions/us-central1/serviceAttachments/x/setIamPolicy"},
		{"compute.serviceAttachments.testIamPermissions", "POST", "projects/p/regions/us-central1/serviceAttachments/x/testIamPermissions"},
		{"compute.networkAttachments.getIamPolicy", "GET", "projects/p/regions/us-central1/networkAttachments/x/getIamPolicy"},
		{"compute.networkAttachments.setIamPolicy", "POST", "projects/p/regions/us-central1/networkAttachments/x/setIamPolicy"},
		{"compute.networkAttachments.testIamPermissions", "POST", "projects/p/regions/us-central1/networkAttachments/x/testIamPermissions"},
		{"compute.projects.moveInstance", "POST", "projects/p/moveInstance"},
		{"compute.projects.setDefaultNetworkTier", "POST", "projects/p/setDefaultNetworkTier"},
		{"compute.projects.setUsageExportBucket", "POST", "projects/p/setUsageExportBucket"},
		{"compute.networkFirewallPolicies.addPacketMirroringRule", "POST", "projects/p/global/firewallPolicies/x/addPacketMirroringRule"},
		{"compute.networkFirewallPolicies.getPacketMirroringRule", "GET", "projects/p/global/firewallPolicies/x/getPacketMirroringRule"},
		{"compute.networkFirewallPolicies.patchPacketMirroringRule", "POST", "projects/p/global/firewallPolicies/x/patchPacketMirroringRule"},
		{"compute.networkFirewallPolicies.removePacketMirroringRule", "POST", "projects/p/global/firewallPolicies/x/removePacketMirroringRule"},
		{"compute.interconnects.getMacsecConfig", "GET", "projects/p/global/interconnects/x/getMacsecConfig"},
		{"compute.interconnects.setName", "POST", "projects/p/global/interconnects/x/setName"},
		{"compute.interconnectRemoteLocations.list", "GET", "projects/p/global/interconnectRemoteLocations"},
		{"compute.interconnectRemoteLocations.get", "GET", "projects/p/global/interconnectRemoteLocations/x"},
	}
	unserved = append(unserved, lbUnserved...)
	listed := map[string]bool{}
	for _, u := range unserved {
		listed[u.id] = true
		req := httptest.NewRequest(u.method, Prefix+u.path, strings.NewReader("{}"))
		rec := httptest.NewRecorder()
		s.ServeHTTP(rec, req)
		if rec.Code != http.StatusNotImplemented {
			t.Errorf("%s (%s %s): %d %s", u.id, u.method, u.path, rec.Code, rec.Body)
		} else if !apierror.NamesMethod(rec.Body.String(), u.id) {
			t.Errorf("%s answers 501 with %s, which does not name the method (#2623)", u.id, rec.Body)
		}
	}
	for id, built := range MethodStatuses() {
		if !built && !listed[id] {
			t.Errorf("%s is unimplemented but not checked here", id)
		}
	}
}

// TestUnimplementedRoutesAreTheUnimplementedMethods: unimplementedRoutes,
// by which a 501 names its method, has a route for each method Methods
// marks unimplemented, and for no other.
func TestUnimplementedRoutesAreTheUnimplementedMethods(t *testing.T) {
	statuses := MethodStatuses()
	for id, built := range statuses {
		if _, ok := unimplementedRoutes[id]; !built && !ok {
			t.Errorf("%s is unimplemented but has no route in unimplementedRoutes", id)
		}
	}
	for id := range unimplementedRoutes {
		if built, ok := statuses[id]; !ok || built {
			t.Errorf("unimplementedRoutes has %s, which Methods does not mark unimplemented", id)
		}
	}
}
