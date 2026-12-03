package iameval

import "fmt"

// GKEHub is the GKE Hub (fleet) API's checks (#2357 round 5), made by its
// JSON handler (internal/service/gkehub) on the resource each method
// names: gkehub.features.*, gkehub.memberships.get and .list,
// gkehub.operations.get and .list and gkehub.locations.get and .list, as
// the roles catalogue names them (roles/gkehub.admin, editor, viewer).
// The denial's wording is its newer APIs' (UNVERIFIED, re-read 2026-12-02: no Google page quotes it).
var GKEHub = &Service{
	Name:    "gkehub.googleapis.com",
	Methods: map[string]Method{},
	Deny: func(permission, resource string) error {
		return grpcDenied(fmt.Sprintf("Permission '%s' denied on '%s'", permission, resource), permission, resource, true)
	},
}
