package main

// Managed Service for Apache Kafka in its connected subnets (#2358 round
// 5). Google "creates a Private Service Connect endpoint for the bootstrap
// address and one endpoint for each broker" in each consumer network, with
// "Broker and bootstrap IP addresses ... allocated in each subnet" and
// "DNS entries for these IP addresses ... created in the corresponding VPC
// networks" (networking-kafka and create-cluster, read 2026-12-02). Here
// each cluster's subnets get an address for the bootstrap name and one for
// each broker's, taken from the subnet as Compute Engine allocates
// addresses and kept from its VMs (compute.Options.ReservedAddresses). A
// VM's connection to one, on 9092 or 9192, goes on to the front at the
// cloudburrow-host Service (private services, like a Cloud SQL private
// IP), which picks the cluster and broker by the TLS server name, as
// before. Cloud DNS answers the names (automated records): a connected
// network's VMs and pods its subnet's address; the instance's own pods,
// on no network, the cloudburrow-host Service, as the CoreDNS rule did; a
// public cluster's names, from any other network, that Service too, and
// to the internet the external address, with its discovery DNS records.
// Google names neither the zone nor its records' TTL: both are
// UNVERIFIED (re-read 2026-12-02:
// https://docs.cloud.google.com/managed-service-for-apache-kafka/docs/networking-kafka
// says only "You can find the actual broker IP addresses and URLs in
// Cloud DNS").

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"

	"github.com/cloudburrow/cloudburrow/internal/beamrun"
	"github.com/cloudburrow/cloudburrow/internal/components"
	"github.com/cloudburrow/cloudburrow/internal/service/compute"
	"github.com/cloudburrow/cloudburrow/internal/service/dns"
	"github.com/cloudburrow/cloudburrow/internal/service/managedkafka"
)

// managedKafkaZone is the automated records' zone name in query logs.
const managedKafkaZone = "managedkafka"

// kafkaIP is one endpoint: Host's address IP in Subnet, on Network.
type kafkaIP struct {
	Cluster, Project, Subnet, Network, Host, IP string
}

// kafkaNet keeps the clusters' endpoint addresses.
type kafkaNet struct {
	path string

	mu   sync.Mutex
	ips  map[string]kafkaIP // by cluster|subnet|host
	last []managedkafka.ClusterEndpoints
}

func newKafkaNet(path string) *kafkaNet {
	n := &kafkaNet{path: path, ips: map[string]kafkaIP{}}
	if path != "" {
		if b, err := os.ReadFile(path); err == nil {
			var l []kafkaIP
			if json.Unmarshal(b, &l) == nil {
				for _, e := range l {
					n.ips[e.Cluster+"|"+e.Subnet+"|"+e.Host] = e
				}
			}
		}
	}
	return n
}

func (n *kafkaNet) saveLocked() {
	if n.path == "" {
		return
	}
	l := make([]kafkaIP, 0, len(n.ips))
	for _, e := range n.ips {
		l = append(l, e)
	}
	sort.Slice(l, func(i, j int) bool { return l[i].Cluster+l[i].Subnet+l[i].Host < l[j].Cluster+l[j].Subnet+l[j].Host })
	b, _ := json.MarshalIndent(l, "", "  ")
	tmp := n.path + ".tmp"
	if os.WriteFile(tmp, b, 0o600) == nil {
		_ = os.Rename(tmp, n.path)
	}
}

// subnetParts are a subnet's project and region.
func subnetParts(sn string) (project, region string, ok bool) {
	p := strings.Split(sn, "/")
	if len(p) != 6 || p[0] != "projects" || p[2] != "regions" || p[4] != "subnetworks" {
		return "", "", false
	}
	return p[1], p[3], true
}

// reconcile gives every cluster's hosts an address in each of its subnets
// and drops the addresses of clusters, subnets and brokers that are gone.
// It holds no lock of its own while it calls Compute Engine, whose lock
// calls reserved.
func (n *kafkaNet) reconcile(api *managedkafka.Server, comp *compute.Server) {
	if api == nil || comp == nil {
		return
	}
	eps := api.Endpoints()
	n.mu.Lock()
	have := map[string]kafkaIP{}
	taken := map[string]bool{}
	for k, e := range n.ips {
		have[k] = e
		taken[e.IP] = true
	}
	n.mu.Unlock()
	want := map[string]kafkaIP{}
	for _, e := range eps {
		for _, sn := range e.Subnets {
			project, region, ok := subnetParts(sn)
			if !ok {
				continue
			}
			network, ok := comp.Subnetwork(sn, project, region)
			if !ok {
				continue
			}
			netRel, ok := compute.NetworkName(network, project)
			if !ok {
				continue
			}
			for _, h := range e.Hosts {
				k := e.Name + "|" + sn + "|" + h
				if cur, ok := have[k]; ok {
					want[k] = cur
					continue
				}
				_, _, _, _, ip, err := comp.ProxySubnet(netRel, sn, project, "", taken)
				if err != nil {
					continue
				}
				taken[ip] = true
				want[k] = kafkaIP{Cluster: e.Name, Project: e.Project, Subnet: sn, Network: netRel, Host: h, IP: ip}
			}
		}
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	n.last = eps
	changed := len(want) != len(n.ips)
	for k, e := range want {
		if n.ips[k] != e {
			changed = true
		}
	}
	if changed {
		n.ips = want
		n.saveLocked()
	}
}

// reserved are subnet's endpoint addresses (compute.Options.ReservedAddresses).
func (n *kafkaNet) reserved(subnet string) map[string]string {
	if n == nil {
		return nil
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	out := map[string]string{}
	for _, e := range n.ips {
		if e.Subnet == subnet {
			out[e.IP] = "Managed Service for Apache Kafka cluster " + e.Cluster
		}
	}
	return out
}

// privateServices are network's endpoints, each sent on to the front at
// hostIP (the cloudburrow-host Service): 9092 and the mTLS port 9192.
func (n *kafkaNet) privateServices(network, hostIP string) []compute.PrivateService {
	if n == nil || hostIP == "" {
		return nil
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	var out []compute.PrivateService
	for _, e := range n.ips {
		if e.Network != network {
			continue
		}
		out = append(out, compute.PrivateService{Name: "managedkafka " + e.Host, IP: e.IP,
			Port: components.KafkaAdvertisedPort, TargetIP: hostIP, TargetPort: components.KafkaAdvertisedPort,
			Forwards: []compute.PortForward{{Port: components.KafkaAdvertisedMTLSPort, TargetIP: hostIP, TargetPort: components.KafkaAdvertisedMTLSPort}}})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].IP < out[j].IP })
	return out
}

// dataflowServices are network's endpoints as a Dataflow job's private
// services (dataflowprivate.go): each address's port 9092 and 9192 sent
// on to the front's (front, a host address), its name resolving to it,
// the front's certificate of ca.
func (n *kafkaNet) dataflowServices(network, front, mtls string, ca []byte) []beamrun.PrivateService {
	if n == nil || front == "" {
		return nil
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	var out []beamrun.PrivateService
	for _, e := range n.ips {
		if e.Network != network {
			continue
		}
		out = append(out, beamrun.PrivateService{Name: "managedkafka " + e.Host, IP: e.IP, Port: components.KafkaAdvertisedPort,
			Target: front, Hosts: []string{e.Host}, TrustCA: ca})
		if mtls != "" {
			out = append(out, beamrun.PrivateService{Name: "managedkafka " + e.Host + " mTLS", IP: e.IP,
				Port: components.KafkaAdvertisedMTLSPort, Target: mtls, TrustCA: ca})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].IP+out[i].Name < out[j].IP+out[j].Name })
	return out
}

// records are the clusters' Cloud DNS records: each subnet's addresses on
// its network; every host's, unbound, at hostIP for the instance's pods
// (and, for a public cluster, any other network); a public cluster's
// hosts and discovery DNS records at external for the internet.
func (n *kafkaNet) records(hostIP, external string) []dns.AutoRecord {
	if n == nil {
		return nil
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	var out []dns.AutoRecord
	for _, e := range n.ips {
		out = append(out, dns.AutoRecord{Network: e.Network, Project: e.Project, Name: e.Host, IP: e.IP, Zone: managedKafkaZone})
	}
	for _, e := range n.last {
		if hostIP != "" {
			for _, h := range e.Hosts {
				out = append(out, dns.AutoRecord{Project: e.Project, Name: h, IP: hostIP, Zone: managedKafkaZone, Unbound: true, AnyNetwork: e.Public})
			}
		}
		if e.Public && external != "" {
			for _, h := range append(append([]string(nil), e.Hosts...), e.Discovery...) {
				out = append(out, dns.AutoRecord{Project: e.Project, Name: h, IP: external, Zone: managedKafkaZone, Public: true})
			}
		}
	}
	sort.Slice(out, func(i, j int) bool {
		a, b := out[i], out[j]
		return a.Name+"|"+a.Network+"|"+a.IP < b.Name+"|"+b.Network+"|"+b.IP
	})
	return out
}

// managedKafkaNetPath is where the endpoints are kept ("" in memory).
func managedKafkaNetPath(dir string, persistent bool) string {
	if !persistent {
		return ""
	}
	return filepath.Join(dir, "managedkafka-endpoints.json")
}

// useManagedKafka gives Compute Engine and Cloud DNS the clusters'
// endpoints: hostIP is the cloudburrow-host Service's cluster IP.
func (s *computeService) useManagedKafka(kn *kafkaNet, hostIP func() string, external string) {
	s.kafkaEndpoints = func(network string) []compute.PrivateService { return kn.privateServices(network, hostIP()) }
	s.kafkaReserved = kn.reserved
	s.kafkaRecords = func() []dns.AutoRecord { return kn.records(hostIP(), external) }
}
