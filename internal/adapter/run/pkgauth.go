package run

import (
	"context"
	"crypto/sha256"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/apiauth"
	"github.com/cloudburrow/cloudburrow/internal/apierror"
	"github.com/cloudburrow/cloudburrow/internal/registry"
)

// The credential of Artifact Registry's package formats and Secure Source
// Manager's git URLs (#3413). Google's need one, unless the repository is
// public, and take it where each client sends it
// (https://docs.cloud.google.com/artifact-registry/docs/python/authentication,
// .../nodejs/authentication, .../java/authentication, .../go/authentication,
// .../os-packages/debian/configure, .../os-packages/rpm/configure and
// https://docs.cloud.google.com/secure-source-manager/docs/clone-repository,
// re-read 2026-12-24): an OAuth access token as a Bearer credential (npm's
// _authToken, the apt and yum plugins, git's credential helper over
// http.extraHeader), or Basic credentials whose username is
// oauth2accesstoken and whose password is the token (pip's keyring, Maven's
// and Go's credential helpers, git's helper), or _json_key or
// _json_key_base64 with a service account key as the password.
//
// Here the credential is one this instance issued: an access token or
// self-signed JWT apiauth accepts, a key file the instance holds (the
// registry's login checks it, registry.Auth.Login), or, for git, a
// Developer Connect link token (developerconnecttokens.go). A request with
// none is allUsers: it may read a repository whose policy grants allUsers
// the read permission (artifactregistry.repositories.downloadArtifacts,
// securesourcemanager.repositories.fetch), decided by the one evaluator
// whatever --iam-enforcement, as Google's public repositories are read;
// any other is Google's 401, with the challenge each client acts on.

// Read permissions an anonymous request is checked for.
const (
	ssmFetchPermission = "securesourcemanager.repositories.fetch"
	arService          = "artifactregistry.googleapis.com"
	ssmService         = "securesourcemanager.googleapis.com"
)

// AnonymousHolds reports whether allUsers holds permission on resource in
// service (a googleapis.com name), as the instance's IAM evaluator decides
// it whatever the enforcement.
type AnonymousHolds func(ctx context.Context, service, permission, resource string) bool

var anonymousHolds atomic.Pointer[AnonymousHolds]

// UseAnonymousHolds sets the check of an anonymous read; nil allows none.
func UseAnonymousHolds(fn AnonymousHolds) {
	if fn == nil {
		anonymousHolds.Store(nil)
		return
	}
	anonymousHolds.Store(&fn)
}

func anonymousMayRead(ctx context.Context, service, permission, resource string) bool {
	fn := anonymousHolds.Load()
	return fn != nil && resource != "" && (*fn)(ctx, service, permission, resource)
}

// keyLogins keeps, for a while, that a key file's Basic credentials logged
// in, so a client sending them with every request (pip, Maven) does not
// have a token minted for each. A key is never revoked sooner than a
// token it was minted lives, so a minute accepts nothing the login would
// refuse but a key deleted in the last minute.
var keyLogins = struct {
	sync.Mutex
	m map[[32]byte]time.Time
}{m: map[[32]byte]time.Time{}}

const keyLoginKeep = time.Minute

// keyLogin reports whether a _json_key or _json_key_base64 login with
// password succeeds: the registry's login, which accepts a key the
// instance holds.
func keyLogin(user, password string) bool {
	sum := sha256.Sum256([]byte(user + "\x00" + password))
	keyLogins.Lock()
	at, ok := keyLogins.m[sum]
	keyLogins.Unlock()
	if ok && time.Since(at) < keyLoginKeep {
		return true
	}
	a := registryAuth.Load()
	if a == nil || a.Login == nil {
		return false
	}
	if _, err := a.Login(user, password); err != nil {
		return false
	}
	keyLogins.Lock()
	if len(keyLogins.m) > 1024 {
		keyLogins.m = map[[32]byte]time.Time{}
	}
	keyLogins.m[sum] = time.Now()
	keyLogins.Unlock()
	return true
}

// formatCredential reports whether r presents a credential (present) and
// whether the instance accepts it (ok). linkTokens accepts a Developer
// Connect link token too, which checkLinkToken then scopes.
func formatCredential(r *http.Request, linkTokens bool) (present, ok bool) {
	accepts := func(tok string) bool {
		tok = strings.TrimSpace(tok)
		if linkTokens && strings.HasPrefix(tok, dcTokenPrefix) {
			_, found := linkTokenAccount(tok)
			return found
		}
		return apiauth.Accepts(r.Context(), tok)
	}
	if user, password, basic := r.BasicAuth(); basic {
		if _, isKey := registry.KeyCredential(user, ""); isKey {
			return true, keyLogin(user, password)
		}
		// oauth2accesstoken (or a credential helper's username, or git's)
		// and an access token as the password.
		return true, accepts(password)
	}
	values := apiauth.Authorization(r)
	tok, present := apiauth.BearerOf(values)
	if !present {
		return false, false
	}
	return true, tok != "" && accepts(tok)
}

// isRead reports a request that reads.
func isRead(r *http.Request) bool { return r.Method == http.MethodGet || r.Method == http.MethodHead }

// refuseFormat answers Google's 401 for a format request: missing when it
// presented no credential, else invalid, with the challenge the format's
// clients act on: Basic for pip, Maven, Go, apt, yum, KFP and git, whose
// clients send Basic credentials only when asked, and Bearer beside it
// for the clients that send a token (UNVERIFIED: Google's pages give no
// challenge, re-read 2026-12-24).
func refuseFormat(w http.ResponseWriter, service, realm string, present bool) {
	h := w.Header()
	h.Set("WWW-Authenticate", `Basic realm="`+realm+`"`)
	h.Add("WWW-Authenticate", `Bearer realm="https://accounts.google.com/"`)
	if present {
		apierror.WriteJSON(w, apiauth.Invalid())
		return
	}
	apierror.WriteJSON(w, apiauth.Missing(service, ""))
}

// packageAllowed checks a package format request's credential, answering
// a refusal and returning false, or returning true. repo is the
// repository's name, "" when it names none this instance holds (which
// allUsers can never read).
func packageAllowed(w http.ResponseWriter, r *http.Request, repo string) bool {
	present, ok := formatCredential(r, false)
	switch {
	case ok:
		return true
	case !present && isRead(r) && anonymousMayRead(r.Context(), arService, registry.PermissionDownload, repo):
		return true
	}
	refuseFormat(w, arService, "Artifact Registry", present)
	return false
}

// gitAllowed is packageAllowed for a Secure Source Manager git request:
// fetches alone may be anonymous, of a repository allUsers may fetch.
func gitAllowed(w http.ResponseWriter, r *http.Request, repo string) bool {
	present, ok := formatCredential(r, true)
	switch {
	case ok:
		return true
	case !present && !isGitWrite(r) && anonymousMayRead(r.Context(), ssmService, ssmFetchPermission, repo):
		return true
	}
	refuseFormat(w, ssmService, "Secure Source Manager", present)
	return false
}
