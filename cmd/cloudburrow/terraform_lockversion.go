package main

import (
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

// google_iam_testable_permissions (#1578) posts to a literal
// https://iam.googleapis.com/v1/permissions:queryTestablePermissions in
// hashicorp/google and google-beta through 8.10.0. From 8.11.0 (read in
// both providers' data_source_google_iam_testable_permissions.go at
// v8.10.0, v8.11.0 and v8.12.0 on 2026-11-29) the URL is
// BaseUrl(iambeta.Product) + "permissions:queryTestablePermissions", and
// iam_beta_custom_endpoint, which the wrapper sets to the Resource Manager
// port, moves it. So the wrapper refuses the data source only when the
// module's dependency lock does not show every google provider at 8.11.0
// or later; with --intercept-hardcoded it is served either way.

// testablePermissionsFrom is the first provider version whose
// google_iam_testable_permissions honours iam_beta_custom_endpoint.
var testablePermissionsFrom = [3]int{8, 11, 0}

var lockedGoogle = regexp.MustCompile(`(?m)^provider\s+"[^"/]+/hashicorp/(google|google-beta)"\s*\{[^}]*?\bversion\s*=\s*"([^"]+)"`)

// testablePermissionsPointable reports whether dir's .terraform.lock.hcl
// locks at least one hashicorp/google or google-beta provider and every one
// at testablePermissionsFrom or later.
func testablePermissionsPointable(dir string) bool {
	b, err := os.ReadFile(filepath.Join(dir, ".terraform.lock.hcl"))
	if err != nil {
		return false
	}
	ms := lockedGoogle.FindAllSubmatch(b, -1)
	if len(ms) == 0 {
		return false
	}
	for _, m := range ms {
		v, pre, ok := parseProviderVersion(string(m[2]))
		// A pre-release comes before its version.
		if !ok || versionLess(v, testablePermissionsFrom) || pre && v == testablePermissionsFrom {
			return false
		}
	}
	return true
}

// lockUnlocked drops from families the data sources the locked providers
// in dir point at the instance themselves.
func lockUnlocked(dir string, families []unpointedPrefix) []unpointedPrefix {
	if !testablePermissionsPointable(dir) {
		return families
	}
	var out []unpointedPrefix
	for _, f := range families {
		if f.prefix != "google_iam_testable_permissions" {
			out = append(out, f)
		}
	}
	return out
}

// parseProviderVersion reads "MAJOR.MINOR.PATCH", reporting whether a
// pre-release suffix follows and ignoring a build suffix.
func parseProviderVersion(s string) (v [3]int, pre bool, ok bool) {
	if i := strings.IndexByte(s, '+'); i >= 0 {
		s = s[:i]
	}
	if i := strings.IndexByte(s, '-'); i >= 0 {
		s, pre = s[:i], true
	}
	parts := strings.Split(s, ".")
	if len(parts) != 3 {
		return v, pre, false
	}
	for i, p := range parts {
		n, err := strconv.Atoi(p)
		if err != nil || n < 0 {
			return v, pre, false
		}
		v[i] = n
	}
	return v, pre, true
}

func versionLess(a, b [3]int) bool {
	for i := range a {
		if a[i] != b[i] {
			return a[i] < b[i]
		}
	}
	return false
}
