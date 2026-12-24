package metadata

import (
	"encoding/json"
	"strings"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/resource"
)

// KeyFileAccount is the account a service account key file names, when
// the key is one this instance holds and may be used (#2111): the ADC
// fixture's own key, or a live, enabled key of a live account in the
// directory whose private key the file carries. The Docker registry's
// _json_key and _json_key_base64 logins present a key file this way, as
// Artifact Registry documents.
func (c *Credentials) KeyFileAccount(keyJSON []byte, now time.Time) (string, bool) {
	email, _, ok := c.KeyFileIdentity(keyJSON, now)
	return email, ok
}

// KeyFileIdentity is KeyFileAccount, and whether the key is the instance's
// own identity (#3402): the ADC fixture's key, which only the instance
// holds. A directory account's key is never the owner's, and one of an
// account with the owner's ID names nobody.
func (c *Credentials) KeyFileIdentity(keyJSON []byte, now time.Time) (email string, owner, ok bool) {
	var f struct {
		Type         string `json:"type"`
		PrivateKey   string `json:"private_key"`
		PrivateKeyID string `json:"private_key_id"`
		ClientEmail  string `json:"client_email"`
	}
	if json.Unmarshal(keyJSON, &f) != nil || f.Type != "service_account" || f.ClientEmail == "" {
		return "", false, false
	}
	key, err := parseKey([]byte(f.PrivateKey))
	if err != nil {
		return "", false, false
	}
	if c.PrivateKey != nil && key.PublicKey.Equal(&c.PrivateKey.PublicKey) {
		ok := strings.EqualFold(f.ClientEmail, c.Email)
		return c.Email, ok, ok
	}
	d := c.directory()
	if d == nil || f.PrivateKeyID == "" {
		return "", false, false
	}
	pub, email, known, usable := d.Key(f.PrivateKeyID, now)
	if !known || !usable || !pub.Equal(&key.PublicKey) || !strings.EqualFold(email, f.ClientEmail) || resource.IsOwnerServiceAccountEmail(email) {
		return "", false, false
	}
	return email, false, true
}

// MintAccessTokenForKeyFile mints a token for the account a key file
// KeyFileIdentity accepts names: the owner's (MintOwnerAccessToken) for
// the ADC fixture's key, the account's for a directory key.
func (c *Credentials) MintAccessTokenForKeyFile(keyJSON []byte, ttl time.Duration, now time.Time) (tok, email string, ok bool) {
	email, owner, ok := c.KeyFileIdentity(keyJSON, now)
	switch {
	case !ok:
		return "", "", false
	case owner:
		return c.MintOwnerAccessToken(ttl), email, true
	}
	return c.MintAccessTokenFor(email, ttl), email, true
}
