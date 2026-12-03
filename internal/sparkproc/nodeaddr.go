package sparkproc

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// A cluster's nodes keep their addresses and names while stopped (#2296).
// A stopped Compute Engine VM keeps its internal IP and MAC addresses
// ("Internal IP and MAC addresses are maintained",
// https://docs.cloud.google.com/compute/docs/instances/suspend-stop-reset-instances-overview,
// read 2026-11-30), and its internal DNS records go only when it is
// deleted (https://docs.cloud.google.com/compute/docs/internal-dns), so
// the other nodes still resolve a stopped node's name, and it comes back
// on the same address: a connection to it fails, the name does not.
// Docker releases a stopped container's address and drops its name from
// the network's DNS. Hadoop 3.3.6's QuorumJournalManager refuses a
// JournalNode whose name does not resolve (Util.getAddressesList throws
// UnknownHostException), so a standby NameNode taking over once a master
// had stopped built no shared edits journal and shut down ("Unable to
// construct journal").
//
// So the cluster's network has a subnet of its own. Its upper half holds
// the nodes' fixed addresses (masters, primary and secondary workers,
// node group nodes: allocNode), and Docker hands out only the lower half
// (--ip-range) to every other container (relay, job drivers). The
// cluster's hosts file names every node that exists, stopped or not; each
// node's containers mount it as /etc/hosts (hostsMount), and it is
// rewritten in place as nodes are added and removed, so a removed node's
// name stops resolving, as a deleted VM's does.

// The offsets, in the subnet's upper half, of master i (masterSlot + i)
// and of the other nodes (from nodeSlot on).
const (
	masterSlot = 2
	nodeSlot   = masterSlot + 3
)

// nodeAddrs are a cluster's network's node addresses.
type nodeAddrs struct {
	// base is the first address of the subnet's upper half, max its
	// last usable offset from base (the broadcast address excluded).
	base, max uint32
	byAlias   map[string]uint32 // a node's address
	hosts     string            // the hosts file the nodes mount
}

// createNetwork creates the cluster's internal network, on a subnet
// Docker found free, with its upper half set aside for the nodes.
func (c *Cluster) createNetwork(ctx context.Context) error {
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
		subnet, lower, base, max, err := splitSubnet(subnets)
		if err != nil {
			return &Unavailable{Msg: "the cluster's internal network: " + err.Error()}
		}
		out, err := c.d.docker(ctx, "network", "create", "--internal", "--label", c.label,
			"--subnet", subnet, "--ip-range", lower, c.network)
		if err == nil {
			c.addrMu.Lock()
			defer c.addrMu.Unlock()
			c.addrs = &nodeAddrs{base: base, max: max, byAlias: map[string]uint32{}, hosts: filepath.Join(c.dir, "hosts")}
			return c.writeHostsLocked()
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
// allocates from), the first address of its upper half, and the last
// node offset from it.
func splitSubnet(subnets string) (subnet, lower string, base, max uint32, err error) {
	for _, s := range strings.Fields(subnets) {
		_, n, perr := net.ParseCIDR(s)
		if perr != nil || n.IP.To4() == nil {
			continue
		}
		ones, bits := n.Mask.Size()
		if bits != 32 || ones > 28 {
			return "", "", 0, 0, fmt.Errorf("subnet %s is too small for the nodes' addresses", s)
		}
		start := binary.BigEndian.Uint32(n.IP.To4())
		half := uint32(1) << (31 - ones)
		return n.String(), fmt.Sprintf("%s/%d", ipString(start), ones+1), start + half, half - 2, nil
	}
	return "", "", 0, 0, fmt.Errorf("no IPv4 subnet in %q", subnets)
}

func ipString(v uint32) string {
	b := make(net.IP, 4)
	binary.BigEndian.PutUint32(b, v)
	return b.String()
}

// allocNode gives the node alias its fixed address, master i's when
// master >= 0 and the lowest free one otherwise (the one it has when it
// has one already), names it in the hosts file, and returns the docker
// run arguments of its node container: the address and the hosts file.
func (c *Cluster) allocNode(alias string, master int) ([]string, error) {
	c.addrMu.Lock()
	defer c.addrMu.Unlock()
	a := c.addrs
	if a == nil {
		return nil, errors.New("the cluster's network has no node addresses")
	}
	ip, ok := a.byAlias[alias]
	if !ok {
		used := map[uint32]bool{}
		for _, v := range a.byAlias {
			used[v] = true
		}
		if master >= 0 {
			ip = a.base + masterSlot + uint32(master)
		} else {
			for off := uint32(nodeSlot); off <= a.max; off++ {
				if !used[a.base+off] {
					ip = a.base + off
					break
				}
			}
			if ip == 0 {
				return nil, &Unavailable{Msg: "the cluster's network has no address left for node " + alias}
			}
		}
		if used[ip] {
			return nil, fmt.Errorf("node %s's address %s is another node's", alias, ipString(ip))
		}
		a.byAlias[alias] = ip
		if err := c.writeHostsLocked(); err != nil {
			delete(a.byAlias, alias)
			return nil, err
		}
	}
	return []string{"--ip", ipString(ip), "-v", a.hosts + ":/etc/hosts:ro"}, nil
}

// releaseNode frees a removed node's address: its name no longer
// resolves on the cluster's nodes.
func (c *Cluster) releaseNode(alias string) {
	c.addrMu.Lock()
	defer c.addrMu.Unlock()
	if c.addrs == nil {
		return
	}
	if _, ok := c.addrs.byAlias[alias]; !ok {
		return
	}
	delete(c.addrs.byAlias, alias)
	_ = c.writeHostsLocked()
}

// nodeIP is node alias's address ("" when it has none).
func (c *Cluster) nodeIP(alias string) string {
	c.addrMu.Lock()
	defer c.addrMu.Unlock()
	if c.addrs == nil {
		return ""
	}
	if ip, ok := c.addrs.byAlias[alias]; ok {
		return ipString(ip)
	}
	return ""
}

// hostsLines are the hosts file's lines: localhost, then every node by
// address.
func (a *nodeAddrs) hostsLines() []string {
	lines := []string{"127.0.0.1\tlocalhost", "::1\tlocalhost ip6-localhost ip6-loopback"}
	aliases := make([]string, 0, len(a.byAlias))
	for alias := range a.byAlias {
		aliases = append(aliases, alias)
	}
	sort.Slice(aliases, func(i, j int) bool { return a.byAlias[aliases[i]] < a.byAlias[aliases[j]] })
	for _, alias := range aliases {
		lines = append(lines, ipString(a.byAlias[alias])+"\t"+alias)
	}
	return lines
}

// writeHostsLocked rewrites the hosts file in place (the same inode, which
// the containers' bind mounts keep).
func (c *Cluster) writeHostsLocked() error {
	data := []byte(strings.Join(c.addrs.hostsLines(), "\n") + "\n")
	if err := os.WriteFile(c.addrs.hosts, data, 0o644); err != nil {
		return err
	}
	// On a remote compute host the containers mount the file of the
	// cluster's volume there, rewritten the same way (#2209).
	return c.writeRemoteHosts(data)
}

// hostsMount mounts the cluster's hosts file as a container's /etc/hosts:
// every container of a node (those sharing its network too, which would
// otherwise get the node's Docker-made file).
func (c *Cluster) hostsMount() []string {
	c.addrMu.Lock()
	defer c.addrMu.Unlock()
	if c.addrs == nil {
		return nil
	}
	return []string{"-v", c.addrs.hosts + ":/etc/hosts:ro"}
}

// nodeHosts are the docker run arguments naming every node of the
// cluster in a job driver's /etc/hosts (Docker's, which names the driver
// itself too).
func (c *Cluster) nodeHosts() []string {
	c.addrMu.Lock()
	defer c.addrMu.Unlock()
	if c.addrs == nil {
		return nil
	}
	var args []string
	for _, l := range c.addrs.hostsLines()[2:] {
		f := strings.Fields(l)
		args = append(args, "--add-host", f[1]+":"+f[0])
	}
	return args
}
