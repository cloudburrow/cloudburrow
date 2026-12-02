package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"sort"
	"strconv"
	"strings"

	dnsv1 "google.golang.org/api/dns/v1"

	"github.com/cloudburrow/cloudburrow/internal/console"
	"github.com/cloudburrow/cloudburrow/internal/service/dns"
)

// Cloud DNS (#2350): Network services' Cloud DNS page
// (/net-services/dns/zones), its zones and Create a DNS zone, and a zone's
// page with its record sets, Add standard, a record set's Edit and Delete,
// and the zone's Edit and Delete, as dns/docs/zones and
// dns/docs/records (read 2026-11-30) draw them: Zone type (Private or
// Public), Zone name, DNS name, Description, and a private zone's
// Networks and Kubernetes Engine clusters; a record set's DNS name,
// Resource record type, TTL with its unit, and its data. The zones
// list's columns are Zone name, DNS name, Type, DNSSEC and Description
// (UNVERIFIED, re-read 2026-11-30: https://docs.cloud.google.com/dns/docs/zones).

type cloudDNSProvider struct{ computeScreen }

func (cloudDNSProvider) ID() string    { return "netservices-dns-zones" }
func (cloudDNSProvider) Title() string { return "Cloud DNS" }

const cloudDNSNote = "Public zones are answered authoritatively on this instance's Cloud DNS port (dig @127.0.0.1 -p PORT) and to VMs and pods; " +
	"private, forwarding, peering and Service Directory zones are resolved by the VMs, Kubernetes Engine pods and Cloud Run services of the networks and clusters they are bound to. " +
	"A signed public zone's DNSKEY and DS records are under Registrar setup."

func (p cloudDNSProvider) dns() *dns.Server {
	if p.svc == nil || p.svc.cloudDNS == nil {
		return nil
	}
	return p.svc.cloudDNS.api
}

func cloudDNSColumns() []string {
	return []string{"DNS name", "Type", "DNSSEC", "Description", "In use by"}
}

func zoneType(z *dnsv1.ManagedZone) string {
	if z.Visibility == "private" {
		return "Private"
	}
	return "Public"
}

// zoneUsers are a private zone's networks and clusters, by short name.
func zoneUsers(z *dnsv1.ManagedZone) []string {
	var out []string
	if c := z.PrivateVisibilityConfig; c != nil {
		for _, n := range c.Networks {
			out = append(out, vpcLast(n.NetworkUrl))
		}
		for _, g := range c.GkeClusters {
			out = append(out, vpcLast(g.GkeClusterName)+" (cluster)")
		}
	}
	return out
}

// zoneKind is a private zone's option: Google's Create a DNS zone offers
// Default (private), Forward queries to another server, DNS peering and
// Managed reverse lookup zone.
func zoneKind(z *dnsv1.ManagedZone) string {
	switch {
	case z.ReverseLookupConfig != nil:
		return "Managed reverse lookup zone"
	case z.ForwardingConfig != nil:
		return "Forwarding"
	case z.PeeringConfig != nil:
		return "Peering"
	case z.Visibility == "private":
		return "Default (private)"
	}
	return ""
}

// zoneTargets are a forwarding zone's targets, one a line, "(private)"
// after one forwarded through the VPC network.
func zoneTargets(z *dnsv1.ManagedZone) string {
	if z.ForwardingConfig == nil {
		return ""
	}
	var out []string
	for _, t := range z.ForwardingConfig.TargetNameServers {
		a := t.Ipv4Address + t.Ipv6Address + t.DomainName
		if t.ForwardingPath == "private" {
			a += " (private)"
		}
		out = append(out, a)
	}
	return strings.Join(out, "\n")
}

func zoneRow(z *dnsv1.ManagedZone) console.Resource {
	return console.Resource{Name: z.Name, Opens: []string{z.Name}, Target: []string{z.Name},
		Fields: map[string]string{"DNS name": z.DnsName, "Type": zoneType(z), "DNSSEC": dnssecLabel(z),
			"Description": vpcDash(z.Description), "In use by": vpcDash(strings.Join(zoneUsers(z), ", "))}}
}

func zoneDelete(name string) console.Action {
	return console.Action{ID: "delete", Label: "Delete", Destructive: true, ConfirmStyle: console.DeleteConfirmClick,
		Confirm: "Delete zone " + name + "? Its record sets other than the NS and SOA must be deleted first."}
}

func (p cloudDNSProvider) List(ctx context.Context, project string) (console.Listing, error) {
	listing := console.Listing{Columns: cloudDNSColumns(), Noun: "zones", Note: cloudDNSNote}
	if p.dns() == nil {
		return listing, errors.New(computeNotStarted)
	}
	if project == "" {
		listing.Prompt = "Zones are listed per project. Choose one in the toolbar."
		return listing, nil
	}
	for tok := ""; ; {
		page, err := p.dns().ListZones(project, "", 500, tok)
		if err != nil {
			return listing, err
		}
		for _, z := range page.ManagedZones {
			r := zoneRow(z)
			r.Actions = []console.Action{zoneDelete(z.Name)}
			listing.Items = append(listing.Items, r)
		}
		if tok = page.NextPageToken; tok == "" {
			break
		}
	}
	listing.Total = len(listing.Items)
	return listing, nil
}

func (cloudDNSProvider) CreateOnPage() bool  { return true }
func (cloudDNSProvider) CreateTitle() string { return "Create a DNS zone" }

func (p cloudDNSProvider) CreateForm() (string, []console.Field) {
	return "Create a DNS zone", zoneFields(nil, nil, nil)
}

func (p cloudDNSProvider) CreateFormFor(ctx context.Context, project string) []console.Field {
	if p.api() == nil || project == "" {
		return zoneFields(nil, nil, nil)
	}
	var namespaces []string
	if p.svc.serviceDirectory != nil {
		namespaces = []string{}
		for _, n := range p.svc.serviceDirectory.AllNamespaces(project) {
			namespaces = append(namespaces, n.Name)
		}
	}
	return zoneFields(p.networkNames(ctx, project), p.clusterNames(project), namespaces)
}

// clusterNames are the project's Kubernetes Engine clusters, by full name.
func (p cloudDNSProvider) clusterNames(project string) []string {
	if p.svc == nil || p.svc.cloudDNS == nil {
		return nil
	}
	var out []string
	for _, c := range p.svc.cloudDNS.clusters() {
		if strings.HasPrefix(c.Name, "projects/"+project+"/") {
			out = append(out, c.Name)
		}
	}
	sort.Strings(out)
	return out
}

func clusterLabels(names []string) map[string]string {
	out := map[string]string{}
	for _, n := range names {
		parts := strings.Split(n, "/")
		if len(parts) == 6 {
			out[n] = parts[5] + " (" + parts[3] + ")"
		}
	}
	return out
}

// zoneFields are Google's Create a DNS zone's. A private zone's Options
// are Default (private) and Use a Service Directory namespace (#2357), with
// the project's namespaces; Google's forwarding, peering and reverse lookup
// options are a later round of #2350.
func zoneFields(networks, clusters, namespaces []string) []console.Field {
	nets := console.Field{Name: "networks", Label: "Networks", Type: "multiselect", Options: networks, ShowWhen: "zoneType=private",
		Help: "The VPC networks whose VMs and Kubernetes Engine pods resolve the zone."}
	if networks == nil {
		nets.Type = "textarea"
		nets.Help = "The VPC networks whose VMs and Kubernetes Engine pods resolve the zone, one per line."
	}
	fields := []console.Field{
		{Name: "zoneType", Label: "Zone type", Type: "radio", Options: []string{"private", "public"}, Default: "private",
			OptionLabels: map[string]string{"private": "Private", "public": "Public"}},
		{Name: "name", Label: "Zone name", Type: "text", Required: true, Pattern: `^[a-z][a-z0-9\-]{0,61}[a-z0-9]?$`,
			Help: "Lowercase letters, numbers and hyphens, starting with a letter; at most 63 characters."},
		{Name: "dnsName", Label: "DNS name", Type: "text", Required: true,
			Help: "The zone's domain, such as example.com or corp.internal."},
		{Name: "description", Label: "Description", Type: "text"},
		{Name: "privateKind", Label: "Options", Type: "radio", Options: []string{"default", "forwarding", "peering", "reverse", "servicedirectory"}, Default: "default",
			OptionLabels: map[string]string{"default": "Default (private)", "forwarding": "Forward queries to another server", "peering": "DNS peering",
				"reverse": "Managed reverse lookup zone", "servicedirectory": "Use a Service Directory namespace"},
			ShowWhen: "zoneType=private"},
		{Name: "targets", Label: "Destination DNS servers", Type: "textarea", ShowWhen: "zoneType=private&privateKind=forwarding",
			Help: "One per line: an IPv4 or IPv6 address, or a single domain name. Addresses in RFC 1918 ranges are reached through the VPC network."},
		{Name: "privateForwarding", Label: "Private forwarding", Type: "checkbox", ShowWhen: "zoneType=private&privateKind=forwarding",
			Help: "Always send the queries through the VPC network, whatever the address."},
		{Name: "outboundEndpoints", Label: "Outbound endpoints", Type: "textarea", ShowWhen: "zoneType=private&privateKind=forwarding",
			Help: "Optional, one per line in order: projects/P/locations/REGION/outboundEndpoints/NAME. The queries leave from the first one's address."},
		peerField(networks),
		sdNamespaceField(namespaces),
		nets,
		{Name: "dnssec", Label: "DNSSEC", Type: "select", Options: []string{"off", "on", "transfer"}, Default: "off", ShowWhen: "zoneType=public",
			OptionLabels: map[string]string{"off": "Off", "on": "On", "transfer": "Transfer"},
			Help:         "On signs the zone's answers; Transfer also takes the DNSKEY records of a zone moving from another provider."},
		{Name: "logging", Label: "Cloud Logging", Type: "checkbox", ShowWhen: "zoneType=public",
			Help: "Log the queries the zone answers to Cloud Logging (dns.googleapis.com/dns_queries)."},
	}
	if len(clusters) > 0 {
		fields = append(fields, console.Field{Name: "gkeClusters", Label: "Google Kubernetes Engine clusters", Type: "multiselect",
			Options: clusters, OptionLabels: clusterLabels(clusters), ShowWhen: "zoneType=private",
			Help: "Clusters whose pods resolve the zone, whatever their network."})
	}
	return fields
}

// peerField is DNS peering's network to resolve in.
func peerField(networks []string) console.Field {
	f := console.Field{Name: "peerNetwork", Label: "Peer network", Type: "select", Options: networks, ShowWhen: "zoneType=private&privateKind=peering",
		Help: "The VPC network whose name resolution answers the zone's names."}
	if networks == nil {
		f.Type = "text"
	}
	return f
}

// forwardingConfig is a form's destination DNS servers.
func forwardingConfig(values map[string]string) *dnsv1.ManagedZoneForwardingConfig {
	fc := &dnsv1.ManagedZoneForwardingConfig{}
	path := ""
	if values["privateForwarding"] == "true" {
		path = "private"
	}
	for _, t := range splitLines(values["targets"]) {
		nt := &dnsv1.ManagedZoneForwardingConfigNameServerTarget{ForwardingPath: path}
		switch ip := net.ParseIP(t); {
		case ip == nil:
			nt.DomainName = absoluteName(t)
		case ip.To4() != nil:
			nt.Ipv4Address = t
		default:
			nt.Ipv6Address = t
		}
		fc.TargetNameServers = append(fc.TargetNameServers, nt)
	}
	for _, e := range splitLines(values["outboundEndpoints"]) {
		fc.OutboundEndpoints = append(fc.OutboundEndpoints, &dnsv1.ManagedZoneForwardingConfigOutboundEndpoint{Name: e})
	}
	return fc
}

func peerURL(project, n string) string {
	if !strings.Contains(n, "/") {
		n = "projects/" + project + "/global/networks/" + n
	}
	return n
}

// sdNamespaceField is the Service Directory namespace a zone answers from:
// one of the project's, or typed as REGION/NAMESPACE when they are not
// known.
func sdNamespaceField(namespaces []string) console.Field {
	f := console.Field{Name: "namespace", Label: "Namespace", Type: "select", Options: namespaces, OptionLabels: map[string]string{},
		ShowWhen: "zoneType=private&privateKind=servicedirectory",
		Help:     "The namespace whose services and endpoints the zone answers, in the zone's project. Create one on Service Directory's Namespaces tab."}
	for _, n := range namespaces {
		p := strings.Split(n, "/")
		f.OptionLabels[n] = p[5] + " (" + p[3] + ")"
	}
	if namespaces == nil {
		f.Type, f.Help = "text", "The namespace as REGION/NAMESPACE, such as us-central1/shop."
	}
	return f
}

func absoluteName(n string) string {
	n = strings.TrimSpace(n)
	if n != "" && !strings.HasSuffix(n, ".") {
		n += "."
	}
	return n
}

func splitLines(v string) []string {
	var out []string
	for _, l := range strings.FieldsFunc(v, func(r rune) bool { return r == '\n' || r == ',' }) {
		if l = strings.TrimSpace(l); l != "" {
			out = append(out, l)
		}
	}
	return out
}

// privateConfig is the private visibility of a form's networks and
// clusters.
func privateConfig(project string, values map[string]string) *dnsv1.ManagedZonePrivateVisibilityConfig {
	pvc := &dnsv1.ManagedZonePrivateVisibilityConfig{ForceSendFields: []string{"Networks"}}
	for _, n := range splitLines(values["networks"]) {
		if !strings.Contains(n, "/") {
			n = "projects/" + project + "/global/networks/" + n
		}
		pvc.Networks = append(pvc.Networks, &dnsv1.ManagedZonePrivateVisibilityConfigNetwork{NetworkUrl: n})
	}
	for _, c := range splitLines(values["gkeClusters"]) {
		pvc.GkeClusters = append(pvc.GkeClusters, &dnsv1.ManagedZonePrivateVisibilityConfigGKECluster{GkeClusterName: c})
	}
	return pvc
}

func (p cloudDNSProvider) Create(ctx context.Context, project string, values map[string]string) (string, error) {
	if p.dns() == nil {
		return "", errors.New(computeNotStarted)
	}
	mz := &dnsv1.ManagedZone{Name: strings.TrimSpace(values["name"]), DnsName: absoluteName(values["dnsName"]),
		Description: strings.TrimSpace(values["description"]), Visibility: "public"}
	if values["zoneType"] != "public" {
		mz.Visibility = "private"
		mz.PrivateVisibilityConfig = privateConfig(project, values)
		switch values["privateKind"] {
		case "forwarding":
			mz.ForwardingConfig = forwardingConfig(values)
		case "reverse":
			mz.ReverseLookupConfig = &dnsv1.ManagedZoneReverseLookupConfig{}
		case "servicedirectory":
			ns := strings.TrimSpace(values["namespace"])
			if parts := strings.Split(ns, "/"); len(parts) == 2 {
				ns = "projects/" + project + "/locations/" + parts[0] + "/namespaces/" + parts[1]
			}
			if ns == "" {
				return "", errors.New("choose the Service Directory namespace the zone answers from")
			}
			mz.ServiceDirectoryConfig = &dnsv1.ManagedZoneServiceDirectoryConfig{Namespace: &dnsv1.ManagedZoneServiceDirectoryConfigNamespace{
				NamespaceUrl: dns.SDURLPrefix + ns}}
		case "peering":
			mz.PeeringConfig = &dnsv1.ManagedZonePeeringConfig{TargetNetwork: &dnsv1.ManagedZonePeeringConfigTargetNetwork{
				NetworkUrl: peerURL(project, strings.TrimSpace(values["peerNetwork"]))}}
		}
	} else {
		if values["logging"] == "true" {
			mz.CloudLoggingConfig = &dnsv1.ManagedZoneCloudLoggingConfig{EnableLogging: true}
		}
		if st := values["dnssec"]; st != "" && st != "off" {
			mz.DnssecConfig = &dnsv1.ManagedZoneDnsSecConfig{State: st}
		}
	}
	z, err := p.dns().CreateZone(project, mz)
	if err != nil {
		return "", err
	}
	return z.Name, nil
}

// recordTTLUnits are Google's TTL unit choices, in seconds.
var recordTTLUnits = map[string]int64{"seconds": 1, "minutes": 60, "hours": 3600, "days": 86400}

// recordFields are Google's Create record set's.
func recordFields(z *dnsv1.ManagedZone, r *dnsv1.ResourceRecordSet) []console.Field {
	types := dns.RecordTypes()
	sort.Strings(types)
	ttl, typ, data, prefix := "300", "A", "", ""
	if r != nil {
		ttl, typ, data = strconv.FormatInt(r.Ttl, 10), r.Type, strings.Join(r.Rrdatas, "\n")
		prefix = strings.TrimSuffix(strings.TrimSuffix(r.Name, z.DnsName), ".")
	}
	return append([]console.Field{
		{Name: "dnsName", Label: "DNS name", Type: "text", Default: prefix, Immutable: r != nil,
			Help: "The name below " + z.DnsName + ", such as www; empty is the zone's own name. A leading * is a wildcard."},
		{Name: "type", Label: "Resource record type", Type: "select", Required: true, Default: typ, Options: types, Immutable: r != nil},
		{Name: "ttl", Label: "TTL", Type: "text", Required: true, Default: ttl, Pattern: `^[0-9]+$`},
		{Name: "ttlUnit", Label: "TTL unit", Type: "select", Default: "seconds", Options: []string{"seconds", "minutes", "hours", "days"}},
		{Name: "rrdatas", Label: "Resource record data", Type: "textarea", Default: data, ShowWhen: "routingPolicy=default",
			Help: "One record per line, in DNS presentation format: an IPv4 address for A, a domain name ending in a dot for CNAME, \"10 mail.example.com.\" for MX."},
	}, routingFields(z, r)...)
}

func recordFromForm(z *dnsv1.ManagedZone, values map[string]string) (*dnsv1.ResourceRecordSet, error) {
	name := strings.TrimSuffix(strings.TrimSpace(values["dnsName"]), ".")
	if name == "" {
		name = z.DnsName
	} else if !strings.HasSuffix(name+".", "."+z.DnsName) && name+"." != z.DnsName {
		name += "." + z.DnsName
	} else {
		name += "."
	}
	ttl, err := strconv.ParseInt(strings.TrimSpace(values["ttl"]), 10, 64)
	if err != nil {
		return nil, fmt.Errorf("TTL: %q is not a number", values["ttl"])
	}
	if u, ok := recordTTLUnits[values["ttlUnit"]]; ok {
		ttl *= u
	}
	var data []string
	for _, l := range strings.Split(values["rrdatas"], "\n") {
		if l = strings.TrimSpace(l); l != "" {
			data = append(data, l)
		}
	}
	return &dnsv1.ResourceRecordSet{Name: name, Type: strings.ToUpper(strings.TrimSpace(values["type"])), Ttl: ttl, Rrdatas: data}, nil
}

// recordActions are Add standard, which a forwarding or peering zone,
// having no records of its own, does not offer.
func recordActions(z *dnsv1.ManagedZone) []console.Action {
	if z.ForwardingConfig != nil || z.PeeringConfig != nil || z.ReverseLookupConfig != nil || z.ServiceDirectoryConfig != nil {
		return nil
	}
	return []console.Action{addRecordAction(z)}
}

func addRecordAction(z *dnsv1.ManagedZone) console.Action {
	return console.Action{ID: "addrecord", Label: "Add standard", Submit: "Create", Title: "Create record set", Fields: recordFields(z, nil)}
}

func zoneEdit(z *dnsv1.ManagedZone, networks, clusters []string) console.Action {
	fields := []console.Field{{Name: "description", Label: "Description", Type: "text", Default: z.Description}}
	if z.Visibility == "private" {
		var nets, clus []string
		for _, n := range z.PrivateVisibilityConfig.Networks {
			nets = append(nets, vpcLast(n.NetworkUrl))
		}
		for _, c := range z.PrivateVisibilityConfig.GkeClusters {
			clus = append(clus, c.GkeClusterName)
		}
		nf := console.Field{Name: "networks", Label: "Networks", Type: "multiselect", Options: networks, Default: strings.Join(nets, "\n")}
		if networks == nil {
			nf.Type = "textarea"
		}
		fields = append(fields, nf)
		if len(clusters) > 0 || len(clus) > 0 {
			fields = append(fields, console.Field{Name: "gkeClusters", Label: "Google Kubernetes Engine clusters", Type: "multiselect",
				Options: clusters, OptionLabels: clusterLabels(clusters), Default: strings.Join(clus, "\n")})
		}
	}
	if z.ForwardingConfig != nil {
		private := "false"
		for _, t := range z.ForwardingConfig.TargetNameServers {
			if t.ForwardingPath == "private" {
				private = "true"
			}
		}
		var eps []string
		for _, e := range z.ForwardingConfig.OutboundEndpoints {
			eps = append(eps, e.Name)
		}
		fields = append(fields,
			console.Field{Name: "targets", Label: "Destination DNS servers", Type: "textarea", Required: true,
				Default: strings.ReplaceAll(zoneTargets(z), " (private)", "")},
			console.Field{Name: "privateForwarding", Label: "Private forwarding", Type: "checkbox", Default: private},
			console.Field{Name: "outboundEndpoints", Label: "Outbound endpoints", Type: "textarea", Default: strings.Join(eps, "\n")})
	}
	if z.Visibility != "private" {
		on := "false"
		if z.CloudLoggingConfig != nil && z.CloudLoggingConfig.EnableLogging {
			on = "true"
		}
		fields = append(fields, console.Field{Name: "logging", Label: "Cloud Logging", Type: "checkbox", Default: on},
			console.Field{Name: "dnssec", Label: "DNSSEC", Type: "select", Options: []string{"off", "on", "transfer"}, Default: dnssecState(z),
				OptionLabels: map[string]string{"off": "Off", "on": "On", "transfer": "Transfer"}})
	}
	return console.Action{ID: "edit", Label: "Edit", Submit: "Save", Title: "Edit zone " + z.Name, Fields: fields}
}

func recordRow(z *dnsv1.ManagedZone, r *dnsv1.ResourceRecordSet) console.Resource {
	res := console.Resource{Name: r.Name, Target: []string{z.Name, r.Name, r.Type},
		Fields: map[string]string{"Type": r.Type, "TTL (seconds)": strconv.FormatInt(r.Ttl, 10), "Routing policy": routingLabel(r),
			"Data": recordData(r)}}
	apex := strings.EqualFold(r.Name, z.DnsName) && (r.Type == "NS" || r.Type == "SOA")
	edit := console.Action{ID: "editrecord", Label: "Edit", Submit: "Save", Title: "Edit record set " + r.Name + " " + r.Type, Fields: recordFields(z, r)}
	res.Actions = []console.Action{edit}
	if !apex {
		res.Actions = append(res.Actions, console.Action{ID: "deleterecord", Label: "Delete", Destructive: true, ConfirmStyle: console.DeleteConfirmClick,
			Confirm: "Delete record set " + r.Name + " " + r.Type + "?"})
	}
	return res
}

func (p cloudDNSProvider) zone(project string, path []string) (*dnsv1.ManagedZone, error) {
	if len(path) == 0 {
		return nil, errors.New("a zone is addressed by its name")
	}
	return p.dns().GetZone(project, path[0])
}

func (p cloudDNSProvider) Detail(ctx context.Context, project string, path []string) (console.Detail, error) {
	if p.dns() == nil {
		return console.Detail{Unavailable: computeNotStarted}, nil
	}
	if len(path) != 1 {
		return console.Detail{Unavailable: fmt.Sprintf("a zone is addressed by its name, not %v", path)}, nil
	}
	z, err := p.zone(project, path)
	if err != nil {
		return console.Detail{Unavailable: err.Error()}, nil
	}
	records := console.Listing{Columns: []string{"Type", "TTL (seconds)", "Routing policy", "Data"}, Noun: "record sets"}
	for tok := ""; ; {
		page, err := p.dns().ListRecordSets(project, z.Name, "", "", "", 500, tok)
		if err != nil {
			return console.Detail{Unavailable: err.Error()}, nil
		}
		for _, r := range page.Rrsets {
			records.Items = append(records.Items, recordRow(z, r))
		}
		if tok = page.NextPageToken; tok == "" {
			break
		}
	}
	records.Total = len(records.Items)
	row := zoneRow(z)
	props := []console.Property{{Label: "Zone name", Value: z.Name}}
	for _, col := range cloudDNSColumns() {
		props = append(props, console.Property{Label: col, Value: row.Fields[col]})
	}
	if k := zoneKind(z); k != "" {
		props = append(props, console.Property{Label: "Options", Value: k})
	}
	if z.ForwardingConfig != nil {
		props = append(props, console.Property{Label: "Destination DNS servers", Value: zoneTargets(z)})
	}
	if z.PeeringConfig != nil && z.PeeringConfig.TargetNetwork != nil {
		props = append(props, console.Property{Label: "Peer network", Value: vpcLast(z.PeeringConfig.TargetNetwork.NetworkUrl)})
	}
	logging := "Off"
	if z.CloudLoggingConfig != nil && z.CloudLoggingConfig.EnableLogging {
		logging = "On"
	}
	if z.Visibility != "private" {
		props = append(props, console.Property{Label: "Cloud Logging", Value: logging})
	}
	props = append(props, console.Property{Label: "Name servers", Value: strings.Join(z.NameServers, "\n")},
		console.Property{Label: "Created", Value: z.CreationTime})
	// A Service Directory zone (#2357): its namespace, and no records of
	// one's own.
	if c := z.ServiceDirectoryConfig; c != nil && c.Namespace != nil {
		v := strings.TrimPrefix(c.Namespace.NamespaceUrl, dns.SDURLPrefix)
		if c.Namespace.DeletionTime != "" {
			v += " (deleted " + c.Namespace.DeletionTime + ")"
		}
		props = append(props, console.Property{Label: "Service Directory namespace", Value: v})
	}
	sections := []console.Section{
		{ID: "records", Label: "Record sets", Listing: records, Note: cloudDNSNote, Actions: recordActions(z)},
		{ID: "details", Label: "Details", Kind: console.KindProperties, Groups: []console.PropertyGroup{{Properties: props}}},
	}
	if reg, ok := p.registrarSetup(project, z); ok {
		sections = append(sections, reg)
	}
	return console.Detail{Title: z.Name, Heading: "Zone details", Sections: sections}, nil
}

func (p cloudDNSProvider) DetailActions(ctx context.Context, project string, path []string) []console.Action {
	if p.dns() == nil || (len(path) != 1 && len(path) != 3) {
		return nil
	}
	z, err := p.zone(project, path)
	if err != nil {
		return nil
	}
	if len(path) == 3 {
		// A record set's row: what its menu offers (Edit, and Delete but
		// for the apex NS and SOA).
		r, err := p.dns().GetRecordSet(project, z.Name, path[1], path[2])
		if err != nil {
			return nil
		}
		return recordRow(z, r).Actions
	}
	del := zoneDelete(z.Name)
	del.Leaves = true
	return append(recordActions(z), zoneEdit(z, p.networkNames(ctx, project), p.clusterNames(project)), del)
}

func (p cloudDNSProvider) ActAt(ctx context.Context, project string, path []string, action string, values map[string]string) error {
	if p.dns() == nil {
		return errors.New(computeNotStarted)
	}
	z, err := p.zone(project, path)
	if err != nil {
		return err
	}
	switch {
	case len(path) == 1 && action == "delete":
		return p.dns().DeleteZone(project, z.Name)
	case len(path) == 1 && action == "edit":
		mz := &dnsv1.ManagedZone{Description: strings.TrimSpace(values["description"])}
		present := map[string]bool{"description": true}
		if z.Visibility == "private" {
			mz.PrivateVisibilityConfig = privateConfig(project, values)
			present["privateVisibilityConfig"] = true
		} else {
			mz.CloudLoggingConfig = &dnsv1.ManagedZoneCloudLoggingConfig{EnableLogging: values["logging"] == "true"}
			present["cloudLoggingConfig"] = true
			if st := values["dnssec"]; st != "" && st != dnssecState(z) {
				mz.DnssecConfig = &dnsv1.ManagedZoneDnsSecConfig{State: st}
				present["dnssecConfig"] = true
			}
		}
		if z.ForwardingConfig != nil {
			mz.ForwardingConfig = forwardingConfig(values)
			present["forwardingConfig"] = true
		}
		_, err := p.dns().UpdateZone(project, z.Name, mz, present, false, "")
		return err
	case len(path) == 1 && action == "addrecord":
		r, err := p.recordFromForm(project, z, values)
		if err != nil {
			return err
		}
		_, err = p.dns().CreateRecordSet(project, z.Name, r)
		return err
	case len(path) == 3 && action == "editrecord":
		v := map[string]string{"dnsName": path[1], "type": path[2]}
		for k, x := range values {
			if k != "dnsName" && k != "type" {
				v[k] = x
			}
		}
		r, err := p.recordFromForm(project, z, v)
		if err != nil {
			return err
		}
		_, err = p.dns().PatchRecordSet(project, z.Name, path[1], path[2], r, map[string]bool{"ttl": true, "rrdatas": true, "routingPolicy": true})
		return err
	case len(path) == 3 && action == "deleterecord":
		return p.dns().DeleteRecordSet(project, z.Name, path[1], path[2])
	}
	return fmt.Errorf("%s is not available here", action)
}
