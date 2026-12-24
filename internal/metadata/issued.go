package metadata

import (
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/resource"
)

// Issued access tokens (#1614). An access token stays opaque, as Google's
// is, but the instance remembers each one it mints, by its SHA-256 only,
// with the account it was minted for and when it expires, so a service
// that must check a token CloudBurrow issued can: Memorystore's IAM auth
// (redisadmin's iamauth.go) gives its nodes the hashes of the live tokens
// of the principals granted the connect role, and a client's AUTH with any
// other string is refused, as Google refuses a token it did not issue.
//
// The log is kept in IssuedFileName beside the key, so a token a client
// cached keeps working across `stop` and `up` until it expires, as a Google
// token outlives a restart of the service it is sent to. Nothing else
// authenticates with it: every other adapter still serves any caller
// (ADR-0004).

// IssuedFileName is the log of minted access tokens' hashes.
const IssuedFileName = "issued-tokens.json"

// IssuedToken is one minted access token, as the log keeps it.
type IssuedToken struct {
	// Hash is the token's SHA-256, in hex: what a Valkey ACL password
	// given as #<hash> is.
	Hash string `json:"hash"`
	// Email is the account it was minted for; "" when the request named
	// none CloudBurrow could check (a refresh token, an assertion not
	// signed by this instance's key).
	Email   string    `json:"email,omitempty"`
	Expires time.Time `json:"expires"`
	// Issued is when it was minted (#2056: a workforce subject's revoked
	// sessions); zero in a log written before it was kept.
	Issued time.Time `json:"issued,omitempty"`
	// Scopes are the OAuth scopes it was minted with (#2179: a Compute
	// Engine VM's token carries its access scopes); nil is a token whose
	// scopes are not limited.
	Scopes []string `json:"scopes,omitempty"`
	// Owner is set on a token minted for the instance's own identity
	// (#3402), by the paths that mint for it alone (MintOwnerAccessToken):
	// the ADC fixture's assertion, gcloud-setup's refresh token, IAM
	// Credentials for the instance's account. Owner rights are decided by
	// it, never by the email: a token minted for any account that merely
	// has the owner's email is not the owner's, and names nobody.
	Owner bool `json:"owner,omitempty"`
	// Service is set on a token minted for one of the instance's own
	// service pods (a front, #3413), as Google's service agents act for
	// a service: it names the pod's account, every API accepts it, and the
	// fronts that check a minted token's own roles (BigQuery's) serve it
	// as the instance's account, as
	// they served the fronts' calls before they presented a credential.
	// The front has already checked the user's rights where Google's
	// service checks them (Pub/Sub's export subscriptions, #1998).
	Service bool `json:"service,omitempty"`
	// V is the log format: 1 from #3402 on. A token logged by an earlier
	// release (0) has no Owner flag; one for the owner's email is taken
	// as the owner's (it was minted when only the instance could have
	// that email, or by a colliding account that up revokes:
	// RevokeLegacyOwnerTokens).
	V int `json:"v,omitempty"`
}

// issuedLogVersion is the V of a token logged by this release.
const issuedLogVersion = 1

// issuedLog is the instance's minted tokens.
type issuedLog struct {
	mu     sync.Mutex
	path   string
	tokens map[string]IssuedToken
	hooks  []func(IssuedToken)
}

func newIssuedLog(dir string) *issuedLog {
	l := &issuedLog{tokens: map[string]IssuedToken{}}
	if dir == "" {
		return l
	}
	l.path = filepath.Join(dir, IssuedFileName)
	if b, err := os.ReadFile(l.path); err == nil {
		var list []IssuedToken
		if json.Unmarshal(b, &list) == nil {
			now := time.Now()
			for _, t := range list {
				if t.Expires.After(now) {
					l.tokens[t.Hash] = t
				}
			}
		}
	}
	return l
}

// TokenHash is a token's SHA-256 in hex.
func TokenHash(tok string) string {
	sum := sha256.Sum256([]byte(tok))
	return hex.EncodeToString(sum[:])
}

// issued returns c's log, made on first use for credentials built
// without LoadOrCreate.
func (c *Credentials) issued() *issuedLog {
	c.issuedOnce.Do(func() {
		if c.log == nil {
			c.log = newIssuedLog("")
		}
	})
	return c.log
}

// record keeps a minted token and tells every hook, before the token is
// handed out, so a service that checks it already knows it when the
// client first sends it.
func (l *issuedLog) record(tok, email string, owner bool, ttl time.Duration, scopes ...string) {
	l.recordThen(tok, email, owner, ttl, scopes...)()
}

// recordThen keeps a minted token as record does, and returns the call
// that tells the hooks, for a caller that must first release a lock a
// hook may take.
func (l *issuedLog) recordThen(tok, email string, owner bool, ttl time.Duration, scopes ...string) (notify func()) {
	return l.recordToken(tok, IssuedToken{Email: email, Owner: owner, Scopes: scopes}, ttl)
}

// recordToken keeps tok as it describes, minted now for ttl, and returns
// the call that tells the hooks.
func (l *issuedLog) recordToken(tok string, it IssuedToken, ttl time.Duration) (notify func()) {
	issued := time.Now()
	it.Hash, it.Expires, it.Issued, it.V = TokenHash(tok), issued.Add(ttl), issued, issuedLogVersion
	l.mu.Lock()
	now := time.Now()
	for h, t := range l.tokens {
		if !t.Expires.After(now) {
			delete(l.tokens, h)
		}
	}
	l.tokens[it.Hash] = it
	l.saveLocked()
	hooks := append([]func(IssuedToken){}, l.hooks...)
	l.mu.Unlock()
	return func() {
		for _, h := range hooks {
			h(it)
		}
	}
}

// saveLocked writes the log to its file, when it has one.
func (l *issuedLog) saveLocked() {
	if l.path == "" {
		return
	}
	list := make([]IssuedToken, 0, len(l.tokens))
	for _, t := range l.tokens {
		list = append(list, t)
	}
	sort.Slice(list, func(i, j int) bool { return list[i].Hash < list[j].Hash })
	if b, err := json.Marshal(list); err == nil {
		// Hashes only: the file lets nobody recover a token.
		_ = os.WriteFile(l.path, b, 0o600)
	}
}

// RevokeLegacyOwnerTokens drops the tokens an earlier release logged
// (#3402) for an email with the owner account's ID, and returns how many:
// such a release minted the owner's email to an account a user created
// with that ID as well as to the instance, and the log cannot tell which
// was which. `up` calls it when the state holds such an account; the
// instance's own clients mint a new token on their next refresh.
func (c *Credentials) RevokeLegacyOwnerTokens() int {
	l := c.issued()
	l.mu.Lock()
	defer l.mu.Unlock()
	n := 0
	for h, t := range l.tokens {
		if t.V == 0 && resource.IsOwnerServiceAccountEmail(t.Email) {
			delete(l.tokens, h)
			n++
		}
	}
	if n > 0 {
		l.saveLocked()
	}
	return n
}

// LiveTokens are the minted access tokens that have not expired at now.
func (c *Credentials) LiveTokens(now time.Time) []IssuedToken {
	l := c.issued()
	l.mu.Lock()
	defer l.mu.Unlock()
	out := make([]IssuedToken, 0, len(l.tokens))
	for _, t := range l.tokens {
		if t.Expires.After(now) {
			out = append(out, t)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Hash < out[j].Hash })
	return out
}

// OnIssue calls f with every access token minted from now on, before it is
// returned to the client that asked for it.
func (c *Credentials) OnIssue(f func(IssuedToken)) {
	l := c.issued()
	l.mu.Lock()
	l.hooks = append(l.hooks, f)
	l.mu.Unlock()
}

// MintAccessTokenFor returns an opaque bearer token for email, valid for
// ttl, and records it. It is never the owner's (#3402), whatever email
// names: a token for the instance's own identity is MintOwnerAccessToken's,
// and one for an email with the owner account's ID minted here names
// nobody (tokenAccount).
func (c *Credentials) MintAccessTokenFor(email string, ttl time.Duration) string {
	tok := c.MintAccessToken()
	c.issued().record(tok, email, false, ttl)
	return tok
}

// MintServiceAccessTokenFor is MintAccessTokenFor for one of the
// instance's own service pods (IssuedToken.Service, #3413).
func (c *Credentials) MintServiceAccessTokenFor(email string, ttl time.Duration) string {
	tok := c.MintAccessToken()
	c.issued().recordToken(tok, IssuedToken{Email: email, Service: true}, ttl)()
	return tok
}

// MintOwnerAccessTokenThen is MintOwnerAccessToken, the OnIssue hooks
// told only when notify is called: a caller that keeps the token under a
// lock stores it and releases the lock first, since a hook may itself
// call an instance service with that same token (the BigQuery and
// Firestore fronts' token pushes do, #3413), which would otherwise wait
// on the lock for ever.
func (c *Credentials) MintOwnerAccessTokenThen(ttl time.Duration) (tok string, notify func()) {
	tok = c.MintAccessToken()
	return tok, c.issued().recordThen(tok, c.Email, true, ttl)
}

// MintOwnerAccessToken returns an access token for the instance's own
// identity (Email), valid for ttl, and records it as the owner's (#3402).
// Only a path that has already established the caller is the instance
// itself calls it: the token endpoint for the ADC fixture's assertion
// (signed with the instance's key) or gcloud-setup's refresh token, IAM
// Credentials for a caller that is already the owner, and the instance's
// own services.
func (c *Credentials) MintOwnerAccessToken(ttl time.Duration) string {
	tok := c.MintAccessToken()
	c.issued().record(tok, c.Email, true, ttl)
	return tok
}

// MintAccessTokenScoped is MintAccessTokenFor a token limited to scopes
// (#2179): with IAM enforcement on, a call no scope of the token covers is
// refused, as Google refuses it (ACCESS_TOKEN_SCOPE_INSUFFICIENT).
func (c *Credentials) MintAccessTokenScoped(email string, scopes []string, ttl time.Duration) string {
	tok := c.MintAccessToken()
	if len(scopes) == 0 {
		// A token with no scope covers nothing.
		scopes = []string{"openid"}
	}
	c.issued().record(tok, email, false, ttl, scopes...)
	return tok
}

// TokenScopes are the scopes a live token this instance minted carries,
// nil for one whose scopes are not limited; ok is false for a token it
// did not mint.
func (c *Credentials) TokenScopes(tok string, now time.Time) (scopes []string, ok bool) {
	h := TokenHash(tok)
	for _, t := range c.LiveTokens(now) {
		if t.Hash == h {
			return t.Scopes, true
		}
	}
	return nil, false
}

// assertionAccount is the account a JWT-bearer assertion names, when it is
// signed with this instance's key: its iss, the client_email of the ADC
// fixture that signed it. "" for anything else.
func (c *Credentials) assertionAccount(assertion string) string {
	email, _ := c.assertionAccountChecked(assertion)
	return email
}

// assertionAccountChecked is assertionAccount, and whether the assertion
// must be refused: it names a service account key (#1747) that is
// disabled, deleted, or of a disabled or deleted account, or that does not
// verify, or its iss is not the key's account.
func (c *Credentials) assertionAccountChecked(assertion string) (string, bool) {
	email, _, refuse := c.assertionIdentity(assertion)
	return email, refuse
}

// assertionIdentity is assertionAccountChecked, and whether the assertion
// is the instance's own identity (#3402): signed with the instance's key
// (the ADC fixture's, which only the instance holds) and naming the
// instance's account. An assertion signed with a service account's key is
// never the owner's, whatever its email.
func (c *Credentials) assertionIdentity(assertion string) (email string, owner, refuse bool) {
	parts := strings.Split(assertion, ".")
	if len(parts) != 3 {
		return "", false, false
	}
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		return "", false, false
	}
	sum := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if rsa.VerifyPKCS1v15(&c.PrivateKey.PublicKey, cryptoSHA256, sum[:], sig) != nil {
		email, refuse := c.serviceAccountAssertion(parts, sum[:], sig)
		return email, false, refuse
	}
	email = c.assertionClaims(parts[1])
	return email, email != "" && strings.EqualFold(email, c.Email), false
}

// serviceAccountAssertion checks an assertion signed with a service
// account's key, which its header's kid names.
func (c *Credentials) serviceAccountAssertion(parts []string, sum, sig []byte) (string, bool) {
	d := c.directory()
	if d == nil {
		return "", false
	}
	hb, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return "", false
	}
	var header struct {
		Kid string `json:"kid"`
	}
	if json.Unmarshal(hb, &header) != nil || header.Kid == "" {
		return "", false
	}
	pub, email, known, usable := d.Key(header.Kid, time.Now())
	if !known {
		return "", false
	}
	if !usable || rsa.VerifyPKCS1v15(pub, cryptoSHA256, sum, sig) != nil {
		return "", true
	}
	who := c.assertionClaims(parts[1])
	if who == "" {
		return "", true
	}
	if resource.IsOwnerServiceAccountEmail(email) {
		// An account with the owner's ID, which state from an earlier
		// release may hold (#3402), authenticates as nobody.
		return "", true
	}
	if !strings.EqualFold(who, email) {
		// A key may sign only as its own account; a subject naming
		// another (domain-wide delegation) is not modelled.
		return "", true
	}
	return email, false
}

// assertionClaims is the account a verified assertion's claims name, ""
// when it has expired.
func (c *Credentials) assertionClaims(segment string) string {
	parts := []string{"", segment}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return ""
	}
	var claims struct {
		Iss string `json:"iss"`
		Sub string `json:"sub"`
		Exp int64  `json:"exp"`
	}
	if json.Unmarshal(payload, &claims) != nil || (claims.Exp != 0 && time.Unix(claims.Exp, 0).Before(time.Now())) {
		return ""
	}
	if claims.Sub != "" && strings.Contains(claims.Sub, "@") {
		// A domain-wide delegation's subject is the account acted as.
		return claims.Sub
	}
	return claims.Iss
}
