// Package ipsec is the IPsec daemon behind Cloud VPN tunnels (#2383): a
// small IKEv2 (RFC 7296) implementation with pre-shared-key
// authentication and ESP (RFC 4303) in tunnel mode, always UDP
// encapsulated on the NAT-T port (RFC 3948), moving whole IPv4 packets
// between a Linux TUN device and the peer. Both ends of every emulated
// tunnel run this same code: the Cloud VPN gateway side in a pod of the
// instance's cluster and the "on-premises" router in a Docker container,
// so what travels between them is real, encrypted IPsec.
//
// The package uses the standard library only: its sources are embedded
// (see Sources) and compiled inside a Docker build that has no module
// downloads.
package ipsec

import (
	"fmt"
	"net"
	"net/netip"
	"strings"
	"time"
)

// Config is the daemon's configuration file (JSON).
type Config struct {
	IKEPort  int            `json:"ikePort,omitempty"`  // default 500
	NATTPort int            `json:"nattPort,omitempty"` // default 4500
	Tunnels  []TunnelConfig `json:"tunnels"`
}

// TunnelConfig is one tunnel: one IKE peer and the CHILD SA carrying the
// traffic of one TUN device.
type TunnelConfig struct {
	Name      string `json:"name"`
	Initiator bool   `json:"initiator"`        // true: this end starts IKE_SA_INIT; false: responder only
	LocalID   string `json:"localId"`          // IPv4 dotted quad, sent as ID_IPV4_ADDR (IDi or IDr)
	RemoteID  string `json:"remoteId"`         // the peer's expected ID_IPV4_ADDR
	Remote    string `json:"remote,omitempty"` // initiator: peer address, "ip" (port IKEPort) or "ip:port"; empty = wait
	PSK       string `json:"psk"`
	Device    string `json:"device"`        // TUN interface name, e.g. "vpn0"
	MTU       int    `json:"mtu,omitempty"` // default 1400
	// IKE and ESP are the proposals, strongSwan-like strings such as
	// "aes256gcm16-prfsha256-ecp256" and "aes256gcm16" (see parseIKE and
	// parseESP).
	IKE []string `json:"ike,omitempty"`
	ESP []string `json:"esp,omitempty"`
	// LocalTS and RemoteTS are the traffic selectors as IPv4 CIDRs; the
	// default is ["0.0.0.0/0"] for both.
	LocalTS              []string `json:"localTs,omitempty"`
	RemoteTS             []string `json:"remoteTs,omitempty"`
	IKELifetimeSeconds   int      `json:"ikeLifetime,omitempty"`   // default 36000
	ChildLifetimeSeconds int      `json:"childLifetime,omitempty"` // default 10800
}

// State is what the daemon reports (written as JSON to the state file).
type State struct {
	Tunnels map[string]TunnelState `json:"tunnels"`
}

// TunnelState is one tunnel's status. Status takes the values of a Google
// Cloud VPN tunnel's detailed status that this end can observe.
type TunnelState struct {
	Status     string    `json:"status"`           // FIRST_HANDSHAKE, ESTABLISHED, AUTHORIZATION_ERROR or NEGOTIATION_FAILURE
	Detail     string    `json:"detail,omitempty"` // short human text, e.g. the notify received
	Remote     string    `json:"remote,omitempty"` // peer ip:port currently used (after NAT)
	Since      time.Time `json:"since,omitempty"`  // when Status last changed
	IKE        string    `json:"ike,omitempty"`    // chosen IKE proposal string
	ESP        string    `json:"esp,omitempty"`    // chosen ESP proposal string
	InPackets  uint64    `json:"inPackets"`
	OutPackets uint64    `json:"outPackets"`
	InBytes    uint64    `json:"inBytes"`
	OutBytes   uint64    `json:"outBytes"`
}

// The tunnel statuses.
const (
	StatusFirstHandshake     = "FIRST_HANDSHAKE"
	StatusEstablished        = "ESTABLISHED"
	StatusAuthorizationError = "AUTHORIZATION_ERROR"
	StatusNegotiationFailure = "NEGOTIATION_FAILURE"
)

// The defaults of Config and TunnelConfig.
const (
	DefaultIKEPort       = 500
	DefaultNATTPort      = 4500
	DefaultMTU           = 1400
	DefaultIKELifetime   = 36000
	DefaultChildLifetime = 10800
)

// DefaultIKE and DefaultESP are the proposals a tunnel offers and accepts
// when its config names none.
var (
	DefaultIKE = []string{"aes256gcm16-prfsha256-ecp256", "aes256gcm16-prfsha256-modp2048", "aes256-sha256-modp2048"}
	DefaultESP = []string{"aes256gcm16", "aes256-sha256"}
)

// normalize fills a tunnel config's defaults, so two configs that differ
// only by spelling a default compare equal in Apply.
func (c TunnelConfig) normalize() TunnelConfig {
	if c.MTU <= 0 {
		c.MTU = DefaultMTU
	}
	if len(c.IKE) == 0 {
		c.IKE = DefaultIKE
	}
	if len(c.ESP) == 0 {
		c.ESP = DefaultESP
	}
	if len(c.LocalTS) == 0 {
		c.LocalTS = []string{"0.0.0.0/0"}
	}
	if len(c.RemoteTS) == 0 {
		c.RemoteTS = []string{"0.0.0.0/0"}
	}
	if c.IKELifetimeSeconds <= 0 {
		c.IKELifetimeSeconds = DefaultIKELifetime
	}
	if c.ChildLifetimeSeconds <= 0 {
		c.ChildLifetimeSeconds = DefaultChildLifetime
	}
	return c
}

// Transform IDs (RFC 7296 §3.3.2, IANA "IKEv2 Parameters").
const (
	encrAESCBC   = 12
	encrAESGCM16 = 20 // RFC 4106 / RFC 5282

	prfHMACSHA256 = 5 // RFC 4868
	prfHMACSHA384 = 6

	integNone          = 0
	integHMACSHA256128 = 12 // RFC 4868

	dhMODP2048 = 14 // RFC 3526
	dhECP256   = 19 // RFC 5903
	dhECP384   = 20
	dhX25519   = 31 // RFC 8031

	esnNone = 0
)

// ikeProposal is one IKE SA proposal: a single transform of each type.
type ikeProposal struct {
	name   string
	encr   uint16
	keyLen int // bytes
	prf    uint16
	integ  uint16
	dh     uint16
}

// espProposal is one CHILD SA (ESP) proposal.
type espProposal struct {
	name   string
	encr   uint16
	keyLen int // bytes
	integ  uint16
}

// same reports whether two proposals pick the same transforms, ignoring
// how they were spelled.
func (p ikeProposal) same(q ikeProposal) bool {
	p.name, q.name = "", ""
	return p == q
}

func (p espProposal) same(q espProposal) bool {
	p.name, q.name = "", ""
	return p == q
}

// parseEncr reads an encryption token: aes128, aes256 (AES-CBC) or
// aes128gcm16, aes256gcm16 (AES-GCM with a 16-octet ICV).
func parseEncr(tok string) (id uint16, keyLen int, ok bool) {
	switch tok {
	case "aes128":
		return encrAESCBC, 16, true
	case "aes256":
		return encrAESCBC, 32, true
	case "aes128gcm16":
		return encrAESGCM16, 16, true
	case "aes256gcm16":
		return encrAESGCM16, 32, true
	}
	return 0, 0, false
}

// parseIKE reads an IKE proposal string "<encr>-<prf or integ>-<dh>". For
// an AEAD cipher the middle token names the PRF (prfsha256, prfsha384);
// for AES-CBC it is "sha256": HMAC-SHA2-256-128 integrity and the
// HMAC-SHA2-256 PRF, as strongSwan reads it.
func parseIKE(s string) (ikeProposal, error) {
	parts := strings.Split(strings.ToLower(strings.TrimSpace(s)), "-")
	if len(parts) != 3 {
		return ikeProposal{}, fmt.Errorf("IKE proposal %q: want <encr>-<prf>-<dh>", s)
	}
	p := ikeProposal{name: strings.Join(parts, "-")}
	var ok bool
	if p.encr, p.keyLen, ok = parseEncr(parts[0]); !ok {
		return ikeProposal{}, fmt.Errorf("IKE proposal %q: unknown cipher %q", s, parts[0])
	}
	switch {
	case p.encr == encrAESGCM16 && parts[1] == "prfsha256":
		p.prf = prfHMACSHA256
	case p.encr == encrAESGCM16 && parts[1] == "prfsha384":
		p.prf = prfHMACSHA384
	case p.encr == encrAESCBC && parts[1] == "sha256":
		p.prf, p.integ = prfHMACSHA256, integHMACSHA256128
	default:
		return ikeProposal{}, fmt.Errorf("IKE proposal %q: unsupported %q for %s", s, parts[1], parts[0])
	}
	switch parts[2] {
	case "modp2048":
		p.dh = dhMODP2048
	case "ecp256":
		p.dh = dhECP256
	case "ecp384":
		p.dh = dhECP384
	case "x25519", "curve25519":
		p.dh = dhX25519
	default:
		return ikeProposal{}, fmt.Errorf("IKE proposal %q: unknown DH group %q", s, parts[2])
	}
	return p, nil
}

// parseESP reads an ESP proposal string "<encr>" (AEAD) or
// "<encr>-<integ>" (AES-CBC with HMAC-SHA2-256-128).
func parseESP(s string) (espProposal, error) {
	parts := strings.Split(strings.ToLower(strings.TrimSpace(s)), "-")
	p := espProposal{name: strings.Join(parts, "-")}
	var ok bool
	if p.encr, p.keyLen, ok = parseEncr(parts[0]); !ok {
		return espProposal{}, fmt.Errorf("ESP proposal %q: unknown cipher %q", s, parts[0])
	}
	switch {
	case p.encr == encrAESGCM16 && len(parts) == 1:
	case p.encr == encrAESCBC && len(parts) == 2 && parts[1] == "sha256":
		p.integ = integHMACSHA256128
	default:
		return espProposal{}, fmt.Errorf("ESP proposal %q: unsupported", s)
	}
	return p, nil
}

// tsRange is one traffic selector: an inclusive IPv4 address range, all
// protocols and ports (RFC 7296 §3.13.1, TS_IPV4_ADDR_RANGE).
type tsRange struct{ start, end uint32 }

func (r tsRange) String() string {
	var a, b [4]byte
	putU32(a[:], r.start)
	putU32(b[:], r.end)
	return netip.AddrFrom4(a).String() + "-" + netip.AddrFrom4(b).String()
}

// parseTS reads IPv4 CIDRs into ranges.
func parseTS(cidrs []string) ([]tsRange, error) {
	var out []tsRange
	for _, c := range cidrs {
		p, err := netip.ParsePrefix(strings.TrimSpace(c))
		if err != nil || !p.Addr().Is4() {
			return nil, fmt.Errorf("traffic selector %q: not an IPv4 CIDR", c)
		}
		p = p.Masked()
		a := p.Addr().As4()
		start := u32(a[:])
		end := start | uint32(uint64(1)<<(32-p.Bits())-1)
		out = append(out, tsRange{start, end})
	}
	return normTS(out), nil
}

// normTS sorts and deduplicates ranges, so that two selector lists can be
// compared as sets.
func normTS(in []tsRange) []tsRange {
	out := append([]tsRange(nil), in...)
	for i := 1; i < len(out); i++ {
		for j := i; j > 0 && (out[j].start < out[j-1].start || out[j].start == out[j-1].start && out[j].end < out[j-1].end); j-- {
			out[j], out[j-1] = out[j-1], out[j]
		}
	}
	w := 0
	for i, r := range out {
		if i > 0 && r == out[w-1] {
			continue
		}
		out[w] = r
		w++
	}
	return out[:w]
}

func sameTS(a, b []tsRange) bool {
	a, b = normTS(a), normTS(b)
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// parseIPv4 reads a dotted quad.
func parseIPv4(s string) ([4]byte, bool) {
	a, err := netip.ParseAddr(strings.TrimSpace(s))
	if err != nil || !a.Is4() {
		return [4]byte{}, false
	}
	return a.As4(), true
}

// tunnelSettings is a tunnel config checked and parsed.
type tunnelSettings struct {
	ike      []ikeProposal
	esp      []espProposal
	localTS  []tsRange
	remoteTS []tsRange
	localID  [4]byte
	remoteID [4]byte
	idsOK    bool         // both IDs parsed
	remote   *net.UDPAddr // initiator's IKE destination, nil when Remote is empty
	ikeLife  int
	childLif int
	// problem, when set, is why the tunnel cannot negotiate at all.
	problem string
	// skipped are the config strings that were ignored.
	skipped []string
}

// parseSettings checks a normalized tunnel config. ikePort is the port an
// address without one uses.
func parseSettings(c TunnelConfig, ikePort int) tunnelSettings {
	var s tunnelSettings
	for _, p := range c.IKE {
		q, err := parseIKE(p)
		if err != nil {
			s.skipped = append(s.skipped, err.Error())
			continue
		}
		s.ike = append(s.ike, q)
	}
	for _, p := range c.ESP {
		q, err := parseESP(p)
		if err != nil {
			s.skipped = append(s.skipped, err.Error())
			continue
		}
		s.esp = append(s.esp, q)
	}
	s.ikeLife, s.childLif = c.IKELifetimeSeconds, c.ChildLifetimeSeconds
	var ok bool
	var err error
	switch {
	case len(s.ike) == 0:
		s.problem = "no valid IKE proposal in the tunnel config"
	case len(s.esp) == 0:
		s.problem = "no valid ESP proposal in the tunnel config"
	}
	if s.localTS, err = parseTS(c.LocalTS); err != nil && s.problem == "" {
		s.problem = "local " + err.Error()
	}
	if s.remoteTS, err = parseTS(c.RemoteTS); err != nil && s.problem == "" {
		s.problem = "remote " + err.Error()
	}
	if s.localID, ok = parseIPv4(c.LocalID); !ok && s.problem == "" {
		s.problem = fmt.Sprintf("localId %q is not an IPv4 address", c.LocalID)
	}
	if s.remoteID, ok = parseIPv4(c.RemoteID); !ok && s.problem == "" {
		s.problem = fmt.Sprintf("remoteId %q is not an IPv4 address", c.RemoteID)
	}
	_, lok := parseIPv4(c.LocalID)
	_, rok := parseIPv4(c.RemoteID)
	s.idsOK = lok && rok
	if c.Remote != "" {
		host, port := c.Remote, ikePort
		if h, p, err := net.SplitHostPort(c.Remote); err == nil {
			host = h
			if _, err := fmt.Sscanf(p, "%d", &port); err != nil || port <= 0 || port > 65535 {
				port = -1
			}
		}
		ip, ok := parseIPv4(host)
		if !ok || port < 0 {
			if s.problem == "" {
				s.problem = fmt.Sprintf("remote %q is not an IPv4 address or ip:port", c.Remote)
			}
		} else {
			s.remote = &net.UDPAddr{IP: net.IP(ip[:]).To4(), Port: port}
		}
	}
	return s
}
