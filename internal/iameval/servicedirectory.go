package iameval

import (
	"fmt"
	"strings"
)

// ServiceDirectory is Service Directory's table (#2357), both versions:
// the permissions of the roles catalogue's servicedirectory.* and of
// "Access control with IAM"
// (https://docs.cloud.google.com/service-directory/docs/access-control,
// read 2026-12-01), each on the resource its method names. Namespaces and
// services keep their own policies; GetIamPolicy and SetIamPolicy take the
// namespace's or the service's permission by the resource
// (TestIamPermissions is not checked, as elsewhere). An endpoint's network
// needs servicedirectory.networks.attach on the project it names (the v1
// Endpoint.network). Its Locations are servicedirectory.locations.list
// and .get on the name, over JSON under /servicedirectory/ and over gRPC
// to the servicedirectory host (#2357 round 3; any other host's gRPC
// Locations call is Network Security's). Google's wording of a
// denial is UNVERIFIED: its newer APIs' "Permission 'P' denied on resource
// 'R' (or it may not exist).", with ErrorInfo IAM_PERMISSION_DENIED (docs
// re-read 2026-12-02: https://docs.cloud.google.com/service-directory/docs/access-control).
var ServiceDirectory = &Service{
	Name:              "servicedirectory.googleapis.com",
	PolicyCollections: []string{"namespaces", "services"},
	Types: map[string]string{"namespaces": "servicedirectory.googleapis.com/Namespace",
		"services": "servicedirectory.googleapis.com/Service", "endpoints": "servicedirectory.googleapis.com/Endpoint"},
	Methods: func() map[string]Method {
		m := map[string]Method{}
		iamOf := func(verb string) func(string) string {
			return func(resource string) string {
				if strings.Contains(resource, "/services/") {
					return "servicedirectory.services." + verb
				}
				return "servicedirectory.namespaces." + verb
			}
		}
		for _, v := range []string{"v1", "v1beta1"} {
			reg := "/google.cloud.servicedirectory." + v + ".RegistrationService/"
			for k, row := range sm(map[string][2]string{
				"CreateNamespace": {"servicedirectory.namespaces.create", "parent"},
				"ListNamespaces":  {"servicedirectory.namespaces.list", "parent"},
				"GetNamespace":    {"servicedirectory.namespaces.get", "name"},
				"UpdateNamespace": {"servicedirectory.namespaces.update", "namespace.name"},
				"DeleteNamespace": {"servicedirectory.namespaces.delete", "name"},
				"CreateService":   {"servicedirectory.services.create", "parent"},
				"ListServices":    {"servicedirectory.services.list", "parent"},
				"GetService":      {"servicedirectory.services.get", "name"},
				"UpdateService":   {"servicedirectory.services.update", "service.name"},
				"DeleteService":   {"servicedirectory.services.delete", "name"},
				"CreateEndpoint":  {"servicedirectory.endpoints.create", "parent"},
				"ListEndpoints":   {"servicedirectory.endpoints.list", "parent"},
				"GetEndpoint":     {"servicedirectory.endpoints.get", "name"},
				"UpdateEndpoint":  {"servicedirectory.endpoints.update", "endpoint.name"},
				"DeleteEndpoint":  {"servicedirectory.endpoints.delete", "name"},
				"GetIamPolicy":    {"", "resource"},
				"SetIamPolicy":    {"", "resource"},
			}, reg) {
				m[k] = row
			}
			get, set := m[reg+"GetIamPolicy"], m[reg+"SetIamPolicy"]
			get.PermissionFor, set.PermissionFor = iamOf("getIamPolicy"), iamOf("setIamPolicy")
			m[reg+"GetIamPolicy"], m[reg+"SetIamPolicy"] = get, set
			ce := m[reg+"CreateEndpoint"]
			ce.Also = []Also{{Field: "endpoint.network", Permission: "servicedirectory.networks.attach"}}
			m[reg+"CreateEndpoint"] = ce
			m["/google.cloud.servicedirectory."+v+".LookupService/ResolveService"] = Method{Permission: "servicedirectory.services.resolve", Field: "name"}
		}
		m["/google.cloud.location.Locations/ListLocations"] = Method{Permission: "servicedirectory.locations.list", Field: "name"}
		m["/google.cloud.location.Locations/GetLocation"] = Method{Permission: "servicedirectory.locations.get", Field: "name"}
		return m
	}(),
	Deny: func(permission, resource string) error {
		return grpcDenied(fmt.Sprintf("Permission '%s' denied on resource '%s' (or it may not exist).", permission, resource),
			permission, resource, true)
	},
}
