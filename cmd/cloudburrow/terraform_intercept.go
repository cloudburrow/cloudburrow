package main

import (
	"debug/buildinfo"
	"fmt"
	"io"
	"net/url"
	"path/filepath"
	"slices"
	"strings"

	runadapter "github.com/cloudburrow/cloudburrow/internal/adapter/run"
	"github.com/cloudburrow/cloudburrow/internal/config"
	"github.com/cloudburrow/cloudburrow/internal/metadata"
)

// `cloudburrow terraform --intercept-hardcoded` (#1578): an opt-in, local
// HTTPS intercept for the calls hashicorp/google makes to a fixed Google
// host whatever its custom endpoints say.
//
// The two locations data sources (8.4.0 to 8.12.0 and main, re-read
// 2026-11-21) list at literal URLs: google_cloud_run_locations at
// https://run.googleapis.com/v1/projects/{{project}}/locations and
// google_artifact_registry_locations at
// https://artifactregistry.googleapis.com/v1/projects/{{project}}/locations.
// Without the flag the wrapper refuses a module declaring either; with it,
// they are served by the Run port (Cloud Run v1's list, and Artifact
// Registry's under ArtifactRegistryPrefix) and no longer refused.
//
// The list data sources google_storage_buckets, google_projects and
// google_folders (#1304) and, through provider 8.10.0,
// google_iam_testable_permissions do the same at storage.googleapis.com,
// cloudresourcemanager.googleapis.com and iam.googleapis.com. With the flag
// those list paths alone are served by the Storage and Resource Manager
// ports, and the four are no longer refused.
//
// When a plan's google_bigquery_table schema drops a column, the provider
// lists the table's row access policies at
// https://bigquery.googleapis.com/bigquery/v2/projects/P/datasets/D/tables/T/rowAccessPolicies
// (bigQueryTableHasRowAccessPolicy in resource_bigquery_table.go, 8.4.0 to
// 8.12.0 and main), whatever big_query_custom_endpoint or universe_domain
// say: the URL is a literal, SendRequest sends it as given, and the
// provider's HTTP client has no host rewriting. It ignores that call's
// error, so without this the plan goes ahead in place even where Google's
// would replace the table.
//
// Under TF_LOG at DEBUG or TRACE the provider asks
// https://openidconnect.googleapis.com/v1/userinfo for the identity it logs
// (GetCurrentUserEmail in transport/config.go, 8.12.0, read 2026-11-28),
// a literal no endpoint argument moves (#2279). With the flag it is served
// by the metadata server's OpenID Connect userinfo (internal/metadata's
// userinfo.go): the account the provider's token stands for. So is the
// data source google_client_openid_userinfo, which asks the same URL:
// without the flag the wrapper refuses a module declaring it.
//
// With the flag, for every subcommand that calls the provider (not init),
// the wrapper runs the binary alone behind the shared per-process intercept
// (intercept.go: an ephemeral CA name-constrained to the intercepted hosts,
// only its certificate written, and a loopback proxy that serves those hosts
// from the instance's fronts and refuses everything else), with HTTPS_PROXY
// and HTTP_PROXY at that proxy, NO_PROXY reset to loopback, SSL_CERT_FILE
// and SSL_CERT_DIR naming only that CA, and GODEBUG
// x509sslcertoverrideplatform=1, so a provider built with Go 1.27 or later
// uses that file on macOS too. A provider built with an earlier Go on macOS
// ignores SSL_CERT_FILE and keeps the system's trust; its call then fails
// the TLS check (still locally) and the wrapper says so. Linux honours
// SSL_CERT_FILE with every Go version.

// interceptedHost is one fixed Google host the intercept serves locally.
type interceptedHost struct {
	host    string         // the provider's literal host, port 443
	service config.Service // the terraformEndpoints row whose front serves it
	attr    string         // that row's provider argument, for its host and port
	prefix  string         // the paths under it are sent on ("" for none)
	suffix  string         // and of those only the ones ending so ("" for all)
	paths   []string       // and these exact paths; anything else is 403
	under   string         // prepended to the path on the front ("" for none)
	unlocks []string       // the data sources unpointedResources no longer refuses
}

var interceptedHosts = []interceptedHost{
	{host: "bigquery.googleapis.com", service: config.ServiceBigQuery, attr: "big_query_custom_endpoint", prefix: "/bigquery/v2/"},
	// cloud_run_v2_custom_endpoint for the Run port's address: the v1
	// argument's host is {{location}}-run.localhost on loopback, a template.
	{host: "run.googleapis.com", service: config.ServiceRun, attr: "cloud_run_v2_custom_endpoint", prefix: "/v1/projects/",
		unlocks: []string{"google_cloud_run_locations"}},
	// The Run port's plain /v1/projects/{p}/locations is Cloud Run v1's
	// list; Artifact Registry's is under run.ArtifactRegistryPrefix.
	{host: "artifactregistry.googleapis.com", service: config.ServiceRun, attr: "artifact_registry_custom_endpoint", prefix: "/v1/projects/",
		under: runadapter.ArtifactRegistryPrefix, unlocks: []string{"google_artifact_registry_locations"}},
	// OpenID Connect's userinfo (#2279), on the metadata server, whose
	// iam_credentials_ row gives its address; only /v1/userinfo.
	// The data source google_client_openid_userinfo asks it too.
	{host: "openidconnect.googleapis.com", service: metadataEndpoint, attr: "iam_credentials_custom_endpoint", paths: []string{metadata.UserinfoPath},
		unlocks: []string{"google_client_openid_userinfo"}},
	// The three list data sources #1304 found (8.4.0 to 8.12.0 and main,
	// re-read 2026-11-29): google_storage_buckets lists at a literal
	// https://storage.googleapis.com/storage/v1/b, google_projects at
	// https://cloudresourcemanager.{universe}/v1/projects and
	// google_folders at https://cloudresourcemanager.googleapis.com/v3/folders
	// (data_source_google_storage_buckets.go, data_source_google_projects.go,
	// data_source_google_folders.go). Only those list paths are sent on.
	{host: "storage.googleapis.com", service: config.ServiceStorage, attr: "storage_custom_endpoint", paths: []string{"/storage/v1/b"},
		unlocks: []string{"google_storage_buckets"}},
	{host: "cloudresourcemanager.googleapis.com", service: resourceManagerEndpoint, attr: "resource_manager_custom_endpoint",
		paths: []string{"/v1/projects", "/v3/folders"}, unlocks: []string{"google_projects", "google_folders"}},
	// google_iam_testable_permissions posts to a literal
	// https://iam.googleapis.com/v1/permissions:queryTestablePermissions
	// through 8.10.0; 8.11.0 and later build it from iam_beta_custom_endpoint
	// (testablePermissionsPointable). The Resource Manager port serves it.
	{host: "iam.googleapis.com", service: resourceManagerEndpoint, attr: "iam_custom_endpoint",
		paths: []string{"/v1/permissions:queryTestablePermissions"}, unlocks: []string{"google_iam_testable_permissions"}},
	// google_cloud_asset_search_all_resources (#2361) gets a literal
	// https://cloudasset.googleapis.com/v1/{scope}:searchAllResources
	// (data_source_google_cloud_asset_search_all_resources.go, 8.12.0, read
	// 2026-12-01), which cloud_asset_custom_endpoint does not move; the
	// Resource Manager port serves it. Only that method is sent on.
	{host: "cloudasset.googleapis.com", service: resourceManagerEndpoint, attr: "cloud_asset_custom_endpoint",
		prefix: "/v1/", suffix: ":searchAllResources", unlocks: []string{"google_cloud_asset_search_all_resources"}},
}

// interceptRoutes are the intercepted hosts cfg's instance serves, each
// with its front's scheme and address.
func interceptRoutes(cfg config.Config) (map[string]*url.URL, error) {
	set, _ := terraformSettings(cfg)
	routes := map[string]*url.URL{}
	for _, h := range interceptedHosts {
		for _, e := range set {
			if e.service != h.service || e.attr != h.attr {
				continue
			}
			u, err := url.Parse(e.url)
			if err != nil {
				return nil, err
			}
			routes[h.host] = &url.URL{Scheme: u.Scheme, Host: u.Host}
		}
	}
	return routes, nil
}

// interceptUnlocked drops from families the data sources the intercept
// serves for cfg's instance, so a module declaring one is no longer refused.
func interceptUnlocked(cfg config.Config, families []unpointedPrefix) []unpointedPrefix {
	routes, err := interceptRoutes(cfg)
	if err != nil {
		return families
	}
	unlocked := map[string]bool{}
	for _, h := range interceptedHosts {
		if routes[h.host] != nil {
			for _, d := range h.unlocks {
				unlocked[d] = true
			}
		}
	}
	var out []unpointedPrefix
	for _, f := range families {
		if !unlocked[f.prefix] {
			out = append(out, f)
		}
	}
	return out
}

// interceptFlag is the wrapper's own flag that turns the intercept on.
const interceptFlag = "intercept-hardcoded"

// terraformIntercept is the wrapper's running intercept (intercept.go).
type terraformIntercept struct{ *localIntercept }

// startIntercept starts the intercept for cfg's instance. It fails when no
// intercepted host's service is served, since there is nowhere to send it.
func startIntercept(cfg config.Config, log io.Writer) (*terraformIntercept, error) {
	routes, err := interceptRoutes(cfg)
	if err != nil {
		return nil, err
	}
	served := map[string]interceptRoute{}
	var hosts []string
	for _, h := range interceptedHosts {
		if routes[h.host] != nil {
			prefix, suffix, paths := h.prefix, h.suffix, h.paths
			served[h.host] = interceptRoute{to: routes[h.host], under: h.under,
				allow: func(p string) bool {
					return prefix != "" && strings.HasPrefix(p, prefix) && strings.HasSuffix(p, suffix) || slices.Contains(paths, p)
				}}
			hosts = append(hosts, h.host)
		}
	}
	if len(hosts) == 0 {
		return nil, fmt.Errorf("--%s: this instance serves none of the services it intercepts (BigQuery, Cloud Run, Artifact Registry, the metadata server's userinfo, Storage, Resource Manager)", interceptFlag)
	}
	ic, err := startLocalIntercept(cfg.InstanceDir(), "terraform-intercept-", "cloudburrow terraform --"+interceptFlag, hosts, served, log)
	if err != nil {
		return nil, err
	}
	return &terraformIntercept{ic}, nil
}

// env is the binary's environment: base without any proxy or trust setting
// of its own, plus the intercept's: SSL_CERT_FILE and SSL_CERT_DIR naming
// only its CA, and GODEBUG x509sslcertoverrideplatform=1.
func (ic *terraformIntercept) env(base []string, bindAddress string) []string {
	var kept []string
	godebug := ""
	for _, kv := range base {
		if v, ok := strings.CutPrefix(kv, "GODEBUG="); ok {
			godebug = v
			continue
		}
		kept = append(kept, kv)
	}
	if godebug != "" {
		godebug += ","
	}
	return append(ic.proxyEnv(kept, bindAddress, "SSL_CERT_FILE", "SSL_CERT_DIR"),
		"SSL_CERT_FILE="+ic.caFile, "SSL_CERT_DIR="+ic.dir,
		"GODEBUG="+godebug+"x509sslcertoverrideplatform=1")
}

func interceptedHostNames() []string {
	var out []string
	for _, h := range interceptedHosts {
		out = append(out, h.host)
	}
	return out
}

// interceptTrustWarning names, on macOS, google providers for macOS in the
// module's .terraform directory built with a Go older than 1.27, which
// ignore SSL_CERT_FILE there. A provider for another OS (linux_amd64, when
// the terraform binary is a shim that runs it in a Linux container, as the
// compat harness's tools container does) honours it, so it is not named. "" when there are none or this is not
// macOS.
func interceptTrustWarning(dir, goos string) string {
	if goos != "darwin" {
		return ""
	}
	bins, _ := filepath.Glob(filepath.Join(dir, ".terraform", "providers", "*", "hashicorp", "google", "*", "darwin_*", "terraform-provider-google*"))
	var old []string
	for _, b := range bins {
		info, err := buildinfo.ReadFile(b)
		if err != nil || !goBefore127(info.GoVersion) {
			continue
		}
		old = append(old, filepath.Base(b)+" ("+info.GoVersion+")")
	}
	if len(old) == 0 {
		return ""
	}
	return fmt.Sprintf("cloudburrow terraform: --%s: %s was built with a Go before 1.27, which on macOS ignores SSL_CERT_FILE; "+
		"its calls to %s will fail their TLS check (locally: nothing reaches Google)", interceptFlag, strings.Join(old, ", "),
		strings.Join(interceptedHostNames(), ", "))
}

// goBefore127 reports whether a "go1.N[.P]" version is before go1.27.
func goBefore127(v string) bool {
	rest, ok := strings.CutPrefix(v, "go1.")
	if !ok {
		return false
	}
	minor := rest
	if i := strings.IndexAny(rest, ".-+ "); i >= 0 {
		minor = rest[:i]
	}
	n := 0
	for _, c := range minor {
		if c < '0' || c > '9' {
			return false
		}
		n = n*10 + int(c-'0')
	}
	return n < 27
}
