package portrange

import (
	"net"
	"strconv"
	"strings"
)

// Publish is Docker's -p value publishing containerPort on host: with no
// range "host::containerPort", Docker's choice of host port, as before;
// with one, "host:P:containerPort", P Picked for the container, which the
// caller Frees once the container is gone (port is P, or 0).
func Publish(host, containerPort string) (spec string, port int, err error) {
	if _, ok := Current(); !ok {
		return host + "::" + containerPort, 0, nil
	}
	p, err := Pick(host)
	if err != nil {
		return "", 0, err
	}
	return net.JoinHostPort(host, strconv.Itoa(p)) + ":" + containerPort, p, nil
}

// PublishTaken reports whether Docker's words say a published host port
// was taken before the container could bind it.
func PublishTaken(out string) bool {
	return strings.Contains(out, "port is already allocated") || strings.Contains(out, "address already in use")
}

// RunPublishing starts a container that publishes containerPorts on host
// (#2376). run is given one -p value per port, in order, and returns
// Docker's output; when Docker refuses because a host port was taken
// between Pick and the bind, remove clears what the attempt left and the
// container is started again on other ports of the range, a few times.
// It returns the host ports chosen (0s with no range), for the caller to
// Free once the container is gone.
func RunPublishing(host string, containerPorts []string, run func(publish []string) (string, error), remove func()) ([]int, string, error) {
	var out string
	var err error
	for attempt := 0; ; attempt++ {
		specs := make([]string, len(containerPorts))
		ports := make([]int, len(containerPorts))
		for i, cp := range containerPorts {
			if specs[i], ports[i], err = Publish(host, cp); err != nil {
				FreeAll(ports)
				return nil, "", err
			}
		}
		out, err = run(specs)
		if err == nil {
			return ports, out, nil
		}
		FreeAll(ports)
		if attempt == 3 || !PublishTaken(out+err.Error()) {
			return nil, out, err
		}
		if remove != nil {
			remove()
		}
	}
}

// FreeAll Frees each port; 0s are skipped.
func FreeAll(ports []int) {
	for _, p := range ports {
		if p != 0 {
			Free(p)
		}
	}
}
