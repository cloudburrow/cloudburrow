package main

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/cloudburrow/cloudburrow/internal/config"
	"github.com/cloudburrow/cloudburrow/internal/metadata"
)

func terraformAuthConfig(t *testing.T) config.Config {
	t.Helper()
	cfg := config.Default()
	cfg.StateDir = t.TempDir()
	cfg.Name = "tfauth"
	cfg.BindAddress = "127.0.0.1"
	cfg.Endpoints.Metadata = 24321
	if err := os.MkdirAll(cfg.InstanceDir(), 0o700); err != nil {
		t.Fatal(err)
	}
	return cfg
}

func envOf(m map[string]string) func(string) string { return func(k string) string { return m[k] } }

// TestTerraformBlocksNeverSendOwner (#3413): a rendered provider block
// signs in with the instance's credentials fixture, never the literal
// "owner", which no API here accepts.
func TestTerraformBlocksNeverSendOwner(t *testing.T) {
	cfg := config.Default()
	set, _ := terraformSettings(cfg)
	for _, override := range []bool{false, true} {
		a := unaligned(terraformProviderBlock(cfg, "google", override, set))
		want := `credentials = "` + filepath.Join(cfg.InstanceDir(), metadata.CredentialsFileName) + `"`
		if strings.Contains(a, `"owner"`) || !strings.Contains(a, want) {
			t.Fatalf("override=%v: the block does not sign in with the fixture:\n%s", override, a)
		}
		if override != strings.Contains(a, "access_token = null") {
			t.Fatalf("override=%v: access_token cleared only in an override:\n%s", override, a)
		}
	}
}

// TestTerraformOverrideReplacesTheModulesCredential (#3413): a module that
// declares its own provider blocks, with a literal access_token or
// credentials, aliased or not, google or google-beta, gets an override
// block for each, which sets the wrapper's credential and nulls the other
// argument, so neither the module's literal wins nor the provider sees
// both.
func TestTerraformOverrideReplacesTheModulesCredential(t *testing.T) {
	cfg := terraformAuthConfig(t)
	beta := "resource \"google_storage_bucket\" \"b\" {\n  provider = google-beta\n}\n"
	module := `provider "google" {
  project      = "p"
  access_token = "placeholder" # SoraniOS-style literal
}

provider "google" {
  alias       = "eu"
  credentials = file("key.json")
  batching {
    alias = "not-the-provider's"
  }
}

provider "google-beta" {
  access_token = "placeholder"
}

provider "google-beta" {
  alias        = "beta2"
  access_token = "placeholder"
  /* alias = "commented" */
  # alias = "commented too"
}
` + beta
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "main.tf"), []byte(module), 0o600); err != nil {
		t.Fatal(err)
	}
	if declared, aliases := moduleProviderConfigs(dir, "google"); !declared || strings.Join(aliases, ",") != "eu" {
		t.Fatalf("google: declared %v aliases %v", declared, aliases)
	}
	if declared, aliases := moduleProviderConfigs(dir, "google-beta"); !declared || strings.Join(aliases, ",") != "beta2" {
		t.Fatalf("google-beta: declared %v aliases %v", declared, aliases)
	}
	for name, auth := range map[string]terraformAuth{
		"fixture": terraformFixturePath(cfg),
		"token":   {accessToken: "cbl_x"},
	} {
		files, _ := terraformProviderFilesAuth(cfg, dir, auth)
		if _, ok := files["cloudburrow_providers.tf"]; ok {
			t.Errorf("%s: a plain block for a provider the module declares: %v", name, files)
		}
		over := unaligned(files["cloudburrow_providers_override.tf"])
		blocks := regexp.MustCompile(`(?s)provider "(google|google-beta)" \{\n(.*?)\n\}`).FindAllStringSubmatch(over, -1)
		got := map[string]string{}
		for _, b := range blocks {
			alias := ""
			if m := regexp.MustCompile(`alias = "([^"]*)"`).FindStringSubmatch(b[2]); m != nil {
				alias = m[1]
			}
			got[b[1]+"/"+alias] = b[2]
		}
		for _, key := range []string{"google/", "google/eu", "google-beta/", "google-beta/beta2"} {
			body, ok := got[key]
			if !ok {
				t.Errorf("%s: no override for %s:\n%s", name, key, over)
				continue
			}
			if strings.Contains(body, "placeholder") || strings.Contains(body, `"owner"`) {
				t.Errorf("%s %s: kept a literal:\n%s", name, key, body)
			}
			if auth.credentials != "" {
				if !strings.Contains(body, `credentials = "`+auth.credentials+`"`) || !strings.Contains(body, "access_token = null") {
					t.Errorf("%s %s: want credentials and access_token = null:\n%s", name, key, body)
				}
			} else if !strings.Contains(body, `access_token = "cbl_x"`) || !strings.Contains(body, "credentials = null") {
				t.Errorf("%s %s: want access_token and credentials = null:\n%s", name, key, body)
			}
			if !strings.Contains(body, "_custom_endpoint = ") {
				t.Errorf("%s %s: no endpoints, so its calls would go to Google:\n%s", name, key, body)
			}
		}
		if len(got) != 4 {
			t.Errorf("%s: %d override blocks, want 4:\n%s", name, len(got), over)
		}
	}
}

// TestTerraformIgnoresTheStaleOwnerToken (#3413): GOOGLE_OAUTH_ACCESS_TOKEN
// "owner", left by an earlier `env --format terraform`, is not sent: the
// provider signs in with the instance's fixture instead.
func TestTerraformIgnoresTheStaleOwnerToken(t *testing.T) {
	cfg := terraformAuthConfig(t)
	env := envOf(map[string]string{"GOOGLE_OAUTH_ACCESS_TOKEN": "owner"})
	if !staleOwnerToken(env) {
		t.Fatal("not reported as stale")
	}
	a, done, err := terraformEnforcedAuth(cfg, t.TempDir(), env)
	defer done()
	if err != nil || a.accessToken != "" || a.credentials != filepath.Join(cfg.InstanceDir(), metadata.CredentialsFileName) {
		t.Fatalf("got %+v %v, want the fixture", a, err)
	}
	if fi, err := os.Stat(a.credentials); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("fixture file: %v %v, want mode 0600", fi, err)
	}
}

// TestTerraformEnforcedAuth: the provider signs in with
// the user's access token, else a local service account key, else the
// instance's own fixture; keys that would sign in at Google, other file
// types and impersonation are refused.
func TestTerraformEnforcedAuth(t *testing.T) {
	cfg := terraformAuthConfig(t)
	dir := t.TempDir()
	local := `{"type":"service_account","client_email":"tf@p.iam.gserviceaccount.com","token_uri":"http://127.0.0.1:24321/token"}`
	keyPath := filepath.Join(t.TempDir(), "key.json")
	if err := os.WriteFile(keyPath, []byte(local), 0o600); err != nil {
		t.Fatal(err)
	}

	a, done, err := terraformEnforcedAuth(cfg, dir, envOf(map[string]string{"GOOGLE_OAUTH_ACCESS_TOKEN": "cbl_x", "GOOGLE_CREDENTIALS": keyPath}))
	if err != nil || a.accessToken != "cbl_x" || a.credentials != "" {
		t.Fatalf("access token: %+v %v", a, err)
	}
	done()

	a, done, err = terraformEnforcedAuth(cfg, dir, envOf(map[string]string{"GOOGLE_APPLICATION_CREDENTIALS": keyPath}))
	if err != nil || a.credentials != keyPath {
		t.Fatalf("key path: %+v %v", a, err)
	}
	done()
	set, _ := terraformSettings(cfg)
	block := unaligned(terraformProviderBlockAuth(cfg, "google", "", true, set, a))
	if !strings.Contains(block, `credentials = "`+keyPath+`"`) || !strings.Contains(block, "access_token = null") || strings.Contains(block, `"owner"`) {
		t.Fatalf("override block with a key:\n%s", block)
	}

	a, done, err = terraformEnforcedAuth(cfg, dir, envOf(map[string]string{"GOOGLE_CREDENTIALS": local}))
	if err != nil || !strings.HasPrefix(a.credentials, cfg.InstanceDir()) {
		t.Fatalf("key JSON: %+v %v", a, err)
	}
	if b, _ := os.ReadFile(a.credentials); string(b) != local {
		t.Fatalf("key JSON file holds %q", b)
	}
	done()
	if _, err := os.Stat(a.credentials); !os.IsNotExist(err) {
		t.Fatalf("key JSON file left behind: %v", err)
	}

	a, done, err = terraformEnforcedAuth(cfg, dir, envOf(nil))
	if err != nil || a.credentials == "" {
		t.Fatalf("fixture: %+v %v", a, err)
	}
	done()
	b, err := os.ReadFile(a.credentials)
	if err != nil || checkLocalKeyFile(cfg, b) != nil {
		t.Fatalf("the fixture is not a local key: %v %v", err, checkLocalKeyFile(cfg, b))
	}

	for name, body := range map[string]string{
		"google token_uri": `{"type":"service_account","token_uri":"https://oauth2.googleapis.com/token"}`,
		"another port":     `{"type":"service_account","token_uri":"http://127.0.0.1:9/token"}`,
		"authorized_user":  `{"type":"authorized_user","refresh_token":"r"}`,
		"external_account": `{"type":"external_account","token_url":"https://sts.googleapis.com/v1/token"}`,
		"impersonated":     `{"type":"impersonated_service_account"}`,
	} {
		if _, _, err := terraformEnforcedAuth(cfg, dir, envOf(map[string]string{"GOOGLE_CREDENTIALS": body})); err == nil {
			t.Errorf("%s was accepted", name)
		}
	}
	if _, _, err := terraformEnforcedAuth(cfg, dir, envOf(map[string]string{"GOOGLE_IMPERSONATE_SERVICE_ACCOUNT": "sa@p.iam.gserviceaccount.com"})); err == nil {
		t.Error("GOOGLE_IMPERSONATE_SERVICE_ACCOUNT was accepted")
	}
	if err := os.WriteFile(filepath.Join(dir, "main.tf"), []byte("provider \"google\" {\n  impersonate_service_account = \"sa@p.iam.gserviceaccount.com\"\n}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := terraformEnforcedAuth(cfg, dir, envOf(nil)); err == nil {
		t.Error("a module's impersonate_service_account was accepted")
	}
}
