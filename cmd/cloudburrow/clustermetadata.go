package main

import (
	"context"
	"fmt"
	"io"
	"net"
	"runtime"
	"strconv"
	"strings"
	"sync"

	"github.com/cloudburrow/cloudburrow/internal/cluster"
	"github.com/cloudburrow/cloudburrow/internal/config"
	"github.com/cloudburrow/cloudburrow/internal/hostrelay"
	"github.com/cloudburrow/cloudburrow/internal/images"
	"github.com/cloudburrow/cloudburrow/internal/portrange"
)

// clusterMetadata gives every pod of the instance's cluster the metadata
// server where a GKE pod finds it (#2641): metadata.google.internal
// resolves to 169.254.169.254 in the cluster's DNS, and 169.254.169.254:80
// on each node is a relay to this machine's metadata server, which tells
// the server which pod asks, so a pod is answered as its own account and
// never as the instance's (#3388). A client that never reads
// GCE_METADATA_HOST, and so asks Google's name or address (gcloud, which
// Pub/Sub's and the other emulators run, checks for Compute Engine that
// way as it starts; gcsfuse, which Cloud Run's Cloud Storage volumes mount
// with, dials 169.254.169.254), is answered here instead of reaching for
// Google's.
//
// It starts once the cluster exists and before anything is installed in
// it, so the first pod already has both. It runs on every up: a node's
// address and nat chain are gone after the node restarts. Until it has
// run again, the node's own unit (cluster.MetadataNodeScript's hold,
// #2687), started before containerd and the kubelet, keeps the address on
// the node and refuses it there, so a pod the restarted node starts never
// reaches Google's.
type clusterMetadata struct {
	cfg config.Config
	// docker runs the docker and kubectl CLIs; meta is the metadata
	// server's bound address on this machine.
	docker dockerRunner
	meta   func() string
	out    io.Writer
	// host discovers how pods reach this machine (clusterHost.discover).
	host *clusterHost
	// relayToken is the path of a kind cluster's node relay token
	// (metadataRelayTokenFile, #3388).
	relayToken func(cluster string) (string, error)

	mu    sync.Mutex
	relay *hostrelay.Relay
}

func newClusterMetadata(cfg config.Config, out io.Writer, meta func() string, relayToken func(cluster string) (string, error)) *clusterMetadata {
	r := images.ExecRunner{}
	return &clusterMetadata{cfg: cfg, docker: r, meta: meta, out: out, relayToken: relayToken,
		host: &clusterHost{cfg: cfg, docker: r, out: out, listen: portrange.Listen, goos: runtime.GOOS}}
}

func (m *clusterMetadata) Name() string { return "cluster-metadata" }

// Start never fails up: a cluster whose pods cannot reach the metadata
// server this way (a rootless engine whose kind gateway is not an address
// of this machine, clusterHost.gatewayBindable) runs as before, with a
// warning, its pods finding the metadata server through GCE_METADATA_HOST.
// The CI workflows' egress check steps fail a job whose up.log has the
// warning: keep its wording in step with them.
func (m *clusterMetadata) Start(ctx context.Context) error {
	if err := m.start(ctx); err != nil {
		fmt.Fprintf(m.out, "  warning: pods will not reach the metadata server at metadata.google.internal or %s: %v\n", cluster.MetadataIP, err)
	}
	return nil
}

func (m *clusterMetadata) start(ctx context.Context) error {
	target := m.meta()
	if target == "" {
		return nil
	}
	_, port, err := net.SplitHostPort(target)
	if err != nil {
		return fmt.Errorf("the metadata server's address %q: %w", target, err)
	}
	address, relay, err := m.host.discover(ctx)
	if err != nil {
		return err
	}
	dest := net.JoinHostPort(address, port)
	if relay {
		// Docker Engine: the node reaches this machine only at the kind
		// network's gateway, where a relay of its own listens (a port of
		// the instance's range; cloudburrow-host's relays are separate).
		r := &hostrelay.Relay{Listen: net.JoinHostPort(address, "0"), Target: target}
		if err := r.Start(ctx); err != nil {
			return fmt.Errorf("publish the metadata server to the cluster's nodes: %w", err)
		}
		m.mu.Lock()
		m.relay = r
		m.mu.Unlock()
		dest = r.Addr()
		if _, p, err := net.SplitHostPort(dest); err == nil {
			dest = net.JoinHostPort(address, p)
		}
	}
	nodes, err := m.docker.Run(ctx, "kind", "get", "nodes", "--name", m.cfg.ClusterName())
	if err != nil {
		return fmt.Errorf("list the cluster's nodes: %w", err)
	}
	if m.relayToken == nil {
		return fmt.Errorf("no node relay token for the cluster's nodes")
	}
	tokenFile, err := m.relayToken(m.cfg.ClusterName())
	if err != nil {
		return fmt.Errorf("the nodes' relay token: %w", err)
	}
	// The relay also listens on the metadata server's port, where the
	// pods of an earlier release's workloads dial it (#3388).
	legacyPort, err := strconv.Atoi(port)
	if err != nil {
		return fmt.Errorf("the metadata server's port %q: %w", port, err)
	}
	for _, n := range strings.Fields(nodes) {
		if err := cluster.ServeMetadataOnNode(ctx, m.docker, n, dest, tokenFile, legacyPort); err != nil {
			return fmt.Errorf("serve the metadata server at %s on node %s: %w", cluster.MetadataIP, n, err)
		}
	}
	if found, err := migrateLegacyAccountHosts(ctx, m.docker, m.cfg.KubeconfigPath()); err != nil {
		fmt.Fprintf(m.out, "  warning: the workloads of an earlier release may not reach their account at the metadata server: %v\n", err)
	} else if found > 0 {
		fmt.Fprintf(m.out, "  %d workload account host(s) of an earlier release now reach the metadata server through their node (#3388)\n", found)
	}
	if _, err := cluster.SetGoogleDNS(ctx, m.docker, m.cfg.KubeconfigPath(), googleAPIsRelayTarget(m.cfg)); err != nil {
		return err
	}
	fmt.Fprintf(m.out, "  pods reach the metadata server at metadata.google.internal and %s (%s)\n", cluster.MetadataIP, dest)
	return nil
}

func (m *clusterMetadata) Stop(context.Context) error {
	m.mu.Lock()
	r := m.relay
	m.relay = nil
	m.mu.Unlock()
	if r != nil {
		return r.Close()
	}
	return nil
}
