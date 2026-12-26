package sqladmin

import (
	"regexp"
	"testing"
)

// TestInstanceServiceAccount: an instance's service account is its own
// and stays the same.
func TestInstanceServiceAccount(t *testing.T) {
	a := InstanceServiceAccount("p", "i")
	if !regexp.MustCompile(`^p[0-9]+-[a-z0-9]{6}@gcp-sa-cloud-sql\.iam\.gserviceaccount\.com$`).MatchString(a) {
		t.Errorf("the account is %q", a)
	}
	if b := InstanceServiceAccount("p", "i"); b != a {
		t.Errorf("a second reading is %q, not %q", b, a)
	}
	if b := InstanceServiceAccount("p", "j"); b == a {
		t.Errorf("two instances share %q", a)
	}
}
