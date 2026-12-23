package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/netip"
	"sort"
	"strings"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/cluster"
	"github.com/cloudburrow/cloudburrow/internal/hostdocker"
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
var gkeNodeScript = `set -u
RUN=/run/cloudburrow-vpc
mkdir -p "$RUN"
cat > "$RUN/conf"
val() { sed -n "s/^$1 //p" "$RUN/conf" | head -n 1; }
vni=$(val vni); mtu=$(val mtu); addr=$(val addr); mac=$(val mac)
# vpc0 before the ruleset, down while new, so nothing crosses it before
# the firewall holds: Packet Mirroring's dup rules name it as their
# device, which nft resolves when it loads them, so a ruleset with one
# fails while vpc0 is missing (#2893: a node a policy selected before its
# first configuration never got vpc0), and binds to a vpc0 made again
# only when it is loaded again, here, after.
if [ -n "$vni" ] && { [ "$(cat "$RUN/vni" 2>/dev/null)" != "$vni" ] || ! ip link show vpc0 >/dev/null 2>&1; }; then
  ip link del vpc0 2>/dev/null
  ip link add vpc0 type vxlan id "$vni" dstport 4789 dev eth0 nolearning || { echo "cannot make vpc0" >&2; exit 1; }
  echo "$vni" > "$RUN/vni"
fi
# The firewall, atomically.
sed -n '/^nft$/,$p' "$RUN/conf" | sed 1d > "$RUN/ruleset"
# Packet Mirroring's tables (#2562) follow it in the ruleset, replaced
# with it.
{ echo "table inet cloudburrow"; echo "delete table inet cloudburrow"
  echo "table ip cloudburrow-mirror"; echo "delete table ip cloudburrow-mirror"
  echo "table ip6 cloudburrow-mirror"; echo "delete table ip6 cloudburrow-mirror"
  cat "$RUN/ruleset"; } > "$RUN/ruleset.nft"
# nft's error first: its rule and caret lines follow it, and the caller
# keeps only the last lines of the output.
nft -f "$RUN/ruleset.nft" 2> "$RUN/nft.err" || {
  cat "$RUN/nft.err" >&2
  echo "cannot apply the firewall rules: $(sed -n 's/.*Error: //p' "$RUN/nft.err" | head -n 1)" >&2; exit 1; }
# A control plane without a private endpoint has only its table.
if [ -z "$vni" ]; then ip link del vpc0 2>/dev/null; while ip rule del lookup 2563 2>/dev/null; do :; done; echo "table only"; exit 0; fi
max=$(( $(cat /sys/class/net/eth0/mtu) - 50 ))
[ "$mtu" -gt "$max" ] && mtu=$max
ip link set vpc0 address "$mac" mtu "$mtu" up
ip addr replace "$addr/32" dev vpc0
# An Autopilot node's control plane's private endpoint, beside it.
sed -n 's/^extraaddr //p' "$RUN/conf" > "$RUN/extra"
while read -r a; do ip addr replace "$a/32" dev vpc0; done < "$RUN/extra"
ip -4 -o addr show dev vpc0 | sed -n 's/.* inet \([0-9.]*\)\/.*/\1/p' | while read -r a; do
  [ "$a" = "$addr" ] || grep -qx "$a" "$RUN/extra" || ip addr del "$a/32" dev vpc0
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
# A peering control plane's routes to its own nodes' pods (#2563), for
# what it sends them (marked by its table's cp-route chain) only. Their
# replies arrive on vpc0 from addresses the main table routes over eth0
# (kindnet's), so vpc0's reverse-path check is loose.
sed -n 's/^cproute //p' "$RUN/conf" > "$RUN/cproutes"
while read -r cidr hop; do
  ip route replace "$cidr" via "$hop" dev vpc0 onlink src "$addr" table 2563
done < "$RUN/cproutes"
ip -4 route show table 2563 | while read -r cidr _; do
  grep -q "^$cidr " "$RUN/cproutes" || ip route del "$cidr" table 2563
done
if [ -s "$RUN/cproutes" ]; then
  ip rule show | grep -q 'fwmark 0x25630000/0xffff0000 lookup 2563' || ip rule add fwmark 0x25630000/0xffff0000 lookup 2563 priority 2563
  sysctl -w net.ipv4.conf.vpc0.rp_filter=2 >/dev/null
else
  while ip rule del lookup 2563 2>/dev/null; do :; done
fi
# The peers: a permanent neighbour and forwarding entry each.
sed -n 's/^peer //p' "$RUN/conf" > "$RUN/peers"
sed -n 's/^peer6 //p' "$RUN/conf" > "$RUN/peers6"
while read -r ip pmac pod; do
  ip neigh replace "$ip" lladdr "$pmac" dev vpc0 nud permanent
  bridge fdb replace "$pmac" dev vpc0 dst "$pod" self permanent
done < "$RUN/peers"
ip -4 neigh show dev vpc0 | while read -r ip _; do
  grep -q "^$ip " "$RUN/peers" || ip neigh del "$ip" dev vpc0
done
# A dual-stack cluster's node on the network's IPv6 too (#2483): its own
# /96's address, the network's dual-stack /64s on-link, other clusters'
# nodes' IPv6 pod ranges through their nodes, and each IPv6 peer.
addr6=$(val addr6)
if [ -n "$addr6" ]; then
  ip -6 addr replace "$addr6/128" dev vpc0 nodad
fi
ip -6 -o addr show dev vpc0 scope global | sed -n 's/.* inet6 \([0-9a-f:]*\)\/.*/\1/p' | while read -r a; do
  [ "$a" = "$addr6" ] || ip -6 addr del "$a/128" dev vpc0
done
sed -n 's/^route6 //p' "$RUN/conf" > "$RUN/routes6"
sed -n 's/^routevia6 //p' "$RUN/conf" > "$RUN/routesvia6"
sed -n 's/^peer6 //p' "$RUN/conf" > "$RUN/peers6"
if [ -n "$addr6" ]; then
  while read -r cidr; do
    ip -6 route replace "$cidr" dev vpc0 src "$addr6" proto 199
  done < "$RUN/routes6"
  while read -r cidr hop; do
    ip -6 route replace "$cidr" via "$hop" dev vpc0 onlink src "$addr6" proto 199
  done < "$RUN/routesvia6"
  while read -r ip pmac pod; do
    ip -6 neigh replace "$ip" lladdr "$pmac" dev vpc0 nud permanent
    bridge fdb replace "$pmac" dev vpc0 dst "$pod" self permanent
  done < "$RUN/peers6"
  ip6tables -t nat -C POSTROUTING -o vpc0 -j RETURN 2>/dev/null || ip6tables -t nat -I POSTROUTING 1 -o vpc0 -j RETURN 2>/dev/null
fi
ip -6 route show dev vpc0 proto 199 | while read -r cidr _; do
  grep -qx "$cidr" "$RUN/routes6" || grep -q "^$cidr " "$RUN/routesvia6" || ip -6 route del "$cidr" dev vpc0 proto 199
done
ip -6 neigh show dev vpc0 nud permanent | while read -r ip _; do
  grep -q "^$ip " "$RUN/peers6" || ip -6 neigh del "$ip" dev vpc0
done
bridge fdb show dev vpc0 | while read -r pmac kw dst _; do
  [ "$kw" = dst ] || continue
  case "$pmac" in 42:01:*|42:02:*) grep -q " $pmac " "$RUN/peers" "$RUN/peers6" || bridge fdb del "$pmac" dev vpc0 dst "$dst" self ;; esac
done
# The pods keep their addresses on the network, as a VPC-native
# cluster's do, to the IP masquerade agent's default non-masquerade
# destinations (#2417); to any other destination through vpc0 (a site's
# public range learned over a tunnel) they leave from the node's address.
# kind's masquerade leaves what leaves through vpc0 (ACCEPT ends the nat
# chain's walk).
# Rebuilt only when it changes: while it is rebuilt, kind's masquerade
# would take a new connection.
podrange=$(sed -n 's/^podrange //p' "$RUN/conf" | tr '\n' ' ')
mkey="$podrange $(sed -n 's/^nonmasq //p' "$RUN/conf" | tr '\n' ' ')"
if [ "$mkey" != "$(cat "$RUN/masq.key" 2>/dev/null)" ] || ! iptables -t nat -C CLOUDBURROW-MASQ -j ACCEPT 2>/dev/null; then
  iptables -t nat -N CLOUDBURROW-MASQ 2>/dev/null
  iptables -t nat -F CLOUDBURROW-MASQ
  if [ -n "$podrange" ]; then
    sed -n 's/^nonmasq //p' "$RUN/conf" | while read -r c; do iptables -t nat -A CLOUDBURROW-MASQ -d "$c" -j ACCEPT; done
    for r in $podrange; do iptables -t nat -A CLOUDBURROW-MASQ -s "$r" -j MASQUERADE; done
  fi
  iptables -t nat -A CLOUDBURROW-MASQ -j ACCEPT
  echo "$mkey" > "$RUN/masq.key"
fi
while iptables -t nat -D POSTROUTING -o vpc0 -j RETURN 2>/dev/null; do :; done
iptables -t nat -C POSTROUTING -o vpc0 -j CLOUDBURROW-MASQ 2>/dev/null || iptables -t nat -I POSTROUTING 1 -o vpc0 -j CLOUDBURROW-MASQ
# A load balancer's connections arrive from their clients' addresses
# (#2365, round 5): the relay's socket, marked, sends from the client's
# address; the mark goes to the connection (ct mark), and its replies get
# 0x2365, which rule 2365 delivers to the socket. The socket's own mark is
# not 0x2365: its packets route as any other's, to the pod or the node
# port, not back to itself.
nft -f - <<'NFT' || { echo "cannot apply the load balancers' source table" >&2; exit 1; }
table ip cloudburrow-lb
delete table ip cloudburrow-lb
table ip cloudburrow-lb {
  chain out {
    type route hook output priority mangle; policy accept;
    meta mark & 0x23650000 == 0x23650000 ct mark set ct mark | 0x23650000
  }
  chain pre {
    type filter hook prerouting priority mangle; policy accept;
    ct mark & 0x23650000 == 0x23650000 meta mark set meta mark | 0x2365
  }
}
NFT
ip rule show | grep -q 'fwmark 0x2365/0x2365 lookup 2365' || {
  while ip rule del lookup 2365 2>/dev/null; do :; done
  ip rule add fwmark 0x2365/0x2365 lookup 2365 priority 2365
}
ip route replace local 0.0.0.0/0 dev lo table 2365
# The same for an IPv6 rule's clients (#2481), on a dual-stack cluster's
# node.
if [ -f /proc/net/if_inet6 ]; then
  nft -f - <<'NFT' || echo "cannot apply the load balancers' IPv6 source table" >&2
table ip6 cloudburrow-lb6
delete table ip6 cloudburrow-lb6
table ip6 cloudburrow-lb6 {
  chain out {
    type route hook output priority mangle; policy accept;
    meta mark & 0x23650000 == 0x23650000 ct mark set ct mark | 0x23650000
  }
  chain pre {
    type filter hook prerouting priority mangle; policy accept;
    ct mark & 0x23650000 == 0x23650000 meta mark set meta mark | 0x2365
  }
}
NFT
  ip -6 rule show | grep -q 'fwmark 0x2365/0x2365 lookup 2365' || {
    while ip -6 rule del lookup 2365 2>/dev/null; do :; done
    ip -6 rule add fwmark 0x2365/0x2365 lookup 2365 priority 2365
  }
  ip -6 route replace local ::/0 dev lo table 2365 2>/dev/null
fi
# The node's relay to the load balancers its network reaches (#2365,
# round 5, compute's gkenoderelay.go): restarted when its lines change or
# it is gone.
sed -n 's/^noderelay //p' "$RUN/conf" > "$RUN/noderelay.new"
rkey="$(val relayhost) $(val relayport) $addr $(cat "$RUN/noderelay.new")"
rpid=$(cat "$RUN/noderelay.pid" 2>/dev/null)
ralive=""
[ -n "$rpid" ] && kill -0 "$rpid" 2>/dev/null && ralive=1
if [ "$rkey" != "$(cat "$RUN/noderelay.key" 2>/dev/null)" ] || { [ -z "$ralive" ] && [ -s "$RUN/noderelay.new" ]; }; then
  [ -n "$ralive" ] && kill "$rpid"
  rm -f "$RUN/noderelay.pid"
  mv "$RUN/noderelay.new" "$RUN/noderelay"
  if [ -s "$RUN/noderelay" ]; then
    cat > "$RUN/noderelay.pl" <<'PERL'
` + gkeNodeRelayDaemon + `PERL
    setsid perl "$RUN/noderelay.pl" "$(val relayhost)" "$(val relayport)" "$addr" "$RUN/noderelay" </dev/null >/dev/null 2>&1 &
    echo $! > "$RUN/noderelay.pid"
  fi
  echo "$rkey" > "$RUN/noderelay.key"
fi
echo "vpc0 $addr (VNI $vni), $(wc -l < "$RUN/peers") peers, $(grep -c ' comment ' "$RUN/ruleset") firewall entries, $(wc -l < "$RUN/noderelay") relayed"
`

// gkeNodeRelayDaemon is a node's relay (#2365, round 5; compute's
// gkenoderelay.go): ARGV are the relay's host and port on this machine,
// the node's address on its network and the file of "LOCAL PROTO HEADER"
// lines. It listens on the node's address at each LOCAL, where the
// node's table sends what the node and its pods address to a load
// balancer's address and port, and carries each TCP connection (a child
// each) or UDP flow (a client's address and port, idle for 600 seconds at
// most) to the relay over TCP, after HEADER (hex) with the client's
// address and port as its source; a UDP flow's datagrams are framed (a
// 2-byte big-endian length and the datagram) both ways, as the guests'
// udprelay frames them.
const gkeNodeRelayDaemon = `use strict; use warnings; use Socket qw(:DEFAULT inet_pton inet_ntop unpack_sockaddr_in6 sockaddr_family AF_INET6); use IO::Socket::INET; use IO::Socket::IP; use IO::Select;
$SIG{CHLD}='IGNORE';
my ($host,$rport,$addr,$conf)=@ARGV;
open(my $f,'<',$conf) or die "conf: $!";
my $sel=IO::Select->new; my (%kind,%hdr,@ls);
while(<$f>){my ($lp,$proto,$hex,$at)=split ' '; next unless defined $hex; $at=$addr unless defined $at;
 my $s=$proto eq 'udp' ? IO::Socket::IP->new(LocalHost=>$at,LocalPort=>$lp,Proto=>'udp',ReuseAddr=>1)
  : IO::Socket::IP->new(LocalHost=>$at,LocalPort=>$lp,Proto=>'tcp',Listen=>128,ReuseAddr=>1);
 next unless $s; $kind{fileno $s}=$proto; $hdr{fileno $s}=pack('H*',$hex); push @ls,$s; $sel->add($s);}
close $f;
sub head {my ($h,$ip,$port)=@_; if((ord(substr($h,13,1))&0xf0)==0x20){substr($h,16,16)=inet_pton(AF_INET6,$ip); substr($h,48,2)=pack('n',$port); return $h}
 substr($h,16,4)=inet_aton($ip); substr($h,24,2)=pack('n',$port); return $h;}
my (%flow,%peer,%buf,%seen);
sub drop {my $k=shift; my $t=$flow{$k} or return; $sel->remove($t); delete $peer{fileno $t}; close $t;
 delete $flow{$k}; delete $buf{$k}; delete $seen{$k};}
while(1){
 for my $h ($sel->can_read(5)){
  my $fn=fileno $h;
  if(exists $peer{$fn}){my ($k,$u,$from)=@{$peer{$fn}}; my $c; my $n=sysread($h,$c,65537);
   if(!$n){drop($k); next} $buf{$k}.=$c; $seen{$k}=time;
   while(length($buf{$k})>=2){my $l=unpack('n',$buf{$k}); last if length($buf{$k})<2+$l;
    send($u,substr($buf{$k},2,$l),0,$from); $buf{$k}=substr($buf{$k},2+$l);}
   next;}
  my $proto=$kind{$fn} or next;
  if($proto eq 'tcp'){my $c=$h->accept or next; my $pid=fork;
   if(!defined $pid || $pid){close $c; next}
   close $_ for @ls; close $_ for values %flow;
   my $t=IO::Socket::INET->new(PeerAddr=>$host,PeerPort=>$rport,Proto=>'tcp') or exit 0;
   binmode $t; binmode $c; syswrite($t,head($hdr{$fn},$c->peerhost,$c->peerport)) or exit 0;
   my $s2=IO::Select->new($c,$t);
   while(my @r=$s2->can_read){for my $x (@r){my $d; my $n=sysread($x,$d,65536); my $o=$x==$c ? $t : $c;
    if(!$n){exit 0 if $x==$t; $s2->remove($c); shutdown($t,1); next} syswrite($o,$d) or exit 0;}}
   exit 0;}
  my $d; my $from=recv($h,$d,65535,0); next unless defined $from;
  my $k=$fn.'|'.unpack('H*',$from); my $t=$flow{$k};
  if(!$t){my ($pp,$pa)=sockaddr_family($from)==AF_INET6 ? unpack_sockaddr_in6($from) : sockaddr_in($from);
   $t=IO::Socket::INET->new(PeerAddr=>$host,PeerPort=>$rport,Proto=>'tcp') or next; binmode $t;
   syswrite($t,head($hdr{$fn},sockaddr_family($from)==AF_INET6 ? inet_ntop(AF_INET6,$pa) : inet_ntoa($pa),$pp));
   $flow{$k}=$t; $peer{fileno $t}=[$k,$h,$from]; $buf{$k}=''; $sel->add($t);}
  $seen{$k}=time; syswrite($t,pack('n',length $d).$d) or drop($k);}
 for my $k (keys %seen){drop($k) if time-$seen{$k}>600}}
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
	// backfilled is set once the clusters made before #2444 were given
	// their pod ranges as subnet secondary ranges (#2546).
	backfilled bool
	// lbs are the clusters' LoadBalancer Services' load balancers
	// (gkeservicelb.go).
	lbs *gkeServiceLBs
	// listed are each cluster's nodes and control plane as its last
	// listing that succeeded gave them (listedOrKept).
	listed map[string]gkeListed
	// masq are each cluster's ip-masq-agent configuration as last read
	// (gkeipmasq.go, #2444).
	masq map[string]*gkeMasq
}

// gkeListed is one cluster's nodes and control plane from one listing.
type gkeListed struct {
	nodes  []compute.GKENode
	master *compute.GKEMaster
}

// listedOrKept is a running cluster's nodes and control plane for this
// pass: those listed now when its listing succeeded (ok), else those of
// its last listing (#2495). On GCP a node's internal addresses do not
// change while its instance lives, so a node missing from one listing
// (the cluster's kubectl failing for a moment) keeps its IPv4 and IPv6
// addresses and its pod ranges, rather than dropping out and coming back
// as a new node with new addresses. The clusters not in running are
// forgotten.
func (e *gkeVPCNodes) listedOrKept(cluster string, now gkeListed, ok bool, running map[string]bool) gkeListed {
	if e.listed == nil {
		e.listed = map[string]gkeListed{}
	}
	for c := range e.listed {
		if !running[c] {
			delete(e.listed, c)
		}
	}
	if !ok {
		return e.listed[cluster]
	}
	e.listed[cluster] = now
	return now
}

func (s *computeService) startGKENodes(ctx context.Context) {
	e := &gkeVPCNodes{svc: s, last: map[string]string{}, at: map[string]time.Time{}, logged: map[string]map[string]bool{}, rulesMade: map[string]bool{},
		lbs: newGKEServiceLBs(s, s.gkeLB, s.gkeLBFile)}
	e.lbs.ctx = ctx
	s.gkeLBs.Store(e.lbs)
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
	var crs []*net.IPNet
	for _, r := range append([]string{nn.PodRange}, nn.ExtraPodRanges...) {
		if _, cr, err := net.ParseCIDR(r); err == nil {
			crs = append(crs, cr)
		}
	}
	if len(crs) == 0 {
		return nil
	}
	var out []compute.GKENode
	for _, n := range nodes {
		if n.ControlPlane() {
			// An Autopilot cluster's one node is its control plane's
			// container; a Standard cluster's control plane is no node.
			if !nn.Autopilot {
				continue
			}
			n.Pool, n.Zone = nn.AutopilotPool, nn.AutopilotZone
		}
		pool, ok := nn.Pools[n.Pool]
		if !ok {
			continue
		}
		ip, _, err := net.ParseCIDR(n.PodCIDR)
		if err != nil {
			continue
		}
		in := false
		for _, cr := range crs {
			in = in || cr.Contains(ip)
		}
		if !in {
			continue
		}
		out = append(out, compute.GKENode{Name: n.Name, Project: nn.Project, Zone: n.Zone, Network: nn.Network, Subnetwork: nn.Subnetwork,
			Cluster: nn.Cluster, Pool: n.Pool, MachineType: pool.MachineType, Tags: pool.Tags, ServiceAccount: pool.ServiceAccount,
			SecureTags: pool.SecureTags, Underlay: n.IP, PodRange: n.PodCIDR, ClusterPodRange: nn.PodRange, ExtraPodRanges: nn.ExtraPodRanges, PodRange6: n.PodCIDR6})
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
	var masters []compute.GKEMaster
	gw := e.gateway(ctx)
	if !e.backfilled {
		// Once a process: a cluster made before #2444 gets its
		// GKE-managed pod range (gke/ranges2546.go).
		g.API().BackfillPodRanges()
		e.backfilled = true
	}
	nns := g.API().NodeNetworks()
	running := map[string]bool{}
	for _, nn := range nns {
		running[nn.Cluster] = true
	}
	for _, nn := range nns {
		if !e.rulesMade[nn.Cluster] {
			// GKE's automatic rules (#2365, made with each cluster since)
			// for a cluster made before them, whose nodes' pods would
			// otherwise meet the implied deny between the nodes; once a
			// process, so a rule deleted by hand comes back at a restart
			// as Google says a changed GKE rule "might be reverted".
			if _, err := api.SetGKEClusterFirewalls(compute.GKEClusterFirewalls{Network: nn.Network, Subnetwork: nn.Subnetwork,
				Prefix: nn.FirewallPrefix, NodeTag: nn.NodeTag, PodRange: nn.PodRange, ExtraPodRanges: nn.ExtraPodRanges, MasterRange: nn.MasterRange, IPv6Range: nn.IPv6Range}); err == nil {
				e.rulesMade[nn.Cluster] = true
			}
		}
		var now gkeListed
		ns, err := g.kind.NodeNets(ctx, nn.Kind)
		if err == nil {
			now.nodes = gkeNodesOf(nn, ns)
			exempt := e.exempt(ctx, ns)
			for i := range now.nodes {
				now.nodes[i].Exempt = exempt
			}
			if m, ok := e.masterOf(ctx, nn, ns, gw); ok {
				now.master = &m
			}
		}
		// A cluster being made or deleted has no listing yet or any more;
		// a running cluster's failed listing keeps its last (#2495).
		l := e.listedOrKept(nn.Cluster, now, err == nil, running)
		// The cluster's ip-masq-agent ConfigMap (#2444, gkeipmasq.go).
		if e.masq == nil {
			e.masq = map[string]*gkeMasq{}
		}
		e.masq[nn.Cluster] = masqOf(ctx, g.kind, nn, e.masq[nn.Cluster], time.Now())
		dests, custom := e.masq[nn.Cluster].destinations()
		for i := range l.nodes {
			n := l.nodes[i]
			n.NonMasquerade, n.MasqCustom = dests, custom
			nodes = append(nodes, n)
		}
		if l.master != nil {
			masters = append(masters, *l.master)
		}
	}
	for c := range e.masq {
		if !running[c] {
			delete(e.masq, c)
		}
	}
	api.SetGKEMasters(masters)
	states := api.SetGKENodes(nodes)
	// The clusters' LoadBalancer Services, on the nodes the API took.
	e.lbs.sync(ctx, nns, states)
	errs := e.syncMasters(ctx, masters)
	if len(states) == 0 {
		for n := range e.last {
			if !strings.HasPrefix(n, masterKey) {
				delete(e.last, n)
				delete(e.at, n)
			}
		}
		if len(errs) > 0 {
			return fmt.Errorf("%s", strings.Join(errs, "; "))
		}
		return nil
	}
	underlay := e.instanceUnderlay(ctx)
	seen := map[string]bool{}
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
		cmd := hostdocker.CommandContext(ctx, "docker", "exec", "-i", st.Name, "sh", "-c", gkeNodeScript)
		cmd.Stdin = strings.NewReader(conf)
		if out, err := cmd.CombinedOutput(); err != nil {
			errs = append(errs, fmt.Sprintf("%s: %v: %s", st.Name, err, vmTail(string(out), 3)))
			delete(e.last, st.Name)
			continue
		}
		e.last[st.Name], e.at[st.Name] = conf, time.Now()
	}
	for n := range e.last {
		if !seen[n] && !strings.HasPrefix(n, masterKey) {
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
	out, err := hostdocker.CommandContext(ctx, "docker", "exec", st.Name, "nft", "-j", "list", "table", "inet", "cloudburrow").Output()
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

// masterKey prefixes a control plane's entries in gkeVPCNodes.last.
const masterKey = "master:"

// gateway is the kind network's gateway, "" when unknown.
func (e *gkeVPCNodes) gateway(ctx context.Context) string {
	g := e.svc.gke
	if g == nil || g.kind == nil {
		return ""
	}
	gw, _ := g.kind.Gateway(ctx)
	return gw
}

// exempt are the addresses a cluster's nodes and pods reach outside
// their firewall: its control plane, the instance's nodes (the VXLAN
// underlay and CloudBurrow's endpoints), the kind network's gateway and
// the address pods reach this machine at.
func (e *gkeVPCNodes) exempt(ctx context.Context, ns []cluster.NodeNet) []string {
	var out []string
	for _, n := range ns {
		if n.ControlPlane() {
			out = append(out, n.IP)
		}
	}
	for _, l := range strings.Split(e.instanceUnderlay(ctx), "\n") {
		if f := strings.Fields(l); len(f) == 3 {
			out = append(out, f[2])
		}
	}
	if gw := e.gateway(ctx); gw != "" {
		out = append(out, gw)
	}
	if e.svc.hostAddress != nil {
		if a := e.svc.hostAddress(); a != "" {
			out = append(out, a)
		}
	}
	sort.Strings(out)
	return out
}

// masterOf is a cluster's control plane on its network: one with a
// private endpoint, or whose public endpoint this machine may not reach;
// ok is false for neither, or when its control plane container is not
// listed.
func (e *gkeVPCNodes) masterOf(ctx context.Context, nn gke.NodeNetwork, ns []cluster.NodeNet, gw string) (compute.GKEMaster, bool) {
	cp := nn.ControlPlane
	if cp.PrivateEndpoint == "" && cp.PublicHost {
		return compute.GKEMaster{}, false
	}
	var under, node string
	for _, n := range ns {
		if n.ControlPlane() {
			under = n.IP
			if nn.Autopilot {
				node = n.Name
			}
		}
	}
	if under == "" {
		return compute.GKEMaster{}, false
	}
	m := compute.GKEMaster{Cluster: nn.Cluster, Project: nn.Project, Network: nn.Network, Subnetwork: nn.Subnetwork,
		Container: nn.Kind + "-control-plane", Underlay: under, IP: cp.PrivateEndpoint, Range: cp.Range, Peering: cp.Peering,
		Region: cp.Region, GlobalAccess: cp.GlobalAccess, Enforce: cp.Enforce, Authorized: cp.Authorized,
		ClusterRanges: cp.ClusterRanges, PublicHost: cp.PublicHost, Node: node}
	if cp.Subnetwork != "" {
		m.Subnetwork = cp.Subnetwork
	}
	// The public endpoint's gate only where CloudBurrow keeps its own
	// way in (cluster.HasInternalPort), never locking itself out of a
	// cluster made before it.
	if !cp.PublicHost && e.svc.gke.kind.HasInternalPort(ctx, nn.Kind) {
		m.HostGateway = gw
	}
	return m, true
}

// syncMasters applies the control planes' configurations
// (compute.GKEMasterConfig) to their containers, as the nodes'.
func (e *gkeVPCNodes) syncMasters(ctx context.Context, ms []compute.GKEMaster) []string {
	api := e.svc.API()
	underlay := e.instanceUnderlay(ctx)
	var errs []string
	seen := map[string]bool{}
	for _, m := range ms {
		conf, ok := api.GKEMasterConfig(m.Cluster)
		if !ok {
			continue
		}
		key := masterKey + m.Container
		seen[key] = true
		if m.IP != "" {
			conf = underlay + conf
		}
		if e.last[key] == conf && time.Since(e.at[key]) < gkeNodesReapply {
			continue
		}
		cmd := hostdocker.CommandContext(ctx, "docker", "exec", "-i", m.Container, "sh", "-c", gkeNodeScript)
		cmd.Stdin = strings.NewReader(conf)
		if out, err := cmd.CombinedOutput(); err != nil {
			errs = append(errs, fmt.Sprintf("%s: %v: %s", m.Container, err, vmTail(string(out), 3)))
			delete(e.last, key)
			continue
		}
		e.last[key], e.at[key] = conf, time.Now()
	}
	for k := range e.last {
		if strings.HasPrefix(k, masterKey) && !seen[k] {
			// A control plane no longer gated: its table goes.
			_ = hostdocker.CommandContext(ctx, "docker", "exec", strings.TrimPrefix(k, masterKey), "sh", "-c",
				"nft delete table inet cloudburrow 2>/dev/null; nft delete table ip cloudburrow-mirror 2>/dev/null; nft delete table ip6 cloudburrow-mirror 2>/dev/null; ip link del vpc0 2>/dev/null; while ip rule del lookup 2563 2>/dev/null; do :; done; true").Run()
			delete(e.last, k)
			delete(e.at, k)
		}
	}
	return errs
}
