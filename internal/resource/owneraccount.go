package resource

import "strings"

// The instance owner's account (#3402).
//
// The instance's own identity, the account of the ADC fixture and of
// gcloud-setup's gcloud (internal/metadata), is
// OwnerServiceAccountID@PROJECT.iam.gserviceaccount.com. The IAM API keeps
// that ID for it in every project, so no service account a user creates
// can have an email equal to the owner's, and nothing that resolves a
// user-created account ever names the owner.

// OwnerServiceAccountID is the account ID of the instance's own account.
const OwnerServiceAccountID = "cloudburrow-local"

// ownerAccountDomain is every project's service account domain.
const ownerAccountDomain = ".iam.gserviceaccount.com"

// IsOwnerServiceAccountEmail reports whether email is the owner account's
// email in some project: OwnerServiceAccountID@PROJECT.iam.gserviceaccount.com,
// in any case. Only the instance's own identity may have it.
func IsOwnerServiceAccountEmail(email string) bool {
	local, domain, ok := strings.Cut(strings.ToLower(strings.TrimSpace(email)), "@")
	if !ok || local != OwnerServiceAccountID {
		return false
	}
	project, ok := strings.CutSuffix(domain, ownerAccountDomain)
	return ok && project != ""
}
