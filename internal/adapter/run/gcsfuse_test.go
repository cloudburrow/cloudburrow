package run

import (
	"strings"
	"testing"

	runpb "cloud.google.com/go/run/apiv2/runpb"
)

// A Cloud Storage volume (#1474) is the node directory its gcsfuse pod
// mounted the bucket on, mounted with HostToContainer propagation, and
// read-only when the volume is.
func TestServiceGCSVolumeIsTheMountedHostPath(t *testing.T) {
	t.Parallel()
	s := svc("app", &runpb.Container{Image: "gcr.io/p/app:v1",
		VolumeMounts: []*runpb.VolumeMount{{Name: "rw", MountPath: "/mnt/rw"}, {Name: "ro", MountPath: "/mnt/ro"}}})
	s.Template.Volumes = []*runpb.Volume{
		{Name: "rw", VolumeType: &runpb.Volume_Gcs{Gcs: &runpb.GCSVolumeSource{Bucket: "data"}}},
		{Name: "ro", VolumeType: &runpb.Volume_Gcs{Gcs: &runpb.GCSVolumeSource{Bucket: "data", ReadOnly: true}}},
	}
	m, err := ToKnative(s, "cloudburrow", "test", nil)
	if err != nil {
		t.Fatal(err)
	}
	rw, ro := gcsHostPath("my-project", "", s.Template.Volumes[0].GetGcs()), gcsHostPath("my-project", "", s.Template.Volumes[1].GetGcs())
	if rw == ro {
		t.Fatalf("a read-only and a read-write mount share %s", rw)
	}
	rwc, roc := gcsMountName("my-project", "", s.Template.Volumes[0].GetGcs()), gcsMountName("my-project", "", s.Template.Volumes[1].GetGcs())
	for _, want := range []string{
		"kind: PersistentVolume\nmetadata:\n  name: " + rwc,
		"hostPath:\n    path: " + rw + "\n    type: Directory",
		"hostPath:\n    path: " + ro + "\n    type: Directory",
		"accessModes: [ReadOnlyMany]",
		"persistentVolumeClaim:\n            claimName: " + rwc + "\n",
		"persistentVolumeClaim:\n            claimName: " + roc + "\n            readOnly: true",
		"mountPath: \"/mnt/rw\"\n              mountPropagation: HostToContainer",
		"mountPath: \"/mnt/ro\"\n              readOnly: true\n              mountPropagation: HostToContainer",
	} {
		if !strings.Contains(m, want) {
			t.Errorf("manifest lacks %q:\n%s", want, m)
		}
	}
}

// The gcsfuse pod reaches the instance's storage server, never Google, and
// passes mountOptions as gcsfuse flags or FUSE options.
func TestGCSFusePodPointsAtTheInstance(t *testing.T) {
	t.Parallel()
	g := &runpb.GCSVolumeSource{Bucket: "data", ReadOnly: true, MountOptions: []string{"only-dir=sub;uid=1000", "noexec"}}
	m, err := gcsFusePod("cloudburrow", "test", "http://storage.cb.svc.cluster.local:4443", "p", "", g, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		`"--custom-endpoint=http://storage.cb.svc.cluster.local:4443/storage/v1/"`,
		`"--foreground"`, `"-o", "ro"`, `"--only-dir=sub"`, `"--uid=1000"`, `"-o", "noexec"`,
		`"data", "/mnt/gcsfuse/` + gcsMountName("p", "", g) + `"`,
		"image: " + GCSFuseImage,
		"privileged: true",
		"mountPropagation: Bidirectional",
		"path: " + gcsHostPath("p", "", g) + "\n        type: DirectoryOrCreate",
	} {
		if !strings.Contains(m, want) {
			t.Errorf("pod lacks %s:\n%s", want, m)
		}
	}
}

// The gcsfuse pod's trace exporter (#2620): with the relay, Google's
// Cloud Trace names are the relay's cluster IP, the relay's CA is the only
// trust, and the spans are the workload's project's unless a mount option
// names another; without it the exporter is stdout's, whatever the mount
// options say, so the pod never dials cloudtrace.googleapis.com.
func TestGCSFusePodTracesToTheInstancesCloudTrace(t *testing.T) {
	t.Parallel()
	relay := &TraceRelayConfig{IP: "10.96.0.42", Names: []string{"cloudtrace.googleapis.com", "telemetry.googleapis.com"},
		CAPEM: []byte("-----BEGIN CERTIFICATE-----\nMIIB\n-----END CERTIFICATE-----\n")}
	g := &runpb.GCSVolumeSource{Bucket: "data", MountOptions: []string{"trace-sampling-ratio=1"}}
	m, err := gcsFusePod("cloudburrow", "test", "http://storage.cb.svc.cluster.local:4443", "proj-a", "", g, relay)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"kind: ConfigMap\nmetadata:\n  name: " + gcsTraceCAConfigMap,
		`ca.pem: "-----BEGIN CERTIFICATE-----\nMIIB\n-----END CERTIFICATE-----\n"`,
		"  hostAliases:\n    - ip: \"10.96.0.42\"\n      hostnames: [\"cloudtrace.googleapis.com\", \"telemetry.googleapis.com\"]\n    - ip: \"169.254.169.254\"\n      hostnames: [\"cloudburrow-project-proj-a.metadata.google.internal\"]\n  containers:",
		"- name: SSL_CERT_FILE\n          value: \"" + gcsTraceCADir + "/ca.pem\"",
		"- name: trace-ca\n          mountPath: " + gcsTraceCADir + "\n          readOnly: true",
		"- name: trace-ca\n      configMap:\n        name: " + gcsTraceCAConfigMap,
		`"--trace-project-id=proj-a", "--trace-sampling-ratio=1"`,
	} {
		if !strings.Contains(m, want) {
			t.Errorf("pod lacks %q:\n%s", want, m)
		}
	}
	if strings.Contains(m, "trace-exporters") {
		t.Errorf("the pod with the relay overrides the exporter:\n%s", m)
	}
	own := &runpb.GCSVolumeSource{Bucket: "data", MountOptions: []string{"trace-project-id=other"}}
	if m, _ := gcsFusePod("cloudburrow", "test", "http://s:1", "proj-a", "", own, relay); strings.Contains(m, "--trace-project-id=proj-a") || !strings.Contains(m, `"--trace-project-id=other"`) {
		t.Errorf("a mount option's trace-project-id was not kept:\n%s", m)
	}
	bare := &runpb.GCSVolumeSource{Bucket: "data", MountOptions: []string{"trace-exporters=gcpexporter"}}
	m, err = gcsFusePod("cloudburrow", "test", "http://s:1", "proj-a", "", bare, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(m, `"--trace-exporters=stdout", "data"`) || strings.Contains(m, "gcpexporter") {
		t.Errorf("without the relay the exporter is not stdout's alone:\n%s", m)
	}
	for _, not := range []string{"hostAliases", "SSL_CERT_FILE", "kind: ConfigMap", "trace-project-id"} {
		if strings.Contains(m, not) {
			t.Errorf("the pod without the relay has %s:\n%s", not, m)
		}
	}
}

// A mount option may not redirect gcsfuse or give it credentials.
func TestGCSVolumeRefusesEndpointOptions(t *testing.T) {
	t.Parallel()
	for _, opt := range []string{"custom-endpoint=https://storage.googleapis.com", "key-file=/k.json", "anonymous-access=false", "a b"} {
		v := &runpb.Volume{Name: "v", VolumeType: &runpb.Volume_Gcs{Gcs: &runpb.GCSVolumeSource{Bucket: "b", MountOptions: []string{opt}}}}
		if err := checkGCSVolume(v); err == nil {
			t.Errorf("mount option %q accepted", opt)
		}
	}
	if err := checkGCSVolume(&runpb.Volume{Name: "v", VolumeType: &runpb.Volume_Gcs{Gcs: &runpb.GCSVolumeSource{}}}); err == nil {
		t.Error("a volume with no bucket was accepted")
	}
}

func TestGCSStorageEndpoint(t *testing.T) {
	t.Parallel()
	for in, want := range map[string]string{
		"storage.ns.svc.cluster.local:4443":         "http://storage.ns.svc.cluster.local:4443",
		"http://storage.ns.svc.cluster.local:4443/": "http://storage.ns.svc.cluster.local:4443",
		"": "",
	} {
		if got := gcsStorageEndpoint([]injectedEnv{{name: "STORAGE_EMULATOR_HOST", value: in}}); got != want {
			t.Errorf("gcsStorageEndpoint(%q) = %q, want %q", in, got, want)
		}
	}
}
