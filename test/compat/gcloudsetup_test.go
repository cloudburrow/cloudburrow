//go:build compat

package compat

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	pubsubpb "cloud.google.com/go/pubsub/v2/apiv1/pubsubpb"
)

// TestGcloudSetupConfiguration (#305): after `eval "$(cloudburrow
// gcloud-setup)"`, real gcloud reaches CloudBurrow for storage and pubsub;
// the user's default configuration is unchanged; teardown removes the
// configuration and is harmless to repeat. Skipped without gcloud.
func TestGcloudSetupConfiguration(t *testing.T) {
	h := New(t)
	gcloud := gcloudBinary(t)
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

	// An isolated gcloud directory with a user's own default configuration.
	gdir := t.TempDir()
	_ = os.MkdirAll(filepath.Join(gdir, "configurations"), 0o755)
	defaultConf := "[core]\nproject = someone-elses-real-project\n"
	_ = os.WriteFile(filepath.Join(gdir, "configurations", "config_default"), []byte(defaultConf), 0o644)
	_ = os.WriteFile(filepath.Join(gdir, "active_config"), []byte("default"), 0o644)

	cb := func(args ...string) string {
		t.Helper()
		cmd := exec.Command(cli, append(args, flags...)...)
		cmd.Env = append(gcloudTargetEnv(os.Environ()), "CLOUDSDK_CONFIG="+gdir)
		b, err := cmd.Output()
		if err != nil {
			t.Fatalf("cloudburrow %s: %v", args[0], err)
		}
		return strings.TrimSpace(string(b))
	}
	export := cb("gcloud-setup")
	first, rest, _ := strings.Cut(export, "\n")
	name, ok := strings.CutPrefix(first, "export CLOUDSDK_ACTIVE_CONFIG_NAME=")
	if !ok {
		t.Fatalf("gcloud-setup printed %q", export)
	}
	// The rest of the export lines: bq's flags file and the metadata
	// variables bq's launcher reads (#3441), which no configuration can set.
	var exported []string
	for _, line := range strings.Split(rest, "\n") {
		kv, ok := strings.CutPrefix(line, "export ")
		if !ok {
			t.Fatalf("gcloud-setup printed %q", line)
		}
		n, v, _ := strings.Cut(kv, "=")
		exported = append(exported, n+"="+strings.Trim(v, "'"))
	}
	if !slices.ContainsFunc(exported, func(kv string) bool { return strings.HasPrefix(kv, "BIGQUERYRC=") }) {
		t.Fatalf("gcloud-setup exported no BIGQUERYRC: %q", export)
	}
	// The overrides must be the harness's endpoints, or gcloud would reach
	// another instance (#927).
	restrictGcloudConfig(t, gdir, name)

	bucket := h.Project() + "-gcfg"
	if err := storageClient(t, h).Bucket(bucket).Create(h.Context(), st.Project, nil); err != nil {
		t.Fatal(err)
	}
	ps := pubsubClient(t, h)
	topicName := fmt.Sprintf("projects/%s/topics/gcfg-%s", st.Project, h.Project())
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

	if b, _ := os.ReadFile(filepath.Join(gdir, "configurations", "config_default")); string(b) != defaultConf {
		t.Errorf("the default configuration changed: %q", b)
	}
	if b, _ := os.ReadFile(filepath.Join(gdir, "active_config")); string(b) != "default" {
		t.Errorf("active_config changed: %q", b)
	}
	// Plain bq, after `eval "$(cloudburrow gcloud-setup)"`: the
	// configuration's credential, the flags file naming this instance and
	// the metadata variables, so it reaches nothing else (#3441). Without the
	// last, bq's launcher asks metadata.google.internal (gce.Metadata()).
	if h.Endpoint(EnvBigQuery) != "" {
		escapes := toolEscapes(t)
		cmd := exec.Command(bqBinary(t), "ls")
		cmd.Env = append(append(gcloudTargetEnv(os.Environ()), "CLOUDSDK_CONFIG="+gdir, "CLOUDSDK_ACTIVE_CONFIG_NAME="+name), exported...)
		if b, err := cmd.CombinedOutput(); err != nil {
			t.Errorf("plain bq ls after gcloud-setup: %v\n%s", err, b)
		}
		if got := escapes(); len(got) != 0 {
			t.Errorf("plain bq after gcloud-setup left the machine: %v", got)
		}
	}
	for i := 0; i < 2; i++ {
		if got, _, _ := strings.Cut(cb("gcloud-teardown"), "\n"); got != "unset CLOUDSDK_ACTIVE_CONFIG_NAME" {
			t.Errorf("teardown %d printed %q", i+1, got)
		}
	}
	if _, err := os.Stat(filepath.Join(gdir, "configurations", "config_"+name)); !os.IsNotExist(err) {
		t.Errorf("the configuration survived teardown: %v", err)
	}
}
