package main

// A Dataflow job's workers, and a Flex Template's launcher, on the job's
// VPC network (#2266). On Google they are Compute Engine VMs on the job's
// network and subnetwork (dataflow/docs/guides/specifying-networks, read
// 2026-11-30), with the network tag dataflow (guides/routes-firewall),
// running as the job's worker service account (by default the project's
// Compute Engine default service account: concepts/security-and-
// permissions), and a VM's server a template reads or writes "must be
// accessible from the Dataflow workers' subnetwork"
// (templates/provided/kafka-to-bigquery).
//
// Here each job gets a gateway on its network (compute's
// workergateways.go): a pod on the network's VXLAN segment, at an address
// of the job's subnetwork, with the job's tag and account, that forwards
// the job's packets onto the segment and translates their source to its
// address. Its pod has two containers: the VM image's VPC agent, which
// joins the segment and applies the gateway's ruleset (the network's
// ingress and egress rules that apply to the workers, and the DNAT that
// sends a VM's connection to the gateway's address on to them), and
// dfTunnelScript, which carries packets between a tunnel device and one TCP connection, the
// job's. The job's containers reach it through beamrun's cbvpc.py, the
// job's relay, a listener here and a port-forward to the pod. The gateway
// is made when the job starts on a network that has an instance, or as
// soon as one is created on it while the job runs, and goes with the job.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"sync"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/beamrun"
	"github.com/cloudburrow/cloudburrow/internal/k8s"
	"github.com/cloudburrow/cloudburrow/internal/netfwd"
	"github.com/cloudburrow/cloudburrow/internal/portrange"
	"github.com/cloudburrow/cloudburrow/internal/resource"
	"github.com/cloudburrow/cloudburrow/internal/service/compute"
)

// dfGatewayLabel marks a Dataflow job's gateway pod (its value the
// gateway's token), and selects it for its tunnel's Service.
const dfGatewayLabel = "cloudburrow.dev/dataflow-gateway"

// dfTunnelPort is the gateway pod's tunnel port, on its loopback.
const dfTunnelPort = 7099

// dfTunnelScript runs in a gateway pod (perl, as the VM image's own
// udprelay does): it makes the tunnel device cbtun0, routes the job's
// tunnel address (ARGV[1]) through it, and carries packets between it and
// one TCP connection on 127.0.0.1:ARGV[0] (the port-forward's), each a
// 2-byte big-endian length and the packet; a new connection replaces the
// last. The gateway's ruleset (workerGatewayNFT) forwards what comes in
// on cbtun0 onto vpc0.
const dfTunnelScript = `use strict; use warnings; use IO::Socket::INET; use IO::Select;
my ($port, $peer, $mtu) = @ARGV;
-e '/dev/net/tun' or system('mkdir -p /dev/net && mknod /dev/net/tun c 10 200');
open(my $tun, '+<', '/dev/net/tun') or die "/dev/net/tun: $!";
binmode $tun;
my $ifr = pack('Z16 s x22', 'cbtun0', 0x0001 | 0x1000);
ioctl($tun, 0x400454ca, $ifr) or die "TUNSETIFF: $!";
system("ip link set cbtun0 mtu $mtu up") == 0 or die "cbtun0 up";
system("ip route replace $peer/32 dev cbtun0") == 0 or die "route $peer";
for my $f ('all', 'default', 'cbtun0') {
  if (open(my $h, '>', "/proc/sys/net/ipv4/conf/$f/rp_filter")) { print $h "0"; close $h }
}
my $l = IO::Socket::INET->new(LocalAddr => '127.0.0.1', LocalPort => $port, Listen => 4, ReuseAddr => 1, Proto => 'tcp')
  or die "listen $port: $!";
$| = 1;
print "ready\n";
my $sel = IO::Select->new($l, $tun);
my ($c, $buf) = (undef, '');
sub put { my ($s, $d) = @_; while (length $d) { my $w = syswrite($s, $d); return 0 unless defined $w; substr($d, 0, $w, '') } 1 }
while (1) {
  for my $fh ($sel->can_read) {
    if ($fh == $l) {
      my $n = $l->accept or next;
      if ($c) { $sel->remove($c); close $c }
      binmode $n; $c = $n; $buf = ''; $sel->add($c);
    } elsif ($fh == $tun) {
      my $n = sysread($tun, my $pkt, 65535);
      next unless $n && $c;
      if (!put($c, pack('n', $n) . $pkt)) { $sel->remove($c); close $c; $c = undef }
    } elsif ($c && $fh == $c) {
      my $n = sysread($c, my $d, 65536);
      if (!$n) { $sel->remove($c); close $c; $c = undef; next }
      $buf .= $d;
      while (length($buf) >= 2) {
        my $len = unpack('n', $buf);
        last if length($buf) < 2 + $len;
        syswrite($tun, substr($buf, 2, $len));
        substr($buf, 0, 2 + $len, '');
      }
    }
  }
}
`

// dataflowVPC is beamrun's VPC hook: nil without Compute Engine.
func dataflowVPC(cs *computeService) func(ctx context.Context, req beamrun.VPCRequest) (*beamrun.VPCAttachment, error) {
	if cs == nil {
		return nil
	}
	var sweep sync.Once
	return func(ctx context.Context, req beamrun.VPCRequest) (*beamrun.VPCAttachment, error) {
		api, vms := cs.API(), cs.vms
		if api == nil || vms == nil {
			return nil, errors.New("Compute Engine is not running")
		}
		// Gateways live as long as their job, in this process: a pod or
		// Service of one left by an earlier process (stopped mid-job) is
		// an orphan.
		sweep.Do(func() {
			c, cancel := context.WithTimeout(ctx, time.Minute)
			defer cancel()
			_, _ = vms.kubectl(c, "delete", "pod,service", "-l", dfGatewayLabel, "--wait=false", "--ignore-not-found")
		})
		network := dataflowNetwork(req.Project, req.Network, req.Subnetwork, req.Region, cs.API)
		if network == "" {
			return nil, fmt.Errorf("the subnetwork %q is not one Compute Engine has", req.Subnetwork)
		}
		sub := api.WorkerSubnetwork(req.Project, network, req.Subnetwork, req.Region)
		if sub == "" {
			return nil, fmt.Errorf("the network %s has no subnetwork in %s", network, req.Region)
		}
		sa := req.ServiceAccount
		if sa == "" {
			// Dataflow's default worker service account: the project's
			// Compute Engine default service account.
			sa = fmt.Sprintf("%d-compute@developer.gserviceaccount.com", resource.ProjectNumber(req.Project))
		}
		a := &dfAttachment{cs: cs, api: api, vms: vms, network: network,
			gw: compute.Gateway{Key: "dataflow:" + req.Project + "/" + req.Key, Subnetwork: sub,
				Tags: []string{compute.DataflowWorkerTag}, ServiceAccount: sa},
			ready: make(chan struct{}), done: make(chan struct{})}
		bind := cs.cfg.BindAddress
		if bind == "" {
			bind = "127.0.0.1"
		}
		l, err := portrange.Listen("tcp", net.JoinHostPort(bind, "0"))
		if err != nil {
			return nil, err
		}
		a.l = l
		go a.serve()
		// A network with an instance gets its gateway before the job
		// starts, so a template that dials a server as it starts (KafkaIO
		// reads its topics' partitions in the launcher) finds it there;
		// one made later, as soon as it is.
		if api.NetworkHasInstances(network) {
			wctx, cancel := context.WithTimeout(ctx, 3*time.Minute)
			err := a.ensure(wctx)
			cancel()
			if err != nil {
				fmt.Printf("cloudburrow: dataflow: %s's gateway on %s: %v\n", req.Key, network, err)
			}
		}
		go a.watch()
		return &beamrun.VPCAttachment{Target: l.Addr().String(), TunnelIP: compute.WorkerTunnelIP,
			Ranges: func() []string { return api.NetworkRanges(network) },
			Hosts:  func() []string { return api.WorkerHosts(network) },
			Close:  a.close}, nil
	}
}

// dfAttachment is one job's (or launcher's) gateway and its tunnel.
type dfAttachment struct {
	cs      *computeService
	api     *compute.Server
	vms     *computeVMs
	network string
	gw      compute.Gateway
	l       net.Listener

	mu        sync.Mutex
	pod, svc  string
	fwd       *netfwd.Forwarder
	ready     chan struct{} // closed once the tunnel to the pod is up
	readyOnce sync.Once
	done      chan struct{}
	closeOnce sync.Once
}

// watch makes the gateway once an instance is on the network.
func (a *dfAttachment) watch() {
	t := time.NewTicker(2 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-a.done:
			return
		case <-a.ready:
			return
		case <-t.C:
		}
		if !a.api.NetworkHasInstances(a.network) {
			continue
		}
		ctx, cancel := context.WithTimeout(a.vms.bg, 3*time.Minute)
		err := a.ensure(ctx)
		cancel()
		if err != nil {
			fmt.Printf("cloudburrow: dataflow: the gateway on %s: %v\n", a.network, err)
		}
	}
}

// ensure makes the gateway, its pod and its tunnel, and waits until the
// pod is on the network (its VPC agent has polled) and the tunnel is up.
func (a *dfAttachment) ensure(ctx context.Context) error {
	select {
	case <-a.ready:
		return nil
	default:
	}
	st, ok := a.api.PutWorkerGateway(a.gw)
	if !ok {
		return fmt.Errorf("the subnetwork %s has no address for the workers", a.gw.Subnetwork)
	}
	if a.closed() {
		a.api.DropWorkerGateway(a.gw.Key)
		return errors.New("closed")
	}
	vms := a.vms
	img, ok := gatewayImage()
	if !ok {
		return errors.New("no Debian image to run the gateway")
	}
	ref, err := vms.ensureImage(ctx, img)
	if err != nil {
		return err
	}
	name := "cb-dfgw-" + st.Token[2:14]
	a.mu.Lock()
	a.pod, a.svc = name, name
	a.mu.Unlock()
	if err := vms.installer.Apply(ctx, dfGatewayManifest(vms, name, st, ref)); err != nil {
		return err
	}
	// Closed while it was being made: close may have deleted nothing yet.
	if a.closed() {
		a.remove()
		return errors.New("closed")
	}
	a.mu.Lock()
	f := a.fwd
	if f == nil {
		f = netfwd.New(netfwd.Target{Name: name, Namespace: vms.ns(), ServicePort: dfTunnelPort, Label: "dataflow-" + name},
			a.cs.cfg.KubeconfigPath(), a.cs.cfg.BindAddress)
		a.fwd = f
	}
	a.mu.Unlock()
	for {
		if g, ok := a.api.WorkerGateway(a.gw.Key); ok && g.Pod != "" {
			break
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("its pod %s never joined the network: %w", name, ctx.Err())
		case <-a.done:
			return errors.New("closed")
		case <-time.After(time.Second):
		}
	}
	if !f.Running() {
		if err := f.Start(a.vms.bg); err != nil {
			return fmt.Errorf("the tunnel to %s: %w", name, err)
		}
		if a.closed() {
			a.remove()
			return errors.New("closed")
		}
	}
	// The network's VMs learn the gateway as a peer at their next poll
	// (every 2 seconds), and only then answer it.
	select {
	case <-time.After(4 * time.Second):
	case <-a.done:
		return errors.New("closed")
	}
	a.readyOnce.Do(func() { close(a.ready) })
	return nil
}

// dfGatewayManifest is the gateway pod and its tunnel's Service.
func dfGatewayManifest(b *computeVMs, name string, st compute.GatewayState, ref string) string {
	guest := ""
	if b.guestBase != nil {
		if base := b.guestBase(); base != "" {
			guest = base + compute.GuestPrefix + st.Token
		}
	}
	labels := map[string]string{k8s.OwnedLabel: k8s.OwnedValue, k8s.ServiceLabel: "dataflow", dfGatewayLabel: st.Token}
	pod := map[string]any{"apiVersion": "v1", "kind": "Pod",
		"metadata": map[string]any{"name": name, "namespace": b.ns(), "labels": labels,
			"annotations": map[string]string{"cloudburrow.dev/dataflow-gateway-key": st.Key}},
		"spec": map[string]any{"restartPolicy": "Always", "terminationGracePeriodSeconds": 1,
			"automountServiceAccountToken": false, "enableServiceLinks": false,
			"containers": []any{
				map[string]any{"name": "gateway", "image": ref, "imagePullPolicy": "Never",
					"command":         []string{"/usr/lib/cloudburrow/vpc"},
					"securityContext": map[string]any{"privileged": true},
					"env": []any{map[string]string{"name": "CLOUDBURROW_GUEST_METADATA", "value": guest},
						map[string]string{"name": "CLOUDBURROW_INTERNAL_IP", "value": st.IP}},
					"resources": map[string]any{"requests": map[string]string{"cpu": "10m", "memory": "16Mi"}}},
				map[string]any{"name": "tunnel", "image": ref, "imagePullPolicy": "Never",
					"command":         []string{"perl", "-e", dfTunnelScript, strconv.Itoa(dfTunnelPort), compute.WorkerTunnelIP, "1400"},
					"securityContext": map[string]any{"privileged": true},
					"resources":       map[string]any{"requests": map[string]string{"cpu": "10m", "memory": "16Mi"}}}}}}
	svc := map[string]any{"apiVersion": "v1", "kind": "Service",
		"metadata": map[string]any{"name": name, "namespace": b.ns(), "labels": map[string]string{k8s.OwnedLabel: k8s.OwnedValue, k8s.ServiceLabel: "dataflow", dfGatewayLabel: st.Token}},
		"spec": map[string]any{"selector": map[string]string{dfGatewayLabel: st.Token},
			"ports": []any{map[string]any{"name": "tunnel", "port": dfTunnelPort, "targetPort": dfTunnelPort}}}}
	p, _ := json.Marshal(pod)
	s, _ := json.Marshal(svc)
	return string(p) + "\n---\n" + string(s)
}

// serve carries each tunnel connection to the gateway's pod, once its
// tunnel is up.
func (a *dfAttachment) serve() {
	for {
		c, err := a.l.Accept()
		if err != nil {
			return
		}
		go func() {
			defer c.Close()
			select {
			case <-a.ready:
			case <-a.done:
				return
			}
			a.mu.Lock()
			f := a.fwd
			a.mu.Unlock()
			if f == nil || f.HostAddr() == "" {
				return
			}
			p, err := net.DialTimeout("tcp", f.HostAddr(), 10*time.Second)
			if err != nil {
				return
			}
			defer p.Close()
			done := make(chan struct{}, 2)
			go func() { _, _ = io.Copy(p, c); done <- struct{}{} }()
			go func() { _, _ = io.Copy(c, p); done <- struct{}{} }()
			select {
			case <-done:
			case <-a.done:
			}
		}()
	}
}

// close ends the attachment: its listener, tunnel, pod and gateway.
func (a *dfAttachment) close() {
	a.closeOnce.Do(func() {
		close(a.done)
		_ = a.l.Close()
		a.remove()
	})
}

// closed reports whether close has begun.
func (a *dfAttachment) closed() bool {
	select {
	case <-a.done:
		return true
	default:
		return false
	}
}

// remove stops the tunnel and deletes the pod, its Service and the
// gateway; ensure calls it too when close overtook it.
func (a *dfAttachment) remove() {
	a.mu.Lock()
	f, pod, svc := a.fwd, a.pod, a.svc
	a.mu.Unlock()
	if f != nil {
		_ = f.Stop(context.Background())
	}
	if pod != "" {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		_, _ = a.vms.kubectl(ctx, "delete", "pod", pod, "--wait=false", "--ignore-not-found")
		_, _ = a.vms.kubectl(ctx, "delete", "service", svc, "--ignore-not-found")
		cancel()
	}
	a.api.DropWorkerGateway(a.gw.Key)
}
