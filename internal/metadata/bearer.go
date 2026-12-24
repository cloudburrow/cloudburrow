package metadata

import (
	"encoding/base64"
	"encoding/json"
	"strings"
	"time"
)

// Bearer credentials a service that authenticates its callers accepts
// (#3385): what Google accepts as an `Authorization: Bearer` credential,
// limited to what this instance issued.
//
//   - an access token this instance minted and that is still live (the token
//     endpoint's, the metadata server's, IAM Credentials'), found by its
//     SHA-256 in the log of minted tokens (issued.go);
//   - a self-signed JWT, which Google's APIs accept from a service account in
//     place of an access token, and which the official gRPC clients send for
//     a service_account ADC file (google-cloud-go's EnableJwtWithScope,
//     google-gax's self-signed JWT): signed with a key this instance holds,
//     the ADC fixture's (credentials-key.pem) or a service account key the
//     IAM API here created, naming that key's own account as both iss and
//     sub, and not expired.
//
// An identity token is not a bearer credential for an API (its iss is
// https://accounts.google.com, not an account), nor is anything Google
// issued, nor a string such as "owner".

// BearerAccount is the account a bearer credential names when this instance
// accepts it, and whether it does.
func (c *Credentials) BearerAccount(tok string, now time.Time) (string, bool) {
	if c == nil {
		return "", false
	}
	tok = strings.TrimSpace(tok)
	if tok == "" {
		return "", false
	}
	if email, ok := c.tokenAccount(tok, now); ok {
		return email, true
	}
	return c.selfSignedJWTAccount(tok, now)
}

// selfSignedJWTAccount is the account a self-signed JWT names when a key
// this instance holds signed it as that account.
func (c *Credentials) selfSignedJWTAccount(tok string, now time.Time) (string, bool) {
	parts := strings.Split(tok, ".")
	if len(parts) != 3 {
		return "", false
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return "", false
	}
	var claims struct {
		Iss string `json:"iss"`
		Sub string `json:"sub"`
		Exp int64  `json:"exp"`
	}
	if json.Unmarshal(payload, &claims) != nil || claims.Exp == 0 || now.Unix() >= claims.Exp {
		return "", false
	}
	// A self-signed JWT names its own account twice (Google's "Addendum:
	// Service account authorization without OAuth"); anything else, such
	// as an identity token, is not one.
	if !strings.Contains(claims.Iss, "@") || (claims.Sub != "" && !strings.EqualFold(claims.Sub, claims.Iss)) {
		return "", false
	}
	email, refuse := c.assertionAccountChecked(tok)
	if refuse || email == "" || !strings.EqualFold(email, claims.Iss) {
		return "", false
	}
	return email, true
}

// BearerOwner reports whether a bearer credential BearerAccount accepts is
// the instance's own identity (#3402): an access token minted as the
// owner's (TokenOwner), or a self-signed JWT signed with the instance's
// key naming the instance's account. It is decided by the credential,
// never by the email it names.
func (c *Credentials) BearerOwner(tok string, now time.Time) bool {
	if c == nil {
		return false
	}
	tok = strings.TrimSpace(tok)
	if tok == "" {
		return false
	}
	if _, ok := c.tokenAccount(tok, now); ok {
		return c.TokenOwner(tok, now)
	}
	email, ok := c.selfSignedJWTAccount(tok, now)
	if !ok {
		return false
	}
	_, owner, refuse := c.assertionIdentity(tok)
	return owner && !refuse && strings.EqualFold(email, c.Email)
}
