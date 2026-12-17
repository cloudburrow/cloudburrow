package main

import (
	"net/http/httptest"
	"testing"
)

// TestIsDLPPath (#2571): the DLP API v2's JSON paths go to it, and the
// other v2 APIs on the Resource Manager port (folders, IAM v2 policies)
// do not.
func TestIsDLPPath(t *testing.T) {
	for path, want := range map[string]bool{
		"/v2/projects/p/deidentifyTemplates":                   true,
		"/v2/projects/p/locations/global/inspectTemplates/t":   true,
		"/v2/organizations/1/locations/us/deidentifyTemplates": true,
		"/v2/projects/p/content:deidentify":                    true,
		"/v2/projects/p/locations/global/content:inspect":      true,
		"/v2/infoTypes":                  true,
		"/v2/locations/global/infoTypes": true,
		"/v2/projects/p/image:redact":    true,
		"/v2/projects/p/dlpJobs":         true,
		"/v2/folders/1":                  false,
		"/v2/policies/cloudresourcemanager.googleapis.com%2Fx/deny": false,
		"/v1/projects/p/deidentifyTemplates":                        false,
		"/v3/projects/p":                                            false,
	} {
		if got := isDLPPath(httptest.NewRequest("GET", path, nil)); got != want {
			t.Errorf("isDLPPath(%s) = %v, want %v", path, got, want)
		}
	}
}
