package main

import (
	"context"
	"fmt"
	"io"
	"net"
	"path/filepath"
	"strconv"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/config"
	"github.com/cloudburrow/cloudburrow/internal/egress"
	"github.com/cloudburrow/cloudburrow/internal/googlerelay"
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
	gke  *gkeService
	host *clusterHost
	out  io.Writer
	// applied is the relay's address last given to each kind cluster.
	applied map[string]string
}

func (w *gkeGoogleAPIs) Name() string { return "gke-googleapis" }

func (w *gkeGoogleAPIs) Run(ctx context.Context) error {
	w.applied = map[string]string{}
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
	for _, cl := range api.DNSClusters() {
		if !cl.Running || w.applied[cl.Kind] == addr {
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
		fmt.Fprintf(w.out, "  %s's pods reach the Google API relay at %s (%s)\n", cl.Name, ip, addr)
	}
}
