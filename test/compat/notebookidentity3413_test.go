//go:build compat

package compat

import (
	"strconv"
	"testing"

	resourcemanager "cloud.google.com/go/resourcemanager/apiv3"

	"github.com/cloudburrow/cloudburrow/internal/resource"
)

// grantBigQueryUser gives member BigQuery User (and roles, such as Data
// Editor for a Dataform service agent, which Dataform's access control page
// lists) on the project its notebook queries, for the test's length: a notebook's code runs as its own
// identity (an end user, a run's service account, the Dataform service
// agent), never as the instance (#3413), and that identity needs
// bigquery.jobs.create there, as on Google ("need the same BigQuery roles
// as the service agent", https://docs.cloud.google.com/dataform/docs/access-control).
func grantBigQueryUser(t *testing.T, h *Harness, project, member string, roles ...string) {
	t.Helper()
	pc, err := resourcemanager.NewProjectsClient(h.Context(), rmOptionsAt(h.Endpoint(EnvResourceManager))...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pc.Close() })
	for _, role := range append([]string{"roles/bigquery.user"}, roles...) {
		grantProject(t, h, pc, project, role, member)
	}
}

// dataformAgentMember is a project's Dataform service agent.
func dataformAgentMember(project string) string {
	return "serviceAccount:service-" + strconv.FormatInt(resource.ProjectNumber(project), 10) + "@gcp-sa-dataform.iam.gserviceaccount.com"
}
