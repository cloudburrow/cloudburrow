package sqladmin

// Database Center integration (#2566): DatabaseInstance's
// databaseCenterIntegrationEnabled, "Optional. If true, instance metadata
// is sent to the Database Center. If false, instance metadata is not sent
// to the Database Center", and its enum form databaseCenterIntegration
// (#1700), "Optional. State of the Database Center integration for this
// instance. When unspecified, Database Center integration is enabled by
// default": DATABASE_CENTER_INTEGRATION_UNSPECIFIED, ENABLED or DISABLED
// (the Admin API's discovery document, google.golang.org/api v0.317.0, and
// google.cloud.sql.v1's DatabaseInstance, where the first is a
// google.protobuf.BoolValue, field 72, and the second an optional enum,
// field 76, so both keep presence and a false or UNSPECIFIED that was set
// is answered). gcloud sql instances create and patch take them as the
// hidden --[no-]database-center-integration-enabled and
// --database-center-integration=enabled|disabled, patch also
// --clear-database-center-integration, which sends databaseCenterIntegration
// null (gcloud 594.0.1's flags.py, "TODO(b/531563818): Mark the flag
// hidden=False once it is ready to be public").
//
// Neither the reference nor Database Center's overview limits them to an
// engine or edition (Database Center lists Cloud SQL for MySQL, PostgreSQL
// and SQL Server), so every instance takes them. CloudBurrow serves no
// Database Center, so no metadata is sent anywhere either way: they are
// recorded and answered as set, as Cloud SQL answers them.
//
// UNVERIFIED (re-read 2026-12-13; the reference, gcloud's create and patch pages,
// and Database Center's overview, re-read that day, say no more): whether
// Cloud SQL answers either field on an instance that was never given it
// (here it is left out, as the request left it); whether setting one
// changes what the other answers (here each is kept as sent); whether a
// conflicting pair (true with DISABLED) is refused (here both are kept);
// what instances.update does with one its body leaves out (here it is
// kept, as instances.patch keeps it); and whether a change restarts the
// instance (here it does not: it is metadata only, and the patch's
// operation is done at once).

import (
	"net/http"
)

const (
	dbCenterEnabledField = "databaseCenterIntegrationEnabled"
	dbCenterStateField   = "databaseCenterIntegration"
)

// dbCenterStates are DatabaseCenterIntegration's values.
var dbCenterStates = map[string]bool{"DATABASE_CENTER_INTEGRATION_UNSPECIFIED": true, "ENABLED": true, "DISABLED": true}

// dbCenterEnabledRule takes a boolean (or null), and refuses another value
// as the API's BoolValue decoding does.
var dbCenterEnabledRule = fieldRule{how: fieldStored, refuse: func(f string, v any) error {
	switch v.(type) {
	case nil, bool:
		return nil
	}
	return Errorf(http.StatusBadRequest, "Invalid value at 'body.database_center_integration_enabled' (type.googleapis.com/google.protobuf.BoolValue), %v", v)
}}

// dbCenterStateRule takes DatabaseCenterIntegration's values (or null),
// and refuses another as the API's enum decoding does.
var dbCenterStateRule = fieldRule{how: fieldStored, refuse: func(f string, v any) error {
	if v == nil {
		return nil
	}
	if s, ok := v.(string); ok && dbCenterStates[s] {
		return nil
	}
	return Errorf(http.StatusBadRequest, "Invalid value at 'body.database_center_integration' "+
		"(type.googleapis.com/google.cloud.sql.v1.DatabaseInstance.DatabaseCenterIntegration), %v", v)
}}

// applyDBCenter copies the body's Database Center settings onto spec: a
// value sets it, null clears it (gcloud's
// --clear-database-center-integration), and an absent one keeps it.
func applyDBCenter(spec *Spec, whole map[string]any) {
	if v, ok := whole[dbCenterEnabledField]; ok {
		if b, isBool := v.(bool); isBool {
			spec.DBCenterEnabled = &b
		} else {
			spec.DBCenterEnabled = nil
		}
	}
	if v, ok := whole[dbCenterStateField]; ok {
		s, _ := v.(string)
		spec.DBCenterState = s
	}
}

// dbCenterJSON sets in's Database Center settings: those the instance was
// given, false and DATABASE_CENTER_INTEGRATION_UNSPECIFIED included.
func dbCenterJSON(in map[string]any, spec Spec) {
	if spec.DBCenterEnabled != nil {
		in[dbCenterEnabledField] = *spec.DBCenterEnabled
	}
	if spec.DBCenterState != "" {
		in[dbCenterStateField] = spec.DBCenterState
	}
}
