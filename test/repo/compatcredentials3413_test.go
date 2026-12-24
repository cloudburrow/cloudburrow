package repo

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// Every service API needs a credential the instance issued (#3413), so a
// compat environment without CLOUDBURROW_TEST_CREDENTIALS has its clients
// answered 401. compat-env.sh sets only what --only names, and the probes'
// restarted instance, the acceptance run, the browser suite and the
// one-test reruns each name their own list: one without CREDENTIALS
// failed TestSecretManagerAcrossRestart on main. These checks keep every
// list naming it.

// TestEveryCompatShardsListNamesCredentials: each shard's TEST_VARS, and
// PROBE_VARS where it has restart probes, name CREDENTIALS.
func TestEveryCompatShardsListNamesCredentials(t *testing.T) {
	shards := strings.Fields(compatShard(t, "")["COMPAT_SHARDS"] + " " + compatShard(t, "")["COMPAT_NIGHTLY_SHARDS"])
	if len(shards) == 0 {
		t.Fatal("compat-shards.sh names no shards")
	}
	for _, s := range shards {
		vars := compatShard(t, s)
		for _, list := range []string{"TEST_VARS", "PROBE_VARS"} {
			v := vars[list]
			if list == "PROBE_VARS" && v == "" {
				continue
			}
			if !namesCredentials(v) {
				t.Errorf("shard %s: %s=%q does not name CREDENTIALS", s, list, v)
			}
		}
	}
}

// onlyArg is a compat-env.sh call's --only list, quoted or not.
var onlyArg = regexp.MustCompile(`compat-env\.sh"?[^\n]*?--only\s+("[^"]*"|\S+)`)

// varsAssign is a literal BROWSER_VARS or PROBE_VARS list.
var varsAssign = regexp.MustCompile(`\b(BROWSER_VARS|PROBE_VARS|TEST_VARS)=([A-Z][A-Z0-9_,]*)`)

// TestEveryCompatEnvOnlyListNamesCredentials: every literal --only list,
// and every literal BROWSER_VARS, PROBE_VARS or TEST_VARS assignment, in
// the workflows and the scripts names CREDENTIALS. A list built from a
// variable ("$TEST_VARS") is checked where the variable is set.
func TestEveryCompatEnvOnlyListNamesCredentials(t *testing.T) {
	var files []string
	for _, glob := range []string{"../../.github/workflows/*.yml", "../../scripts/*.sh"} {
		m, err := filepath.Glob(glob)
		if err != nil {
			t.Fatal(err)
		}
		files = append(files, m...)
	}
	checked := 0
	for _, f := range files {
		if filepath.Base(f) == "compat-env.sh" {
			continue
		}
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		text := withoutComments(string(b))
		for _, m := range onlyArg.FindAllStringSubmatch(text, -1) {
			list := strings.Trim(m[1], `"`)
			if strings.HasPrefix(list, "$") {
				continue
			}
			checked++
			if !namesCredentials(list) {
				t.Errorf("%s: compat-env.sh --only %s does not name CREDENTIALS", filepath.Base(f), list)
			}
		}
		for _, m := range varsAssign.FindAllStringSubmatch(text, -1) {
			checked++
			if !namesCredentials(m[2]) {
				t.Errorf("%s: %s=%s does not name CREDENTIALS", filepath.Base(f), m[1], m[2])
			}
		}
	}
	// ci.yml's acceptance, one-test and browser lists, arm64's, offline's,
	// verify-local's and remote-compute-shard's at least.
	if checked < 8 {
		t.Fatalf("found %d lists: the patterns no longer match the workflows", checked)
	}
}

// namesCredentials reports whether a comma-separated --only list (which
// may hold shell expansions) names CREDENTIALS.
func namesCredentials(list string) bool {
	for _, v := range strings.Split(list, ",") {
		if strings.TrimSpace(v) == "CREDENTIALS" {
			return true
		}
	}
	return false
}

// withoutComments is text with its whole-line shell and YAML comments
// blanked.
func withoutComments(text string) string {
	lines := strings.Split(text, "\n")
	for i, l := range lines {
		if strings.HasPrefix(strings.TrimSpace(l), "#") {
			lines[i] = ""
		}
	}
	return strings.Join(lines, "\n")
}
