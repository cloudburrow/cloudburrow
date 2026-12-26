package sqladmin

import (
	"crypto/sha256"
	"fmt"

	"github.com/cloudburrow/cloudburrow/internal/resource"
)

// InstanceServiceAccount is an instance's serviceAccountEmailAddress, "The
// service account email address assigned to the instance" (DatabaseInstance,
// https://docs.cloud.google.com/sql/docs/mysql/admin-api/rest/v1/instances):
// what Cloud SQL calls other APIs as, and what a user grants
// aiplatform.endpoints.predict for the instance's Agent Platform calls,
// reading it from `gcloud sql instances describe`
// (https://docs.cloud.google.com/sql/docs/mysql/integrate-cloud-sql-with-vertex-ai,
// re-read 2026-12-26). Google documents no form for it; its instances' are
// p{project number}-{six characters}@gcp-sa-cloud-sql.iam.gserviceaccount.com
// (UNVERIFIED), here derived from the instance's name, so it stays the
// instance's across restarts.
func InstanceServiceAccount(project, instance string) string {
	const chars = "abcdefghijklmnopqrstuvwxyz0123456789"
	h := sha256.Sum256([]byte(project + "\x00" + instance))
	id := make([]byte, 6)
	for i := range id {
		id[i] = chars[int(h[i])%len(chars)]
	}
	return fmt.Sprintf("p%d-%s@gcp-sa-cloud-sql.iam.gserviceaccount.com", resource.ProjectNumber(project), id)
}
