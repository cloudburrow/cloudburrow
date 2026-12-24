package resource

import "testing"

func TestIsOwnerServiceAccountEmail(t *testing.T) {
	t.Parallel()
	for email, want := range map[string]bool{
		"cloudburrow-local@demo-local.iam.gserviceaccount.com": true,
		"CloudBurrow-Local@other.iam.gserviceaccount.com":      true,
		" cloudburrow-local@p.iam.gserviceaccount.com ":        true,
		"cloudburrow-local@.iam.gserviceaccount.com":           false,
		"cloudburrow-local2@p.iam.gserviceaccount.com":         false,
		"cloudburrow-local@p.gserviceaccount.com":              false,
		"cloudburrow-local":                                    false,
		"runner@p.iam.gserviceaccount.com":                     false,
		"":                                                     false,
	} {
		if got := IsOwnerServiceAccountEmail(email); got != want {
			t.Errorf("IsOwnerServiceAccountEmail(%q) = %v, want %v", email, got, want)
		}
	}
}
