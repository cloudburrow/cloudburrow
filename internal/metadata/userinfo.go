package metadata

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"
)

// The OpenID Connect userinfo endpoint (#2279), which Google's discovery
// document (https://accounts.google.com/.well-known/openid-configuration)
// names as https://openidconnect.googleapis.com/v1/userinfo. hashicorp/google
// asks it, at that literal URL, for the identity it logs under TF_LOG at
// DEBUG or TRACE (GetCurrentUserEmail, transport/config.go, 8.12.0);
// `cloudburrow terraform --intercept-hardcoded` sends that host here.
//
// Google answers a GET or POST carrying an access token (the Authorization
// header's bearer, or an access_token parameter) with the token's
// principal's claims, as its OpenID Connect documentation lists them
// ("Obtaining user profile information"): sub, its unique ID, always; and
// email and email_verified when the token carries the email scope
// (https://www.googleapis.com/auth/userinfo.email, or "email"). A service
// account has no profile, so name, picture and the rest are never there.
// A token it did not issue, or none, is 401 with WWW-Authenticate naming
// invalid_token and the body {"error":"invalid_request",
// "error_description":"Invalid Credentials"}.
//
// Here a token is the account this instance minted it for (issued.go), and
// "owner", the token `cloudburrow terraform` presents without IAM
// enforcement, is the instance's own account, as everywhere else (iamgate).
// A minted token with no account (a refresh, or an assertion this
// instance's key did not sign) is the instance's account too, the one every
// call with it is served as.

// UserinfoPath is the OpenID Connect userinfo endpoint's path.
const UserinfoPath = "/v1/userinfo"

// ownerToken is the bearer `cloudburrow terraform` presents without IAM
// enforcement: the instance's own account.
const ownerToken = "owner"

// emailScopes are the scopes that let userinfo name the token's email.
var emailScopes = []string{"https://www.googleapis.com/auth/userinfo.email", "email"}

// userinfo answers the OpenID Connect userinfo endpoint.
func (s *Server) userinfo(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodPost {
		w.Header().Set("Allow", "GET, POST")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	tok := ""
	if h := r.Header.Get("Authorization"); len(h) > 7 && strings.EqualFold(h[:7], "bearer ") {
		tok = strings.TrimSpace(h[7:])
	} else {
		_ = r.ParseForm()
		tok = strings.TrimSpace(r.Form.Get("access_token"))
	}
	email, scopes, ok := s.tokenPrincipal(tok, time.Now())
	if !ok {
		w.Header().Set("WWW-Authenticate", `Bearer realm="https://accounts.google.com/", error="invalid_token"`)
		w.Header().Set("Content-Type", "application/json; charset=UTF-8")
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte("{\n  \"error\": \"invalid_request\",\n  \"error_description\": \"Invalid Credentials\"\n}\n"))
		return
	}
	claims := map[string]any{"sub": s.uniqueID(email)}
	if scopes == nil || slices.ContainsFunc(scopes, func(sc string) bool { return slices.Contains(emailScopes, sc) }) {
		claims["email"] = email
		claims["email_verified"] = true
	}
	w.Header().Set("Content-Type", "application/json; charset=UTF-8")
	w.Header().Set("Cache-Control", "no-cache, no-store, max-age=0, must-revalidate")
	_ = json.NewEncoder(w).Encode(claims)
}

// tokenPrincipal is the account a bearer token stands for, and its scopes
// (nil for unlimited); ok is false for a token this instance did not mint.
func (s *Server) tokenPrincipal(tok string, now time.Time) (email string, scopes []string, ok bool) {
	if tok == "" {
		return "", nil, false
	}
	if tok == ownerToken {
		return s.creds.Email, nil, true
	}
	h := TokenHash(tok)
	for _, t := range s.creds.LiveTokens(now) {
		if t.Hash != h {
			continue
		}
		email = t.Email
		if email == "" {
			email = s.creds.Email
		}
		return email, t.Scopes, true
	}
	return "", nil, false
}

// uniqueID is an account's unique ID, as IAM reports it: the directory's
// for an account it holds, otherwise a stable 21 digits derived from the
// email, the form Google's are.
func (s *Server) uniqueID(email string) string {
	if d := s.creds.directory(); d != nil {
		if a, ok := d.Account(email); ok && a.UniqueID != "" {
			return a.UniqueID
		}
	}
	sum := sha256.Sum256([]byte(email))
	return fmt.Sprintf("1%020d", binary.BigEndian.Uint64(sum[:8]))
}
