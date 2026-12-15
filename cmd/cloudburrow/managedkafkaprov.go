package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/components"
	"github.com/cloudburrow/cloudburrow/internal/config"
	"github.com/cloudburrow/cloudburrow/internal/httpfetch"
	"github.com/cloudburrow/cloudburrow/internal/images"
	"github.com/cloudburrow/cloudburrow/internal/k8s"
	"github.com/cloudburrow/cloudburrow/internal/kafkaconnectimage"
	"github.com/cloudburrow/cloudburrow/internal/metadata"
	"github.com/cloudburrow/cloudburrow/internal/netfwd"
	"github.com/cloudburrow/cloudburrow/internal/prefetch"
	"github.com/cloudburrow/cloudburrow/internal/service/managedkafka"
)

// managedKafkaProvisioner runs a cluster's brokers (#2358): a Deployment
// and Service each (components.KafkaBroker), on a volume of its own, and
// a tunnel each from the host to its client listener, which the front
// carries authenticated clients to. It also runs Managed Kafka Connect's
// workers (components.KafkaConnectWorker), on an image it builds and
// loads into the cluster (internal/kafkaconnectimage), and points the
// cluster's DNS at the front for Google's broker names.
type managedKafkaProvisioner struct {
	cfg       config.Config
	installer *components.Installer
	bg        context.Context
	// host is the cluster-host publisher, which pods reach the front, the
	// Google API relay and the metadata server through.
	host func() *clusterHost
	// caPEM is the front's CA, which the workers trust.
	caPEM string

	mu      sync.Mutex
	tunnels map[string]*netfwd.Forwarder
	// diskMu orders openDisk and sweepDisks: a disk opened is its
	// cluster's, which sweepDisks's keep then names (#2497).
	diskMu  sync.Mutex
	machine *managedkafka.Machine
	image   string
	dnsDone bool
	// agents are the service agents' metadata hosts' first labels, and
	// their emails (agentMetadataHost).
	agents map[string]string
}

func newManagedKafkaProvisioner(cfg config.Config, bg context.Context) *managedKafkaProvisioner {
	return &managedKafkaProvisioner{cfg: cfg, bg: bg, tunnels: map[string]*netfwd.Forwarder{},
		installer: &components.Installer{Kubeconfig: cfg.KubeconfigPath(), Namespace: cfg.Cluster.Namespace, Instance: cfg.Name}}
}

// managedKafkaReadyTimeout bounds the brokers' rollout, which pulls the
// image the first time.
const managedKafkaReadyTimeout = 6 * time.Minute

// waitCluster returns once the instance's cluster answers, so its brokers
// can be applied.
func (p *managedKafkaProvisioner) waitCluster(ctx context.Context) bool {
	t := time.NewTicker(time.Second)
	defer t.Stop()
	for {
		if _, err := p.installer.Kubectl(ctx, "get", "namespace", p.cfg.Cluster.Namespace, "-o", "name"); err == nil {
			return true
		}
		select {
		case <-ctx.Done():
			return false
		case <-t.C:
		}
	}
}

// machineSize is the Docker the cluster runs on, read once: the brokers'
// containers are fitted to it (managedkafka.LocalSize).
func (p *managedKafkaProvisioner) machineSize(ctx context.Context) managedkafka.Machine {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.machine != nil {
		return *p.machine
	}
	m := managedkafka.Machine{}
	if out, err := exec.CommandContext(ctx, "docker", "info", "--format", "{{.MemTotal}} {{.NCPU}}").Output(); err == nil {
		if f := strings.Fields(string(out)); len(f) == 2 {
			m.MemoryBytes, _ = strconv.ParseInt(f[0], 10, 64)
			m.CPUs, _ = strconv.Atoi(f[1])
		}
	}
	p.machine = &m
	return m
}

// broker is broker n's backend at spec's size.
func (p *managedKafkaProvisioner) broker(ctx context.Context, spec managedkafka.Spec, n int) components.Backend {
	mem, cpu := managedkafka.LocalSize(spec, p.machineSize(ctx))
	return components.KafkaBroker(components.KafkaBrokerSettings{
		Name: spec.BrokerName(n), Name0: spec.BrokerName(0), Namespace: p.cfg.Cluster.Namespace, NodeID: n,
		ClusterID: spec.KafkaClusterID,
		// Google's names at Google's port: the host's clients dial every
		// name at the front, and pods resolve them to it (ensureDNS).
		Advertised:     net.JoinHostPort(spec.BrokerHost(n), strconv.Itoa(components.KafkaAdvertisedPort)),
		AdvertisedMTLS: net.JoinHostPort(spec.BrokerHost(n), strconv.Itoa(components.KafkaAdvertisedMTLSPort)),
		MappingRules:   spec.MappingRules,
		Rack:           spec.Racks[n], AdminSecret: spec.AdminSecret, Agent: spec.Agent, MemoryMiB: mem, MilliCPU: cpu,
	})
}

// tunnel (re)opens the tunnel to a server's port and answers its host
// address.
func (p *managedKafkaProvisioner) tunnel(ctx context.Context, name string, port int) (string, error) {
	return p.tunnelAs(ctx, name, name, port)
}

// tunnelAs (re)opens the tunnel key to a server's port.
func (p *managedKafkaProvisioner) tunnelAs(ctx context.Context, key, name string, port int) (string, error) {
	p.mu.Lock()
	old := p.tunnels[key]
	delete(p.tunnels, key)
	p.mu.Unlock()
	if old != nil {
		_ = old.Stop(ctx)
	}
	f := netfwd.New(netfwd.Target{Name: name, Namespace: p.cfg.Cluster.Namespace, ServicePort: port},
		p.cfg.KubeconfigPath(), p.cfg.BindAddress)
	if err := f.Start(p.bg); err != nil {
		return "", fmt.Errorf("tunnel to %s:%d: %w", name, port, err)
	}
	p.mu.Lock()
	p.tunnels[key] = f
	p.mu.Unlock()
	return f.HostAddr(), nil
}

func (p *managedKafkaProvisioner) dropTunnel(ctx context.Context, name string) {
	p.mu.Lock()
	f := p.tunnels[name]
	delete(p.tunnels, name)
	p.mu.Unlock()
	if f != nil {
		_ = f.Stop(ctx)
	}
}

// Provision applies the brokers, waits for their rollout, and opens their
// tunnels.
func (p *managedKafkaProvisioner) Provision(ctx context.Context, spec managedkafka.Spec) ([]string, string, error) {
	if !p.waitCluster(ctx) {
		return nil, "", ctx.Err()
	}
	p.ensureDNS(ctx)
	var backends []components.Backend
	for i := 0; i < spec.Count(); i++ {
		b, err := p.brokerOnDisk(ctx, spec, i)
		if err != nil {
			return nil, "", err
		}
		backends = append(backends, b)
	}
	if err := p.installer.InstallBackends(ctx, backends, managedKafkaReadyTimeout); err != nil {
		return nil, "", err
	}
	addrs := make([]string, len(backends))
	for i, b := range backends {
		p.dropTunnel(ctx, b.Name+mtlsTunnelSuffix)
		a, err := p.tunnel(ctx, b.Name, components.KafkaClientPort)
		if err != nil {
			return nil, "", err
		}
		addrs[i] = a
	}
	return addrs, components.ManagedKafkaVersion, nil
}

// Roll applies broker n alone at spec's size, waits for its rollout (the
// Deployment's Recreate strategy restarts it on its volume), and reopens
// its tunnel.
func (p *managedKafkaProvisioner) Roll(ctx context.Context, spec managedkafka.Spec, n int) (string, error) {
	if !p.waitCluster(ctx) {
		return "", ctx.Err()
	}
	b, err := p.brokerOnDisk(ctx, spec, n)
	if err != nil {
		return "", err
	}
	if err := p.installer.InstallBackends(ctx, []components.Backend{b}, managedKafkaReadyTimeout); err != nil {
		return "", err
	}
	p.dropTunnel(ctx, b.Name+mtlsTunnelSuffix)
	return p.tunnel(ctx, b.Name, components.KafkaClientPort)
}

// mtlsTunnelSuffix names a broker's MTLS listener's tunnel.
const mtlsTunnelSuffix = "/mtls"

// MTLSAddr opens (once, or again when fresh) the tunnel to broker n's MTLS
// listener, which the front's mTLS listener carries clients to.
func (p *managedKafkaProvisioner) MTLSAddr(ctx context.Context, spec managedkafka.Spec, n int, fresh bool) (string, error) {
	name := spec.BrokerName(n)
	p.mu.Lock()
	f := p.tunnels[name+mtlsTunnelSuffix]
	p.mu.Unlock()
	if f != nil && !fresh {
		return f.HostAddr(), nil
	}
	return p.tunnelAs(ctx, name+mtlsTunnelSuffix, name, components.KafkaMTLSPort)
}

// Remove deletes the brokers, their Services and volumes.
func (p *managedKafkaProvisioner) Remove(ctx context.Context, spec managedkafka.Spec) error {
	var objects []string
	for i := 0; i < spec.Count(); i++ {
		n := spec.BrokerName(i)
		p.dropTunnel(ctx, n)
		p.dropTunnel(ctx, n+mtlsTunnelSuffix)
		objects = append(objects, "deployment/"+n, "service/"+n, "persistentvolumeclaim/"+n+"-data")
	}
	if !p.waitCluster(ctx) {
		return ctx.Err()
	}
	_, err := p.installer.Kubectl(ctx, append(append([]string{"-n", p.cfg.Cluster.Namespace, "delete"}, objects...),
		"--ignore-not-found", "--wait=false")...)
	if err != nil {
		return err
	}
	if spec.SizedDisk {
		for i := 0; i < spec.Count(); i++ {
			if err := p.removeDisk(ctx, spec.BrokerName(i)); err != nil {
				return fmt.Errorf("delete broker %d's disk: %w", i, err)
			}
		}
	}
	return nil
}

// brokerOnDisk is broker n's backend on its disk (managedkafkadisk.go),
// mounted first.
func (p *managedKafkaProvisioner) brokerOnDisk(ctx context.Context, spec managedkafka.Spec, n int) (components.Backend, error) {
	b := p.broker(ctx, spec, n)
	dir, err := p.openDisk(ctx, spec, n)
	if err != nil {
		return b, err
	}
	b.HostDataPath = dir
	return b, nil
}

// connectImage builds the workers' image and loads it into the cluster,
// once per run.
func (p *managedKafkaProvisioner) connectImage(ctx context.Context) (string, error) {
	p.mu.Lock()
	img := p.image
	p.mu.Unlock()
	if img != "" {
		return img, nil
	}
	loader := &images.Loader{ClusterName: p.cfg.ClusterName(), Runner: images.ExecRunner{}}
	arch, err := loader.NodeArchitecture(ctx, p.cfg.KubeconfigPath())
	if err != nil || arch == "" {
		return "", fmt.Errorf("the cluster's node architecture: %v", err)
	}
	// The plugins are kept in the prefetch cache, where `cloudburrow
	// prefetch` stores them too.
	tag, err := kafkaconnectimage.Build(ctx, images.ExecRunner{}, arch, kafkaconnectimage.BuildOptions{
		Cache:       kafkaconnectimage.CacheDir(prefetch.CacheDir(p.cfg.StateDir)),
		Fetch:       kafkaconnectimage.FetchOptions{Options: httpfetch.Options{Logf: log.Printf}},
		BaseArchive: connectBaseArchive(p.cfg.StateDir, arch),
	})
	if err != nil {
		return "", err
	}
	if err := loader.Load(ctx, tag, p.cfg.KubeconfigPath()); err != nil {
		return "", err
	}
	p.mu.Lock()
	p.image = tag
	p.mu.Unlock()
	return tag, nil
}

// published waits for the cluster-host Service: its cluster IP and the
// metadata server's in-cluster address.
func (p *managedKafkaProvisioner) published(ctx context.Context) (ip, metadataHost string, err error) {
	for {
		var h *clusterHost
		if p.host != nil {
			h = p.host()
		}
		if h == nil && p.host == nil {
			return "", "", fmt.Errorf("pods cannot reach this machine: the instance publishes nothing to its cluster")
		}
		if h != nil {
			ip = h.ClusterIP()
			md := h.InCluster("metadata")
			if ip != "" && md != "" && h.InCluster(managedKafkaRelayService) != "" {
				return ip, md, nil
			}
		}
		select {
		case <-ctx.Done():
			return "", "", fmt.Errorf("the %s Service is not published: %w", ClusterHostService, ctx.Err())
		case <-time.After(time.Second):
		}
	}
}

// ProvisionConnect runs a Connect cluster's workers and opens a tunnel to
// worker 0's REST API (any worker forwards to the leader).
func (p *managedKafkaProvisioner) ProvisionConnect(ctx context.Context, spec managedkafka.ConnectSpec) (string, error) {
	if !p.waitCluster(ctx) {
		return "", ctx.Err()
	}
	img, err := p.connectImage(ctx)
	if err != nil {
		return "", fmt.Errorf("the Kafka Connect worker image: %w", err)
	}
	ip, md, err := p.published(ctx)
	if err != nil {
		return "", err
	}
	var brokers []string
	for i := 0; i < spec.Kafka.Count(); i++ {
		brokers = append(brokers, fmt.Sprintf("%s.%s.svc.cluster.local:%d", spec.Kafka.BrokerName(i), p.cfg.Cluster.Namespace, components.KafkaInternalPort))
	}
	// Each worker has its share of the Connect cluster's capacity, as
	// Google's are spread over three zones, fitted to the machine as a
	// broker is: at most 1/16 of its memory (at least 768 MiB) and half its
	// CPUs.
	n := spec.Count()
	mem := int(spec.MemoryBytes>>20) / n
	m := p.machineSize(ctx)
	maxMem := 768
	if c := int(m.MemoryBytes>>20) / 16; c > maxMem {
		maxMem = c
	}
	if mem > maxMem || mem <= 0 {
		mem = maxMem
	}
	if mem < 768 {
		mem = 768
	}
	cpu := int(spec.VCPUMillis) / n
	if m.CPUs > 0 && cpu > m.CPUs*500 {
		cpu = m.CPUs * 500
	}
	// The workers take their tokens as the service agent, as Google's do:
	// a connector signing in to Cloud SQL with IAM authentication signs
	// in as it (#2358 round 4).
	agentMD, err := p.agentMetadataHost(ctx, md, spec.Kafka.Agent)
	if err != nil {
		return "", err
	}
	var workers []components.Backend
	for i := 0; i < n; i++ {
		workers = append(workers, components.KafkaConnectWorker(components.KafkaConnectSettings{
			Name: spec.Server, WorkerName: spec.WorkerName(i), Namespace: p.cfg.Cluster.Namespace, Image: img, Bootstrap: strings.Join(brokers, ","),
			Agent: spec.Kafka.Agent, AgentSecret: spec.Kafka.AgentSecret, GroupID: spec.GroupID, TopicSuffix: spec.TopicSuffix, Config: spec.Config,
			CAPEM: p.caPEM, MetadataHost: agentMD,
			Aliases:     relayAliases(ip),
			SecretFiles: spec.Secrets, MemoryMiB: mem, MilliCPU: cpu,
		}))
	}
	if err := p.installer.InstallBackends(ctx, workers, managedKafkaReadyTimeout); err != nil {
		return "", err
	}
	return p.tunnel(ctx, spec.Server, components.KafkaConnectPort)
}

// relayAliases are the workers' host aliases of the Google API relay at
// ip: one per managedkafka.HostAliasGroups, so that each /etc/hosts line
// is short enough for the image's musl to read whole (#2680).
func relayAliases(ip string) []components.HostAlias {
	var out []components.HostAlias
	for _, g := range managedkafka.HostAliasGroups() {
		out = append(out, components.HostAlias{IP: ip, Hostnames: g})
	}
	return out
}

// RemoveConnect deletes a Connect cluster's worker.
func (p *managedKafkaProvisioner) RemoveConnect(ctx context.Context, spec managedkafka.ConnectSpec) error {
	p.dropTunnel(ctx, spec.Server)
	if !p.waitCluster(ctx) {
		return ctx.Err()
	}
	var objects []string
	for i := 0; i < spec.Count(); i++ {
		objects = append(objects, "deployment/"+spec.WorkerName(i), "service/"+spec.WorkerName(i))
	}
	_, err := p.installer.Kubectl(ctx, append(append([]string{"-n", p.cfg.Cluster.Namespace, "delete"}, objects...),
		"--ignore-not-found", "--wait=false")...)
	return err
}

// tidy removes the brokers and workers no cluster keeps: every one, in
// ephemeral mode, whose clusters went with the last run.
func (p *managedKafkaProvisioner) tidy(ctx context.Context, keep []string) {
	out, err := p.installer.Kubectl(ctx, "-n", p.cfg.Cluster.Namespace, "get", "deployments",
		"-l", "cloudburrow.dev/instance="+p.cfg.Name, "-o", "name")
	if err != nil {
		return
	}
	kept := map[string]bool{}
	for _, k := range keep {
		kept[k] = true
	}
	var objects []string
	for _, line := range strings.Fields(out) {
		name := strings.TrimPrefix(line, "deployment.apps/")
		if kept[name] {
			continue
		}
		switch {
		case strings.HasPrefix(name, managedkafka.ServerPrefix):
			objects = append(objects, "deployment/"+name, "service/"+name, "persistentvolumeclaim/"+name+"-data")
		case strings.HasPrefix(name, managedkafka.ConnectServerPrefix):
			objects = append(objects, "deployment/"+name, "service/"+name)
		}
	}
	if len(objects) > 0 {
		_, _ = p.installer.Kubectl(ctx, append(append([]string{"-n", p.cfg.Cluster.Namespace, "delete"}, objects...),
			"--ignore-not-found", "--wait=false")...)
	}
}

func (p *managedKafkaProvisioner) stopTunnels(ctx context.Context) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for name, f := range p.tunnels {
		_ = f.Stop(ctx)
		delete(p.tunnels, name)
	}
}

// The cluster-host services Managed Service for Apache Kafka publishes:
// the front at Google's port, its mTLS listener at Google's mTLS port, and
// the Google API relay at 443.
const (
	managedKafkaBrokerService = "managedkafka-broker"
	managedKafkaMTLSService   = "managedkafka-mtls"
	managedKafkaRelayService  = "managedkafka-googleapis"
)

// managedKafkaDNSDomain is the domain every name managedKafkaDNSRule
// rewrites is under. The rule sits in the instance's cluster's main
// CoreDNS block, before the forward to Cloud DNS, so a Cloud DNS zone
// under it (each cluster's endpoint names, which Cloud DNS answers a
// connected network's VM with the subnet's address) keeps a server block
// of its own (cluster.InstanceDNSForward, #2989).
const managedKafkaDNSDomain = "cloud.goog."

// managedKafkaDNSRule is the CoreDNS rule that resolves every cluster's
// bootstrap and broker names, *.managedkafka.PROJECT.cloud.goog, to the
// cloudburrow-host Service, whose port 9092 is the front: a pod connects
// to a cluster by the bootstrap address the API answers, as on Google.
func managedKafkaDNSRule(namespace string) string {
	return fmt.Sprintf(`rewrite stop name regex (.+)\.managedkafka\.([^.]+)\.cloud\.goog %s.%s.svc.cluster.local answer auto`,
		ClusterHostService, namespace)
}

// cloudSQLDNSRule resolves every Cloud SQL instance's DNS name,
// INSTANCE.PROJECT.REGION.sql.cloudburrow.internal (connectSettings'
// dnsName), to the cloudburrow-host Service, whose port 3307 is the Cloud
// SQL connector: Managed Kafka Connect's Cloud SQL source reaches its
// instance by that name (#2358 round 4).
func cloudSQLDNSRule(namespace string) string {
	return fmt.Sprintf(`rewrite stop name regex (.+)\.sql\.cloudburrow\.internal %s.%s.svc.cluster.local answer auto`,
		ClusterHostService, namespace)
}

// ensureDNS adds managedKafkaDNSRule and cloudSQLDNSRule to the cluster's CoreDNS Corefile,
// once; CoreDNS's reload plugin applies it within its interval.
func (p *managedKafkaProvisioner) ensureDNS(ctx context.Context) {
	p.mu.Lock()
	done := p.dnsDone
	p.mu.Unlock()
	if done {
		return
	}
	out, err := p.installer.Kubectl(ctx, "-n", "kube-system", "get", "configmap", "coredns", "-o", "jsonpath={.data.Corefile}")
	if err != nil {
		return
	}
	next, changed := withDNSRule(out, managedKafkaDNSRule(p.cfg.Cluster.Namespace))
	next, changedSQL := withDNSRule(next, cloudSQLDNSRule(p.cfg.Cluster.Namespace))
	changed = changed || changedSQL
	if changed {
		patch := fmt.Sprintf(`{"data":{"Corefile":%s}}`, strconv.Quote(next))
		if _, err := p.installer.Kubectl(ctx, "-n", "kube-system", "patch", "configmap", "coredns", "--type", "merge", "-p", patch); err != nil {
			return
		}
		// The reload plugin sees the change only once the kubelet has
		// synced the ConfigMap into CoreDNS's pods, up to a minute or
		// more; a Connect worker started meanwhile cannot resolve its
		// Cloud SQL instance (#2358 round 4). New pods read it at once.
		_ = p.installer.RestartClusterDNS(ctx, 2*time.Minute)
	}
	p.mu.Lock()
	p.dnsDone = true
	p.mu.Unlock()
}

// dnsReady reports whether the cluster's CoreDNS has the rules.
func (p *managedKafkaProvisioner) dnsReady() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.dnsDone
}

// withDNSRule is a Corefile with rule in its first server block, before
// the kubernetes plugin, and whether it changed.
func withDNSRule(corefile, rule string) (string, bool) {
	if strings.Contains(corefile, rule) {
		return corefile, false
	}
	lines := strings.Split(corefile, "\n")
	for i, l := range lines {
		t := strings.TrimSpace(l)
		if strings.HasPrefix(t, "kubernetes ") {
			indent := l[:len(l)-len(strings.TrimLeft(l, " \t"))]
			out := append(append(append([]string{}, lines[:i]...), indent+rule), lines[i:]...)
			return strings.Join(out, "\n"), true
		}
	}
	return corefile, false
}

// labelManagedKafkaAgent marks a service agent's metadata alias Service;
// annManagedKafkaAgent names its account.
const (
	labelManagedKafkaAgent = "managedkafka.cloudburrow.dev/metadata-alias"
	annManagedKafkaAgent   = "managedkafka.cloudburrow.dev/service-account"
)

// agentMetadataHost is the metadata server, at md (host:port), under a name
// of email's: an ExternalName Service, cloudburrow-sa-<hash>, in the
// instance's namespace, whose name the metadata server resolves to email
// (metadataAccount), as Cloud Run's workloads reach it (#1388). With no
// email, md is answered unchanged.
func (p *managedKafkaProvisioner) agentMetadataHost(ctx context.Context, md, email string) (string, error) {
	host, port, err := net.SplitHostPort(md)
	if email == "" || err != nil {
		return md, nil
	}
	label := metadata.AccountHostLabel(email)
	ns := p.cfg.Cluster.Namespace
	manifest := fmt.Sprintf(`apiVersion: v1
kind: Service
metadata:
  name: %s
  namespace: %s
  labels:
    %s: %q
    %s: "true"
  annotations:
    %s: %q
spec:
  type: ExternalName
  externalName: %s
`, label, ns, k8s.OwnedLabel, k8s.OwnedValue, labelManagedKafkaAgent, annManagedKafkaAgent, email, host)
	if err := p.installer.Apply(ctx, manifest); err != nil {
		return "", fmt.Errorf("the metadata server's name for %s: %w", email, err)
	}
	p.mu.Lock()
	if p.agents == nil {
		p.agents = map[string]string{}
	}
	p.agents[label] = email
	p.mu.Unlock()
	return net.JoinHostPort(label+"."+ns+".svc.cluster.local", port), nil
}

var _ managedkafka.AgentRemover = (*managedKafkaProvisioner)(nil)

// RemoveAgent deletes email's metadata alias (agentMetadataHost) once no
// Connect cluster runs as it (managedkafka.AgentRemover, #2401): only a
// Service this provisioner made, by its label, never another's of the
// same name.
func (p *managedKafkaProvisioner) RemoveAgent(ctx context.Context, email string) error {
	label := metadata.AccountHostLabel(email)
	p.mu.Lock()
	delete(p.agents, label)
	p.mu.Unlock()
	if !p.waitCluster(ctx) {
		return ctx.Err()
	}
	_, err := p.installer.Kubectl(ctx, "-n", p.cfg.Cluster.Namespace, "delete", "service",
		"-l", labelManagedKafkaAgent+"=true", "--field-selector", "metadata.name="+label,
		"--ignore-not-found", "--wait=false")
	return err
}

// metadataAccount is the service agent a metadata host's first label
// stands for (metadata.AccountResolver). A label this process has not made
// is read from its Service, which a previous run made.
func (p *managedKafkaProvisioner) metadataAccount(label string) (string, bool) {
	if p == nil || !strings.HasPrefix(label, metadata.AccountHostPrefix) {
		return "", false
	}
	p.mu.Lock()
	email, ok := p.agents[label]
	p.mu.Unlock()
	if ok {
		return email, true
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	out, err := p.installer.Kubectl(ctx, "-n", p.cfg.Cluster.Namespace, "get", "service", label, "-o", "json")
	if err != nil {
		return "", false
	}
	var svc struct {
		Metadata struct {
			Annotations map[string]string `json:"annotations"`
			Labels      map[string]string `json:"labels"`
		} `json:"metadata"`
	}
	if json.Unmarshal([]byte(out), &svc) != nil || svc.Metadata.Labels[labelManagedKafkaAgent] != "true" {
		return "", false
	}
	email = svc.Metadata.Annotations[annManagedKafkaAgent]
	if email == "" || metadata.AccountHostLabel(email) != label {
		return "", false
	}
	p.mu.Lock()
	if p.agents == nil {
		p.agents = map[string]string{}
	}
	p.agents[label] = email
	p.mu.Unlock()
	return email, true
}
