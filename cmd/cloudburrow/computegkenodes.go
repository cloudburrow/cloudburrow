package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/netip"
	"os/exec"
	"sort"
	"strings"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/cluster"
	"github.com/cloudburrow/cloudburrow/internal/service/compute"
	"github.com/cloudburrow/cloudburrow/internal/service/gke"
)

// Kubernetes Engine's nodes on their clusters' VPC networks (#2365). On
// Google a cluster's nodes are Compute Engine VMs on its network, so the
// network's firewall rules and firewall policies decide their traffic and
// their pods'. Every few seconds the loop below:
//   - lists the running clusters whose pods have a range of the network
//     (internal/service/gke/podrange.go) and each one's pool nodes;
//   - gives the compute API each node (compute.SetGKENodes), which takes
//     an address of the cluster's subnet for it;
//   - applies, in each node, the configuration the API compiles for it
//     (compute.GKENodeConfig): the network's VXLAN segment, as a VM's guest
//     joins it, and the node's firewall, compiled from the same evaluation
//     as a VM's, on what crosses vpc0 to or from the node and its pods.
//
// The VMs' VXLAN packets travel over the instance's cluster's pod network
// (their pods'), which a Kubernetes Engine node, on Docker's network
// beside the instance's nodes, reaches through the instance's node that
// holds each pod range (underlay lines); the VMs reach a node at its
// address on Docker's network.

// gkeNodeScript applies a node's configuration (stdin) in the node.
const gkeNodeScript = `set -u
RUN=/run/cloudburrow-vpc
mkdir -p "$RUN"
cat > "$RUN/conf"
val() { sed -n "s/^$1 //p" "$RUN/conf" | head -n 1; }
# The firewall first, atomically, so nothing crosses vpc0 before it holds.
sed -n '/^nft$/,$p' "$RUN/conf" | sed 1d > "$RUN/ruleset"
{ echo "table inet cloudburrow"; echo "delete table inet cloudburrow"; cat "$RUN/ruleset"; } > "$RUN/ruleset.nft"
nft -f "$RUN/ruleset.nft" || { echo "cannot apply the firewall rules" >&2; exit 1; }
vni=$(val vni); mtu=$(val mtu); addr=$(val addr); mac=$(val mac)
if [ "$(cat "$RUN/vni" 2>/dev/null)" != "$vni" ] || ! ip link show vpc0 >/dev/null 2>&1; then
  ip link del vpc0 2>/dev/null
  ip link add vpc0 type vxlan id "$vni" dstport 4789 dev eth0 nolearning || { echo "cannot make vpc0" >&2; exit 1; }
  echo "$vni" > "$RUN/vni"
fi
max=$(( $(cat /sys/class/net/eth0/mtu) - 50 ))
[ "$mtu" -gt "$max" ] && mtu=$max
ip link set vpc0 address "$mac" mtu "$mtu" up
ip addr replace "$addr/32" dev vpc0
ip -4 -o addr show dev vpc0 | sed -n 's/.* inet \([0-9.]*\)\/.*/\1/p' | while read -r a; do
  [ "$a" = "$addr" ] || ip addr del "$a/32" dev vpc0
done
# The underlay: the instance's cluster's pod ranges, through its nodes.
sed -n 's/^underlay //p' "$RUN/conf" > "$RUN/underlay"
ip -4 route show proto 198 | while read -r cidr _; do
  grep -q "^$cidr " "$RUN/underlay" || ip route del "$cidr" proto 198
done
while read -r cidr via; do
  ip route replace "$cidr" via "$via" dev eth0 proto 198
done < "$RUN/underlay"
# The network's ranges on-link, other clusters' nodes' pod ranges and
# Cloud Router's learned routes through their next hops.
sed -n 's/^route //p' "$RUN/conf" > "$RUN/routes"
while read -r cidr; do
  ip route replace "$cidr" dev vpc0 scope link src "$addr"
done < "$RUN/routes"
sed -n 's/^routevia //p' "$RUN/conf" > "$RUN/routesvia"
while read -r cidr hop; do
  ip route replace "$cidr" via "$hop" dev vpc0 onlink src "$addr"
done < "$RUN/routesvia"
ip -4 route show dev vpc0 | while read -r cidr _; do
  grep -qx "$cidr" "$RUN/routes" || grep -q "^$cidr " "$RUN/routesvia" || ip route del "$cidr" dev vpc0
done
# The peers: a permanent neighbour and forwarding entry each.
sed -n 's/^peer //p' "$RUN/conf" > "$RUN/peers"
while read -r ip pmac pod; do
  ip neigh replace "$ip" lladdr "$pmac" dev vpc0 nud permanent
  bridge fdb replace "$pmac" dev vpc0 dst "$pod" self permanent
done < "$RUN/peers"
ip neigh show dev vpc0 | while read -r ip _; do
  grep -q "^$ip " "$RUN/peers" || ip neigh del "$ip" dev vpc0
done
bridge fdb show dev vpc0 | while read -r pmac kw dst _; do
  [ "$kw" = dst ] || continue
  case "$pmac" in 42:01:*|42:02:*) grep -q " $pmac " "$RUN/peers" || bridge fdb del "$pmac" dev vpc0 dst "$dst" self ;; esac
done
# The pods keep their addresses on the network, as a VPC-native
# cluster's do: kind's masquerade leaves what leaves through vpc0.
iptables -t nat -C POSTROUTING -o vpc0 -j RETURN 2>/dev/null || iptables -t nat -I POSTROUTING 1 -o vpc0 -j RETURN
echo "vpc0 $addr (VNI $vni), $(wc -l < "$RUN/peers") peers, $(grep -c ' comment ' "$RUN/ruleset") firewall entries"
`

// gkeNodesReapply is how often a node's configuration is applied again
// though it has not changed: a node restarted meanwhile loses vpc0.
const gkeNodesReapply = 30 * time.Second

type gkeVPCNodes struct {
	svc *computeService
	// last and at are each node's last applied configuration and when.
	last map[string]string
	at   map[string]time.Time
	// underlay and underlayAt are the instance's nodes' pod ranges
	// (underlay lines) and when they were read.
	underlay   string
	underlayAt time.Time
	// logged are the connections each node's log sets held at the last
	// read (gkeLogConns' keys), so each is logged once.
	logged map[string]map[string]bool
	// rulesMade are the clusters whose automatic firewall rules this
	// process has made sure of.
	rulesMade map[string]bool
}

func (s *computeService) startGKENodes(ctx context.Context) {
	e := &gkeVPCNodes{svc: s, last: map[string]string{}, at: map[string]time.Time{}, logged: map[string]map[string]bool{}, rulesMade: map[string]bool{}}
	go func() {
		t := time.NewTicker(3 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
			}
			if err := e.sync(ctx); err != nil && ctx.Err() == nil {
				fmt.Println("cloudburrow: Kubernetes Engine nodes on VPC networks:", err)
			}
		}
	}()
}

// gkeNodesOf are the compute API's nodes of the clusters' listed nodes:
// those of a pool, with a pod range of the cluster's.
func gkeNodesOf(nn gke.NodeNetwork, nodes []cluster.NodeNet) []compute.GKENode {
	_, cr, err := net.ParseCIDR(nn.PodRange)
	if err != nil {
		return nil
	}
	var out []compute.GKENode
	for _, n := range nodes {
		pool, ok := nn.Pools[n.Pool]
		if !ok {
			continue
		}
		ip, _, err := net.ParseCIDR(n.PodCIDR)
		if err != nil || !cr.Contains(ip) {
			continue
		}
		out = append(out, compute.GKENode{Name: n.Name, Project: nn.Project, Zone: n.Zone, Network: nn.Network, Subnetwork: nn.Subnetwork,
			Cluster: nn.Cluster, Pool: n.Pool, MachineType: pool.MachineType, Tags: pool.Tags, ServiceAccount: pool.ServiceAccount,
			SecureTags: pool.SecureTags, Underlay: n.IP, PodRange: n.PodCIDR, ClusterPodRange: nn.PodRange})
	}
	return out
}

func (e *gkeVPCNodes) sync(ctx context.Context) error {
	api := e.svc.API()
	g := e.svc.gke
	if api == nil || g == nil || g.API() == nil || g.kind == nil {
		return nil
	}
	var nodes []compute.GKENode
	for _, nn := range g.API().NodeNetworks() {
		if !e.rulesMade[nn.Cluster] {
			// GKE's automatic rules (#2365, made with each cluster since)
			// for a cluster made before them, whose nodes' pods would
			// otherwise meet the implied deny between the nodes; once a
			// process, so a rule deleted by hand comes back at a restart
			// as Google says a changed GKE rule "might be reverted".
			if _, err := api.SetGKEClusterFirewalls(compute.GKEClusterFirewalls{Network: nn.Network, Subnetwork: nn.Subnetwork,
				Prefix: nn.FirewallPrefix, NodeTag: nn.NodeTag, PodRange: nn.PodRange, MasterRange: nn.MasterRange, IPv6Range: nn.IPv6Range}); err == nil {
				e.rulesMade[nn.Cluster] = true
			}
		}
		ns, err := g.kind.NodeNets(ctx, nn.Kind)
		if err != nil {
			continue // a cluster being made or deleted
		}
		nodes = append(nodes, gkeNodesOf(nn, ns)...)
	}
	states := api.SetGKENodes(nodes)
	if len(states) == 0 {
		e.last, e.at = map[string]string{}, map[string]time.Time{}
		return nil
	}
	underlay := e.instanceUnderlay(ctx)
	seen := map[string]bool{}
	var errs []string
	for _, st := range states {
		seen[st.Name] = true
		conf, ok := api.GKENodeConfig(st.Name, st.Project, st.Zone)
		if !ok {
			continue
		}
		conf = underlay + conf
		if e.last[st.Name] == conf && time.Since(e.at[st.Name]) < gkeNodesReapply {
			continue
		}
		cmd := exec.CommandContext(ctx, "docker", "exec", "-i", st.Name, "sh", "-c", gkeNodeScript)
		cmd.Stdin = strings.NewReader(conf)
		if out, err := cmd.CombinedOutput(); err != nil {
			errs = append(errs, fmt.Sprintf("%s: %v: %s", st.Name, err, vmTail(string(out), 3)))
			delete(e.last, st.Name)
			continue
		}
		e.last[st.Name], e.at[st.Name] = conf, time.Now()
	}
	for n := range e.last {
		if !seen[n] {
			delete(e.last, n)
			delete(e.at, n)
		}
	}
	for _, st := range states {
		e.readLogs(ctx, st)
	}
	for n := range e.logged {
		if !seen[n] {
			delete(e.logged, n)
		}
	}
	if len(errs) > 0 {
		return fmt.Errorf("%s", strings.Join(errs, "; "))
	}
	return nil
}

// readLogs writes the Firewall Rules Logging records of the connections
// the node's logged rules noted (compute.GKELogSetPrefix sets) since the
// last read.
func (e *gkeVPCNodes) readLogs(ctx context.Context, st compute.GKENodeState) {
	if !strings.Contains(e.last[st.Name], "set "+compute.GKELogSetPrefix) && !strings.Contains(e.last[st.Name], "set "+compute.GKEPolicyLogSetPrefix) {
		delete(e.logged, st.Name)
		return
	}
	out, err := exec.CommandContext(ctx, "docker", "exec", st.Name, "nft", "-j", "list", "table", "inet", "cloudburrow").Output()
	if err != nil {
		return
	}
	conns := gkeLogConns(out)
	prev := e.logged[st.Name]
	cur := map[string]bool{}
	for _, c := range conns {
		cur[c.key] = true
		if prev[c.key] {
			continue
		}
		e.svc.API().GKENodeFirewallLog(st.Name, st.Project, st.Zone, c.rule, c.src, c.dst, c.proto)
	}
	e.logged[st.Name] = cur
}

// gkeLogConn is one connection a node's log set holds.
type gkeLogConn struct {
	key, rule string
	src, dst  netip.AddrPort
	proto     int
}

// gkeLogConns are the connections the log sets of a node's table (nft -j
// list table) hold.
func gkeLogConns(out []byte) []gkeLogConn {
	var doc struct {
		Nftables []map[string]json.RawMessage `json:"nftables"`
	}
	if json.Unmarshal(out, &doc) != nil {
		return nil
	}
	var conns []gkeLogConn
	for _, item := range doc.Nftables {
		raw, ok := item["set"]
		if !ok {
			continue
		}
		var set struct {
			Name string            `json:"name"`
			Elem []json.RawMessage `json:"elem"`
		}
		if json.Unmarshal(raw, &set) != nil || (!strings.HasPrefix(set.Name, compute.GKELogSetPrefix) && !strings.HasPrefix(set.Name, compute.GKEPolicyLogSetPrefix)) {
			continue
		}
		rule := set.Name
		for _, el := range set.Elem {
			var v struct {
				Concat []any `json:"concat"`
				Elem   struct {
					Val struct {
						Concat []any `json:"concat"`
					} `json:"val"`
				} `json:"elem"`
			}
			if json.Unmarshal(el, &v) != nil {
				continue
			}
			c := v.Concat
			if c == nil {
				c = v.Elem.Val.Concat
			}
			if len(c) != 5 {
				continue
			}
			num := func(x any) int {
				switch t := x.(type) {
				case float64:
					return int(t)
				case string:
					return map[string]int{"tcp": 6, "udp": 17}[t]
				}
				return 0
			}
			sa, _ := c[0].(string)
			da, _ := c[2].(string)
			src, err1 := netip.ParseAddr(sa)
			dst, err2 := netip.ParseAddr(da)
			proto := num(c[4])
			if err1 != nil || err2 != nil || (proto != 6 && proto != 17) {
				continue
			}
			lc := gkeLogConn{rule: rule, src: netip.AddrPortFrom(src, uint16(num(c[1]))), dst: netip.AddrPortFrom(dst, uint16(num(c[3]))), proto: proto}
			lc.key = fmt.Sprintf("%s %d %s %s", rule, proto, lc.src, lc.dst)
			conns = append(conns, lc)
		}
	}
	return conns
}

// instanceUnderlay are the underlay lines of the instance's cluster: each
// node's pod range through the node's address on Docker's network, where
// the VMs' pods are. Read every 30 seconds.
func (e *gkeVPCNodes) instanceUnderlay(ctx context.Context) string {
	if time.Since(e.underlayAt) < 30*time.Second && e.underlay != "" {
		return e.underlay
	}
	vms := e.svc.vms
	if vms == nil || vms.installer == nil {
		return ""
	}
	out, err := vms.installer.Kubectl(ctx, "get", "nodes", "-o",
		`jsonpath={range .items[*]}{.spec.podCIDR} {.status.addresses[?(@.type=="InternalIP")].address}{"\n"}{end}`)
	if err != nil {
		return e.underlay
	}
	e.underlay, e.underlayAt = underlayLines(out), time.Now()
	return e.underlay
}

// underlayLines are kubectl's "CIDR ADDRESS" lines as underlay lines.
func underlayLines(out string) string {
	var lines []string
	for _, l := range strings.Split(out, "\n") {
		f := strings.Fields(l)
		if len(f) < 2 {
			continue
		}
		if _, _, err := net.ParseCIDR(f[0]); err != nil || net.ParseIP(f[1]).To4() == nil {
			continue
		}
		lines = append(lines, "underlay "+f[0]+" "+f[1]+"\n")
	}
	sort.Strings(lines)
	return strings.Join(lines, "")
}
