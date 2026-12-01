package sparkproc

import (
	"context"
	"encoding/binary"
	"fmt"
	"net"
	"strings"
)

// A High Availability cluster's masters keep their addresses and names
// while stopped (#2296). A stopped Compute Engine VM keeps its internal IP
// and MAC addresses ("Internal IP and MAC addresses are maintained",
// https://docs.cloud.google.com/compute/docs/instances/suspend-stop-reset-instances-overview,
// read 2026-11-30), and its internal DNS records go only when it is
// deleted (https://docs.cloud.google.com/compute/docs/internal-dns), so
// the other masters still resolve a stopped master's name: a connection to
// it fails, the name does not. Docker releases a stopped container's
// address and drops its name from the network's DNS. Hadoop 3.3.6's
// QuorumJournalManager refuses a JournalNode whose name does not resolve
// (Util.getAddressesList throws UnknownHostException), so a standby
// NameNode taking over once a master has stopped built no shared edits
// journal and shut down ("Unable to construct journal").
//
// So the cluster's network has a subnet of its own: its upper half holds
// the masters' fixed addresses (masterIP), Docker hands out the lower half
// (--ip-range) to every other container, and each node's /etc/hosts names
// the masters (masterHosts), whichever of them runs.

// createNetwork creates the cluster's internal network: on a High
// Availability cluster, on a subnet Docker found free, with the masters'
// addresses set aside.
func (c *Cluster) createNetwork(ctx context.Context) error {
	if !c.ha() {
		if out, err := c.d.docker(ctx, "network", "create", "--internal", "--label", c.label, c.network); err != nil {
			return &Unavailable{Msg: "create the cluster's internal network: " + out}
		}
		return nil
	}
	var last string
	for attempt := 0; attempt < 5; attempt++ {
		// Docker's own pick of a free subnet, made again as the cluster's
		// (a user's subnet is what --ip and --ip-range need).
		if out, err := c.d.docker(ctx, "network", "create", "--internal", "--label", c.label, c.network); err != nil {
			return &Unavailable{Msg: "create the cluster's internal network: " + out}
		}
		subnets, err := c.d.docker(ctx, "network", "inspect", "-f", "{{range .IPAM.Config}}{{.Subnet}} {{end}}", c.network)
		_, _ = c.d.docker(ctx, "network", "rm", c.network)
		if err != nil {
			return &Unavailable{Msg: "inspect the cluster's internal network: " + subnets}
		}
		subnet, lower, ips, err := splitSubnet(subnets)
		if err != nil {
			return &Unavailable{Msg: "the cluster's internal network: " + err.Error()}
		}
		out, err := c.d.docker(ctx, "network", "create", "--internal", "--label", c.label,
			"--subnet", subnet, "--ip-range", lower, c.network)
		if err == nil {
			c.masterIPs = ips
			return nil
		}
		// Another network took the subnet in between: Docker picks again.
		last = out
		if !strings.Contains(strings.ToLower(out), "overlap") {
			break
		}
	}
	return &Unavailable{Msg: "create the cluster's internal network: " + last}
}

// splitSubnet takes the first IPv4 subnet of a network's subnets (space
// separated) and returns it, its lower half (the --ip-range Docker
// allocates from), and the three masters' addresses in its upper half.
func splitSubnet(subnets string) (subnet, lower string, masters []string, err error) {
	for _, s := range strings.Fields(subnets) {
		_, n, perr := net.ParseCIDR(s)
		if perr != nil || n.IP.To4() == nil {
			continue
		}
		ones, bits := n.Mask.Size()
		if bits != 32 || ones > 28 {
			return "", "", nil, fmt.Errorf("subnet %s is too small for the masters' addresses", s)
		}
		base := binary.BigEndian.Uint32(n.IP.To4())
		half := uint32(1) << (31 - ones)
		ip := func(v uint32) string {
			b := make(net.IP, 4)
			binary.BigEndian.PutUint32(b, v)
			return b.String()
		}
		for i := uint32(0); i < 3; i++ {
			masters = append(masters, ip(base+half+2+i))
		}
		return n.String(), fmt.Sprintf("%s/%d", ip(base), ones+1), masters, nil
	}
	return "", "", nil, fmt.Errorf("no IPv4 subnet in %q", subnets)
}

// masterAddr are the docker run arguments of master i's node container
// that keep its address across a stop: none but on a High Availability
// cluster.
func (c *Cluster) masterAddr(i int) []string {
	if i < 0 || i >= len(c.masterIPs) {
		return nil
	}
	return []string{"--ip", c.masterIPs[i]}
}

// masterHosts are the docker run arguments that name a High Availability
// cluster's masters in a container's /etc/hosts, the containers that
// share its network (--network container:) included.
func (c *Cluster) masterHosts() []string {
	var args []string
	for i, ip := range c.masterIPs {
		args = append(args, "--add-host", c.masterAlias(i)+":"+ip)
	}
	return args
}
