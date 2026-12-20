package cluster

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/dockergc"
	"github.com/cloudburrow/cloudburrow/internal/portrange"
)

// A kind node publishes its API server (container port 6443) on a host
// port that, for a cluster made before #3270 or in an instance's port
// range (#2376), was fixed when kind made the node. Docker binds it again
// at every `docker start`, and cannot change it: when another process
// took the port while the node was stopped, the node cannot start
// (#3270's ErrHostPortTaken). Docker can make the container again,
// though, and a kind node is its image, its writable layer (/etc/kubernetes,
// /kind: the cluster's certificates, manifests and configuration), its
// /var volume (etcd, the images, the pods' state), its labels, privileges
// and networks. recreateNode makes the node again from exactly those, as
// internal/remotecompute's carry makes a node again on another Docker, with
// only the API server's host port changed (#3273):
//
//   - `docker commit` keeps the writable layer, in an image labelled for
//     the instance like a move's (dockergc.MoveLabel), so stop and delete
//     remove it once no container runs from it;
//   - the new container mounts the old one's /var volume and every other
//     mount by name, with kind's flags (privileged, seccomp and AppArmor
//     unconfined, /tmp and /run tmpfs, cgroupns private, restart
//     on-failure:1, no init), its devices, sysctls, labels, environment and
//     network addresses;
//   - its API server is published on a port of the instance's range when it
//     has one (Pick, which keeps the port the instance's until Free), and
//     else on a port Docker chooses at each start, as #3270 made new
//     clusters'.
//
// The old container is renamed out of the way first and removed (without
// its volumes, which the new one mounts) only once the new one runs; any
// failure before that removes the new one and gives the old one its name
// back, so the cluster is as it was. Ensure exports the kubeconfig again
// after Start, which writes the new port there, the one place it is
// recorded (claimClusterAPIPort reads it at the next `up`).

// apiServerContainerPort is the kind node's API server port, as Docker
// names it in a container's port bindings.
const apiServerContainerPort = "6443/tcp"

// desktopAPIPortLabel is the label Docker Desktop gives a container that
// publishes the API server's port, which kind reads before the bindings
// (GetAPIServerEndpoint).
const desktopAPIPortLabel = "desktop.docker.io/ports/" + apiServerContainerPort

// errCannotRecreate marks a node recreateNode will not make again: Start
// then returns ErrHostPortTaken, which says how to recover by hand.
var errCannotRecreate = errors.New("the node cannot be made again on another port")

// recreateTries bounds the new ports recreateNode tries when a port it
// Picked from the range is taken before Docker binds it.
const recreateTries = 4

// boundPortRE finds the host port in Docker's bind failures:
// "failed to bind host port 127.0.0.1:41181/tcp: address already in use",
// "Bind for 127.0.0.1:41181 failed: port is already allocated", and
// "listen tcp4 127.0.0.1:41181: bind: address already in use".
var boundPortRE = regexp.MustCompile(`(?:bind host port|Bind for|listen tcp[46]?)\s+(?:\[[0-9A-Fa-f:.]*\]|[0-9.]*):(\d+)`)

// takenPort is the host port Docker's error says was taken, or 0.
func takenPort(msg string) int {
	m := boundPortRE.FindStringSubmatch(msg)
	if m == nil {
		return 0
	}
	p, _ := strconv.Atoi(m[1])
	return p
}

// nodeContainer is what `docker container inspect` says of a node that
// recreateNode needs to make it again.
type nodeContainer struct {
	ID     string `json:"Id"`
	Name   string `json:"Name"`
	Image  string `json:"Image"`
	Config struct {
		Hostname   string            `json:"Hostname"`
		User       string            `json:"User"`
		Env        []string          `json:"Env"`
		Labels     map[string]string `json:"Labels"`
		Tty        bool              `json:"Tty"`
		OpenStdin  bool              `json:"OpenStdin"`
		WorkingDir string            `json:"WorkingDir"`
		StopSignal string            `json:"StopSignal"`
		Image      string            `json:"Image"`
	} `json:"Config"`
	HostConfig struct {
		Binds         []string                 `json:"Binds"`
		Privileged    bool                     `json:"Privileged"`
		SecurityOpt   []string                 `json:"SecurityOpt"`
		Tmpfs         map[string]string        `json:"Tmpfs"`
		PortBindings  map[string][]hostBinding `json:"PortBindings"`
		RestartPolicy struct {
			Name              string `json:"Name"`
			MaximumRetryCount int    `json:"MaximumRetryCount"`
		} `json:"RestartPolicy"`
		CgroupnsMode string            `json:"CgroupnsMode"`
		Init         *bool             `json:"Init"`
		ShmSize      int64             `json:"ShmSize"`
		CapAdd       []string          `json:"CapAdd"`
		CapDrop      []string          `json:"CapDrop"`
		ExtraHosts   []string          `json:"ExtraHosts"`
		NetworkMode  string            `json:"NetworkMode"`
		ReadonlyRoot bool              `json:"ReadonlyRootfs"`
		UsernsMode   string            `json:"UsernsMode"`
		Sysctls      map[string]string `json:"Sysctls"`
		Devices      []struct {
			PathOnHost        string `json:"PathOnHost"`
			PathInContainer   string `json:"PathInContainer"`
			CgroupPermissions string `json:"CgroupPermissions"`
		} `json:"Devices"`
	} `json:"HostConfig"`
	Mounts []struct {
		Type        string `json:"Type"`
		Name        string `json:"Name"`
		Source      string `json:"Source"`
		Destination string `json:"Destination"`
		RW          bool   `json:"RW"`
	} `json:"Mounts"`
	NetworkSettings struct {
		Networks map[string]struct {
			IPAMConfig *struct {
				IPv4Address string `json:"IPv4Address"`
				IPv6Address string `json:"IPv6Address"`
			} `json:"IPAMConfig"`
			IPAddress         string   `json:"IPAddress"`
			GlobalIPv6Address string   `json:"GlobalIPv6Address"`
			Aliases           []string `json:"Aliases"`
		} `json:"Networks"`
	} `json:"NetworkSettings"`
}

type hostBinding struct {
	HostIP   string `json:"HostIp"`
	HostPort string `json:"HostPort"`
}

// apiBinding is the node's one binding of the API server's port. Docker
// Desktop lists a binding given once twice.
func (n nodeContainer) apiBinding() (hostBinding, bool) {
	var out []hostBinding
	for _, b := range n.HostConfig.PortBindings[apiServerContainerPort] {
		if !contains(out, b) {
			out = append(out, b)
		}
	}
	if len(out) != 1 {
		return hostBinding{}, false
	}
	return out[0], true
}

func contains[T comparable](l []T, v T) bool {
	for _, e := range l {
		if e == v {
			return true
		}
	}
	return false
}

// recreateNode makes node n, which Docker could not start because a host
// port it publishes is taken (startErr), again with its API server on
// another port, and starts it. It returns an error wrapping
// errCannotRecreate, and changes nothing, when n is not a node it can make
// again that way: the taken port is not the API server's (an ingress
// mapping's port is the user's to choose), or Docker's error names no port.
func (c *Cluster) recreateNode(ctx context.Context, n string, startErr error) error {
	taken := takenPort(startErr.Error())
	if taken == 0 {
		return fmt.Errorf("%w: Docker's error names no port", errCannotRecreate)
	}
	out, err := c.runner.Run(ctx, "docker", "container", "inspect", n)
	if err != nil {
		return fmt.Errorf("inspect node %s: %w", n, err)
	}
	var infos []nodeContainer
	if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &infos); err != nil || len(infos) != 1 {
		return fmt.Errorf("inspect node %s: unexpected output (%v)", n, err)
	}
	ct := infos[0]
	if ct.Config.Labels["io.x-k8s.kind.cluster"] != c.opts.Name {
		return fmt.Errorf("%w: %s is not a node of %s", errCannotRecreate, n, c.opts.Name)
	}
	api, ok := ct.apiBinding()
	if !ok {
		return fmt.Errorf("%w: %s does not publish its API server once", errCannotRecreate, n)
	}
	if api.HostPort != strconv.Itoa(taken) {
		return fmt.Errorf("%w: the taken port %d is not the API server's but a port mapping's, which the instance's settings fix", errCannotRecreate, taken)
	}
	if err := ct.recreatable(); err != nil {
		return fmt.Errorf("%w: %w", errCannotRecreate, err)
	}
	hostIP := api.HostIP
	if hostIP == "" {
		hostIP = "127.0.0.1"
	}

	stamp := strconv.FormatInt(time.Now().UnixNano(), 36)
	ref := "cloudburrow.local/move-" + refPart(c.instance()) + "-" + refPart(n) + ":port-" + stamp
	fmt.Fprintf(c.log, "cluster: node %s cannot start: its API server's port %d is held by another process; making the node again, with its state, on another port\n", n, taken)
	if _, err := c.runner.Run(ctx, "docker", "commit", "--pause=false",
		"--change", "LABEL "+dockergc.MoveLabel+"="+strconv.Quote(c.instance()), ct.ID, ref); err != nil {
		return fmt.Errorf("save node %s's filesystem: %w", n, err)
	}
	old := n + "-port-" + stamp
	if _, err := c.runner.Run(ctx, "docker", "rename", ct.ID, old); err != nil {
		c.removeImage(ctx, ref)
		return fmt.Errorf("rename node %s: %w", n, err)
	}
	restore := func() {
		// Never -v: the new container mounts the old one's volumes.
		_, _ = c.runner.Run(context.WithoutCancel(ctx), "docker", "rm", "-f", n)
		_, _ = c.runner.Run(context.WithoutCancel(ctx), "docker", "rename", ct.ID, n)
		c.removeImage(context.WithoutCancel(ctx), ref)
	}
	desktop := c.desktopLabels(ctx, ref, ct)
	keepIP := true
	for attempt := 1; ; attempt++ {
		publish, picked, err := apiPublish(hostIP)
		if err != nil {
			restore()
			return err
		}
		if _, ok := desktop[desktopAPIPortLabel]; ok {
			desktop[desktopAPIPortLabel] = ""
			if picked != 0 {
				desktop[desktopAPIPortLabel] = net.JoinHostPort(hostIP, strconv.Itoa(picked))
			}
		}
		err = c.createNode(ctx, ct, n, ref, publish, desktop, keepIP)
		if err != nil && keepIP && strings.Contains(err.Error(), "user specified IP address is supported only") {
			// A network whose subnets Docker chose: the node takes a new
			// address, and kind's entrypoint renews its certificates for it.
			keepIP = false
			_, _ = c.runner.Run(ctx, "docker", "rm", "-f", n)
			err = c.createNode(ctx, ct, n, ref, publish, desktop, keepIP)
		}
		if err == nil {
			_, err = c.runner.Run(ctx, "docker", "start", n)
			if err == nil {
				break
			}
			err = fmt.Errorf("start the new node %s: %w", n, err)
		}
		portrange.FreeAll([]int{picked})
		if picked != 0 && attempt < recreateTries && takenPort(err.Error()) == picked {
			// Taken between Pick and the bind: another port of the range.
			_, _ = c.runner.Run(ctx, "docker", "rm", "-f", n)
			continue
		}
		restore()
		return err
	}
	if _, err := c.runner.Run(ctx, "docker", "rm", ct.ID); err != nil {
		return fmt.Errorf("node %s runs again on a new port, but its old container %s was not removed: %w", n, old, err)
	}
	// The old container's own image, a move's or an earlier recreate's,
	// goes once nothing runs from it.
	if strings.HasPrefix(ct.Config.Image, "cloudburrow.local/move-") {
		c.removeImage(ctx, ct.Config.Image)
	}
	fmt.Fprintf(c.log, "cluster: node %s runs again, with its API server on a new port\n", n)
	return nil
}

// instance is the instance the cluster is the own cluster of.
func (c *Cluster) instance() string { return c.opts.Instance }

// removeImage removes ref, never forced: an image a container runs from,
// or another image builds on, stays.
func (c *Cluster) removeImage(ctx context.Context, ref string) {
	_, _ = c.runner.Run(ctx, "docker", "rmi", ref)
}

// apiPublish is the --publish value of the new node's API server: a port
// of the instance's range (#2376), Picked and so the instance's until
// Free, or, with no range, a port Docker chooses at each start (#3270).
func apiPublish(hostIP string) (string, int, error) {
	if _, ok := portrange.Current(); !ok {
		return bracket(hostIP) + "::" + apiServerContainerPort, 0, nil
	}
	p, err := portrange.Pick(hostIP)
	if err != nil {
		return "", 0, fmt.Errorf("a host port for the cluster's API server: %w", err)
	}
	return bracket(hostIP) + ":" + strconv.Itoa(p) + ":" + apiServerContainerPort, p, nil
}

func bracket(ip string) string {
	if strings.Contains(ip, ":") {
		return "[" + ip + "]"
	}
	return ip
}

// refPart is s as a part of an image reference.
func refPart(s string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(s) {
		if r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '-' || r == '.' || r == '_' {
			b.WriteRune(r)
		} else {
			b.WriteByte('-')
		}
	}
	return b.String()
}

// recreatable says why the node's configuration has something createNode
// would not carry over, or nil.
func (n nodeContainer) recreatable() error {
	for _, m := range n.Mounts {
		switch m.Type {
		case "volume":
			if m.Name == "" {
				return fmt.Errorf("its volume at %s has no name", m.Destination)
			}
		case "bind":
		default:
			return fmt.Errorf("its %s mount at %s", m.Type, m.Destination)
		}
	}
	for p, bs := range n.HostConfig.PortBindings {
		if p != apiServerContainerPort && len(bs) > 0 && !strings.HasSuffix(p, "/tcp") && !strings.HasSuffix(p, "/udp") && !strings.HasSuffix(p, "/sctp") {
			return fmt.Errorf("its port binding %s", p)
		}
	}
	return nil
}

// desktopLabels is Docker Desktop's labels of the node, which its committed
// image ref carries (Docker Desktop hides them from a container's inspect
// but `docker commit` writes them): each is given at create, or the new
// container would keep the old port's (the carry's desktopPortLabels). The
// API server's is set by recreateNode; any other port's is the node's own
// binding of it.
func (c *Cluster) desktopLabels(ctx context.Context, ref string, ct nodeContainer) map[string]string {
	desktop := map[string]string{}
	if out, err := c.runner.Run(ctx, "docker", "image", "inspect", "--format", "{{json .Config.Labels}}", ref); err == nil {
		var labels map[string]string
		if json.Unmarshal([]byte(strings.TrimSpace(out)), &labels) == nil {
			for k, v := range labels {
				if strings.HasPrefix(k, "desktop.docker.io/") {
					desktop[k] = v
				}
			}
		}
	}
	for k, v := range ct.Config.Labels {
		if strings.HasPrefix(k, "desktop.docker.io/") {
			desktop[k] = v
		}
	}
	const prefix = "desktop.docker.io/ports/"
	for k := range desktop {
		port, ok := strings.CutPrefix(k, prefix)
		if !ok || port == apiServerContainerPort {
			continue
		}
		desktop[k] = ""
		for _, b := range ct.HostConfig.PortBindings[port] {
			if b.HostPort != "" {
				ip := b.HostIP
				if ip == "" || ip == "0.0.0.0" {
					ip = "127.0.0.1"
				}
				desktop[k] = net.JoinHostPort(ip, b.HostPort)
				break
			}
		}
	}
	return desktop
}

// createNode makes the container n from image ref with ct's configuration,
// its API server published by publish, and connects it to ct's networks,
// at ct's addresses when keepIP and no running container holds them.
func (c *Cluster) createNode(ctx context.Context, ct nodeContainer, n, ref, publish string, desktop map[string]string, keepIP bool) error {
	args := createNodeArgs(ct, n, ref, publish, desktop)
	nets := ct.networks()
	netArgs := func(net string) []string {
		var a []string
		if !keepIP || net == "bridge" {
			return a
		}
		ip4, ip6 := ct.addresses(net)
		if c.addressHeld(ctx, net, ct.ID, ip4, ip6) {
			fmt.Fprintf(c.log, "cluster: node %s's address on %s is another container's now: it takes a new one, and kind renews its certificates for it\n", n, net)
			return a
		}
		if ip4 != "" {
			a = append(a, "--ip", ip4)
		}
		if ip6 != "" {
			a = append(a, "--ip6", ip6)
		}
		return a
	}
	aliases := func(net string) []string {
		var a []string
		if net == "bridge" {
			return a
		}
		for _, al := range ct.NetworkSettings.Networks[net].Aliases {
			if al != n && !strings.HasPrefix(ct.ID, al) {
				a = append(a, "--alias", al)
			}
		}
		return a
	}
	if len(nets) > 0 {
		args = append(args, "--network", nets[0])
		args = append(args, netArgs(nets[0])...)
		args = append(args, aliases(nets[0])...)
	}
	args = append(args, ref)
	if _, err := c.runner.Run(ctx, "docker", args...); err != nil {
		return fmt.Errorf("create the new node %s: %w", n, err)
	}
	for _, net := range nets[min(1, len(nets)):] {
		a := append([]string{"network", "connect"}, netArgs(net)...)
		a = append(a, aliases(net)...)
		if _, err := c.runner.Run(ctx, "docker", append(a, net, n)...); err != nil {
			return fmt.Errorf("connect the new node %s to %s: %w", n, net, err)
		}
	}
	return nil
}

// networks is the node's networks, its NetworkMode first.
func (n nodeContainer) networks() []string {
	var nets []string
	for k := range n.NetworkSettings.Networks {
		if k != n.HostConfig.NetworkMode {
			nets = append(nets, k)
		}
	}
	sort.Strings(nets)
	if m := n.HostConfig.NetworkMode; m != "" && m != "default" {
		nets = append([]string{m}, nets...)
	}
	return nets
}

// addresses is the node's IPv4 and IPv6 address on network net, its
// configured ones first.
func (n nodeContainer) addresses(net string) (ip4, ip6 string) {
	e := n.NetworkSettings.Networks[net]
	ip4, ip6 = e.IPAddress, e.GlobalIPv6Address
	if e.IPAMConfig != nil {
		if e.IPAMConfig.IPv4Address != "" {
			ip4 = e.IPAMConfig.IPv4Address
		}
		if e.IPAMConfig.IPv6Address != "" {
			ip6 = e.IPAMConfig.IPv6Address
		}
	}
	return ip4, ip6
}

// addressHeld reports whether a running container other than self holds
// ip4 or ip6 on network net.
func (c *Cluster) addressHeld(ctx context.Context, net, self, ip4, ip6 string) bool {
	if ip4 == "" && ip6 == "" {
		return false
	}
	out, err := c.runner.Run(ctx, "docker", "network", "inspect", "--format", "{{json .Containers}}", net)
	if err != nil {
		return false
	}
	var eps map[string]struct {
		IPv4Address string `json:"IPv4Address"`
		IPv6Address string `json:"IPv6Address"`
	}
	if json.Unmarshal([]byte(strings.TrimSpace(out)), &eps) != nil {
		return false
	}
	for id, e := range eps {
		if id == self {
			continue
		}
		a4, _, _ := strings.Cut(e.IPv4Address, "/")
		a6, _, _ := strings.Cut(e.IPv6Address, "/")
		if ip4 != "" && a4 == ip4 || ip6 != "" && a6 == ip6 {
			return true
		}
	}
	return false
}

// createNodeArgs is `docker create`'s arguments, but the networks and the
// image, for a node like ct named n: kind's own flags as ct has them
// (provision.go's commonArgs and runArgsForNode), its labels, mounts,
// devices and environment, and every port binding of ct but the API
// server's, which is publish.
func createNodeArgs(ct nodeContainer, n, ref, publish string, desktop map[string]string) []string {
	args := []string{"create", "--name", n}
	if ct.Config.Hostname != "" && !strings.HasPrefix(ct.ID, ct.Config.Hostname) {
		args = append(args, "--hostname", ct.Config.Hostname)
	}
	for _, k := range sortedKeys(desktop) {
		args = append(args, "--label", k+"="+desktop[k])
	}
	for _, k := range sortedKeys(ct.Config.Labels) {
		if _, ok := desktop[k]; !ok {
			args = append(args, "--label", k+"="+ct.Config.Labels[k])
		}
	}
	if ct.Config.User != "" {
		args = append(args, "--user", ct.Config.User)
	}
	if ct.Config.Tty {
		args = append(args, "--tty")
	}
	if ct.Config.OpenStdin {
		args = append(args, "--interactive")
	}
	if ct.Config.WorkingDir != "" {
		args = append(args, "--workdir", ct.Config.WorkingDir)
	}
	if ct.Config.StopSignal != "" {
		args = append(args, "--stop-signal", ct.Config.StopSignal)
	}
	hc := ct.HostConfig
	if hc.Privileged {
		args = append(args, "--privileged")
	}
	for _, o := range hc.SecurityOpt {
		args = append(args, "--security-opt", o)
	}
	for _, k := range sortedKeys(hc.Tmpfs) {
		spec := k
		if hc.Tmpfs[k] != "" {
			spec += ":" + hc.Tmpfs[k]
		}
		args = append(args, "--tmpfs", spec)
	}
	args = append(args, "--publish", publish)
	for _, spec := range publishSpecs(hc.PortBindings) {
		args = append(args, "--publish", spec)
	}
	if r := hc.RestartPolicy; r.Name != "" && r.Name != "no" {
		pol := r.Name
		if r.Name == "on-failure" && r.MaximumRetryCount > 0 {
			pol += ":" + strconv.Itoa(r.MaximumRetryCount)
		}
		args = append(args, "--restart", pol)
	}
	if hc.CgroupnsMode != "" {
		args = append(args, "--cgroupns", hc.CgroupnsMode)
	}
	if hc.Init != nil {
		// kind's --init=false: its entrypoint is PID 1, whatever the
		// daemon's default.
		args = append(args, "--init="+strconv.FormatBool(*hc.Init))
	}
	if hc.UsernsMode != "" {
		args = append(args, "--userns", hc.UsernsMode)
	}
	if hc.ShmSize > 0 && hc.ShmSize != 64<<20 {
		args = append(args, "--shm-size", strconv.FormatInt(hc.ShmSize, 10))
	}
	for _, cp := range hc.CapAdd {
		args = append(args, "--cap-add", cp)
	}
	for _, cp := range hc.CapDrop {
		args = append(args, "--cap-drop", cp)
	}
	for _, h := range hc.ExtraHosts {
		args = append(args, "--add-host", h)
	}
	if hc.ReadonlyRoot {
		args = append(args, "--read-only")
	}
	for _, k := range sortedKeys(hc.Sysctls) {
		args = append(args, "--sysctl", k+"="+hc.Sysctls[k])
	}
	for _, d := range hc.Devices {
		spec := d.PathOnHost
		if d.PathInContainer != "" && d.PathInContainer != d.PathOnHost || d.CgroupPermissions != "" && d.CgroupPermissions != "rwm" {
			spec += ":" + d.PathInContainer
			if d.CgroupPermissions != "" && d.CgroupPermissions != "rwm" {
				spec += ":" + d.CgroupPermissions
			}
		}
		args = append(args, "--device", spec)
	}
	// Binds as kind gave them (-v host:container[:options]), then every
	// volume by name: the node's /var, anonymous, is the old node's, which
	// keeps etcd, the images and the pods' state.
	bound := map[string]bool{}
	for _, b := range hc.Binds {
		args = append(args, "--volume", b)
		if parts := strings.Split(b, ":"); len(parts) >= 2 {
			bound[parts[1]] = true
		}
	}
	for _, m := range ct.Mounts {
		switch {
		case m.Type == "volume":
			spec := "type=volume,src=" + m.Name + ",dst=" + m.Destination
			if !m.RW {
				spec += ",readonly"
			}
			args = append(args, "--mount", spec)
		case m.Type == "bind" && !bound[m.Destination]:
			spec := "type=bind,src=" + m.Source + ",dst=" + m.Destination
			if !m.RW {
				spec += ",readonly"
			}
			args = append(args, "--mount", spec)
		}
	}
	for _, e := range ct.Config.Env {
		args = append(args, "-e", e)
	}
	return args
}

// publishSpecs is the node's port bindings but the API server's as
// --publish values, each once: Docker Desktop records a binding given once
// twice.
func publishSpecs(bindings map[string][]hostBinding) []string {
	var specs []string
	seen := map[string]bool{}
	for _, p := range sortedKeys(bindings) {
		if p == apiServerContainerPort {
			continue
		}
		for _, b := range bindings[p] {
			spec := p
			if b.HostPort != "" || b.HostIP != "" {
				spec = b.HostPort + ":" + p
				if b.HostIP != "" {
					spec = bracket(b.HostIP) + ":" + spec
				}
			}
			if !seen[spec] {
				seen[spec] = true
				specs = append(specs, spec)
			}
		}
	}
	return specs
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
