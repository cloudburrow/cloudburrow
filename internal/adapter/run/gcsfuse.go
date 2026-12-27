package run

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"log/slog"
	"regexp"
	"strings"
	"time"

	runpb "cloud.google.com/go/run/apiv2/runpb"

	"github.com/cloudburrow/cloudburrow/internal/apierror"
	"github.com/cloudburrow/cloudburrow/internal/cluster"
	"github.com/cloudburrow/cloudburrow/internal/k8s"
	"github.com/cloudburrow/cloudburrow/internal/metadata"
)

// Cloud Storage FUSE volumes (#1474).
//
// Cloud Run mounts a `volumes[].gcs` bucket into the container with
// Cloud Storage FUSE, read-write unless readOnly, passing mountOptions to
// gcsfuse. Here the bucket is the instance's Cloud Storage, never Google's:
// a gcsfuse pod per distinct mount (project, service account, bucket,
// read-only, options) runs Google's own gcsfuse, pointed at the instance's
// storage server with --custom-endpoint, as the workload's service account
// (#3413, below), and mounts the bucket on the
// kind node under GCSFuseHostRoot, with Bidirectional propagation so the
// mount is the node's. A revision, a job's task or a worker pool's pod then
// mounts that host directory with HostToContainer propagation, so it sees
// the FUSE mount made under it. Knative refuses a privileged container and a
// CSI volume would need GKE's token flow, which is why the mount is made at
// the node rather than in the workload's pod. A service mounts the directory
// through a PersistentVolume and claim (gcsClaims), as Knative makes a
// hostPath mount read-only.
//
// The mount pod is applied, and the bucket seen mounted, before the
// workload that mounts it: otherwise the workload could write into the bare
// host directory, under the mount that then hides it. The pod, and a
// service's claim, are shared by every workload of the project that runs as
// the same service account and mounts the same bucket with the same options
// (#2677, #3413), and removed once the last of them is deleted (volumegc.go);
// the data is the bucket's.
//
// The mounter's identity (#3413). Every service API wants a credential the
// instance issued, Cloud Storage's too, so gcsfuse no longer runs with
// --anonymous-access: it takes a token from the metadata server, as on
// Cloud Run, where Cloud Storage FUSE reads the bucket as the service's
// account (GKE's CSI driver, as the pod's, through Workload Identity). The
// pod reaches the metadata server at 169.254.169.254 (its project's host,
// metadata.ProjectHost, mapped there, or the address itself), through its
// node's relay, which tells the server which pod asks (#3388), and it names
// its account's alias of the metadata server (metadataaccount.go) in
// GCSFuseAccountHostEnv, which the server's pod resolver reads as a
// revision's GCE_METADATA_HOST: the token is the workload's account's, and
// the project its metrics are in still the workload's. Since a pod has one
// identity, the account is part of the mount's key: two accounts never
// share a mounter, so neither ever reads the bucket with the other's token.
// STORAGE_EMULATOR_HOST is not set on such a pod: Google's storage client
// reads it as "no authentication", and --custom-endpoint names the server.
//
// Migration. A mounter made before #3413 is named without the account
// (gcsLegacyMountName) and ran anonymously. The revisions, Deployments and
// running executions made then name its node directory, or its claim, and
// keep it: volumegc.go counts them, so it stays while one does and is
// removed once none does. RefreshGCSFuse gives it its users' account when
// the adapter starts, with no deployment (gcsfusemigrate.go).

// GCSFuseImage is the Cloud Storage FUSE CSI driver's sidecar mounter
// v1.24.9-gke.2, Google's image, pinned by the index digest (linux/amd64 and
// linux/arm64). It carries gcsfuse 3.12.0 at /gcsfuse, which is all that is
// run from it: the sidecar mounter's own entrypoint is not used.
const GCSFuseImage = "gke.gcr.io/gcs-fuse-csi-driver-sidecar-mounter:v1.24.9-gke.2@sha256:c3115b88a34e2675b93eaa4e6245fa5ae82bd9f63bcf2dae3ff148d8a902c16b"

// gcsFuseDriver is the CSI driver a v1 (Knative) volume names for Cloud
// Storage FUSE.
const gcsFuseDriver = "gcsfuse.run.googleapis.com"

// GCSFuseHostRoot is the node directory the buckets are mounted under.
const GCSFuseHostRoot = "/var/lib/cloudburrow/gcsfuse"

// gcsFuseMounted is what gcsfuse logs, in the foreground, once the bucket
// is mounted.
const gcsFuseMounted = "successfully mounted"

// gcsFuseWait bounds how long a workload waits for its buckets to mount,
// within the deadline a client gives the call that deploys it.
var gcsFuseWait = 45 * time.Second

// gcsFuseStartWait bounds it for the start's pass over older mounters,
// whose new ones wait for `up` to serve the metadata server (gateMounter).
var gcsFuseStartWait = 3 * time.Minute

// MounterImage is the image, in the cluster, whose wait-metadata command
// (internal/metadatawait) a mounter's init container runs: the storage
// image, which an instance that serves Cloud Storage has.
type MounterImage func(ctx context.Context) (string, error)

// WithMounterImage has the mounters that use the metadata server wait for
// it before gcsfuse starts (gateMounter).
func (s *Server) WithMounterImage(f MounterImage) *Server {
	s.mounterImage = f
	return s
}

// gateMounter gives the mounter's pod in manifest, when its gcsfuse uses
// the metadata server (podEnv), an init container that waits until the
// server answers. The kubelet runs it at every start of the pod, so also
// when the instance starts again, seconds before `up` serves the metadata
// server on the node: gcsfuse, asking then, fails for good (#3452).
func (s *Server) gateMounter(ctx context.Context, manifest string) (string, error) {
	const env = "        - name: GCE_METADATA_HOST\n          value: "
	_, rest, ok := strings.Cut(manifest, env)
	if !ok || s.mounterImage == nil {
		return manifest, nil
	}
	host, _, _ := strings.Cut(rest, "\n")
	image, err := s.mounterImage(ctx)
	for err != nil && k8s.IsUntilAnswered(ctx) && ctx.Err() == nil {
		// At the start, the image may not be in the cluster yet.
		select {
		case <-ctx.Done():
		case <-time.After(gcsKubePoll):
			image, err = s.mounterImage(ctx)
		}
	}
	if err != nil {
		return "", apierror.Internal(err, "the image of a Cloud Storage FUSE mounter's init container")
	}
	return strings.Replace(manifest, "  containers:\n    - name: gcsfuse\n", fmt.Sprintf(`  initContainers:
    - name: wait-metadata
      image: %s
      imagePullPolicy: IfNotPresent
      args: ["wait-metadata", %s]
      resources:
        requests:
          cpu: 10m
          memory: 16Mi
`, image, host)+"  containers:\n    - name: gcsfuse\n", 1), nil
}

// Cloud Trace (#2620). gcsfuse sets up its trace exporter at every start,
// whatever its sampling ratio (trace-sampling-ratio, 0 by default, which
// exports nothing): Google's exporter for Cloud Trace, its default, which
// finds its project and token at the metadata server and, once it has a
// project, dials cloudtrace.googleapis.com:443 and keeps the connection.
// On Cloud Run that is Google's Cloud Trace, in the service's project.
// Here the mounter's pod resolves Google's Cloud Trace names to the
// instance's relay for them (trace.GoogleRelay, its cluster IP in the
// pod's host aliases), trusts the relay's CA and no other (SSL_CERT_FILE,
// which Go reads on Linux), and is told the workload's project
// (--trace-project-id, unless a mount option sets it), so a sampled span
// is in the instance's Cloud Trace under the service's project and no
// connection goes to Google. Without the relay (Cloud Trace not served)
// the exporter is stdout's, which never dials anything.
//
// Cloud Monitoring (#2798). Cloud Run documents the stackdriver-export-interval
// mount option; it and gcsfuse's cloud-metrics-export-interval-secs start
// Google's Cloud Monitoring exporter, which takes its project and token
// from the metadata server and dials monitoring.googleapis.com:443, and
// writes gcsfuse's metrics (Cloud Storage FUSE's metrics page) as
// custom.googleapis.com/gcsfuse/<name>. The relay answers that name too,
// handing the calls to the instance's Cloud Monitoring, and the pod's
// metadata server is the workload project's (metadata.ProjectHost, mapped
// to 169.254.169.254 in its host aliases and named in GCE_METADATA_HOST),
// so the metrics are in the service's project, as on Cloud Run. Without the
// relay, the options that start an exporter of metrics or logs
// (gcsFuseExportOptions) are dropped from the command line, accepted but
// exporting nothing, and nothing dials Google; with it and no Cloud
// Monitoring served, the relay refuses the calls. The OTLP endpoint flags,
// which could name any host, are refused (gcsFuseRefused).

// TraceRelayConfig is how a pod reaches the instance's Cloud Trace at
// Google's names.
type TraceRelayConfig struct {
	// IP is the relay's cluster IP, port 443; "" until it is published.
	IP string
	// Names are the names it answers for.
	Names []string
	// CAPEM is the CA that signs its certificates.
	CAPEM []byte
}

// TraceRelay returns the relay's configuration once it is published, nil
// (or a configuration without an IP) before. It is given only when Cloud
// Trace is served, and read per request: the relay is published to the
// cluster after the adapter starts, and its CA made when Cloud Trace
// starts, which may be after the adapter too (#2620).
type TraceRelay func() *TraceRelayConfig

// WithTraceRelay gives Cloud Storage FUSE mounters the instance's Cloud
// Trace at Google's names.
func (s *Server) WithTraceRelay(f TraceRelay) *Server {
	s.traceRelay = f
	return s
}

// gcsTraceCAConfigMap holds the relay's CA in the namespace, for the
// mounters' pods.
const gcsTraceCAConfigMap = "cloudburrow-trace-ca"

// gcsTraceCADir is where a mounter's pod has the CA.
const gcsTraceCADir = "/etc/cloudburrow-trace"

// gcsTraceRelayWait bounds how long a mount waits for the relay to be
// published, which `up` does before it reports the instance ready;
// gcsTraceRelayStartWait how long the start's pass over older mounters
// (RefreshGCSFuse) does, which begins as the adapter starts, before Cloud
// Trace may have.
var (
	gcsTraceRelayWait      = 30 * time.Second
	gcsTraceRelayStartWait = 3 * time.Minute
)

// gcsTraceRelay is the relay a mounter is given, waiting up to wait for it
// to be published. It is nil when Cloud Trace is not served, and when the
// relay is not published in time: the mounter's exporter is then stdout's,
// which never dials anything, and the pod is replaced by the relay's once
// it is (gcsFuseState.stale).
func (s *Server) gcsTraceRelay(ctx context.Context, wait time.Duration) *TraceRelayConfig {
	if s.traceRelay == nil {
		return nil
	}
	deadline := time.Now().Add(wait)
	for {
		if r := s.traceRelay(); r != nil && r.IP != "" && len(r.CAPEM) > 0 && len(r.Names) > 0 {
			return r
		}
		if time.Now().After(deadline) {
			if wait == 0 {
				return nil
			}
			slog.Warn("Cloud Run: Cloud Trace's relay is not published; a Cloud Storage FUSE mounter exports its spans to its log until it is", "waited", wait)
			return nil
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(gcsTraceRelayPoll):
		}
	}
}

// gcsTraceRelayPoll is how often gcsTraceRelay asks.
const gcsTraceRelayPoll = 500 * time.Millisecond

// gcsFuseOptions are the mount options passed to FUSE itself (`-o`); every
// other option is a gcsfuse flag, as GKE's driver passes them.
var gcsFuseOptions = map[string]bool{
	"ro": true, "rw": true, "exec": true, "noexec": true, "suid": true, "nosuid": true,
	"dev": true, "nodev": true, "atime": true, "noatime": true, "allow_other": true,
	"default_permissions": true, "sync": true, "async": true, "dirsync": true,
}

// gcsFuseRefused are the gcsfuse flags a mount option may not set: each
// would point gcsfuse away from the instance's storage, give it credentials,
// or stop it serving in the foreground.
var gcsFuseRefused = map[string]bool{
	"custom-endpoint": true, "anonymous-access": true, "key-file": true, "token-url": true,
	"reuse-token-from-url": true, "foreground": true, "config-file": true, "client-protocol": true,
	"enable-google-lib-auth": true, "impersonate-service-account": true, "billing-project": true,
	"log-file": true, "experimental-otel-metrics-endpoint": true, "experimental-otel-logging-endpoint": true,
}

// gcsFuseExportOptions are the gcsfuse flags that start an exporter of
// metrics or logs to Google (#2798): kept only when the mounter has the
// relay.
var gcsFuseExportOptions = []string{"stackdriver-export-interval", "cloud-metrics-export-interval-secs",
	"experimental-enable-otel-metrics", "experimental-enable-otel-logging"}

var gcsFuseOptionRE = regexp.MustCompile(`^[a-z][a-z0-9_-]*(=[^\s]*)?$`)

// checkGCSVolume validates a Cloud Storage volume's bucket and options.
func checkGCSVolume(v *runpb.Volume) error {
	g := v.GetGcs()
	if g.GetBucket() == "" {
		return apierror.InvalidArgument("volume %q: gcs.bucket is required", v.GetName())
	}
	_, err := gcsFuseArgs(g)
	if err != nil {
		return apierror.InvalidArgument("volume %q: %v", v.GetName(), err)
	}
	return nil
}

// gcsFuseArgs are gcsfuse's flags for a volume's mountOptions, before the
// endpoint and the mount point.
func gcsFuseArgs(g *runpb.GCSVolumeSource) ([]string, error) {
	var args []string
	if g.GetReadOnly() {
		args = append(args, "-o", "ro")
	}
	for _, raw := range g.GetMountOptions() {
		for _, opt := range strings.FieldsFunc(raw, func(r rune) bool { return r == ',' || r == ';' }) {
			opt = strings.TrimPrefix(strings.TrimSpace(opt), "--")
			if opt == "" {
				continue
			}
			if !gcsFuseOptionRE.MatchString(opt) {
				return nil, fmt.Errorf("mount option %q is not KEY or KEY=VALUE", opt)
			}
			key, _, _ := strings.Cut(opt, "=")
			switch {
			case gcsFuseRefused[key]:
				return nil, fmt.Errorf("mount option %q is set by the instance and cannot be changed", key)
			case gcsFuseOptions[key]:
				args = append(args, "-o", opt)
			default:
				args = append(args, "--"+opt)
			}
		}
	}
	return args, nil
}

// gcsMountName names the gcsfuse pod of one mount, and its node directory,
// for workloads of project that run as serviceAccount (the template's; ""
// is the project's Compute Engine default account, workloadAccount). Every
// workload of the project and account that mounts the same bucket with the
// same options shares them; another project's or another account's never
// does (#2677, #3413: the pod reads the bucket as its account). On Google Cloud each instance runs its own gcsfuse, and what
// it emits (its spans, with trace-sampling-ratio above 0, its log) is the
// service's, in the service's project; gcsfuse cannot tell which mount user
// an operation is for, so a pod shared across projects would file every one
// under whichever project made it. A mount's name of a version before #2677
// (no project), or before #3413 (no account, gcsLegacyMountName), stays as
// it is for the workloads that name it, until they are written again or
// deleted (volumegc.go).
func gcsMountName(project, serviceAccount string, g *runpb.GCSVolumeSource) string {
	account := strings.ToLower(workloadAccount(project, serviceAccount))
	h := sha256.Sum256([]byte("account\x00" + account + "\x00" + project + "\x00" + g.GetBucket() + "\x00" +
		fmt.Sprint(g.GetReadOnly()) + "\x00" + strings.Join(g.GetMountOptions(), "\x00")))
	return "run-gcsfuse-" + hex.EncodeToString(h[:6])
}

// gcsLegacyMountName is a mount's name from #2677 until #3413: shared by
// every account of the project. Nothing new is mounted under it, and it
// stays only while a workload made then names it (gcsfusemigrate.go).
func gcsLegacyMountName(project string, g *runpb.GCSVolumeSource) string {
	h := sha256.Sum256([]byte(project + "\x00" + g.GetBucket() + "\x00" + fmt.Sprint(g.GetReadOnly()) + "\x00" +
		strings.Join(g.GetMountOptions(), "\x00")))
	return "run-gcsfuse-" + hex.EncodeToString(h[:6])
}

// gcsHostPath is the node directory a volume's bucket is mounted on for
// workloads of project that run as serviceAccount.
func gcsHostPath(project, serviceAccount string, g *runpb.GCSVolumeSource) string {
	return GCSFuseHostRoot + "/" + gcsMountName(project, serviceAccount, g)
}

// The mounter pod's spec version (#2620): a pod without it, or with an
// older one, is replaced (gcsfusereplace.go). Version 2 is the first whose
// gcsfuse never reaches Google's Cloud Trace: its exporter is the relay's,
// or stdout's. Version 3 (#2798) is the first whose metrics exporter reaches
// the instance's Cloud Monitoring in the workload's project. annTraceRelay is the relay's address the pod was given ("",
// stdout's exporter), annGCSProject the project its spans are in,
// annGCSAccount the service account it reads the bucket as ("": none,
// anonymous), annGCSShared "true" on one re-made for the users of a mounter
// of before #3413 (gcsfusemigrate.go). #3413 keeps version 3: a mounter of an
// account is a new pod, under a new name, and one of before keeps its
// layout (gcsFuseState.mount reads both).
const (
	labelGCSFuseSpec = "cloudburrow.dev/gcsfuse-spec"
	gcsFuseSpec      = "3"
	annGCSProject    = "cloudburrow.dev/gcs-project"
	annGCSAccount    = "cloudburrow.dev/gcs-service-account"
	annGCSShared     = "cloudburrow.dev/gcs-shared-mount"
	annTraceRelay    = "cloudburrow.dev/trace-relay"
)

// GCSFuseAccountHostEnv names, in a mounter's gcsfuse container, its
// account's alias of the metadata server (#3413): the metadata server's
// pod resolver (cmd/cloudburrow's metadataPods) reads it as it reads a
// revision's GCE_METADATA_HOST, and answers the pod as that account. The
// pod's GCE_METADATA_HOST is its project's host, whose project its
// exporters need.
const GCSFuseAccountHostEnv = "CLOUDBURROW_METADATA_ACCOUNT_HOST"

// gcsStorageEndpoint is the storage server's in-cluster URL, from the
// STORAGE_EMULATOR_HOST every workload is given, or "" when Cloud Storage
// is not enabled.
func gcsStorageEndpoint(injected []injectedEnv) string {
	for _, e := range injected {
		if e.name != "STORAGE_EMULATOR_HOST" || e.value == "" {
			continue
		}
		v := e.value
		if !strings.Contains(v, "://") {
			v = "http://" + v
		}
		return strings.TrimSuffix(v, "/")
	}
	return ""
}

// gcsFusePod renders the gcsfuse pod of one mount. gcsfuse runs privileged
// (it opens /dev/fuse and mounts) in the foreground, logging to stdout; the
// mount's own directory is a second hostPath volume, so the kubelet creates
// it before gcsfuse mounts onto it.
//
// The pod reaches Cloud Trace through relay (see TraceRelayConfig), its
// spans in project; a nil relay makes its exporter stdout's. It reads the
// bucket as serviceAccount (the template's, "" for the default).
func gcsFusePod(namespace, instance, endpoint, project, serviceAccount string, g *runpb.GCSVolumeSource, relay *TraceRelayConfig) (string, error) {
	opts, err := gcsFuseArgs(g)
	if err != nil {
		return "", err
	}
	return gcsFuseManifest(namespace, instance, endpoint, project, workloadAccount(project, serviceAccount),
		gcsMountName(project, serviceAccount, g), g.GetBucket(), opts, false, relay), nil
}

// gcsFuseManifest renders the pod of the mount name, of bucket, with opts,
// gcsfuse's flags from the volume's options (gcsFuseArgs), reading the
// bucket as account (an email). shared marks a mounter RefreshGCSFuse
// re-makes for the users of one of before #3413; only such a one may have
// account "", which is anonymous (gcsSharedIdentity).
func gcsFuseManifest(namespace, instance, endpoint, project, account, name, bucket string, opts []string, shared bool, relay *TraceRelayConfig) string {
	args := []string{"--foreground", "--custom-endpoint=" + endpoint + "/storage/v1/",
		"--implicit-dirs", "-o", "allow_other"}
	if account == "" {
		args = append([]string{"--foreground", "--anonymous-access"}, args[1:]...)
	}
	if relay != nil && project != "" && !hasFlag(opts, "trace-project-id") {
		args = append(args, "--trace-project-id="+project)
	}
	if relay == nil {
		// gcsfuse adds up its trace-exporters flags: none of the options'
		// may name Google's exporter. Nor may one start an exporter of
		// metrics or logs, which would dial Google's names (#2798).
		kept := make([]string, 0, len(opts))
		for _, o := range opts {
			if !strings.HasPrefix(o, "--trace-exporters") && !isExportOption(o) {
				kept = append(kept, o)
			}
		}
		opts = append(kept, "--trace-exporters=stdout")
	}
	args = append(args, opts...)
	args = append(args, bucket, "/mnt/gcsfuse/"+name)
	sharedNote := ""
	if shared {
		sharedNote = fmt.Sprintf("    %s: \"true\"\n", annGCSShared)
	}
	relayIP := ""
	if relay != nil {
		relayIP = relay.IP
	}
	var b strings.Builder
	if relay != nil {
		fmt.Fprintf(&b, `apiVersion: v1
kind: ConfigMap
metadata:
  name: %[1]s
  namespace: %[2]s
  labels:
    cloudburrow.dev/owned: "true"
    cloudburrow.dev/instance: %[3]q
data:
  ca.pem: %[4]q
---
`, gcsTraceCAConfigMap, namespace, instance, string(relay.CAPEM))
	}
	fmt.Fprintf(&b, `apiVersion: v1
kind: Pod
metadata:
  name: %[1]s
  namespace: %[2]s
  labels:
    cloudburrow.dev/owned: "true"
    cloudburrow.dev/instance: %[3]q
    cloudburrow.dev/gcsfuse: %[1]s
    %[14]s: %[15]q
  annotations:
    cloudburrow.dev/gcs-bucket: %[4]q
    %[16]s: %[17]q
    %[18]s: %[19]q
    %[20]s: %[21]q
%[22]sspec:
  restartPolicy: Always
  terminationGracePeriodSeconds: 10
%[10]s  containers:
    - name: gcsfuse
      image: %[5]s
      command: ["/gcsfuse"]
      args: [%[6]s]
      env:
%[7]s%[11]s      securityContext:
        privileged: true
      volumeMounts:
        - name: root
          mountPath: /mnt/gcsfuse
          mountPropagation: Bidirectional
        - name: dir
          mountPath: /mount-dir
%[12]s  volumes:
    - name: root
      hostPath:
        path: %[8]s
        type: DirectoryOrCreate
    - name: dir
      hostPath:
        path: %[9]s
        type: DirectoryOrCreate
%[13]s---
`, name, namespace, instance, bucket, GCSFuseImage, quote(args), storageEnv(account, endpoint), GCSFuseHostRoot, GCSFuseHostRoot+"/"+name,
		traceAliases(relay, project), podEnv(relay, namespace, project, account), traceMount(relay), traceVolume(relay),
		labelGCSFuseSpec, gcsFuseSpec, annGCSProject, project, annTraceRelay, relayIP, annGCSAccount, account, sharedNote)
	return b.String()
}

// storageEnv is the gcsfuse container's STORAGE_EMULATOR_HOST: only an
// anonymous mounter's (account ""). Google's storage client reads the
// variable as "no authentication", and an account's mounter must send its
// token; --custom-endpoint names the server either way.
func storageEnv(account, endpoint string) string {
	if account != "" {
		return ""
	}
	return fmt.Sprintf("        - name: STORAGE_EMULATOR_HOST\n          value: %q\n", endpoint)
}

// isExportOption reports whether o, a gcsfuse flag from a mount option,
// is one of gcsFuseExportOptions.
func isExportOption(o string) bool {
	for _, name := range gcsFuseExportOptions {
		if o == "--"+name || strings.HasPrefix(o, "--"+name+"=") {
			return true
		}
	}
	return false
}

// hasFlag reports whether args, gcsfuse's flags from mount options, set
// the flag name.
func hasFlag(args []string, name string) bool {
	for _, a := range args {
		if a == "--"+name || strings.HasPrefix(a, "--"+name+"=") {
			return true
		}
	}
	return false
}

// The pod spec's lines for the relay, and for the metadata server. The
// host aliases are the relay's, and the project's metadata host's beside
// it, "" without a relay. An account's mounter (#3413) always names the
// metadata server, for its token: its project's host with the relay (whose
// exporters need the project), or else 169.254.169.254 itself, which its
// node's relay serves; an anonymous one (account "") only with the relay.
func traceAliases(r *TraceRelayConfig, project string) string {
	if r == nil {
		return ""
	}
	out := fmt.Sprintf("  hostAliases:\n    - ip: %q\n      hostnames: [%s]\n", r.IP, quote(r.Names))
	if h := metadata.ProjectHost(project); h != "" {
		out += fmt.Sprintf("    - ip: %q\n      hostnames: [%q]\n", cluster.MetadataIP, h)
	}
	return out
}

func podEnv(r *TraceRelayConfig, namespace, project, account string) string {
	out := ""
	host := ""
	if r != nil {
		out += fmt.Sprintf("        - name: SSL_CERT_FILE\n          value: %q\n", gcsTraceCADir+"/ca.pem")
		host = metadata.ProjectHost(project)
	}
	if host == "" && account != "" {
		host = cluster.MetadataIP
	}
	if host != "" {
		out += fmt.Sprintf("        - name: GCE_METADATA_HOST\n          value: %q\n", host)
	}
	if account != "" {
		out += fmt.Sprintf("        - name: %s\n          value: %q\n", GCSFuseAccountHostEnv, gcsAccountHost(namespace, account))
	}
	return out
}

// gcsAccountHost is account's alias of the metadata server, as a
// revision's GCE_METADATA_HOST names it (withWorkloadMetadata), without the
// port: only its first label is read.
func gcsAccountHost(namespace, account string) string {
	return metadataAliasLabel(account) + "." + namespace + ".svc.cluster.local"
}

func traceMount(r *TraceRelayConfig) string {
	if r == nil {
		return ""
	}
	return fmt.Sprintf("        - name: trace-ca\n          mountPath: %s\n          readOnly: true\n", gcsTraceCADir)
}

func traceVolume(r *TraceRelayConfig) string {
	if r == nil {
		return ""
	}
	return fmt.Sprintf("    - name: trace-ca\n      configMap:\n        name: %s\n", gcsTraceCAConfigMap)
}

// ensureGCSFuse applies the gcsfuse pod of each Cloud Storage volume of a
// workload of project running as serviceAccount, and waits until its bucket
// is mounted, before the workload that mounts it is applied. The account's
// alias of the metadata server goes first, so the mounter's first token is
// its account's (#3413).
func (s *Server) ensureGCSFuse(ctx context.Context, project, serviceAccount string, volumes []*runpb.Volume) error {
	var mounts []*runpb.GCSVolumeSource
	seen := map[string]bool{}
	for _, v := range volumes {
		if g := v.GetGcs(); g != nil && !seen[gcsMountName(project, serviceAccount, g)] {
			seen[gcsMountName(project, serviceAccount, g)] = true
			mounts = append(mounts, g)
		}
	}
	if len(mounts) == 0 {
		return nil
	}
	endpoint := gcsStorageEndpoint(s.injectedRaw(project))
	if endpoint == "" {
		return apierror.FailedPrecondition("a Cloud Storage volume mounts a bucket, but Cloud Storage is not enabled on this instance")
	}
	if err := s.ensureWorkloadMetadata(ctx, project, serviceAccount); err != nil {
		return err
	}
	relay := s.gcsTraceRelay(ctx, gcsTraceRelayWait)
	var restart []string
	for _, g := range mounts {
		manifest, err := gcsFusePod(s.kn.namespace(), s.instance, endpoint, project, serviceAccount, g, relay)
		if err != nil {
			return apierror.InvalidArgument("%v", err)
		}
		if manifest, err = s.gateMounter(ctx, manifest); err != nil {
			return err
		}
		name := gcsMountName(project, serviceAccount, g)
		replaced, err := s.ensureGCSFusePod(ctx, name, manifest, relay)
		if err != nil {
			return err
		}
		if replaced {
			restart = append(restart, name)
		}
	}
	for _, g := range mounts {
		if err := s.awaitGCSMount(ctx, gcsMountName(project, serviceAccount, g), g.GetBucket()); err != nil {
			return err
		}
	}
	return s.restartMountUsers(ctx, restart)
}

// awaitGCSMount waits for the gcsfuse pod name to report bucket mounted.
func (s *Server) awaitGCSMount(ctx context.Context, name, bucket string) error {
	wait := gcsFuseWait
	if k8s.IsUntilAnswered(ctx) {
		wait = gcsFuseStartWait
	}
	deadline := time.Now().Add(wait)
	var last string
	for {
		out, err := s.kn.Kube.Do(ctx, "", "logs", "-n", s.kn.namespace(), "pod/"+name, "-c", "gcsfuse", "--tail=200")
		if err == nil && strings.Contains(out, gcsFuseMounted) {
			return nil
		}
		if err == nil {
			last = strings.TrimSpace(out)
		} else if k8s.IsUntilAnswered(ctx) && !k8s.IsVerdict(err.Error()) {
			// The API server is away, which says nothing of the mount.
			deadline = time.Now().Add(wait)
		}
		if time.Now().After(deadline) {
			if i := strings.LastIndex(last, "\n"); i >= 0 && len(last)-i > 0 {
				last = last[i+1:]
			}
			return apierror.FailedPrecondition("bucket %q was not mounted by Cloud Storage FUSE within %s: %s",
				bucket, wait, last)
		}
		select {
		case <-ctx.Done():
			return apierror.FailedPrecondition("bucket %q: %v", bucket, ctx.Err())
		case <-time.After(time.Second):
		}
	}
}

// gcsClaims renders, as documents to apply before a Knative Service, a
// PersistentVolume of the node directory each of its Cloud Storage volumes'
// buckets is mounted on, and a claim bound to it. Knative makes a hostPath
// mount read-only whatever the pod asks, and lets a claim be written
// (kubernetes.podspec-persistent-volume-write). Like an NFS volume's, they
// are pre-bound, with a nominal size, and removed once no service uses them
// (volumegc.go).
func gcsClaims(namespace, instance, project, serviceAccount string, volumes []*runpb.Volume) string {
	var b strings.Builder
	seen := map[string]bool{}
	for _, v := range volumes {
		g := v.GetGcs()
		if g == nil || seen[gcsMountName(project, serviceAccount, g)] {
			continue
		}
		name := gcsMountName(project, serviceAccount, g)
		seen[name] = true
		mode := "ReadWriteMany"
		if g.GetReadOnly() {
			mode = "ReadOnlyMany"
		}
		fmt.Fprintf(&b, `apiVersion: v1
kind: PersistentVolume
metadata:
  name: %[1]s
  labels:
    cloudburrow.dev/owned: "true"
    cloudburrow.dev/instance: %[2]q
spec:
  capacity:
    storage: 1Gi
  accessModes: [%[3]s]
  persistentVolumeReclaimPolicy: Retain
  storageClassName: ""
  claimRef:
    namespace: %[4]s
    name: %[1]s
  hostPath:
    path: %[5]s
    type: Directory
---
apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: %[1]s
  namespace: %[4]s
  labels:
    cloudburrow.dev/owned: "true"
    cloudburrow.dev/instance: %[2]q
spec:
  accessModes: [%[3]s]
  storageClassName: ""
  volumeName: %[1]s
  resources:
    requests:
      storage: 1Gi
---
`, name, instance, mode, namespace, gcsHostPath(project, serviceAccount, g))
	}
	return b.String()
}
