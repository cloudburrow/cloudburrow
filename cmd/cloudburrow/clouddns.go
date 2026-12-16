package main

import (
	"context"
	"fmt"
	"io"
	"net"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"cloud.google.com/go/logging/apiv2/loggingpb"
	mdns "github.com/miekg/dns"
	"google.golang.org/genproto/googleapis/api/monitoredres"
	ltype "google.golang.org/genproto/googleapis/logging/type"
	"google.golang.org/protobuf/types/known/structpb"
	"google.golang.org/protobuf/types/known/timestamppb"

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
	// runPods are Cloud Run's pods with VPC egress, by pod IP: their
	// network (computerunegress.go), whose private zones they resolve.
	runPods map[string]string
	// plainPods are the addresses of the instance cluster's live pods
	// without VPC egress, each the UID of the pod that has it: Knative's,
	// CoreDNS's, Cloud Run's other pods, which pod tells from a pod not
	// seen yet without syncing again (#2990). plainUIDs is the same by
	// UID. While podWatch is set, a watch of the cluster's pods started
	// from a sync's list keeps them current (runpodwatch.go, #2992), so an
	// address a deleted pod freed is forgotten before another pod can be
	// given it; without the watch each sync's list replaces them.
	plainPods map[string]string
	plainUIDs map[string]string
	podWatch  bool
	// writeLog writes query logs to Cloud Logging; nil without it.
	writeLog func(context.Context, *loggingpb.WriteLogEntriesRequest) error
	// entryPoints are the inbound forwarding entry points as last set.
	entryPoints []compute.DNSResolverAddress
	// runRefresh syncs Cloud Run's pods now; lastRefresh is when it last
	// did for an unknown pod (pod).
	runRefresh  func(context.Context)
	lastRefresh time.Time
	refreshMu   sync.Mutex
	// health is each routing policy target's health, by HealthTarget.Key
	// (clouddnshealth.go).
	health *dnsHealth
	// auto are Cloud SQL's automated Private Service Connect records as
	// last read from Compute Engine (clouddns4.go): Cloud DNS reads them
	// without calling Compute Engine, which calls Cloud DNS under its
	// own lock.
	auto atomic.Pointer[[]dns.AutoRecord]
	// extra are other services' automated records (Managed Service for
	// Apache Kafka's, #2358 round 5), read with Compute Engine's; nil is
	// none.
	extra atomic.Pointer[func() []dns.AutoRecord]
	// producers are Service Networking's producer workloads' pods
	// (clouddnsservicenetworking.go, #2487); nil before they are set.
	producers atomic.Pointer[producerPods]
	// snZones are Service Networking's zones (serviceNetworkingZones),
	// refreshed with the automated records; nil before the first refresh.
	snZones atomic.Pointer[[]dns.ServiceNetworkingZone]
}

// startCloudDNS makes the API and starts the DNS server and the loop that
// keeps the clusters' CoreDNS in step with the private zones.
func startCloudDNS(ctx context.Context, cfg config.Config, state string, api *compute.Server, sd *servicedirectory.Server, gkeAPI func() *gke.Server,
	reach func(string) string, logw io.Writer, org func(project string) (string, bool)) (*cloudDNS, error) {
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
		Automated:     c.automated,
		Changed:       c.wake,
		HealthChecks:  api.HealthCheckName,
		Subnetworks: func(network, subnetwork, project, ip string) (dns.SubnetInfo, error) {
			taken := map[string]bool{}
			if c.api != nil {
				for _, e := range c.api.EndpointAddrs() {
					taken[e.IP] = true
				}
			}
			n, sub, region, purpose, addr, err := api.ProxySubnet(network, subnetwork, project, ip, taken)
			return dns.SubnetInfo{Network: n, Subnetwork: sub, Region: region, Purpose: purpose, IP: addr}, err
		},
		// Service Directory zones (#2357).
		ServiceDirectory: sdDirectory{s: sd},
		// Cross-project binding's same organization (#2350, round 5).
		Organization: org,
		// Service Networking's peered DNS domains and producer DNS zones
		// (#2487, #2502).
		// They are read from the copy autoLoop refreshes, never from
		// Compute Engine here: Compute Engine asks Cloud DNS while it holds
		// its lock (a forwarding rule's Service Directory registration,
		// #2357), so reading its networks here deadlocked (#2507).
		ServiceNetworking: func() []dns.ServiceNetworkingZone {
			if z := c.snZones.Load(); z != nil {
				return *z
			}
			return nil
		},
	})
	if err != nil {
		return nil, err
	}
	c.api = srv
	c.health = newDNSHealth(api, srv, logw)
	if cfg.Endpoints.CloudDNS >= 0 {
		c.resolver = srv.NewResolver(dns.ResolverOptions{
			Addr:             net.JoinHostPort(cfg.BindAddress, strconv.Itoa(cfg.Endpoints.CloudDNS)),
			Pod:              c.pod,
			RefuseUnanswered: true,
			Exchange:         c.exchange,
			Log:              c.log,
			InboundHost:      cfg.BindAddress,
			Healthy:          c.health.healthy,
			InternalFrom:     c.internalFrom,
			// A Kubernetes Engine pod's node's zone (#2350, round 7).
			PodZone: api.GKEPodZone,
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
		// Cloud DNS for GKE's node data plane forwards here (#2350,
		// round 7).
		res0 := c.resolver
		setCloudDNSNodeTarget(func() string {
			if c.reach == nil {
				return ""
			}
			return c.reach(res0.Addr())
		})
		// Cloud DNS answers the VMs' internal names (internal.go of the
		// dns package): their /etc/hosts keeps their own.
		api.SetInternalDNS(true)
		// A VM's queries to its network's inbound entry points reach the
		// network's listener through the VM relay (#2350, round 5).
		res := c.resolver
		api.UseDNSEntryPoints(func(network string) string {
			addr := res.InboundAddrs()[network]
			if h, p, err := net.SplitHostPort(addr); err == nil {
				if ip := net.ParseIP(h); ip != nil && ip.IsUnspecified() {
					return net.JoinHostPort("127.0.0.1", p)
				}
			}
			return addr
		})
		// Firewall policy rules' FQDN objects resolve through the
		// network's Cloud DNS (#2561).
		api.UseFQDNResolver(func(ctx context.Context, network, region, name string) (compute.FQDNAnswer, error) {
			a, err := res.FirewallLookup(ctx, network, region, name)
			return compute.FQDNAnswer{V4: a.V4, V6: a.V6, TTL: a.TTL}, err
		})
		go c.loop(ctx)
		go c.health.loop(ctx)
		go c.autoLoop(ctx)
	}
	// Cloud DNS for GKE's zones (clouddnsgke.go, #2350 round 6).
	go c.gkeLoop(ctx)
	return c, nil
}

// pod is who a pod of the instance's cluster is: a VM, or a Cloud Run
// service's or job's pod with VPC egress, on its network.
func (c *cloudDNS) pod(ip net.IP) (dns.PodInfo, bool) {
	if v, ok := c.compute.PodVM(ip); ok {
		return dns.PodInfo{Network: v.Network, Instance: v.Name, Zone: v.Zone, Project: v.Project, ID: v.ID, IPv6Only: v.IPv6Only}, true
	}
	if n, ok := c.runPod(ip); ok {
		return dns.PodInfo{Network: n}, true
	}
	// A Service Networking producer's pod asks from the producer network
	// (#2487).
	if n, ok := c.producers.Load().network(ip); ok {
		return dns.PodInfo{Network: n}, true
	}
	// A live pod without VPC egress has none to look up: it never gains
	// it (runEgressPods); the pod watch forgets its address once it is
	// deleted or done, before another pod can be given it (#2992). Since the instance's CoreDNS sends
	// every name to Cloud DNS first (#2986), every pod's lookups come
	// here, a search walk's names under the node's search domains among
	// them; syncing for each, a kubectl list of every pod of the cluster
	// at most once a second that the query waited for, held Knative's
	// activator unready after a warm restart (#2990, main run
	// 49527542965): its connection to the autoscaler, dialled with a 3
	// second budget that includes the lookup, timed out on every try
	// while the loaded runner's list took longer than that.
	if c.plainPod(ip) {
		return dns.PodInfo{}, false
	}
	// A pod not seen yet: a Cloud Run job's execution asks at once, before
	// the 3-second sync of Cloud Run's pods has seen it (#2350). Sync now,
	// at most once a second.
	c.refreshMu.Lock()
	refresh := c.runRefresh != nil && time.Since(c.lastRefresh) >= time.Second
	if refresh {
		c.lastRefresh = time.Now()
	}
	c.refreshMu.Unlock()
	if refresh {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		c.runRefresh(ctx)
		cancel()
		if n, ok := c.runPod(ip); ok {
			return dns.PodInfo{Network: n}, true
		}
	}
	return dns.PodInfo{}, false
}

func (c *cloudDNS) runPod(ip net.IP) (string, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	n, ok := c.runPods[ip.String()]
	return n, ok
}

// setRunRefresh is how Cloud Run's pods are synced now.
func (c *cloudDNS) setRunRefresh(f func(context.Context)) {
	if c == nil {
		return
	}
	c.refreshMu.Lock()
	c.runRefresh = f
	c.refreshMu.Unlock()
}

// internal is Compute Engine's internal DNS (compute/docs/internal-dns,
// read 2026-12-01), for a query from network: the A and AAAA records of
// its VMs' INSTANCE.ZONE.c.PROJECT.internal names, NXDOMAIN for any other
// name of a project's c.PROJECT.internal, and the PTR records of their
// primary addresses (RFC 1918 ones, or any for a managed reverse lookup
// zone). The TTL is 30 seconds (UNVERIFIED, re-read 2026-12-01: that
// page does not give it).
func (c *cloudDNS) internal(network, name string, qtype uint16, anyAddress bool) ([]mdns.RR, int, bool) {
	return c.internalAs(nil, network, name, qtype, anyAddress)
}

// internalFrom is internal for asker: a VM's global names as its
// VmDnsSetting says (#2350, round 4).
func (c *cloudDNS) internalFrom(asker dns.PodInfo, network, name string, qtype uint16, anyAddress bool) ([]mdns.RR, int, bool) {
	a := compute.InternalAsker{Project: asker.Project, Zone: asker.Zone, Name: asker.Instance, GKEPod: asker.GKECluster != ""}
	return c.internalAs(&a, network, name, qtype, anyAddress)
}

func (c *cloudDNS) internalAs(asker *compute.InternalAsker, network, name string, qtype uint16, anyAddress bool) ([]mdns.RR, int, bool) {
	name = strings.ToLower(name)
	const ttl = 30
	if strings.HasSuffix(name, ".in-addr.arpa.") {
		if qtype != mdns.TypePTR && qtype != mdns.TypeANY {
			return nil, 0, false
		}
		labels := strings.Split(strings.TrimSuffix(name, ".in-addr.arpa."), ".")
		if len(labels) != 4 {
			return nil, 0, false
		}
		ip := labels[3] + "." + labels[2] + "." + labels[1] + "." + labels[0]
		host, ok := c.compute.InternalPTR(network, ip, anyAddress)
		if !ok {
			return nil, 0, false
		}
		return []mdns.RR{&mdns.PTR{Hdr: mdns.RR_Header{Name: name, Rrtype: mdns.TypePTR, Class: mdns.ClassINET, Ttl: ttl}, Ptr: host}}, mdns.RcodeSuccess, true
	}
	if !strings.HasSuffix(name, ".internal.") {
		return nil, 0, false
	}
	if name == "google.internal." || strings.HasSuffix(name, ".google.internal.") {
		// A VM's search domain (clouddns4.go), and a Kubernetes Engine
		// node's (round 7). Other pods (Cloud Run's, the console's) go on
		// to the machine's resolver, as before.
		if asker == nil || (asker.Name == "" && !asker.GKEPod) {
			return nil, 0, false
		}
		return googleInternal(name, qtype)
	}
	ours := false
	for _, p := range c.compute.InternalDNSProjects() {
		if strings.HasSuffix(name, ".c."+p+".internal.") {
			ours = true
		}
	}
	if !ours {
		return nil, 0, false
	}
	var out []mdns.RR
	exists := false
	for _, h := range c.compute.InternalHosts(network) {
		// The global name (INSTANCE.c.PROJECT.internal) of a VM is not
		// answered: projects here use zonal DNS (docs/gaps.md).
		if h.FQDN != name {
			continue
		}
		exists = true
		hdr := mdns.RR_Header{Name: name, Class: mdns.ClassINET, Ttl: ttl}
		if (qtype == mdns.TypeA || qtype == mdns.TypeANY) && h.IP != "" {
			hdr.Rrtype = mdns.TypeA
			out = append(out, &mdns.A{Hdr: hdr, A: net.ParseIP(h.IP).To4()})
		}
		if (qtype == mdns.TypeAAAA || qtype == mdns.TypeANY) && h.IP6 != "" {
			hdr.Rrtype = mdns.TypeAAAA
			out = append(out, &mdns.AAAA{Hdr: hdr, AAAA: net.ParseIP(h.IP6)})
		}
	}
	if !exists && asker != nil && strings.Count(name, ".") == 4 {
		// INSTANCE.c.PROJECT.internal.: a global name (clouddns4.go).
		if h, ok := c.compute.InternalGlobalHost(network, name, *asker); ok {
			exists = true
			hdr := mdns.RR_Header{Name: name, Class: mdns.ClassINET, Ttl: ttl}
			if (qtype == mdns.TypeA || qtype == mdns.TypeANY) && h.IP != "" {
				hdr.Rrtype = mdns.TypeA
				out = append(out, &mdns.A{Hdr: hdr, A: net.ParseIP(h.IP).To4()})
			}
			if (qtype == mdns.TypeAAAA || qtype == mdns.TypeANY) && h.IP6 != "" {
				hdr.Rrtype = mdns.TypeAAAA
				out = append(out, &mdns.AAAA{Hdr: hdr, AAAA: net.ParseIP(h.IP6)})
			}
		}
	}
	if !exists {
		return nil, mdns.RcodeNameError, true
	}
	return out, mdns.RcodeSuccess, true
}

// plainPod is whether a live pod without VPC egress has ip (plainPods).
func (c *cloudDNS) plainPod(ip net.IP) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.plainPods[ip.String()] != ""
}

// setRunPods is Cloud Run's pods with VPC egress and their networks.
func (c *cloudDNS) setRunPods(pods map[string]string) {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.runPods = pods
	c.mu.Unlock()
}

// exchange sends a forwarded query to a target: a private one (through
// the VPC network) to port 53 of the network's VM that has its address,
// over TCP; any other straight from this machine, over UDP and then TCP
// when truncated.
func (c *cloudDNS) exchange(ctx context.Context, m *mdns.Msg, t dns.Target) (*mdns.Msg, error) {
	if !t.Private {
		addr := net.JoinHostPort(t.Addr, "53")
		resp, _, err := (&mdns.Client{}).ExchangeContext(ctx, m, addr)
		if err == nil && resp != nil && resp.Truncated {
			resp, _, err = (&mdns.Client{Net: "tcp"}).ExchangeContext(ctx, m, addr)
		}
		return resp, err
	}
	if t.Network == "" {
		return nil, fmt.Errorf("%s is reached through a VPC network, and the query came from none", t.Addr)
	}
	conn, err := c.compute.DNSTargetDialFrom(ctx, t.Network, t.Addr, t.Source)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	if d, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(d)
	}
	co := &mdns.Conn{Conn: conn}
	if err := co.WriteMsg(m); err != nil {
		return nil, err
	}
	return co.ReadMsg()
}

// log writes one query to Cloud Logging, as Cloud DNS's query logs are
// written: the log dns.googleapis.com/dns_queries of the dns_query
// resource (dns/docs/monitoring, read 2026-12-01). The resource's labels
// are its metric labels there; location is the VM's region, else
// "global", and the severity INFO (both UNVERIFIED, re-read 2026-12-01:
// https://docs.cloud.google.com/dns/docs/monitoring documents neither).
func (c *cloudDNS) log(e dns.QueryLog) {
	if c.writeLog == nil {
		return
	}
	payload := map[string]any{"queryName": e.QueryName, "queryType": e.QueryType, "responseCode": float64(e.ResponseCode),
		"rdata": e.Rdata, "sourceIP": e.SourceIP, "authAnswer": e.AuthAnswer, "protocol": e.Protocol}
	for k, v := range map[string]string{"sourceNetwork": e.SourceNetwork, "vmInstanceId": e.VMInstanceID, "vmInstanceName": e.VMInstanceName,
		"vmProjectId": e.VMProjectID, "vmZoneName": e.VMZone, "destinationIP": e.DestinationIP, "egressError": e.EgressError} {
		if v != "" {
			payload[k] = v
		}
	}
	st, err := structpb.NewStruct(payload)
	if err != nil {
		return
	}
	loc := "global"
	if i := strings.LastIndex(e.VMZone, "-"); i > 0 {
		loc = e.VMZone[:i]
	}
	sev := ltype.LogSeverity_INFO
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = c.writeLog(ctx, &loggingpb.WriteLogEntriesRequest{Entries: []*loggingpb.LogEntry{{
		LogName: "projects/" + e.Project + "/logs/dns.googleapis.com%2Fdns_queries",
		Resource: &monitoredres.MonitoredResource{Type: "dns_query", Labels: map[string]string{"project_id": e.Project, "location": loc,
			"target_type": e.TargetType, "target_name": e.TargetName, "source_type": e.SourceType}},
		Timestamp: timestamppb.New(e.Time),
		Severity:  sev,
		Payload:   &loggingpb.LogEntry_JsonPayload{JsonPayload: st},
	}}})
}

// EntryPoints are the inbound forwarding entry points, with the listener
// on this machine that answers for each one's network.
func (c *cloudDNS) EntryPoints() ([]compute.DNSResolverAddress, map[string]string) {
	if c == nil {
		return nil, nil
	}
	c.mu.Lock()
	eps := append([]compute.DNSResolverAddress(nil), c.entryPoints...)
	c.mu.Unlock()
	return eps, c.resolver.InboundAddrs()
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
	// Inbound forwarding: an entry point address in each subnet of the
	// networks, and a listener for each network.
	var inbound []string
	for _, n := range c.api.InboundNetworks() {
		inbound = append(inbound, n.Network)
	}
	eps := c.compute.SetDNSResolverAddresses(inbound)
	c.mu.Lock()
	c.entryPoints = eps
	c.mu.Unlock()
	c.resolver.SetInbound(inbound)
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
	names, _ := c.api.ForwardPlan(nil, "")
	// Compute Engine's internal names and their reverse zones (#2350):
	// each project's c.PROJECT.internal and the /24 of each VM's address,
	// so a private zone of the same name answers first, as on Google.
	internal := c.internalZones()
	// The instance's cluster, whose pods are the VMs, sends every name to
	// Cloud DNS first, as a VM's metadata server is Cloud DNS: its
	// Corefile is the same whatever zones exist (but for the zones whose
	// names its main block would answer itself: googleapis.com's, and the
	// Managed Kafka rule's cloud.goog, #2989), so its two CoreDNS pods
	// never answer a zone just made differently (#2986,
	// cluster.InstanceDNSForward).
	jobs := []job{{key: c.cfg.KubeconfigPath(), fwd: cluster.InstanceDNSForward(target, names, managedKafkaDNSDomain),
		set: func(ctx context.Context, f cluster.DNSForward) error {
			return cluster.SetDNSForwards(ctx, nil, c.cfg.KubeconfigPath(), f)
		}}}
	for _, cl := range c.clusters() {
		if !cl.Running {
			continue
		}
		kind := cl.Kind
		// Every name of a Kubernetes Engine cluster's pods goes to Cloud
		// DNS first (Root), whether or not a server policy asks for it:
		// on Google, a pod's queries reach Cloud DNS in both DNS modes
		// (Cloud DNS for GKE answers them; kube-dns forwards what it
		// does not serve to the metadata server, which is Cloud DNS),
		// and Cloud DNS goes on to public DNS. The node's resolver is
		// asked only on Cloud DNS's REFUSED (cluster.forwardViewTo). A
		// name of a zone bound to the cluster then never reaches the
		// node's resolver, even when the cluster's CoreDNS, reloading
		// the Corefile a rebinding wrote, routes it to its main block
		// rather than the zone's (TestGKEPodsResolveCloudDNSPrivateZones2350,
		// main run 47593152474: "the cluster's own zone after the
		// rebinding: 198.18.0.1").
		names, _ := c.api.ForwardPlan(map[string]bool{cl.Network: true}, cl.Name)
		names = mergeZones(names, internal)
		// The root is no CoreDNS server block of its own: Cloud DNS for
		// GKE's upstream zone (round 7) is its node data plane's.
		names = slices.DeleteFunc(names, func(z string) bool { return z == "." })
		if c.gkeClusters.HasNodeDNS(kind) {
			// Cloud DNS for GKE's node data plane (round 7): its DNS
			// server forwards to target.
			jobs = append(jobs, job{key: "gke-node/" + kind, fwd: cluster.DNSForward{Target: target},
				set: func(ctx context.Context, f cluster.DNSForward) error {
					return c.gkeClusters.SetNodeDNSTarget(ctx, kind, f.Target)
				}})
		}
		jobs = append(jobs, job{key: "gke/" + kind, fwd: cluster.DNSForward{Zones: names, Target: target, View: dns.GKEView + kind, Root: true, Sealed: sealedZones(names)},
			set: func(ctx context.Context, f cluster.DNSForward) error {
				return c.gkeClusters.SetDNSForwards(ctx, kind, f)
			}})
	}
	for _, j := range jobs {
		digest := j.fwd.Target + "|" + j.fwd.View + "|" + strconv.FormatBool(j.fwd.Root) + "|" + strings.Join(j.fwd.Zones, ",")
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

// internalZones are the zones of Compute Engine's internal DNS a cluster's
// CoreDNS forwards: c.PROJECT.internal of each project with a network, and
// the /24 reverse zones of the VMs' addresses outside the cluster's own
// pod and service ranges (kind's 10.244.0.0/16 and 10.96.0.0/12), whose
// PTR records the cluster answers itself.
func (c *cloudDNS) internalZones() []string {
	out := []string{"google.internal."}
	for _, p := range c.compute.InternalDNSProjects() {
		out = append(out, "c."+p+".internal.")
	}
	for _, z := range c.compute.InternalReverseZones() {
		if strings.HasSuffix(z, ".244.10.in-addr.arpa.") {
			continue
		}
		parts := strings.Split(z, ".")
		if len(parts) > 2 && parts[2] == "10" {
			if b, err := strconv.Atoi(parts[1]); err == nil && b >= 96 && b < 112 {
				continue
			}
		}
		out = append(out, z)
	}
	return out
}

// sealedZones are the zones of zones whose names never leave the VPC on
// Google (dns.LocalNXDomain): a cluster's CoreDNS asks Cloud DNS alone for
// them, never its node's resolver (#2839, cluster.DNSForward.Sealed).
func sealedZones(zones []string) []string {
	var out []string
	for _, z := range zones {
		if dns.LocalNXDomain(z) {
			out = append(out, z)
		}
	}
	return out
}

// mergeZones is a and b, sorted, without repeats.
func mergeZones(a, b []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, z := range append(append([]string(nil), a...), b...) {
		if !seen[z] {
			seen[z] = true
			out = append(out, z)
		}
	}
	sort.Strings(out)
	return out
}
