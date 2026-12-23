package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"net"
	"net/netip"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/cluster"
	"github.com/cloudburrow/cloudburrow/internal/gkelb"
	"github.com/cloudburrow/cloudburrow/internal/hostdocker"
	"github.com/cloudburrow/cloudburrow/internal/service/compute"
	"github.com/cloudburrow/cloudburrow/internal/service/gke"
	"golang.org/x/time/rate"
	corev1 "k8s.io/api/core/v1"
)

// Kubernetes Engine's LoadBalancer Services (#2365, round 4). GKE's load
// balancer controllers give each a passthrough Network Load Balancer in
// Compute Engine, and so does the loop below, with each sync of the nodes
// (computegkenodes.go): for each cluster on a VPC network it reads the
// Services of type LoadBalancer and has internal/gkelb make, change and
// delete their Compute Engine resources through the instance's compute
// API, with GKE's names; it puts the load balancer's address in the
// Service's status and GKE's finalizer on the Service while the load
// balancer exists, and removes the finalizer once it is gone.
//
// The load balancers' data path (internal/service/compute's lbplane.go)
// sends a Service's connection to a node: gkeLBRoutes, which this loop
// keeps, is the Service's node port for each of the forwarding rule's
// ports, and GKENodeDial connects, inside the node's container, to the
// node's own address on that node port, where kube-proxy takes it to a
// serving pod, as on Google it takes a packet sent to the load balancer's
// address. A health check's probe connects to the node's address on the
// probed port: kube-proxy's health server (10256) for a Cluster Service,
// the Service's healthCheckNodePort for a Local one.

// gkeLBRoutes are the Services' node ports and the nodes' addresses.
type gkeLBRoutes struct {
	mu sync.Mutex
	// byCluster are each cluster's rules: each forwarding rule's TCP and
	// UDP ports and each one's node port.
	byCluster map[string]map[string]ruleRoute
	// underlay is each node's address on Docker's network; underlay6
	// its IPv6 address there, which a dual-stack cluster's IPv6 rules
	// reach its node ports on (#2426), looked up when first wanted.
	underlay, underlay6 map[string]string
	// opaque are the nodes where a client's address could not be kept
	// (gkeNodeSourceScript's exit 3), logged once each.
	opaque map[string]bool
}

// ruleRoute is one forwarding rule's ports: each TCP and UDP port's node
// port; v6 an IPv6 rule's, whose connections reach the node's IPv6
// address (#2426).
type ruleRoute struct {
	tcp, udp map[int]int
	v6       bool
}

func newGKELBRoutes() *gkeLBRoutes {
	return &gkeLBRoutes{byCluster: map[string]map[string]ruleRoute{}, underlay: map[string]string{}, underlay6: map[string]string{},
		opaque: map[string]bool{}}
}

// gkeNodeIPv6 is node's IPv6 address on Docker's network: a dual-stack
// cluster's node takes one on kind's network, which kube-proxy serves
// the IPv6 node ports on.
var gkeNodeIPv6 = func(node string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	out, err := hostdocker.CommandContext(ctx, "docker", "inspect", "-f", "{{range .NetworkSettings.Networks}}{{.GlobalIPv6Address}} {{end}}", node).Output()
	if err != nil {
		return "", err
	}
	for _, f := range strings.Fields(string(out)) {
		if a, err := netip.ParseAddr(f); err == nil && a.Is6() {
			return a.String(), nil
		}
	}
	return "", fmt.Errorf("node %s has no IPv6 address", node)
}

func (r *gkeLBRoutes) rule(rule string) (ruleRoute, bool) {
	for _, rules := range r.byCluster {
		if m, ok := rules[rule]; ok {
			return m, true
		}
	}
	return ruleRoute{}, false
}

func sortedPorts(m map[int]int) []int {
	out := make([]int, 0, len(m))
	for p := range m {
		out = append(out, p)
	}
	sort.Ints(out)
	return out
}

// GKERulePorts are a Service's forwarding rule's TCP and UDP ports.
func (r *gkeLBRoutes) GKERulePorts(rule string) ([]int, []int) {
	if r == nil {
		return nil, nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	m, ok := r.rule(rule)
	if !ok {
		return nil, nil
	}
	return sortedPorts(m.tcp), sortedPorts(m.udp)
}

// target is where in node a connection to rule's port goes: the node's
// address and the Service's node port for the protocol, or port itself
// for a probe (rule "").
func (r *gkeLBRoutes) target(node, rule string, port int, udp bool) (string, int, error) {
	if r == nil {
		return "", 0, errors.New("no Kubernetes Engine nodes")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	ip := r.underlay[node]
	if ip == "" {
		return "", 0, fmt.Errorf("node %s has no address", node)
	}
	if rule == "" {
		return ip, port, nil
	}
	m, _ := r.rule(rule)
	if m.v6 {
		ip = r.underlay6[node]
		if ip == "" {
			a, err := gkeNodeIPv6(node)
			if err != nil {
				return "", 0, err
			}
			ip, r.underlay6[node] = a, a
		}
	}
	np := m.tcp[port]
	if udp {
		np = m.udp[port]
	}
	if np == 0 {
		return "", 0, fmt.Errorf("no node port of %s's port %d", rule, port)
	}
	return ip, np, nil
}

// gkeNodeSourceMark marks a relay socket that sends from its client's
// address inside a node (SO_MARK); the node's cloudburrow-lb table
// carries it to the connection (ct mark), and its replies get the mark
// 0x2365, which the node's rule 2365 delivers to the socket
// (gkeNodeScript). The socket's own packets keep their routes: with the
// reply mark they would be delivered to the node itself (2026-12-02).
const gkeNodeSourceMark = 0x23650000

// gkeNodeSourceScript connects (TCP, or a connected UDP socket for
// "udp") inside a node to ARGV[1]:ARGV[2], the node's address (IPv4, or
// IPv6 for an IPv6 rule, #2426) and a node port, from ARGV[3]:ARGV[4]
// when ARGV[3] is not "" (IP_TRANSPARENT, or IPV6_TRANSPARENT for an
// IPv6 client of an IPv6 rule (#2481), and
// SO_MARK, so the pods see the client's address as kube-proxy passes it
// on, #2365 round 5), and answers "+" once connected: a node that does
// not take the connection is an error of the dial, and the load balancer
// tries another. It exits 3 when the client's address cannot be taken.
// TCP is carried as bytes, UDP as frames (a 2-byte big-endian length and
// the datagram), as udpRelayScript's.
const gkeNodeSourceScript = `use Socket; use IO::Select; binmode STDIN; binmode STDOUT; $|=1;
my ($proto,$ip,$port,$sip,$sport)=@ARGV; my $udp=$proto eq "udp"; my $v6=$ip=~/:/;
socket(my $s,$v6?Socket::PF_INET6():PF_INET,$udp?SOCK_DGRAM:SOCK_STREAM,0) or exit 1;
if(defined $sip && $sip ne "" && $v6){
 setsockopt($s,41,75,pack("i",1)) or exit 3; setsockopt($s,SOL_SOCKET,36,pack("i",0x23650000)) or exit 3;
 my $a=Socket::inet_pton(Socket::AF_INET6(),$sip) or exit 3;
 bind($s,Socket::pack_sockaddr_in6($sport,$a)) or bind($s,Socket::pack_sockaddr_in6(0,$a)) or exit 3;}
elsif(defined $sip && $sip ne ""){
 setsockopt($s,0,19,pack("i",1)) or exit 3; setsockopt($s,SOL_SOCKET,36,pack("i",0x23650000)) or exit 3;
 bind($s,sockaddr_in($sport,inet_aton($sip))) or bind($s,sockaddr_in(0,inet_aton($sip))) or exit 3;}
$SIG{ALRM}=sub{exit 1}; alarm 8;
connect($s,$v6?Socket::pack_sockaddr_in6($port,Socket::inet_pton(Socket::AF_INET6(),$ip)):sockaddr_in($port,inet_aton($ip))) or exit 1; alarm 0;
syswrite(STDOUT,"+"); my $sel=IO::Select->new(\*STDIN,$s);
if($udp){while(my @r=$sel->can_read){for my $h(@r){
 if($h==$s){my $d; defined(recv($s,$d,65535,0)) or next; syswrite(STDOUT,pack("n",length $d).$d);}
 else{my $l; sysread(STDIN,$l,2)==2 or exit 0; my $n=unpack("n",$l); my $d="";
  while(length($d)<$n){my $c; sysread(STDIN,$c,$n-length($d)) or exit 0; $d.=$c} send($s,$d,0);}}}}
while(my @r=$sel->can_read){for my $h(@r){my $d; my $n=sysread($h,$d,65536);
 if(!$n){exit 0 if $h==$s; $sel->remove(\*STDIN); shutdown($s,1); next}
 if($h==$s){syswrite(STDOUT,$d) or exit 0} else {syswrite($s,$d) or exit 0}}}`

// GKERulePorts implements compute.LBGKENodes.
func (l *computeLB) GKERulePorts(rule string) ([]int, []int) { return l.gke.GKERulePorts(rule) }

// gkeNodeSource is the client address the pods are to see, "" for the
// node's own: an address of the node address ip's family (an IPv6 rule's
// client is IPv6, #2481) that is not this machine's loopback.
func gkeNodeSource(src netip.AddrPort, ip string) (string, string) {
	to, err := netip.ParseAddr(ip)
	if !src.IsValid() || err != nil || src.Addr().Unmap().Is4() != to.Is4() || src.Addr().IsLoopback() || src.Addr().IsUnspecified() {
		return "", "0"
	}
	return src.Addr().String(), strconv.Itoa(int(src.Port()))
}

// gkeNodeExec starts the source script in node for proto to ip:port
// from src, and waits for its "+".
func gkeNodeExec(ctx context.Context, node, proto, ip string, port int, src netip.AddrPort) (inW *os.File, outR *os.File, cancel context.CancelFunc, err error) {
	sip, sport := gkeNodeSource(src, ip)
	inR, inW, err := os.Pipe()
	if err != nil {
		return nil, nil, nil, err
	}
	outR, outW, err := os.Pipe()
	if err != nil {
		inR.Close()
		inW.Close()
		return nil, nil, nil, err
	}
	bg, cancel := context.WithCancel(context.Background())
	cmd := hostdocker.CommandContext(bg, "docker", "exec", "-i", node, "perl", "-e", gkeNodeSourceScript, proto, ip, strconv.Itoa(port), sip, sport)
	stderr := &gkeExecStderr{max: 1024}
	cmd.Stdin, cmd.Stdout, cmd.Stderr = inR, outW, stderr
	if err := cmd.Start(); err != nil {
		cancel()
		inR.Close()
		inW.Close()
		outR.Close()
		outW.Close()
		return nil, nil, nil, err
	}
	inR.Close()
	outW.Close()
	done := make(chan int, 1)
	go func() {
		_ = cmd.Wait()
		done <- cmd.ProcessState.ExitCode()
	}()
	ack := make(chan error, 1)
	go func() {
		b := make([]byte, 1)
		_, err := outR.Read(b)
		if err == nil && b[0] != '+' {
			err = errors.New("unexpected relay answer")
		}
		if err != nil {
			select {
			case code := <-done:
				if code == 3 {
					err = errGKENodeOpaque
				}
			case <-time.After(2 * time.Second):
			}
		}
		ack <- err
	}()
	t := time.NewTimer(10 * time.Second)
	defer t.Stop()
	select {
	case err = <-ack:
	case <-ctx.Done():
		err = ctx.Err()
	case <-t.C:
		err = errors.New("timed out")
	}
	if err != nil {
		_ = inW.Close()
		_ = outR.Close()
		cancel()
		if msg := stderr.String(); msg != "" && !errors.Is(err, errGKENodeOpaque) {
			err = fmt.Errorf("%w: %s", err, msg)
		}
		return nil, nil, nil, err
	}
	return inW, outR, cancel, nil
}

// gkeExecStderr keeps the last max bytes written to it.
type gkeExecStderr struct {
	mu  sync.Mutex
	max int
	b   []byte
}

func (t *gkeExecStderr) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.b = append(t.b, p...)
	if len(t.b) > t.max {
		t.b = t.b[len(t.b)-t.max:]
	}
	return len(p), nil
}

func (t *gkeExecStderr) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return strings.TrimSpace(string(t.b))
}

// errGKENodeOpaque is a node that could not send from the client's
// address.
var errGKENodeOpaque = errors.New("the node cannot send from the client's address")

// gkeNodeStart is gkeNodeExec from src, again from the node's own
// address when the node cannot send from src (logged once a node).
func (l *computeLB) gkeNodeStart(ctx context.Context, node, proto, ip string, port int, src netip.AddrPort) (*os.File, *os.File, context.CancelFunc, error) {
	in, out, cancel, err := gkeNodeExec(ctx, node, proto, ip, port, src)
	if errors.Is(err, errGKENodeOpaque) {
		l.gke.mu.Lock()
		first := !l.gke.opaque[node]
		l.gke.opaque[node] = true
		l.gke.mu.Unlock()
		if first {
			fmt.Println("cloudburrow: Kubernetes Engine node", node+": the pods see the node's address, not the load balancer's clients'")
		}
		in, out, cancel, err = gkeNodeExec(ctx, node, proto, ip, port, netip.AddrPort{})
	}
	if err != nil {
		return nil, nil, nil, fmt.Errorf("node %s, %s:%d/%s: %w", node, ip, port, proto, err)
	}
	return in, out, cancel, nil
}

// GKENodeDial implements compute.LBGKENodes: a connection, through docker
// exec into the node's container, to the node's address on the Service's
// node port, from the client's address.
func (l *computeLB) GKENodeDial(ctx context.Context, node, rule string, port int, src netip.AddrPort) (net.Conn, error) {
	ip, p, err := l.gke.target(node, rule, port, false)
	if err != nil {
		return nil, err
	}
	if rule == "" {
		src = netip.AddrPort{} // a health check's probe
	}
	in, out, cancel, err := l.gkeNodeStart(ctx, node, "tcp", ip, p, src)
	if err != nil {
		return nil, err
	}
	return &gkeNodeConn{execConn: &execConn{in: in, out: out, cancel: cancel, remote: net.JoinHostPort(ip, strconv.Itoa(p))}, out: out}, nil
}

// GKENodeUDP implements compute.LBGKENodes: a datagram channel, through
// docker exec into the node's container, to the node's address on the
// Service's UDP node port, from the client's address.
func (l *computeLB) GKENodeUDP(ctx context.Context, node, rule string, port int, src netip.AddrPort) (compute.DatagramConn, error) {
	ip, p, err := l.gke.target(node, rule, port, true)
	if err != nil {
		return nil, err
	}
	in, out, cancel, err := l.gkeNodeStart(ctx, node, "udp", ip, p, src)
	if err != nil {
		return nil, err
	}
	return &execDatagrams{in: in, out: bufio.NewReader(out), cancel: func() { cancel(); _ = out.Close() }}, nil
}

// gkeNodeConn is an execConn whose writing side closes on its own (the
// relay then half-closes the socket), and whose Close closes its reading
// side too.
type gkeNodeConn struct {
	*execConn
	out *os.File
}

func (c *gkeNodeConn) CloseWrite() error { return c.in.Close() }

func (c *gkeNodeConn) Close() error {
	err := c.execConn.Close()
	_ = c.out.Close()
	return err
}

// gkeServiceLBs is the loop's state.
type gkeServiceLBs struct {
	svc    *computeService
	routes *gkeLBRoutes
	// file keeps made, so a restarted instance deletes what it made for
	// a cluster deleted meanwhile.
	file string
	// made are the relative names of each cluster's load balancers'
	// resources.
	made map[string][]string
	// uids are each kind cluster's kube-system UID; wmu guards them and
	// watches, which a new cluster's create operation starts (#2493).
	uids map[string]string
	wmu  sync.Mutex
	// ctx is the loop's, which the clusters' watches run in.
	ctx context.Context
	// errs are the last error each Service's load balancer met, logged
	// once.
	errs map[string]string
	// events are the last outcome each Service's Events told (by
	// cluster/namespace/name), so each is recorded once.
	events map[string]string
	// mu guards events, seen and clusters, which each cluster's Service
	// watch (gkeservicewatch.go) shares with the loop.
	mu sync.Mutex
	// seen are the Services as their cluster's watch last saw them (by
	// cluster/namespace/name), whose changes are the spec-change Events
	// (#2427, #2438, gkeservicelbevents.go).
	seen map[string]k8sService
	// clusters are each cluster's load balancer settings, by cluster.
	clusters map[string]gkelb.Cluster
	// watches are each cluster's running Service watch, by cluster.
	watches map[string]*svcWatch
	// added are the UID of each Service (by cluster/namespace/name) whose
	// first sighting, ingress-gce's informer's add, was handled (#2442),
	// by the watch or the loop, whichever saw it first.
	added map[string]string
	// pending are the Services (cluster/namespace/name, then |ilb or
	// |netlb) a controller enqueued since its last sync of the Service's
	// load balancer (#2492): the loop's next one records
	// SyncLoadBalancerSuccessful.
	pending map[string]bool
	// correlators are client-go's EventCorrelator of each recorder (by
	// cluster/component, then /namespace for ingress-gce's per-namespace
	// recorders), which count, combine and rate-limit the Events
	// (#2492, #2496); recorders are their write queues (#2511), and
	// eventWG counts the queues retrying a write.
	correlators map[string]*eventCorrelator
	recorders   map[string]*recorderEvents
	eventWG     sync.WaitGroup
	// retries are the failed syncs of ingress-gce's L4 controllers'
	// Services that their work queues retry (by cluster/namespace/name,
	// then |ilb or |netlb), and queueLimits each controller's queue's
	// overall bucket (by cluster, then the controller) (#2496).
	retries     map[string]*syncRetry
	queueLimits map[string]*rate.Limiter
	// held are the resources each Service's last sync kept (by
	// cluster/namespace/name), which a pass that skips it keeps (#2587).
	held map[string][]string
	// enqueueSeq numbers the watch's deliveries, and listed is its value
	// when each cluster's pass read its Services (#2587): a resync
	// delivered after the list is still owed a sync.
	enqueueSeq uint64
	listed     map[string]uint64
	// eventRetrySleep is recordToSink's sleep between tries of a failed
	// Event write (#2504); 0 is client-go's 10 s.
	eventRetrySleep time.Duration
}

func newGKEServiceLBs(svc *computeService, routes *gkeLBRoutes, file string) *gkeServiceLBs {
	l := &gkeServiceLBs{svc: svc, routes: routes, file: file, made: map[string][]string{}, uids: map[string]string{}, errs: map[string]string{},
		events: map[string]string{}, seen: map[string]k8sService{}, clusters: map[string]gkelb.Cluster{}, watches: map[string]*svcWatch{},
		added: map[string]string{}, pending: map[string]bool{}, correlators: map[string]*eventCorrelator{}, recorders: map[string]*recorderEvents{}, retries: map[string]*syncRetry{},
		queueLimits: map[string]*rate.Limiter{}, held: map[string][]string{},
		listed: map[string]uint64{}}
	if file != "" {
		if b, err := os.ReadFile(file); err == nil {
			_ = json.Unmarshal(b, &l.made)
		}
	}
	return l
}

func (l *gkeServiceLBs) save() {
	if l.file == "" {
		return
	}
	b, _ := json.MarshalIndent(l.made, "", "  ")
	tmp := l.file + ".tmp"
	if os.WriteFile(tmp, b, 0o600) == nil {
		_ = os.Rename(tmp, l.file)
	}
}

// k8sService is what the loop reads of a Service.
type k8sService struct {
	Metadata struct {
		Name, Namespace, UID string
		ResourceVersion      string
		Annotations          map[string]string
		Finalizers           []string
		DeletionTimestamp    string
	}
	Spec struct {
		Type                     string
		LoadBalancerClass        *string
		LoadBalancerIP           string
		LoadBalancerSourceRanges []string
		ExternalTrafficPolicy    string
		HealthCheckNodePort      int
		IPFamilies               []string
		SessionAffinity          string
		ExternalIPs              []string
		// Ports, SessionAffinityConfig and TrafficDistribution are
		// k8s.io/api's own types, which the spec-change Events print
		// with %v and cmp.Diff as ingress-gce does (#2438).
		Ports                 []corev1.ServicePort
		SessionAffinityConfig *corev1.SessionAffinityConfig
		TrafficDistribution   *string
	}
	Status struct {
		LoadBalancer struct {
			Ingress []struct {
				IP     string
				IPMode string
			}
		}
	}
}

func (k k8sService) key() string { return k.Metadata.Namespace + "/" + k.Metadata.Name }

// GKE's own load balancer classes
// (kubernetes-engine/docs/how-to/mixed-protocol-lb and
// .../concepts/service-load-balancer-parameters, read 2026-12-02): a
// backend service based internal (GKE subsetting's) or external
// passthrough Network Load Balancer.
const (
	gkeClassInternal = "networking.gke.io/l4-regional-internal"
	gkeClassExternal = "networking.gke.io/l4-regional-external"
)

// wanted is whether GKE gives the Service a load balancer: of type
// LoadBalancer, of no loadBalancerClass or one of GKE's, not being
// deleted.
func (k k8sService) wanted() bool {
	c := k.Spec.LoadBalancerClass
	return k.Spec.Type == "LoadBalancer" && (c == nil || *c == gkeClassInternal || *c == gkeClassExternal) && k.Metadata.DeletionTimestamp == ""
}

// lbServiceOf is k's load balancer's Service.
func lbServiceOf(k k8sService) gkelb.Service {
	a := k.Metadata.Annotations
	s := gkelb.Service{Namespace: k.Metadata.Namespace, Name: k.Metadata.Name, UID: k.Metadata.UID,
		Internal: strings.EqualFold(a["networking.gke.io/load-balancer-type"], "Internal") ||
			strings.EqualFold(a["cloud.google.com/load-balancer-type"], "Internal"),
		RBS:                 a["cloud.google.com/l4-rbs"] == "enabled",
		Local:               k.Spec.ExternalTrafficPolicy == "Local",
		HealthCheckNodePort: k.Spec.HealthCheckNodePort,
		SourceRanges:        k.Spec.LoadBalancerSourceRanges,
		IP:                  k.Spec.LoadBalancerIP,
		ClientIP:            k.Spec.SessionAffinity == "ClientIP",
		GlobalAccess:        a["networking.gke.io/internal-load-balancer-allow-global-access"] == "true",
		Subnet:              a["networking.gke.io/internal-load-balancer-subnet"],
		Families:            k.Spec.IPFamilies,
		StaticIPNames:       a[gkelb.StaticIPAnnotation],
	}
	// The network tier annotation (#2516), of an external Service.
	s.NetworkTier, s.NetworkTierSet = a["cloud.google.com/network-tier"]
	// The source ranges' annotation, which the L4 controllers parse when
	// the spec has none (#2587).
	s.SourceRangesFromSpec = len(s.SourceRanges) > 0
	s.SourceRangesAnnotation, s.SourceRangesAnnotationSet = a["service.beta.kubernetes.io/load-balancer-source-ranges"]
	if c := k.Spec.LoadBalancerClass; c != nil {
		s.Internal = *c == gkeClassInternal
		s.RBS = *c == gkeClassExternal
	}
	if len(s.SourceRanges) == 0 && a["service.beta.kubernetes.io/load-balancer-source-ranges"] != "" {
		// Kubernetes' older form, which the controllers read when the
		// field is empty.
		for _, r := range strings.Split(a["service.beta.kubernetes.io/load-balancer-source-ranges"], ",") {
			if r = strings.TrimSpace(r); r != "" {
				s.SourceRanges = append(s.SourceRanges, r)
			}
		}
	}
	for _, p := range k.Spec.Ports {
		s.Ports = append(s.Ports, gkelb.Port{Protocol: string(p.Protocol), Port: int(p.Port), NodePort: int(p.NodePort)})
	}
	return s
}

// finalizersPatch is a merge patch setting k's finalizers to its own less
// GKE's load balancer ones, and add when it is not "".
func finalizersPatch(k k8sService, add string) (string, bool) {
	var out []string
	changed := false
	for _, f := range k.Metadata.Finalizers {
		ours := false
		for _, g := range gkelb.Finalizers {
			ours = ours || f == g
		}
		if ours && f != add {
			changed = true
			continue
		}
		if f == add {
			add = ""
		}
		out = append(out, f)
	}
	if add != "" {
		out = append(out, add)
		changed = true
	}
	if out == nil {
		out = []string{}
	}
	b, _ := json.Marshal(map[string]any{"metadata": map[string]any{"finalizers": out}})
	return string(b), changed
}

// statusPatch is the status that shows the load balancer's address: Proxy
// for 127.0.0.1, an external load balancer's ephemeral address on this
// machine, which the nodes must not take as their own.
func statusPatch(k k8sService, ips ...string) (string, bool) {
	in := k.Status.LoadBalancer.Ingress
	same := len(in) == len(ips)
	var want []any
	for i, ip := range ips {
		mode := "VIP"
		if ip == "127.0.0.1" {
			mode = "Proxy"
		}
		same = same && in[i].IP == ip && in[i].IPMode == mode
		want = append(want, map[string]any{"ip": ip, "ipMode": mode})
	}
	if same {
		return "", false
	}
	b, _ := json.Marshal(map[string]any{"status": map[string]any{"loadBalancer": map[string]any{"ingress": want}}})
	return string(b), true
}

// sync keeps the load balancers of the clusters nns, whose nodes the
// compute API took are states.
func (l *gkeServiceLBs) sync(ctx context.Context, nns []gke.NodeNetwork, states []compute.GKENodeState) {
	api := l.svc.API()
	g := l.svc.gke
	if api == nil || g == nil || g.kind == nil {
		return
	}
	l.routes.mu.Lock()
	for _, st := range states {
		l.routes.underlay[st.Name] = st.Underlay
	}
	l.routes.mu.Unlock()
	r := &gkelb.Reconciler{API: api}
	changed := false
	seen := map[string]bool{}
	for _, nn := range nns {
		seen[nn.Cluster] = true
		before := strings.Join(l.made[nn.Cluster], ",")
		l.syncCluster(ctx, r, nn, states)
		changed = changed || before != strings.Join(l.made[nn.Cluster], ",")
	}
	// A deleted cluster's Service watch ends.
	for c := range l.watches {
		if !seen[c] {
			l.unwatch(c)
		}
	}
	// A deleted cluster's load balancers go with it.
	for c, made := range l.made {
		if seen[c] {
			continue
		}
		_, left, _ := r.Sync(gkelb.Cluster{}, nil, nil, made)
		if len(left) == 0 {
			delete(l.made, c)
		} else {
			l.made[c] = left
		}
		l.routes.mu.Lock()
		delete(l.routes.byCluster, c)
		l.routes.mu.Unlock()
		changed = true
	}
	if changed {
		l.save()
	}
}

func (l *gkeServiceLBs) logf(key, format string, args ...any) {
	msg := fmt.Sprintf(format, args...)
	l.mu.Lock()
	if l.errs[key] == msg {
		l.mu.Unlock()
		return
	}
	l.errs[key] = msg
	l.mu.Unlock()
	fmt.Println("cloudburrow: Kubernetes Engine load balancer", key+":", msg)
}

func (l *gkeServiceLBs) syncCluster(ctx context.Context, r *gkelb.Reconciler, nn gke.NodeNetwork, states []compute.GKENodeState) {
	kind := l.svc.gke.kind
	uid, err := l.kubeSystemUID(ctx, kind, nn.Kind)
	if err != nil {
		return // the cluster's API is not up: its load balancers stay
	}
	// The pass's time and enqueue number are its list's: a resync after
	// it is still owed a sync (#2587).
	now := time.Now()
	l.mu.Lock()
	seq := l.enqueueSeq
	l.mu.Unlock()
	raw, err := kind.Get(ctx, nn.Kind, "/api/v1/services")
	if err != nil {
		return
	}
	var list struct{ Items []k8sService }
	if err := json.Unmarshal(raw, &list); err != nil {
		return
	}
	l.mu.Lock()
	l.listed[nn.Cluster] = max(seq, 1)
	l.mu.Unlock()
	c := gkelbClusterOf(nn, uid)
	var nodes []gkelb.Node
	for _, st := range states {
		if st.Cluster == nn.Cluster {
			nodes = append(nodes, gkelb.Node{Name: st.Name, Zone: st.Zone})
		}
	}
	var svcs []gkelb.Service
	byKey := map[string]k8sService{}
	rules := map[string]ruleRoute{}
	// Each change ingress-gce's L4 controllers see records its Event
	// (#2427) as the cluster's Service watch delivers it (#2438), so two
	// updates between two of this loop's reads record two. The cluster's
	// settings first: the watch's first list records each Service's ADD
	// by its mode (#2442).
	l.mu.Lock()
	if prev, ok := l.clusters[nn.Cluster]; ok && prev != c {
		// The cluster's load balancer settings changed (its control
		// plane's version, GKE subsetting): GKE restarts the controllers
		// with the control plane, and their informers' first list adds
		// every Service to new, empty work queues (#2683).
		l.restartQueuesLocked(nn.Cluster)
	}
	l.clusters[nn.Cluster] = c
	l.mu.Unlock()
	if l.ctx == nil {
		l.ctx = ctx
	}
	l.watch(l.ctx, kind, nn)
	for _, k := range list.Items {
		byKey[k.key()] = k
		// ingress-gce's ADD, unless the watch has handled the Service's
		// first sighting already (#2442), so it comes before the
		// Service's sync Events.
		l.add(ctx, kind, nn, c, k)
		if !k.wanted() {
			continue
		}
		s := lbServiceOf(k)
		// The finalizer first, so the Service is not deleted before its
		// load balancer is.
		if p, ok := finalizersPatch(k, gkelb.Finalizer(gkelb.ModeOf(c, s))); ok {
			if err := kind.PatchService(ctx, nn.Kind, k.Metadata.Namespace, k.Metadata.Name, false, p); err != nil {
				l.logf(nn.Cluster+"/"+k.key(), "cannot set the finalizer: %v", err)
				continue
			}
		}
		// A Service its controller's work queue does not sync now keeps
		// its load balancer as it is (#2587, #2683).
		s = l.queued(nn, c, s, now)
		svcs = append(svcs, s)
		m := ruleRoute{tcp: map[int]int{}, udp: map[int]int{}}
		for _, p := range s.Ports {
			if p.NodePort <= 0 {
				continue
			}
			if strings.EqualFold(p.Protocol, "UDP") {
				m.udp[p.Port] = p.NodePort
			} else {
				m.tcp[p.Port] = p.NodePort
			}
		}
		// A split mixed-protocol Service's TCP and UDP rules take the
		// same ports (each its protocol's).
		for _, rel := range gkelb.ForwardingRulesOf(c, s) {
			r := m
			r.v6 = strings.HasSuffix(rel, "-ipv6")
			rules[rel] = r
		}
		// A legacy load balancer's first Event: the service
		// controller's EnsuringLoadBalancer, which its sync records.
		// ingress-gce's L4 controllers' ADD is their informer's add
		// handler's (l.add, #2442).
		if m := gkelb.ModeOf(c, s); (m == gkelb.ModeNetLBTargetPool || m == gkelb.ModeILBLegacy) &&
			l.lastEvent(nn.Cluster+"/"+k.key()) == "" {
			l.event(ctx, nn, k, "ensuring", gkeEvent{"Normal", "EnsuringLoadBalancer", "Ensuring load balancer", gkeServiceController})
		}
	}
	l.routes.mu.Lock()
	l.routes.byCluster[nn.Cluster] = rules
	l.routes.mu.Unlock()
	results, holding, left := r.Sync(c, nodes, svcs, l.made[nn.Cluster])
	if len(holding) == 0 {
		delete(l.made, nn.Cluster)
	} else {
		l.made[nn.Cluster] = holding
	}
	for key, res := range results {
		k := byKey[key]
		if res.Skipped {
			continue
		}
		l.keepHeld(nn, key, res)
		// The sync's own Events, as IPv4ToUse's MixedStaticIP (#2516),
		// by the L4 controllers' recorder.
		for _, e := range res.Events {
			l.occur(ctx, kind, nn, k, gkeEvent{e.Type, e.Reason, e.Message, gkeLBController})
		}
		if res.Err != nil {
			l.logf(nn.Cluster+"/"+key, "%v", res.Err)
			// Each controller's work queue retries it (#2496, #2504).
			l.failedSync(ctx, kind, nn, k, res.Mode, res.Err, now)
			continue
		}
		l.mu.Lock()
		delete(l.errs, nn.Cluster+"/"+key)
		l.mu.Unlock()
		if p, ok := annotationsPatch(k, res.Annotations); ok {
			if err := kind.PatchService(ctx, nn.Kind, k.Metadata.Namespace, k.Metadata.Name, false, p); err != nil {
				l.logf(nn.Cluster+"/"+key, "cannot set the annotations: %v", err)
			}
		}
		l.ensured(ctx, kind, nn, k, res.Mode)
		if p, ok := statusPatch(k, res.IPs...); ok {
			if err := kind.PatchService(ctx, nn.Kind, k.Metadata.Namespace, k.Metadata.Name, true, p); err != nil {
				l.logf(nn.Cluster+"/"+key, "cannot set the status: %v", err)
			}
		}
	}
	if len(left) > 0 {
		return // a Service's resources are not all gone: its finalizer stays
	}
	for _, k := range list.Items {
		if k.wanted() {
			continue
		}
		// A sync of a Service that no longer wants its load balancer
		// deletes it, and records no SyncLoadBalancerSuccessful.
		l.mu.Lock()
		delete(l.pending, nn.Cluster+"/"+k.key()+"|ilb")
		delete(l.pending, nn.Cluster+"/"+k.key()+"|netlb")
		// Its work queues forget it (#2587).
		delete(l.retries, nn.Cluster+"/"+k.key()+"|ilb")
		delete(l.retries, nn.Cluster+"/"+k.key()+"|netlb")
		delete(l.held, nn.Cluster+"/"+k.key())
		l.mu.Unlock()
		if p, ok := annotationsPatch(k, nil); ok {
			if err := kind.PatchService(ctx, nn.Kind, k.Metadata.Namespace, k.Metadata.Name, false, p); err != nil {
				l.logf(nn.Cluster+"/"+k.key(), "cannot remove the annotations: %v", err)
			}
		}
		if fin := ourFinalizer(k); fin != "" {
			deleting, deleted := deletionEvents(fin, k.key())
			l.event(ctx, nn, k, "deleting", deleting)
			l.event(ctx, nn, k, "deleted", deleted)
			l.mu.Lock()
			delete(l.events, nn.Cluster+"/"+k.key())
			l.mu.Unlock()
		}
		if p, ok := finalizersPatch(k, ""); ok {
			if err := kind.PatchService(ctx, nn.Kind, k.Metadata.Namespace, k.Metadata.Name, false, p); err != nil {
				l.logf(nn.Cluster+"/"+k.key(), "cannot remove the finalizer: %v", err)
			}
		}
	}
}

// The Events GKE's load balancer controllers record on a Service, by
// their sources: ingress-gce's L4 controllers (GKE subsetting's internal
// and the backend service based external load balancers), whose recorder
// is "loadbalancer-controller" (pkg/recorders/manager.go), and
// Kubernetes' service controller for cloud-provider-gcp's legacy ones
// (target pool and instance group based), "service-controller" (read
// 2026-12-03).
const (
	gkeLBController      = "loadbalancer-controller"
	gkeServiceController = "service-controller"
)

// gkeEvent is one Event: its type, reason, message and source.
type gkeEvent struct{ typ, reason, message, component string }

// event records e on k once for each outcome: an outcome that is the
// Service's last is not recorded again.
func (l *gkeServiceLBs) event(ctx context.Context, nn gke.NodeNetwork, k k8sService, outcome string, e gkeEvent) {
	l.recordEvent(ctx, l.svc.gke.kind, nn, k, outcome, e)
}

// lastEvent is the outcome the Service's last Event told.
func (l *gkeServiceLBs) lastEvent(key string) string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.events[key]
}

// recordEvent is event, through kc.
func (l *gkeServiceLBs) recordEvent(ctx context.Context, kc serviceEvents, nn gke.NodeNetwork, k k8sService, outcome string, e gkeEvent) {
	key := nn.Cluster + "/" + k.key()
	l.mu.Lock()
	if l.events[key] == outcome {
		l.mu.Unlock()
		return
	}
	l.events[key] = outcome
	l.mu.Unlock()
	l.emit(ctx, kc, nn, k, e)
}

// occur records e on k each time it occurs, as an ingress-gce handler's
// or sync's Event is (#2492); the Service's next outcome is recorded
// after it whatever it is.
func (l *gkeServiceLBs) occur(ctx context.Context, kc serviceEvents, nn gke.NodeNetwork, k k8sService, e gkeEvent) {
	l.mu.Lock()
	l.events[nn.Cluster+"/"+k.key()] = "occurred: " + e.reason + " " + e.message
	l.mu.Unlock()
	l.emit(ctx, kc, nn, k, e)
}

// emit writes e on k now; see emitAt.
func (l *gkeServiceLBs) emit(ctx context.Context, kc serviceEvents, nn gke.NodeNetwork, k k8sService, e gkeEvent) {
	l.emitAt(ctx, kc, nn, k, e, time.Now())
}

// emitAt writes e on k, made at now, as client-go's recorder does
// (tools/record/event.go recordToSink and recordEvent, #2496): through
// the EventCorrelator of e's broadcaster (eventCorrelator), which may
// combine it with similar Events, count it on an Event written before
// (a patch of count, lastTimestamp and message), or drop it as spam. A
// patch whose Event is gone (an Event's time to live is an hour) creates
// the Event again with the same name and count, as recordEvent does on
// NotFound; a written Event updates the correlator's state.
//
// Each recorder (each broadcaster: the service controller's, and
// ingress-gce's one per namespace) writes its Events in order through a
// queue of its own (#2511), as each broadcaster's watcher goroutine does:
// an Event whose write must be retried keeps the later Events of its
// recorder waiting behind it, on a goroutine, and never the other
// recorders' or the caller. The caller only queues the Event, made at
// now, as client-go's recorder hands it to its broadcaster's channel
// (#2542): a write to an API server that cannot be reached, which kubectl
// may take seconds to give up, never holds back the Service watch or the
// loop, nor the times of the Events they record meanwhile. A sink whose
// writes cannot block (inlineEventSink, an in-memory one) is written at
// once, in the caller, when its recorder has nothing waiting.
func (l *gkeServiceLBs) emitAt(ctx context.Context, kc serviceEvents, nn gke.NodeNetwork, k k8sService, e gkeEvent, now time.Time) {
	q := l.recorderQueue(nn.Cluster, e.component, k.Metadata.Namespace)
	q.mu.Lock()
	defer q.mu.Unlock()
	if _, inline := kc.(inlineEventSink); !inline && !q.retrying {
		q.retrying = true
		q.backlog = append(q.backlog, func() {
			if cont := l.writeEvent(ctx, kc, nn, k, e, now, false); cont != nil {
				cont()
			}
		})
		l.eventWG.Add(1)
		go l.drainRecorder(q)
		return
	}
	if q.retrying {
		q.backlog = append(q.backlog, func() {
			if cont := l.writeEvent(ctx, kc, nn, k, e, now, false); cont != nil {
				cont()
			}
		})
		return
	}
	if cont := l.writeEvent(ctx, kc, nn, k, e, now, true); cont != nil {
		q.retrying = true
		q.backlog = append(q.backlog, cont)
		l.eventWG.Add(1)
		go l.drainRecorder(q)
	}
}

// inlineEventSink is a serviceEvents whose writes return at once (an
// in-memory sink): emitAt writes its Events in the caller while their
// recorder has nothing waiting.
type inlineEventSink interface {
	serviceEvents
	inlineEvents()
}

// recorderEvents is one recorder's write queue: backlog are the writes
// waiting while one goroutine runs them in order (retrying: that
// goroutine is running).
type recorderEvents struct {
	mu       sync.Mutex
	retrying bool
	backlog  []func()
}

// recorderQueue is the queue of the recorder of component (and, for
// ingress-gce's, namespace) on the cluster, the correlator's key.
func (l *gkeServiceLBs) recorderQueue(clusterName, component, namespace string) *recorderEvents {
	key := clusterName + "/" + component
	if component == gkeLBController {
		key += "/" + namespace
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	q := l.recorders[key]
	if q == nil {
		q = &recorderEvents{}
		l.recorders[key] = q
	}
	return q
}

// drainRecorder runs q's backlog until it is empty.
func (l *gkeServiceLBs) drainRecorder(q *recorderEvents) {
	defer l.eventWG.Done()
	for {
		q.mu.Lock()
		if len(q.backlog) == 0 {
			q.retrying = false
			q.mu.Unlock()
			return
		}
		job := q.backlog[0]
		q.backlog = q.backlog[1:]
		q.mu.Unlock()
		job()
	}
}

// waitEvents waits until no recorder is retrying a write.
func (l *gkeServiceLBs) waitEvents() { l.eventWG.Wait() }

// writeEvent correlates e and writes it. Its first try runs here; with
// once, a write to retry is returned as the rest of its tries, to run on
// the recorder's queue, else they run here. nil when done.
func (l *gkeServiceLBs) writeEvent(ctx context.Context, kc serviceEvents, nn gke.NodeNetwork, k k8sService, e gkeEvent, now time.Time, once bool) func() {
	key := nn.Cluster + "/" + k.key()
	ev, skip := l.correlator(nn.Cluster, e.component, k.Metadata.Namespace).correlate(newCorrEvent(k.Metadata.Namespace, k.Metadata.Name, k.Metadata.UID, e, now), now)
	if skip {
		return nil
	}
	se := cluster.ServiceEvent{Namespace: ev.Namespace, Name: ev.Name, UID: ev.UID, Type: ev.Type, Reason: ev.Reason, Message: ev.Message,
		Component: ev.Component, Event: ev.EventName, Count: ev.Count, First: ev.First, Last: ev.Last}
	// try is one try, true when the write is done (written, or given up).
	try := func(tries int) (bool, error) {
		// Each try patches a repeat, and creates it again if it is gone.
		err := kc.CreateServiceEvent(ctx, nn.Kind, se)
		if err != nil && se.Count > 1 && eventNotFound(err) {
			re := se
			re.Create = true
			err = kc.CreateServiceEvent(ctx, nn.Kind, re)
		}
		if err == nil {
			l.correlator(nn.Cluster, e.component, k.Metadata.Namespace).updateState(ev)
			return true, nil
		}
		if !eventWriteRetryable(err) {
			l.logf(key, "cannot record the event %s (will not retry): %v", e.reason, err)
			return true, nil
		}
		if tries+1 >= maxTriesPerEvent {
			l.logf(key, "cannot record the event %s (retry limit exceeded): %v", e.reason, err)
			return true, nil
		}
		l.logf(key, "cannot record the event %s (may retry after sleeping): %v", e.reason, err)
		return false, err
	}
	// recordToSink's loop (#2504): a write that fails other than by the
	// server's refusal is tried again, at most maxTriesPerEvent tries in
	// all, sleeping eventRetrySleep between them (the first sleep a random
	// part of it).
	rest := func(tries int) {
		for ; ; tries++ {
			d := l.eventRetrySleep
			if d == 0 {
				d = defaultEventRetrySleep
			}
			if tries == 1 {
				d = time.Duration(float64(d) * rand.Float64())
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(d):
			}
			if done, _ := try(tries); done {
				return
			}
		}
	}
	if done, _ := try(0); done {
		return nil
	}
	if once {
		return func() { rest(1) }
	}
	rest(1)
	return nil
}

// client-go's recordToSink (tools/record/event.go, master, read
// 2026-12-03): maxTriesPerEvent and defaultSleepDuration.
const (
	maxTriesPerEvent       = 12
	defaultEventRetrySleep = 10 * time.Second
)

// eventWriteRetryable tells a failed Event write that recordEvent
// retries: not the server's refusal of it (an errors.StatusError, which
// kubectl prints as "Error from server"), which it abandons, but a
// transport error, such as an API server that cannot be reached.
func eventWriteRetryable(err error) bool {
	if errors.Is(err, cluster.ErrNotOwned) {
		return false
	}
	return !strings.Contains(err.Error(), "Error from server")
}

// correlator is the EventCorrelator of the broadcaster that records
// component's Events in a cluster's namespace: ingress-gce's recorders
// Manager makes one broadcaster per namespace (pkg/recorders/manager.go);
// Kubernetes' service controller one for the cluster.
func (l *gkeServiceLBs) correlator(clusterName, component, namespace string) *eventCorrelator {
	key := clusterName + "/" + component
	if component == gkeLBController {
		key += "/" + namespace
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	c := l.correlators[key]
	if c == nil {
		c = newEventCorrelator()
		l.correlators[key] = c
	}
	return c
}

// eventNotFound tells a kubectl error of an object not found
// (util.IsKeyNotFoundError's NotFound status).
func eventNotFound(err error) bool {
	m := err.Error()
	return strings.Contains(m, "NotFound") || strings.Contains(m, "not found")
}

// ensured records the Event of k's load balancer made by the loop's
// sync: for ingress-gce's L4 controllers' load balancers,
// SyncLoadBalancerSuccessful each time a controller had enqueued the
// Service since its last sync (#2492: processServiceCreateOrUpdate and
// syncInternal record it on each successful sync); the service
// controller's EnsuredLoadBalancer once for a legacy one.
func (l *gkeServiceLBs) ensured(ctx context.Context, kc serviceEvents, nn gke.NodeNetwork, k k8sService, m gkelb.Mode) {
	key := nn.Cluster + "/" + k.key()
	ctrl := ""
	switch m {
	case gkelb.ModeILBSubsetting:
		ctrl = "|ilb"
	case gkelb.ModeNetLBRBS:
		ctrl = "|netlb"
	default:
		// The service controller's queue forgets the Service (#2504).
		l.mu.Lock()
		delete(l.retries, key+svcController)
		l.mu.Unlock()
		l.recordEvent(ctx, kc, nn, k, "ensured", ensuredEvent(m, k))
		return
	}
	l.mu.Lock()
	due := l.pending[key+ctrl]
	delete(l.pending, key+ctrl)
	// The sync succeeded: its work queue forgets the Service (#2496,
	// runInternal's Forget), which is synced again only when enqueued
	// (#2683): an update its handlers take or the informer's resync.
	// The record keeps what the sync read, so an enqueue of a version it
	// read adds nothing and one delivered after its list is still owed.
	// The other L4 controller's record goes: the Service is this one's.
	prev := l.retries[key+ctrl]
	r := newSyncRetry(ctrl)
	r.forgotten = true
	r.synced(prev, k, l.listed[nn.Cluster])
	l.retries[key+ctrl] = r
	for _, other := range []string{"|ilb", "|netlb"} {
		if other != ctrl {
			delete(l.retries, key+other)
		}
	}
	l.mu.Unlock()
	if due {
		l.occur(ctx, kc, nn, k, ensuredEvent(m, k))
		l.mu.Lock()
		l.events[key] = "ensured"
		l.mu.Unlock()
	}
}

// gkelbClusterOf is the cluster's load balancer settings.
func gkelbClusterOf(nn gke.NodeNetwork, kubeSystemUID string) gkelb.Cluster {
	return gkelb.Cluster{Project: nn.Project, Region: nn.Region, ClusterID: nn.ClusterID, KubeSystemUID: kubeSystemUID,
		Network: nn.Network, Subnetwork: nn.Subnetwork, NodeTag: nn.NodeTag, Subsetting: nn.L4Subsetting, Version: nn.MasterVersion,
		DualStack: nn.IPv6Range != ""}
}

// ensuredEvent is the Event of k's load balancer made: ingress-gce's
// SyncLoadBalancerSuccessful with the Service's IP families (its
// dual-stack controllers' emitEnsuredDualStackEvent;
// UNVERIFIED, re-read 2026-12-03 in ingress-gce's l4netlbcontroller.go:
// that GKE runs them with dual stack on, docs/gaps.md), the
// service controller's EnsuredLoadBalancer for a legacy one.
func ensuredEvent(m gkelb.Mode, k k8sService) gkeEvent {
	fams := strings.Join(k.Spec.IPFamilies, " ")
	if fams == "" {
		fams = "IPv4"
	}
	switch m {
	case gkelb.ModeNetLBRBS:
		return gkeEvent{"Normal", "SyncLoadBalancerSuccessful", "Successfully ensured " + fams + " External LoadBalancer resources", gkeLBController}
	case gkelb.ModeILBSubsetting:
		return gkeEvent{"Normal", "SyncLoadBalancerSuccessful", "Successfully ensured " + fams + " load balancer resources", gkeLBController}
	}
	return gkeEvent{"Normal", "EnsuredLoadBalancer", "Ensured load balancer", gkeServiceController}
}

// failedEvent is the Event of k's load balancer not made, with err.
func failedEvent(m gkelb.Mode, err error) gkeEvent {
	switch m {
	case gkelb.ModeNetLBRBS:
		return gkeEvent{"Warning", "SyncExternalLoadBalancerFailed", "Error ensuring Resource for L4 External LoadBalancer, err: " + err.Error(), gkeLBController}
	case gkelb.ModeILBSubsetting:
		return gkeEvent{"Warning", "SyncLoadBalancerFailed", "Error syncing load balancer: " + err.Error(), gkeLBController}
	}
	return gkeEvent{"Warning", "SyncLoadBalancerFailed", "Error syncing load balancer: failed to ensure load balancer: " + err.Error(), gkeServiceController}
}

// ourFinalizer is the GKE load balancer finalizer k carries, "" for none.
func ourFinalizer(k k8sService) string {
	for _, f := range k.Metadata.Finalizers {
		for _, g := range gkelb.Finalizers {
			if f == g {
				return f
			}
		}
	}
	return ""
}

// deletionEvents are the Events of a load balancer deleted, by the
// finalizer of the controller that made it.
func deletionEvents(fin, key string) (gkeEvent, gkeEvent) {
	switch fin {
	case gkelb.Finalizer(gkelb.ModeNetLBRBS):
		return gkeEvent{"Normal", "DeletingLoadBalancer", "Deleting L4 External LoadBalancer for " + key, gkeLBController},
			gkeEvent{"Normal", "DeletedLoadBalancer", "Deleted L4 External LoadBalancer", gkeLBController}
	case gkelb.Finalizer(gkelb.ModeILBSubsetting):
		return gkeEvent{"Normal", "DeletingLoadBalancer", "Deleting load balancer for " + key, gkeLBController},
			gkeEvent{"Normal", "DeletedLoadBalancer", "Deleted load balancer", gkeLBController}
	}
	return gkeEvent{"Normal", "DeletingLoadBalancer", "Deleting load balancer", gkeServiceController},
		gkeEvent{"Normal", "DeletedLoadBalancer", "Deleted load balancer", gkeServiceController}
}

// annotationsPatch is a merge patch giving k the resource annotations
// want and removing the others of gkelb.ResourceAnnotations it has.
func annotationsPatch(k k8sService, want map[string]string) (string, bool) {
	set := map[string]any{}
	for _, a := range gkelb.ResourceAnnotations {
		have, ok := k.Metadata.Annotations[a]
		switch w, wanted := want[a]; {
		case wanted && (!ok || have != w):
			set[a] = w
		case !wanted && ok:
			set[a] = nil
		}
	}
	if len(set) == 0 {
		return "", false
	}
	b, _ := json.Marshal(map[string]any{"metadata": map[string]any{"annotations": set}})
	return string(b), true
}
