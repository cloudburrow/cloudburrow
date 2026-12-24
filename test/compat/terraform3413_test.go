//go:build compat

package compat

import (
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"cloud.google.com/go/pubsub/v2/apiv1/pubsubpb"
	"cloud.google.com/go/storage"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// Terraform signs in with a credential the instance issued (#3413): every
// API answers the literal "owner", which `cloudburrow terraform` and `env
// --format terraform` sent before, with 401.

// TestTerraformOwnerTokenIsRefused3413: a caller presenting "Bearer owner"
// is Google's 401, so no Terraform run can be passing for it.
func TestTerraformOwnerTokenIsRefused3413(t *testing.T) {
	h := New(t)
	base := strings.TrimSuffix(h.Endpoint(EnvStorage), "/")
	req, err := http.NewRequestWithContext(h.Context(), http.MethodGet, base+"/storage/v1/b?project="+h.Project(), nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer owner")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf(`Cloud Storage answered "Bearer owner" with %d, want 401`, resp.StatusCode)
	}
}

// TestTerraformModuleProviderPlaceholderThroughTheWrapper3413: a module
// that declares its own provider blocks with a literal placeholder
// access_token (as one that always runs through the wrapper does), the
// default and an aliased one, applies and destroys through `cloudburrow
// terraform`: the override puts the wrapper's credential and endpoints in
// each, so the placeholder never reaches an API.
func TestTerraformModuleProviderPlaceholderThroughTheWrapper3413(t *testing.T) {
	h := New(t)
	toolBinary(t, "terraform")
	cli := os.Getenv(EnvCLI)
	if cli == "" {
		t.Skipf("%s is not set", EnvCLI)
	}
	flags := cliArgs()
	h.Endpoint(EnvStorage)
	h.Endpoint(EnvPubSub)
	bucket := h.Project() + "-tfph"
	topic := "tfph-" + h.Project()
	dir := t.TempDir()
	module := googleProviderRequirement + fmt.Sprintf(`provider "google" {
  access_token = "placeholder"
}

provider "google" {
  alias        = "second"
  access_token = "placeholder"
}

resource "google_storage_bucket" "b" {
  name          = %q
  location      = "US"
  force_destroy = true
}

resource "google_pubsub_topic" "t" {
  provider = google.second
  project  = %q
  name     = %q
}
`, bucket, h.Project(), topic)
	if err := os.WriteFile(filepath.Join(dir, "main.tf"), []byte(module), 0o644); err != nil {
		t.Fatal(err)
	}
	run := func(args ...string) {
		t.Helper()
		cmd := exec.Command(cli, append(append(append([]string{"terraform"}, flags...), "--"), args...)...)
		cmd.Dir = dir
		if args[0] != "init" {
			cmd.Env = toolEnv()
		}
		b, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("cloudburrow terraform %s: %v\n%s", strings.Join(args, " "), err, b)
		}
		t.Logf("terraform %s:\n%s", args[0], lastLines(string(b), 6))
	}
	useGoogleProviderLock(t, dir)
	run("init", "-input=false", "-no-color")
	run("apply", "-auto-approve", "-input=false", "-no-color")
	t.Cleanup(func() {
		cmd := exec.Command(cli, append(append(append([]string{"terraform"}, flags...), "--"), "destroy", "-auto-approve", "-no-color")...)
		cmd.Dir, cmd.Env = dir, toolEnv()
		_ = cmd.Run()
	})
	sc := storageClient(t, h)
	if _, err := sc.Bucket(bucket).Attrs(h.Context()); err != nil {
		t.Fatalf("the bucket the default provider applied is not in CloudBurrow: %v", err)
	}
	pc := pubsubClient(t, h)
	topicName := "projects/" + h.Project() + "/topics/" + topic
	if _, err := pc.TopicAdminClient.GetTopic(h.Context(), &pubsubpb.GetTopicRequest{Topic: topicName}); err != nil {
		t.Fatalf("the topic the aliased provider applied is not in CloudBurrow: %v", err)
	}
	run("destroy", "-auto-approve", "-input=false", "-no-color")
	if _, err := sc.Bucket(bucket).Attrs(h.Context()); !errors.Is(err, storage.ErrBucketNotExist) {
		t.Errorf("the bucket survived destroy: %v", err)
	}
	if _, err := pc.TopicAdminClient.GetTopic(h.Context(), &pubsubpb.GetTopicRequest{Topic: topicName}); status.Code(err) != codes.NotFound {
		t.Errorf("the topic survived destroy: %v", err)
	}
}

// TestPlainTerraformWithEnvFormatTerraform3413: terraform itself, with no
// wrapper, after `eval "$(cloudburrow env --format terraform)"`, applies
// and destroys a bucket: the provider signs in with the GOOGLE_CREDENTIALS
// file the output names. A GOOGLE_OAUTH_ACCESS_TOKEN=owner left in the
// environment is unset by that output, as it must be: the provider prefers
// it, and every API refuses it.
func TestPlainTerraformWithEnvFormatTerraform3413(t *testing.T) {
	h := New(t)
	tf := toolBinary(t, "terraform")
	cli := os.Getenv(EnvCLI)
	if cli == "" {
		t.Skipf("%s is not set", EnvCLI)
	}
	h.Endpoint(EnvStorage)
	out, err := exec.Command(cli, append([]string{"env", "--format", "terraform"}, cliArgs()...)...).Output()
	if err != nil {
		t.Fatalf("env --format terraform: %v", err) // its output is never printed
	}
	env := append(toolEnv(), "GOOGLE_OAUTH_ACCESS_TOKEN=owner")
	sawCreds, sawUnset := false, false
	for _, line := range strings.Split(string(out), "\n") {
		line = strings.TrimSpace(line)
		switch {
		case line == "unset GOOGLE_OAUTH_ACCESS_TOKEN":
			sawUnset = true
			env = withoutVar(env, "GOOGLE_OAUTH_ACCESS_TOKEN")
		case strings.HasPrefix(line, "export "):
			k, v, ok := strings.Cut(strings.TrimPrefix(line, "export "), "=")
			if !ok {
				continue
			}
			v = strings.Trim(v, `"`)
			if k == "GOOGLE_OAUTH_ACCESS_TOKEN" {
				t.Fatal("env --format terraform exports GOOGLE_OAUTH_ACCESS_TOKEN")
			}
			if k == "GOOGLE_CREDENTIALS" {
				sawCreds = true
			}
			env = append(withoutVar(env, k), k+"="+v)
		}
	}
	if !sawCreds || !sawUnset {
		t.Fatalf("env --format terraform: GOOGLE_CREDENTIALS exported %v, GOOGLE_OAUTH_ACCESS_TOKEN unset %v", sawCreds, sawUnset)
	}
	bucket := h.Project() + "-tfenv"
	dir := t.TempDir()
	module := googleProviderRequirement + fmt.Sprintf(`resource "google_storage_bucket" "b" {
  name          = %q
  location      = "US"
  force_destroy = true
}
`, bucket)
	if err := os.WriteFile(filepath.Join(dir, "main.tf"), []byte(module), 0o644); err != nil {
		t.Fatal(err)
	}
	useGoogleProviderLock(t, dir)
	run := func(args ...string) {
		t.Helper()
		cmd := exec.Command(tf, args...)
		cmd.Dir, cmd.Env = dir, env
		b, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("terraform %s: %v\n%s", strings.Join(args, " "), err, b)
		}
		t.Logf("terraform %s:\n%s", args[0], lastLines(string(b), 6))
	}
	run("init", "-input=false", "-no-color")
	run("apply", "-auto-approve", "-input=false", "-no-color")
	t.Cleanup(func() {
		cmd := exec.Command(tf, "destroy", "-auto-approve", "-no-color")
		cmd.Dir, cmd.Env = dir, env
		_ = cmd.Run()
	})
	sc := storageClient(t, h)
	if _, err := sc.Bucket(bucket).Attrs(h.Context()); err != nil {
		t.Fatalf("the bucket terraform applied is not in CloudBurrow: %v", err)
	}
	run("destroy", "-auto-approve", "-input=false", "-no-color")
	if _, err := sc.Bucket(bucket).Attrs(h.Context()); !errors.Is(err, storage.ErrBucketNotExist) {
		t.Errorf("the bucket survived destroy: %v", err)
	}
}

// withoutVar is env without any setting of name.
func withoutVar(env []string, name string) []string {
	out := env[:0:0]
	for _, kv := range env {
		if !strings.HasPrefix(kv, name+"=") {
			out = append(out, kv)
		}
	}
	return out
}
