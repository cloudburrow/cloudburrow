package main

import (
	"context"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/cluster"
	"github.com/cloudburrow/cloudburrow/internal/config"
	"github.com/cloudburrow/cloudburrow/internal/resource"
	"github.com/cloudburrow/cloudburrow/internal/service/compute"
	"github.com/cloudburrow/cloudburrow/internal/service/dns"
	"github.com/cloudburrow/cloudburrow/internal/service/gke"
	"github.com/cloudburrow/cloudburrow/internal/service/servicedirectory"
)

// cloudDNS is Cloud DNS (dns.googleapis.com, #2350), served with Compute
// Engine: its API on the Compute port under /dns/v1/, beside the other
// networking APIs, and its DNS server on endpoints.cloudDNS. Its private
// zones reach the VMs and Kubernetes Engine pods of the networks and
// clusters they are bound to through each cluster's own CoreDNS, which a
// loop here gives a server block per zone, forwarding to that server.
type cloudDNS struct {
	cfg      config.Config
	api      *dns.Server
	resolver *dns.Resolver
	compute  *compute.Server
	// gke is the Kubernetes Engine API, nil (or nil from it) without it.
	gke func() *gke.Server
	// reach is where a pod reaches a loopback listener of this machine
	// (clusterHost.Reach), "" before the cluster host has started.
	reach func(loopback string) string
	// gkeClusters sets a Kubernetes Engine cluster's CoreDNS.
	gkeClusters *cluster.GKE
	logw        io.Writer

	kick chan struct{}
	mu   sync.Mutex
	// applied is each cluster's Corefile digest as last set, by kubeconfig.
	applied map[string]string
}

// startCloudDNS makes the API and starts the DNS server and the loop that
// keeps the clusters' CoreDNS in step with the private zones.
func startCloudDNS(ctx context.Context, cfg config.Config, state string, api *compute.Server, sd *servicedirectory.Server, gkeAPI func() *gke.Server,
	reach func(string) string, logw io.Writer) (*cloudDNS, error) {
	c := &cloudDNS{cfg: cfg, compute: api, gke: gkeAPI, reach: reach, logw: logw,
		gkeClusters: &cluster.GKE{Dir: gkeDir(cfg)}, kick: make(chan struct{}, 1), applied: map[string]string{}}
	srv, err := dns.New(dns.Options{State: state,
		Networks: func(url, project string) (string, bool) {
			rel, ok := compute.NetworkName(url, project)
			if !ok || !api.HasNetwork(rel, project) {
				return "", false
			}
			return rel, true
		},
		Clusters: func(name string) bool {
			for _, cl := range c.clusters() {
				if cl.Name == name {
					return true
				}
			}
			return false
		},
		ProjectNumber: func(project string) string { return strconv.FormatInt(resource.ProjectNumber(project), 10) },
		Changed:       c.wake,
		// Service Directory zones (#2357).
		ServiceDirectory: sdDirectory{s: sd},
	})
	if err != nil {
		return nil, err
	}
	c.api = srv
	if cfg.Endpoints.CloudDNS >= 0 {
		c.resolver = srv.NewResolver(dns.ResolverOptions{
			Addr:       net.JoinHostPort(cfg.BindAddress, strconv.Itoa(cfg.Endpoints.CloudDNS)),
			PodNetwork: api.PodNetwork,
			Cluster: func(kind string) (string, string, bool) {
				for _, cl := range c.clusters() {
					if cl.Kind == kind {
						return cl.Name, cl.Network, true
					}
				}
				return "", "", false
			},
		})
		if err := c.resolver.Start(); err != nil {
			return nil, err
		}
		go c.loop(ctx)
	}
	return c, nil
}

func (c *cloudDNS) clusters() []gke.DNSCluster {
	if c.gke == nil {
		return nil
	}
	g := c.gke()
	if g == nil {
		return nil
	}
	return g.DNSClusters()
}

// Addr is the DNS server's address, "" when it does not listen.
func (c *cloudDNS) Addr() string {
	if c == nil {
		return ""
	}
	return c.resolver.Addr()
}

func (c *cloudDNS) stop(ctx context.Context) {
	if c != nil {
		_ = c.resolver.Stop(ctx)
	}
}

// wake asks the loop to look at the clusters now.
func (c *cloudDNS) wake() {
	select {
	case c.kick <- struct{}{}:
	default:
	}
}

// loop keeps every cluster's CoreDNS forwarding its private zones here:
// at once when the zones change, and every 10 seconds for what a change
// cannot announce (a Kubernetes Engine cluster made or running, the
// cluster host started, a failed write retried).
func (c *cloudDNS) loop(ctx context.Context) {
	t := time.NewTicker(10 * time.Second)
	defer t.Stop()
	for {
		c.reconcile(ctx)
		select {
		case <-ctx.Done():
			return
		case <-c.kick:
		case <-t.C:
		}
	}
}

// reconcile sets the CoreDNS of the instance's cluster (every private
// zone bound to a network; the asking VM's network decides) and of each
// running Kubernetes Engine cluster (the zones of its network and its
// own) where they differ from what was last set.
func (c *cloudDNS) reconcile(ctx context.Context) {
	if c.reach == nil {
		return
	}
	target := c.reach(c.resolver.Addr())
	if target == "" {
		return
	}
	type job struct {
		key string
		fwd cluster.DNSForward
		set func(context.Context, cluster.DNSForward) error
	}
	jobs := []job{{key: c.cfg.KubeconfigPath(), fwd: cluster.DNSForward{Zones: c.api.BoundPrivateZones(), Target: target},
		set: func(ctx context.Context, f cluster.DNSForward) error {
			return cluster.SetDNSForwards(ctx, nil, c.cfg.KubeconfigPath(), f)
		}}}
	for _, cl := range c.clusters() {
		if !cl.Running {
			continue
		}
		kind := cl.Kind
		jobs = append(jobs, job{key: "gke/" + kind, fwd: cluster.DNSForward{Zones: c.api.PrivateZones(cl.Network, cl.Name), Target: target, View: dns.GKEView + kind},
			set: func(ctx context.Context, f cluster.DNSForward) error {
				return c.gkeClusters.SetDNSForwards(ctx, kind, f)
			}})
	}
	for _, j := range jobs {
		digest := j.fwd.Target + "|" + j.fwd.View + "|" + strings.Join(j.fwd.Zones, ",")
		c.mu.Lock()
		same := c.applied[j.key] == digest
		c.mu.Unlock()
		if same {
			continue
		}
		cctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		err := j.set(cctx, j.fwd)
		cancel()
		if err != nil {
			if c.logw != nil {
				fmt.Fprintf(c.logw, "cloud dns: cannot give %s's CoreDNS the private zones: %v\n", j.key, err)
			}
			continue
		}
		c.mu.Lock()
		c.applied[j.key] = digest
		c.mu.Unlock()
	}
}
