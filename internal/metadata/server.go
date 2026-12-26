package metadata

import (
	"context"
	"crypto"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/authplatform"
	"github.com/cloudburrow/cloudburrow/internal/hostguard"
	"github.com/cloudburrow/cloudburrow/internal/portrange"
	"github.com/cloudburrow/cloudburrow/internal/resource"
)

// cryptoSHA256 is referenced from credentials.go; named here so that file does
// not import crypto for one constant.
const cryptoSHA256 = crypto.SHA256

// FlavorHeader is the header every Google client uses to decide whether it is
// talking to a real metadata server.
//
// It is required on requests and set on responses. A server that answered
// without it would be probed and then ignored, which looks like the metadata
// server not existing rather than being misconfigured.
const FlavorHeader = "Metadata-Flavor"

// FlavorValue is the only accepted value.
const FlavorValue = "Google"

// TokenTTL is how long a minted token claims to live.
//
// Nothing enforces it: CloudBurrow does not validate tokens at all. It is set
// to an ordinary value so that clients which refresh on expiry behave the way
// they would against Google, rather than refreshing constantly or never.
const TokenTTL = time.Hour

// AccountHostPrefix begins the first label of a workload's metadata host
// (#1388). Cloud Run tells each workload its own service account; here a
// Cloud Run service, job or worker pool reaches this server under a name of
// its account's, cloudburrow-sa-<hash>.<namespace>.svc.cluster.local: an
// ExternalName Service the Cloud Run adapter creates, which resolves to
// cloudburrow-host. The name the client dialed arrives as Host, and says
// which account to name.
const AccountHostPrefix = "cloudburrow-sa-"

// ProjectHostPrefix begins the first label of a project's metadata host
// (#2798): ProjectHost(project), which a pod maps to the metadata server's
// address (169.254.169.254) in its host aliases and names in
// GCE_METADATA_HOST, is answered as that project's metadata server, its
// project/project-id, numeric-project-id and instance/hostname the
// project's, as a Cloud Run instance's metadata server answers with the
// service's project. Cloud Run's Cloud Storage FUSE mounters use it: Google's
// Cloud Monitoring exporter in gcsfuse takes its project from the metadata
// server, with no flag to set it. The name is under metadata.google.internal,
// in a top-level domain no attacker can register (#676).
const ProjectHostPrefix = "cloudburrow-project-"

// projectHostSuffix is what follows a project host's first label.
const projectHostSuffix = ".metadata.google.internal"

// projectIDRE is a project ID as Resource Manager allows one.
var projectIDRE = regexp.MustCompile(`^[a-z][a-z0-9-]{4,28}[a-z0-9]$`)

// ProjectHost is project's metadata host, "" for a string that is not a
// project ID.
func ProjectHost(project string) string {
	if !projectIDRE.MatchString(project) {
		return ""
	}
	return ProjectHostPrefix + project + projectHostSuffix
}

// hostProject is the project a request's Host names, when it is a project
// host (ProjectHost).
func hostProject(r *http.Request) (string, bool) {
	host := strings.ToLower(r.Host)
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	host = strings.TrimSuffix(host, ".")
	label, ok := strings.CutSuffix(host, projectHostSuffix)
	if !ok {
		return "", false
	}
	p, ok := strings.CutPrefix(label, ProjectHostPrefix)
	if !ok || !projectIDRE.MatchString(p) {
		return "", false
	}
	return p, true
}

// projectOf is the project a request is answered for: the one its project
// host names, or the instance's.
func (s *Server) projectOf(r *http.Request) string {
	if p, ok := hostProject(r); ok {
		return p
	}
	return s.project
}

// AccountResolver names the service account a workload host's first label
// stands for, or reports false for a label it never issued.
type AccountResolver func(label string) (email string, ok bool)

// Server is the local GCE metadata server.
type Server struct {
	creds   *Credentials
	project string
	port    int
	host    string
	// accounts resolves a workload's metadata host to its account; nil
	// names the instance's own account to everyone.
	accounts AccountResolver
	// oauth is Google Auth Platform's OAuth clients (#2030): the
	// authorization endpoint, and the token requests of its clients.
	oauth *authplatform.Endpoints
	// pods names a relayed pod's own account (podchannel.go, #3388); nil
	// names every pod the Compute Engine default service account.
	pods PodResolver
	// servicePods tells the instance's own service pods (#3413).
	servicePods ServicePodResolver
	// podPaths are the paths served to relayed pods alone (WithPodPath).
	podPaths map[string]PodHandler
	// agentTokens mints a service agent's token for the instance's own
	// service pods (WithAgentTokens).
	agentTokens func(email string) string
	podMu       sync.Mutex
	podCache    map[string]podEntry

	mu   sync.Mutex
	ln   net.Listener
	srv  *http.Server
	done chan struct{}
	// held is a listener already bound to the server's address
	// (UseListener), which Start serves instead of binding it.
	held net.Listener
}

// NewServer returns a metadata server for the given credentials.
func NewServer(creds *Credentials, project, host string, port int) *Server {
	if host == "" {
		host = "127.0.0.1"
	}
	return &Server{creds: creds, project: project, host: host, port: port}
}

// WithOAuth serves the local OAuth clients' authorization code flow
// (#2030): the authorization and revocation endpoints, and /token for
// their client IDs. It is set before Start.
func (s *Server) WithOAuth(e *authplatform.Endpoints) *Server {
	s.oauth = e
	return s
}

// WithAccounts makes the server name, to a workload that reaches it under
// a cloudburrow-sa- host, the account that host stands for (#1388). It is
// set before Start.
func (s *Server) WithAccounts(r AccountResolver) *Server {
	s.accounts = r
	return s
}

func (s *Server) Name() string { return "metadata" }

// workloadNamespaceSuffix is what may follow a workload host's first label:
// nothing, <namespace>.svc or <namespace>.svc.cluster.local, the forms a
// pod's resolver expands a Service name to. <label>.<namespace> alone is
// refused, since a namespace can share its name with a public top-level
// domain (#676).
var workloadNamespaceSuffix = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?\.svc(\.cluster\.local)?$`)

// workloadAccount is the account a request's Host names, when it is a
// workload's metadata host the instance issued: one a resolver knows, or
// one RegisterAccountHost issued.
func (s *Server) workloadAccount(r *http.Request) (string, bool) {
	host := strings.ToLower(r.Host)
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	host = strings.TrimSuffix(host, ".")
	label, rest, _ := strings.Cut(host, ".")
	if !strings.HasPrefix(label, AccountHostPrefix) || (rest != "" && !workloadNamespaceSuffix.MatchString(rest)) {
		return "", false
	}
	return s.LabelAccount(label)
}

// LabelAccount is the account a workload's metadata host's first label
// stands for, when the instance issued it (#1388): a label is answered
// only when it is the account's AccountHostLabel under the instance's
// key (#3388), whatever a resolver says, so a label derived any other way
// (the unkeyed hash of earlier releases) names nobody.
func (s *Server) LabelAccount(label string) (string, bool) {
	if email, ok := registeredAccount(label); ok && s.creds.AccountHostLabel(email) == label {
		return email, true
	}
	if s.accounts == nil {
		return "", false
	}
	email, ok := s.accounts(label)
	if !ok || s.creds.AccountHostLabel(email) != label {
		return "", false
	}
	return email, true
}

// DefaultComputeAccount is project's Compute Engine default service
// account, {number}-compute@developer.gserviceaccount.com, with the number
// every service reports for the project: what a GKE node's pods without
// Workload Identity, and a Cloud Run workload without an account of its
// own, are told.
func DefaultComputeAccount(project string) string {
	return fmt.Sprintf("%d-compute@developer.gserviceaccount.com", resource.ProjectNumber(project))
}

// accountOf is the account a request is answered as, and whether the
// server mints that account's tokens to it (#3388):
//
//   - under a workload's account host, that account's;
//   - from a pod, through its node's relay, the pod's own account
//     (podAccount), never the instance's;
//   - to anyone else on this machine, the instance's account is named
//     (its email, the listing), but no token of it is minted: an
//     application on this machine authenticates with application default
//     credentials (the ADC fixture `cloudburrow env` names, or
//     gcloud-setup's gcloud), as on a developer's machine, where no
//     metadata server answers at all.
//
// A workload's or pod's account with the owner account's ID (#3402: a
// service account an earlier release let a user create, whose email is
// the instance's) is named but never minted: the owner's identity is the
// instance's own, never a workload's.
func (s *Server) accountOf(r *http.Request) (email string, mint bool) {
	if email, ok := s.workloadAccount(r); ok {
		return email, !resource.IsOwnerServiceAccountEmail(email)
	}
	if p, ok := podOf(r); ok {
		email := s.podAccount(r, p)
		return email, !resource.IsOwnerServiceAccountEmail(email)
	}
	return s.creds.Email, false
}

// refuseMint is the answer to a token or identity request from a caller
// the server mints nothing for (accountOf).
func refuseMint(w http.ResponseWriter) {
	http.Error(w, "this metadata server mints tokens only for the instance's workloads (a pod at metadata.google.internal, "+
		"or a workload under its account's host); on this machine, use application default credentials "+
		"(GOOGLE_APPLICATION_CREDENTIALS from `cloudburrow env`, or gcloud-setup's gcloud): docs/credentials.md",
		http.StatusForbidden)
}

// Addr returns the resolved listen address, or "" before Start.
func (s *Server) Addr() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ln == nil {
		return ""
	}
	return s.ln.Addr().String()
}

// projectNumber is the number of the project r is answered for, as every
// service reports it.
func (s *Server) projectNumber(r *http.Request) string {
	return strconv.FormatInt(resource.ProjectNumber(s.projectOf(r)), 10)
}

// Handler builds the route table.
//
// It is exported so tests can drive every route through an httptest server
// without binding a port.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()

	// The root probe. A client asks for "/" and checks only the response
	// header, which is how it decides it is running on GCE at all.
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/" {
			s.text(w, "computeMetadata/\n")
			return
		}
		http.NotFound(w, r)
	})
	mux.HandleFunc("/computeMetadata/v1/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/computeMetadata/v1/" {
			// An entry the server does not have is a 404, as Compute
			// Engine's is: a client that reads an optional entry (the
			// Java auth library's universe domain) takes its default on
			// one, and an entry's listing in its place would be read as
			// its value.
			http.NotFound(w, r)
			return
		}
		s.text(w, "instance/\nproject/\nuniverse/\n")
	})
	// The directories, listed as Compute Engine lists them; a directory's
	// name without its slash is a 301 to it, as Compute Engine answers,
	// which is how Node's gcp-metadata decides it is on GCE (isAvailable
	// reads computeMetadata/v1/instance and follows it). Entries a
	// directory does not have are 404s.
	dir := func(path, listing string) {
		mux.HandleFunc(strings.TrimSuffix(path, "/"), func(w http.ResponseWriter, r *http.Request) {
			u := *r.URL
			u.Path = path
			http.Redirect(w, r, u.RequestURI(), http.StatusMovedPermanently)
		})
		mux.HandleFunc(path, func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != path {
				http.NotFound(w, r)
				return
			}
			s.text(w, listing)
		})
	}
	dir("/computeMetadata/v1/instance/", "hostname\nid\nmachine-type\nname\nservice-accounts/\nzone\n")
	dir("/computeMetadata/v1/project/", "numeric-project-id\nproject-id\n")
	dir("/computeMetadata/v1/universe/", "universe-domain\n")
	// The universe the instance's credentials are of: Google's, as on any
	// Compute Engine VM outside a sovereign universe. The Java and Go auth
	// libraries read it (ComputeEngineCredentials.getUniverseDomain) and
	// refuse a client whose universe differs.
	mux.HandleFunc("/computeMetadata/v1/universe/universe-domain", func(w http.ResponseWriter, r *http.Request) {
		s.text(w, "googleapis.com")
	})

	mux.HandleFunc("/computeMetadata/v1/project/project-id", func(w http.ResponseWriter, r *http.Request) {
		s.text(w, s.projectOf(r))
	})
	// The project number is resource.ProjectNumber, the one Resource Manager
	// v1 and v3 report and the service agents' emails carry (#1211): a client
	// that reads it here and compares it with any of those finds it equal.
	mux.HandleFunc("/computeMetadata/v1/project/numeric-project-id", func(w http.ResponseWriter, r *http.Request) {
		s.text(w, s.projectNumber(r))
	})

	mux.HandleFunc("/computeMetadata/v1/instance/id", func(w http.ResponseWriter, r *http.Request) {
		s.text(w, "0000000000000000000")
	})
	mux.HandleFunc("/computeMetadata/v1/instance/name", func(w http.ResponseWriter, r *http.Request) {
		s.text(w, InstanceName)
	})
	// The instance's host name, as Compute Engine's predefined
	// instance/hostname is its internal DNS name, NAME.ZONE.c.PROJECT.internal
	// (zonal DNS, compute/docs/internal-dns). OpenTelemetry's GCP resource
	// detector reads it for a Compute Engine resource and fails the whole
	// resource without it: Cloud Storage FUSE then gave up its tracing
	// (#2620).
	mux.HandleFunc("/computeMetadata/v1/instance/hostname", func(w http.ResponseWriter, r *http.Request) {
		s.text(w, InstanceHostname(s.projectOf(r)))
	})
	// Zone is returned in its fully qualified form, because clients parse the
	// last path segment out of it and a bare zone name breaks that.
	mux.HandleFunc("/computeMetadata/v1/instance/zone", func(w http.ResponseWriter, r *http.Request) {
		s.text(w, fmt.Sprintf("projects/%s/zones/%s", s.projectNumber(r), DefaultZone))
	})
	mux.HandleFunc("/computeMetadata/v1/instance/machine-type", func(w http.ResponseWriter, r *http.Request) {
		s.text(w, "projects/"+s.projectNumber(r)+"/machineTypes/cloudburrow-local")
	})

	mux.HandleFunc("/computeMetadata/v1/instance/service-accounts/", s.serviceAccounts)

	// The token endpoint the generated credentials point at. It is not part
	// of the metadata contract; it is here so that an ADC file can name a
	// token URI that never leaves the machine.
	mux.HandleFunc("/token", s.token)
	mux.HandleFunc("/certs", s.certs)
	if s.oauth != nil {
		for _, p := range []string{authplatform.AuthorizePath, authplatform.AuthorizePathV1, authplatform.RevokePath} {
			mux.Handle(p, s.oauth)
		}
	}
	// A service account's public certificates (#1750); see serviceaccountcerts.go.
	for _, p := range []string{saX509Prefix, saJWKPrefix, robotX509Prefix} {
		mux.HandleFunc(p, s.serviceAccountCerts)
	}
	// IAM Credentials (#303), for impersonation; see iamcredentials.go.
	mux.HandleFunc(iamPrefix, s.iamCredentials)
	// The Security Token Service (#1941), for workload identity
	// federation; see sts.go.
	mux.HandleFunc(STSPath, s.sts)
	// OpenID Connect's userinfo (#2279), for
	// openidconnect.googleapis.com; see userinfo.go.
	mux.HandleFunc(UserinfoPath, s.userinfo)

	// metadata.google.internal is the name clients use on GCE; it is in a
	// top-level domain no attacker can register, so a client that maps it
	// here is answered (#676).
	//
	// A workload's own host (#1388) is answered too: its first label is one
	// the Cloud Run adapter issued, under a cluster-local suffix, which no
	// attacker can register any more than cloudburrow-host.
	inner := s.requireFlavor(mux)
	guarded := hostguard.Wrap(inner, "metadata.google.internal")
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// A pod's connection through its node's relay (#3388) carries the
		// node's token, which no web page on this machine can send, so the
		// DNS-rebinding defence has nothing to defend against: the pods of
		// an earlier release dial their account's host of then
		// (legacyhost.go).
		if _, ok := podOf(r); ok {
			if !s.servePodPath(w, r) {
				inner.ServeHTTP(w, r)
			}
			return
		}
		if _, ok := s.workloadAccount(r); ok {
			inner.ServeHTTP(w, r)
			return
		}
		if _, ok := hostProject(r); ok {
			inner.ServeHTTP(w, r)
			return
		}
		guarded.ServeHTTP(w, r)
	})
}

// DefaultZone is the zone reported to clients.
const DefaultZone = "us-central1-a"

// InstanceName is the metadata server's instance/name.
const InstanceName = "cloudburrow-local"

// InstanceHostname is the metadata server's instance/hostname for project:
// the internal DNS name Compute Engine gives an instance in a zone.
func InstanceHostname(project string) string {
	return InstanceName + "." + DefaultZone + ".c." + project + ".internal"
}

// requireFlavor enforces the anti-SSRF header Google's metadata server
// requires.
//
// Without it, any web page a developer visited could read tokens from
// 169.254.169.254 by making a plain cross-origin request, and a local
// server that accepts requests a real one rejects teaches code to work here
// and fail in production. Which callers are minted a token at all is
// accountOf's (#3388).
func (s *Server) requireFlavor(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set(FlavorHeader, FlavorValue)
		// The token exchange is an OAuth endpoint, not a metadata one, and
		// clients do not send the header to it.
		// So is IAM Credentials: it is a Google API, called by its own
		// clients, which have never heard of the metadata header.
		// And a service account's public certificates (#1750), which any
		// verifier fetches as www.googleapis.com serves them.
		// And the Security Token Service (#1941), another Google API.
		// And the OAuth endpoints of the local clients (#2030), which a
		// browser and an application reach.
		// And OpenID Connect's userinfo (#2279), another Google API.
		if r.URL.Path == "/token" || r.URL.Path == "/certs" || r.URL.Path == STSPath || r.URL.Path == UserinfoPath || strings.HasPrefix(r.URL.Path, iamPrefix) || isCertPath(r.URL.Path) ||
			r.URL.Path == authplatform.AuthorizePath || r.URL.Path == authplatform.AuthorizePathV1 || r.URL.Path == authplatform.RevokePath {
			next.ServeHTTP(w, r)
			return
		}
		if r.Header.Get(FlavorHeader) != FlavorValue {
			http.Error(w, "Metadata-Flavor: Google header is required", http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// serviceAccounts handles everything under the service-accounts tree.
//
// Both "default" and the account's own email must work, because clients use
// whichever they were configured with and treat a 404 as "no such account"
// rather than "wrong alias".
//
// The account is the workload's own when it reached this server under its
// cloudburrow-sa- host (#1388), as Cloud Run names a revision's service
// account, and the instance's otherwise.
func (s *Server) serviceAccounts(w http.ResponseWriter, r *http.Request) {
	const prefix = "/computeMetadata/v1/instance/service-accounts/"
	rest := strings.TrimPrefix(r.URL.Path, prefix)
	email, mint := s.accountOf(r)

	if rest == "" {
		// ?recursive=true is every account's attributes as JSON, keyed by
		// "default" and the email, as GCE answers it; the Java auth library
		// (1.40) reads it before a ComputeEngineCredentials refresh (#2358).
		if r.URL.Query().Get("recursive") == "true" {
			acct := map[string]any{
				"aliases": []string{"default"},
				"email":   email,
				"scopes":  []string{"https://www.googleapis.com/auth/cloud-platform"},
			}
			writeJSON(w, map[string]any{"default": acct, email: acct})
			return
		}
		s.text(w, "default/\n"+email+"/\n")
		return
	}

	account, field, _ := strings.Cut(rest, "/")
	if account != "default" && account != email {
		// One of the instance's own service pods acting as a service
		// agent (#3413): the token Google's service would present for
		// it, so the called API's IAM judges the agent.
		if field == "token" && mint && s.agentTokens != nil && IsServiceAgentEmail(account) && s.servicePod(r) {
			if tok := s.agentTokens(account); tok != "" {
				writeTokenJSON(w, tok)
				return
			}
		}
		http.Error(w, "service account not found", http.StatusNotFound)
		return
	}

	switch field {
	case "":
		// ?recursive=true is the account's attributes as JSON, as GCE
		// answers it; Python's google-auth reads the email and scopes this
		// way before every compute_engine refresh (#2038).
		if r.URL.Query().Get("recursive") == "true" {
			writeJSON(w, map[string]any{
				"aliases": []string{"default"},
				"email":   email,
				"scopes":  []string{"https://www.googleapis.com/auth/cloud-platform"},
			})
			return
		}
		s.text(w, "aliases\nemail\nidentity\nscopes\ntoken\n")
	case "email":
		s.text(w, email)
	case "aliases":
		s.text(w, "default")
	case "scopes":
		s.text(w, "https://www.googleapis.com/auth/cloud-platform\n")
	case "token":
		if !mint {
			refuseMint(w)
			return
		}
		if s.servicePod(r) {
			writeTokenJSON(w, s.creds.MintServiceAccessTokenFor(email, TokenTTL))
			return
		}
		s.writeAccessToken(w, email)
	case "identity":
		if !mint {
			refuseMint(w)
			return
		}
		audience := r.URL.Query().Get("audience")
		if audience == "" {
			// Google returns 400 here, and a client that forgot the audience
			// needs to see that rather than receive a token for nothing.
			http.Error(w, "non-empty audience parameter required", http.StatusBadRequest)
			return
		}
		tok, err := s.creds.MintIDTokenFor(email, audience, time.Now(), TokenTTL)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		s.text(w, tok)
	default:
		http.Error(w, "unknown metadata key", http.StatusNotFound)
	}
}

// writeAccessToken mints a token for email (issued.go) and writes it. It
// is never the owner's (#3402): see writeOwnerAccessToken.
func (s *Server) writeAccessToken(w http.ResponseWriter, email string) {
	writeTokenJSON(w, s.creds.MintAccessTokenFor(email, TokenTTL))
}

// writeOwnerAccessToken mints a token for the instance's own identity
// (MintOwnerAccessToken, #3402) and writes it: only for a caller already
// shown to be the instance (the fixture's assertion, gcloud-setup's
// refresh token).
func (s *Server) writeOwnerAccessToken(w http.ResponseWriter) {
	writeTokenJSON(w, s.creds.MintOwnerAccessToken(TokenTTL))
}

func writeTokenJSON(w http.ResponseWriter, tok string) {
	w.Header().Set("Content-Type", "application/json")
	fmt.Fprintf(w, `{"access_token":%q,"expires_in":%d,"token_type":"Bearer"}`,
		tok, int(TokenTTL.Seconds()))
}

// token is the OAuth endpoint the generated ADC file points at.
//
// An assertion that does not verify is still answered. CloudBurrow
// authenticates nothing, and refusing here would imply a guarantee the rest
// of the system does not make; it only decides which account the token is
// recorded for (issued.go).
// What it does check is that an assertion was sent at all, so a client that
// is silently sending nothing finds out.
func (s *Server) token(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "token exchange requires POST", http.StatusMethodNotAllowed)
		return
	}
	if err := r.ParseForm(); err != nil {
		http.Error(w, "malformed token request", http.StatusBadRequest)
		return
	}
	if s.oauthToken(w, r) {
		return
	}
	// gcloud-setup's gcloud credential (#2303): an authorized_user whose
	// refresh token this instance derived, refreshed as Google's token
	// endpoint refreshes one, for the instance's own account, as the
	// fixture's assertion is.
	if rt := r.PostForm.Get("refresh_token"); r.PostForm.Get("grant_type") == "refresh_token" && rt != "" &&
		subtle.ConstantTimeCompare([]byte(rt), []byte(s.creds.GcloudRefreshToken())) == 1 {
		s.writeOwnerAccessToken(w)
		return
	}
	// A console terminal session's credential (sessions.go, #3413).
	if rt := r.PostForm.Get("refresh_token"); r.PostForm.Get("grant_type") == "refresh_token" && rt != "" {
		if tok, ok := s.creds.SessionAccessToken(rt); ok {
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprintf(w, `{"access_token":%q,"expires_in":%d,"token_type":"Bearer"}`, tok, int(SessionTokenTTL.Seconds()))
			return
		}
	}
	if r.PostForm.Get("assertion") == "" && r.PostForm.Get("refresh_token") == "" {
		http.Error(w, `{"error":"invalid_request","error_description":"missing assertion"}`,
			http.StatusBadRequest)
		return
	}
	// The token is minted for the account the assertion names when this
	// instance's key signed it (the ADC fixture's), and for no account
	// otherwise: it is still served, but no check that needs an account
	// (Memorystore's IAM auth, #1614) passes with it.
	email, owner, refuse := s.creds.assertionIdentity(r.PostForm.Get("assertion"))
	if refuse {
		// A service account key that is disabled or deleted, or whose
		// account is (#1747): Google's token endpoint answers the same.
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":"invalid_grant","error_description":"Invalid JWT Signature."}`))
		return
	}
	if owner {
		s.writeOwnerAccessToken(w)
		return
	}
	s.writeAccessToken(w, email)
}

// oauthToken answers a token request whose client is a local OAuth
// client (#2030), as Google's token endpoint answers it, and says whether
// it was one.
func (s *Server) oauthToken(w http.ResponseWriter, r *http.Request) bool {
	if s.oauth == nil {
		return false
	}
	id, secret, basic := r.BasicAuth()
	if !basic {
		id = r.PostForm.Get("client_id")
	}
	if !s.oauth.Store.Knows(id) {
		return false
	}
	if !basic {
		id, secret = "", ""
	}
	g, oerr := s.oauth.Store.Exchange(r.PostForm, id, secret)
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	if oerr != nil {
		w.WriteHeader(oerr.Code)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": oerr.OAuth, "error_description": oerr.Detail})
		return true
	}
	// A grant's email is the authorization endpoint's own user (Approve
	// is given only Endpoints.User, the instance's identity): its token is
	// the owner's (#3402), minted as such, not decided by the email.
	access := ""
	if s.oauth.User != "" && strings.EqualFold(g.Email, s.oauth.User) && strings.EqualFold(s.oauth.User, s.creds.Email) {
		access = s.creds.MintOwnerAccessToken(TokenTTL)
	} else {
		access = s.creds.MintAccessTokenFor(g.Email, TokenTTL)
	}
	out := map[string]any{"access_token": access,
		"expires_in": int(TokenTTL.Seconds()), "token_type": "Bearer", "scope": g.Scope}
	if g.RefreshToken != "" {
		out["refresh_token"] = g.RefreshToken
	}
	if slices.Contains(strings.Fields(g.Scope), "openid") {
		if tok, err := s.creds.MintIDTokenFor(g.Email, g.ClientID, time.Now(), TokenTTL); err == nil {
			out["id_token"] = tok
		}
	}
	_ = json.NewEncoder(w).Encode(out)
	return true
}

// certs serves the public key, so a client configured to fetch certificates
// from this instance does not reach out to Google.
func (s *Server) certs(w http.ResponseWriter, r *http.Request) {
	body, err := s.creds.JWKS()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(body)
}

func (s *Server) text(w http.ResponseWriter, body string) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	_, _ = w.Write([]byte(body))
}

// UseListener makes Start serve ln, already bound to the server's address,
// rather than bind that address itself: the caller that chose an
// OS-assigned port before anything named it (#2399) holds it from then on.
// It is used once; a later Start binds the address again.
func (s *Server) UseListener(ln net.Listener) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.held = ln
}

// Start binds the listener and begins serving. It does not block.
func (s *Server) Start(ctx context.Context) error {
	s.mu.Lock()
	ln := s.held
	s.held = nil
	s.mu.Unlock()
	if ln == nil {
		var err error
		if ln, err = portrange.ListenContext(ctx, "tcp", net.JoinHostPort(s.host, fmt.Sprint(s.port))); err != nil {
			return fmt.Errorf("bind metadata port %d: %w", s.port, err)
		}
	}

	// A pod's connection, through its node's relay, says which pod it is
	// (podchannel.go, #3388).
	ln = newRelayListener(ln, s.creds)
	srv := &http.Server{Handler: s.Handler(), ReadHeaderTimeout: 5 * time.Second, ConnContext: connContext}
	done := make(chan struct{})

	s.mu.Lock()
	s.ln, s.srv, s.done = ln, srv, done
	s.mu.Unlock()

	go func() {
		defer close(done)
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			_ = err
		}
	}()
	return nil
}

// Stop shuts the server down within ctx's deadline.
func (s *Server) Stop(ctx context.Context) error {
	s.mu.Lock()
	srv, done := s.srv, s.done
	s.srv = nil
	s.mu.Unlock()

	if srv == nil {
		return nil
	}
	err := srv.Shutdown(ctx)
	if err != nil {
		_ = srv.Close()
	}
	if done != nil {
		select {
		case <-done:
		case <-ctx.Done():
		}
	}
	return err
}
