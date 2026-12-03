package managedkafka

// Public clusters and the brokers' disk (#2358 round 4), as Google
// documents them. Neither is in any published google.cloud.managedkafka.v1
// proto (googleapis master, last changed 2025-07-07, and
// cloud.google.com/go/managedkafka v1.3.1, the newest, read 2026-12-02):
// the v1 REST discovery document has them (gcloud 593.0.0's generated v1
// client, read 2026-12-02), so the JSON API serves them through the
// overlay (overlay.go). A gRPC client has no field numbers for them.
//
// Public clusters (networking-kafka and create-cluster, read 2026-12-02):
// gcp_config.access_config.public_cluster_config.allowed_source_ip_ranges,
// IPv4 CIDR ranges, each /16 to /32, publicly routable, not overlapping,
// at most 500, and at least one when the config is set; gcloud's
// --public-cluster and --allowed-source-ip-ranges, and --no-public-cluster,
// which clears it. public_cluster_details lists the cluster's external
// addresses. Here the front is the cluster's endpoint for every client, so
// its address is the external address too, and the front applies the
// ranges: a connection from a publicly routable address (an instance
// started with --bind-address and --allow-remote) is admitted only to a
// public cluster whose ranges hold it. A connection from the machine or
// from a private address (the instance's cluster, the developer's
// network) is the private path, as a VPC's clients reach Google's private
// endpoints whatever the setting. As on Google, a change applies to new
// connections only.
//
// The brokers' disk (brokers/configure-disk-size, read 2026-12-02):
// broker_capacity_config.disk_size_gib, at least 100 GiB for each vCPU of
// a broker and at most 32768 GiB, never lowered below the effective size,
// and never unset once set; without it, at least 100 GiB per vCPU of a
// broker, never lowered when the vCPUs are. effective_capacity_config
// (the FULL view) has the broker count and each broker's disk. The size is
// recorded and checked; a broker's volume is the machine's disk, whatever
// the size (docs/managedkafka.md).

import (
	"fmt"
	"net"
	"net/netip"
	"strings"

	mkpb "cloud.google.com/go/managedkafka/apiv1/managedkafkapb"
	"google.golang.org/protobuf/reflect/protoreflect"

	"github.com/cloudburrow/cloudburrow/internal/apierror"
)

// Google's limits.
const (
	maxPublicRanges  = 500
	minPublicPrefix  = 16
	gibPerBrokerVCPU = 100
	// MaxBrokerDiskGiB is the largest disk a broker takes.
	MaxBrokerDiskGiB = 32768
)

// publicRanges is an access config's public_cluster_config: its allowed
// source ranges, and whether it is set.
func publicRanges(ac *mkpb.AccessConfig) ([]string, bool) {
	v, ok := overlay.Get(ac, fieldPublicCluster)
	if !ok || !v.Message().IsValid() {
		return nil, false
	}
	m := v.Message()
	l := m.Get(m.Descriptor().Fields().ByName("allowed_source_ip_ranges")).List()
	out := make([]string, 0, l.Len())
	for i := 0; i < l.Len(); i++ {
		out = append(out, l.Get(i).String())
	}
	return out, true
}

// checkPublicRanges applies Google's rules to allowed source ranges.
// UNVERIFIED wording: Google publishes the rules, not its errors (docs
// re-read 2026-12-02: https://docs.cloud.google.com/managed-service-for-apache-kafka/docs/create-cluster).
func checkPublicRanges(ranges []string) error {
	if len(ranges) == 0 {
		return apierror.InvalidArgument("gcp_config.access_config.public_cluster_config.allowed_source_ip_ranges is required when public_cluster_config is specified")
	}
	if len(ranges) > maxPublicRanges {
		return apierror.InvalidArgument("gcp_config.access_config.public_cluster_config.allowed_source_ip_ranges takes at most %d ranges, not %d", maxPublicRanges, len(ranges))
	}
	var seen []netip.Prefix
	for _, r := range ranges {
		p, err := netip.ParsePrefix(strings.TrimSpace(r))
		if err != nil || !p.Addr().Is4() {
			return apierror.InvalidArgument("allowed source IP range %q must be an IPv4 range in CIDR notation: IPv6 is not supported", r)
		}
		if p.Bits() < minPublicPrefix {
			return apierror.InvalidArgument("allowed source IP range %q is larger than a /%d: each range must be between /%d and /32", r, minPublicPrefix, minPublicPrefix)
		}
		if p.Masked() != p {
			return apierror.InvalidArgument("allowed source IP range %q has host bits set; did you mean %s?", r, p.Masked())
		}
		if !publiclyRoutable(p.Addr()) {
			return apierror.InvalidArgument("allowed source IP range %q is not publicly routable", r)
		}
		for _, q := range seen {
			if q.Overlaps(p) {
				return apierror.InvalidArgument("allowed source IP ranges %s and %s overlap", q, p)
			}
		}
		seen = append(seen, p)
	}
	return nil
}

// privateNets are the IPv4 ranges that are not publicly routable beside
// netip's own tests: shared address space (RFC 6598), IETF protocol
// assignments, the documentation ranges (RFC 5737), benchmarking (RFC
// 2544) and the reserved 240.0.0.0/4. Two of RFC 5737's are not in it:
// gcloud's own example, 203.0.113.0/24,198.51.100.0/24, takes them.
var privateNets = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"), netip.MustParsePrefix("100.64.0.0/10"), netip.MustParsePrefix("192.0.0.0/24"),
	netip.MustParsePrefix("192.0.2.0/24"), netip.MustParsePrefix("198.18.0.0/15"), netip.MustParsePrefix("240.0.0.0/4"),
}

// publiclyRoutable is whether a is a publicly routable IPv4 address.
// UNVERIFIED: Google does not say which ranges it counts as publicly
// routable; gcloud's own example ranges are the documentation ranges
// (203.0.113.0/24, 198.51.100.0/24), which this rule therefore accepts
// (docs re-read 2026-12-02: https://docs.cloud.google.com/managed-service-for-apache-kafka/docs/create-cluster).
func publiclyRoutable(a netip.Addr) bool {
	if !a.Is4() || a.IsLoopback() || a.IsPrivate() || a.IsLinkLocalUnicast() || a.IsMulticast() || a.IsUnspecified() {
		return false
	}
	for _, p := range privateNets {
		if p.Contains(a) {
			return false
		}
	}
	return true
}

// brokerDisk is a cluster's broker_capacity_config.disk_size_gib (or its
// deprecated disk_size_gb), and whether the config names a size.
func brokerDisk(c *mkpb.Cluster) (int64, bool) {
	v, ok := overlay.Get(c, fieldBrokerCapacity)
	if !ok || !v.Message().IsValid() {
		return 0, false
	}
	m := v.Message()
	fs := m.Descriptor().Fields()
	if g := m.Get(fs.ByName("disk_size_gib")).Int(); g != 0 {
		return g, true
	}
	if g := m.Get(fs.ByName("disk_size_gb")).Int(); g != 0 {
		return g, true
	}
	return 0, false
}

// defaultDiskGiB is the disk Google gives a broker of spec without a
// custom size: 100 GiB for each of its vCPUs.
func defaultDiskGiB(spec Spec) int64 {
	return (spec.VCPUMillis*gibPerBrokerVCPU + 999) / 1000
}

// checkDisk applies Google's rules to a custom size for spec's brokers,
// whose disk is now current GiB (0 for a new cluster).
// UNVERIFIED wording: Google publishes the rules, not its errors (docs
// re-read 2026-12-02: https://docs.cloud.google.com/managed-service-for-apache-kafka/docs/brokers/configure-disk-size).
func checkDisk(gib int64, spec Spec, current int64) error {
	if min := defaultDiskGiB(spec); gib < min {
		return apierror.InvalidArgument("broker_capacity_config.disk_size_gib %d is too small: each broker has %.2f vCPUs and needs at least %d GiB (100 GiB per vCPU)",
			gib, float64(spec.VCPUMillis)/1000, min)
	}
	if gib > MaxBrokerDiskGiB {
		return apierror.InvalidArgument("broker_capacity_config.disk_size_gib %d is too large: a broker's disk can't exceed %d GiB", gib, MaxBrokerDiskGiB)
	}
	if gib < current {
		return apierror.InvalidArgument("broker_capacity_config.disk_size_gib %d is smaller than the brokers' disk, %d GiB: the disk size can't be decreased", gib, current)
	}
	return nil
}

// effectiveDisk is each broker's disk for spec, whose brokers had prev
// GiB: the custom size, or else the default, never lowered.
func effectiveDisk(spec Spec, prev int64) int64 {
	if spec.DiskGiB > 0 {
		return spec.DiskGiB
	}
	return max(prev, defaultDiskGiB(spec))
}

// setPublicAndDisk sets the cluster's public and disk settings on its view
// (the dynamic copy d of the overlay): public_cluster_config,
// broker_capacity_config (as Google answers it, {} without a custom
// size), public_cluster_details for a public cluster, and with the FULL
// view effective_capacity_config.
func setPublicAndDisk(d protoreflect.Message, spec *Spec, full bool, external string) {
	fields := d.Descriptor().Fields()
	if spec.Public {
		g := d.Mutable(fields.ByName("gcp_config")).Message()
		ac := g.Mutable(g.Descriptor().Fields().ByName("access_config")).Message()
		pc := ac.Mutable(ac.Descriptor().Fields().ByName(fieldPublicCluster)).Message()
		l := pc.Mutable(pc.Descriptor().Fields().ByName("allowed_source_ip_ranges")).List()
		for _, r := range spec.PublicRanges {
			l.Append(protoreflect.ValueOfString(r))
		}
		det := d.Mutable(fields.ByName(fieldPublicDetails)).Message()
		if external != "" {
			det.Mutable(det.Descriptor().Fields().ByName("external_ip_addresses")).List().Append(protoreflect.ValueOfString(external))
		}
	}
	bc := d.Mutable(fields.ByName(fieldBrokerCapacity)).Message()
	if spec.DiskGiB > 0 {
		bc.Set(bc.Descriptor().Fields().ByName("disk_size_gib"), protoreflect.ValueOfInt64(spec.DiskGiB))
	}
	if full {
		ec := d.Mutable(fields.ByName(fieldEffectiveCapacity)).Message()
		efs := ec.Descriptor().Fields()
		ec.Set(efs.ByName("broker_count"), protoreflect.ValueOfInt64(int64(spec.Count())))
		disk := spec.EffectiveDiskGiB
		if disk == 0 {
			disk = effectiveDisk(*spec, 0)
		}
		ec.Set(efs.ByName("broker_disk_size_gib"), protoreflect.ValueOfInt64(disk))
	}
}

// dropOverlayFields clears what the overlay added to a cluster the API
// keeps: those fields live in its Spec.
func dropOverlayFields(c *mkpb.Cluster) {
	_ = overlay.Set(c, fieldBrokerCapacity, protoreflect.Value{})
	if ac := c.GetGcpConfig().GetAccessConfig(); ac != nil {
		_ = overlay.Set(ac, fieldPublicCluster, protoreflect.Value{})
	}
}

// PublicAccess is a cluster's public setting: whether it is public, and
// its allowed source ranges.
func (s *Server) PublicAccess(name string) (bool, []netip.Prefix) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, ok := s.clusters[name]
	if !ok || !r.Spec.Public {
		return false, nil
	}
	var out []netip.Prefix
	for _, x := range r.Spec.PublicRanges {
		if p, err := netip.ParsePrefix(x); err == nil {
			out = append(out, p)
		}
	}
	return true, out
}

// admits is whether the front lets a client at addr in to cluster: a
// connection from a publicly routable address only to a public cluster
// whose allowed source ranges hold it.
func (f *Front) admits(cluster string, addr net.Addr) bool {
	ta, ok := addr.(*net.TCPAddr)
	if !ok {
		return true
	}
	a, ok := netip.AddrFromSlice(ta.IP)
	if !ok {
		return true
	}
	a = a.Unmap()
	if !publiclyRoutable(a) {
		return true
	}
	if f.srv == nil {
		return false
	}
	public, ranges := f.srv.PublicAccess(cluster)
	if !public {
		return false
	}
	for _, p := range ranges {
		if p.Contains(a) {
			return true
		}
	}
	return false
}

// SetPublicCluster sets an access config's public_cluster_config, which the
// v1 proto lacks, to ranges, for a caller of the Go API (the console): as
// the JSON API reads it, so CreateCluster and UpdateCluster (with the
// mask gcp_config.access_config.public_cluster_config) take it.
func SetPublicCluster(ac *mkpb.AccessConfig, ranges []string) error {
	d, err := overlay.Copy(ac)
	if err != nil || d == nil {
		return fmt.Errorf("managedkafka: no public_cluster_config: %v", err)
	}
	pc := d.ProtoReflect().Mutable(d.ProtoReflect().Descriptor().Fields().ByName(fieldPublicCluster)).Message()
	l := pc.Mutable(pc.Descriptor().Fields().ByName("allowed_source_ip_ranges")).List()
	for _, r := range ranges {
		l.Append(protoreflect.ValueOfString(r))
	}
	return overlay.Back(d, ac)
}

// SetBrokerDisk sets a cluster's broker_capacity_config.disk_size_gib,
// which the v1 proto lacks, for a caller of the Go API (the console).
func SetBrokerDisk(c *mkpb.Cluster, gib int64) error {
	d, err := overlay.Copy(c)
	if err != nil || d == nil {
		return fmt.Errorf("managedkafka: no broker_capacity_config: %v", err)
	}
	bc := d.ProtoReflect().Mutable(d.ProtoReflect().Descriptor().Fields().ByName(fieldBrokerCapacity)).Message()
	bc.Set(bc.Descriptor().Fields().ByName("disk_size_gib"), protoreflect.ValueOfInt64(gib))
	return overlay.Back(d, c)
}

// PublicAndDisk is what the console shows of a cluster's public setting
// and disk: its allowed source ranges (nil for a private cluster), its
// custom disk (0 for Google's default) and each broker's effective disk.
func (s *Server) PublicAndDisk(name string) (ranges []string, disk, effective int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, ok := s.clusters[name]
	if !ok {
		return nil, 0, 0
	}
	if r.Spec.Public {
		ranges = append([]string{}, r.Spec.PublicRanges...)
	}
	effective = r.Spec.EffectiveDiskGiB
	if effective == 0 {
		effective = effectiveDisk(r.Spec, 0)
	}
	return ranges, r.Spec.DiskGiB, effective
}
