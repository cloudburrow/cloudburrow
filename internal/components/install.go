package components

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/httpfetch"
	"github.com/cloudburrow/cloudburrow/internal/k8s"
)

// ErrInstallFailed means a component could not be installed or did not become
// ready within its bound.
var ErrInstallFailed = errors.New("component install failed")

// Installer applies CloudBurrow's components to a cluster.
type Installer struct {
	Kubeconfig string
	Namespace  string
	Instance   string
	// Kube runs kubectl, through internal/k8s; nil is the kubectl on PATH.
	Kube k8s.Invoker
	Out  io.Writer
	// Fetch downloads a pinned manifest; nil is an HTTPS GET. Manifests
	// overrides KnativeManifests. Both are for tests.
	Fetch     func(ctx context.Context, url string) ([]byte, error)
	Manifests []Manifest
}

// maxManifestBytes bounds a downloaded release YAML; serving-core is about
// 500 KB.
const maxManifestBytes = 16 << 20

// FetchManifest downloads a release YAML over HTTPS, bounded in time and
// size, retrying a transient failure (httpfetch.Get): one 500 from
// GitHub's release download failed a whole up. It does not check the
// pin: the caller compares the bytes with Manifest.SHA256 before using
// them, as InstallKnative does, so a mismatch is never retried.
func FetchManifest(ctx context.Context, url string) ([]byte, error) { return httpFetch(ctx, url) }

// manifestFetch is FetchManifest's httpfetch.Options; tests shorten its
// waits.
var manifestFetch = httpfetch.Options{MaxBytes: maxManifestBytes}

func httpFetch(ctx context.Context, url string) ([]byte, error) {
	return httpfetch.Get(ctx, url, manifestFetch)
}

// kubectl runs kubectl --kubeconfig K ARGS, in kubectl's default context;
// a call that acts in a namespace names it in args. Each call is one step
// of up, which a failure fails: one that is safe to run again
// (k8s.RetrySafe) runs again while the API server or etcd fails
// transiently (k8s.IsTransient, #3101), within kubeRetry.
func (i *Installer) kubectl(ctx context.Context, stdin string, args ...string) (string, error) {
	inv := i.Kube
	if inv == nil {
		inv = k8s.Subprocess{}
	}
	return k8s.NewWith(inv, i.Kubeconfig, "", "").WithRetry(kubeRetry).Do(ctx, stdin, args...)
}

// kubeRetry is Installer.kubectl's retry of a transient failure; tests
// shorten it.
var kubeRetry = k8s.UpBackoff

// logMu serializes logf: Start waits for the cluster's DNS in a goroutine
// beside InstallBackends (#1781), and both log to the same Out.
var logMu sync.Mutex

func (i *Installer) logf(format string, a ...any) {
	if i.Out != nil {
		logMu.Lock()
		defer logMu.Unlock()
		fmt.Fprintf(i.Out, format, a...)
	}
}

// beforeApply is the running instance's step before a manifest is
// applied (SetBeforeApply); nil until `up` sets it.
var beforeApply atomic.Pointer[func(ctx context.Context, kubeconfig, manifest string) error]

// SetBeforeApply makes f run before every Installer applies a manifest,
// with the Installer's kubeconfig: `up` sets it to import the images the
// manifest names that its offline cache holds as on-demand images
// (#2696) into the cluster's nodes, so a resource's pods never ask a
// registry for them. nil removes it.
func SetBeforeApply(f func(ctx context.Context, kubeconfig, manifest string) error) {
	if f == nil {
		beforeApply.Store(nil)
		return
	}
	beforeApply.Store(&f)
}

// Apply applies a manifest from stdin.
func (i *Installer) Apply(ctx context.Context, manifest string) error {
	if f := beforeApply.Load(); f != nil {
		if err := (*f)(ctx, i.Kubeconfig, manifest); err != nil {
			return fmt.Errorf("%w: %w", ErrInstallFailed, err)
		}
	}
	if _, err := i.kubectl(ctx, manifest, "apply", "-f", "-"); err != nil {
		return fmt.Errorf("%w: %w", ErrInstallFailed, err)
	}
	return nil
}

// EnsureNamespace creates the managed namespace, labelled for ownership.
//
// It runs whenever the cluster does, not only when a backend is installed:
// Cloud KMS keeps its state in this namespace and diagnose and logs look
// for it, and an instance whose services deploy no pod used to have none
// (#571). A second apply of the same manifest is a no-op.
func (i *Installer) EnsureNamespace(ctx context.Context) error {
	return i.Apply(ctx, NamespaceManifest(i.Namespace, i.Instance))
}

// InstallBackends creates the namespace and deploys the selected backends.
func (i *Installer) InstallBackends(ctx context.Context, backends []Backend, timeout time.Duration) error {
	if err := i.EnsureNamespace(ctx); err != nil {
		return err
	}
	for _, b := range backends {
		i.logf("  installing %s...\n", b.Name)
		if err := i.Apply(ctx, b.Manifest(i.Namespace, i.Instance)); err != nil {
			return fmt.Errorf("install %s: %w", b.Name, err)
		}
	}
	for _, b := range backends {
		if err := i.waitDeployment(ctx, i.Namespace, b.Name, timeout); err != nil {
			return err
		}
	}
	return nil
}

// waitDeployment waits for a Deployment's current spec to be rolled out.
//
// Readiness is asked of Kubernetes rather than assumed from a successful apply:
// an apply only means the object was accepted.
//
// Rollout status, not condition=Available. Available stays true through a
// rolling update while the old pod keeps serving, so a restart that changed
// the spec — `up --mode ephemeral` after a persistent run drops the volume —
// reported ready with the old pod, on the old volume, still answering (#297,
// measured). Rollout status returns only once every replica runs the new
// spec and the old ones are gone.
func (i *Installer) waitDeployment(ctx context.Context, namespace, name string, timeout time.Duration) error {
	_, err := i.kubectl(ctx, "", "-n", namespace, "rollout", "status",
		"deployment/"+name, "--watch=true",
		fmt.Sprintf("--timeout=%ds", int(timeout.Seconds())))
	if err != nil {
		// Surface why it never became ready, not just that it did not.
		events, _ := i.kubectl(ctx, "", "-n", namespace, "get", "events",
			"--field-selector", "involvedObject.name="+name, "--sort-by=.lastTimestamp")
		msg := fmt.Errorf("%w: %s did not become ready within %s: %w\n%s",
			ErrInstallFailed, name, timeout, err, truncate(events, 600))
		if logs := i.lastLogs(ctx, namespace, name); logs != "" {
			return fmt.Errorf("%w\n%s", msg, logs)
		}
		return msg
	}
	return nil
}

// lastLogs is the end of what the newest pod of a Deployment printed, for
// a rollout that failed. A container that exits at start is restarted
// forever, and the events say only that it is backing off; its own words,
// such as the storage server refusing its data directory (#780), are in
// its log. "" when there is no pod or no log.
func (i *Installer) lastLogs(ctx context.Context, namespace, name string) string {
	pods, err := i.kubectl(ctx, "", "-n", namespace, "get", "pods", "-l", "app="+name,
		"--sort-by=.metadata.creationTimestamp", "-o", "name")
	if err != nil {
		return ""
	}
	lines := strings.Fields(pods)
	if len(lines) == 0 {
		return ""
	}
	pod := lines[len(lines)-1]
	logs, err := i.kubectl(ctx, "", "-n", namespace, "logs", pod, "--tail=20")
	if err != nil || strings.TrimSpace(logs) == "" {
		return ""
	}
	return "last lines " + pod + " logged:\n" + truncate(logs, 2000)
}

// InstallKnative applies Knative Serving and its networking layer.
//
// Cloud Run workloads execute on Knative (ADR-0005); this is what makes the
// Cloud Run adapter possible at all.
func (i *Installer) InstallKnative(ctx context.Context, timeout time.Duration) error {
	manifests := i.Manifests
	if manifests == nil {
		manifests = KnativeManifests()
	}
	fetch := i.Fetch
	if fetch == nil {
		fetch = httpFetch
	}
	for _, m := range manifests {
		// Downloaded and checked here, then applied from stdin, so kubectl
		// never fetches bytes nobody compared with the pin (#597).
		body, err := fetch(ctx, m.URL)
		if err != nil {
			return fmt.Errorf("%w: download %s: %w", ErrInstallFailed, m.Name, err)
		}
		sum := sha256.Sum256(body)
		if got := hex.EncodeToString(sum[:]); got != m.SHA256 {
			return fmt.Errorf("%w: %s has sha256 %s, not the pinned %s; refusing to apply it",
				ErrInstallFailed, m.Name, got, m.SHA256)
		}
		i.logf("  verified %s sha256:%s\n", m.Name, m.SHA256[:12])
		i.logf("  applying %s\n", shortURL(m.URL))
		if _, err := i.kubectl(ctx, string(body), "apply", "-f", "-"); err != nil {
			return fmt.Errorf("%w: apply %s: %w", ErrInstallFailed, m.Name, err)
		}
		// The next manifest creates objects of the kinds this one defines,
		// and the API refuses them until the CRDs are Established. Applying
		// straight on failed intermittently with "no matches for kind" (#357).
		if strings.HasSuffix(m.Name, "-crds.yaml") {
			if _, err := i.kubectl(ctx, "", "wait", "--for=condition=Established", "crd",
				"-l", "knative.dev/crd-install=true",
				fmt.Sprintf("--timeout=%ds", int(timeout.Seconds()))); err != nil {
				return fmt.Errorf("%w: Knative CRDs from %s were not established: %w", ErrInstallFailed, m.Name, err)
			}
		}
	}

	// Kourier must be selected explicitly; Knative ships no default ingress.
	if err := i.patchValidated(ctx, "patch", "configmap/config-network",
		"-n", "knative-serving", "--type", "merge",
		"-p", `{"data":{"ingress-class":"kourier.ingress.networking.knative.dev"}}`); err != nil {
		return fmt.Errorf("%w: select kourier ingress: %w", ErrInstallFailed, err)
	}
	if err := i.ConfigureDeployment(ctx); err != nil {
		return err
	}

	// Publish the gateway and name services under a domain that resolves to
	// loopback without DNS egress (#86).
	if err := i.ConfigureIngress(ctx, DefaultDomain); err != nil {
		return err
	}

	return i.WaitKnative(ctx, timeout)
}

// WaitKnative waits for Knative Serving and its ingress to be Available.
//
// It is also the first step against a cluster that already has Knative:
// after stop and up its webhooks are still coming back, and a config patch
// made before they answer fails with "failed calling webhook" (#568,
// measured in a merge-queue build).
func (i *Installer) WaitKnative(ctx context.Context, timeout time.Duration) error {
	for _, ns := range []string{"knative-serving", "kourier-system"} {
		i.logf("  waiting for %s...\n", ns)
		if _, err := i.kubectl(ctx, "", "-n", ns, "wait",
			"--for=condition=Available", "deployment", "--all",
			fmt.Sprintf("--timeout=%ds", int(timeout.Seconds()))); err != nil {
			i.diagnose(ctx, ns, "", "")
			return fmt.Errorf("%w: %s did not become ready: %w", ErrInstallFailed, ns, err)
		}
	}
	return nil
}

// restartTarget is a Deployment, or with no name every Deployment of a
// namespace, that RestartKnative replaces.
type restartTarget struct {
	namespace string
	name      string
}

// warmRestarts are what a warm start replaces (#1610), in two stages.
//
// First CoreDNS and Knative Serving's own pods, which need only the API.
// CoreDNS fails as Knative does: its first list of the API, made before
// the Service network worked, failed, and its informers' retry backoff
// kept it unready for some 40 s.
//
// Then Kourier's gateway, once warmGate is Ready: it finds its
// configuration server, net-kourier-controller, by name. Started beside
// CoreDNS, its first lookups failed, its xDS stream's retry backoff held
// it unready, and the kubelet killed it for failing its liveness probe;
// up then took up to 58 s. Its readiness probe waits 10 s before its first
// try, so it starts as soon as what it needs is there, not after the
// activator.
//
// metrics-server, installed beside Knative (#1789), goes in the first
// stage too (#2621): started with the node, it panics on its first read of
// the API ("dial tcp 10.96.0.1:443: i/o timeout") and the kubelet's restart
// backoff held it unready, so up, which waits for it, was ready 20 to 30 s
// after Knative was (measured on an M-series Mac, 2026-12-06).
var (
	warmRestarts = [][]restartTarget{
		{{namespace: "kube-system", name: "coredns"}, metricsServer, {namespace: "knative-serving"}},
		{{namespace: "kourier-system"}},
	}
	warmGate = []restartTarget{
		{namespace: "kube-system", name: "coredns"},
		{namespace: "knative-serving", name: "net-kourier-controller"},
	}
)

// clusterDNS is CoreDNS's Deployment, which every pod's lookup of a
// Service name goes through: the bigquery front's of cloudburrow-host, for
// Resource Manager (#1781).
var clusterDNS = restartTarget{namespace: "kube-system", name: "coredns"}

// RestartClusterDNS replaces CoreDNS's pods and waits until its Deployment
// has as many Ready pods of the new template as it asks for (#1781): what
// RestartKnative does for CoreDNS, for an instance without Cloud Run.
//
// After a warm start without it, nothing restarted CoreDNS: its pods,
// started with the node before the Service network worked, waited out
// their informers' retry backoff, unready, some 30 s after up was ready
// (measured 2026-11-18, --services bigquery,storage, Docker Desktop
// arm64). Until then the cluster's DNS Service had no endpoint, and a
// pod's lookup of a Service name failed ("read udp ... 10.96.0.10:53:
// connection refused", or no answer): the bigquery front could not ask
// Resource Manager of a project, and answered a project created a moment
// before 404 "project P is not found".
func (i *Installer) RestartClusterDNS(ctx context.Context, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	stamp := time.Now().UTC().Format(time.RFC3339Nano)
	want := map[restartTarget]int{}
	names, err := i.restartTargets(ctx, clusterDNS, stamp, want)
	if err != nil {
		return err
	}
	if len(names) == 0 {
		return nil // a cluster without CoreDNS: nothing to wait for
	}
	i.logf("  restarted %s on the running network\n", strings.Join(names, ", "))
	if err := i.waitRestarted(ctx, []restartTarget{clusterDNS}, want, stamp, deadline, timeout); err != nil {
		return err
	}
	return i.WaitEndpoints(ctx, time.Until(deadline), clusterDNS.namespace)
}

// WaitClusterDNS waits until CoreDNS's Deployment is Available, on a
// cluster this up did not restart, whose Deployment status is this
// boot's (#1781).
func (i *Installer) WaitClusterDNS(ctx context.Context, timeout time.Duration) error {
	i.logf("  waiting for the cluster's DNS...\n")
	if _, err := i.kubectl(ctx, "", "-n", clusterDNS.namespace, "wait", "--for=condition=Available",
		"deployment/"+clusterDNS.name, fmt.Sprintf("--timeout=%ds", int(timeout.Seconds()))); err != nil {
		i.diagnose(ctx, clusterDNS.namespace, clusterDNS.name, "")
		return fmt.Errorf("%w: the cluster's DNS (%s/%s) did not become ready: %w", ErrInstallFailed,
			clusterDNS.namespace, clusterDNS.name, err)
	}
	return nil
}

// RestartedAtAnnotation marks the pod template of a Deployment
// RestartKnative replaced, with the time it did (#1610).
const RestartedAtAnnotation = "cloudburrow.dev/restarted-at"

// knativeRestartEvery spaces RestartKnative's polls of the new pods.
var knativeRestartEvery = 250 * time.Millisecond

// RestartKnative replaces the pods of CoreDNS and of every Deployment of
// Knative Serving and its ingress (warmRestarts), and waits until each
// Deployment has as many Ready pods of its new template as it asks for
// (#1610).
//
// It is for a warm start, once the kubernetes Service answers: the pods the
// kubelet restarted with the node started before it did, and either exited
// and wait out a restart backoff (Knative) or wait out a retry backoff of
// their own (CoreDNS); and their Deployments' status predates the stop.
// The new pods start on a working network, and their readiness is this
// boot's. A rolling restart, not a delete, so a Deployment keeps the pods
// it has until the new ones are Ready; and the wait is for the new pods,
// not for the rollout, whose end waits for the old pods to terminate (the
// activator's grace period is 600 s).
func (i *Installer) RestartKnative(ctx context.Context, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	stamp := time.Now().UTC().Format(time.RFC3339Nano)
	want := map[restartTarget]int{}
	i.releaseStaleLeases(ctx)
	for n, stage := range warmRestarts {
		if n > 0 {
			if err := i.waitRestarted(ctx, warmGate, want, stamp, deadline, timeout); err != nil {
				return err
			}
			// The gateway is refused by a configuration server its
			// Service does not list yet (#3455).
			if err := i.WaitEndpoints(ctx, time.Until(deadline), "kube-system", "knative-serving"); err != nil {
				return err
			}
		}
		var restarted []string
		for _, t := range stage {
			names, err := i.restartTargets(ctx, t, stamp, want)
			if err != nil {
				return err
			}
			restarted = append(restarted, names...)
		}
		i.logf("  restarted %s on the running network\n", strings.Join(restarted, ", "))
	}
	all := make([]restartTarget, 0, len(want))
	for t := range want {
		all = append(all, t)
	}
	slices.SortFunc(all, func(a, b restartTarget) int {
		return strings.Compare(a.namespace+"/"+a.name, b.namespace+"/"+b.name)
	})
	i.logf("  waiting for the restarted pods...\n")
	if err := i.waitRestarted(ctx, all, want, stamp, deadline, timeout); err != nil {
		return err
	}
	if err := i.WaitEndpoints(ctx, time.Until(deadline), "kube-system", "knative-serving", "kourier-system"); err != nil {
		return err
	}
	// The user's own Services, a Cloud Run revision's among them, are left
	// behind the same way. One that cannot be synced is no reason to fail.
	if err := i.WaitEndpoints(ctx, min(userEndpointsWait, time.Until(deadline))); err != nil {
		if ctx.Err() != nil {
			return err
		}
		i.logf("  warning: %v\n", err)
	}
	return nil
}

// promptProbes are the containers on a warm start's critical path whose
// readiness probes ask late or seldom (#2621): CoreDNS and
// net-kourier-controller every 10 s, so the gateway, which waits for both
// (warmGate), started up to 10 s after they were ready; and the gateway
// itself first 10 s after it starts. restartTargets has each ask from its
// start, every 2 s, as it restarts them; the probes themselves (the
// endpoint, its timeout and failure threshold) are unchanged, so up still
// waits until each says it is ready. Measured on an M-series Mac
// (2026-12-06), the gate took 12 s and the gateway 11 s more; with
// prompt probes about 3 s and 10 s less in all.
var promptProbes = map[restartTarget]string{
	{namespace: "kube-system", name: "coredns"}:                    "coredns",
	{namespace: "knative-serving", name: "net-kourier-controller"}: "controller",
	{namespace: "kourier-system", name: "3scale-kourier-gateway"}:  "kourier-gateway",
}

// leaseNamespaces are where Knative Serving's controllers, autoscaler,
// webhook and net-kourier-controller keep their leader election leases.
var leaseNamespaces = []string{"knative-serving", "kourier-system"}

// releaseStaleLeases deletes the leader election leases that a process
// from before the node restarted holds (#2621).
//
// Each of Knative's leases names a process that renewed it before the
// stop, and client-go lets another take a lease only once it has watched
// it go unrenewed for the whole lease duration, Knative's 60 s, counted
// from when it first saw it. So after a warm start Knative's new pods,
// Ready, reconciled nothing for 60 s: a Cloud Run service created at
// once waited that long for its Configuration (measured on an M-series
// Mac, 2026-12-06: the controller's "Successfully acquired lease" 60.0 s
// after its "Attempting to acquire leader lease"). No lease renewed before
// this boot's kube-apiserver started can be held by a live process, since
// a renewal goes through it; both times are the node's clock. Those leases
// go, and the new pods take them at once. Any doubt (no start time, a
// time that does not parse) leaves the leases as they are.
func (i *Installer) releaseStaleLeases(ctx context.Context) {
	out, err := i.kubectl(ctx, "", "-n", "kube-system", "get", "pods", "-l", "component=kube-apiserver",
		"-o", `jsonpath={range .items[*]}{.status.containerStatuses[0].state.running.startedAt}{"\n"}{end}`)
	if err != nil {
		return
	}
	var boot time.Time
	for _, f := range strings.Fields(out) {
		t, err := time.Parse(time.RFC3339, f)
		if err != nil {
			return
		}
		if boot.IsZero() || t.Before(boot) {
			boot = t
		}
	}
	if boot.IsZero() {
		return
	}
	released := 0
	for _, ns := range leaseNamespaces {
		out, err := i.kubectl(ctx, "", "-n", ns, "get", "lease",
			"-o", `jsonpath={range .items[*]}{.metadata.name}|{.spec.renewTime}{"\n"}{end}`)
		if err != nil {
			continue
		}
		for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
			name, renewed, ok := strings.Cut(line, "|")
			if !ok || name == "" {
				continue
			}
			t, err := time.Parse(time.RFC3339Nano, renewed)
			if err != nil || !t.Before(boot) {
				continue
			}
			if _, err := i.kubectl(ctx, "", "-n", ns, "delete", "lease", name, "--ignore-not-found"); err == nil {
				released++
			}
		}
	}
	if released > 0 {
		i.logf("  released %d leader election leases held from before the node restarted\n", released)
	}
}

// restartTargets stamps the pod template of t's Deployments with stamp,
// records in want how many replicas each asks for, and returns their
// namespace/name. A container of promptProbes, where the Deployment has
// it, gets its prompt readiness probe in the same patch.
func (i *Installer) restartTargets(ctx context.Context, t restartTarget, stamp string, want map[restartTarget]int) ([]string, error) {
	annotations := fmt.Sprintf(`"metadata":{"annotations":{%q:%q}}`, RestartedAtAnnotation, stamp)
	out, err := i.kubectl(ctx, "", "-n", t.namespace, "get", "deployment",
		"-o", `jsonpath={range .items[*]}{.metadata.name}={.spec.replicas}={.spec.template.spec.containers[*].name}{"\n"}{end}`)
	if err != nil {
		return nil, fmt.Errorf("%w: list %s's deployments: %w", ErrInstallFailed, t.namespace, err)
	}
	var names []string
	for _, line := range strings.Split(out, "\n") {
		name, rest, ok := strings.Cut(strings.TrimSpace(line), "=")
		if !ok || name == "" || (t.name != "" && name != t.name) {
			continue
		}
		replicas, containers, _ := strings.Cut(rest, "=")
		n, err := strconv.Atoi(replicas)
		if err != nil {
			n = 1
		}
		patch := `{"spec":{"template":{` + annotations + `}}}`
		// A strategic merge patch merges the containers by name: one the
		// Deployment does not have would be added, so only one it has is
		// named.
		if c := promptProbes[restartTarget{namespace: t.namespace, name: name}]; c != "" && slices.Contains(strings.Fields(containers), c) {
			patch = fmt.Sprintf(`{"spec":{"template":{%s,"spec":{"containers":[{"name":%q,"readinessProbe":{"initialDelaySeconds":0,"periodSeconds":2}}]}}}}`, annotations, c)
		}
		if _, err := i.kubectl(ctx, "", "-n", t.namespace, "patch", "deployment", name,
			"--type", "strategic", "-p", patch); err != nil {
			return nil, fmt.Errorf("%w: restart %s/%s: %w", ErrInstallFailed, t.namespace, name, err)
		}
		want[restartTarget{namespace: t.namespace, name: name}] = n
		names = append(names, t.namespace+"/"+name)
	}
	return names, nil
}

// waitRestarted waits until each of targets, a Deployment restartTargets
// stamped, has the Ready pods want says. A target it did not find is
// not waited for.
func (i *Installer) waitRestarted(ctx context.Context, targets []restartTarget, want map[restartTarget]int,
	stamp string, deadline time.Time, timeout time.Duration) error {
	for _, t := range targets {
		n, ok := want[t]
		if !ok {
			continue
		}
		for {
			ready, err := i.restartedReady(ctx, t, stamp)
			if err == nil && ready >= n {
				break
			}
			if time.Now().After(deadline) {
				if err == nil {
					err = fmt.Errorf("%d of %d new pods Ready", ready, n)
				}
				i.diagnose(ctx, t.namespace, t.name, stamp)
				return fmt.Errorf("%w: %s/%s did not become ready within %s: %w", ErrInstallFailed, t.namespace, t.name, timeout, err)
			}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(knativeRestartEvery):
			}
		}
	}
	return nil
}

// restartedReady counts the pods of Deployment t from the template
// restartTargets stamped that are Ready and not being deleted. A
// Deployment's pods are named after it.
func (i *Installer) restartedReady(ctx context.Context, t restartTarget, stamp string) (int, error) {
	out, err := i.kubectl(ctx, "", "-n", t.namespace, "get", "pods", "-o",
		`jsonpath={range .items[*]}{.metadata.name}|{.metadata.annotations.cloudburrow\.dev/restarted-at}|`+
			`{.status.conditions[?(@.type=="Ready")].status}|{.metadata.deletionTimestamp}{"\n"}{end}`)
	if err != nil {
		return 0, err
	}
	n := 0
	for _, line := range strings.Split(out, "\n") {
		parts := append(strings.Split(strings.TrimSpace(line), "|"), "")
		rest, ok := strings.CutPrefix(parts[0], t.name+"-")
		// <deployment>-<template hash>-<suffix>: not another
		// Deployment's whose name extends this one's.
		if ok && strings.Count(rest, "-") == 1 && len(parts) == 5 &&
			parts[1] == stamp && parts[2] == "True" && parts[3] == "" {
			n++
		}
	}
	return n, nil
}

// RevisionProgressDeadline is how long a new Cloud Run revision has to become
// ready before it is reported failed.
//
// Knative's default is 600s, and a container that exits at startup is not
// declared failed until then: the compat suite measured a startup failure
// reported after 10m2s, with the container's own output already in hand
// (#568). Cloud Run gives a container 240s by default (its startup probe:
// timeoutSeconds 240, periodSeconds 240, failureThreshold 1), and this is
// that number, so a broken deployment is reported here no later than there.
const RevisionProgressDeadline = "240s"

// ConfigureDeployment sets the revision progress deadline in Knative's
// config-deployment, and the features in config-features (KnativeFeatures).
//
// It runs on a fresh install and on every `up` against a cluster that
// already has Knative, so a cluster created before the setting existed gets
// it too; a merge patch of one key is idempotent. Knative validates the
// ConfigMap through a webhook, so the caller waits for Knative first.
func (i *Installer) ConfigureDeployment(ctx context.Context) error {
	patch := fmt.Sprintf(`{"data":{"progress-deadline":%q}}`, RevisionProgressDeadline)
	if err := i.patchValidated(ctx, "patch", "configmap/config-deployment",
		"-n", "knative-serving", "--type", "merge", "-p", patch); err != nil {
		return fmt.Errorf("%w: set the revision progress deadline: %w", ErrInstallFailed, err)
	}
	if err := i.patchValidated(ctx, "patch", "configmap/config-features",
		"-n", "knative-serving", "--type", "merge", "-p", KnativeFeatures); err != nil {
		return fmt.Errorf("%w: enable the Knative features Cloud Run's volumes need: %w", ErrInstallFailed, err)
	}
	return nil
}

// KnativeFeatures are the config-features flags Cloud Run's volumes need.
// NFS (#1448): Knative refuses an inline nfs volume, so a service's NFS
// volume is a PersistentVolume of the NFS export and a claim bound to it,
// which a revision may mount, and write when the volume is not read-only.
// Cloud Storage FUSE (#1474): the bucket is mounted on the node by a gcsfuse
// pod, and a revision mounts that host directory with HostToContainer
// propagation, so it sees the FUSE mount made under it.
const KnativeFeatures = `{"data":{"kubernetes.podspec-persistent-volume-claim":"enabled",` +
	`"kubernetes.podspec-persistent-volume-write":"enabled",` +
	`"kubernetes.podspec-volumes-hostpath":"enabled",` +
	`"kubernetes.podspec-volumes-mount-propagation":"enabled"}}`

// webhookRetry bounds how long a patch of a ConfigMap Knative validates is
// retried while its webhook refuses calls, and webhookRetryEvery spaces the
// attempts. The Deployments being Available is not enough: after stop and
// up, the webhook still answered "failed calling webhook" to the
// progress-deadline patch that followed WaitKnative, in the run shard's
// second up (#765).
var (
	webhookRetry      = 2 * time.Minute
	webhookRetryEvery = 500 * time.Millisecond
)

// patchValidated runs a kubectl patch of a ConfigMap in knative-serving,
// which Knative's webhook validates, and retries it while the webhook is not
// yet answering. Any other error is returned at once.
func (i *Installer) patchValidated(ctx context.Context, args ...string) error {
	deadline := time.Now().Add(webhookRetry)
	for {
		_, err := i.kubectl(ctx, "", args...)
		if err == nil || !strings.Contains(err.Error(), "failed calling webhook") || time.Now().After(deadline) {
			return err
		}
		i.logf("  knative's webhook is not answering yet; retrying %s\n", args[1])
		select {
		case <-ctx.Done():
			return err
		case <-time.After(webhookRetryEvery):
		}
	}
}

// KnativeInstalled reports whether Knative Serving is already present, so
// installation is idempotent.
func (i *Installer) KnativeInstalled(ctx context.Context) bool {
	_, err := i.kubectl(ctx, "", "get", "namespace", "knative-serving")
	return err == nil
}

func shortURL(u string) string {
	if i := strings.LastIndex(u, "/"); i >= 0 {
		return u[i+1:]
	}
	return u
}

func truncate(s string, n int) string {
	s = strings.TrimSpace(s)
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}

// Installer exposes its kubectl for callers that need a raw operation.
func (i *Installer) Kubectl(ctx context.Context, args ...string) (string, error) {
	return i.kubectl(ctx, "", args...)
}

// KubectlStream starts kubectl and returns its stdout as kubectl writes
// it, and wait, which reaps kubectl once the stream is done with: a watch
// (k8s.Runner.Stream). kubectl ends when ctx does.
func (i *Installer) KubectlStream(ctx context.Context, args ...string) (io.ReadCloser, func() error, error) {
	inv := i.Kube
	if inv == nil {
		inv = k8s.Subprocess{}
	}
	return k8s.NewWith(inv, i.Kubeconfig, "", "").Stream(ctx, args...)
}

// KubectlHeld runs kubectl with stdin written to it and held open until
// kubectl exits (k8s.Runner.DoHeld): a file copied into a pod with exec,
// whose command reads exactly len(stdin) bytes and so ends without the end
// of stdin (#3124), and keeps its stdout open while it reads (#3237).
func (i *Installer) KubectlHeld(ctx context.Context, stdin []byte, args ...string) (string, error) {
	inv := i.Kube
	if inv == nil {
		inv = k8s.Subprocess{}
	}
	return k8s.NewWith(inv, i.Kubeconfig, "", "").DoHeld(ctx, stdin, args...)
}

// InvokeAuthzPath is the path prefix Kourier's external authorization asks
// the host at (#1879): the request's own path follows it.
const InvokeAuthzPath = "/cloudburrow/v1/run-invoke"

// ConfigureInvokeAuthz points Kourier's external authorization at addr
// (host:port), so every request the gateway routes to a Cloud Run service
// is first checked by the host's evaluator for run.routes.invoke
// (net-kourier's KOURIER_EXTAUTHZ_* settings, HTTP protocol, failing
// closed); "" removes it. An unchanged setting changes nothing.
func (i *Installer) ConfigureInvokeAuthz(ctx context.Context, addr string) error {
	args := []string{"-n", "knative-serving", "set", "env", "deployment/net-kourier-controller"}
	if addr == "" {
		args = append(args, "KOURIER_EXTAUTHZ_HOST-", "KOURIER_EXTAUTHZ_PROTOCOL-", "KOURIER_EXTAUTHZ_PATHPREFIX-",
			"KOURIER_EXTAUTHZ_FAILUREMODEALLOW-", "KOURIER_EXTAUTHZ_TIMEOUT-")
	} else {
		args = append(args, "KOURIER_EXTAUTHZ_HOST="+addr, "KOURIER_EXTAUTHZ_PROTOCOL=http",
			"KOURIER_EXTAUTHZ_PATHPREFIX="+InvokeAuthzPath, "KOURIER_EXTAUTHZ_FAILUREMODEALLOW=false",
			"KOURIER_EXTAUTHZ_TIMEOUT=5000")
	}
	out, err := i.kubectl(ctx, "", args...)
	if err != nil {
		return fmt.Errorf("%w: configure Cloud Run invoke authorization: %w", ErrInstallFailed, err)
	}
	if strings.Contains(out, "updated") {
		i.logf("  Cloud Run invoke authorization %s\n", map[bool]string{true: "off", false: "on"}[addr == ""])
		if _, err := i.kubectl(ctx, "", "-n", "knative-serving", "rollout", "status", "deployment/net-kourier-controller", "--timeout=180s"); err != nil {
			return fmt.Errorf("%w: net-kourier-controller after the authorization change: %w", ErrInstallFailed, err)
		}
	}
	return nil
}
