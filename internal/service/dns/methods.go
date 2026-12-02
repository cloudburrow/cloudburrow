package dns

// MethodStatuses is every method of the v1 discovery document, by
// discovery ID, and whether this round serves it (#2350): the rest answer
// 501 notImplemented. tools/coverage/registry.json classifies the same
// IDs; TestMethodStatusesMatchTheRegistry keeps the two in step.
func MethodStatuses() map[string]bool {
	out := map[string]bool{}
	for _, id := range []string{
		"dns.changes.create", "dns.changes.get", "dns.changes.list",
		"dns.managedZoneOperations.get", "dns.managedZoneOperations.list",
		"dns.managedZones.create", "dns.managedZones.delete", "dns.managedZones.get", "dns.managedZones.list",
		"dns.managedZones.patch", "dns.managedZones.update",
		"dns.projects.get",
		"dns.resourceRecordSets.create", "dns.resourceRecordSets.delete", "dns.resourceRecordSets.get",
		"dns.resourceRecordSets.list", "dns.resourceRecordSets.patch",
		// Round 2.
		"dns.policies.create", "dns.policies.delete", "dns.policies.get", "dns.policies.list", "dns.policies.patch", "dns.policies.update",
		"dns.responsePolicies.create", "dns.responsePolicies.delete", "dns.responsePolicies.get", "dns.responsePolicies.list",
		"dns.responsePolicies.patch", "dns.responsePolicies.update",
		"dns.responsePolicyRules.create", "dns.responsePolicyRules.delete", "dns.responsePolicyRules.get",
		"dns.responsePolicyRules.list", "dns.responsePolicyRules.patch", "dns.responsePolicyRules.update",
	} {
		out[id] = true
	}
	for _, id := range []string{
		"dns.dnsKeys.get", "dns.dnsKeys.list",
		"dns.locations.get", "dns.locations.list",
		"dns.managedZones.getIamPolicy", "dns.managedZones.setIamPolicy", "dns.managedZones.testIamPermissions",
		"dns.operations.cancel", "dns.operations.delete", "dns.operations.get", "dns.operations.list",
		"dns.outboundEndpoints.create", "dns.outboundEndpoints.delete", "dns.outboundEndpoints.get",
		"dns.outboundEndpoints.list", "dns.outboundEndpoints.patch",
	} {
		out[id] = false
	}
	return out
}
