package sparkproc

import (
	"context"
	"encoding/binary"
	"fmt"
	"net/netip"
	"strings"
)

// A High Availability cluster's masters keep their internal addresses
// and names while their VMs are stopped (#2296), as a stopped Compute
// Engine instance keeps "its IP addresses" (Stop and start a compute
// instance, docs.cloud.google.com/compute/docs/instances/stop-start-instance,
// read 2026-11-29) and its name keeps resolving to them: a master's
// node container has a fixed address on the cluster's network, and every
// node knows the three masters' addresses (its hosts file, which the
// daemons sharing its network read too). Docker's own DNS drops a
// stopped container's alias, and gives a restarted one the next free
// address: a NameNode taking over from a stopped master's (nn1's on
// -m-1) builds its JournalNodes' client anew, and stops at once when one
// of their names (-m-1's) does not resolve
// (Util.getAddressesList's UnknownHostException, "Error encountered
// requiring NN shutdown").

// masterHostOffset is master 0's address within the cluster's subnet;
// master i's is i after it. Docker gives the containers it addresses
// itself the subnet's upper half (--ip-range), clear of them.
const masterHostOffset = 11

// pinnedSubnet is the address layout of a High Availability cluster's
// network on subnet: the three masters' addresses and the range Docker
// gives the other containers.
func pinnedSubnet(subnet string) (masters []string, ipRange string, err error) {
	p, err := netip.ParsePrefix(strings.TrimSpace(subnet))
	if err != nil || !p.Addr().Is4() || p.Bits() < 8 || p.Bits() > 24 {
		return nil, "", fmt.Errorf("the cluster network's subnet %q is not an IPv4 network of /8 to /24", subnet)
	}
	p = p.Masked()
	b := p.Addr().As4()
	base := binary.BigEndian.Uint32(b[:])
	addr := func(v uint32) netip.Addr {
		var a [4]byte
		binary.BigEndian.PutUint32(a[:], v)
		return netip.AddrFrom4(a)
	}
	for i := 0; i < 3; i++ {
		masters = append(masters, addr(base+masterHostOffset+uint32(i)).String())
	}
	upper := netip.PrefixFrom(addr(base+1<<(31-p.Bits())), p.Bits()+1)
	return masters, upper.String(), nil
}

// createNetwork creates the cluster's internal network. A High
// Availability cluster's is on the subnet Docker chooses for it (so clear
// of its other networks), made again with that subnet given, as an
// address of a container's own (--ip) needs; its masters' addresses are
// then c.masterIPs.
func (c *Cluster) createNetwork(ctx context.Context) error {
	create := []string{"network", "create", "--internal", "--label", c.label}
	if !c.ha() {
		if out, err := c.d.docker(ctx, append(create, c.network)...); err != nil {
			return &Unavailable{Msg: "create the cluster's internal network: " + out}
		}
		return nil
	}
	var last string
	for attempt := 0; attempt < 3; attempt++ {
		if out, err := c.d.docker(ctx, append(create, c.network)...); err != nil {
			return &Unavailable{Msg: "create the cluster's internal network: " + out}
		}
		subnet, err := c.d.docker(ctx, "network", "inspect", "-f", "{{range .IPAM.Config}}{{.Subnet}} {{end}}", c.network)
		if out, rmErr := c.d.docker(ctx, "network", "rm", c.network); rmErr != nil {
			return &Unavailable{Msg: "create the cluster's internal network: " + out}
		}
		if err != nil {
			return &Unavailable{Msg: "create the cluster's internal network: " + subnet}
		}
		var v4 string
		for _, s := range strings.Fields(subnet) {
			if p, err := netip.ParsePrefix(s); err == nil && p.Addr().Is4() {
				v4 = s
				break
			}
		}
		masters, ipRange, err := pinnedSubnet(v4)
		if err != nil {
			return &Unavailable{Msg: err.Error()}
		}
		out, err := c.d.docker(ctx, append(create, "--subnet", v4, "--ip-range", ipRange, c.network)...)
		if err == nil {
			c.masterIPs = masters
			return nil
		}
		// Another network took the subnet between the two: Docker
		// chooses again.
		last = out
	}
	return &Unavailable{Msg: "create the cluster's internal network: " + last}
}

// masterHosts are the docker run arguments that give a node container on
// the cluster's network the masters' fixed addresses (none but on a High
// Availability cluster).
func (c *Cluster) masterHosts() []string {
	var args []string
	for i, ip := range c.masterIPs {
		args = append(args, "--add-host", c.masterAlias(i)+":"+ip)
	}
	return args
}

// masterAddress is the docker run argument fixing master i's node
// container's address, where the cluster's masters have them.
func (c *Cluster) masterAddress(i int) []string {
	if i < len(c.masterIPs) {
		return []string{"--ip", c.masterIPs[i]}
	}
	return nil
}
