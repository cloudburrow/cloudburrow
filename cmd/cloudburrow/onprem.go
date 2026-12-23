package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/dockergc"
	"github.com/cloudburrow/cloudburrow/internal/hostdocker"
	"github.com/cloudburrow/cloudburrow/internal/ipsec"
	"github.com/cloudburrow/cloudburrow/internal/service/compute"
)

// On-premises sites (#2383, round 2): the far end of Cloud VPN, on this
// machine. Google's Cloud VPN connects a VPC network to a network outside
// Google Cloud, whose VPN router the customer runs; here a site is that
// network and its router, made by CloudBurrow:
//
//   - its router: a container on the kind cluster's network running
//     cbvpnd (internal/ipsec), which answers the Cloud VPN tunnels' IKEv2
//     and carries their packets in ESP, and GoBGP's gobgpd, which speaks
//     BGP with the Cloud Routers over the tunnels and advertises the
//     site's ranges; the routes it learns are put in its kernel, through
//     the tunnels' TUN devices, by the loop below;
//   - the site's network: lan0, a bridge inside the router container
//     holding the router's address in the site's range, and its hosts,
//     network namespaces of that container on lan0 (a veth each), whose
//     default route is the router. A Docker network would not do: Docker
//     drops a routed packet on an --internal network (its DOCKER-INTERNAL
//     chain refuses addresses outside the subnet), and any other network
//     reaches the internet. The router's table forwards between lan0 and
//     the tunnels, nothing else, and lan0 has no other way out, so nothing
//     of the site leaves the machine. The router is privileged, as the
//     tunnel endpoints' pods are: it makes the hosts' namespaces.
//
// A site's interfaces are public addresses it claims: an external VPN
// gateway (or a Classic tunnel's peerIp) naming one reaches this router,
// at its address on the kind network, through the tunnel endpoints' NAT
// (compute's vpnipsec.go). The site is configured as an on-premises
// router is: by its administrator, with the Cloud VPN gateway's
// addresses, the shared secrets, the tunnels' inside addresses and the
// Cloud Routers' BGP addresses and ASN. Sites are CloudBurrow's, not
// Google's: the admin API's /admin/onprem/sites, `cloudburrow onprem` and
// the console's Instance > On-premises sites page manage them.

// onPremLabel marks a site's containers and network, with the site's name.
const onPremLabel = "cloudburrow.dev/onprem"

// onPremConfigLabel is the hash of the configuration a site's router
// container was made from: another configuration makes it again.
const onPremConfigLabel = "cloudburrow.dev/onprem-config"

// OnPremSiteSpec is a site as its administrator gives it.
type OnPremSiteSpec struct {
	Name string `json:"name"`
	// Interfaces are the public addresses the site's router claims; an
	// external VPN gateway's interfaces name them.
	Interfaces []string `json:"interfaces"`
	// Network is the site's range: its Docker network's subnet.
	Network string `json:"network"`
	// Router is the router's address on it: the range's last usable
	// address by default.
	Router string `json:"router,omitempty"`
	// ASN is the router's BGP ASN.
	ASN uint32 `json:"asn,omitempty"`
	// Advertise are the ranges the router advertises: Network by default.
	Advertise []string `json:"advertise,omitempty"`
	// IKE and ESP are the router's proposals (internal/ipsec's names):
	// its defaults when empty.
	IKE []string `json:"ike,omitempty"`
	ESP []string `json:"esp,omitempty"`
	// Tunnels are the Cloud VPN tunnels it answers.
	Tunnels []OnPremTunnelSpec `json:"tunnels"`
	// CrossConnects are the Dedicated Interconnect connections the site's
	// router is cross-connected to (#2383, round 3), by relative name
	// (projects/P/global/interconnects/N): each is provisioned while the
	// site runs.
	CrossConnects []string `json:"crossConnects,omitempty"`
	// Attachments are the VLAN attachments the site's router is the
	// customer router of.
	Attachments []OnPremAttachmentSpec `json:"attachments,omitempty"`
	// Hosts are containers on the site's network.
	Hosts []OnPremHostSpec `json:"hosts,omitempty"`
}

// OnPremTunnelSpec is one tunnel the site's router answers.
type OnPremTunnelSpec struct {
	Name string `json:"name"`
	// Interface is which of the site's interfaces the tunnel is to (its
	// IKE identity): the first by default.
	Interface string `json:"interface,omitempty"`
	// PeerIP is the Cloud VPN gateway interface's address (its identity).
	PeerIP       string `json:"peerIp"`
	SharedSecret string `json:"sharedSecret"`
	// InsideIP is the router's address in the tunnel, with its prefix
	// (the Cloud Router interface's ipRange's other address), for BGP.
	InsideIP string `json:"insideIp,omitempty"`
	// BGPPeerIP and BGPPeerASN are the Cloud Router's BGP address and ASN
	// on the tunnel; none is no BGP.
	BGPPeerIP  string `json:"bgpPeerIp,omitempty"`
	BGPPeerASN uint32 `json:"bgpPeerAsn,omitempty"`
	// Routes are static routes through the tunnel (a Classic VPN's).
	Routes []string `json:"routes,omitempty"`
	// MTU is the tunnel device's MTU: 1400 by default; a tunnel over an
	// encrypted VLAN attachment (HA VPN over Cloud Interconnect, #2419)
	// is set to Google's 1354 to 1386 payload MTU.
	MTU int `json:"mtu,omitempty"`
}

// OnPremAttachmentSpec is one VLAN attachment the site's router ends
// (#2383, round 3): configured as an on-premises router is for one, with
// the attachment's VLAN ID, its customerRouterIpAddress and its Cloud
// Router's address and ASN.
type OnPremAttachmentSpec struct {
	Name string `json:"name"`
	// Attachment is the attachment's relative name
	// (projects/P/regions/R/interconnectAttachments/N).
	Attachment string `json:"attachment"`
	// VLAN is the attachment's VLAN ID (vlanTag8021q): another one carries
	// nothing, as on a real link.
	VLAN int `json:"vlan"`
	// InsideIP is the router's address on the attachment, with its prefix:
	// the attachment's customerRouterIpAddress.
	InsideIP string `json:"insideIp"`
	// CloudRouterIP is the attachment's cloudRouterIpAddress (no prefix).
	CloudRouterIP string `json:"cloudRouterIp"`
	// BGPPeerASN is the Cloud Router's ASN; none is no BGP. LocalASN is
	// the ASN the router speaks on this session (a Layer 3 partner's
	// partnerAsn): the site's by default.
	BGPPeerASN uint32 `json:"bgpPeerAsn,omitempty"`
	LocalASN   uint32 `json:"localAsn,omitempty"`
	// Routes are static routes through the attachment.
	Routes []string `json:"routes,omitempty"`
	// MTU is the router's interface MTU on the attachment (#2383, round
	// 4): the attachment's mtu (1440, 1460, 1500 or 8896) as its owner
	// sets it on the router; 1440, the attachment's default, when unset.
	MTU int `json:"mtu,omitempty"`
}

// linkMTU is the MTU of the router's tunnel device.
func (t OnPremTunnelSpec) linkMTU() int {
	if t.MTU == 0 {
		return 1400
	}
	return t.MTU
}

// linkMTU is the MTU of the router's side of the attachment.
func (a OnPremAttachmentSpec) linkMTU() int {
	if a.MTU == 0 {
		return 1440
	}
	return a.MTU
}

var (
	attachmentRel   = regexp.MustCompile(`^projects/[^/]+/regions/[^/]+/interconnectAttachments/[a-z]([-a-z0-9]*[a-z0-9])?$`)
	interconnectRel = regexp.MustCompile(`^projects/[^/]+/global/interconnects/[a-z]([-a-z0-9]*[a-z0-9])?$`)
)

// OnPremHostSpec is a host on the site's network.
type OnPremHostSpec struct {
	Name string `json:"name"`
	IP   string `json:"ip"`
	// Command runs in the host's shell (sh -c) once its route is set;
	// the host stays up after it.
	Command string `json:"command,omitempty"`
}

// OnPremSiteStatus is a site and what its router reports.
type OnPremSiteStatus struct {
	OnPremSiteSpec
	State string `json:"state"`
	Error string `json:"error,omitempty"`
	// Container is the router's container, Address its address on the
	// kind network (where the tunnel endpoints reach it).
	Container string               `json:"container,omitempty"`
	Address   string               `json:"address,omitempty"`
	Tunnel    []OnPremTunnelStatus `json:"tunnelStatus,omitempty"`
	// Attachment is each VLAN attachment's link as the router sees it.
	Attachment []OnPremTunnelStatus `json:"attachmentStatus,omitempty"`
	HostState  []OnPremHostStatus   `json:"hostStatus,omitempty"`
	// Routes are the routes the router has through the tunnels, each
	// "PREFIX dev ...".
	Routes []string `json:"routes,omitempty"`
}

// OnPremTunnelStatus is a tunnel as the site's router sees it.
type OnPremTunnelStatus struct {
	Name, Device string
	ipsec.TunnelState
	BGP     string   `json:"bgp,omitempty"`
	Learned []string `json:"learned,omitempty"`
}

// OnPremHostStatus is a host: a network namespace of the router's
// container (`docker exec CONTAINER ip netns exec NAME ...` runs in it).
type OnPremHostStatus struct {
	Name      string `json:"name"`
	IP        string `json:"ip"`
	Container string `json:"container"`
	Netns     string `json:"netns"`
	State     string `json:"state"`
}

var onPremName = regexp.MustCompile(`^[a-z]([-a-z0-9]{0,30}[a-z0-9])?$`)

// validate checks a site and fills its defaults.
func (sp *OnPremSiteSpec) validate() error {
	if !onPremName.MatchString(sp.Name) {
		return fmt.Errorf("name %q: lowercase letters, digits and hyphens, starting with a letter, at most 32", sp.Name)
	}
	if len(sp.Interfaces) == 0 && len(sp.Attachments) == 0 {
		return errors.New("interfaces: at least one public address the site's router claims (or a VLAN attachment)")
	}
	if len(sp.Interfaces) == 0 && len(sp.Tunnels) > 0 {
		return errors.New("tunnels: a tunnel needs one of the site's interfaces")
	}
	for _, a := range sp.Interfaces {
		if ip, err := netip.ParseAddr(a); err != nil || !ip.Is4() {
			return fmt.Errorf("interfaces: %q is not an IPv4 address", a)
		}
	}
	pfx, err := netip.ParsePrefix(sp.Network)
	if err != nil || !pfx.Addr().Is4() || pfx.Bits() > 29 || pfx.Masked() != pfx {
		return fmt.Errorf("network %q: an IPv4 range of /29 or more, written as its first address", sp.Network)
	}
	if sp.Router == "" {
		last := pfx.Addr().As4()
		v := uint32(last[0])<<24 | uint32(last[1])<<16 | uint32(last[2])<<8 | uint32(last[3])
		v += uint32(1)<<(32-pfx.Bits()) - 2
		sp.Router = netip.AddrFrom4([4]byte{byte(v >> 24), byte(v >> 16), byte(v >> 8), byte(v)}).String()
	}
	if r, err := netip.ParseAddr(sp.Router); err != nil || !pfx.Contains(r) || r == pfx.Addr() || r == pfx.Addr().Next() {
		return fmt.Errorf("router %q: an address of %s other than its first (its Docker bridge's is the second)", sp.Router, sp.Network)
	}
	if sp.ASN == 0 {
		sp.ASN = 65000
	}
	if len(sp.Advertise) == 0 {
		sp.Advertise = []string{sp.Network}
	}
	for _, a := range sp.Advertise {
		if p, err := netip.ParsePrefix(a); err != nil || !p.Addr().Is4() {
			return fmt.Errorf("advertise: %q is not an IPv4 range", a)
		}
	}
	names := map[string]bool{}
	for i := range sp.Tunnels {
		t := &sp.Tunnels[i]
		if !onPremName.MatchString(t.Name) || names[t.Name] {
			return fmt.Errorf("tunnels[%d].name %q: a unique lowercase name", i, t.Name)
		}
		names[t.Name] = true
		if t.Interface == "" {
			t.Interface = sp.Interfaces[0]
		}
		if !hasString(sp.Interfaces, t.Interface) {
			return fmt.Errorf("tunnels[%d].interface %q is none of the site's interfaces", i, t.Interface)
		}
		if ip, err := netip.ParseAddr(t.PeerIP); err != nil || !ip.Is4() {
			return fmt.Errorf("tunnels[%d].peerIp %q: the Cloud VPN gateway interface's IPv4 address", i, t.PeerIP)
		}
		if t.SharedSecret == "" {
			return fmt.Errorf("tunnels[%d].sharedSecret is required", i)
		}
		if t.MTU != 0 && (t.MTU < 576 || t.MTU > 1500) {
			return fmt.Errorf("tunnels[%d].mtu %d: 576 to 1500", i, t.MTU)
		}
		if t.InsideIP != "" {
			if _, err := netip.ParsePrefix(t.InsideIP); err != nil {
				return fmt.Errorf("tunnels[%d].insideIp %q: an address with its prefix, as 169.254.0.2/30", i, t.InsideIP)
			}
		}
		if t.BGPPeerIP != "" {
			if t.InsideIP == "" || t.BGPPeerASN == 0 {
				return fmt.Errorf("tunnels[%d]: a BGP peer needs insideIp and bgpPeerAsn", i)
			}
			if _, err := netip.ParseAddr(t.BGPPeerIP); err != nil {
				return fmt.Errorf("tunnels[%d].bgpPeerIp %q is not an address", i, t.BGPPeerIP)
			}
		}
		for _, r := range t.Routes {
			if _, err := netip.ParsePrefix(r); err != nil {
				return fmt.Errorf("tunnels[%d].routes: %q is not a range", i, r)
			}
		}
	}
	for i, c := range sp.CrossConnects {
		if !interconnectRel.MatchString(c) {
			return fmt.Errorf("crossConnects[%d] %q: an Interconnect connection's relative name, projects/P/global/interconnects/N", i, c)
		}
	}
	atts := map[string]bool{}
	for i := range sp.Attachments {
		a := &sp.Attachments[i]
		if !onPremName.MatchString(a.Name) || names[a.Name] {
			return fmt.Errorf("attachments[%d].name %q: a unique lowercase name (none of the tunnels')", i, a.Name)
		}
		names[a.Name] = true
		if !attachmentRel.MatchString(a.Attachment) || atts[a.Attachment] {
			return fmt.Errorf("attachments[%d].attachment %q: a VLAN attachment's relative name, projects/P/regions/R/interconnectAttachments/N, once", i, a.Attachment)
		}
		atts[a.Attachment] = true
		if a.VLAN < 2 || a.VLAN > 4093 {
			return fmt.Errorf("attachments[%d].vlan %d: the attachment's VLAN ID, 2 to 4093", i, a.VLAN)
		}
		if a.MTU != 0 && a.MTU != 1440 && a.MTU != 1460 && a.MTU != 1500 && a.MTU != 8896 {
			return fmt.Errorf("attachments[%d].mtu %d: the attachment's MTU, 1440, 1460, 1500 or 8896", i, a.MTU)
		}
		in, err := netip.ParsePrefix(a.InsideIP)
		if err != nil || !in.Addr().Is4() || !in.Addr().IsLinkLocalUnicast() {
			return fmt.Errorf("attachments[%d].insideIp %q: the attachment's customerRouterIpAddress, as 169.254.0.2/29", i, a.InsideIP)
		}
		cr, err := netip.ParseAddr(a.CloudRouterIP)
		if err != nil || !in.Masked().Contains(cr) || cr == in.Addr() {
			return fmt.Errorf("attachments[%d].cloudRouterIp %q: the attachment's cloudRouterIpAddress, in %s", i, a.CloudRouterIP, in.Masked())
		}
		for _, r := range a.Routes {
			if _, err := netip.ParsePrefix(r); err != nil {
				return fmt.Errorf("attachments[%d].routes: %q is not a range", i, r)
			}
		}
	}
	if len(sp.Tunnels)+len(sp.Attachments) > 16 {
		return errors.New("tunnels and attachments: at most 16 together")
	}
	hosts := map[string]bool{}
	for i := range sp.Hosts {
		h := &sp.Hosts[i]
		if !onPremName.MatchString(h.Name) || hosts[h.Name] {
			return fmt.Errorf("hosts[%d].name %q: a unique lowercase name", i, h.Name)
		}
		hosts[h.Name] = true
		ip, err := netip.ParseAddr(h.IP)
		if err != nil || !pfx.Contains(ip) || h.IP == sp.Router || ip == pfx.Addr() || ip.Prev() == pfx.Addr() {
			return fmt.Errorf("hosts[%d].ip %q: an address of %s, not the router's", i, h.IP, sp.Network)
		}
	}
	return nil
}

// onPremSite is a site and what the loop last found.
type onPremSite struct {
	spec   OnPremSiteSpec
	status OnPremSiteStatus
}

// onPremSites keeps the instance's sites.
type onPremSites struct {
	svc  *computeService
	file string
	mu   sync.Mutex
	// sites by name; gone are the names deleted since the loop last
	// removed their containers.
	sites map[string]*onPremSite
	// image is the routers' and hosts' image once built.
	image string
	wake  chan struct{}
}

func newOnPremSites(svc *computeService, file string) *onPremSites {
	m := &onPremSites{svc: svc, file: file, sites: map[string]*onPremSite{}, wake: make(chan struct{}, 1)}
	if file != "" {
		if raw, err := os.ReadFile(file); err == nil {
			var specs []OnPremSiteSpec
			if json.Unmarshal(raw, &specs) == nil {
				for _, sp := range specs {
					if sp.validate() == nil {
						m.sites[sp.Name] = &onPremSite{spec: sp, status: provisioningSite(sp)}
					}
				}
			}
		}
	}
	return m
}

func (m *onPremSites) instance() string { return m.svc.cfg.Name }

func (m *onPremSites) containerName(site string) string {
	return "cloudburrow-" + m.instance() + "-onprem-" + site
}

// computeSites are the sites as Compute Engine sees them (UseOnPremSites):
// it holds its lock while calling, so this reads only m's.
func (m *onPremSites) computeSites() []compute.OnPremSite {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []compute.OnPremSite
	for _, s := range m.sites {
		cs := compute.OnPremSite{Name: s.spec.Name, PublicIPs: append([]string(nil), s.spec.Interfaces...), Addr: s.status.Address,
			CrossConnects: append([]string(nil), s.spec.CrossConnects...)}
		for _, a := range s.spec.Attachments {
			cs.Attachments = append(cs.Attachments, a.Attachment)
		}
		out = append(out, cs)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// save writes the sites' specs.
func (m *onPremSites) saveLocked() error {
	if m.file == "" {
		return nil
	}
	var specs []OnPremSiteSpec
	for _, s := range m.sites {
		specs = append(specs, s.spec)
	}
	sort.Slice(specs, func(i, j int) bool { return specs[i].Name < specs[j].Name })
	raw, _ := json.MarshalIndent(specs, "", "  ")
	tmp := m.file + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, m.file)
}

// put makes or replaces a site.
func (m *onPremSites) put(sp OnPremSiteSpec) (OnPremSiteStatus, error) {
	if err := sp.validate(); err != nil {
		return OnPremSiteStatus{}, err
	}
	m.mu.Lock()
	for _, o := range m.sites {
		if o.spec.Name == sp.Name {
			continue
		}
		for _, a := range sp.Interfaces {
			if hasString(o.spec.Interfaces, a) {
				m.mu.Unlock()
				return OnPremSiteStatus{}, fmt.Errorf("interface %s is site %s's", a, o.spec.Name)
			}
		}
		if overlaps(o.spec.Network, sp.Network) {
			m.mu.Unlock()
			return OnPremSiteStatus{}, fmt.Errorf("network %s overlaps site %s's %s", sp.Network, o.spec.Name, o.spec.Network)
		}
	}
	s := &onPremSite{spec: sp, status: provisioningSite(sp)}
	if old, ok := m.sites[sp.Name]; ok {
		s.status = old.status
		s.status.OnPremSiteSpec = sp
	}
	m.sites[sp.Name] = s
	err := m.saveLocked()
	st := s.status
	m.mu.Unlock()
	m.poke()
	return st, err
}

func overlaps(a, b string) bool {
	pa, err1 := netip.ParsePrefix(a)
	pb, err2 := netip.ParsePrefix(b)
	return err1 == nil && err2 == nil && pa.Overlaps(pb)
}

// remove deletes a site; the loop removes its containers.
func (m *onPremSites) remove(name string) bool {
	m.mu.Lock()
	_, ok := m.sites[name]
	delete(m.sites, name)
	_ = m.saveLocked()
	m.mu.Unlock()
	m.poke()
	return ok
}

func (m *onPremSites) list() []OnPremSiteStatus {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []OnPremSiteStatus
	for _, s := range m.sites {
		out = append(out, s.status)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

func (m *onPremSites) get(name string) (OnPremSiteStatus, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	s, ok := m.sites[name]
	if !ok {
		return OnPremSiteStatus{}, false
	}
	return s.status, true
}

func (m *onPremSites) poke() {
	select {
	case m.wake <- struct{}{}:
	default:
	}
}

// start runs the loop: every 3 seconds, or at once after a change.
func (m *onPremSites) start(ctx context.Context) {
	go func() {
		t := time.NewTicker(3 * time.Second)
		defer t.Stop()
		for {
			m.sync(ctx)
			select {
			case <-ctx.Done():
				return
			case <-t.C:
			case <-m.wake:
			}
		}
	}()
}

// docker runs docker on the host.
func (m *onPremSites) docker(ctx context.Context, args ...string) (string, error) {
	if onPremDocker != nil {
		return onPremDocker(ctx, args...)
	}
	return vmDocker(ctx, args...)
}

// onPremDocker runs the sites' docker commands: nil is the host's. Unit
// tests set a fake, so no site's loop reads this machine's Docker (#2397).
var onPremDocker func(ctx context.Context, args ...string) (string, error)

// sync makes each site's network, router and hosts, removes what no site
// wants, and reads each router's state.
func (m *onPremSites) sync(ctx context.Context) {
	m.mu.Lock()
	var specs []OnPremSiteSpec
	for _, s := range m.sites {
		specs = append(specs, s.spec)
	}
	m.mu.Unlock()
	m.sweep(ctx, specs)
	for _, sp := range specs {
		st := m.syncSite(ctx, sp)
		m.mu.Lock()
		if s, ok := m.sites[sp.Name]; ok && specHash(s.spec) == specHash(sp) {
			s.status = st
		}
		m.mu.Unlock()
	}
}

// sweep removes the routers of sites that are gone.
func (m *onPremSites) sweep(ctx context.Context, specs []OnPremSiteSpec) {
	want := map[string]bool{}
	for _, sp := range specs {
		want[m.containerName(sp.Name)] = true
	}
	filter := []string{"--filter", "label=" + dockergc.Label(m.instance()), "--filter", "label=" + onPremLabel}
	out, err := m.docker(ctx, append([]string{"ps", "-a", "--format", "{{.Names}}"}, filter...)...)
	if err != nil {
		return
	}
	for _, n := range strings.Fields(out) {
		if !want[n] {
			_, _ = m.docker(ctx, "rm", "-f", "-v", n)
		}
	}
}

// specHash is a site's configuration's hash: the router's container is
// made again when it changes.
func specHash(sp OnPremSiteSpec) string {
	raw, _ := json.Marshal(sp)
	h := sha256.Sum256(raw)
	return hex.EncodeToString(h[:])[:12]
}

// ensureImage builds the routers' and hosts' image: the VM image (Debian,
// with ip, nft, socat and perl) with GoBGP and cbvpnd from the GoBGP
// image. The image is shared by every instance on the machine (its tag is
// its content's), so the instance references it (dockergc.Use): another
// instance's stop keeps it while this one uses it (#2597). The cached name
// is checked each time, and an image gone from Docker (`cloudburrow gc`,
// or a CLI before #2597) is built again rather than failing a site with
// "Unable to find image".
func (m *onPremSites) ensureImage(ctx context.Context) (string, error) {
	m.mu.Lock()
	img := m.image
	m.mu.Unlock()
	if img != "" {
		if _, err := m.docker(ctx, "image", "inspect", "--format", "{{.Id}}", img); err == nil {
			return img, nil
		}
	}
	vms := m.svc.vms
	if vms == nil {
		return "", errors.New("Compute Engine's VMs are not served here")
	}
	base, ok := gatewayImage()
	if !ok {
		return "", errors.New("no Debian image for the site's router")
	}
	vmRef, err := vms.ensureImage(ctx, base)
	if err != nil {
		return "", err
	}
	bgpRef, err := ensureGoBGPImage(ctx, vms)
	if err != nil {
		return "", err
	}
	ref, err := onPremImage(ctx, m.docker, m.instance(), vmRef, bgpRef)
	if err != nil {
		return "", err
	}
	m.mu.Lock()
	m.image = ref
	m.mu.Unlock()
	return ref, nil
}

// onPremImage builds the routers' image from vmRef and bgpRef unless
// docker has it, and references it for instance.
func onPremImage(ctx context.Context, docker dockergc.Docker, instance, vmRef, bgpRef string) (string, error) {
	dockerfile := "FROM " + vmRef + "\nCOPY --from=" + bgpRef + " /usr/bin/gobgpd /usr/bin/gobgp /usr/bin/cbvpnd /usr/bin/\n"
	h := sha256.Sum256([]byte(dockerfile))
	ref := "cloudburrow-onprem:" + hex.EncodeToString(h[:])[:12]
	err := dockergc.Use(ctx, docker, instance, ref, func() error {
		dir, err := os.MkdirTemp("", "cloudburrow-onprem-")
		if err != nil {
			return err
		}
		defer os.RemoveAll(dir)
		if err := os.WriteFile(filepath.Join(dir, "Dockerfile"), []byte(dockerfile), 0o644); err != nil {
			return err
		}
		args := append([]string{"build", "--label", "cloudburrow.dev/owned=true"}, dockergc.LabelArgs(instance)...)
		if _, err := docker(ctx, append(args, "-t", ref, dir)...); err != nil {
			return fmt.Errorf("build the on-premises router image: %w", err)
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	return ref, nil
}

// clusterNetwork is the Docker network the instance's kind nodes are on.
func (m *onPremSites) clusterNetwork(ctx context.Context) (string, error) {
	out, err := m.docker(ctx, "inspect", "--format", "{{range $k, $v := .NetworkSettings.Networks}}{{$k}} {{end}}", m.svc.cfg.ClusterName()+"-control-plane")
	if err != nil {
		return "", err
	}
	nets := strings.Fields(out)
	if len(nets) == 0 {
		return "", errors.New("the cluster's node is on no Docker network")
	}
	return nets[0], nil
}

// syncSite makes site sp's parts and reads its router.
func (m *onPremSites) syncSite(ctx context.Context, sp OnPremSiteSpec) OnPremSiteStatus {
	st := provisioningSite(sp)
	st.Container = m.containerName(sp.Name)
	fail := func(err error) OnPremSiteStatus {
		st.State, st.Error = "ERROR", err.Error()
		return st
	}
	img, err := m.ensureImage(ctx)
	if err != nil {
		return fail(err)
	}
	kindNet, err := m.clusterNetwork(ctx)
	if err != nil {
		return fail(err)
	}
	labels := append(dockergc.LabelArgs(m.instance()), "--label", onPremLabel+"="+sp.Name)
	// The router, made again when its configuration changed.
	hash := specHash(sp)
	cur, err := m.docker(ctx, "inspect", "--format", "{{index .Config.Labels \""+onPremConfigLabel+"\"}} {{.State.Running}}", st.Container)
	if err == nil && !strings.HasPrefix(strings.TrimSpace(cur), hash+" ") {
		_, _ = m.docker(ctx, "rm", "-f", "-v", st.Container)
		err = errors.New("made again")
	}
	if err != nil {
		if err := m.makeRouter(ctx, sp, img, kindNet, hash, labels); err != nil {
			_, _ = m.docker(ctx, "rm", "-f", "-v", st.Container)
			return fail(err)
		}
	} else if strings.HasSuffix(strings.TrimSpace(cur), " false") {
		_, _ = m.docker(ctx, "start", st.Container)
	}
	addr, err := m.docker(ctx, "inspect", "--format", "{{(index .NetworkSettings.Networks \""+kindNet+"\").IPAddress}}", st.Container)
	if err != nil {
		return fail(err)
	}
	st.Address = strings.TrimSpace(addr)
	// The router's tunnels, sessions and routes.
	if err := m.readRouter(ctx, sp, &st); err != nil {
		pending := provisioningSite(sp)
		st.Tunnel, st.Attachment, st.HostState, st.Error = pending.Tunnel, pending.Attachment, pending.HostState, err.Error()
	}
	st.State = "RUNNING"
	return st
}

// siteUnderlayMTU is the MTU of the router's routes over the kind network,
// the most a Docker Engine bridge is sure to carry whatever its network's
// MTU (on CI's, frames over 1500 bytes were dropped silently, and a
// 1460-byte packet over a 1460 attachment never arrived: main run
// 47605371460). The tunnel endpoints' guests pin the router (ipsecpeer) with the
// same MTU (internal/service/compute/guest's vpc, UNDERLAY_MTU).
const siteUnderlayMTU = 1500

// tunnelDevice is the TUN device of the site's tunnel i.
func tunnelDevice(i int) string { return "vpn" + strconv.Itoa(i) }

// attachmentDevice is the TUN device of the site's VLAN attachment i.
func attachmentDevice(i int) string { return "ic" + strconv.Itoa(i) }

// siteLink is a tunnel or a VLAN attachment as the router's routes see it.
type siteLink struct {
	name, device, inside, bgpPeer string
	routes                        []string
	attachment                    bool
}

// links are the site's tunnels, then its attachments.
func (sp OnPremSiteSpec) links() []siteLink {
	var out []siteLink
	for i, t := range sp.Tunnels {
		out = append(out, siteLink{name: t.Name, device: tunnelDevice(i), inside: t.InsideIP, bgpPeer: t.BGPPeerIP, routes: t.Routes})
	}
	for i, a := range sp.Attachments {
		peer := ""
		if a.BGPPeerASN != 0 {
			peer = a.CloudRouterIP
		}
		out = append(out, siteLink{name: a.Name, device: attachmentDevice(i), inside: a.InsideIP, bgpPeer: peer, routes: a.Routes, attachment: true})
	}
	return out
}

// routerFiles are the router's configuration files, by name.
func routerFiles(sp OnPremSiteSpec) map[string]string {
	cfg := ipsec.Config{}
	for i, t := range sp.Tunnels {
		cfg.Tunnels = append(cfg.Tunnels, ipsec.TunnelConfig{Name: t.Name, LocalID: t.Interface, RemoteID: t.PeerIP, PSK: t.SharedSecret,
			Device: tunnelDevice(i), MTU: t.linkMTU(), IKE: sp.IKE, ESP: sp.ESP})
	}
	// VLAN attachments (#2383, round 3): the emulated cross-connect, keyed
	// by the attachment and the VLAN ID the administrator gives
	// (compute.AttachmentLinkKey); the attachment's endpoint initiates.
	for i, a := range sp.Attachments {
		local, _, _ := strings.Cut(a.InsideIP, "/")
		cfg.Tunnels = append(cfg.Tunnels, ipsec.TunnelConfig{Name: a.Name, LocalID: local, RemoteID: a.CloudRouterIP,
			PSK: compute.AttachmentLinkKey(a.Attachment, a.VLAN), Device: attachmentDevice(i), MTU: a.linkMTU()})
	}
	vpn, _ := json.MarshalIndent(cfg, "", "  ")
	var bgp strings.Builder
	q := strconv.Quote
	routerID := sp.Router
	if len(sp.Interfaces) > 0 {
		routerID = sp.Interfaces[0]
	}
	fmt.Fprintf(&bgp, "[global.config]\n  as = %d\n  router-id = %s\n", sp.ASN, q(routerID))
	for _, t := range sp.Tunnels {
		if t.BGPPeerIP == "" {
			continue
		}
		local, _, _ := strings.Cut(t.InsideIP, "/")
		// Cloud Router's timers: keepalive 20 s, hold 60 s.
		fmt.Fprintf(&bgp, "[[neighbors]]\n  [neighbors.config]\n    neighbor-address = %s\n    peer-as = %d\n", q(t.BGPPeerIP), t.BGPPeerASN)
		fmt.Fprintf(&bgp, "  [neighbors.timers.config]\n    keepalive-interval = 20\n    hold-time = 60\n    connect-retry = 5\n")
		fmt.Fprintf(&bgp, "  [neighbors.transport.config]\n    local-address = %s\n", q(local))
	}
	for _, a := range sp.Attachments {
		if a.BGPPeerASN == 0 {
			continue
		}
		local, _, _ := strings.Cut(a.InsideIP, "/")
		fmt.Fprintf(&bgp, "[[neighbors]]\n  [neighbors.config]\n    neighbor-address = %s\n    peer-as = %d\n", q(a.CloudRouterIP), a.BGPPeerASN)
		if a.LocalASN != 0 {
			fmt.Fprintf(&bgp, "    local-as = %d\n", a.LocalASN)
		}
		fmt.Fprintf(&bgp, "  [neighbors.timers.config]\n    keepalive-interval = 20\n    hold-time = 60\n    connect-retry = 5\n")
		fmt.Fprintf(&bgp, "  [neighbors.transport.config]\n    local-address = %s\n", q(local))
	}
	nft := "table inet onprem {\n  chain forward {\n    type filter hook forward priority filter; policy drop;\n" +
		"    oifname \"vpn*\" tcp flags syn / syn,rst tcp option maxseg size set rt mtu\n" +
		"    oifname \"ic*\" tcp flags syn / syn,rst tcp option maxseg size set rt mtu\n" +
		"    iifname \"lan0\" oifname \"lan0\" accept\n" +
		"    iifname \"vpn*\" ip daddr " + sp.Network + " accept\n" +
		"    iifname \"ic*\" ip daddr " + sp.Network + " accept\n" +
		"    ip saddr " + sp.Network + " oifname \"vpn*\" accept\n" +
		"    ip saddr " + sp.Network + " oifname \"ic*\" accept\n" +
		"    counter drop comment \"the site's router forwards between its network and its tunnels and attachments only\"\n  }\n}\n"
	// A tunnel over a VLAN attachment (HA VPN over Cloud Interconnect,
	// #2419) is answered from its VPN device address, the one its peer
	// reached: cbvpnd's sockets are unbound, and it sends each reply from
	// the datagram's destination (IP_PKTINFO, internal/ipsec), so several
	// tunnels to one gateway address keep their own source (#2451).
	run := `#!/bin/sh
# An on-premises site's VPN router (CloudBurrow #2383): cbvpnd answers the
# Cloud VPN tunnels; gobgpd speaks BGP over them and advertises the site.
mkdir -p /run/cbvpn /run/onprem
nft -f /etc/onprem/site.nft
# The tunnels' and attachments' ESP-in-UDP datagrams cross the kind
# network, which may carry 1500 bytes only and drop larger frames silently
# (a Docker Engine bridge does, whatever the network's MTU says): its
# routes take MTU 1500, so the kernel fragments a larger datagram here and
# the far end reassembles it, and a packet of an attachment's full MTU
# (1500 or 8896) crosses whole.
ip -4 route show dev eth0 | while read -r r; do
  ip route replace $r dev eth0 mtu ${UNDERLAY_MTU}
done
# The VPN device's addresses (the site's interfaces): reached over a VLAN
# attachment by HA VPN over Cloud Interconnect's tunnels (#2419); over the
# internet the tunnel endpoints reach the router at its own address.
while read -r ip; do
  [ -n "$ip" ] && ip addr add "$ip/32" dev lo
done < /etc/onprem/interfaces
# The site's network: lan0, and a network namespace per host on it.
ip link add lan0 type bridge
ip addr add "$(cat /etc/onprem/lan)" dev lan0
ip link set lan0 up
len=${LAN_LEN}
i=0
while read -r name ip; do
  [ -n "$name" ] || continue
  ip netns add "$name"
  ip link add "h$i" mtu 9000 type veth peer name eth0 mtu 9000 netns "$name"
  ip link set "h$i" master lan0 up
  ip -n "$name" link set lo up
  ip -n "$name" addr add "$ip/$len" dev eth0
  ip -n "$name" link set eth0 up
  ip -n "$name" route add default via "${ROUTER}"
  ip netns exec "$name" unshare -u sh -c "hostname '$name'; exec sh /etc/onprem/host-$name.sh" > "/run/onprem/host-$name.log" 2>&1 &
  i=$((i + 1))
done < /etc/onprem/hosts
cbvpnd -config /etc/onprem/cbvpn.json -state /run/cbvpn/state.json &
gobgpd -f /etc/onprem/gobgpd.toml -t toml --api-hosts 127.0.0.1:50051 &
until gobgp global >/dev/null 2>&1; do sleep 1; done
while read -r p; do
  [ -n "$p" ] && gobgp global rib add -a ipv4 "$p"
done < /etc/onprem/advertise
wait
`
	pfx := netip.MustParsePrefix(sp.Network)
	run = strings.NewReplacer("${LAN_LEN}", strconv.Itoa(pfx.Bits()), "${ROUTER}", sp.Router,
		"${UNDERLAY_MTU}", strconv.Itoa(siteUnderlayMTU)).Replace(run)
	files := map[string]string{"cbvpn.json": string(vpn), "gobgpd.toml": bgp.String(), "site.nft": nft, "run.sh": run,
		"advertise": strings.Join(sp.Advertise, "\n") + "\n", "interfaces": strings.Join(sp.Interfaces, "\n") + "\n", "lan": sp.Router + "/" + strconv.Itoa(pfx.Bits()) + "\n"}
	var hosts strings.Builder
	for _, h := range sp.Hosts {
		fmt.Fprintf(&hosts, "%s %s\n", h.Name, h.IP)
		// The host's command, then it stays up: its namespace is kept by
		// this process.
		files["host-"+h.Name+".sh"] = orTrue(h.Command) + "\nexec sleep infinity\n"
	}
	files["hosts"] = hosts.String()
	return files
}

// makeRouter creates the router's container on the kind network, copies
// its configuration in, connects it to the site's network and starts it.
func (m *onPremSites) makeRouter(ctx context.Context, sp OnPremSiteSpec, img, kindNet, hash string, labels []string) error {
	name := m.containerName(sp.Name)
	args := append([]string{"create", "--name", name, "--hostname", sp.Name + "-router", "--network", kindNet,
		"--privileged", "--label", onPremConfigLabel + "=" + hash,
		// A container's /proc/sys is read-only: its sysctls are set here.
		"--sysctl", "net.ipv4.ip_forward=1", "--sysctl", "net.ipv4.conf.all.rp_filter=0", "--sysctl", "net.ipv4.conf.default.rp_filter=0",
		"--entrypoint", "/bin/sh"}, labels...)
	if _, err := m.docker(ctx, append(args, img, "/etc/onprem/run.sh")...); err != nil {
		return fmt.Errorf("make the site's router: %w", err)
	}
	dir, err := os.MkdirTemp("", "cloudburrow-onprem-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	cfg := filepath.Join(dir, "onprem")
	if err := os.Mkdir(cfg, 0o755); err != nil {
		return err
	}
	for n, body := range routerFiles(sp) {
		if err := os.WriteFile(filepath.Join(cfg, n), []byte(body), 0o644); err != nil {
			return err
		}
	}
	if _, err := m.docker(ctx, "cp", cfg, name+":/etc/"); err != nil {
		return fmt.Errorf("configure the site's router: %w", err)
	}
	if _, err := m.docker(ctx, "start", name); err != nil {
		return fmt.Errorf("start the site's router: %w", err)
	}
	return nil
}

// wantedRoutes are prefixes as readRouter's sweep matches them against
// "ip route show": each, and a /32's bare address too (#2451).
func wantedRoutes(prefixes []string) []string {
	want := append([]string(nil), prefixes...)
	for _, p := range prefixes {
		if a, ok := strings.CutSuffix(p, "/32"); ok {
			want = append(want, a)
		}
	}
	return want
}

// readRouter reads the router's tunnels (cbvpnd's state) and sessions
// (gobgp), and puts in its kernel a route per prefix its sessions learned
// over ESTABLISHED tunnels (each through all the tunnels that learned it)
// and per static route of an ESTABLISHED tunnel, with the tunnels' inside
// addresses on their devices.
func (m *onPremSites) readRouter(ctx context.Context, sp OnPremSiteSpec, st *OnPremSiteStatus) error {
	st.Tunnel, st.Attachment, st.HostState = nil, nil, nil
	name := m.containerName(sp.Name)
	raw, err := m.docker(ctx, "exec", name, "cat", "/run/cbvpn/state.json")
	var vs ipsec.State
	if err == nil {
		_ = json.Unmarshal([]byte(raw), &vs)
	}
	nsOut, _ := m.docker(ctx, "exec", name, "ip", "netns", "list")
	for _, h := range sp.Hosts {
		hs := OnPremHostStatus{Name: h.Name, IP: h.IP, Container: name, Netns: h.Name, State: "PROVISIONING"}
		for _, l := range strings.Split(nsOut, "\n") {
			if f := strings.Fields(l); len(f) > 0 && f[0] == h.Name {
				hs.State = "RUNNING"
			}
		}
		st.HostState = append(st.HostState, hs)
	}
	sessions := map[string]compute.BGPNeighbor{}
	if nj, err := m.docker(ctx, "exec", name, "gobgp", "neighbor", "-j"); err == nil {
		for _, n := range parseNeighbors(nj) {
			if n.State == 6 {
				if adj, err := m.docker(ctx, "exec", name, "gobgp", "neighbor", n.Address, "adj-in", "-a", "ipv4", "-j"); err == nil {
					n.Learned = parseRoutes(adj)
				}
			}
			sessions[n.Address] = n
		}
	}
	via := map[string][]string{}
	var script strings.Builder
	for _, t := range sp.links() {
		ts := OnPremTunnelStatus{Name: t.name, Device: t.device, TunnelState: vs.Tunnels[t.name]}
		if ts.Status == "" {
			ts.Status = "FIRST_HANDSHAKE"
		}
		if t.inside != "" {
			fmt.Fprintf(&script, "ip link show %[1]s >/dev/null 2>&1 && ip addr replace %[2]s dev %[1]s && ip link set %[1]s up\n", ts.Device, t.inside)
		}
		if t.bgpPeer != "" {
			n, ok := sessions[t.bgpPeer]
			ts.BGP = "IDLE"
			if ok {
				ts.BGP = bgpStateName(n.State)
			}
			for _, r := range n.Learned {
				ts.Learned = append(ts.Learned, r.Prefix)
			}
		}
		if ts.Status == "ESTABLISHED" {
			for _, p := range append(append([]string(nil), ts.Learned...), t.routes...) {
				if !hasString(via[p], ts.Device) {
					via[p] = append(via[p], ts.Device)
				}
			}
		}
		if t.attachment {
			st.Attachment = append(st.Attachment, ts)
		} else {
			st.Tunnel = append(st.Tunnel, ts)
		}
	}
	var prefixes []string
	for p := range via {
		prefixes = append(prefixes, p)
	}
	sort.Strings(prefixes)
	for _, p := range prefixes {
		devs := via[p]
		line := p + " dev " + devs[0]
		if len(devs) > 1 {
			line = p
			for _, d := range devs {
				line += " nexthop dev " + d
			}
		}
		st.Routes = append(st.Routes, line)
		fmt.Fprintf(&script, "ip route replace %s\n", line)
	}
	// Stale routes through the tunnels go. "ip route show" prints a /32
	// as its bare address (an HA VPN over Cloud Interconnect gateway's
	// external address, #2451), so both forms are wanted.
	fmt.Fprintf(&script, "printf '%%s\\n' %s > /run/onprem/want\n", shellWords(wantedRoutes(prefixes)))
	script.WriteString(`for d in $(ip -o link show | sed -n 's/^[0-9]*: \(vpn[0-9]*\)[:@].*/\1/p;s/^[0-9]*: \(ic[0-9]*\)[:@].*/\1/p'); do
  ip -4 route show dev "$d" | while read -r cidr rest; do
    case "$rest" in *"proto kernel"*) continue ;; esac
    grep -qx "$cidr" /run/onprem/want || ip route del "$cidr" dev "$d"
  done
done
ip -4 route show | sed -n 's/^\([0-9.\/]*\) proto [a-z]* .*nexthop.*/\1/p;s/^\([0-9.\/]*\) *$/\1/p' | while read -r cidr; do
  grep -qx "$cidr" /run/onprem/want || ip route del "$cidr" 2>/dev/null
done
`)
	cmd := hostdocker.CommandContext(ctx, "docker", "exec", "-i", name, "sh", "-s")
	cmd.Stdin = strings.NewReader(script.String())
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("the router's routes: %w: %s", err, vmTail(string(out), 3))
	}
	return nil
}

// shellWords quotes each word for sh.
func shellWords(l []string) string {
	if len(l) == 0 {
		return "''"
	}
	var out []string
	for _, w := range l {
		out = append(out, "'"+strings.ReplaceAll(w, "'", `'\''`)+"'")
	}
	return strings.Join(out, " ")
}

// bgpStateName is a BGP FSM state's name (RFC 4271's, as gobgp numbers
// them).
func bgpStateName(n int) string {
	names := map[int]string{1: "IDLE", 2: "CONNECT", 3: "ACTIVE", 4: "OPENSENT", 5: "OPENCONFIRM", 6: "ESTABLISHED"}
	if s, ok := names[n]; ok {
		return s
	}
	return "IDLE"
}

// onPremRoutes serves /admin/onprem/sites on the control port, behind the
// admin token.
func onPremRoutes(mux *http.ServeMux, auth func(http.HandlerFunc) http.HandlerFunc, svc *computeService) {
	sites := func(w http.ResponseWriter) *onPremSites {
		if svc.onprem == nil {
			writeOnPremJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "Compute Engine is not running"})
			return nil
		}
		return svc.onprem
	}
	mux.HandleFunc("GET /admin/onprem/sites", auth(func(w http.ResponseWriter, _ *http.Request) {
		if m := sites(w); m != nil {
			writeOnPremJSON(w, http.StatusOK, map[string]any{"sites": m.list()})
		}
	}))
	mux.HandleFunc("GET /admin/onprem/sites/{name}", auth(func(w http.ResponseWriter, r *http.Request) {
		if m := sites(w); m != nil {
			if st, ok := m.get(r.PathValue("name")); ok {
				writeOnPremJSON(w, http.StatusOK, st)
			} else {
				writeOnPremJSON(w, http.StatusNotFound, map[string]string{"error": "no site " + r.PathValue("name")})
			}
		}
	}))
	mux.HandleFunc("PUT /admin/onprem/sites/{name}", auth(func(w http.ResponseWriter, r *http.Request) {
		m := sites(w)
		if m == nil {
			return
		}
		var sp OnPremSiteSpec
		raw, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
		if err == nil {
			err = json.Unmarshal(raw, &sp)
		}
		if err != nil {
			writeOnPremJSON(w, http.StatusBadRequest, map[string]string{"error": "the body is not a site: " + err.Error()})
			return
		}
		if sp.Name == "" {
			sp.Name = r.PathValue("name")
		}
		if sp.Name != r.PathValue("name") {
			writeOnPremJSON(w, http.StatusBadRequest, map[string]string{"error": "the body's name is not the path's"})
			return
		}
		st, err := m.put(sp)
		if err != nil {
			writeOnPremJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		writeOnPremJSON(w, http.StatusOK, st)
	}))
	mux.HandleFunc("DELETE /admin/onprem/sites/{name}", auth(func(w http.ResponseWriter, r *http.Request) {
		if m := sites(w); m != nil {
			if m.remove(r.PathValue("name")) {
				writeOnPremJSON(w, http.StatusOK, map[string]string{"deleted": r.PathValue("name")})
			} else {
				writeOnPremJSON(w, http.StatusNotFound, map[string]string{"error": "no site " + r.PathValue("name")})
			}
		}
	}))
}

func writeOnPremJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func orTrue(cmd string) string {
	if strings.TrimSpace(cmd) == "" {
		return "true"
	}
	return cmd
}

// provisioningSite is sp's status before its router answers: every tunnel
// and host PROVISIONING.
func provisioningSite(sp OnPremSiteSpec) OnPremSiteStatus {
	st := OnPremSiteStatus{OnPremSiteSpec: sp, State: "PROVISIONING"}
	for i, t := range sp.Tunnels {
		st.Tunnel = append(st.Tunnel, OnPremTunnelStatus{Name: t.Name, Device: tunnelDevice(i), TunnelState: ipsec.TunnelState{Status: "PROVISIONING"}})
	}
	for i, a := range sp.Attachments {
		st.Attachment = append(st.Attachment, OnPremTunnelStatus{Name: a.Name, Device: attachmentDevice(i), TunnelState: ipsec.TunnelState{Status: "PROVISIONING"}})
	}
	for _, h := range sp.Hosts {
		st.HostState = append(st.HostState, OnPremHostStatus{Name: h.Name, IP: h.IP, Netns: h.Name, State: "PROVISIONING"})
	}
	return st
}
