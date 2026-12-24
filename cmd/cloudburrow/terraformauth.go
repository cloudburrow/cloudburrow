package main

import (
	"encoding/json"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/cloudburrow/cloudburrow/internal/config"
	"github.com/cloudburrow/cloudburrow/internal/metadata"
)

// How `cloudburrow terraform` signs the provider in.
//
// Without IAM enforcement every call is served, and the provider presents
// terraformAccessToken. Under --iam-enforcement=on a served API answers a
// bearer token this instance did not mint with 401 UNAUTHENTICATED, as
// Google does, so "owner" cannot be sent: the provider signs in as a
// principal, with the credentials the user names, the way hashicorp/google
// reads them, in its order:
//
//  1. GOOGLE_OAUTH_ACCESS_TOKEN: an access token, sent as access_token
//     (one this instance minted, such as gcloud auth print-access-token
//     with the local configuration).
//  2. GOOGLE_CREDENTIALS, GOOGLE_CLOUD_KEYFILE_JSON, GCLOUD_KEYFILE_JSON,
//     then GOOGLE_APPLICATION_CREDENTIALS: a service account key file (a
//     path or its JSON), sent as credentials. The provider signs a JWT with
//     the key and exchanges it at the file's token_uri for an access token
//     (the JWT-bearer grant; the provider asks for no self-signed JWT in
//     the default universe), so the token_uri must be this instance's token
//     endpoint, as every key the IAM API here creates has.
//  3. None: the instance's own credentials fixture (the account `env`
//     exports), which holds every permission, as the project's owner.
//
// A file that would have the provider reach Google is refused before
// Terraform runs: a key whose token_uri is another host, an authorized_user
// file (its refresh goes to oauth2.googleapis.com), an external_account or
// impersonated_service_account file, and impersonate_service_account (the
// provider calls iamcredentials.googleapis.com for it, at a URL no endpoint
// argument changes).

// terraformAuth is what the provider block authenticates with: access_token
// when credentials is empty.
type terraformAuth struct {
	accessToken string
	credentials string
}

// terraformOwnerAuth is the provider's sign-in without enforcement.
var terraformOwnerAuth = terraformAuth{accessToken: terraformAccessToken}

// terraformCredentialVars are the provider's credentials variables, in its
// order of precedence.
var terraformCredentialVars = []string{"GOOGLE_CREDENTIALS", "GOOGLE_CLOUD_KEYFILE_JSON", "GCLOUD_KEYFILE_JSON", "GOOGLE_APPLICATION_CREDENTIALS"}

// impersonationArg finds impersonate_service_account set in a module.
var impersonationArg = regexp.MustCompile(`(?m)^\s*impersonate_service_account\s*=`)

// terraformEnforcedAuth is the provider's sign-in on an instance enforcing
// IAM, from getenv and the module in dir, and a cleanup that removes any
// file it wrote.
func terraformEnforcedAuth(cfg config.Config, dir string, getenv func(string) string) (terraformAuth, func(), error) {
	none := func() {}
	if getenv("GOOGLE_IMPERSONATE_SERVICE_ACCOUNT") != "" || moduleImpersonates(dir) {
		return terraformAuth{}, none, fmt.Errorf("refusing to run: impersonate_service_account makes the provider call " +
			"iamcredentials.googleapis.com, which no endpoint argument points here; sign in as the service account " +
			"with a key file (GOOGLE_CREDENTIALS) or an access token (GOOGLE_OAUTH_ACCESS_TOKEN) instead")
	}
	if tok := strings.TrimSpace(getenv("GOOGLE_OAUTH_ACCESS_TOKEN")); tok != "" {
		return terraformAuth{accessToken: tok}, none, nil
	}
	for _, v := range terraformCredentialVars {
		val := strings.TrimSpace(getenv(v))
		if val == "" {
			continue
		}
		body := []byte(val)
		isPath := !strings.HasPrefix(val, "{")
		if isPath {
			b, err := os.ReadFile(val)
			if err != nil {
				return terraformAuth{}, none, fmt.Errorf("%s: %w", v, err)
			}
			body = b
		}
		if err := checkLocalKeyFile(cfg, body); err != nil {
			return terraformAuth{}, none, fmt.Errorf("refusing to run: %s %w", v, err)
		}
		if isPath {
			abs, err := filepath.Abs(val)
			if err != nil {
				return terraformAuth{}, none, err
			}
			return terraformAuth{credentials: abs}, none, nil
		}
		// The JSON itself: written to a file of the run's own, so the
		// provider block names a path rather than the key.
		f, err := os.CreateTemp(cfg.InstanceDir(), "terraform-credentials-*.json")
		if err != nil {
			return terraformAuth{}, none, err
		}
		_, werr := f.Write(body)
		cerr := f.Close()
		path := f.Name()
		cleanup := func() { _ = os.Remove(path) }
		if werr != nil || cerr != nil {
			cleanup()
			return terraformAuth{}, none, fmt.Errorf("write credentials file: %v %v", werr, cerr)
		}
		return terraformAuth{credentials: path}, cleanup, nil
	}
	// The instance's own fixture, as `env` writes it.
	creds, err := metadata.LoadOrCreate(cfg.InstanceDir(), cfg.DefaultProject(), tokenURI(cfg))
	if err != nil {
		return terraformAuth{}, none, err
	}
	path, err := creds.WriteADC(cfg.InstanceDir())
	if err != nil {
		return terraformAuth{}, none, err
	}
	return terraformAuth{credentials: path}, none, nil
}

// iamCredentialsData finds a data source that calls the IAM Credentials
// API with the provider's own token (#1578): generateAccessToken,
// generateIdToken given target_service_account, and signJwt. That API
// authenticates the caller whatever --iam-enforcement says, as Google's
// does (internal/metadata/serviceaccounts.go), so "owner" gets 401.
var iamCredentialsData = regexp.MustCompile(`(?m)^\s*data\s+"google_service_account_(access_token|id_token|jwt)"`)

// moduleCallsIAMCredentials reports whether a .tf file in dir declares one
// of iamCredentialsData's data sources: the provider then signs in as a
// principal (terraformEnforcedAuth), the instance's owner by default,
// though the instance does not enforce IAM.
func moduleCallsIAMCredentials(dir string) bool {
	files, _ := filepath.Glob(filepath.Join(dir, "*.tf"))
	for _, f := range files {
		if strings.HasPrefix(filepath.Base(f), "cloudburrow_providers") {
			continue
		}
		if b, err := os.ReadFile(f); err == nil && iamCredentialsData.Match(b) {
			return true
		}
	}
	return false
}

// payloadReaders are the resources and data sources whose reads return a
// secret's payload (#3385): a secret version, which the provider reads back
// with AccessSecretVersion, global or regional, the version access data
// sources, and a rendered Parameter Manager version, which carries the
// payloads of the secrets it references. With them are the resources whose
// create or read answers other credential material, which needs a
// credential this instance issued too (#3386): a service account key
// (privateKeyData), an API key (getKeyString), an HMAC key (secret), a
// Cloud SQL client certificate (its private key), a Memorystore for Redis
// instance (getAuthString, when AUTH is on), a GKE cluster (its client
// certificate's key, when one is issued) and a Firestore user's
// credentials (its generated password).
var payloadReaders = regexp.MustCompile(`(?m)^\s*(resource|data)\s+"google_(secret_manager_(regional_)?secret_version(_access)?|parameter_manager_(regional_)?parameter_version_render|` +
	`service_account_key|apikeys_key|storage_hmac_key|sql_ssl_cert|redis_instance|container_cluster|firestore_user_creds)"`)

// secretReferences are the arguments by which a resource has the instance
// read a secret for it, which needs a credential this instance issued too
// (#3393): a Cloud Run service's, job's or worker pool's secret_key_ref or
// secret volume, a Cloud Function's secret_environment_variables or
// secret_volumes, a build trigger's available_secrets, secret_env or
// webhook secret, a Dataform repository's token, SSH key or .npmrc
// variables, a Datastream profile's secret_manager_stored_password, a
// Managed Kafka Connect cluster's secret_paths, a Cloud Build connection's
// token versions, and a workflow source calling Secret Manager.
var secretReferences = regexp.MustCompile(`(?m)^\s*(secret_key_ref|secret_environment_variables|secret_volumes|available_secrets|secret_env|` +
	`[a-z_]*_secret_version(_name)?|secret_manager_stored_password|secret_paths)\s*[={]|(?m)^\s*secret\s*[={]|secretmanager\.`)

// moduleReadsPayloads reports whether a .tf file in dir, or in a module
// under it (a local module's directory, or one `init` fetched into
// .terraform/modules), declares one of payloadReaders, or has the
// instance read a secret (secretReferences): Secret Manager
// serves a payload only to a credential this instance issued (#3385), so the
// provider then signs in as a principal (terraformEnforcedAuth), the
// instance's owner by default, though the instance does not enforce IAM.
func moduleReadsPayloads(dir string) bool {
	found := false
	_ = filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			// An unreadable directory is skipped; a file error skips the
			// file.
			if d != nil && d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if d.IsDir() {
			if path != dir && (d.Name() == "providers" && filepath.Base(filepath.Dir(path)) == ".terraform") {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".tf") || strings.HasPrefix(d.Name(), "cloudburrow_providers") {
			return nil
		}
		if b, err := os.ReadFile(path); err == nil && (payloadReaders.Match(b) || secretReferences.Match(b)) {
			found = true
			return filepath.SkipAll
		}
		return nil
	})
	return found
}

// moduleImpersonates reports whether a .tf file in dir sets
// impersonate_service_account.
func moduleImpersonates(dir string) bool {
	files, _ := filepath.Glob(filepath.Join(dir, "*.tf"))
	for _, f := range files {
		if strings.HasPrefix(filepath.Base(f), "cloudburrow_providers") {
			continue
		}
		if b, err := os.ReadFile(f); err == nil && impersonationArg.Match(b) {
			return true
		}
	}
	return false
}

// checkLocalKeyFile accepts a service account key file whose token_uri is
// this instance's token endpoint (a loopback or bind address at its
// metadata port), and refuses anything that would sign in at Google.
func checkLocalKeyFile(cfg config.Config, body []byte) error {
	var f struct {
		Type     string `json:"type"`
		TokenURI string `json:"token_uri"`
	}
	if err := json.Unmarshal(body, &f); err != nil {
		return fmt.Errorf("is not a credentials file: %v", err)
	}
	if f.Type != "service_account" {
		return fmt.Errorf("is a %q credentials file; under IAM enforcement the provider signs in here with a "+
			"service account key this instance issued, or GOOGLE_OAUTH_ACCESS_TOKEN", f.Type)
	}
	u, err := url.Parse(f.TokenURI)
	if err != nil || u.Host == "" {
		return fmt.Errorf("has no usable token_uri")
	}
	host, port := u.Hostname(), u.Port()
	local := host == "localhost" || host == cfg.BindAddress
	if ip := net.ParseIP(host); ip != nil && ip.IsLoopback() {
		local = true
	}
	if !local || port != strconv.Itoa(cfg.Endpoints.Metadata) {
		return fmt.Errorf("names token_uri %s, not this instance's token endpoint (%s): the provider would sign in there", f.TokenURI, tokenURI(cfg))
	}
	return nil
}
