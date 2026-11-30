// Package oidctest is a throwaway OpenID Connect identity provider for
// tests (#2301): an RSA signing key generated in memory, served on a
// loopback port with a discovery document, a JWKS, an authorization
// endpoint that signs one configured user in at once (the code flow's
// redirect, or the implicit flow's form_post page), a token endpoint
// (authorization_code and client_credentials), a UserInfo endpoint, and a
// stand-in of Microsoft Graph's transitiveMemberOf for extra attributes.
// Nothing here is a real credential or reaches a real IdP.
package oidctest

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"html"
	"math/big"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/hostguard"
)

// Group is a Microsoft Graph group.
type Group struct {
	ID, Mail, DisplayName string
}

// IdP is the identity provider. Set its fields before signing in.
type IdP struct {
	URL string // the issuer, http://127.0.0.1:PORT

	// ClientID and ClientSecret are the web sign-in's client.
	ClientID, ClientSecret string
	// GraphClientID and GraphClientSecret are the extra attributes'
	// client (client credentials grant).
	GraphClientID, GraphClientSecret string
	// Claims are the signed-in user's ID token claims (sub at least).
	Claims map[string]any
	// UserInfo are the UserInfo endpoint's claims.
	UserInfo map[string]any
	// Groups are every user's groups in the Graph stand-in; Overflow
	// adds an @odata.nextLink (more groups than a page).
	Groups   []Group
	Overflow bool

	key *rsa.PrivateKey
	srv *http.Server
	mu  sync.Mutex
	// codes are issued codes: their redirect_uri and nonce.
	codes map[string][2]string
	// Authorizations are the authorization requests' queries; Graph are
	// the Graph requests' queries; TokenRequests the token grants.
	Authorizations []url.Values
	Graph          []url.Values
	TokenRequests  []string
}

// New starts an IdP on l (a loopback listener).
func New(l net.Listener) (*IdP, error) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		return nil, err
	}
	i := &IdP{URL: "http://" + l.Addr().String(), key: key, codes: map[string][2]string{}}
	i.srv = &http.Server{Handler: hostguard.Wrap(http.HandlerFunc(i.serve)), ReadHeaderTimeout: 10 * time.Second}
	go func() { _ = i.srv.Serve(l) }()
	return i, nil
}

// Close stops the IdP.
func (i *IdP) Close() { _ = i.srv.Close() }

// Host is the IdP's host:port.
func (i *IdP) Host() string { return strings.TrimPrefix(i.URL, "http://") }

// JWKS is the IdP's key set.
func (i *IdP) JWKS() string {
	b64 := func(n *big.Int) string { return base64.RawURLEncoding.EncodeToString(n.Bytes()) }
	b, _ := json.Marshal(map[string]any{"keys": []map[string]string{{"kty": "RSA", "alg": "RS256", "use": "sig", "kid": "oidctest-1",
		"n": b64(i.key.N), "e": b64(big.NewInt(int64(i.key.E)))}}})
	return string(b)
}

// IDToken signs an ID token for the configured user with nonce.
func (i *IdP) IDToken(nonce string) string {
	now := time.Now()
	i.mu.Lock()
	claims := map[string]any{"iss": i.URL, "aud": i.ClientID, "iat": now.Unix(), "exp": now.Add(time.Hour).Unix()}
	for k, v := range i.Claims {
		claims[k] = v
	}
	i.mu.Unlock()
	if nonce != "" {
		claims["nonce"] = nonce
	}
	enc := func(v any) string { b, _ := json.Marshal(v); return base64.RawURLEncoding.EncodeToString(b) }
	in := enc(map[string]string{"alg": "RS256", "kid": "oidctest-1", "typ": "JWT"}) + "." + enc(claims)
	sum := sha256.Sum256([]byte(in))
	sig, _ := rsa.SignPKCS1v15(rand.Reader, i.key, crypto.SHA256, sum[:])
	return in + "." + base64.RawURLEncoding.EncodeToString(sig)
}

func random() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

func jsonOut(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func (i *IdP) serve(w http.ResponseWriter, r *http.Request) {
	switch {
	case r.URL.Path == "/.well-known/openid-configuration":
		jsonOut(w, 200, map[string]any{"issuer": i.URL, "authorization_endpoint": i.URL + "/authorize", "token_endpoint": i.URL + "/token",
			"userinfo_endpoint": i.URL + "/userinfo", "jwks_uri": i.URL + "/jwks", "scopes_supported": []string{"openid", "email", "groups"},
			"response_types_supported": []string{"code", "id_token"}, "response_modes_supported": []string{"query", "form_post"},
			"token_endpoint_auth_methods_supported": []string{"client_secret_basic", "client_secret_post"}, "msgraph_host": i.Host()})
	case r.URL.Path == "/jwks":
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(i.JWKS()))
	case r.URL.Path == "/authorize":
		i.authorize(w, r)
	case r.URL.Path == "/token":
		i.token(w, r)
	case r.URL.Path == "/userinfo":
		i.mu.Lock()
		ui := i.UserInfo
		i.mu.Unlock()
		if r.Header.Get("Authorization") != "Bearer user-access-token" {
			jsonOut(w, 401, map[string]string{"error": "invalid_token"})
			return
		}
		jsonOut(w, 200, ui)
	case strings.HasPrefix(r.URL.Path, "/v1.0/users/") && strings.HasSuffix(r.URL.Path, "/transitiveMemberOf/microsoft.graph.group"):
		i.graph(w, r)
	default:
		http.NotFound(w, r)
	}
}

func (i *IdP) authorize(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	i.mu.Lock()
	i.Authorizations = append(i.Authorizations, q)
	i.mu.Unlock()
	if q.Get("client_id") != i.ClientID || q.Get("redirect_uri") == "" || !strings.Contains(" "+q.Get("scope")+" ", " openid ") {
		http.Error(w, "invalid_request", http.StatusBadRequest)
		return
	}
	switch q.Get("response_type") {
	case "code":
		code := random()
		i.mu.Lock()
		i.codes[code] = [2]string{q.Get("redirect_uri"), q.Get("nonce")}
		i.mu.Unlock()
		to := q.Get("redirect_uri") + "?" + url.Values{"code": {code}, "state": {q.Get("state")}}.Encode()
		http.Redirect(w, r, to, http.StatusFound)
	case "id_token":
		if q.Get("response_mode") != "form_post" {
			http.Error(w, "unsupported_response_mode", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprintf(w, `<!DOCTYPE html><form method="post" action="%s"><input type="hidden" name="id_token" value="%s"><input type="hidden" name="state" value="%s"></form>`,
			html.EscapeString(q.Get("redirect_uri")), html.EscapeString(i.IDToken(q.Get("nonce"))), html.EscapeString(q.Get("state")))
	default:
		http.Error(w, "unsupported_response_type", http.StatusBadRequest)
	}
}

// client is a token request's client credentials (basic or post).
func client(r *http.Request) (string, string) {
	if id, secret, ok := r.BasicAuth(); ok {
		id, _ = url.QueryUnescape(id)
		secret, _ = url.QueryUnescape(secret)
		return id, secret
	}
	return r.PostForm.Get("client_id"), r.PostForm.Get("client_secret")
}

func (i *IdP) token(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost || r.ParseForm() != nil {
		jsonOut(w, 400, map[string]string{"error": "invalid_request"})
		return
	}
	id, secret := client(r)
	grant := r.PostForm.Get("grant_type")
	i.mu.Lock()
	i.TokenRequests = append(i.TokenRequests, grant)
	i.mu.Unlock()
	switch grant {
	case "authorization_code":
		if id != i.ClientID || secret != i.ClientSecret {
			jsonOut(w, 401, map[string]string{"error": "invalid_client"})
			return
		}
		i.mu.Lock()
		c, ok := i.codes[r.PostForm.Get("code")]
		delete(i.codes, r.PostForm.Get("code"))
		i.mu.Unlock()
		if !ok || c[0] != r.PostForm.Get("redirect_uri") {
			jsonOut(w, 400, map[string]string{"error": "invalid_grant"})
			return
		}
		jsonOut(w, 200, map[string]any{"access_token": "user-access-token", "token_type": "Bearer", "expires_in": 3600, "id_token": i.IDToken(c[1])})
	case "client_credentials":
		if id != i.GraphClientID || secret != i.GraphClientSecret || i.GraphClientID == "" {
			jsonOut(w, 401, map[string]string{"error": "invalid_client"})
			return
		}
		jsonOut(w, 200, map[string]any{"access_token": "graph-access-token", "token_type": "Bearer", "expires_in": 3600})
	default:
		jsonOut(w, 400, map[string]string{"error": "unsupported_grant_type"})
	}
}

func (i *IdP) graph(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Authorization") != "Bearer graph-access-token" {
		jsonOut(w, 401, map[string]any{"error": map[string]string{"code": "InvalidAuthenticationToken"}})
		return
	}
	q := r.URL.Query()
	i.mu.Lock()
	i.Graph = append(i.Graph, q)
	groups, overflow := i.Groups, i.Overflow
	i.mu.Unlock()
	// $search "property:prefix" (Graph's tokenized search, as a prefix
	// match here), which needs ConsistencyLevel: eventual.
	search := strings.Trim(q.Get("$search"), `"`)
	if search != "" && r.Header.Get("ConsistencyLevel") != "eventual" {
		jsonOut(w, 400, map[string]any{"error": map[string]string{"code": "Request_UnsupportedQuery"}})
		return
	}
	prop, prefix, _ := strings.Cut(search, ":")
	out := []map[string]any{}
	for _, g := range groups {
		v := map[string]string{"mail": g.Mail, "displayName": g.DisplayName, "id": g.ID}[prop]
		if search != "" && !strings.HasPrefix(strings.ToLower(v), strings.ToLower(prefix)) {
			continue
		}
		m := map[string]any{"@odata.type": "#microsoft.graph.group", "id": g.ID, "displayName": g.DisplayName}
		if g.Mail != "" {
			m["mail"] = g.Mail
		} else {
			m["mail"] = nil
		}
		out = append(out, m)
	}
	resp := map[string]any{"value": out}
	if overflow {
		resp["@odata.nextLink"] = i.URL + r.URL.Path + "?$skiptoken=next"
	}
	jsonOut(w, 200, resp)
}
