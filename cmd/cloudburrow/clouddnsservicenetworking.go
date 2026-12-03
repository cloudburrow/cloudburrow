package main

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"net"
	"sync"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/service/alloydb"
	"github.com/cloudburrow/cloudburrow/internal/service/compute"
	"github.com/cloudburrow/cloudburrow/internal/service/dns"
	"github.com/cloudburrow/cloudburrow/internal/service/filestore"
	"github.com/cloudburrow/cloudburrow/internal/service/redisadmin"
)

// Service Networking's DNS (#2487, #2502; internal/service/dns/
// servicenetworking.go): the zones it keeps, and the producer workloads
// that ask from the producer network.

// errNoCluster is a sync before the instance's cluster is up.
var errNoCluster = errors.New("the instance's cluster is not up yet")

// serviceNetworkingZones are Compute Engine's Service Networking DNS as
// Cloud DNS zones: for each peered DNS domain a peering zone of the
// producer network targeting the consumer network; for each producer DNS
// zone the private zone of the producer network, in the shared producer
// host project, and its peering zone of the consumer network, in the
// consumer project, targeting the producer network.
func serviceNetworkingZones(all []compute.SNDNS) []dns.ServiceNetworkingZone {
	var out []dns.ServiceNetworkingZone
	for _, d := range all {
		for _, p := range d.Peered {
			out = append(out, dns.ServiceNetworkingZone{Project: d.ProducerProject, Name: p[0], DNSName: p[1],
				Networks: []string{d.Producer}, Peer: d.Consumer})
		}
		for _, z := range d.Zones {
			priv := dns.ServiceNetworkingZone{Project: d.ProducerProject, Name: z.Name, DNSName: z.Suffix, Networks: []string{d.Producer}}
			for _, r := range z.Records {
				priv.Records = append(priv.Records, dns.ServiceNetworkingRecord{Name: r.Domain, Type: r.Type, TTL: r.TTL, Data: r.Data})
			}
			out = append(out, priv, dns.ServiceNetworkingZone{Project: d.ConsumerProject, Name: z.Name, DNSName: z.Suffix,
				Networks: []string{d.Consumer}, Peer: d.Producer})
		}
	}
	return out
}

// producerPods are the producer workloads of the instance whose instance
// has a private IP on a consumer network with the connection: their
// address to the connection's producer network, which they ask Cloud DNS
// from (#2487, #2507, #2514). On Google, once a peered DNS domain names a
// suffix, "the service producer forwards those queries to your VPC network
// to be resolved", and the supported services "support DNS peering, with
// the exception of Cloud SQL" (vpc/docs/configure-private-services-access,
// read 2026-12-03; vpc/docs/private-services-access lists "Cloud SQL
// (doesn't support DNS peering)"). So they are AlloyDB's instances' pods
// (app=alloydb-HASH, a read pool's nodes too), Memorystore for Redis's
// PRIVATE_SERVICE_ACCESS instances' (app=redis-ID-HASH, a Standard tier's
// nodes too) and Filestore's PRIVATE_SERVICE_ACCESS instances' NFS
// servers, Docker containers that ask the cluster's CoreDNS
// (internal/filestoreserver's ResolvConf), by their address on the Docker
// network. Cloud SQL's instances are not among them. Memorystore for Valkey
// and Redis Cluster connect by Private Service Connect, not private
// services access, so have no connection and no peered DNS domains.
type producerPods struct {
	// list is the cluster's pods (kubectl get pods -A -o json); nil
	// before the cluster is up.
	list func(ctx context.Context) (string, error)
	// servers are the producer workloads' servers (their pods' app
	// label) by consumer network (projects/P/global/networks/N).
	servers func() map[string]string
	// addrs are producer workloads that are not pods (Filestore's NFS
	// servers, #2514) by their address, to their consumer network.
	addrs func() map[string]string
	// producer is compute.Server.ServiceNetworkingProducerNetwork.
	producer func(network string) (string, bool)

	mu   sync.Mutex
	pods map[string]string
	last time.Time
}

// network is the producer network the pod at ip asks from: synced at
// once for an address not seen yet, at most once every 2 seconds.
func (p *producerPods) network(ip net.IP) (string, bool) {
	if p == nil {
		return "", false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if n, ok := p.pods[ip.String()]; ok {
		return n, true
	}
	if time.Since(p.last) < 2*time.Second {
		return "", false
	}
	p.last = time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	p.pods = p.syncLocked(ctx)
	n, ok := p.pods[ip.String()]
	return n, ok
}

func (p *producerPods) syncLocked(ctx context.Context) map[string]string {
	if p.producer == nil {
		return nil
	}
	out := map[string]string{}
	if p.addrs != nil {
		for ip, network := range p.addrs() {
			if n, ok := p.producer(network); ok {
				out[ip] = n
			}
		}
	}
	byApp := map[string]string{}
	if p.servers != nil {
		for app, network := range p.servers() {
			if n, ok := p.producer(network); ok {
				byApp[app] = n
			}
		}
	}
	if len(byApp) == 0 || p.list == nil {
		return out
	}
	list, err := p.list(ctx)
	if err != nil {
		return out
	}
	maps.Copy(out, producerPodNetworks(list, byApp))
	return out
}

// producerPodNetworks maps each running pod whose app label is in byApp
// to that label's network.
func producerPodNetworks(kubectlJSON string, byApp map[string]string) map[string]string {
	var list struct {
		Items []struct {
			Metadata struct {
				Labels map[string]string `json:"labels"`
			} `json:"metadata"`
			Status struct {
				Phase string `json:"phase"`
				PodIP string `json:"podIP"`
			} `json:"status"`
		} `json:"items"`
	}
	if json.Unmarshal([]byte(kubectlJSON), &list) != nil {
		return nil
	}
	out := map[string]string{}
	for _, it := range list.Items {
		n, ok := byApp[it.Metadata.Labels["app"]]
		if !ok || it.Status.Phase != "Running" || it.Status.PodIP == "" {
			continue
		}
		out[it.Status.PodIP] = n
	}
	return out
}

// producerServers are AlloyDB's and Memorystore for Redis's servers with
// a private IP on a consumer network, by server name (their pods' app
// label), to that network (#2507). Cloud SQL's are not: it does not
// support DNS peering (producerPods). Each source is nil without its
// service.
func producerServers(alloy func() *alloydb.Server, redis func() *redisadmin.Server) map[string]string {
	out := map[string]string{}
	if alloy != nil {
		if srv := alloy(); srv != nil {
			maps.Copy(out, srv.PrivateServiceAccessServers())
		}
	}
	if redis != nil {
		if srv := redis(); srv != nil {
			maps.Copy(out, srv.PrivateServiceAccessServers())
		}
	}
	return out
}

// producerAddrs are Filestore's PRIVATE_SERVICE_ACCESS instances' NFS
// servers, by address on the Docker network, to their network (#2514);
// none without Filestore.
func producerAddrs(fs func() *filestore.Server) map[string]string {
	if fs == nil {
		return nil
	}
	if srv := fs(); srv != nil {
		return srv.PrivateServiceAccessServers()
	}
	return nil
}
