package alloydb

import (
	"bufio"
	"bytes"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log"
	"math/big"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"golang.org/x/net/http2"
	"google.golang.org/protobuf/encoding/protowire"

	"github.com/cloudburrow/cloudburrow/internal/locations"
	"github.com/cloudburrow/cloudburrow/internal/portrange"
)

// AlloyDB AI on the AlloyDB Omni engine (#2290). Omni's image has Google's
// own google_ml_integration, which does not call the model gateway: with
// omni_enable_ml_agent_process on, its ML agent signs in with the service
// account key omni_google_cloud_private_key_file_path names and calls
// Vertex AI (docs.cloud.google.com/alloydb/omni/containers/current/docs/
// install-with-alloydb-ai, read 2026-12-02). CloudBurrow gives each server
// a key of its own, made here and accepted nowhere else, and points the
// Google names the agent dials (oauth2.googleapis.com and every region's
// aiplatform.googleapis.com, OmniRelayNames) at this relay, which:
//
//   - answers the key's JWT-bearer grant at oauth2.googleapis.com/token
//     with an access token naming the key's server, and takes a
//     self-signed JWT of the key in its place, as Google does;
//   - refuses a Vertex AI call without one (UNAUTHENTICATED), and serves
//     one with one from this instance's local Agent Platform endpoint, as
//     the model gateway serves the PostgreSQL engine's Vertex AI URLs:
//     REST and gRPC alike, nothing substituted, never Google;
//   - counts each call as the server's node/mlintegration/model_call_count
//     and model_error_count, the model gateway's counts.
//
// UNVERIFIED (re-read 2026-12-02): no test runs Omni (its licence terms are the
// end user's to accept), so that Omni's agent takes this key, trusts the
// CA it is given, dials these names and sends these requests is not
// verified; the official Go clients stand in for it in the tests.

// OmniTokenHost is the host of Google's OAuth 2.0 token endpoint, a
// service account key's token_uri.
const OmniTokenHost = "oauth2.googleapis.com"

// omniRankingHost is the Discovery Engine ranking API's host, which the
// pre-registered semantic rankers call: answered, never served, as the
// model gateway refuses it.
const omniRankingHost = "discoveryengine.googleapis.com"

// omniTokenURI is the key files' token_uri, and the JWT-bearer grant's
// audience Google requires.
const omniTokenURI = "https://" + OmniTokenHost + "/token"

// omniTokenLifetime is an access token's lifetime: Google's hour.
const omniTokenLifetime = time.Hour

// OmniRelayNames are the names the relay answers for: the token endpoint,
// Vertex AI's global host and each region's.
func OmniRelayNames() []string {
	out := []string{OmniTokenHost, omniRankingHost, "aiplatform.googleapis.com"}
	for _, r := range locations.Regions {
		out = append(out, r+"-aiplatform.googleapis.com")
	}
	return out
}

// omniKeyFileHosts are the other Google hosts a key file names (its
// auth_uri and certificate URLs), which the ML agent has no call to make.
var omniKeyFileHosts = []string{"accounts.google.com", "www.googleapis.com"}

// OmniPinnedNames are every Google name an Omni server's configuration
// gives (#2681): the relay's names and the key file's other hosts, all
// pinned to the relay's address, whose TLS handshake refuses the names it
// does not serve, so nothing Omni is given resolves to Google.
func OmniPinnedNames() []string {
	return append(OmniRelayNames(), omniKeyFileHosts...)
}

func omniRelayName(host string) bool {
	host = strings.ToLower(host)
	return host == OmniTokenHost || host == omniRankingHost || vertexHostRE.MatchString(host)
}

// OmniRelay is the relay: a TLS listener whose certificates the
// instance's AlloyDB CA signs.
type OmniRelay struct {
	s   *Server
	g   *mlGateway
	dir string
	ln  net.Listener
	srv *http.Server
	// h2c carries gRPC calls to the local endpoint; h1 REST calls.
	h2c, h1 http.RoundTripper

	mu     sync.Mutex
	keys   map[string]*omniKey // by server
	emails map[string]string   // client_email -> server
	tokens map[string]omniToken
	now    func() time.Time
}

type omniKey struct {
	id, email string
	pub       *rsa.PublicKey
	file      []byte
}

type omniToken struct {
	server string
	exp    time.Time
}

// omniKeyFile is a service account key file, as the IAM API's
// keys.create writes one (GOOGLE_CREDENTIALS_FILE format).
type omniKeyFile struct {
	Type                    string `json:"type"`
	ProjectID               string `json:"project_id"`
	PrivateKeyID            string `json:"private_key_id"`
	PrivateKey              string `json:"private_key"`
	ClientEmail             string `json:"client_email"`
	ClientID                string `json:"client_id"`
	AuthURI                 string `json:"auth_uri"`
	TokenURI                string `json:"token_uri"`
	AuthProviderX509CertURL string `json:"auth_provider_x509_cert_url"`
	ClientX509CertURL       string `json:"client_x509_cert_url"`
	UniverseDomain          string `json:"universe_domain"`
}

// ServeOmniRelay starts the relay on addr, with the servers' keys kept in
// keysDir (made 0700, each key 0600).
func (s *Server) ServeOmniRelay(addr, keysDir string) (*OmniRelay, error) {
	r := &OmniRelay{s: s, g: s.gateway(), dir: keysDir, keys: map[string]*omniKey{}, emails: map[string]string{},
		tokens: map[string]omniToken{}, now: time.Now,
		h1: &http.Transport{Proxy: nil, MaxIdleConnsPerHost: 8, IdleConnTimeout: time.Minute},
		h2c: &http2.Transport{AllowHTTP: true, DialTLSContext: func(ctx context.Context, network, addr string, _ *tls.Config) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, network, addr)
		}}}
	if err := r.load(); err != nil {
		return nil, err
	}
	// A port 0 takes one of the instance's range (#2376).
	ln, err := portrange.Listen("tcp", addr)
	if err != nil {
		return nil, err
	}
	r.ln = ln
	cfg := &tls.Config{MinVersion: tls.VersionTLS12, NextProtos: []string{"h2", "http/1.1"},
		GetCertificate: func(h *tls.ClientHelloInfo) (*tls.Certificate, error) {
			if !omniRelayName(h.ServerName) {
				return nil, fmt.Errorf("%q is not a name this relay serves", h.ServerName)
			}
			return s.ca.serverCert(strings.ToLower(h.ServerName))
		}}
	r.srv = &http.Server{Handler: r, TLSConfig: cfg, ReadHeaderTimeout: 30 * time.Second,
		// A client that does not trust the CA fails its handshake: not news.
		ErrorLog: log.New(io.Discard, "", 0)}
	go func() { _ = r.srv.ServeTLS(ln, "", "") }()
	return r, nil
}

// Addr is the relay's bound address.
func (r *OmniRelay) Addr() string {
	if r == nil {
		return ""
	}
	return r.ln.Addr().String()
}

// Close stops the relay.
func (r *OmniRelay) Close() error {
	if r == nil {
		return nil
	}
	return r.srv.Close()
}

// load reads the keys kept, forgetting those of servers that are gone.
func (r *OmniRelay) load() error {
	if err := os.MkdirAll(r.dir, 0o700); err != nil {
		return err
	}
	ents, err := os.ReadDir(r.dir)
	if err != nil {
		return err
	}
	for _, e := range ents {
		server, ok := strings.CutSuffix(e.Name(), ".json")
		if !ok || e.IsDir() {
			continue
		}
		path := filepath.Join(r.dir, e.Name())
		if !r.s.knownServer(server) {
			_ = os.Remove(path)
			continue
		}
		b, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		k, err := parseOmniKey(b)
		if err != nil {
			continue
		}
		r.keys[server], r.emails[k.email] = k, server
	}
	return nil
}

func parseOmniKey(b []byte) (*omniKey, error) {
	var f omniKeyFile
	if err := json.Unmarshal(b, &f); err != nil {
		return nil, err
	}
	blk, _ := pem.Decode([]byte(f.PrivateKey))
	if blk == nil {
		return nil, errors.New("no PEM private key")
	}
	k, err := x509.ParsePKCS8PrivateKey(blk.Bytes)
	if err != nil {
		return nil, err
	}
	rk, ok := k.(*rsa.PrivateKey)
	if !ok {
		return nil, errors.New("not an RSA key")
	}
	return &omniKey{id: f.PrivateKeyID, email: f.ClientEmail, pub: &rk.PublicKey, file: b}, nil
}

// Key is server's service account key file, made the first time: a
// 2048-bit RSA key, as the IAM API makes, of the account
// <server>@<project>.iam.gserviceaccount.com, which only this relay
// accepts. It is made for every server, whichever its engine, so that a
// node's calls can be told apart; only an Omni server is given it.
func (r *OmniRelay) Key(server, project string) ([]byte, error) {
	if r == nil {
		return nil, errors.New("the AlloyDB Omni model relay is not running")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if k := r.keys[server]; k != nil {
		return k.file, nil
	}
	if project == "" {
		project = "cloudburrow"
	}
	pk, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		return nil, err
	}
	der, err := x509.MarshalPKCS8PrivateKey(pk)
	if err != nil {
		return nil, err
	}
	id := make([]byte, 20)
	_, _ = rand.Read(id)
	cid, _ := rand.Int(rand.Reader, new(big.Int).Exp(big.NewInt(10), big.NewInt(21), nil))
	email := server + "@" + project + ".iam.gserviceaccount.com"
	f := omniKeyFile{Type: "service_account", ProjectID: project, PrivateKeyID: hex.EncodeToString(id),
		PrivateKey:  string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})),
		ClientEmail: email, ClientID: "1" + fmt.Sprintf("%020s", cid.String()),
		AuthURI: "https://accounts.google.com/o/oauth2/auth", TokenURI: omniTokenURI,
		AuthProviderX509CertURL: "https://www.googleapis.com/oauth2/v1/certs",
		ClientX509CertURL:       "https://www.googleapis.com/robot/v1/metadata/x509/" + url.PathEscape(email),
		UniverseDomain:          "googleapis.com"}
	b, err := json.MarshalIndent(f, "", "  ")
	if err != nil {
		return nil, err
	}
	b = append(b, '\n')
	if err := os.MkdirAll(r.dir, 0o700); err != nil {
		return nil, err
	}
	if err := os.WriteFile(filepath.Join(r.dir, server+".json"), b, 0o600); err != nil {
		return nil, err
	}
	r.keys[server] = &omniKey{id: f.PrivateKeyID, email: email, pub: &pk.PublicKey, file: b}
	r.emails[email] = server
	return b, nil
}

// RemoveKey forgets server's key and the tokens issued for it.
func (r *OmniRelay) RemoveKey(server string) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if k := r.keys[server]; k != nil {
		delete(r.emails, k.email)
	}
	delete(r.keys, server)
	for h, t := range r.tokens {
		if t.server == server {
			delete(r.tokens, h)
		}
	}
	_ = os.Remove(filepath.Join(r.dir, server+".json"))
}

func (r *OmniRelay) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	host := req.Host
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	host = strings.ToLower(host)
	if req.TLS != nil && !strings.EqualFold(req.TLS.ServerName, host) {
		http.Error(w, "the Host is not the name the connection was made for", http.StatusMisdirectedRequest)
		return
	}
	if req.Header.Get("Origin") != "" {
		// An ML agent sends none; a browser page does.
		http.Error(w, "the relay serves AlloyDB servers' ML agents, not pages", http.StatusForbidden)
		return
	}
	grpcCall := req.ProtoMajor == 2 && strings.HasPrefix(req.Header.Get("Content-Type"), "application/grpc")
	switch {
	case host == OmniTokenHost:
		if req.Method == http.MethodPost && req.URL.Path == "/token" {
			r.token(w, req)
			return
		}
		http.NotFound(w, req)
	case host == omniRankingHost:
		// Not a call to the provider: nothing is sent, nothing counted.
		omniFail(w, grpcCall, http.StatusNotImplemented, 12, "UNIMPLEMENTED",
			omniRankingHost+" is not served locally, and CloudBurrow never calls Google: the semantic rankers cannot be called")
	case vertexHostRE.MatchString(host):
		server, ok := r.authenticate(req.Header.Get("Authorization"), host)
		if !ok {
			omniFail(w, grpcCall, http.StatusUnauthorized, 16, "UNAUTHENTICATED",
				"Request had invalid authentication credentials. Expected OAuth 2 access token, login cookie or other valid authentication credential. "+
					"See https://developers.google.com/identity/sign-in/web/devconsole-project.")
			return
		}
		r.vertex(w, req, server, grpcCall)
	default:
		http.NotFound(w, req)
	}
}

// omniFail answers as Google's front end does: a JSON error, or a gRPC
// trailers-only response.
func omniFail(w http.ResponseWriter, grpcCall bool, status, code int, name, msg string) {
	if grpcCall {
		w.Header().Set("Content-Type", "application/grpc")
		w.Header().Set("Grpc-Status", strconv.Itoa(code))
		w.Header().Set("Grpc-Message", grpcEncode(msg))
		w.WriteHeader(http.StatusOK)
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=UTF-8")
	if status == http.StatusUnauthorized {
		w.Header().Set("WWW-Authenticate", `Bearer realm="https://accounts.google.com/"`)
	}
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"code": status, "message": msg, "status": name}})
}

// grpcEncode percent-encodes a grpc-message, as gRPC's HTTP/2 mapping
// specifies.
func grpcEncode(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 0x20 && c <= 0x7e && c != '%' {
			b.WriteByte(c)
		} else {
			fmt.Fprintf(&b, "%%%02X", c)
		}
	}
	return b.String()
}

// token answers the JWT-bearer grant (RFC 7523) of a server's key.
func (r *OmniRelay) token(w http.ResponseWriter, req *http.Request) {
	fail := func(code, desc string) {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": code, "error_description": desc})
	}
	if err := req.ParseForm(); err != nil {
		fail("invalid_request", "Malformed request body.")
		return
	}
	if gt := req.PostForm.Get("grant_type"); gt != "urn:ietf:params:oauth:grant-type:jwt-bearer" {
		fail("unsupported_grant_type", "Invalid grant_type: "+gt)
		return
	}
	server, claims, err := r.verifyJWT(req.PostForm.Get("assertion"))
	if err != nil {
		fail("invalid_grant", err.Error())
		return
	}
	if aud, _ := claims["aud"].(string); aud != omniTokenURI && aud != "https://www.googleapis.com/oauth2/v4/token" {
		fail("invalid_grant", "Invalid JWT: Failed audience check.")
		return
	}
	if sc, _ := claims["scope"].(string); strings.TrimSpace(sc) == "" {
		fail("invalid_scope", "Empty or missing scope not allowed.")
		return
	}
	raw := make([]byte, 32)
	_, _ = rand.Read(raw)
	tok := "ya29.c." + base64.RawURLEncoding.EncodeToString(raw)
	now := r.now()
	r.mu.Lock()
	for h, t := range r.tokens {
		if now.After(t.exp) {
			delete(r.tokens, h)
		}
	}
	r.tokens[tokenHash(tok)] = omniToken{server: server, exp: now.Add(omniTokenLifetime)}
	r.mu.Unlock()
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	_ = json.NewEncoder(w).Encode(map[string]any{"access_token": tok, "expires_in": int(omniTokenLifetime/time.Second) - 1, "token_type": "Bearer"})
}

func tokenHash(t string) string {
	h := sha256.Sum256([]byte(t))
	return hex.EncodeToString(h[:])
}

// verifyJWT checks a JWT a server's key signed (RS256), short-lived and
// current: its server and claims.
func (r *OmniRelay) verifyJWT(jwt string) (string, map[string]any, error) {
	parts := strings.Split(jwt, ".")
	if len(parts) != 3 {
		return "", nil, errors.New("Invalid JWT: the assertion is not a signed JWT.")
	}
	var hdr struct{ Alg, Kid string }
	hb, err1 := base64.RawURLEncoding.DecodeString(parts[0])
	cb, err2 := base64.RawURLEncoding.DecodeString(parts[1])
	sig, err3 := base64.RawURLEncoding.DecodeString(parts[2])
	var claims map[string]any
	if err1 != nil || err2 != nil || err3 != nil || json.Unmarshal(hb, &hdr) != nil || json.Unmarshal(cb, &claims) != nil {
		return "", nil, errors.New("Invalid JWT: the assertion is malformed.")
	}
	if hdr.Alg != "RS256" {
		return "", nil, errors.New("Invalid JWT: unsupported signing algorithm " + hdr.Alg + ".")
	}
	iss, _ := claims["iss"].(string)
	r.mu.Lock()
	server := r.emails[iss]
	k := r.keys[server]
	r.mu.Unlock()
	if k == nil || !r.s.knownServer(server) {
		return "", nil, errors.New("Invalid grant: account not found")
	}
	if hdr.Kid != "" && hdr.Kid != k.id {
		return "", nil, errors.New("Invalid JWT Signature.")
	}
	digest := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if rsa.VerifyPKCS1v15(k.pub, crypto.SHA256, digest[:], sig) != nil {
		return "", nil, errors.New("Invalid JWT Signature.")
	}
	iat, _ := claims["iat"].(float64)
	exp, _ := claims["exp"].(float64)
	now := float64(r.now().Unix())
	if exp <= now || iat > now+300 || exp-iat > 3600 {
		return "", nil, errors.New("Invalid JWT: Token must be a short-lived token (60 minutes) and in a reasonable timeframe. Check your iat and exp values in the JWT claim.")
	}
	return server, claims, nil
}

// authenticate is the server an Authorization header's bearer token is
// of: an access token the relay issued, or a self-signed JWT of the
// server's key (whose audience is the API, https://HOST/, or which names
// scopes, as Google's self-signed JWTs do).
func (r *OmniRelay) authenticate(header, host string) (string, bool) {
	tok, ok := strings.CutPrefix(header, "Bearer ")
	if !ok || tok == "" {
		return "", false
	}
	r.mu.Lock()
	t, ok := r.tokens[tokenHash(tok)]
	r.mu.Unlock()
	if ok {
		return t.server, r.now().Before(t.exp) && r.s.knownServer(t.server)
	}
	server, claims, err := r.verifyJWT(tok)
	if err != nil {
		return "", false
	}
	if sub, _ := claims["sub"].(string); sub != "" && sub != claims["iss"] {
		return "", false
	}
	aud, _ := claims["aud"].(string)
	scope, _ := claims["scope"].(string)
	if aud != "https://"+host+"/" && aud != "https://aiplatform.googleapis.com/" && strings.TrimSpace(scope) == "" {
		return "", false
	}
	return server, true
}

// vertex serves an authenticated Vertex AI call from the local Agent
// Platform endpoint, and counts it.
func (r *OmniRelay) vertex(w http.ResponseWriter, req *http.Request, server string, grpcCall bool) {
	r.g.mu.Lock()
	b := r.g.backends
	r.g.mu.Unlock()
	local := ""
	if b.LocalAI != nil {
		local = b.LocalAI()
	}
	var model, verb string
	if grpcCall {
		consumed, msg, err := firstGRPCMessage(req.Body)
		if err != nil {
			omniFail(w, true, http.StatusBadRequest, 3, "INVALID_ARGUMENT", "the request's first message: "+err.Error())
			return
		}
		req.Body = io.NopCloser(io.MultiReader(bytes.NewReader(consumed), req.Body))
		model = modelInMessage(msg)
		m := req.URL.Path[strings.LastIndexByte(req.URL.Path, '/')+1:]
		if m != "" {
			verb = strings.ToLower(m[:1]) + m[1:]
		}
	} else {
		model, verb = modelInPath(req.URL.Path)
	}
	if local == "" {
		// Nothing is sent: not a call to the provider, as the gateway's.
		omniFail(w, grpcCall, http.StatusServiceUnavailable, 14, "UNAVAILABLE",
			fmt.Sprintf("Vertex AI model %q is served by this instance's local Agent Platform endpoint, which is not running: "+
				"start CloudBurrow with --local-ai-model or --local-ai-embeddings (docs/alloydb.md)", model))
		return
	}
	key := MLCallKey{Provider: "google", ModelType: omniModelType(model, verb), QualifiedName: modelLabel(model)}
	var sendErr error
	status := 0
	rp := &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.Out.URL.Scheme, pr.Out.URL.Host, pr.Out.Host = "http", local, local
			// The ML agent's token is the relay's, which the local endpoint
			// does not know: the call is the AlloyDB service agent's.
			pr.Out.Header.Del("Authorization")
			if a := b.agentAuth(server); a != "" {
				pr.Out.Header.Set("Authorization", a)
			}
			if !grpcCall && (strings.HasSuffix(pr.Out.URL.Path, ":generateContent") || strings.HasSuffix(pr.Out.URL.Path, ":streamGenerateContent")) {
				// Generation is served under v1beta1 (vertexai.APIVersion).
				pr.Out.URL.Path = strings.Replace(pr.Out.URL.Path, "/v1/", "/v1beta1/", 1)
				pr.Out.URL.RawPath = ""
			}
		},
		Transport:     r.h1,
		FlushInterval: -1,
		ModifyResponse: func(resp *http.Response) error {
			status = resp.StatusCode
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, err error) {
			sendErr = err
			omniFail(w, grpcCall, http.StatusBadGateway, 14, "UNAVAILABLE", "the local Agent Platform endpoint: "+err.Error())
		},
	}
	if grpcCall {
		rp.Transport = r.h2c
	}
	started := time.Now()
	// Counted however the response's copy ends: a client that has read
	// its answer and closes before the endpoint's body has ended aborts
	// the copy (ReverseProxy panics with http.ErrAbortHandler), and the
	// call, sent and answered, still counts, as the model gateway's would
	// (main's run 47582241549 lost one this way).
	defer func() {
		if sendErr == nil && grpcCall {
			code := w.Header().Get("Grpc-Status")
			if code == "" {
				code = w.Header().Get(http.TrailerPrefix + "Grpc-Status")
			}
			n, _ := strconv.Atoi(code)
			status = httpStatusOfGRPC(n)
		}
		r.g.record(&MLCall{Server: server}, key, started, status, sendErr, true)
	}()
	rp.ServeHTTP(w, req)
}

// httpStatusOfGRPC is a gRPC code's HTTP status (google.rpc.Code's
// mapping), so a gRPC call's error counts as a REST call's.
func httpStatusOfGRPC(code int) int {
	switch code {
	case 0:
		return http.StatusOK
	case 1:
		return 499
	case 3, 9, 11:
		return http.StatusBadRequest
	case 4:
		return http.StatusGatewayTimeout
	case 5:
		return http.StatusNotFound
	case 6, 10:
		return http.StatusConflict
	case 7:
		return http.StatusForbidden
	case 8:
		return http.StatusTooManyRequests
	case 12:
		return http.StatusNotImplemented
	case 14:
		return http.StatusServiceUnavailable
	case 16:
		return http.StatusUnauthorized
	}
	return http.StatusInternalServerError
}

// firstGRPCMessage reads a gRPC request's first length-prefixed message:
// the bytes read, to send on, and the message (nil when it is
// compressed).
func firstGRPCMessage(body io.Reader) ([]byte, []byte, error) {
	br := bufio.NewReader(body)
	var hdr [5]byte
	if _, err := io.ReadFull(br, hdr[:]); err != nil {
		if errors.Is(err, io.EOF) {
			return nil, nil, nil
		}
		return nil, nil, err
	}
	n := binary.BigEndian.Uint32(hdr[1:])
	if n > 64<<20 {
		return nil, nil, fmt.Errorf("a message of %d bytes is larger than the relay takes", n)
	}
	msg := make([]byte, n)
	if _, err := io.ReadFull(br, msg); err != nil {
		return nil, nil, err
	}
	rest, _ := br.Peek(br.Buffered())
	consumed := append(append(append([]byte{}, hdr[:]...), msg...), rest...)
	_, _ = br.Discard(len(rest))
	if hdr[0] != 0 {
		return consumed, nil, nil
	}
	return consumed, msg, nil
}

// modelInMessage is the resource a PredictionService request names: its
// endpoint (field 1 of PredictRequest, RawPredictRequest and the rest) or
// model (field 5 of GenerateContentRequest), "" when neither is one.
func modelInMessage(msg []byte) string {
	found := ""
	for len(msg) > 0 {
		num, typ, n := protowire.ConsumeTag(msg)
		if n < 0 {
			return found
		}
		msg = msg[n:]
		if typ == protowire.BytesType && (num == 1 || num == 5) {
			v, m := protowire.ConsumeBytes(msg)
			if m < 0 {
				return found
			}
			if s := string(v); utf8.ValidString(s) && found == "" && (strings.Contains(s, "/models/") || strings.Contains(s, "endpoints/")) {
				found = s
			}
			msg = msg[m:]
			continue
		}
		m := protowire.ConsumeFieldValue(num, typ, msg)
		if m < 0 {
			return found
		}
		msg = msg[m:]
	}
	return found
}

// modelInPath is a REST call's resource and its verb: /v1/projects/P/
// locations/L/publishers/google/models/M:predict is ".../models/M",
// "predict".
func modelInPath(p string) (string, string) {
	if u, err := url.PathUnescape(p); err == nil {
		p = u
	}
	res, verb, _ := strings.Cut(p, ":")
	res = strings.TrimPrefix(res, "/")
	if i := strings.IndexByte(res, '/'); i >= 0 && strings.HasPrefix(res, "v1") {
		res = res[i+1:]
	}
	return res, verb
}

// modelLabel is model_qualified_name's value for a resource: the
// publisher model's ID (text-embedding-005), or the endpoint's
// endpoints/ID.
func modelLabel(res string) string {
	if i := strings.LastIndex(res, "/models/"); i >= 0 {
		return res[i+len("/models/"):]
	}
	if strings.HasPrefix(res, "models/") {
		return strings.TrimPrefix(res, "models/")
	}
	if i := strings.LastIndex(res, "endpoints/"); i >= 0 {
		return res[i:]
	}
	return res
}

// omniPreregistered are model_type's values of the models AlloyDB
// registers for every cluster (reference/supported-ai-models; the
// PostgreSQL engine's google_ml._preregistered), by qualified name.
var omniPreregistered = map[string]string{
	"text-embedding-005": "text_embedding", "gemini-embedding-001": "text_embedding",
	"text-multilingual-embedding-002": "text_embedding", "multimodalembedding": "multimodal_embedding",
	"multimodalembedding@001": "multimodal_embedding", "semantic-ranker-512@latest": "reranking",
	"semantic-ranker-default-002": "reranking", "semantic-ranker-default-003": "reranking",
	"semantic-ranker-default-004": "reranking", "semantic-ranker-fast-004": "reranking",
}

// omniModelType is model_type's value for a call: a pre-registered
// model's type, else the type its method and name say (generation is an
// llm, :rank a reranker, an *embedding* model's :predict an embedding),
// else generic. UNVERIFIED (re-read 2026-12-02): what Omni's agent labels a call
// with, which Google does not show.
func omniModelType(res, verb string) string {
	m := modelLabel(res)
	if t, ok := omniPreregistered[m]; ok {
		return t
	}
	switch {
	case verb == "generateContent" || verb == "streamGenerateContent":
		return "llm"
	case verb == "rank":
		return "reranking"
	case strings.Contains(m, "multimodalembedding"):
		return "multimodal_embedding"
	case strings.Contains(m, "embedding"):
		return "text_embedding"
	case strings.HasPrefix(m, "gemini"):
		return "llm"
	}
	return "generic"
}
