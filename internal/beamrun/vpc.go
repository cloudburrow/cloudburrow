package beamrun

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// A job's place on its VPC network (#2266). Dataflow's workers, and a
// Flex Template's launcher, are VMs on the job's network and subnetwork
// (guides/specifying-networks), running as the job's worker service
// account: they reach the network's VMs at their internal IPs and by
// their internal DNS names, under the network's firewall rules. Here the
// job's containers share a network namespace on an --internal Docker
// network, and cbvpc.py, run in it, routes the network's ranges through a
// tunnel device whose packets travel over one TCP connection, through the
// job's relay, to what the VPC hook gives (CloudBurrow's gateway for the
// job on the network: cmd/cloudburrow/dataflowvpc.go).

// vpcTunnelPort is the job relay's port that carries the tunnel.
const vpcTunnelPort = 9099

// vpcMTU is the tunnel device's MTU: below the VXLAN segment's.
const vpcMTU = 1400

// VPCRequest names the network a job's workers (or its launcher) run on.
type VPCRequest struct {
	// Key names the attachment: the job's ID, or "launch-" and a Flex
	// Template launch's name.
	Key string
	// Project, and the job's network and subnetwork options as it gives
	// them, in Region.
	Project, Network, Subnetwork, Region string
	// ServiceAccount is the worker service account the job runs as.
	ServiceAccount string
}

// VPCAttachment is a job's way onto its network.
type VPCAttachment struct {
	// Target is the host address (host:port) a tunnel connection is made
	// to: a stream of IPv4 packets each way, each a 2-byte big-endian
	// length and the packet, from and to TunnelIP.
	Target, TunnelIP string
	// Ranges answers the network's ranges, which the workers route
	// through the tunnel; Hosts its internal DNS names ("IP NAME..."),
	// which they resolve.
	Ranges, Hosts func() []string
	// Close ends it.
	Close func()
}

// vpcConf writes the attachment's ranges and names to dir/vpc/conf, for
// cbvpc.py, now and every 2 seconds until ctx ends.
func vpcConf(ctx context.Context, dir string, a *VPCAttachment) error {
	vdir := filepath.Join(dir, "vpc")
	if err := os.MkdirAll(vdir, 0o755); err != nil {
		return err
	}
	last := ""
	write := func() error {
		var b strings.Builder
		for _, r := range a.Ranges() {
			b.WriteString("route " + r + "\n")
		}
		for _, h := range a.Hosts() {
			b.WriteString("host " + h + "\n")
		}
		if b.String() == last {
			return nil
		}
		tmp := filepath.Join(vdir, ".conf")
		if err := os.WriteFile(tmp, []byte(b.String()), 0o644); err != nil {
			return err
		}
		if err := os.Rename(tmp, filepath.Join(vdir, "conf")); err != nil {
			return err
		}
		last = b.String()
		return nil
	}
	if err := write(); err != nil {
		return err
	}
	go func() {
		t := time.NewTicker(2 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				_ = write()
			}
		}
	}()
	return nil
}

// attachVPC asks the VPC hook for req's attachment: nil when there is no
// hook or no network to attach to.
func (d *Docker) attachVPC(ctx context.Context, req VPCRequest) *VPCAttachment {
	if d.VPC == nil {
		return nil
	}
	a, err := d.VPC(ctx, req)
	if err != nil {
		d.logf("dataflow: %s reaches no VM of its network: %v", req.Key, err)
		return nil
	}
	return a
}

// startVPC runs cbvpc.py, as name, in the network namespace of holder
// (the job server, or a launcher's holder), with the job's relay at
// relayIP. It needs CAP_NET_ADMIN and /dev/net/tun in that namespace, and
// nothing else.
func (d *Docker) startVPC(ctx context.Context, name, holder, dir, label, relayIP string, a *VPCAttachment) error {
	args := []string{"run", "-d", "--name", name, "--label", label, "--network", "container:" + holder,
		"--cap-add", "NET_ADMIN", "--device", "/dev/net/tun", "-v", dir + ":/cb:ro",
		"--entrypoint", "python", PythonImages[LauncherImage], "/cb/py/cbvpc.py",
		relayIP, fmt.Sprint(vpcTunnelPort), a.TunnelIP, fmt.Sprint(vpcMTU), "/cb/vpc/conf"}
	if out, err := d.docker(ctx, args...); err != nil {
		return errors.New("put the job's workers on its VPC network: " + out)
	}
	return d.waitLog(ctx, name, "ready", 2*time.Minute)
}
