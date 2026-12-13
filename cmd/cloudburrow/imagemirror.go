package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	runadapter "github.com/cloudburrow/cloudburrow/internal/adapter/run"
	"github.com/cloudburrow/cloudburrow/internal/cluster"
	"github.com/cloudburrow/cloudburrow/internal/config"
	"github.com/cloudburrow/cloudburrow/internal/hostguard"
	"github.com/cloudburrow/cloudburrow/internal/hostrelay"
	"github.com/cloudburrow/cloudburrow/internal/portrange"
	"github.com/cloudburrow/cloudburrow/internal/prefetch"
)

// imageMirror is the registry mirror every kind node of the instance pulls
// through (#2754): the instance's cluster's nodes and each Kubernetes
// Engine cluster's, those made later included. Each node's containerd
// sends its pulls from Docker Hub, registry.k8s.io, ghcr.io, gcr.io,
// quay.io, mcr.microsoft.com (prefetch.MirroredRegistries) and, when the
// instance serves no Artifact Registry, {location}-docker.pkg.dev, to it,
// and it answers from the offline cache `cloudburrow prefetch` filled
// (prefetch.Mirror: the archives `up` imports, read in place, for the
// Docker's platform, #2641), so an image a resource asks for later (a
// Cloud SQL version's server, a Memorystore release, a Kafka broker, a
// Kubernetes Engine node's kube-proxy of the other version) comes from
// the machine.
//
// With `up --offline` or --local-image-pulls (a harness's egress block)
// the mirror is the nodes' only registry: a pull it cannot answer fails
// at once, logged UNPREFETCHED, and no node asks a registry outside the
// machine. Otherwise a miss goes on to the registry, as before.
type imageMirror struct {
	cfg       config.Config
	cache     prefetch.Cache
	localOnly bool
	out       io.Writer

	mu sync.Mutex
	// artifactRegistry is the instance's registry's address the nodes
	// reach, "" while it serves none; nil: none.
	artifactRegistry func() string

	srv   *http.Server
	relay *hostrelay.Relay
	addr  string
}

func (m *imageMirror) Name() string { return "image-mirror" }

// portFile keeps the mirror's port across restarts, so a stopped node's
// hosts.toml still names it when the node starts again.
func (m *imageMirror) portFile() string {
	return filepath.Join(m.cfg.InstanceDir(), "image-mirror-port")
}

func (m *imageMirror) Start(ctx context.Context) error {
	prev := 0
	if b, err := os.ReadFile(m.portFile()); err == nil {
		prev, _ = strconv.Atoi(strings.TrimSpace(string(b)))
	}
	ln, err := portrange.ListenKept("127.0.0.1", prev)
	if err != nil {
		return fmt.Errorf("image mirror: %w", err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = os.WriteFile(m.portFile(), []byte(strconv.Itoa(port)+"\n"), 0o644)
	mirror := &prefetch.Mirror{Cache: m.cache, LocalOnly: m.localOnly, Out: m.out}
	// Behind the Host and Origin checks like every listener (ADR-0004):
	// containerd names the address it dials, an IP, which passes.
	srv := &http.Server{Handler: hostguard.Wrap(mirror), ReadHeaderTimeout: 10 * time.Second}
	go func() { _ = srv.Serve(ln) }()
	// The address the nodes reach this machine at, as the cluster host
	// finds it: Docker Desktop's host.docker.internal, or the kind
	// network's gateway, where a relay listens.
	h := newClusterHost(m.cfg, m.out, nil)
	address, relay, err := h.discover(ctx)
	if err != nil {
		_ = srv.Close()
		return fmt.Errorf("image mirror: %w", err)
	}
	var r *hostrelay.Relay
	at := net.JoinHostPort(address, strconv.Itoa(port))
	if relay {
		// At the mirror's port, or one of the range's where that port of
		// the gateway is another socket's (gatewayRelay).
		if r, at, err = gatewayRelay(ctx, address, ln.Addr().String()); err != nil {
			_ = srv.Close()
			return fmt.Errorf("image mirror: publish it to the nodes: %w", err)
		}
	}
	m.mu.Lock()
	m.srv, m.relay, m.addr = srv, r, at
	m.mu.Unlock()
	cluster.SetRegistryHosts(m.hosts)
	nodes, err := instanceNodes(ctx, h.docker, m.cfg.ClusterName())
	if err != nil {
		return fmt.Errorf("image mirror: %w", err)
	}
	hosts := m.hosts()
	for _, n := range nodes {
		if err := cluster.WriteRegistryHosts(ctx, h.docker, n, hosts); err != nil {
			return fmt.Errorf("image mirror: %w", err)
		}
	}
	mode := "first, then the registry itself"
	if m.localOnly {
		mode = "only: a pull it cannot answer fails, logged UNPREFETCHED"
	}
	fmt.Fprintf(m.out, "  image mirror: http://%s, the nodes' registry for %s (%d tagged images cached) %s\n",
		m.addr, strings.Join(prefetch.MirroredRegistries, ", "), len(mirror.Held()), mode)
	return nil
}

func (m *imageMirror) Stop(context.Context) error {
	m.mu.Lock()
	srv, r := m.srv, m.relay
	m.srv, m.relay = nil, nil
	m.mu.Unlock()
	var errs []error
	if r != nil {
		errs = append(errs, r.Close())
	}
	if srv != nil {
		errs = append(errs, srv.Close())
	}
	return errors.Join(errs...)
}

// hosts are the hosts.toml files a node gets, by registry: the mirror's
// for every mirrored registry, and for each Artifact Registry location
// the instance's registry's, or the mirror's while it serves none.
func (m *imageMirror) hosts() map[string]string {
	m.mu.Lock()
	addr, arFn := m.addr, m.artifactRegistry
	m.mu.Unlock()
	if addr == "" {
		return nil
	}
	ar := ""
	if arFn != nil {
		ar = arFn()
	}
	return mirrorHosts(addr, m.localOnly, ar)
}

// setArtifactRegistry sets where the nodes reach the instance's
// registry.
func (m *imageMirror) setArtifactRegistry(fn func() string) {
	m.mu.Lock()
	m.artifactRegistry = fn
	m.mu.Unlock()
}

// mirrorHosts is imageMirror.hosts for a mirror at addr and an Artifact
// Registry at ar ("" for none).
func mirrorHosts(addr string, localOnly bool, ar string) map[string]string {
	out := map[string]string{}
	for _, reg := range prefetch.MirroredRegistries {
		out[reg] = prefetch.MirrorHostsTOML(addr, localOnly)
	}
	for _, l := range runadapter.ArtifactRegistryLocations {
		if ar != "" {
			out[l+"-docker.pkg.dev"] = registryMirrorHosts(ar)
		} else {
			out[l+"-docker.pkg.dev"] = prefetch.MirrorHostsTOML(addr, localOnly)
		}
	}
	return out
}

// kindClusterLabel is the label kind gives its node containers.
const kindClusterLabel = "io.x-k8s.kind.cluster"

// instanceNodes are the running node containers of the instance's kind
// cluster and of its Kubernetes Engine clusters (cloudburrow-NAME-gke-*).
func instanceNodes(ctx context.Context, r dockerRunner, clusterName string) ([]string, error) {
	out, err := r.Run(ctx, "docker", "ps", "--filter", "label="+kindClusterLabel,
		"--format", `{{.Names}} {{.Label "`+kindClusterLabel+`"}}`)
	if err != nil {
		return nil, fmt.Errorf("list the instance's nodes: %w", err)
	}
	var nodes []string
	for _, l := range strings.Split(out, "\n") {
		name, kind, ok := strings.Cut(strings.TrimSpace(l), " ")
		if ok && (kind == clusterName || strings.HasPrefix(kind, clusterName+"-gke-")) {
			nodes = append(nodes, name)
		}
	}
	return nodes, nil
}

// artifactRegistryAddr is the instance's registry's address the nodes
// reach (the Run port, #1383), or "" while it serves none.
func (h *clusterHost) artifactRegistryAddr() string { return h.HostAddr("run") }
