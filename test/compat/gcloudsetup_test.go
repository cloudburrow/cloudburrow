//go:build compat

package compat

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"cloud.google.com/go/bigquery"
	pubsubpb "cloud.google.com/go/pubsub/v2/apiv1/pubsubpb"
	"google.golang.org/api/option"
)

// gcloudSetupRun is a gcloud configuration `cloudburrow gcloud-setup` wrote.
type gcloudSetupRun struct {
	dir, name, project string
	// exported are the other lines it printed, NAME=value: bq's flags file
	// and the metadata variables bq's launcher reads (#3441), which no
	// configuration can set.
	exported []string
	// cb runs the CLI against the instance and dir.
	cb func(args ...string) string
}

// gcloudSetupDefault is the user's own default configuration in dir, which
// gcloud-setup and gcloud-teardown leave alone.
const gcloudSetupDefault = "[core]\nproject = someone-elses-real-project\n"

// runGcloudSetup runs gcloud-setup in an isolated gcloud directory with a
// user's own default configuration, and checks what it printed.
func runGcloudSetup(t *testing.T) *gcloudSetupRun {
	t.Helper()
	cli := os.Getenv(EnvCLI)
	if cli == "" {
		t.Skipf("%s is not set", EnvCLI)
	}
	flags := cliArgs()
	out, _ := exec.Command(cli, append([]string{"status", "--format", "json"}, flags...)...).Output()
	var st struct{ Project string }
	if err := json.Unmarshal(out, &st); err != nil || st.Project == "" {
		t.Fatalf("status gave no project: %s", out)
	}
	gdir := t.TempDir()
	_ = os.MkdirAll(filepath.Join(gdir, "configurations"), 0o755)
	_ = os.WriteFile(filepath.Join(gdir, "configurations", "config_default"), []byte(gcloudSetupDefault), 0o644)
	_ = os.WriteFile(filepath.Join(gdir, "active_config"), []byte("default"), 0o644)
	s := &gcloudSetupRun{dir: gdir, project: st.Project}
	s.cb = func(args ...string) string {
		t.Helper()
		cmd := exec.Command(cli, append(args, flags...)...)
		cmd.Env = append(gcloudTargetEnv(os.Environ()), "CLOUDSDK_CONFIG="+gdir)
		b, err := cmd.Output()
		if err != nil {
			t.Fatalf("cloudburrow %s: %v", args[0], err)
		}
		return strings.TrimSpace(string(b))
	}
	export := s.cb("gcloud-setup")
	first, rest, _ := strings.Cut(export, "\n")
	name, ok := strings.CutPrefix(first, "export CLOUDSDK_ACTIVE_CONFIG_NAME=")
	if !ok {
		t.Fatalf("gcloud-setup printed %q", export)
	}
	s.name = name
	for _, line := range strings.Split(rest, "\n") {
		kv, ok := strings.CutPrefix(line, "export ")
		if !ok {
			t.Fatalf("gcloud-setup printed %q", line)
		}
		n, v, _ := strings.Cut(kv, "=")
		s.exported = append(s.exported, n+"="+strings.Trim(v, "'"))
	}
	if !slices.ContainsFunc(s.exported, func(kv string) bool { return strings.HasPrefix(kv, "BIGQUERYRC=") }) {
		t.Fatalf("gcloud-setup exported no BIGQUERYRC: %q", export)
	}
	return s
}

// bqLs runs plain `bq ls` as after `eval "$(cloudburrow gcloud-setup)"`:
// the configuration's credential, the flags file naming this instance and
// the metadata variables, so it reaches nothing else (#3441). Without the
// last, bq's launcher asks metadata.google.internal (gce.Metadata()). The
// test fails if anything left the machine.
func (s *gcloudSetupRun) bqLs(t *testing.T, bq string) (string, error) {
	t.Helper()
	escapes := toolEscapes(t)
	cmd := exec.Command(bq, "ls")
	cmd.Env = append(append(gcloudTargetEnv(os.Environ()), "CLOUDSDK_CONFIG="+s.dir, "CLOUDSDK_ACTIVE_CONFIG_NAME="+s.name), s.exported...)
	b, err := cmd.CombinedOutput()
	if got := escapes(); len(got) != 0 {
		t.Errorf("plain bq after gcloud-setup left the machine: %v", got)
	}
	return string(b), err
}

// bqHost is the scheme, host and port of the --api that bq's flags file
// names, which is on this machine.
func (s *gcloudSetupRun) bqHost(t *testing.T) string {
	t.Helper()
	for _, kv := range s.exported {
		if rc, ok := strings.CutPrefix(kv, "BIGQUERYRC="); ok {
			b, err := os.ReadFile(rc)
			if err != nil {
				t.Fatal(err)
			}
			_, api, _ := strings.Cut(string(b), "--api=")
			api, _, _ = strings.Cut(api, "\n")
			u, err := url.Parse(api)
			if err != nil || u.Hostname() != "127.0.0.1" {
				t.Fatalf("bq's flags file names --api=%q (%v), want this instance's", api, err)
			}
			return u.Scheme + "://" + u.Host
		}
	}
	t.Fatal("no BIGQUERYRC")
	return ""
}

// TestBqAfterGcloudSetup (#3441): after `eval "$(cloudburrow
// gcloud-setup)"`, plain bq lists this instance's datasets, and nothing
// leaves the machine.
func TestBqAfterGcloudSetup(t *testing.T) {
	h := New(t)
	endpoint := h.Endpoint(EnvBigQuery)
	project := strings.TrimSpace(os.Getenv(EnvBigQueryProject))
	if project == "" {
		t.Skipf("%s is not set", EnvBigQueryProject)
	}
	bq := bqBinary(t)
	s := runGcloudSetup(t)
	t.Cleanup(func() { s.cb("gcloud-teardown") })
	c, err := bigquery.NewClient(h.Context(), project, option.WithEndpoint(endpoint), instanceREST())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	ds := strings.ReplaceAll(h.Project(), "-", "_") + "_bqsetup"
	if err := c.Dataset(ds).Create(h.Context(), nil); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Dataset(ds).Delete(context.Background()) })
	if out, err := s.bqLs(t, bq); err != nil || !strings.Contains(out, ds) {
		t.Errorf("plain bq ls after gcloud-setup = %v, want it to list %s:\n%s", err, ds, out)
	}
}

// TestGcloudSetupConfiguration (#305): after `eval "$(cloudburrow
// gcloud-setup)"`, real gcloud reaches CloudBurrow for storage and pubsub;
// plain bq, on an instance that serves no BigQuery, is refused on this
// machine and sends nothing off it (#3441; TestBqAfterGcloudSetup is the
// one that serves it); the user's default configuration is unchanged;
// teardown removes the configuration and is harmless to repeat.
func TestGcloudSetupConfiguration(t *testing.T) {
	h := New(t)
	h.Endpoint(EnvStorage)
	h.Endpoint(EnvPubSub)
	gcloud, bq := gcloudBinary(t), bqBinary(t)
	s := runGcloudSetup(t)
	gdir, name := s.dir, s.name
	// The overrides must be the harness's endpoints, or gcloud would reach
	// another instance (#927).
	restrictGcloudConfig(t, gdir, name)

	bucket := h.Project() + "-gcfg"
	if err := storageClient(t, h).Bucket(bucket).Create(h.Context(), s.project, nil); err != nil {
		t.Fatal(err)
	}
	ps := pubsubClient(t, h)
	topicName := fmt.Sprintf("projects/%s/topics/gcfg-%s", s.project, h.Project())
	if _, err := ps.TopicAdminClient.CreateTopic(h.Context(), &pubsubpb.Topic{Name: topicName}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = ps.TopicAdminClient.DeleteTopic(h.Context(), &pubsubpb.DeleteTopicRequest{Topic: topicName})
	})

	gc := func(args ...string) string {
		t.Helper()
		cmd := exec.Command(gcloud, args...)
		// Only the configuration name: everything else comes from the
		// configuration gcloud-setup wrote.
		cmd.Env = append(gcloudTargetEnv(os.Environ()), "CLOUDSDK_CONFIG="+gdir, "CLOUDSDK_ACTIVE_CONFIG_NAME="+name)
		b, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("gcloud %s: %v\n%s", strings.Join(args, " "), err, b)
		}
		return string(b)
	}
	if got := gc("storage", "ls"); !strings.Contains(got, "gs://"+bucket+"/") {
		t.Errorf("gcloud storage ls does not show gs://%s/:\n%s", bucket, got)
	}
	if got := gc("pubsub", "topics", "list", "--format=value(name)"); !strings.Contains(got, topicName) {
		t.Errorf("gcloud pubsub topics list does not show %s:\n%s", topicName, got)
	}

	if b, _ := os.ReadFile(filepath.Join(gdir, "configurations", "config_default")); string(b) != gcloudSetupDefault {
		t.Errorf("the default configuration changed: %q", b)
	}
	if b, _ := os.ReadFile(filepath.Join(gdir, "active_config")); string(b) != "default" {
		t.Errorf("active_config changed: %q", b)
	}
	if os.Getenv(EnvBigQuery) == "" {
		// bq keeps only --api's host for its first request, the discovery
		// document's, so what refuses it is that port of this instance,
		// whose status is all bq prints.
		out, err := s.bqLs(t, bq)
		if err == nil || !strings.Contains(out, "response from discovery url") || !strings.Contains(out, s.bqHost(t)+"/$discovery/rest") {
			t.Errorf("plain bq ls after gcloud-setup, with BigQuery not served = %v, want it refused by %s:\n%s", err, s.bqHost(t), out)
		}
	}
	for i := 0; i < 2; i++ {
		if got, _, _ := strings.Cut(s.cb("gcloud-teardown"), "\n"); got != "unset CLOUDSDK_ACTIVE_CONFIG_NAME" {
			t.Errorf("teardown %d printed %q", i+1, got)
		}
	}
	if _, err := os.Stat(filepath.Join(gdir, "configurations", "config_"+name)); !os.IsNotExist(err) {
		t.Errorf("the configuration survived teardown: %v", err)
	}
}
