package cluster

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/portrange"
)

// GKE makes the local clusters behind the Kubernetes Engine API (#1913):
// each cluster is a kind cluster of its own, made the way the instance's is,
// and each node pool node a kind node of it.
//
// kind makes a cluster's nodes only when it creates the cluster, so the
// control plane is made by `kind create cluster` and every pool node is
// added afterwards the way kind adds its own workers: a container of the
// same node image, on kind's network, with kind's labels (so `kind delete
// cluster` removes it with the rest), which then runs `kubeadm join` with a
// fresh bootstrap token. That one path makes a cluster's first nodes,
// a new node pool's and a resized pool's.
type GKE struct {
	// Dir holds each cluster's kubeconfig and kind configuration, in a
	// directory named for the cluster.
	Dir string
	// Runner executes kind, docker and kubectl; nil uses the real one.
	Runner Runner
	// LookPath resolves kind and docker on PATH; nil uses exec.LookPath.
	LookPath func(string) (string, error)

	podMu sync.Mutex
	// podRanges are the pod ranges the next Create makes clusters with,
	// by kind name (SetPodRange).
	podRanges map[string]string
	// certSANs are the API server certificate's extra addresses the next
	// Create makes clusters with, by kind name (SetCertSANs).
	certSANs map[string][]string
	// serviceV6 are dual-stack clusters' Services' IPv6 ranges the next
	// Create makes them with, by kind name (SetServiceIPv6Range, #2483).
	serviceV6 map[string]string
	// serviceV4 are clusters' Services' IPv4 ranges the next Create
	// makes them with, by kind name (SetServiceRange, #2546).
	serviceV4 map[string]string
	// controlPlanePods are Standard clusters' control plane nodes' pod
	// ranges, outside the clusters' own, by kind name
	// (SetControlPlanePodRange, #2575).
	controlPlanePods map[string]string

	// NodeIPv6Range reserves node's own /96 of its dual-stack cluster's
	// subnet, "" for a cluster that is not dual-stack (#2485,
	// gkenodeipv6.go); ReleaseNodeIPv6Range frees it once the node is
	// removed. Set before the first Create, nil without Compute Engine.
	NodeIPv6Range        func(kind, node string) (string, error)
	ReleaseNodeIPv6Range func(kind, node string)
	// assignMu serialises giving nodes their pod ranges, and guards
	// preferV4.
	assignMu sync.Mutex
	// preferV4 is the IPv4 /24 a node made again under its name asks
	// for (RepairNode, #2495), by node name.
	preferV4 map[string]string
}

// SetServiceIPv6Range is the Services' IPv6 range the next Create of a
// dual-stack kind makes it with: the Kubernetes Engine cluster's
// servicesIpv6CidrBlock (#2483).
func (g *GKE) SetServiceIPv6Range(kind, cidr string) {
	g.podMu.Lock()
	defer g.podMu.Unlock()
	if g.serviceV6 == nil {
		g.serviceV6 = map[string]string{}
	}
	g.serviceV6[kind] = cidr
}

// SetServiceRange is the Services' IPv4 range (kind's serviceSubnet)
// the next Create of kind makes it with: the Kubernetes Engine cluster's
// servicesIpv4Cidr, GKE's managed 34.118.224.0/20 by default (#2546).
func (g *GKE) SetServiceRange(kind, cidr string) {
	g.podMu.Lock()
	defer g.podMu.Unlock()
	if g.serviceV4 == nil {
		g.serviceV4 = map[string]string{}
	}
	g.serviceV4[kind] = cidr
}

// SetCertSANs is the API server certificate's extra addresses the next
// Create of kind makes it with: a private cluster's private endpoint,
// which clients on its VPC network reach it at (#2365).
func (g *GKE) SetCertSANs(kind string, sans []string) {
	g.podMu.Lock()
	defer g.podMu.Unlock()
	if g.certSANs == nil {
		g.certSANs = map[string][]string{}
	}
	g.certSANs[kind] = append([]string(nil), sans...)
}

// SetPodRange is the pod range (kind's podSubnet) the next Create of kind
// makes it with: the Kubernetes Engine cluster's cluster_ipv4_cidr
// (#2365).
func (g *GKE) SetPodRange(kind, cidr string) {
	g.podMu.Lock()
	defer g.podMu.Unlock()
	if g.podRanges == nil {
		g.podRanges = map[string]string{}
	}
	g.podRanges[kind] = cidr
}

// poolLabel marks the node containers of a node pool.
const poolLabel = "dev.cloudburrow.gke-nodepool"

func (g *GKE) runner() Runner {
	if g.Runner != nil {
		return g.Runner
	}
	return execRunner{}
}

func (g *GKE) kubeconfig(kind string) string { return filepath.Join(g.Dir, kind, "kubeconfig") }

func (g *GKE) cluster(kind, image string) (*Cluster, error) {
	if image == "" {
		image = "unused:tag"
	}
	return New(Options{Name: kind, NodeImage: image, Kubeconfig: g.kubeconfig(kind), Runner: g.Runner, LookPath: g.LookPath})
}

// GKEAccess is a cluster's API endpoint and certificates, base64 PEM as the
// Kubernetes Engine API returns them.
type GKEAccess struct {
	Endpoint, CACert, ClientCert, ClientKey string
}

// Create makes kind's control plane. A Standard cluster's takes no
// workloads, as a GKE control plane runs none: the taint kind removes from
// a cluster of one node is put back.
func (g *GKE) Create(ctx context.Context, kind, image string, standard bool) (GKEAccess, error) {
	c, err := g.cluster(kind, image)
	if err != nil {
		return GKEAccess{}, err
	}
	// A second API server port, published unused, is the address a
	// rotation moves the endpoint to (gkerotation.go).
	g.podMu.Lock()
	pods, sans, svc6, svc4, cp4 := g.podRanges[kind], g.certSANs[kind], g.serviceV6[kind], g.serviceV4[kind], g.controlPlanePods[kind]
	g.podMu.Unlock()
	// A configuration left by an earlier attempt gives its ports back
	// first (#2376).
	portrange.FreeAll(ConfigPorts(filepath.Join(g.Dir, kind)))
	// The internal port (internalAPIPort) is CloudBurrow's own way in.
	// A dual-stack cluster's nodes take their pods' /112s of their own
	// /96s (gkenodeipv6.go, #2485) when Compute Engine reserves them.
	_, pods6, dual := strings.Cut(pods, ",")
	assign := dual && strings.Contains(pods6, ":") && g.NodeIPv6Range != nil && nodeMaskIPv6(pods6) == 112
	assign6 := assign
	// An IPv4 cluster's nodes take ranges sized by their pools' maximum
	// pods per node (gkemaxpods.go, #2575).
	assign = assign || (!dual && pods != "" && !strings.Contains(pods, ":"))
	cfg, err := WriteConfigOptions(filepath.Join(g.Dir, kind), ConfigOptions{Mappings: []PortMapping{{HostPort: 0, NodePort: spareAPIPort}, {HostPort: 0, NodePort: internalAPIPort}},
		PodSubnet: pods, ServiceSubnet: svc4, ServiceSubnetIPv6: svc6, NodePodRanges: assign})
	if err != nil {
		return GKEAccess{}, err
	}
	cp6 := ""
	if assign6 {
		if err := os.WriteFile(filepath.Join(g.Dir, kind, clusterPodIPv6File), []byte(pods6+"\n"), 0o644); err != nil {
			return GKEAccess{}, err
		}
		if cp6, err = g.controlPlaneIPv6PodRange(kind, pods6, standard); err != nil {
			return GKEAccess{}, err
		}
	}
	if len(sans) > 0 {
		if err := addCertSANs(cfg, sans); err != nil {
			return GKEAccess{}, err
		}
	}
	if _, err := c.Ensure(ctx, cfg); err != nil {
		return GKEAccess{}, err
	}
	if err := c.WaitReady(ctx, 2*time.Minute); err != nil {
		return GKEAccess{}, err
	}
	// Its pulls from Docker Hub, registry.k8s.io and the others go to
	// the instance's image mirror (#2754), as its nodes' do.
	if err := g.writeRegistryHosts(ctx, kind+"-control-plane"); err != nil {
		return GKEAccess{}, err
	}
	if assign {
		// A Standard cluster's control plane, no node of GKE's, takes no
		// range of the cluster's (gkemaxpods.go); an Autopilot cluster's,
		// its one node, a /24 of it.
		if !standard {
			cp4 = ""
		}
		if err := g.assignNodePodRanges(ctx, kind, kind+"-control-plane", cp4, cp6, 24, "", time.Now().Add(2*time.Minute)); err != nil {
			return GKEAccess{}, err
		}
	}
	r := g.runner()
	if standard {
		if _, err := r.Run(ctx, "kubectl", "--kubeconfig", c.KubeconfigPath(), "taint", "node", kind+"-control-plane",
			"node-role.kubernetes.io/control-plane=:NoSchedule", "--overwrite"); err != nil {
			return GKEAccess{}, fmt.Errorf("taint the control plane: %w", err)
		}
		if assign && cp4 != "" {
			if err := g.systemPodsOffControlPlane(ctx, kind); err != nil {
				return GKEAccess{}, err
			}
		}
	}
	out, err := r.Run(ctx, "kubectl", "--kubeconfig", c.KubeconfigPath(), "config", "view", "--raw", "-o", "json")
	if err != nil {
		return GKEAccess{}, fmt.Errorf("read the kubeconfig: %w", err)
	}
	a, err := parseAccess(out)
	if err != nil {
		return a, err
	}
	return a, g.useInternalPort(ctx, kind)
}

func parseAccess(kubeconfigJSON string) (GKEAccess, error) {
	var kc struct {
		Clusters []struct {
			Cluster struct {
				Server string `json:"server"`
				CA     string `json:"certificate-authority-data"`
			} `json:"cluster"`
		} `json:"clusters"`
		Users []struct {
			User struct {
				Cert string `json:"client-certificate-data"`
				Key  string `json:"client-key-data"`
			} `json:"user"`
		} `json:"users"`
	}
	if err := json.Unmarshal([]byte(kubeconfigJSON), &kc); err != nil {
		return GKEAccess{}, fmt.Errorf("decode the kubeconfig: %w", err)
	}
	if len(kc.Clusters) != 1 || len(kc.Users) != 1 {
		return GKEAccess{}, errors.New("the kubeconfig does not have one cluster and one user")
	}
	u, err := url.Parse(kc.Clusters[0].Cluster.Server)
	if err != nil || u.Host == "" {
		return GKEAccess{}, fmt.Errorf("the kubeconfig's server %q is not a URL", kc.Clusters[0].Cluster.Server)
	}
	return GKEAccess{Endpoint: u.Host, CACert: kc.Clusters[0].Cluster.CA,
		ClientCert: kc.Users[0].User.Cert, ClientKey: kc.Users[0].User.Key}, nil
}

// poolNodeName is a pool's i-th node (from 1): the cluster's name, a hash
// of the pool's and the index, short enough for a host name.
func poolNodeName(kind, pool string, i int) string {
	sum := sha256.Sum256([]byte(pool))
	return kind + "-" + hex.EncodeToString(sum[:])[:4] + "-" + strconv.Itoa(i)
}

// poolNodes lists a pool's node containers, by index.
func (g *GKE) poolNodes(ctx context.Context, kind, pool string) ([]string, error) {
	out, err := g.runner().Run(ctx, "docker", "ps", "-a", "--filter", "label=io.x-k8s.kind.cluster="+kind,
		"--filter", "label="+poolLabel+"="+pool, "--format", "{{.Names}}")
	if err != nil {
		return nil, err
	}
	var names []string
	for _, n := range strings.Fields(out) {
		names = append(names, n)
	}
	sort.Slice(names, func(i, j int) bool { return nodeIndex(names[i]) < nodeIndex(names[j]) })
	return names, nil
}

func nodeIndex(name string) int {
	i := strings.LastIndex(name, "-")
	n, _ := strconv.Atoi(name[i+1:])
	return n
}

// Resize makes pool have n nodes: it deletes the nodes of zones the pool
// no longer has (SetLocations), removes nodes in shrinkOrder, and adds
// nodes after the highest index, each in the zone with the fewest.
func (g *GKE) Resize(ctx context.Context, kind, image, pool string, n int) error {
	if !strings.HasPrefix(kind, OwnerPrefix) {
		return fmt.Errorf("%w: %q", ErrNotOwned, kind)
	}
	have, err := g.poolNodes(ctx, kind, pool)
	if err != nil {
		return err
	}
	r := g.runner()
	kc := g.kubeconfig(kind)
	remove := func(name string) error {
		// Drain is Google's on a resize down; the pods go elsewhere.
		_, _ = r.Run(ctx, "kubectl", "--kubeconfig", kc, "drain", name, "--ignore-daemonsets", "--delete-emptydir-data", "--force", "--timeout=60s")
		_, _ = r.Run(ctx, "kubectl", "--kubeconfig", kc, "delete", "node", name, "--ignore-not-found")
		if err := removeNodeContainer(ctx, r, name); err != nil {
			return fmt.Errorf("remove node %s: %w", name, err)
		}
		g.forgetNode(kind, pool, name)
		g.releaseNodeIPv6(kind, name)
		have = slices.DeleteFunc(have, func(x string) bool { return x == name })
		return nil
	}
	for _, name := range g.outsideZones(kind, pool, have) {
		if err := remove(name); err != nil {
			return err
		}
	}
	if len(have) > n {
		for _, name := range g.shrinkOrder(kind, pool, have)[:len(have)-n] {
			if err := remove(name); err != nil {
				return err
			}
		}
	}
	next := 1
	if len(have) > 0 {
		next = nodeIndex(have[len(have)-1]) + 1
	}
	for i := len(have); i < n; i++ {
		if err := g.join(ctx, kind, image, pool, poolNodeName(kind, pool, next)); err != nil {
			return err
		}
		next++
	}
	return nil
}

// join adds one node to kind's cluster, as kind adds a worker.
func (g *GKE) join(ctx context.Context, kind, image, pool, name string) error {
	r := g.runner()
	machine := g.poolMachine(kind, pool)
	args := []string{"run", "--name", name, "--hostname", name,
		"--label", "io.x-k8s.kind.cluster=" + kind, "--label", "io.x-k8s.kind.role=worker", "--label", poolLabel + "=" + pool,
		"--label", "cloudburrow.dev/owned=true",
		"--privileged", "--security-opt", "seccomp=unconfined", "--security-opt", "apparmor=unconfined", "--security-opt", "label=disable",
		"--tmpfs", "/tmp", "--tmpfs", "/run", "--volume", "/var", "--volume", "/lib/modules:/lib/modules:ro",
		"-e", "KIND_EXPERIMENTAL_CONTAINERD_SNAPSHOTTER", "--cgroupns=private", "--restart=on-failure:1"}
	// The machine type's vCPUs and memory (#2100).
	args = append(args, machine.dockerLimits()...)
	args = append(args, "--net", "kind", "--detach", "--tty", image)
	if _, err := r.Run(ctx, "docker", args...); err != nil {
		return fmt.Errorf("start node %s: %w", name, err)
	}
	fail := func(err error) error {
		_, _ = r.Run(context.WithoutCancel(ctx), "docker", "rm", "-f", "-v", name)
		// Its node gone, a dual-stack node's /96 is free again (#2495):
		// a failed join no longer holds it until the cluster is deleted.
		g.releaseNodeIPv6(kind, name)
		return err
	}
	ip, err := r.Run(ctx, "docker", "inspect", "-f", "{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}", name)
	if err != nil {
		return fail(fmt.Errorf("read node %s's address: %w", name, err))
	}
	ip = strings.TrimSpace(ip)
	deadline := time.Now().Add(time.Minute)
	for {
		out, _ := r.Run(ctx, "docker", "exec", name, "systemctl", "is-system-running")
		if s := strings.TrimSpace(out); s == "running" || s == "degraded" {
			break
		}
		if time.Now().After(deadline) {
			return fail(fmt.Errorf("node %s's systemd did not start", name))
		}
		select {
		case <-ctx.Done():
			return fail(ctx.Err())
		case <-time.After(500 * time.Millisecond):
		}
	}
	// Before the kubelet runs: kube-proxy and CoreDNS of the other
	// version are pulled from the image mirror (#2754).
	if err := g.writeRegistryHosts(ctx, name); err != nil {
		return fail(err)
	}
	token, err := r.Run(ctx, "docker", "exec", kind+"-control-plane", "kubeadm", "token", "create", "--ttl", "15m")
	if err != nil {
		return fail(fmt.Errorf("make a bootstrap token: %w", err))
	}
	// kubeadm join discovers the cluster only once the bootstrap signer
	// has signed cluster-info with the token (gkejointoken.go).
	if err := waitTokenSigned(ctx, r, kind, token); err != nil {
		return fail(fmt.Errorf("join node %s: %w", name, err))
	}
	labels, taints := g.poolNodeConfig(kind, pool)
	kubelet := g.poolKubelet(kind, pool)
	// The pool's maximum pods per node, its node range's size (#2575).
	maxPods, podBits := g.poolPodsPerNode(kind, pool)
	if maxPods > 0 {
		kubelet = mergeKubelet(kubelet, map[string]any{"maxPods": maxPods})
	}
	if machine != nil {
		milli, mib, err := g.hostCapacity(ctx, name)
		if err != nil {
			return fail(err)
		}
		kubelet = mergeKubelet(kubelet, machineKubelet(machine, milli, mib))
	}
	// A node made while the cluster has NodeLocal DNSCache runs it
	// (gkenodelocaldns.go, #2862), labelled from its start.
	nd, hasDNS := g.nodeDNS(kind)
	if hasDNS && nd.NodeLocal {
		labels += "," + NodeLocalLabel + "=true"
	}
	conf := joinConfig(kind, name, ip, strings.TrimSpace(token), pool+g.zoneLabels(kind, pool, name)+labels, kubelet, taints...)
	if _, err := r.Run(ctx, "docker", "exec", name, "sh", "-c", `printf '%s' "$1" > /kind/kubeadm.conf`, "sh", conf); err != nil {
		return fail(fmt.Errorf("write node %s's kubeadm configuration: %w", name, err))
	}
	if patch, err := kubeletPatch(kubelet); err != nil {
		return fail(fmt.Errorf("node %s's kubelet settings: %w", name, err))
	} else if patch != "" {
		if _, err := r.Run(ctx, "docker", "exec", name, "sh", "-c",
			`mkdir -p "$1" && printf '%s' "$2" > "$1/kubeletconfiguration+merge.json"`, "sh", kubeletPatchDir, patch); err != nil {
			return fail(fmt.Errorf("write node %s's kubelet settings: %w", name, err))
		}
	}
	// Cloud DNS for GKE's data plane (gkeclouddns.go, #2350 round 7):
	// the address and resolvConf file the kubelet-config ConfigMap names.
	if hasDNS {
		// While the node still has the resolver Docker gave it. Without
		// them the kubelet tries to pull, as it always did.
		if err := g.carrySystemImages(ctx, kind, name); err != nil && ctx.Err() != nil {
			return fail(err)
		}
		if err := g.configureNodeDNS(ctx, kind, name, g.nodeZone(kind, pool, name), nd, false, nd.NodeLocal); err != nil {
			return fail(err)
		}
	}
	// Its own /96 of a dual-stack cluster's subnet (#2485).
	pods6, err := g.nodeIPv6PodRange(ctx, kind, name)
	if err != nil {
		return fail(err)
	}
	if _, err := r.Run(ctx, "docker", "exec", name, "kubeadm", "join", "--config", "/kind/kubeadm.conf", "--skip-phases=preflight"); err != nil {
		// Why the kubelet did not come up is in its journal, which goes
		// with the node container: kept in the error.
		journal, _ := r.Run(context.WithoutCancel(ctx), "docker", "exec", name, "journalctl", "-u", "kubelet", "--no-pager", "-n", "20")
		if j := strings.TrimSpace(journal); j != "" {
			err = fmt.Errorf("%w; the kubelet's last journal lines:\n%s", err, j)
		}
		return fail(fmt.Errorf("join node %s: %w", name, err))
	}
	// Ready, polled to a three-minute deadline. kubeadm join returns once
	// the kubelet has its credentials, and the kubelet registers the Node
	// after that: kubectl wait on a node not registered yet fails at once
	// (NotFound), as on a dropped connection, and a loaded runner's
	// kubelet registered it after kubectl had given up, which left
	// TestTerraformContainerClusterAndNodePool's new pool in ERROR within
	// ten seconds (main CI 44926873355).
	deadline = time.Now().Add(3 * time.Minute)
	if _, _, ok := g.assignsPodRanges(kind); ok {
		if err := g.assignNodePodRanges(ctx, kind, name, "", pods6, podBits, g.poolPodRange(kind, pool), deadline); err != nil {
			// No range for it (the cluster's pod range is exhausted):
			// GKE makes no such node, so it goes.
			_, _ = r.Run(context.WithoutCancel(ctx), "kubectl", "--kubeconfig", g.kubeconfig(kind), "delete", "node", name, "--ignore-not-found")
			return fail(err)
		}
	}
	for {
		out, err := r.Run(ctx, "kubectl", "--kubeconfig", g.kubeconfig(kind), "get", "node", name, "-o",
			`jsonpath={.status.conditions[?(@.type=="Ready")].status}`)
		if err == nil && strings.TrimSpace(out) == "True" {
			return g.routePodRanges(ctx, kind, name, deadline)
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("node %s did not become Ready (%q, %v)", name, strings.TrimSpace(out), err)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}
}

// routePodRanges makes a node that has just joined kind's cluster reachable
// before it is used: every other node routes the new node's pod range
// through its address, and the new node every other node's. A GKE node's
// pod range is routed in the VPC once the node is up, so the control plane
// (the API server's service proxy, webhooks) and the other nodes reach the
// pods scheduled onto it at once. kindnet adds these routes only on its
// next pass over the nodes, every ten seconds or more: a surge upgrade
// drained its old node onto the new one inside that window, the workload's
// new pods were Ready, and the API server's connections to them hung until
// the control plane had the route (main run 45753347963,
// TestGKEUpgradeMasterThenNodePool). The routes are kindnet's own (`ip
// route replace` of the same destination and gateway), so its pass finds
// them there.
func (g *GKE) routePodRanges(ctx context.Context, kind, name string, deadline time.Time) error {
	r := g.runner()
	type node struct{ name, cidr, ip string }
	var nodes []node
	var self *node
	for {
		out, err := r.Run(ctx, "kubectl", "--kubeconfig", g.kubeconfig(kind), "get", "nodes", "-o",
			`jsonpath={range .items[*]}{.metadata.name} {.spec.podCIDR} {.status.addresses[?(@.type=="InternalIP")].address}{"\n"}{end}`)
		nodes, self = nil, nil
		if err == nil {
			for _, l := range strings.Split(out, "\n") {
				f := strings.Fields(l)
				if len(f) == 3 && strings.HasPrefix(f[0], kind+"-") {
					nodes = append(nodes, node{f[0], f[1], f[2]})
				}
			}
			for i := range nodes {
				if nodes[i].name == name {
					self = &nodes[i]
				}
			}
		}
		// The node controller gives a node its pod range as it registers;
		// it is Ready only with it, so it is there or about to be.
		if self != nil {
			break
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("node %s has no pod range (%v)", name, err)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}
	route := func(on, cidr, via string) error {
		_, err := r.Run(ctx, "docker", "exec", on, "ip", "route", "replace", cidr, "via", via)
		if err != nil && on != name && noSuchContainer(err) {
			return nil // a node being removed meanwhile
		}
		if err != nil {
			return fmt.Errorf("route %s via %s on node %s: %w", cidr, via, on, err)
		}
		return nil
	}
	for _, n := range nodes {
		if n.name == name {
			continue
		}
		if err := route(n.name, self.cidr, self.ip); err != nil {
			return err
		}
		if err := route(name, n.cidr, n.ip); err != nil {
			return err
		}
	}
	return nil
}

// joinConfig is kind's JoinConfiguration and KubeletConfiguration for a
// worker (kind v0.33's), with the pool's GKE node label, and the
// control plane's imagePullCredentialsVerificationPolicy (kindconfig.go).
func joinConfig(kind, name, ip, token, pool string, kubelet map[string]any, taints ...NodeTaint) string {
	patches := ""
	if len(kubelet) > 0 {
		patches = "patches:\n  directory: " + kubeletPatchDir + "\n"
	}
	reg := ""
	if len(taints) > 0 {
		reg = "  taints:\n"
		for _, t := range taints {
			reg += "  - key: " + strconv.Quote(t.Key) + "\n    value: " + strconv.Quote(t.Value) + "\n    effect: " + t.Effect + "\n"
		}
	}
	return `apiVersion: kubeadm.k8s.io/v1beta4
kind: JoinConfiguration
discovery:
  bootstrapToken:
    apiServerEndpoint: ` + kind + `-control-plane:6443
    token: ` + token + `
    unsafeSkipCAVerification: true
nodeRegistration:
  criSocket: unix:///run/containerd/containerd.sock
  kubeletExtraArgs:
  - name: node-ip
    value: ` + ip + `
  - name: provider-id
    value: kind://docker/` + kind + `/` + name + `
  - name: node-labels
    value: ` + strconv.Quote("cloud.google.com/gke-nodepool="+pool) + `
` + reg + `` + patches + `skipPhases:
- preflight
---
apiVersion: kubelet.config.k8s.io/v1beta1
cgroupDriver: systemd
cgroupRoot: /kubelet
evictionHard:
  imagefs.available: 0%
  nodefs.available: 0%
  nodefs.inodesFree: 0%
failSwapOn: false
imageGCHighThresholdPercent: 100
imagePullCredentialsVerificationPolicy: NeverVerify
kind: KubeletConfiguration
`
}

// kubeletPatchDir is where a node's kubeadm patches are: kubeadm join
// takes the kubelet's configuration from the cluster (its kubelet-config
// ConfigMap), so a pool's kubelet settings are a merge patch kubeadm
// applies over it on that node (target kubeletconfiguration).
const kubeletPatchDir = "/kind/patches"

// kubeletPatch is a pool's kubelet settings as kubeadm's
// kubeletconfiguration+merge.json, or "" for none.
func kubeletPatch(settings map[string]any) (string, error) {
	if len(settings) == 0 {
		return "", nil
	}
	b, err := json.Marshal(settings)
	return string(b), err
}

// Delete removes the kind cluster, every node it added with it, and the
// cluster's directory. An absent cluster is already deleted.
func (g *GKE) Delete(ctx context.Context, kind string) error {
	c, err := g.cluster(kind, "")
	if err != nil {
		return err
	}
	if err := c.Delete(ctx); err != nil && !errors.Is(err, ErrAbsent) {
		return err
	}
	// The host ports its kind configuration took from the instance's
	// range go back to it (#2376), with the configuration.
	dir := filepath.Join(g.Dir, kind)
	ports := ConfigPorts(dir)
	if err := os.RemoveAll(dir); err != nil {
		return err
	}
	portrange.FreeAll(ports)
	return nil
}

// ClaimPorts marks the host ports of every cluster's kind configuration
// in Dir as the instance's range's (#2376): a persistent instance's
// clusters keep theirs across a restart, so nothing else of the instance
// is handed one, and Delete gives them back.
func (g *GKE) ClaimPorts() {
	entries, err := os.ReadDir(g.Dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		if e.IsDir() && strings.HasPrefix(e.Name(), OwnerPrefix) {
			for _, p := range ConfigPorts(filepath.Join(g.Dir, e.Name())) {
				portrange.Claim(p)
			}
		}
	}
}

// FreeBytes is the free space of the file system Dir is on.
func (g *GKE) FreeBytes() (uint64, error) {
	dir := g.Dir
	for dir != "" {
		var st syscall.Statfs_t
		if err := syscall.Statfs(dir, &st); err == nil {
			return uint64(st.Bavail) * uint64(st.Bsize), nil
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		dir = parent
	}
	return 0, fmt.Errorf("cannot read the free space of %s", g.Dir)
}

// NodeNet is a cluster's node as its VPC network sees it (#2365): its
// name, node pool and zone (its labels), its pod range and its address on
// Docker's network.
type NodeNet struct {
	Name, Pool, Zone, PodCIDR, IP string
	// PodCIDR6 is a dual-stack cluster's node's IPv6 pod range (#2483).
	PodCIDR6 string
}

// ControlPlane is whether the node is the cluster's control plane
// container (no pool: an Autopilot cluster's node, or the control plane
// of a Standard one).
func (n NodeNet) ControlPlane() bool { return strings.HasSuffix(n.Name, "-control-plane") }

// NodeNets are kind's nodes: those of a node pool, and the control plane
// (NodeNet.ControlPlane, its pool and zone empty).
func (g *GKE) NodeNets(ctx context.Context, kind string) ([]NodeNet, error) {
	out, err := g.runner().Run(ctx, "kubectl", "--kubeconfig", g.kubeconfig(kind), "get", "nodes", "-o",
		`jsonpath={range .items[*]}{.metadata.name}|{.metadata.labels.cloud\.google\.com/gke-nodepool}|{.metadata.labels.topology\.kubernetes\.io/zone}|{.spec.podCIDR}|{.status.addresses[?(@.type=="InternalIP")].address}|{.spec.podCIDRs[*]}{"\n"}{end}`)
	if err != nil {
		return nil, err
	}
	return parseNodeNets(out), nil
}

func parseNodeNets(out string) []NodeNet {
	var nodes []NodeNet
	for _, l := range strings.Split(out, "\n") {
		f := strings.Split(strings.TrimSpace(l), "|")
		if (len(f) != 5 && len(f) != 6) || f[0] == "" || f[4] == "" {
			continue
		}
		cp := strings.HasSuffix(f[0], "-control-plane")
		if !cp && (f[1] == "" || f[2] == "" || f[3] == "") {
			continue
		}
		n := NodeNet{Name: f[0], Pool: f[1], Zone: f[2], PodCIDR: f[3], IP: strings.Fields(f[4])[0]}
		if len(f) == 6 {
			// A dual-stack cluster's node's IPv6 pod range (#2483).
			for _, c := range strings.Fields(f[5]) {
				if strings.Contains(c, ":") {
					n.PodCIDR6 = c
				}
			}
		}
		nodes = append(nodes, n)
	}
	return nodes
}
