package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	runadapter "github.com/cloudburrow/cloudburrow/internal/adapter/run"
	"github.com/cloudburrow/cloudburrow/internal/cluster"
	"github.com/cloudburrow/cloudburrow/internal/components"
	"github.com/cloudburrow/cloudburrow/internal/config"
	"github.com/cloudburrow/cloudburrow/internal/doctor"
	"github.com/cloudburrow/cloudburrow/internal/hostguard"
	"github.com/cloudburrow/cloudburrow/internal/hostrelay"
	"github.com/cloudburrow/cloudburrow/internal/images"
	"github.com/cloudburrow/cloudburrow/internal/k8s"
	"github.com/cloudburrow/cloudburrow/internal/portrange"
	"github.com/cloudburrow/cloudburrow/internal/registry"
	"github.com/cloudburrow/cloudburrow/internal/service/sqladmin"
)

// ClusterHostService is the cluster name pods use for the services this
// process serves (#575). Selector-less: its EndpointSlice points at the
// developer's machine as the cluster sees it.
// hostguard accepts it as a Host on every listener (#676).
const ClusterHostService = hostguard.ClusterHostService

// dockerRunner runs a command and returns its stdout; images.ExecRunner is
// the real one.
type dockerRunner interface {
	Run(ctx context.Context, name string, args ...string) (string, error)
}

// clusterHost publishes the CLI-hosted service APIs and the metadata
// server under one cluster-resolvable name, so a Cloud Run container can
// read a secret, enqueue a task or ask the metadata server for a token.
//
// Before, those ran only on loopback and `up` printed their host address
// as the in-cluster one, which a pod cannot use. The admin/control port is
// never published here (ADR-0004): only service APIs, which are
// unauthenticated by design, and the metadata server.
//
// How the machine is reached depends on the runtime. Docker Desktop
// forwards host.docker.internal to the host's loopback, so the existing
// listeners already serve pods and nothing more is bound. Docker Engine on
// Linux reaches the host only at the kind network's gateway address, so a
// relay listens there for each service and forwards to its loopback
// listener. Either way the Service's EndpointSlice carries that address.
type clusterHost struct {
	cfg config.Config
	// docker runs the docker CLI; kube runs kubectl, through internal/k8s.
	docker   dockerRunner
	kube     k8s.Invoker
	out      io.Writer
	services func() map[string]string // name -> bound loopback address

	// listen and goos are the relay's bind probe and the client's OS, for
	// naming the engine when the gateway is not an address here (#712).
	listen func(network, address string) (net.Listener, error)
	goos   string

	mu      sync.Mutex
	address string
	mode    string
	// ports are each published service's bound port, its Service port
	// (servicePort); targets are the ports its EndpointSlice names, where
	// the cluster reaches it on address: the bound port, or the relay's
	// when that port of the gateway was another socket's (gatewayRelay).
	ports   map[string]int
	targets map[string]int
	relays  []*hostrelay.Relay
	// relayed are the loopback listeners a relay of Start's or Reach's
	// carries, by the address the cluster reaches each at
	// (clusterhostreach.go): one relay per listener.
	relayed map[string]string
	// early and earlyRelay are what Reach discovered before Start
	// (reachAddress), earlyTried when it last tried (#2990).
	early      string
	earlyRelay bool
	earlyTried time.Time
	// clusterIP is the Service's, which a Cloud SQL Auth Proxy dials (#1346).
	clusterIP string
	// serviceIPs are the dedicated services' Services' cluster IPs (#2290).
	serviceIPs map[string]string
}

// clusterServicePort is the Service port of a published service whose
// clients dial a fixed port, where it differs from the bound one: the
// Cloud SQL connectors always dial 3307 (#1346), and the pods' connector
// listener is on a port of its own.
// Managed Service for Apache Kafka's front is at Google's port, 9092, the
// port its brokers advertise, its mTLS listener at 9192 (#2358 round 3),
// and the Google API relay at HTTPS's (#2358).
// AlloyDB's Omni model relay is at HTTPS's too (#2290), on a Service of
// its own (dedicatedHostServices), and so is Cloud Trace's relay for
// Google's name (#2620).
var clusterServicePort = map[string]int{"cloudsql-connector": sqladmin.ConnectorPort,
	managedKafkaBrokerService: components.KafkaAdvertisedPort, managedKafkaMTLSService: components.KafkaAdvertisedMTLSPort,
	managedKafkaRelayService: 443, alloyDBOmniRelayService: 443, traceRelayService: 443,
	// Every *.googleapis.com name a pod asks the cluster's DNS (#2689).
	googleAPIsRelayService: 443}

// dedicatedHostServices are published services with a Service, and so a
// cluster IP, of their own, cloudburrow-host-<name>: a pod's /etc/hosts
// sends Google's names to that IP at port 443, which the cloudburrow-host
// Service gives Managed Kafka Connect's relay (#2290).
var dedicatedHostServices = map[string]bool{alloyDBOmniRelayService: true, traceRelayService: true, googleAPIsRelayService: true}

// traceRelayService is Cloud Trace's relay for Google's name (#2620,
// trace.GoogleRelay), which Cloud Run's Cloud Storage FUSE mounters reach
// cloudtrace.googleapis.com at.
const traceRelayService = "trace-googleapis"

// dedicatedServiceName is a dedicated service's Service.
func dedicatedServiceName(name string) string { return ClusterHostService + "-" + name }

func servicePort(name string, port int) int {
	if p, ok := clusterServicePort[name]; ok {
		return p
	}
	return port
}

func newClusterHost(cfg config.Config, out io.Writer, services func() map[string]string) *clusterHost {
	return &clusterHost{cfg: cfg, docker: images.ExecRunner{}, kube: kubeInvoker, out: out, services: services,
		listen: portrange.Listen, goos: runtime.GOOS}
}

func (h *clusterHost) Name() string { return "cluster-host" }

// InCluster is the address a pod uses for a service, or "" when the
// service is not published.
func (h *clusterHost) InCluster(service string) string {
	if h == nil {
		return ""
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	port, ok := h.ports[service]
	if !ok {
		return ""
	}
	svc := ClusterHostService
	if dedicatedHostServices[service] {
		svc = dedicatedServiceName(service)
	}
	return fmt.Sprintf("%s.%s.svc.cluster.local:%d", svc, h.cfg.Cluster.Namespace, servicePort(service, port))
}

// ServiceIP is a dedicated service's cluster IP (dedicatedHostServices),
// or "" before Start, when it is not published or could not be read.
func (h *clusterHost) ServiceIP(service string) string {
	if h == nil {
		return ""
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.serviceIPs[service]
}

// ClusterIP is the cloudburrow-host Service's cluster IP, or "" before
// Start or when it could not be read.
func (h *clusterHost) ClusterIP() string {
	if h == nil {
		return ""
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.clusterIP
}

// Address is the address pods reach this machine at, or "" before Start.
func (h *clusterHost) Address() string {
	if h == nil {
		return ""
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.address
}

// HostAddr is the address, IP:port, at which a container on the host's
// Docker reaches a published service (#1854): the address pods reach this
// machine at, and the port its EndpointSlice names there (the service's
// bound port, or its relay's when that was taken on the gateway). It is ""
// before Start or for a service not published.
func (h *clusterHost) HostAddr(service string) string {
	if h == nil {
		return ""
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	port, ok := h.targets[service]
	if !ok || h.address == "" {
		return ""
	}
	return net.JoinHostPort(h.address, strconv.Itoa(port))
}

// InClusterAll is every published service's in-cluster address.
func (h *clusterHost) InClusterAll() map[string]string {
	if h == nil {
		return nil
	}
	h.mu.Lock()
	names := make([]string, 0, len(h.ports))
	for n := range h.ports {
		names = append(names, n)
	}
	h.mu.Unlock()
	out := map[string]string{}
	for _, n := range names {
		out[n] = h.InCluster(n)
	}
	return out
}

// discover returns the address pods reach this machine at, and whether the
// CLI must listen there itself.
func (h *clusterHost) discover(ctx context.Context) (address string, relay bool, err error) {
	node := h.cfg.ClusterName() + "-control-plane"
	// On a compute host (#2209) host.docker.internal, where it resolves at
	// all, is that host, not this machine, so the gateway is always used
	// and the name is never looked up. On Docker Engine on this Linux host
	// the name is not defined, and asking for it sent the lookup to the
	// host's upstream DNS server (main run 49154379545), so it is not
	// asked there either.
	if hostrelay.Remote() == nil && !h.engine(ctx).NoHostDockerInternal() {
		if out, err := h.docker.Run(ctx, "docker", "exec", node, "getent", "ahostsv4", "host.docker.internal"); err == nil {
			if f := strings.Fields(out); len(f) > 0 && net.ParseIP(f[0]) != nil {
				return f[0], false, nil
			}
		}
	}
	out, err := h.docker.Run(ctx, "docker", "network", "inspect", "kind",
		"--format", "{{range .IPAM.Config}}{{.Gateway}} {{end}}")
	if err != nil {
		return "", false, fmt.Errorf("find the kind network's gateway: %w", err)
	}
	for _, f := range strings.Fields(out) {
		if ip := net.ParseIP(f); ip != nil && ip.To4() != nil {
			if hostrelay.Remote() != nil {
				// The compute host's gateway (#2209): the SSH connection
				// binds it there, so it is never an address here.
				return f, true, nil
			}
			if err := h.gatewayBindable(ctx, f); err != nil {
				return "", false, err
			}
			return f, true, nil
		}
	}
	return "", false, fmt.Errorf("the kind network has no IPv4 gateway (%q)", strings.TrimSpace(out))
}

// engine is the Docker engine as `docker info` and the client's OS name it,
// or the zero Engine when `docker info` gives no answer.
func (h *clusterHost) engine(ctx context.Context) doctor.Engine {
	out, err := h.docker.Run(ctx, "docker", "info", "--format", "{{json .}}")
	if err != nil {
		return doctor.Engine{}
	}
	var info doctor.DockerInfo
	if json.Unmarshal([]byte(out), &info) != nil {
		return doctor.Engine{}
	}
	return doctor.ClassifyEngine(info, h.goos)
}

// gatewayBindable checks that the relay can listen on the kind gateway
// before anything is bound or applied (#712). On a rootless daemon or a VM
// engine other than Docker Desktop the gateway is an address in a namespace
// or VM, not on this host: binding it failed later as a bare listen error,
// so the failure names the engine and the way round it.
func (h *clusterHost) gatewayBindable(ctx context.Context, gateway string) error {
	ln, err := h.listen("tcp", net.JoinHostPort(gateway, "0"))
	if err == nil {
		return ln.Close()
	}
	engine := "not identified (`docker info` gave no answer)"
	remedy := doctor.HostRelayRemedy(doctor.Engine{})
	if e := h.engine(ctx); e.Kind != "" {
		engine, remedy = e.String(), doctor.HostRelayRemedy(e)
	}
	return fmt.Errorf("pods cannot reach this machine: host.docker.internal does not resolve in the kind node, "+
		"and the kind network's gateway %s is not an address on this host (%v). The Docker engine is %s: %s "+
		"(docs/install.md, Container engines)", gateway, err, engine, remedy)
}

func (h *clusterHost) Start(ctx context.Context) error {
	address, relay, err := h.discover(ctx)
	if err != nil {
		return err
	}
	ports, targets, relayed := map[string]int{}, map[string]int{}, map[string]string{}
	var relays []*hostrelay.Relay
	stop := func() {
		for _, r := range relays {
			_ = r.Close()
		}
	}
	// The relays Reach started before Start (Cloud DNS's, #2990) are kept
	// and used: a service on the same listener gets that relay.
	h.mu.Lock()
	early := h.relays
	for l, at := range h.relayed {
		relayed[l] = at
	}
	h.mu.Unlock()
	services := h.services()
	names := make([]string, 0, len(services))
	for name := range services {
		names = append(names, name)
	}
	// In order, so which of two services sharing a listener starts its
	// relay is not left to the map.
	sort.Strings(names)
	for _, name := range names {
		addr := services[name]
		if addr == "" {
			continue
		}
		_, p, err := net.SplitHostPort(addr)
		if err != nil {
			continue
		}
		port, _ := strconv.Atoi(p)
		if port == 0 {
			continue
		}
		target := port
		if relay {
			// One relay per listener: a second service on the same
			// address uses the first one's, where binding the same
			// gateway port again failed.
			at, ok := relayed[addr]
			if !ok {
				r, a, err := gatewayRelay(ctx, address, addr)
				if err != nil {
					stop()
					return fmt.Errorf("publish %s to the cluster: %w", name, err)
				}
				if r != nil {
					relays = append(relays, r)
				}
				relayed[addr], at = a, a
			}
			_, tp, _ := net.SplitHostPort(at)
			target, _ = strconv.Atoi(tp)
		}
		ports[name], targets[name] = port, target
	}
	// up applies this once: a transient API server or etcd failure runs
	// it again (#3101).
	kube := k8s.NewWith(h.kube, h.cfg.KubeconfigPath(), "", "").WithRetry(k8s.UpBackoff)
	if err := kube.Apply(ctx, clusterHostManifest(h.cfg.Cluster.Namespace, h.cfg.Name, address, ports, targets), k8s.ApplyOptions{}); err != nil {
		stop()
		return fmt.Errorf("apply the %s Service: %w", ClusterHostService, err)
	}
	// Read back for the Cloud SQL connector's address (#1346) and Managed
	// Kafka Connect's workers' host aliases (#2358); a failure leaves those
	// refused, and nothing else.
	clusterIP := ""
	_, sqlConn := ports["cloudsql-connector"]
	_, kafkaRelay := ports[managedKafkaRelayService]
	if sqlConn || kafkaRelay {
		if out, err := kube.Do(ctx, "", "get", "service", ClusterHostService, "-n", h.cfg.Cluster.Namespace,
			"-o", "jsonpath={.spec.clusterIP}"); err == nil && net.ParseIP(strings.TrimSpace(out)) != nil {
			clusterIP = strings.TrimSpace(out)
		}
	}
	// The dedicated services' cluster IPs, for the pods' host aliases
	// (#2290).
	serviceIPs := map[string]string{}
	for name := range ports {
		if !dedicatedHostServices[name] {
			continue
		}
		if out, err := kube.Do(ctx, "", "get", "service", dedicatedServiceName(name), "-n", h.cfg.Cluster.Namespace,
			"-o", "jsonpath={.spec.clusterIP}"); err == nil && net.ParseIP(strings.TrimSpace(out)) != nil {
			serviceIPs[name] = strings.TrimSpace(out)
		}
	}
	// Artifact Registry's Docker registry (#1383) is served on the Run
	// port; each node's containerd is pointed at it for every region's
	// {region}-docker.pkg.dev, so a revision pulls a pushed image there and
	// never from Google.
	if p, ok := ports["run"]; ok {
		if err := h.registryMirror(ctx, net.JoinHostPort(address, strconv.Itoa(p))); err != nil {
			fmt.Fprintf(h.out, "  warning: Cloud Run cannot pull Artifact Registry images: %v\n", err)
		}
	}
	mode := "host.docker.internal"
	if relay {
		mode = "a relay on the kind network gateway"
		if hostrelay.Remote() != nil {
			mode = "reverse SSH forwards on the compute host's kind network gateway"
		}
	}
	h.mu.Lock()
	// Reach may have started another relay meanwhile: every one is kept,
	// for Stop.
	for _, r := range h.relays[len(early):] {
		relays = append(relays, r)
	}
	for l, at := range h.relayed {
		if _, ok := relayed[l]; !ok {
			relayed[l] = at
		}
	}
	h.address, h.mode, h.ports, h.targets, h.relays, h.relayed, h.clusterIP, h.serviceIPs =
		address, mode, ports, targets, append(append([]*hostrelay.Relay{}, early...), relays...), relayed, clusterIP, serviceIPs
	h.mu.Unlock()
	names = names[:0]
	for n := range ports {
		names = append(names, n)
	}
	sort.Strings(names)
	// ADR-0004: relaxing loopback for the container network is announced.
	fmt.Fprintf(h.out, "  pods reach %s at %s.%s.svc.cluster.local (%s, via %s); admin is not published\n",
		strings.Join(names, ", "), ClusterHostService, h.cfg.Cluster.Namespace, address, mode)
	return nil
}

func (h *clusterHost) Stop(context.Context) error {
	h.mu.Lock()
	relays := h.relays
	h.relays, h.relayed = nil, nil
	h.mu.Unlock()
	for _, r := range relays {
		_ = r.Close()
	}
	return nil
}

// gatewayRelay starts the relay that publishes the listener at target on
// the kind gateway address, and returns it with the address it listens on.
//
// It listens at target's own port where it can, as it always has. Where
// that port of the gateway is another socket's already, it takes a port
// of the instance's range instead: a relay listening on the gateway at a
// port the OS or the range chose (the metadata server's, the image
// mirror's) is free to hold any port, the same as some loopback listener
// of this process's, since the two addresses differ, and the relay at the
// listener's port then failed `up` with "address already in use" (main
// run 49165304090: the metadata server's relay held 172.18.0.1:41533, the
// TimesFM broker 127.0.0.1:41533). The caller names the relay's port in
// the EndpointSlice, with the bound one as the Service's port, so a pod
// dials what it did.
//
// A listener on the unspecified address already listens on the gateway:
// no relay is started (nil) and its own port is returned, since binding
// the gateway at that port could only fail.
func gatewayRelay(ctx context.Context, address, target string) (*hostrelay.Relay, string, error) {
	host, port, err := net.SplitHostPort(target)
	if err != nil {
		return nil, "", err
	}
	if ip := net.ParseIP(host); ip != nil && ip.IsUnspecified() && hostrelay.Remote() == nil {
		return nil, net.JoinHostPort(address, port), nil
	}
	r := &hostrelay.Relay{Listen: net.JoinHostPort(address, port), Target: target}
	err = r.Start(ctx)
	if err != nil && hostrelay.Remote() == nil && errors.Is(err, syscall.EADDRINUSE) {
		r = &hostrelay.Relay{Listen: net.JoinHostPort(address, "0"), Target: target}
		err = r.Start(ctx)
	}
	if err != nil {
		return nil, "", err
	}
	at := r.Addr()
	if _, p, perr := net.SplitHostPort(at); perr == nil {
		at = net.JoinHostPort(address, p)
	}
	return r, at, nil
}

// clusterHostManifest is the selector-less Service and its EndpointSlice,
// and each dedicated service's (dedicatedHostServices). ports are the
// services' bound ports, targets the ports their EndpointSlices name
// (clusterHost.targets); a service missing from targets is at its bound
// port.
func clusterHostManifest(namespace, instance, address string, ports, targets map[string]int) string {
	names := make([]string, 0, len(ports))
	var dedicated []string
	for n := range ports {
		if dedicatedHostServices[n] {
			dedicated = append(dedicated, n)
		} else {
			names = append(names, n)
		}
	}
	sort.Strings(names)
	sort.Strings(dedicated)
	var out []string
	if len(names) > 0 {
		out = append(out, hostServiceManifest(ClusterHostService, namespace, instance, address, names, ports, targets))
	}
	for _, n := range dedicated {
		out = append(out, hostServiceManifest(dedicatedServiceName(n), namespace, instance, address, []string{n}, ports, targets))
	}
	return strings.Join(out, "---\n")
}

// hostServiceManifest is one selector-less Service of names, and its
// EndpointSlice.
func hostServiceManifest(service, namespace, instance, address string, names []string, ports, targets map[string]int) string {
	var svc, eps strings.Builder
	extra := ""
	for _, n := range names {
		target, ok := targets[n]
		if !ok {
			target = ports[n]
		}
		fmt.Fprintf(&svc, "    - name: %s\n      port: %d\n      targetPort: %d\n      protocol: TCP\n", n, servicePort(n, ports[n]), target)
		fmt.Fprintf(&eps, "  - name: %s\n    port: %d\n    protocol: TCP\n", n, target)
		if n == googleAPIsRelayService {
			// The Private Google Access addresses, which a private zone
			// for googleapis.com answers with, reach the relay as on
			// Google they reach Google's front ends, at HTTPS's port
			// and HTTP's (#2689, cluster.PrivateGoogleAccessIPs).
			fmt.Fprintf(&svc, "    - name: %s-http\n      port: 80\n      targetPort: %d\n      protocol: TCP\n", n, target)
			fmt.Fprintf(&eps, "  - name: %s-http\n    port: %d\n    protocol: TCP\n", n, target)
			q := make([]string, len(cluster.PrivateGoogleAccessIPs))
			for i, ip := range cluster.PrivateGoogleAccessIPs {
				q[i] = strconv.Quote(ip)
			}
			extra = "  externalIPs: [" + strings.Join(q, ", ") + "]\n"
		}
	}
	return fmt.Sprintf(`apiVersion: v1
kind: Service
metadata:
  name: %[1]s
  namespace: %[2]s
  labels:
    cloudburrow.dev/owned: "true"
    cloudburrow.dev/instance: %[3]q
spec:
%[7]s  ports:
%[5]s---
apiVersion: discovery.k8s.io/v1
kind: EndpointSlice
metadata:
  name: %[1]s
  namespace: %[2]s
  labels:
    kubernetes.io/service-name: %[1]s
    endpointslice.kubernetes.io/managed-by: cloudburrow.dev
    cloudburrow.dev/owned: "true"
    cloudburrow.dev/instance: %[3]q
addressType: IPv4
endpoints:
  - addresses: [%[4]q]
ports:
%[6]s`, service, namespace, instance, address, svc.String(), eps.String(), extra)
}

// registryMirrorHosts is the containerd hosts.toml that sends a pull from
// one {region}-docker.pkg.dev to this instance's registry at addr: as its
// server, so a failed pull never falls back to Google, and as a mirror, so
// containerd names the registry it was asked for in the ns parameter. Its
// header gives every pull the node pull key (registry.NodePullHeader), the
// credential that makes it the cluster's own pull (#3413): a request
// without it is anonymous.
func registryMirrorHosts(addr string) string {
	s := fmt.Sprintf("server = \"http://%s\"\n\n[host.\"http://%s\"]\n  capabilities = [\"pull\", \"resolve\"]\n", addr, addr)
	if key := registry.NodePullKey(); key != "" {
		s += fmt.Sprintf("  [host.\"http://%s\".header]\n    %s = [%q]\n", addr, registry.NodePullHeader, key)
	}
	return s
}

// registryMirror writes registryMirrorHosts into every node's
// /etc/containerd/certs.d, the registry configuration directory containerd
// reads on each pull, for every location Artifact Registry serves: the
// regions and the us, europe and asia multi-regions, whose hosts are
// Google's prebuilt prediction containers' (#1940), so a pull of one is
// answered by this instance's registry and never goes to Google.
func (h *clusterHost) registryMirror(ctx context.Context, addr string) error {
	out, err := h.docker.Run(ctx, "kind", "get", "nodes", "--name", h.cfg.ClusterName())
	if err != nil {
		return err
	}
	var script strings.Builder
	script.WriteString("set -e\n")
	for _, r := range runadapter.ArtifactRegistryLocations {
		dir := "/etc/containerd/certs.d/" + r + "-docker.pkg.dev"
		fmt.Fprintf(&script, "mkdir -p %s && printf '%%s' '%s' > %s/hosts.toml\n", dir, registryMirrorHosts(addr), dir)
	}
	for _, node := range strings.Fields(out) {
		if _, err := h.docker.Run(ctx, "docker", "exec", node, "sh", "-c", script.String()); err != nil {
			return fmt.Errorf("configure %s's registry mirror: %w", node, err)
		}
	}
	return nil
}
