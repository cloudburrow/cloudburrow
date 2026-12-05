package main

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"sync"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/components"
	"github.com/cloudburrow/cloudburrow/internal/service/compute"
	"github.com/cloudburrow/cloudburrow/internal/service/dns"
	"github.com/cloudburrow/cloudburrow/internal/service/sqladmin"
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

// producerPods are the producer workloads' pods of the instance's cluster
// whose instance has a private IP on a consumer network with the
// connection: pod IP to the connection's producer network, which they ask
// Cloud DNS from (#2487). Cloud SQL's instances' pods (app=sqlinst-SERVER)
// are such workloads; AlloyDB's, Memorystore's and Filestore's are not yet
// (#2487's follow-up).
type producerPods struct {
	// list is the cluster's pods (kubectl get pods -A -o json); nil
	// before the cluster is up.
	list func(ctx context.Context) (string, error)
	// sql is Cloud SQL's Admin API, nil without it.
	sql func() *sqladmin.Server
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
	if p.list == nil || p.sql == nil || p.producer == nil {
		return nil
	}
	srv := p.sql()
	if srv == nil {
		return nil
	}
	byApp := map[string]string{}
	for _, ep := range srv.PrivateEndpoints() {
		if n, ok := p.producer(ep.Network); ok {
			byApp[components.SQLInstancePrefix+ep.Server] = n
		}
	}
	if len(byApp) == 0 {
		return nil
	}
	out, err := p.list(ctx)
	if err != nil {
		return nil
	}
	return producerPodNetworks(out, byApp)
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
