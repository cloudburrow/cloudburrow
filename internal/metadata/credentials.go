// Package metadata serves a local GCE metadata server and the credentials
// that point Google tooling at CloudBurrow.
//
// Nothing here is a security boundary. CloudBurrow performs no authentication:
// every adapter serves any caller, and these credentials exist so that tools
// which *insist* on having credentials — gcloud, Terraform, the Google SDKs —
// can be run offline without a real Google account. A token minted here is
// accepted by CloudBurrow because CloudBurrow accepts everything, not because
// it was verified, with one exception: Memorystore's IAM auth checks a token
// against the ones minted here (issued.go, #1614). See docs/credentials.md.
package metadata

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/resource"
)

// CredentialsFileName is the ADC fixture CloudBurrow writes.
const CredentialsFileName = "credentials.json"

// KeyFileName is the private key backing the fixture.
const KeyFileName = "credentials-key.pem"

// ServiceAccountEmail returns the account name the fixture presents.
//
// The domain is the real one because clients parse and sometimes validate its
// shape; the local part says plainly where it came from. The IAM API keeps
// that ID for it in every project (#3402), so no user-created account has
// this email.
func ServiceAccountEmail(project string) string {
	return resource.OwnerServiceAccountID + "@" + project + ".iam.gserviceaccount.com"
}

// Credentials is a locally generated service-account identity.
type Credentials struct {
	Project    string
	Email      string
	PrivateKey *rsa.PrivateKey
	KeyID      string
	// TokenURI is where a client exchanges a signed assertion for a token.
	// It points at CloudBurrow's own endpoint, so nothing leaves the machine.
	TokenURI string

	// log is the minted access tokens (issued.go).
	issuedOnce sync.Once
	log        *issuedLog
	// sessions are the console terminal sessions' refresh tokens
	// (sessions.go).
	sessionsOnce sync.Once
	sessions     *sessionStore

	// dir is the IAM service accounts (serviceaccounts.go), nil until set.
	dirMu sync.Mutex
	dir   ServiceAccountDirectory
	// fed is the workload identity pools the STS exchanges against
	// (#1941, sts.go).
	fed FederationDirectory

	// hostKeyBytes is the metadata server's key (hostkey.go, #3388).
	hostKeyOnce  sync.Once
	hostKeyBytes []byte
}

// adcFile is the JSON layout Google's clients expect for a service account.
type adcFile struct {
	Type                string `json:"type"`
	ProjectID           string `json:"project_id"`
	PrivateKeyID        string `json:"private_key_id"`
	PrivateKey          string `json:"private_key"`
	ClientEmail         string `json:"client_email"`
	ClientID            string `json:"client_id"`
	AuthURI             string `json:"auth_uri"`
	TokenURI            string `json:"token_uri"`
	AuthProviderCertURL string `json:"auth_provider_x509_cert_url"`
	ClientCertURL       string `json:"client_x509_cert_url"`
	// Comment is not part of the format. It is included so that anyone who
	// opens the file — or finds it in a repository by accident — sees
	// immediately that it grants nothing.
	Comment string `json:"_cloudburrow"`
}

// LoadOrCreate returns the instance's credentials, generating them on first
// use.
//
// The key is persisted rather than regenerated per run: a fixture whose key
// changed on every `up` would invalidate any client that had already read it,
// and the resulting failure ("invalid signature") points nowhere useful.
func LoadOrCreate(dir, project, tokenURI string) (*Credentials, error) {
	keyPath := filepath.Join(dir, KeyFileName)

	if pemBytes, err := os.ReadFile(keyPath); err == nil {
		key, err := parseKey(pemBytes)
		if err != nil {
			return nil, fmt.Errorf("read %s: %w", keyPath, err)
		}
		c := newCredentials(project, key, tokenURI)
		c.log = newIssuedLog(dir)
		return c, c.useHostKey(dir)
	} else if !os.IsNotExist(err) {
		return nil, fmt.Errorf("read %s: %w", keyPath, err)
	}

	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		return nil, fmt.Errorf("generate credentials key: %w", err)
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("create credentials directory: %w", err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return nil, fmt.Errorf("encode credentials key: %w", err)
	}
	pemBytes := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})
	// 0600 even though the key authorises nothing: a key file that is
	// world-readable teaches the wrong habit.
	if err := os.WriteFile(keyPath, pemBytes, 0o600); err != nil {
		return nil, fmt.Errorf("write credentials key: %w", err)
	}
	c := newCredentials(project, key, tokenURI)
	c.log = newIssuedLog(dir)
	return c, c.useHostKey(dir)
}

// useHostKey reads (or makes) the instance's metadata key in dir and makes
// it the one this process derives account host labels with (#3388).
func (c *Credentials) useHostKey(dir string) error {
	k, err := loadOrCreateHostKey(dir)
	if err != nil {
		return err
	}
	c.hostKeyOnce.Do(func() { c.hostKeyBytes = k })
	setAccountHostKey(k)
	return nil
}

func newCredentials(project string, key *rsa.PrivateKey, tokenURI string) *Credentials {
	return &Credentials{
		Project:    project,
		Email:      ServiceAccountEmail(project),
		PrivateKey: key,
		KeyID:      keyID(key),
		TokenURI:   tokenURI,
	}
}

func parseKey(pemBytes []byte) (*rsa.PrivateKey, error) {
	block, _ := pem.Decode(pemBytes)
	if block == nil {
		return nil, fmt.Errorf("no PEM block found")
	}
	parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("parse private key: %w", err)
	}
	key, ok := parsed.(*rsa.PrivateKey)
	if !ok {
		return nil, fmt.Errorf("key is %T, want an RSA key", parsed)
	}
	return key, nil
}

// keyID derives a stable identifier from the public key, so the same key
// always reports the same kid.
func keyID(key *rsa.PrivateKey) string {
	der, err := x509.MarshalPKIXPublicKey(&key.PublicKey)
	if err != nil {
		// Marshalling an RSA public key cannot fail; a fixed identifier is
		// still better than a panic in a development tool.
		return "cloudburrow-local"
	}
	sum := sha256.Sum256(der)
	return fmt.Sprintf("%x", sum[:8])
}

// WriteADC writes the application default credentials fixture and returns its
// path.
func (c *Credentials) WriteADC(dir string) (string, error) {
	der, err := x509.MarshalPKCS8PrivateKey(c.PrivateKey)
	if err != nil {
		return "", fmt.Errorf("encode credentials key: %w", err)
	}
	keyPEM := string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))

	body, err := json.MarshalIndent(adcFile{
		Type:         "service_account",
		ProjectID:    c.Project,
		PrivateKeyID: c.KeyID,
		PrivateKey:   keyPEM,
		ClientEmail:  c.Email,
		ClientID:     "000000000000000000000",
		AuthURI:      c.TokenURI,
		TokenURI:     c.TokenURI,
		// The cert URLs point at CloudBurrow too, so a client that fetches
		// them to verify a token does not reach out to Google.
		AuthProviderCertURL: strings.TrimSuffix(c.TokenURI, "/token") + "/certs",
		ClientCertURL:       strings.TrimSuffix(c.TokenURI, "/token") + "/certs",
		Comment: "Generated by CloudBurrow for local development. This key authorises " +
			"nothing: it is accepted only by a local CloudBurrow instance, which " +
			"performs no authentication at all.",
	}, "", "  ")
	if err != nil {
		return "", fmt.Errorf("encode credentials: %w", err)
	}

	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", fmt.Errorf("create credentials directory: %w", err)
	}
	path := filepath.Join(dir, CredentialsFileName)
	if err := os.WriteFile(path, append(body, '\n'), 0o600); err != nil {
		return "", fmt.Errorf("write credentials: %w", err)
	}
	return path, nil
}

// GcloudCredentialFileName is the credential gcloud-setup's configuration
// names as auth/credential_file_override (#2303).
const GcloudCredentialFileName = "gcloud-credentials.json"

// The OAuth client of the gcloud credential. Neither is Google's: the
// credential is refreshed only at this instance's token endpoint.
const (
	GcloudClientID     = "cloudburrow-local-gcloud.apps.googleusercontent.com"
	gcloudClientSecret = "cloudburrow-local-not-a-secret"
)

// gcloudFile is the authorized_user layout gcloud reads from
// auth/credential_file_override, as `gcloud auth application-default
// login` writes it.
type gcloudFile struct {
	Type         string `json:"type"`
	ClientID     string `json:"client_id"`
	ClientSecret string `json:"client_secret"`
	RefreshToken string `json:"refresh_token"`
	TokenURI     string `json:"token_uri"`
	Comment      string `json:"_cloudburrow"`
}

// GcloudRefreshToken is the refresh token of the gcloud credential: derived
// from the instance's key, so it is stable across `up`s, and answered by
// this instance's token endpoint with a token for the instance's own
// account (Email), the account the service_account fixture's assertion
// names.
func (c *Credentials) GcloudRefreshToken() string {
	der, err := x509.MarshalPKCS8PrivateKey(c.PrivateKey)
	if err != nil {
		der = []byte(c.KeyID)
	}
	sum := sha256.Sum256(append([]byte("cloudburrow gcloud refresh token\x00"), der...))
	return "1//cbl-" + base64.RawURLEncoding.EncodeToString(sum[:])
}

// WriteGcloudCredential writes gcloud's credential and returns its path.
//
// It is an authorized_user credential, not the service_account fixture,
// because of the Regional Access Boundary lookup (#2303): with a service
// account loaded, the google-auth that gcloud 593.0.0 bundles (2.62.0)
// looks up the account's boundary at
// iamcredentials.googleapis.com/v1/projects/-/serviceAccounts/EMAIL/allowedLocations
// after each refresh, a host built from the constant googleapis.com
// (_regional_access_boundary_utils._get_domain) that no gcloud property or
// variable moves, and that version reads no switch that turns it off.
// google.oauth2.credentials.Credentials, which gcloud loads for an
// authorized_user file, never looks up
// (_is_regional_access_boundary_lookup_required is False). gcloud
// refreshes it at auth/token_host (store.py _LoadFromFileOverride,
// GetDefaultTokenUri), which gcloud-setup sets to this instance.
func (c *Credentials) WriteGcloudCredential(dir string) (string, error) {
	body, err := json.MarshalIndent(gcloudFile{
		Type:         "authorized_user",
		ClientID:     GcloudClientID,
		ClientSecret: gcloudClientSecret,
		RefreshToken: c.GcloudRefreshToken(),
		TokenURI:     c.TokenURI,
		Comment: "Generated by CloudBurrow for gcloud against a local instance. This refresh token " +
			"authorises nothing: only this CloudBurrow instance's token endpoint answers it, with a " +
			"token for " + c.Email + ".",
	}, "", "  ")
	if err != nil {
		return "", fmt.Errorf("encode gcloud credential: %w", err)
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", fmt.Errorf("create credentials directory: %w", err)
	}
	path := filepath.Join(dir, GcloudCredentialFileName)
	if err := os.WriteFile(path, append(body, '\n'), 0o600); err != nil {
		return "", fmt.Errorf("write gcloud credential: %w", err)
	}
	return path, nil
}

// MintAccessToken returns an opaque bearer token, not recorded: a token
// handed to a client goes through MintAccessTokenFor (issued.go).
//
// It is deliberately not a JWT: an access token is opaque on Google too, and
// making it look verifiable would invite someone to try to verify it.
func (c *Credentials) MintAccessToken() string {
	var b [24]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "cloudburrow-local-token"
	}
	return "cbl_" + base64.RawURLEncoding.EncodeToString(b[:])
}

// MintIDToken returns an RS256 JWT for the given audience.
//
// It is signed with the instance's own key, so it is internally consistent and
// structurally valid. It will **not** verify against Google's public
// certificates, because it was not issued by Google — see
// docs/compatibility.md.
func (c *Credentials) MintIDToken(audience string, now time.Time, ttl time.Duration) (string, error) {
	return c.MintIDTokenFor(c.Email, audience, now, ttl)
}

// MintIDTokenFor is MintIDToken naming email rather than the instance's own
// account: the identity token a Cloud Run workload gets names the service
// account it runs as (#1388). It is signed with the same key, so it
// verifies against /certs as the instance's own does.
func (c *Credentials) MintIDTokenFor(email, audience string, now time.Time, ttl time.Duration) (string, error) {
	return c.MintIDTokenWithClaims(email, audience, nil, now, ttl)
}

// MintIDTokenWithClaims is MintIDTokenFor with extra claims: a Compute
// Engine VM's identity token in format=full carries
// google.compute_engine (#2177).
func (c *Credentials) MintIDTokenWithClaims(email, audience string, extra map[string]any, now time.Time, ttl time.Duration) (string, error) {
	header := map[string]any{"alg": "RS256", "typ": "JWT", "kid": c.KeyID}
	claims := map[string]any{
		"iss":            "https://accounts.google.com",
		"aud":            audience,
		"sub":            "000000000000000000000",
		"email":          email,
		"email_verified": true,
		"iat":            now.Unix(),
		"exp":            now.Add(ttl).Unix(),
		// Named so that anything logging the token makes its origin obvious.
		"cloudburrow": "local-development-token",
	}
	for k, v := range extra {
		if _, set := claims[k]; !set {
			claims[k] = v
		}
	}

	signingInput, err := joinSegments(header, claims)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256([]byte(signingInput))
	sig, err := rsa.SignPKCS1v15(rand.Reader, c.PrivateKey, cryptoSHA256, sum[:])
	if err != nil {
		return "", fmt.Errorf("sign id token: %w", err)
	}
	return signingInput + "." + base64.RawURLEncoding.EncodeToString(sig), nil
}

// MintIDTokenClaims is an identity token of the given claims (aud, sub,
// azp, email, google, ...), with iss, iat and exp set, signed with the
// instance's key, so it verifies against /certs as MintIDTokenFor's does:
// a Compute Engine metadata server's identity token, whose claims follow
// its format parameter (#2198).
func (c *Credentials) MintIDTokenClaims(claims map[string]any, now time.Time, ttl time.Duration) (string, error) {
	header := map[string]any{"alg": "RS256", "typ": "JWT", "kid": c.KeyID}
	all := map[string]any{"iss": "https://accounts.google.com", "iat": now.Unix(), "exp": now.Add(ttl).Unix(),
		"cloudburrow": "local-development-token"}
	for k, v := range claims {
		all[k] = v
	}
	signingInput, err := joinSegments(header, all)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256([]byte(signingInput))
	sig, err := rsa.SignPKCS1v15(rand.Reader, c.PrivateKey, cryptoSHA256, sum[:])
	if err != nil {
		return "", fmt.Errorf("sign id token: %w", err)
	}
	return signingInput + "." + base64.RawURLEncoding.EncodeToString(sig), nil
}

func joinSegments(header, claims map[string]any) (string, error) {
	h, err := json.Marshal(header)
	if err != nil {
		return "", fmt.Errorf("encode token header: %w", err)
	}
	c, err := json.Marshal(claims)
	if err != nil {
		return "", fmt.Errorf("encode token claims: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(h) + "." +
		base64.RawURLEncoding.EncodeToString(c), nil
}

// JWKS renders the public key as a JSON Web Key Set, so a client configured
// to fetch certificates from this instance gets a usable answer rather than
// reaching out to Google.
func (c *Credentials) JWKS() ([]byte, error) {
	pub := c.PrivateKey.PublicKey
	n := base64.RawURLEncoding.EncodeToString(pub.N.Bytes())
	e := base64.RawURLEncoding.EncodeToString(bigEndian(pub.E))
	return json.MarshalIndent(map[string]any{
		"keys": []map[string]string{{
			"kty": "RSA", "alg": "RS256", "use": "sig",
			"kid": c.KeyID, "n": n, "e": e,
		}},
	}, "", "  ")
}

func bigEndian(v int) []byte {
	var out []byte
	for v > 0 {
		out = append([]byte{byte(v & 0xff)}, out...)
		v >>= 8
	}
	if len(out) == 0 {
		return []byte{0}
	}
	return out
}

// IDTokenClaims verifies an ID token this instance signed (MintIDToken,
// MintIDTokenFor, IAM Credentials' generateIdToken, the metadata server's
// identity endpoint) and is its email and audience; ok is false for one it
// did not sign, one that has expired, or one with no email (#1879: Cloud
// Run's invoke check names the caller by it).
func (c *Credentials) IDTokenClaims(tok string, now time.Time) (email, audience string, ok bool) {
	parts := strings.Split(tok, ".")
	if len(parts) != 3 {
		return "", "", false
	}
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		return "", "", false
	}
	sum := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if rsa.VerifyPKCS1v15(&c.PrivateKey.PublicKey, cryptoSHA256, sum[:], sig) != nil {
		return "", "", false
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return "", "", false
	}
	var claims struct {
		Iss   string `json:"iss"`
		Aud   string `json:"aud"`
		Email string `json:"email"`
		Exp   int64  `json:"exp"`
	}
	if json.Unmarshal(payload, &claims) != nil || claims.Email == "" || claims.Aud == "" ||
		claims.Iss != "https://accounts.google.com" || now.Unix() >= claims.Exp {
		return "", "", false
	}
	return claims.Email, claims.Aud, true
}
