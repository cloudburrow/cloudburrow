package cluster

import (
	"context"
	"crypto/sha1"
	"encoding/binary"
	"net"
	"os"
	"slices"
	"strconv"
	"strings"
)

// KindNetwork is the Docker network kind puts every node on: the
// instance's, its Kubernetes Engine clusters' (gke.go) and the on-premises
// sites' routers (onprem.go).
const KindNetwork = "kind"

// KindNetworkMTU is the MTU CloudBurrow gives kind's network when it is
// the one to create it, Docker Desktop's own (65535). A VM's interface
// takes its VPC network's MTU, up to 8896 as on Google
// (cloud.google.com/vpc/docs/mtu), on a VXLAN device (vpc0) over its pod's
// eth0, and Linux refuses a VXLAN MTU above its underlay's less the 50
// bytes of encapsulation (and lowers what crosses it to that by path MTU
// discovery). A pod's eth0 has its node's MTU (kindnet), and a node's is
// its Docker network's: on a Docker Engine whose bridge has 1500, the
// network kind makes would hold every VM to 1450, below Google's 1460
// default.
const KindNetworkMTU = 65535

// ensureKindNetwork makes kind's network with KindNetworkMTU when it does
// not exist, as kind itself would make it otherwise (a bridge with IP
// masquerade and kind's IPv6 ULA subnet for "kind", IPv4 only where
// Docker's IPv6 is off). One that exists is kept as it is: other clusters
// may use it. On any other failure kind makes it, as before.
func (c *Cluster) ensureKindNetwork(ctx context.Context) {
	if os.Getenv("KIND_EXPERIMENTAL_DOCKER_NETWORK") != "" {
		return
	}
	if _, err := c.runner.Run(ctx, "docker", "network", "inspect", "--format", "{{.Name}}", KindNetwork); err == nil {
		return
	}
	args := []string{"network", "create", "-d=bridge",
		"-o", "com.docker.network.bridge.enable_ip_masquerade=true",
		"-o", "com.docker.network.driver.mtu=" + strconv.Itoa(KindNetworkMTU)}
	v6 := append(slices.Clone(args), "--ipv6", "--subnet", kindULASubnet(KindNetwork, 0), KindNetwork)
	if _, err := c.runner.Run(ctx, "docker", v6...); err != nil && strings.Contains(err.Error(), "IPv6") {
		_, _ = c.runner.Run(ctx, "docker", append(args, KindNetwork)...)
	}
}

// kindULASubnet is kind's IPv6 subnet for a network named name
// (sigs.k8s.io/kind's generateULASubnetFromName): fc00::/8 and the next
// six bytes of the SHA-1 of the name and the attempt, a /64.
func kindULASubnet(name string, attempt int32) string {
	ip := make(net.IP, 16)
	ip[0] = 0xfc
	h := sha1.New()
	_, _ = h.Write([]byte(name))
	_ = binary.Write(h, binary.LittleEndian, attempt)
	bs := h.Sum(nil)
	copy(ip[2:8], bs[2:8])
	return (&net.IPNet{IP: ip, Mask: net.CIDRMask(64, 128)}).String()
}
