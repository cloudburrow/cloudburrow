package main

import (
	"context"
	"fmt"
	"io"
	"net"
	"path/filepath"
	"strconv"
	"sync/atomic"
	"time"

	runadapter "github.com/cloudburrow/cloudburrow/internal/adapter/run"
	"github.com/cloudburrow/cloudburrow/internal/cluster"
	"github.com/cloudburrow/cloudburrow/internal/config"
	"github.com/cloudburrow/cloudburrow/internal/egress"
	"github.com/cloudburrow/cloudburrow/internal/googlerelay"
	"github.com/cloudburrow/cloudburrow/internal/k8s"
	gkeapi "github.com/cloudburrow/cloudburrow/internal/service/gke"
	"github.com/cloudburrow/cloudburrow/internal/workloadca"
)

// googleAPIsRelayService is the shared Google API relay's published name
// (#2689): a Service of its own, cloudburrow-host-googleapis, at HTTPS's
// port, which the cluster's DNS answers every *.googleapis.com name with
// (cluster.GoogleAPIsRule).
const googleAPIsRelayService = "googleapis"

// googleAPIsRelayTarget is the name the cluster's DNS answers every
// *.googleapis.com name with: the relay's Service.
func googleAPIsRelayTarget(cfg config.Config) string {
	return dedicatedServiceName(googleAPIsRelayService) + "." + cfg.Cluster.Namespace + ".svc.cluster.local"
}

// googleAPIsRelayDir keeps the relay's CA from one `up` to the next.
func googleAPIsRelayDir(cfg config.Config) string {
	return filepath.Join(cfg.InstanceDir(), "googleapis-relay")
}

// googleAPIsRelay runs the shared relay (internal/googlerelay) on a port
// of the instance's range, handing each API the instance serves to its
// port (internal/egress's map, the one the outbound dispatchers use) and
// refusing the rest.
type googleAPIsRelay struct {
	cfg   config.Config
	out   io.Writer
	relay *googlerelay.Relay
	// caApplied is set once the CA's ConfigMap (internal/workloadca) is in
	// every namespace the instance's workloads run in (googleAPIsCA).
	caApplied atomic.Bool
}

// TrustEnv is the environment that makes a workload trust the relay's CA
// beside its own roots (workloadca.Env), once the CA's ConfigMap is in
// place; nil before, so no workload names a file it cannot mount.
func (g *googleAPIsRelay) TrustEnv() map[string]string {
	if g == nil || !g.caApplied.Load() {
		return nil
	}
	return workloadca.Env(workloadca.MountPath)
}

// TrustsCA reports whether the CA's ConfigMap is in place.
func (g *googleAPIsRelay) TrustsCA() bool { return g != nil && g.caApplied.Load() }

// caPEM is the relay's CA, nil before Start.
func (g *googleAPIsRelay) caPEM() []byte {
	if g == nil || g.relay == nil {
		return nil
	}
	return g.relay.CAPEM()
}

// googleAPIsCANamespaces are where the instance's own workloads run: Cloud
// Run's and Cloud Functions' (runadapter.WorkloadNamespace), and the
// instance's (Compute Engine VMs and the console terminal).
func googleAPIsCANamespaces(cfg config.Config) []string {
	if cfg.Cluster.Namespace == runadapter.WorkloadNamespace {
		return []string{runadapter.WorkloadNamespace}
	}
	return []string{runadapter.WorkloadNamespace, cfg.Cluster.Namespace}
}

// googleAPIsCA applies the relay's CA (#2689, internal/workloadca) to the
// workloads' namespaces, then lets TrustEnv name it. It retries until the
// cluster takes it: the relay persists its CA, so one apply per up does.
type googleAPIsCA struct {
	relay *googleAPIsRelay
	cfg   config.Config
	out   io.Writer
	// apply applies a manifest in a namespace; nil uses kubectl.
	apply func(ctx context.Context, namespace, manifest string) error
}

func (w *googleAPIsCA) Name() string { return "googleapis-ca" }

func (w *googleAPIsCA) Run(ctx context.Context) error {
	apply := w.apply
	if apply == nil {
		apply = func(ctx context.Context, ns, manifest string) error {
			// Server-side: a client-side apply copies the whole ConfigMap,
			// the public roots and the trust store, into its
			// last-applied-configuration annotation, past the 256 KiB
			// limit on annotations.
			return k8s.New(w.cfg.KubeconfigPath(), "", ns).Apply(ctx, manifest,
				k8s.ApplyOptions{ServerSide: true, ForceConflicts: true, FieldManager: "cloudburrow"})
		}
	}
	warned := false
	for {
		if err := w.once(ctx, apply); err == nil {
			break
		} else if !warned {
			warned = true
			fmt.Fprintf(w.out, "  warning: workloads do not trust the Google API relay's CA yet (retrying): %v\n", err)
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(5 * time.Second):
		}
	}
	<-ctx.Done()
	return nil
}

func (w *googleAPIsCA) once(ctx context.Context, apply func(context.Context, string, string) error) error {
	ca := w.relay.caPEM()
	if len(ca) == 0 {
		return fmt.Errorf("the relay has no CA yet")
	}
	for _, ns := range googleAPIsCANamespaces(w.cfg) {
		manifest, err := workloadca.ConfigMap(ns, ca)
		if err != nil {
			return err
		}
		actx, cancel := context.WithTimeout(ctx, 60*time.Second)
		err = apply(actx, ns, manifest)
		cancel()
		if err != nil {
			return fmt.Errorf("namespace %s: %w", ns, err)
		}
	}
	w.relay.caApplied.Store(true)
	return nil
}

func (g *googleAPIsRelay) Name() string { return "googleapis-relay" }

func (g *googleAPIsRelay) Start(context.Context) error {
	served := func(api string) string {
		if f := egress.Local(); f != nil {
			return f(api)
		}
		return ""
	}
	r, err := googlerelay.Serve(net.JoinHostPort(g.cfg.BindAddress, "0"), googleAPIsRelayDir(g.cfg), served,
		func(format string, args ...any) { fmt.Fprintf(g.out, "  "+format+"\n", args...) })
	if err != nil {
		return fmt.Errorf("the shared Google API relay: %w", err)
	}
	g.relay = r
	return nil
}

// Addr is the relay's bound address, "" before Start.
func (g *googleAPIsRelay) Addr() string {
	if g == nil {
		return ""
	}
	return g.relay.Addr()
}

func (g *googleAPIsRelay) Stop(context.Context) error {
	if g == nil || g.relay == nil {
		return nil
	}
	err := g.relay.Close()
	g.relay = nil
	return err
}

// gkeGoogleAPIs gives each running Kubernetes Engine cluster's pods the
// shared relay (#2689), as the instance's pods have it: a Service of the
// cluster's own (cluster.GKEGoogleAPIsManifest) to the relay as the
// cluster's nodes reach this machine, and the cluster's CoreDNS and node
// DNS server answering every googleapis.com name with its cluster IP. A
// cluster is set again when the relay's address changes (each up binds a
// new port).
type gkeGoogleAPIs struct {
	gke   *gkeService
	host  *clusterHost
	relay *googleAPIsRelay
	out   io.Writer
	// applied is the relay's address last given to each kind cluster.
	applied map[string]string
	// ca is what each kind cluster's pods have of the relay's CA
	// (cluster.GKE.SetGoogleAPIsCA): its ConfigMap in each namespace, and
	// the admission policy that mounts it.
	ca map[string]*cluster.GoogleAPIsCA
	// metadata is, for each kind cluster, the metadata server's address
	// its nodes were given and the nodes that serve it.
	metadata map[string]*gkeMetadata
	// relayToken is the path of a kind cluster's node relay token
	// (metadataRelayTokenFile, #3388).
	relayToken func(cluster string) (string, error)
}

// gkeMetadata is a cluster's nodes serving the metadata server at dest.
type gkeMetadata struct {
	dest  string
	nodes map[string]bool
}

func (w *gkeGoogleAPIs) Name() string { return "gke-googleapis" }

func (w *gkeGoogleAPIs) Run(ctx context.Context) error {
	w.applied = map[string]string{}
	w.ca = map[string]*cluster.GoogleAPIsCA{}
	w.metadata = map[string]*gkeMetadata{}
	t := time.NewTicker(5 * time.Second)
	defer t.Stop()
	for {
		w.reconcile(ctx)
		select {
		case <-ctx.Done():
			return nil
		case <-t.C:
		}
	}
}

func (w *gkeGoogleAPIs) reconcile(ctx context.Context) {
	api := w.gke.API()
	if api == nil || w.gke.kind == nil {
		return
	}
	addr := w.host.HostAddr(googleAPIsRelayService)
	host, p, err := net.SplitHostPort(addr)
	if err != nil {
		return
	}
	port, _ := strconv.Atoi(p)
	// The metadata server, as the clusters' nodes reach this machine: a
	// GKE node serves it to its pods at 169.254.169.254, and the cluster's
	// DNS names it there (#2641's, for the instance's own nodes), so a
	// pod's official client finds its credentials as on Google Cloud.
	meta := w.host.HostAddr("metadata")
	if meta == "" {
		return
	}
	for _, cl := range api.DNSClusters() {
		if !cl.Running {
			continue
		}
		m := w.metadata[cl.Kind]
		if m == nil || m.dest != meta {
			m = &gkeMetadata{dest: meta, nodes: map[string]bool{}}
			w.metadata[cl.Kind] = m
		}
		var tokenFile string
		err := fmt.Errorf("no node relay token")
		if w.relayToken != nil {
			tokenFile, err = w.relayToken(cl.Kind)
		}
		if err == nil {
			mctx, mcancel := context.WithTimeout(ctx, 60*time.Second)
			err = w.gke.kind.ServeMetadata(mctx, cl.Kind, meta, tokenFile, m.nodes)
			mcancel()
		}
		if err != nil {
			fmt.Fprintf(w.out, "  warning: %s's pods cannot reach the metadata server yet: %v\n", cl.Name, err)
			continue
		}
		if w.applied[cl.Kind] == addr {
			continue
		}
		cctx, cancel := context.WithTimeout(ctx, 60*time.Second)
		ip, err := w.gke.kind.SetGoogleAPIs(cctx, cl.Kind, host, port)
		cancel()
		if err != nil {
			fmt.Fprintf(w.out, "  warning: %s's pods cannot reach the Google API relay yet: %v\n", cl.Name, err)
			continue
		}
		w.applied[cl.Kind] = addr
		fmt.Fprintf(w.out, "  %s's pods reach the Google API relay at %s (%s) and the metadata server at %s (%s)\n", cl.Name, ip, addr, cluster.MetadataIP, meta)
	}
	w.reconcileCA(ctx, api.DNSClusters())
}

// reconcileCA gives each running cluster's pods the trust of the relay's
// CA (#2689): its ConfigMap in every namespace as it appears, and on a
// 1.36 cluster the admission policy that mounts it into each new pod. A
// 1.35 cluster has no MutatingAdmissionPolicy v1, so its pods trust the CA
// only by mounting the ConfigMap themselves; that is said once.
func (w *gkeGoogleAPIs) reconcileCA(ctx context.Context, clusters []gkeapi.DNSCluster) {
	ca := w.relay.caPEM()
	if len(ca) == 0 {
		return
	}
	for _, cl := range clusters {
		if !cl.Running || w.applied[cl.Kind] == "" {
			continue
		}
		st := w.ca[cl.Kind]
		if st == nil {
			st = &cluster.GoogleAPIsCA{}
			w.ca[cl.Kind] = st
		}
		had, hadNo := st.Policy, st.NoPolicy
		cctx, cancel := context.WithTimeout(ctx, 60*time.Second)
		err := w.gke.kind.SetGoogleAPIsCA(cctx, cl.Kind, ca, st)
		cancel()
		switch {
		case err != nil:
			fmt.Fprintf(w.out, "  warning: %s's pods do not trust the Google API relay's CA yet: %v\n", cl.Name, err)
		case st.Policy && !had:
			fmt.Fprintf(w.out, "  %s's pods trust the Google API relay's CA\n", cl.Name)
		case st.NoPolicy && !hadNo:
			fmt.Fprintf(w.out, "  %s's Kubernetes version has no MutatingAdmissionPolicy v1: its pods trust the Google API relay's CA only by mounting ConfigMap %s themselves\n", cl.Name, workloadca.ConfigMapName)
		}
	}
}
