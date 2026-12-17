package iameval

import "fmt"

// Datastream is Datastream's table (#3040): the permission each method's
// REST reference names (https://docs.cloud.google.com/datastream/docs/reference/rest/v1,
// re-read 2026-12-16; streams.run takes datastream.streams.update and
// objects.lookup datastream.objects.list), on the resource its request
// names: the parent for create, list and discover, the location for
// fetchStaticIps. The permissions are spelled as IAM's Datastream roles
// and permissions spell them (datastream.connectionProfiles.get,
// https://docs.cloud.google.com/iam/docs/roles-permissions/datastream).
// Policies are the project's: none of the API's resources has its own.
// The denial's wording is UNVERIFIED (the pages give none); it is the
// newer APIs' "Permission 'P' denied on resource 'R' (or it may not
// exist).".
var Datastream = &Service{
	Name: "datastream.googleapis.com",
	Types: map[string]string{"connectionProfiles": "datastream.googleapis.com/ConnectionProfile",
		"privateConnections": "datastream.googleapis.com/PrivateConnection", "routes": "datastream.googleapis.com/Route",
		"streams": "datastream.googleapis.com/Stream", "objects": "datastream.googleapis.com/StreamObject"},
	Methods: func() map[string]Method {
		m := sm(map[string][2]string{
			"ListConnectionProfiles":    {"datastream.connectionProfiles.list", "parent"},
			"GetConnectionProfile":      {"datastream.connectionProfiles.get", "name"},
			"CreateConnectionProfile":   {"datastream.connectionProfiles.create", "parent"},
			"UpdateConnectionProfile":   {"datastream.connectionProfiles.update", "connection_profile.name"},
			"DeleteConnectionProfile":   {"datastream.connectionProfiles.delete", "name"},
			"DiscoverConnectionProfile": {"datastream.connectionProfiles.discover", "parent"},
			"ListStreams":               {"datastream.streams.list", "parent"},
			"GetStream":                 {"datastream.streams.get", "name"},
			"CreateStream":              {"datastream.streams.create", "parent"},
			"UpdateStream":              {"datastream.streams.update", "stream.name"},
			"DeleteStream":              {"datastream.streams.delete", "name"},
			"RunStream":                 {"datastream.streams.update", "name"},
			"GetStreamObject":           {"datastream.objects.get", "name"},
			"LookupStreamObject":        {"datastream.objects.list", "parent"},
			"ListStreamObjects":         {"datastream.objects.list", "parent"},
			"StartBackfillJob":          {"datastream.objects.startBackfillJob", "object"},
			"StopBackfillJob":           {"datastream.objects.stopBackfillJob", "object"},
			"FetchStaticIps":            {"datastream.locations.fetchStaticIps", "name"},
			"CreatePrivateConnection":   {"datastream.privateConnections.create", "parent"},
			"GetPrivateConnection":      {"datastream.privateConnections.get", "name"},
			"ListPrivateConnections":    {"datastream.privateConnections.list", "parent"},
			"DeletePrivateConnection":   {"datastream.privateConnections.delete", "name"},
			"CreateRoute":               {"datastream.routes.create", "parent"},
			"GetRoute":                  {"datastream.routes.get", "name"},
			"ListRoutes":                {"datastream.routes.list", "parent"},
			"DeleteRoute":               {"datastream.routes.delete", "name"},
		}, "/google.cloud.datastream.v1.Datastream/")
		for prefix, rows := range map[string]map[string][2]string{
			"/google.cloud.location.Locations/": {
				"GetLocation":   {"datastream.locations.get", "name"},
				"ListLocations": {"datastream.locations.list", "name"},
			},
			"/google.longrunning.Operations/": {
				"GetOperation":    {"datastream.operations.get", "name"},
				"ListOperations":  {"datastream.operations.list", "name"},
				"DeleteOperation": {"datastream.operations.delete", "name"},
				"CancelOperation": {"datastream.operations.cancel", "name"},
			},
		} {
			for k, v := range sm(rows, prefix) {
				m[k] = v
			}
		}
		return m
	}(),
	Deny: func(permission, resource string) error {
		return grpcDenied(fmt.Sprintf("Permission '%s' denied on resource '%s' (or it may not exist).", permission, resource),
			permission, resource, true)
	},
}
