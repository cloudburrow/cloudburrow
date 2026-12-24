package run

import (
	"strings"
	"testing"

	runpb "cloud.google.com/go/run/apiv2/runpb"
)

// Cloud Storage FUSE's metrics (#2798): with the relay, a mounter whose
// mount option starts gcsfuse's Cloud Monitoring exporter keeps the option,
// resolves monitoring.googleapis.com to the relay, and reaches a metadata
// server that answers with the workload's project; without the relay the
// options that start an exporter of metrics or logs are dropped, so nothing
// dials Google's names. The OTLP endpoint flags, which could name any host,
// are refused.
func TestGCSFusePodExportsMetricsToTheInstancesCloudMonitoring2798(t *testing.T) {
	t.Parallel()
	relay := &TraceRelayConfig{IP: "10.96.0.42",
		Names: []string{"cloudtrace.googleapis.com", "telemetry.googleapis.com", "monitoring.googleapis.com"},
		CAPEM: []byte("-----BEGIN CERTIFICATE-----\nMIIB\n-----END CERTIFICATE-----\n")}
	opts := []string{"stackdriver-export-interval=10s", "cloud-metrics-export-interval-secs=10",
		"experimental-enable-otel-metrics=true", "experimental-enable-otel-logging"}
	for _, opt := range opts {
		g := &runpb.GCSVolumeSource{Bucket: "data", MountOptions: []string{opt}}
		m, err := gcsFusePod("cloudburrow", "test", "http://s:1", "proj-metrics", "", g, relay)
		if err != nil {
			t.Fatalf("%s: %v", opt, err)
		}
		for _, want := range []string{
			`"--` + opt + `"`,
			`"monitoring.googleapis.com"]`,
			"    - ip: \"169.254.169.254\"\n      hostnames: [\"cloudburrow-project-proj-metrics.metadata.google.internal\"]\n",
			"- name: GCE_METADATA_HOST\n          value: \"cloudburrow-project-proj-metrics.metadata.google.internal\"\n",
			labelGCSFuseSpec + `: "3"`,
		} {
			if !strings.Contains(m, want) {
				t.Errorf("%s: pod lacks %q:\n%s", opt, want, m)
			}
		}
		m, err = gcsFusePod("cloudburrow", "test", "http://s:1", "proj-metrics", "", g, nil)
		if err != nil {
			t.Fatalf("%s without the relay: %v", opt, err)
		}
		name, _, _ := strings.Cut(opt, "=")
		// The mounter still names the metadata server, for its token
		// (#3413), but at 169.254.169.254, never a project's host.
		for _, not := range []string{"--" + name, "cloudburrow-project-", "hostAliases"} {
			if strings.Contains(m, not) {
				t.Errorf("%s: the pod without the relay has %s:\n%s", opt, not, m)
			}
		}
		v := &runpb.Volume{Name: "v", VolumeType: &runpb.Volume_Gcs{Gcs: g}}
		if err := checkGCSVolume(v); err != nil {
			t.Errorf("mount option %q refused: %v", opt, err)
		}
	}
	for _, opt := range []string{"experimental-otel-metrics-endpoint=monitoring.googleapis.com", "experimental-otel-logging-endpoint=example.com:4318"} {
		v := &runpb.Volume{Name: "v", VolumeType: &runpb.Volume_Gcs{Gcs: &runpb.GCSVolumeSource{Bucket: "b", MountOptions: []string{opt}}}}
		if err := checkGCSVolume(v); err == nil {
			t.Errorf("mount option %q accepted", opt)
		}
	}
	// A project the metadata host cannot name keeps the instance's
	// metadata server.
	g := &runpb.GCSVolumeSource{Bucket: "data", MountOptions: []string{"stackdriver-export-interval=10s"}}
	if m, _ := gcsFusePod("cloudburrow", "test", "http://s:1", "", "", g, relay); strings.Contains(m, "cloudburrow-project-") ||
		!strings.Contains(m, "- name: GCE_METADATA_HOST\n          value: \"169.254.169.254\"\n") {
		t.Errorf("a pod without a project names a project's metadata host:\n%s", m)
	}
}
