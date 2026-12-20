package cluster

import (
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/cloudburrow/cloudburrow/internal/portrange"
)

// PortMapping publishes a node port on a host port.
//
// This is the only way a browser can open a Cloud Run URL: the tunnels used
// for the SDK endpoints are `kubectl port-forward`, which cannot serve a
// gateway that routes by Host header for arbitrary services.
type PortMapping struct {
	// HostPort is the port published on the host. It must be concrete: kind
	// cannot be asked to choose one and report it back.
	HostPort int
	// NodePort is the NodePort inside the cluster.
	NodePort int
	// ListenAddress is the host address to bind. Empty means 127.0.0.1, which
	// keeps the gateway off the LAN.
	ListenAddress string
	// Protocol is TCP when empty.
	Protocol string
}

// ConfigFileName is the kind configuration CloudBurrow generates.
const ConfigFileName = "kind.yaml"

// kubeadmPatches start the controller manager and the scheduler without
// leader election (#1610), and set the kubelet's
// imagePullCredentialsVerificationPolicy to NeverVerify.
//
// The kubelet (v1.36 in kind v0.33, KubeletEnsureSecretPulledImages) records
// each image it pulls by image ID, with the repository it pulled it from.
// An image with such a record is then usable under no other name until
// the kubelet has re-verified it by pulling, and a pod that names it with
// imagePullPolicy Never fails with ErrImageNeverPull ("is not present
// with pull policy of Never") while the node holds it. So one build both
// pushed to Artifact Registry and pulled from there, and loaded into the
// cluster as dev.local/... (a build of this instance is both, as is a
// user's image they kind-load and push), stopped running as dev.local
// once a revision had pulled its Artifact Registry name (run 44709318191).
// The cluster has one tenant, the developer, so there are no other pods
// whose credentials the check protects; NeverVerify is the kubelet's
// behaviour before the check.
//
// Leader election: the cluster has one control-plane node, so there is
// nothing to elect; and a restarted one waited out its own lease from
// before the stop, about 20 s in which no Deployment made a pod and no pod
// was scheduled. The controller manager's list is the whole list, since
// kind replaces it: enable-hostpath-provisioner is the one kind sets.
//
// The ClusterConfiguration is patched twice, once per kubeadm API version
// kind may generate: kind v0.33 writes v1beta4 for Kubernetes 1.36 and
// later and v1beta3 (whose extraArgs are a map, merged into kind's own)
// for 1.23 to 1.35, and applies only the patch whose apiVersion and kind
// match its document. A v1beta4 patch alone left a 1.35 Kubernetes Engine
// cluster (GKEPreviousNodeImage) with none of these arguments, nor the
// controller manager's node IPAM off (#2794): its node-ipam controller
// then refused the control plane's pod range, outside the cluster's
// (gkemaxpods.go), the controller manager ran no controllers, the
// bootstrap signer never signed cluster-info, and no node joined.
const kubeadmPatches = `kubeadmConfigPatches:
  - |
    apiVersion: kubeadm.k8s.io/v1beta4
    kind: ClusterConfiguration
    controllerManager:
      extraArgs:
        - name: enable-hostpath-provisioner
          value: "true"
        - name: leader-elect
          value: "false"
    scheduler:
      extraArgs:
        - name: leader-elect
          value: "false"
  - |
    apiVersion: kubeadm.k8s.io/v1beta3
    kind: ClusterConfiguration
    controllerManager:
      extraArgs:
        enable-hostpath-provisioner: "true"
        leader-elect: "false"
    scheduler:
      extraArgs:
        leader-elect: "false"
  - |
    apiVersion: kubelet.config.k8s.io/v1beta1
    kind: KubeletConfiguration
    imagePullCredentialsVerificationPolicy: NeverVerify
`

// controllerManagerV4 and controllerManagerV3 start the controller
// manager's arguments in kubeadmPatches' v1beta4 and v1beta3 patches.
const (
	controllerManagerV4 = "    apiVersion: kubeadm.k8s.io/v1beta4\n    kind: ClusterConfiguration\n    controllerManager:\n      extraArgs:\n"
	controllerManagerV3 = "    apiVersion: kubeadm.k8s.io/v1beta3\n    kind: ClusterConfiguration\n    controllerManager:\n      extraArgs:\n"
)

// withControllerManagerArg is cfg with the controller manager's argument
// name=value in both of its ClusterConfiguration patches (kubeadmPatches),
// so a cluster of every Kubernetes version kind makes gets it (#2794).
func withControllerManagerArg(cfg, name, value string) string {
	cfg = strings.Replace(cfg, controllerManagerV4, controllerManagerV4+"        - name: "+name+"\n          value: "+strconv.Quote(value)+"\n", 1)
	return strings.Replace(cfg, controllerManagerV3, controllerManagerV3+"        "+name+": "+strconv.Quote(value)+"\n", 1)
}

// RenderConfig produces a kind cluster configuration.
//
// Only the mappings are configurable. The node image is passed to `kind
// create` as a flag and is deliberately not duplicated here, so there is one
// place it can be wrong.
func RenderConfig(mappings []PortMapping) string {
	var b strings.Builder
	b.WriteString("# Generated by CloudBurrow. Edits are overwritten on the next `up`.\n")
	b.WriteString("#\n")
	b.WriteString("# extraPortMappings are applied only when the cluster is created. Changing\n")
	b.WriteString("# them requires `cloudburrow delete` followed by `cloudburrow up`.\n")
	b.WriteString("apiVersion: kind.x-k8s.io/v1alpha4\n")
	b.WriteString("kind: Cluster\n")
	b.WriteString(kubeadmPatches)
	b.WriteString("nodes:\n")
	b.WriteString("  - role: control-plane\n")
	if len(mappings) == 0 {
		return b.String()
	}
	b.WriteString("    extraPortMappings:\n")
	for _, m := range mappings {
		listen := m.ListenAddress
		if listen == "" {
			listen = "127.0.0.1"
		}
		proto := m.Protocol
		if proto == "" {
			proto = "TCP"
		}
		fmt.Fprintf(&b, "      - containerPort: %d\n", m.NodePort)
		fmt.Fprintf(&b, "        hostPort: %d\n", m.HostPort)
		fmt.Fprintf(&b, "        listenAddress: %q\n", listen)
		fmt.Fprintf(&b, "        protocol: %s\n", proto)
	}
	return b.String()
}

// WriteConfig writes a kind configuration into dir and returns its path.
//
// It is written beside the kubeconfig rather than into a temporary file so
// that a developer debugging a cluster can see exactly what created it.
func WriteConfig(dir string, mappings []PortMapping) (string, error) {
	return WriteConfigPods(dir, mappings, "")
}

// WriteConfigPods is WriteConfig with the cluster's pod range, kind's
// networking.podSubnet (kind's own 10.244.0.0/16 when empty): a
// Kubernetes Engine cluster's cluster_ipv4_cidr (#2365).
func WriteConfigPods(dir string, mappings []PortMapping, podSubnet string) (string, error) {
	return WriteConfigOptions(dir, ConfigOptions{Mappings: mappings, PodSubnet: podSubnet})
}

// DualStackServiceSubnet is a dual-stack kind cluster's Service ranges:
// kind's own defaults, IPv4 first.
const DualStackServiceSubnet = "10.96.0.0/16,fd00:10:96::/112"

// nodeMaskIPv6 is the IPv6 pod range's per-node prefix length when
// kind's own (/64) does not fit in it (a range longer than /64): 16 bits
// longer, the most the controller manager allows (a /112 of a /96,
// #2481); 0 when kind's fits.
func nodeMaskIPv6(cidr string) int {
	p, err := netip.ParsePrefix(cidr)
	if err != nil || !p.Addr().Is6() || p.Bits() <= 64 {
		return 0
	}
	return min(p.Bits()+16, 128)
}

// ConfigOptions are a kind configuration's settings.
type ConfigOptions struct {
	Mappings []PortMapping
	// PodSubnet is networking.podSubnet, kind's own when empty.
	PodSubnet string
	// ServiceSubnet is networking.serviceSubnet's IPv4 range, kind's own
	// (10.96.0.0/16) when empty: a Kubernetes Engine cluster's
	// servicesIpv4Cidr (#2546).
	ServiceSubnet string
	// ServiceSubnetIPv6 is a dual-stack cluster's Services' IPv6 range
	// (#2483, GKE's /112 of 2600:2d00:0:4::/64), kind's own when empty.
	ServiceSubnetIPv6 string
	// NodePodRanges is a cluster whose nodes CloudBurrow gives their pod
	// ranges: the controller manager's node IPAM off. A dual-stack
	// cluster's IPv6 pod range is then the subnet's /64 (gkenodeipv6.go,
	// #2485); an IPv4 cluster's nodes take ranges sized by their pools'
	// maximum pods per node (gkemaxpods.go, #2575).
	NodePodRanges bool
	// GPUs mounts /dev/null at GPUDevicesMount in the node, which gives
	// it every GPU of a host whose NVIDIA runtime reads
	// NVIDIA_VISIBLE_DEVICES from volume mounts (#2209 round 8, gpu.go).
	GPUs bool
	// APIPortEachStart is, for an instance with no port range (#2376),
	// an API server host port Docker chooses each time the node starts
	// (kind's apiServerPort -1), rather than one kind picks once, at
	// create, and Docker then binds at every start. A stopped node's
	// port is free, and any listener on the machine can take it before
	// the node starts again: `docker start` then fails with "address
	// already in use" and the instance cannot restart (main run
	// 50653369764, emulators 1/14: 127.0.0.1:41181, #3270). Docker
	// chooses a free port at each start, and the cluster's kubeconfig
	// is exported again after every start (Ensure). With a range, the
	// port is the range's, chosen once and claimed by each `up`
	// (claimClusterAPIPort), so nothing of the instance takes it.
	APIPortEachStart bool
}

// apiPortEachStart is kind's apiServerPort that leaves the choice of the
// host port to Docker, at each start of the node.
const apiPortEachStart = -1

// WithGPUMount is a rendered configuration whose control-plane node
// mounts /dev/null at GPUDevicesMount, as NVIDIA's nvkind does.
func WithGPUMount(cfg string) string {
	return strings.Replace(cfg, "  - role: control-plane\n",
		"  - role: control-plane\n    extraMounts:\n      - hostPath: /dev/null\n        containerPath: "+GPUDevicesMount+"\n", 1)
}

// WriteConfigOptions writes a kind configuration into dir and returns its
// path.
func WriteConfigOptions(dir string, o ConfigOptions) (string, error) {
	mappings, podSubnet := o.Mappings, o.PodSubnet
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", fmt.Errorf("create cluster config directory: %w", err)
	}
	path := filepath.Join(dir, ConfigFileName)
	mappings, apiPort, err := confineMappings(mappings)
	if err != nil {
		return "", err
	}
	cfg := RenderConfig(mappings)
	if o.GPUs {
		cfg = WithGPUMount(cfg)
	}
	var networking string
	if v4, v6, ok := strings.Cut(podSubnet, ","); ok && o.NodePodRanges && strings.Contains(v6, ":") {
		podSubnet = v4 + "," + subnet64(v6)
	}
	if podSubnet != "" {
		networking += "  podSubnet: \"" + podSubnet + "\"\n"
		if v4, v6, ok := strings.Cut(podSubnet, ","); ok && strings.Contains(v6, ":") && !strings.Contains(v4, ":") {
			// An IPv4 and an IPv6 pod range: a dual-stack cluster
			// (#2426), its Services' ranges kind's own two.
			v4s, v6s, _ := strings.Cut(DualStackServiceSubnet, ",")
			if o.ServiceSubnet != "" {
				v4s = o.ServiceSubnet
			}
			if o.ServiceSubnetIPv6 != "" {
				v6s = o.ServiceSubnetIPv6
			}
			svc := v4s + "," + v6s
			networking += "  ipFamily: dual\n  serviceSubnet: \"" + svc + "\"\n"
			if o.NodePodRanges {
				cfg = withControllerManagerArg(cfg, "allocate-node-cidrs", "false")
			} else if m := nodeMaskIPv6(v6); m != 0 {
				// A /96 of the subnet's range (#2481): each node a /112
				// of it, as GKE gives each node's pods a /112.
				cfg = withControllerManagerArg(cfg, "node-cidr-mask-size-ipv6", strconv.Itoa(m))
			}
		}
	}
	if _, _, dual := strings.Cut(podSubnet, ","); o.NodePodRanges && podSubnet != "" && !dual && !strings.Contains(podSubnet, ":") {
		// An IPv4 cluster whose nodes CloudBurrow gives their ranges
		// (#2575).
		cfg = withControllerManagerArg(cfg, "allocate-node-cidrs", "false")
	}
	if o.ServiceSubnet != "" && !strings.Contains(networking, "serviceSubnet:") {
		// A single-stack cluster's Services' range (#2546).
		networking += "  serviceSubnet: \"" + o.ServiceSubnet + "\"\n"
	}
	if apiPort == 0 && o.APIPortEachStart {
		apiPort = apiPortEachStart
	}
	if apiPort != 0 {
		networking += fmt.Sprintf("  apiServerAddress: \"127.0.0.1\"\n  apiServerPort: %d\n", apiPort)
	}
	if networking != "" {
		cfg = strings.Replace(cfg, "nodes:\n", "networking:\n"+networking+"nodes:\n", 1)
	}
	if err := os.WriteFile(path, []byte(cfg), 0o644); err != nil {
		return "", fmt.Errorf("write cluster config: %w", err)
	}
	return path, nil
}

// addCertSANs adds addresses to the API server certificate of the kind
// configuration at path: kubeadm's apiServer.certSANs (#2365).
func addCertSANs(path string, sans []string) error {
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	var l []string
	for _, s := range sans {
		l = append(l, fmt.Sprintf("%q", s))
	}
	// Both ClusterConfiguration patches (kubeadmPatches, #2794).
	cfg := strings.ReplaceAll(string(b), "    kind: ClusterConfiguration\n", "    kind: ClusterConfiguration\n    apiServer:\n      certSANs: ["+strings.Join(l, ", ")+"]\n")
	return os.WriteFile(path, []byte(cfg), 0o644)
}

// confineMappings takes, when the instance has a port range (#2376), the
// host ports kind would otherwise leave to Docker from it: the API
// server's, returned as apiPort, and each mapping's HostPort 0. Docker
// chose them from the OS's ephemeral range, outside the instance's. With
// no range, mappings are returned as they are and apiPort is 0.
func confineMappings(mappings []PortMapping) ([]PortMapping, int, error) {
	if _, ok := portrange.Current(); !ok {
		return mappings, 0, nil
	}
	out := append([]PortMapping(nil), mappings...)
	var picked []int
	for i := range out {
		if out[i].HostPort != 0 {
			continue
		}
		listen := out[i].ListenAddress
		if listen == "" {
			listen = "127.0.0.1"
		}
		p, err := portrange.Pick(listen)
		if err != nil {
			portrange.FreeAll(picked)
			return nil, 0, fmt.Errorf("a host port for node port %d: %w", out[i].NodePort, err)
		}
		out[i].HostPort = p
		picked = append(picked, p)
	}
	api, err := portrange.Pick("127.0.0.1")
	if err != nil {
		portrange.FreeAll(picked)
		return nil, 0, fmt.Errorf("a host port for the cluster's API server: %w", err)
	}
	return out, api, nil
}

var configPortRE = regexp.MustCompile(`(?m)^\s*(?:apiServerPort|hostPort): (\d+)\s*$`)

// ConfigPorts are the host ports the kind configuration in dir publishes:
// its API server's and every mapping's; nil when there is none.
func ConfigPorts(dir string) []int {
	b, err := os.ReadFile(filepath.Join(dir, ConfigFileName))
	if err != nil {
		return nil
	}
	var out []int
	for _, m := range configPortRE.FindAllStringSubmatch(string(b), -1) {
		if p, err := strconv.Atoi(m[1]); err == nil && p > 0 {
			out = append(out, p)
		}
	}
	return out
}
