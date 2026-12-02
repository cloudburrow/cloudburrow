package metadata

import (
	"crypto/rand"
	"crypto/rsa"
	"strings"
	"testing"
)

// A push token (#2341) with the IAM service accounts: a live account's
// names its unique ID; a disabled account, and a user-managed account that
// is not live (deleted, or never made), get none; a service agent, which
// the directory does not hold, gets one.
func TestPushIDTokenRefusesDisabledAndDeletedAccounts(t *testing.T) {
	c, _ := testCreds(t)
	sysKey, _ := rsa.GenerateKey(rand.Reader, 2048)
	d := &fakeDirectory{key: sysKey, grants: map[string]bool{}}
	c.SetServiceAccounts(d)
	if tok, err := c.PushIDToken(targetEmail, "aud"); err != nil || tok == "" {
		t.Fatalf("a live account: %q, %v", tok, err)
	}
	d.disabled = true
	if _, err := c.PushIDToken(targetEmail, "aud"); err == nil || !strings.Contains(err.Error(), "disabled") {
		t.Errorf("a disabled account: %v", err)
	}
	d.disabled = false
	if _, err := c.PushIDToken("gone@demo.iam.gserviceaccount.com", "aud"); err == nil || !strings.Contains(err.Error(), "does not exist") {
		t.Errorf("a deleted account: %v", err)
	}
	if tok, err := c.PushIDToken("service-12@gcp-sa-pubsub.iam.gserviceaccount.com", "aud"); err != nil || tok == "" {
		t.Errorf("the Pub/Sub service agent: %q, %v", tok, err)
	}
	// Without the directory (no IAM service), any account, as before.
	c.SetServiceAccounts(nil)
	if tok, err := c.PushIDToken("gone@demo.iam.gserviceaccount.com", "aud"); err != nil || tok == "" {
		t.Errorf("no directory: %q, %v", tok, err)
	}
}
