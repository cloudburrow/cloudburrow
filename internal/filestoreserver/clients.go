package filestoreserver

// The instances' clients (#2192): the kind nodes of the CloudBurrow
// instance's cluster, whose pods are Compute Engine's VMs, and of its
// Kubernetes Engine clusters (Cluster-gke-HASH).
//
// Addresses. An instance serves at an address of its VPC network, in its
// reserved range; its server's container has an address on the Docker
// network. Each client node sends the instance's address on to the
// server's: a DNAT rule in the node's network namespace, in a chain of its
// own jumped to from PREROUTING (the pods' and VMs' connections) and
// OUTPUT (the kubelet's NFS mounts). The rules are kept in step every few
// seconds, so a node made after the instance (a new cluster, a new pool)
// gets them before its first pod mounts.
//
// Source addresses (#2194). On Google an instance's clients reach it from
// their VPC addresses, which its export options' ip_ranges name. Here a
// VM's NFS traffic leaves its pod from the pod's IP, and a pod's would be
// masqueraded to its node's. So each node, in a chain of its own in nat
// POSTROUTING (before kind's masquerade), translates the traffic its VMs'
// pods send to an NFS server to the VM's internal IP, and leaves a
// Kubernetes Engine pod's own IP (an address of the cluster's pod range,
// cluster_ipv4_cidr) untouched; the servers route those addresses back to
// the node they came from. A Kubernetes Engine node's own traffic (the
// kubelet's mounts for PersistentVolumes) arrives from the node's
// InternalIP, as `kubectl get nodes` reports it.
//
// Deleted instances. On Google, deleting an instance leaves the clients
// that still mount its share with stale file handles, while the VMs and
// clusters that mount it can still be deleted. A Linux NFS client whose
// server has gone instead waits on it, and a kind node waiting on it
// cannot be removed. So when a client still mounts a deleted instance's
// share, the instance's address is answered by a tombstone: an NFS server
// with no exports, its files gone, at the same address, which answers the
// clients' handles NFS3ERR_STALE or NFS4ERR_STALE (ESTALE to programs)
// and lets them unmount. It is removed once no client mounts the address.

import (
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"net"
	"sort"
	"strings"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/service/filestore"
)

// chain is the nodes' DNAT chain.
const chain = "CLOUDBURROW-FILESTORE"

// tombLabel marks a tombstone and names the address it answers.
const tombLabel = Label + ".tombstone"

// loopEvery is how often the nodes' rules and the tombstones are checked.
const loopEvery = 4 * time.Second

// nodes are the running kind nodes of the instance's clusters.
func (d *Docker) nodes(ctx context.Context) ([]string, error) {
	if d.Cluster == "" {
		return nil, nil
	}
	out, err := d.docker(ctx, "ps", "--filter", "label=io.x-k8s.kind.cluster", "--format", `{{.Names}} {{.Label "io.x-k8s.kind.cluster"}}`)
	if err != nil {
		return nil, err
	}
	var nodes []string
	for _, line := range strings.Split(out, "\n") {
		f := strings.Fields(line)
		if len(f) == 2 && ownCluster(d.Cluster, f[1]) {
			nodes = append(nodes, f[0])
		}
	}
	sort.Strings(nodes)
	return nodes, nil
}

// ownCluster is whether kind cluster c is the instance's (cluster) or one
// of its Kubernetes Engine clusters'.
func ownCluster(cluster, c string) bool {
	if c == cluster {
		return true
	}
	rest, ok := strings.CutPrefix(c, cluster+"-gke-")
	if !ok || len(rest) != 8 {
		return false
	}
	for _, r := range rest {
		if !strings.ContainsRune("0123456789abcdef", r) {
			return false
		}
	}
	return true
}

// Rules is the iptables-restore input that sends each address on to its
// server: address -> server address.
func Rules(routes map[string]string) string {
	addrs := make([]string, 0, len(routes))
	for a := range routes {
		addrs = append(addrs, a)
	}
	sort.Strings(addrs)
	var b strings.Builder
	b.WriteString("*nat\n:" + chain + " - [0:0]\n")
	for _, a := range addrs {
		fmt.Fprintf(&b, "-A %s -d %s/32 -j DNAT --to-destination %s\n", chain, a, routes[a])
	}
	b.WriteString("COMMIT\n")
	return b.String()
}

// srcChain is the nodes' source translation chain.
const srcChain = "CLOUDBURROW-FILESTORE-SRC"

// srcScript loads the node's source rules: stdin is "server IP", "vm
// POD_IP INTERNAL_IP" and "dns POD_IP" lines; $1 is 1 on a Kubernetes
// Engine node. It prints "dns POD_IP" for each of the instance's CoreDNS
// pods (#2514) this node runs, when it is one of the instance's own. It
// prints "route ADDRESS" for each address the servers must route back to
// this node: its VMs' internal IPs, and its pods' IPs on a Kubernetes
// Engine node. VMs run on the instance's own nodes only: a Kubernetes
// Engine node's pods' range is their cluster's cluster_ipv4_cidr (#2365;
// kind's 10.244.0.0/16, the VMs' too, for a cluster made before it). A
// pod's packets (whatever is not the node's own) are accepted out of the nat table's
// POSTROUTING, so kind's masquerade, later in it, leaves their address.
const srcScript = `set -e
servers=""; vms=""; dnss=""
while read -r kind a b; do
  case "$kind" in
    server) servers="$servers $a" ;;
    vm) vms="$vms $a,$b" ;;
    dns) dnss="$dnss $a" ;;
  esac
done
local=$(ip -4 route show | awk '$2 == "dev" && $3 ~ /^veth/ {print $1}')
rules="*nat
:` + srcChain + ` - [0:0]"
[ "$1" = 1 ] && vms=""
for v in $vms; do
  pod=${v%,*}; vpc=${v#*,}
  if printf '%s\n' $local | grep -qx "$pod"; then
    for s in $servers; do rules="$rules
-A ` + srcChain + ` -s $pod/32 -d $s/32 -p tcp -j SNAT --to-source $vpc"; done
    echo "route $vpc"
  fi
done
if [ "$1" = 1 ]; then
  for s in $servers; do rules="$rules
-A ` + srcChain + ` -m addrtype ! --src-type LOCAL -d $s/32 -j ACCEPT"; done
  for p in $local; do echo "route $p"; done
else
  for p in $dnss; do
    if printf '%s\n' $local | grep -qx "$p"; then echo "dns $p"; fi
  done
fi
printf '%s\nCOMMIT\n' "$rules" | iptables-restore --noflush
iptables -t nat -C POSTROUTING -j ` + srcChain + ` 2>/dev/null || iptables -t nat -I POSTROUTING 1 -j ` + srcChain

// routeScript sets the server's routes back to its clients: stdin is
// "ADDRESS NODE_IP" lines; routes of protocol 199 not among them go.
const routeScript = `set -e
want=$(cat)
for a in $(ip -4 route show proto 199 | awk '{print $1}'); do
  printf '%s\n' "$want" | awk '{print $1}' | grep -qx "$a" || ip route del "$a" proto 199 2>/dev/null || true
done
printf '%s\n' "$want" | while read -r a n; do
  [ -z "$a" ] || ip route replace "$a" via "$n" proto 199
done
true`

// resolvScript writes the server's resolver configuration (stdin).
const resolvScript = `cat > /etc/resolv.conf`

// ResolvConf is a server's /etc/resolv.conf with the instance's CoreDNS
// pods at ips first (#2514), or "" with none, which leaves Docker's. An
// instance's NFS server is a service producer's workload: on Google, once
// a peered DNS domain names a suffix, "the service producer forwards those
// queries to your VPC network to be resolved"
// (vpc/docs/configure-private-services-access, read 2026-12-03), and the
// supported services, Filestore among them, "support DNS peering, with the
// exception of Cloud SQL" (the same page). Here the server's lookups go to
// CoreDNS, routed through the node that runs it, so CoreDNS's
// "rewrite edns0 subnet set 32" names the server's own address to Cloud
// DNS, which answers it as its connection's producer network. Docker's
// resolver stays last, for when CoreDNS does not answer at all.
func ResolvConf(ips []string) string {
	if len(ips) == 0 {
		return ""
	}
	// glibc reads three nameservers at most (MAXNS): two of CoreDNS's
	// pods and Docker's.
	ips = ips[:min(2, len(ips))]
	var b strings.Builder
	b.WriteString("# CloudBurrow: the instance's CoreDNS, then Docker's (#2514)\n")
	for _, ip := range ips {
		b.WriteString("nameserver " + ip + "\n")
	}
	b.WriteString("nameserver 127.0.0.11\noptions ndots:0\n")
	return b.String()
}

// Client is a VM's pod IP and its internal IP on its VPC network.
type Client struct{ PodIP, InternalIP string }

// applyScript loads the rules (stdin) into the node's chain, which the
// declaration flushes first, and jumps to it from PREROUTING and OUTPUT.
const applyScript = `set -e
iptables-restore --noflush
for c in PREROUTING OUTPUT; do
  iptables -t nat -C "$c" -j ` + chain + ` 2>/dev/null || iptables -t nat -I "$c" 1 -j ` + chain + `
done`

// routesLocked is the address -> server address map the nodes take.
func (d *Docker) routesLocked() map[string]string {
	out := map[string]string{}
	for a, r := range d.addrs {
		out[a] = r
	}
	return out
}

// route makes address reach server address ip (address "" is none).
func (d *Docker) route(address, ip string) {
	if address == "" {
		return
	}
	d.rmu.Lock()
	if d.addrs == nil {
		d.addrs = map[string]string{}
	}
	d.addrs[address] = ip
	d.gen++
	d.rmu.Unlock()
	d.startLoop()
	d.kick()
}

func (d *Docker) unroute(address string) {
	d.rmu.Lock()
	delete(d.addrs, address)
	d.gen++
	d.rmu.Unlock()
	d.kick()
}

// syncWait bounds waitSynced.
var syncWait = 2 * time.Minute

// waitSynced waits until the loop has made a whole pass over the clients
// since the last change to the addresses: every node sends them on to
// their servers, the VMs' pods' traffic leaves from the VMs' internal IPs
// and a Kubernetes Engine pod's from its own, and each server routes its
// replies back. Ensure returns, and the instance is READY, only then: on
// Google an instance's clients reach it from their VPC addresses as soon
// as it is READY, and a connection made before the pass is translated by
// the rules it met for as long as it lasts, from the node's address,
// which the export's ip_ranges refuse, or to nowhere (main CI run
// 47703074587, TestFilestoreExportIPRangesMatchVMAndPodAddresses: neither
// the VM's nor the pod's NFS connection arrived from its address). A
// pass that takes longer than syncWait is logged, not an error: the loop
// carries on and the clients get the rules when it ends.
func (d *Docker) waitSynced(ctx context.Context) {
	d.rmu.Lock()
	want := d.gen
	running := d.stopLoop != nil
	d.rmu.Unlock()
	if !running {
		return
	}
	t := time.NewTimer(syncWait)
	defer t.Stop()
	for {
		d.rmu.Lock()
		if d.passed >= want || d.stopLoop == nil {
			d.rmu.Unlock()
			return
		}
		if d.passedCh == nil {
			d.passedCh = make(chan struct{})
		}
		ch := d.passedCh
		d.rmu.Unlock()
		select {
		case <-ch:
		case <-ctx.Done():
			return
		case <-t.C:
			d.logf("filestore: the clients' rules for the new address are not loaded after %s; the loop carries on", syncWait)
			return
		}
	}
}

// passDone records that a pass started from gen g has ended.
func (d *Docker) passDone(g uint64) {
	d.rmu.Lock()
	defer d.rmu.Unlock()
	if g > d.passed {
		d.passed = g
	}
	if d.passedCh != nil {
		close(d.passedCh)
		d.passedCh = nil
	}
}

// kick asks the loop to sync the nodes now.
func (d *Docker) kick() {
	d.rmu.Lock()
	k := d.wake
	d.rmu.Unlock()
	if k == nil {
		return
	}
	select {
	case k <- struct{}{}:
	default:
	}
}

func (d *Docker) startLoop() {
	d.rmu.Lock()
	defer d.rmu.Unlock()
	if d.stopLoop != nil || d.Cluster == "" {
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	d.stopLoop = cancel
	d.wake = make(chan struct{}, 1)
	d.loopDone = make(chan struct{})
	go d.loop(ctx, d.wake, d.loopDone)
}

// endLoop stops the loop and waits for it.
func (d *Docker) endLoop() {
	d.rmu.Lock()
	stop, done := d.stopLoop, d.loopDone
	d.stopLoop, d.wake, d.loopDone = nil, nil, nil
	d.rmu.Unlock()
	if stop != nil {
		stop()
		<-done
	}
}

func (d *Docker) loop(ctx context.Context, wake <-chan struct{}, done chan<- struct{}) {
	defer close(done)
	// Wake waitSynced's waiters, which see the loop has ended.
	defer d.passDone(0)
	applied := map[string]string{}
	appliedAt := map[string]time.Time{}
	srcApplied := map[string]string{}
	routesApplied := map[string]routesState{}
	t := time.NewTicker(loopEvery)
	defer t.Stop()
	for {
		d.rmu.Lock()
		g := d.gen
		d.rmu.Unlock()
		d.syncNodes(ctx, applied, appliedAt)
		d.syncSources(ctx, srcApplied, routesApplied)
		d.sweepTombstones(ctx)
		d.passDone(g)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-wake:
		}
	}
}

// syncNodes loads the rules into every node whose rules differ from them,
// and into each again every minute, in case it restarted.
func (d *Docker) syncNodes(ctx context.Context, applied map[string]string, appliedAt map[string]time.Time) {
	nodes, err := d.nodes(ctx)
	if err != nil {
		return
	}
	d.rmu.Lock()
	rules := Rules(d.routesLocked())
	d.rmu.Unlock()
	seen := map[string]bool{}
	for _, n := range nodes {
		seen[n] = true
		if applied[n] == rules && time.Since(appliedAt[n]) < time.Minute {
			continue
		}
		if err := d.runner().Run(ctx, strings.NewReader(rules), io.Discard, "docker", "exec", "-i", n, "sh", "-c", applyScript); err != nil {
			d.logf("filestore: node %s: %v", n, err)
			continue
		}
		applied[n], appliedAt[n] = rules, time.Now()
	}
	for n := range applied {
		if !seen[n] {
			delete(applied, n)
			delete(appliedAt, n)
		}
	}
}

// routesState is the routes a server container took, and when.
type routesState struct {
	want string
	at   time.Time
}

// syncSources loads each node's source rules and each server's routes
// back to its clients, where they changed. The routes a server took are
// remembered by its container's ID, not its name: Ensure makes a server
// again under the same name when its configuration changes, and the new
// container has none of the old one's routes, so remembering them by name
// left a VM's or pod's replies unrouted (CI runs 46287396989 and
// 46314075305, TestFilestoreExportIPRangesMatchVMAndPodAddresses: the
// server held no connection from either). They are loaded again every
// minute too, as the nodes' rules are, for a server Docker restarted.
func (d *Docker) syncSources(ctx context.Context, applied map[string]string, routesApplied map[string]routesState) {
	nodes, err := d.nodes(ctx)
	if err != nil {
		return
	}
	d.rmu.Lock()
	servers := map[string]bool{}
	for _, ip := range d.addrs {
		servers[ip] = true
	}
	d.rmu.Unlock()
	if len(servers) == 0 {
		return
	}
	var in strings.Builder
	for _, ip := range sortedSet(servers) {
		fmt.Fprintf(&in, "server %s\n", ip)
	}
	if d.Clients != nil {
		for _, c := range d.Clients() {
			fmt.Fprintf(&in, "vm %s %s\n", c.PodIP, c.InternalIP)
		}
	}
	var resolvers []string
	if d.Resolvers != nil {
		if r, err := d.Resolvers(ctx); err == nil {
			for _, ip := range r {
				if net.ParseIP(ip).To4() != nil {
					resolvers = append(resolvers, ip)
				}
			}
		}
		sort.Strings(resolvers)
		for _, ip := range resolvers {
			fmt.Fprintf(&in, "dns %s\n", ip)
		}
	}
	routes := map[string]string{}
	// dnsRoutes are the CoreDNS pods' routes, through the instance's own
	// node that runs each: they win over a Kubernetes Engine node's pod of
	// the same address (kind's 10.244.0.0/16 in each cluster).
	dnsRoutes := map[string]string{}
	for _, n := range nodes {
		gke := "0"
		if !strings.HasPrefix(n, d.Cluster+"-control-plane") && !strings.HasPrefix(n, d.Cluster+"-worker") {
			gke = "1"
		}
		nodeIP, err := d.docker(ctx, "container", "inspect", "--format", `{{with index .NetworkSettings.Networks "kind"}}{{.IPAddress}}{{end}}`, n)
		if err != nil || nodeIP == "" {
			continue
		}
		var out strings.Builder
		if err := d.runner().Run(ctx, strings.NewReader(in.String()), &out, "docker", "exec", "-i", n, "sh", "-c", srcScript, "sh", gke); err != nil {
			d.logf("filestore: node %s: source rules: %v", n, err)
			continue
		}
		applied[n] = in.String()
		for _, line := range strings.Split(out.String(), "\n") {
			if a, ok := strings.CutPrefix(line, "route "); ok && net.ParseIP(a) != nil {
				routes[a] = nodeIP
			}
			if a, ok := strings.CutPrefix(line, "dns "); ok && net.ParseIP(a) != nil {
				dnsRoutes[a] = nodeIP
			}
		}
	}
	var reachable []string
	for _, a := range resolvers {
		if n, ok := dnsRoutes[a]; ok {
			routes[a] = n
			reachable = append(reachable, a)
		}
	}
	var rb strings.Builder
	for _, a := range sortedSet(keysOf(routes)) {
		fmt.Fprintf(&rb, "%s %s\n", a, routes[a])
	}
	resolv := ResolvConf(reachable)
	want := rb.String() + "\x00" + resolv
	out, err := d.docker(ctx, "ps", "--no-trunc", "--filter", "label="+d.label(), "--format", "{{.ID}}")
	if err != nil {
		return
	}
	running := map[string]bool{}
	for _, id := range strings.Fields(out) {
		running[id] = true
		if st, ok := routesApplied[id]; ok && st.want == want && time.Since(st.at) < time.Minute {
			continue
		}
		if err := d.runner().Run(ctx, strings.NewReader(rb.String()), io.Discard, "docker", "exec", "-i", id, "sh", "-c", routeScript); err != nil {
			d.logf("filestore: server %s: routes: %v", id, err)
			continue
		}
		if resolv != "" {
			if err := d.runner().Run(ctx, strings.NewReader(resolv), io.Discard, "docker", "exec", "-i", id, "sh", "-c", resolvScript); err != nil {
				d.logf("filestore: server %s: resolver: %v", id, err)
				continue
			}
		}
		routesApplied[id] = routesState{want: want, at: time.Now()}
	}
	for id := range routesApplied {
		if !running[id] {
			delete(routesApplied, id)
		}
	}
}

func keysOf(m map[string]string) map[string]bool {
	out := map[string]bool{}
	for k := range m {
		out[k] = true
	}
	return out
}

func sortedSet(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// Synced is whether every node has taken the current rules, for tests.
func (d *Docker) Synced(ctx context.Context, node string) (bool, error) {
	var out strings.Builder
	if err := d.runner().Run(ctx, nil, &out, "docker", "exec", node, "iptables", "-t", "nat", "-S", chain); err != nil {
		return false, err
	}
	d.rmu.Lock()
	routes := d.routesLocked()
	d.rmu.Unlock()
	for a, ip := range routes {
		if !strings.Contains(out.String(), "-d "+a+"/32 -j DNAT --to-destination "+ip) {
			return false, nil
		}
	}
	return true, nil
}

// mountedScript prints the first process whose mounts hold a share of
// address $1 (or of the server's own address, $2).
const mountedScript = `grep -l -F -e " $1:/" -e " $2:/" /proc/[0-9]*/mountinfo 2>/dev/null | head -n 1`

// mounted is whether a client still mounts a share of address (or ip).
func (d *Docker) mounted(ctx context.Context, address, ip string) (bool, error) {
	nodes, err := d.nodes(ctx)
	if err != nil {
		return false, err
	}
	if address == "" {
		address = ip
	}
	for _, n := range nodes {
		out, err := d.docker(ctx, "exec", n, "sh", "-c", mountedScript, "sh", address, ip)
		if err != nil {
			if stuckNode(err) {
				// A node killed while its processes wait on an NFS
				// server cannot be read, and goes only once the server
				// answers them: so it may still mount address.
				return true, nil
			}
			// A node going away mounts nothing any more.
			continue
		}
		if strings.TrimSpace(out) != "" {
			return true, nil
		}
	}
	return false, nil
}

// stuckNode is whether err, a docker exec's into a node Docker lists as
// running, says the node's processes are gone but the node is not: its
// init was killed, and a process blocked in NFS I/O keeps it, so the exec
// cannot join it ("exit status 127", runc's setns failure). Docker cannot
// remove such a node ("did not receive an exit event") until its NFS
// server answers.
func stuckNode(err error) bool {
	msg := err.Error()
	return strings.Contains(msg, "exit status 127") || strings.Contains(msg, "error executing setns process")
}

func (d *Docker) tombstone(key string) string { return d.container(key) + "-deleted" }

// bury answers address, at server address ip, with a tombstone.
func (d *Docker) bury(ctx context.Context, key, address, ip string) error {
	img, err := d.image(ctx)
	if err != nil {
		return err
	}
	conf := Config(filestore.Spec{NFSv41: true})
	_, err = d.docker(ctx, "run", "-d", "--name", d.tombstone(key), "--hostname", "filestore-"+key,
		"--label", d.label(), "--label", "cloudburrow.dev/owned=true", "--label", tombLabel+"="+address,
		"--privileged", "--network", Network, "--ip", ip,
		"--sysctl", "net.ipv6.conf.all.disable_ipv6=1",
		"-e", "GANESHA_CONFIG="+base64.StdEncoding.EncodeToString([]byte(conf)), img)
	if err != nil {
		return fmt.Errorf("start the deleted instance's tombstone: %w", err)
	}
	if err := d.waitReady(ctx, d.tombstone(key)); err != nil {
		return err
	}
	d.route(address, ip)
	return nil
}

// sweepTombstones removes each tombstone no client mounts any more, or
// whose address a new instance took.
func (d *Docker) sweepTombstones(ctx context.Context) {
	out, err := d.docker(ctx, "ps", "-a", "--filter", "label="+d.label(), "--filter", "label="+tombLabel,
		"--format", `{{.Names}} {{.Label "`+tombLabel+`"}}`)
	if err != nil {
		return
	}
	for _, line := range strings.Split(out, "\n") {
		f := strings.Fields(line)
		if len(f) != 2 {
			continue
		}
		name, address := f[0], f[1]
		ip, err := d.docker(ctx, "container", "inspect", "--format", `{{with index .NetworkSettings.Networks "kind"}}{{with .IPAMConfig}}{{.IPv4Address}}{{end}}{{end}}`, name)
		if err != nil {
			continue
		}
		d.rmu.Lock()
		taken := d.addrs[address] != "" && d.addrs[address] != ip
		d.rmu.Unlock()
		if !taken {
			if busy, err := d.mounted(ctx, address, ip); err != nil || busy {
				continue
			}
		}
		if _, err := d.docker(ctx, "rm", "-f", "-v", name); err != nil {
			continue
		}
		d.logf("filestore: removed the tombstone of %s: no client mounts it", address)
		if !taken {
			d.unroute(address)
		}
	}
}

// Tombstones are the addresses tombstones answer, for tests.
func (d *Docker) Tombstones(ctx context.Context) ([]string, error) {
	out, err := d.docker(ctx, "ps", "-a", "--filter", "label="+d.label(), "--filter", "label="+tombLabel,
		"--format", `{{.Label "`+tombLabel+`"}}`)
	if err != nil {
		return nil, err
	}
	return strings.Fields(out), nil
}
