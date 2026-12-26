//go:build compat

package compat

import (
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/cloudburrow/cloudburrow/internal/unserved"
)

// The local-only guard (#1975). Every test here runs its tool in the tools
// container (#2174), with no proxy variable, so a request the guard missed
// fails at the internal network's block rather than leaving the machine,
// and is logged as an escape, which fails the test; the test tells the two
// apart: a refusal is CloudBurrow's message, not a connection error.

const refusedLocally = "CloudBurrow refused this request locally"

// TestTerraformRefusesAnUnservedResourceLocally: a google_dns_managed_zone,
// which no instance serves, applied through `cloudburrow terraform`, fails
// with the instance's refusal naming dns_custom_endpoint. Before #1975 the
// provider sent it to dns.googleapis.com. (It used Workflows until #1986
// served it.)
func TestTerraformRefusesAnUnservedResourceLocally(t *testing.T) {
	h := New(t)
	h.Endpoint(EnvResourceManager) // the refusal is served on its port
	m := newTFModule(t)
	m.write(`
resource "google_dns_managed_zone" "z" {
  name     = "localonly"
  dns_name = "localonly.example.com."
}
`)
	m.must("init", "-input=false", "-no-color")
	out, err := m.tf("apply", "-auto-approve", "-input=false", "-no-color")
	if err == nil {
		t.Fatalf("apply of an unserved resource succeeded:\n%s", lastLines(out, 20))
	}
	if !strings.Contains(out, refusedLocally) || !strings.Contains(out, "dns_custom_endpoint") {
		t.Errorf("apply failed, but not with CloudBurrow's refusal naming dns_custom_endpoint:\n%s", lastLines(out, 30))
	}
	if strings.Contains(out, "proxyconnect") || strings.Contains(out, "googleapis.com") {
		t.Errorf("the provider tried Google:\n%s", lastLines(out, 30))
	}
}

// TestGcloudRefusesAnUnservedAPILocally: `gcloud dns managed-zones list`,
// an API no instance serves, through gcloud-setup's configuration, fails at
// once with the instance's refusal naming the dns override (a 400, which
// gcloud does not retry), never at Google.
func TestGcloudRefusesAnUnservedAPILocally(t *testing.T) {
	h := New(t)
	h.Endpoint(EnvResourceManager)
	gcloud := gcloudBinary(t)
	cli := os.Getenv(EnvCLI)
	if cli == "" {
		t.Skipf("%s is not set", EnvCLI)
	}
	gdir := t.TempDir()
	name := gcloudSetup(t, cli, gdir)
	conf, _ := os.ReadFile(filepath.Join(gdir, "configurations", "config_"+name))
	if !strings.Contains(string(conf), "\ndns = http://") || !strings.Contains(string(conf), unserved.PathPrefix+"dns/") {
		t.Fatalf("the configuration does not refuse dns:\n%s", conf)
	}
	cmd := exec.Command(gcloud, "dns", "managed-zones", "list", "--project", h.Project(), "--quiet")
	cmd.Env = append(gcloudTargetEnv(toolEnv()), "CLOUDSDK_CONFIG="+gdir, "CLOUDSDK_ACTIVE_CONFIG_NAME="+name)
	b, err := cmd.CombinedOutput()
	out := string(b)
	if err == nil {
		t.Fatalf("gcloud dns managed-zones list succeeded:\n%s", out)
	}
	if !strings.Contains(out, refusedLocally) || !strings.Contains(out, "dns is not served") {
		t.Errorf("gcloud failed, but not with CloudBurrow's refusal:\n%s", lastLines(out, 20))
	}
	if strings.Contains(out, "googleapis.com") || strings.Contains(out, "ProxyError") {
		t.Errorf("gcloud tried Google:\n%s", lastLines(out, 20))
	}
}

// TestEnvRefusesAnUnservedGcloudAPILocally (#1977): in a shell that ran
// `eval "$(cloudburrow env)"` and nothing else (a fresh CLOUDSDK_CONFIG, no
// gcloud-setup), `gcloud dns managed-zones list`, an API no instance
// serves, fails with the instance's refusal. Before #1977 `env` exported
// overrides only for the served APIs, so gcloud sent it to
// dns.googleapis.com (the test used Workflows until #1986 served it). gcloud
// runs in the tools container, whose network fails the test on any request
// bound off the machine. gcloud presents the credential `env` names (the
// authorized_user CLOUDSDK_AUTH_CREDENTIAL_FILE_OVERRIDE names), as every call needs
// one (#3413): with no account it would stop before sending anything ("You
// do not currently have an active account selected"), which would prove
// nothing.
func TestEnvRefusesAnUnservedGcloudAPILocally(t *testing.T) {
	h := New(t)
	h.Endpoint(EnvResourceManager)
	gcloud := gcloudBinary(t)
	cli := os.Getenv(EnvCLI)
	if cli == "" {
		t.Skipf("%s is not set", EnvCLI)
	}
	// The variables are evaluated by the shell, never printed.
	script := `eval "$("$CB_CLI" env "$@")" || exit 97
case "$CLOUDSDK_API_ENDPOINT_OVERRIDES_DNS" in
*` + unserved.PathPrefix + `dns/) ;;
*) echo "cloudburrow env does not refuse dns" >&2; exit 98 ;;
esac
exec "$CB_GCLOUD" dns managed-zones list --project "$CB_PROJECT" --quiet`
	cmd := exec.Command("bash", append([]string{"-c", script, "bash"}, cliArgs()...)...)
	cmd.Env = append(gcloudTargetEnv(os.Environ()), "CB_CLI="+cli, "CB_GCLOUD="+gcloud, "CB_PROJECT="+h.Project(),
		"CLOUDSDK_CONFIG="+t.TempDir(), "CLOUDSDK_CORE_DISABLE_PROMPTS=1", "CLOUDSDK_CORE_DISABLE_USAGE_REPORTING=true",
		"CLOUDSDK_COMPONENT_MANAGER_DISABLE_UPDATE_CHECK=true", "CLOUDSDK_CORE_CHECK_GCE_METADATA=false")
	cmd.Env = withoutProxy(cmd.Env)
	b, err := cmd.CombinedOutput()
	out := string(b)
	if code := cmd.ProcessState.ExitCode(); code == 97 || code == 98 {
		t.Fatalf("before gcloud ran (exit %d):\n%s", code, lastLines(out, 5))
	}
	if err == nil {
		t.Fatalf("gcloud dns managed-zones list succeeded:\n%s", out)
	}
	if !strings.Contains(out, refusedLocally) || !strings.Contains(out, "dns is not served") {
		t.Errorf("gcloud failed, but not with CloudBurrow's refusal:\n%s", lastLines(out, 20))
	}
	if strings.Contains(out, "googleapis.com") || strings.Contains(out, "ProxyError") {
		t.Errorf("gcloud tried Google:\n%s", lastLines(out, 20))
	}
}

// TestPinnedToolsGainNoUnmappedEndpoint reads the endpoint settings of the
// real pinned tools, as scripts/endpoint-inventory.sh does, and fails when
// one has a setting internal/unserved's inventory lacks: a new provider
// argument or gcloud override would otherwise stay at its Google default.
func TestPinnedToolsGainNoUnmappedEndpoint(t *testing.T) {
	t.Run("hashicorp/google", func(t *testing.T) {
		New(t)
		m := newTFModule(t)
		m.write("")
		m.must("init", "-input=false", "-no-color")
		out := m.must("providers", "schema", "-json")
		var schema struct {
			ProviderSchemas map[string]struct {
				Provider struct {
					Block struct {
						Attributes map[string]json.RawMessage `json:"attributes"`
					} `json:"block"`
				} `json:"provider"`
			} `json:"provider_schemas"`
		}
		// The wrapper prints its own lines on stderr; the JSON is the line
		// that starts with {.
		for _, line := range strings.Split(out, "\n") {
			if strings.HasPrefix(line, "{") {
				if err := json.Unmarshal([]byte(line), &schema); err != nil {
					t.Fatal(err)
				}
			}
		}
		p, ok := schema.ProviderSchemas["registry.terraform.io/hashicorp/google"]
		if !ok {
			t.Fatalf("no hashicorp/google schema in:\n%s", lastLines(out, 5))
		}
		var got []string
		for a := range p.Provider.Block.Attributes {
			if strings.HasSuffix(a, "_custom_endpoint") {
				got = append(got, a)
			}
		}
		sort.Strings(got)
		if want := unserved.TerraformEndpoints(false); !slices.Equal(got, want) {
			t.Errorf("hashicorp/google %s's endpoint arguments differ from internal/unserved's inventory; rerun scripts/endpoint-inventory.sh:\n got %d %v\nwant %d", googleProviderVersion, len(got), missing(got, want), len(want))
		}
	})
	t.Run("gcloud", func(t *testing.T) {
		gcloud := gcloudBinary(t)
		cmd := exec.Command(gcloud, "info", "--format=value(installation.sdk_root)")
		cmd.Env = append(append(gcloudTargetEnv(toolEnv()), noMetadataProbe()...), "CLOUDSDK_CONFIG="+t.TempDir())
		root, err := cmd.Output()
		if err != nil {
			t.Fatalf("gcloud info: %v", err)
		}
		// gcloud 593 moved the section into core/properties/sections;
		// earlier releases keep it in core/properties.py.
		// The SDK root is the tools container's, read there.
		lib := path.Join(strings.TrimSpace(string(root)), "lib", "googlecloudsdk", "core")
		src, err := toolReadFile(t, path.Join(lib, "properties", "sections", "api_endpoint_overrides.py"))
		if errors.Is(err, os.ErrNotExist) {
			src, err = toolReadFile(t, path.Join(lib, "properties.py"))
		}
		if err != nil {
			t.Fatal(err)
		}
		got := gcloudOverrideProperties(t, string(src))
		if want := unserved.GcloudOverrides(); !slices.Equal(got, want) {
			t.Errorf("gcloud's api_endpoint_overrides differ from internal/unserved's inventory (gcloud %s); rerun scripts/endpoint-inventory.sh: new %v", unserved.GcloudVersion, missing(got, want))
		}
	})
}

// gcloudOverrideProperties are the names _SectionApiEndpointOverrides adds.
func gcloudOverrideProperties(t *testing.T, src string) []string {
	t.Helper()
	start := strings.Index(src, "class _SectionApiEndpointOverrides")
	if start < 0 {
		t.Fatal("properties.py has no _SectionApiEndpointOverrides")
	}
	body := src[start+1:]
	if end := regexp.MustCompile(`\nclass `).FindStringIndex(body); end != nil {
		body = body[:end[0]]
	}
	var out []string
	for _, m := range regexp.MustCompile(`_Add\(\s*'([a-z0-9_]+)'`).FindAllStringSubmatch(body, -1) {
		out = append(out, m[1])
	}
	sort.Strings(out)
	return out
}

// missing names what got has that want does not.
func missing(got, want []string) []string {
	var out []string
	for _, g := range got {
		if !slices.Contains(want, g) {
			out = append(out, g)
		}
	}
	return out
}
