package cluster

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
)

// Google's names in the instance's cluster (#2641), as a GKE pod resolves
// them, answered by the cluster's CoreDNS itself rather than sent on to
// the node's resolver and off the machine:
//
//   - google.internal, the metadata server's zone: metadata.google.internal
//     is 169.254.169.254, the address the metadata server answers at on
//     every Compute Engine VM and GKE node ("metadata.google.internal ...
//     169.254.169.254", compute/docs/metadata/querying-metadata), and any other name of the zone NXDOMAIN, as the
//     metadata server's resolver answers it (cloudburrow's own Cloud DNS
//     does the same for a VM, googleInternal). The nodes serve the address
//     (MetadataNodeScript);
//   - two kinds of googleapis.com name that public DNS answers NXDOMAIN
//     and a client asks only on its own initiative: gRPC's grpclb lookup,
//     _grpclb._tcp.HOST (gRFC A5; Google publishes no such record, and
//     grpc-java's and the Java client libraries' lookups of it are
//     answered NXDOMAIN, googleapis/sdk-platform-java#4143), and a name
//     under p.googleapis.com, which only the private zone Private Service
//     Connect makes for a network serves
//     (vpc/docs/configure-private-service-connect-apis). A network's p.googleapis.com zone, once Cloud DNS binds
//     it (CorefileWithDNS), is a server block of its own and answers
//     first: the template is the main block's, reached only without it.
//
// And the names Google's resolver answers inside the VPC, or that public
// DNS answers NXDOMAIN without any outside server's help (#2755), which
// the node's resolver would otherwise send off the machine:
//
//   - the reverse zones of the cluster's own pod and service ranges
//     (kind's 10.244.0.0/16 and 10.96.0.0/16): a block of their own whose
//     kubernetes plugin, without fallthrough, answers a Service's or an
//     endpoint's PTR record and every other address NXDOMAIN. They are
//     RFC 1918 addresses, whose PTR queries "are answered by the more
//     specific 10.in-addr.arpa. internal DNS zone"
//     (dns/docs/zones/zones-overview), never by public DNS: the pods'
//     addresses are a GKE cluster's alias IP ranges, which no VM's PTR
//     record holds. A database server's reverse lookup of the address a
//     client came from (10.244.0.1, the node's) was the most frequent
//     lookup that left the cluster (main run 49052439799: sql 125,
//     sqlreplicas 117);
//   - in the main block (localTemplate), names no zone answers, NXDOMAIN
//     (internal/service/dns, LocalNXDomain, says which and why): those
//     under .internal (Compute Engine's internal DNS and the VPC's
//     networks' names, and a TLD ICANN reserved for private use), RFC
//     6761's .invalid, .test and .example, .onion and home.arpa, Google's
//     sql.goog and sql-psc.goog (a Cloud SQL instance's names, whose
//     records exist only in its networks' private zones), every name
//     under RFC 2606's example.com, example.net and example.org but the
//     domain and its www, and a name whose top-level domain has a hyphen
//     (not an IDN's xn--): the root zone delegates none, and a pod's
//     search walk ends at one (Knative's net-kourier-controller.knative-
//     serving). Every zone Cloud DNS serves the cluster is a server block
//     of its own (CorefileWithDNS), more specific than the main block, so
//     it answers first. With Root (a server policy's alternative name
//     servers take every query) the template is left out: Cloud DNS then
//     sees every name first and answers these itself.
//
// The google.internal and reverse blocks sit between two marker lines and
// the main block's template lines end with googleTag or localTag, so each
// rewrite replaces them whole and leaves the Cloud DNS blocks
// (CorefileWithDNS) alone.

const (
	googleBlockBegin = "# cloudburrow google.internal: begin"
	googleBlockEnd   = "# cloudburrow google.internal: end"
	// googleTag ends each line CorefileWithGoogle adds to the main
	// server block.
	googleTag = "# cloudburrow-google"
	// localTag ends each line of the main server block's localTemplate.
	localTag = "# cloudburrow-local"
	// MetadataIP is the metadata server's address on Google.
	MetadataIP = "169.254.169.254"
)

// mainBlock is the first line of kind's main server block.
var mainBlock = regexp.MustCompile(`^\.:53\s*\{\s*$`)

// googleBlock is the google.internal server block.
const googleBlock = googleBlockBegin + `
google.internal:53 {
    errors
    template IN A google.internal {
        match "(?i)^metadata\.google\.internal\.$"
        answer "{{ .Name }} 30 IN A ` + MetadataIP + `"
        fallthrough
    }
    template ANY ANY google.internal {
        match "(?i)^metadata\.google\.internal\.$"
        rcode NOERROR
        fallthrough
    }
    template ANY ANY google.internal {
        rcode NXDOMAIN
    }
}
` + ReverseZonesBlock + googleBlockEnd + "\n"

// ClusterReverseZones are the reverse zones of the instance cluster's own
// pod and service ranges, kind's 10.244.0.0/16 and 10.96.0.0/16, whose PTR
// records the cluster answers itself (cmd/cloudburrow's internalZones
// forwards none of them to Cloud DNS).
var ClusterReverseZones = []string{"244.10.in-addr.arpa.", "96.10.in-addr.arpa."}

// ReverseZonesBlock answers ClusterReverseZones: the kubernetes plugin,
// without fallthrough, answers a Service's or an endpoint's PTR record
// and every other name NXDOMAIN. cluster.local comes first so that its
// PTR records name it, as the main block's do.
const ReverseZonesBlock = `244.10.in-addr.arpa:53 96.10.in-addr.arpa:53 {
    errors
    kubernetes cluster.local 244.10.in-addr.arpa 96.10.in-addr.arpa {
       pods insecure
       ttl 30
    }
    cache 30
}
`

// googleTemplate are the main block's lines, before the tag.
var googleTemplate = []string{
	`template ANY ANY googleapis.com {`,
	`    match "(?i)^_grpclb\._tcp\.([a-z0-9-]+\.)+googleapis\.com\.$"`,
	`    match "(?i)^([a-z0-9-]+\.)+p\.googleapis\.com\.$"`,
	`    rcode NXDOMAIN`,
	`    fallthrough`,
	`}`,
}

// localTemplate are the main block's lines that answer LocalNXDomain's
// names NXDOMAIN (internal/service/dns), before the tag: the zones a
// template answers whole, then example.com, example.net and example.org
// but each domain and its www, then a top-level domain with a hyphen whose
// third and fourth characters are not "--" (an IDN's xn--).
var localTemplate = []string{
	`template ANY ANY internal invalid test example onion home.arpa sql.goog sql-psc.goog {`,
	`    rcode NXDOMAIN`,
	`}`,
	`template ANY ANY example.com example.net example.org {`,
	`    match "(?i)^([a-z0-9_-]+\.){2,}example\.(com|net|org)\.$"`,
	`    match "(?i)^([a-vx-z0-9_-][a-z0-9_-]*|w[a-vx-z0-9_-][a-z0-9_-]*|ww[a-vx-z0-9_-][a-z0-9_-]*|www[a-z0-9_-]+|w|ww)\.example\.(com|net|org)\.$"`,
	`    rcode NXDOMAIN`,
	`    fallthrough`,
	`}`,
	`template ANY ANY . {`,
	`    match "(?i)^([a-z0-9_-]+\.)*([a-z0-9]?-[a-z0-9-]*|[a-z0-9]{2}-[a-z0-9][a-z0-9-]*|[a-z0-9]{3,}-[a-z0-9-]*)\.$"`,
	`    rcode NXDOMAIN`,
	`    fallthrough`,
	`}`,
}

// upstreamTag ends the max_fails line noUpstreamHealthCheck adds to the
// main server block's forward.
const upstreamTag = "# cloudburrow-upstream"

// noUpstreamHealthCheck is corefile with "max_fails 0" in the main server
// block's forward to the node's resolver, as kind writes it (#2765).
//
// CoreDNS's forward plugin, at its default max_fails 2, health-checks an
// upstream after any exchange with it fails (a timeout, a refused or reset
// connection): a ". IN NS" query, every half second (health_check's
// default), until one is answered (plugin/forward ServeDNS and
// plugin/pkg/proxy, CoreDNS 1.14.2). kind's forward has one upstream, the
// node's resolver (Docker's, the only nameserver of the resolv.conf Docker
// writes), and forward asks it even when it is marked down (every upstream
// down: "assume healthcheck is completely broken"), so the check decides
// nothing; each of its queries goes on from Docker's resolver to the
// host's, off the machine. Behind the kind egress block, a few seconds of
// failed exchanges made 21 to 26 of them in a CI part (main run
// 49052439799: sql 7/31, run 22/22, alloydbmetrics 4/8). Google's
// resolver is not probed from the cluster at all: a GKE node's pods reach
// the metadata server's resolver, 169.254.169.254, which never leaves
// the VPC. max_fails 0 turns the check off (forward starts it only when
// max_fails is not 0) and nothing else: a failed exchange still fails over
// within the query's deadline, and is still logged by the errors plugin.
//
// A Root forward (withRoot) has max_fails 0 already and is not kind's
// line, so it gets none. The line is removed and added again on each
// rewrite, so a Corefile that has it comes back unchanged.
func noUpstreamHealthCheck(corefile string) string {
	var b strings.Builder
	done := false
	for _, l := range strings.SplitAfter(corefile, "\n") {
		trim := strings.TrimRight(l, "\n")
		if strings.HasSuffix(trim, upstreamTag) {
			continue
		}
		b.WriteString(l)
		if m := mainForward.FindStringSubmatch(trim); m != nil && !done {
			b.WriteString(m[1] + "    max_fails 0 " + upstreamTag + "\n")
			done = true
		}
	}
	return b.String()
}

// withLocalNames is corefile without the main block's localTemplate lines
// and, when on, with them again, after its google template lines.
func withLocalNames(corefile string, on bool) string {
	var b strings.Builder
	done := !on
	pending := false
	for _, l := range strings.SplitAfter(corefile, "\n") {
		trim := strings.TrimRight(l, "\n")
		if strings.HasSuffix(trim, localTag) {
			continue
		}
		if pending && !strings.HasSuffix(trim, googleTag) {
			for _, t := range localTemplate {
				b.WriteString("    " + t + " " + localTag + "\n")
			}
			pending, done = false, true
		}
		b.WriteString(l)
		if !done && mainBlock.MatchString(trim) {
			pending = true
		}
	}
	return b.String()
}

// CorefileWithGoogle is corefile with the google.internal block and the
// main block's template lines, each replaced where it already is (a
// Corefile that has them comes back unchanged, and CoreDNS is not
// restarted for nothing), the block otherwise added at the end.
func CorefileWithGoogle(corefile string) (string, error) {
	out := corefile
	placed := false
	if i := strings.Index(out, googleBlockBegin); i >= 0 {
		j := strings.Index(out, googleBlockEnd)
		if j < i {
			return "", fmt.Errorf("the Corefile's google.internal block has no end marker")
		}
		out = strings.TrimRight(out[:i], "\n") + "\n" + googleBlock + strings.TrimLeft(out[j+len(googleBlockEnd):], "\n")
		placed = true
	}
	// Cloud DNS forwards google.internal too (a VM's search domain,
	// internalZones): the google.internal block takes its place, answering
	// as Cloud DNS does (googleInternal), since CoreDNS loads no Corefile
	// that serves a zone twice (CorefileWithDNS, #2507).
	out = withoutDNSBlock(out, "google.internal.")
	var b strings.Builder
	done := false
	for _, l := range strings.SplitAfter(out, "\n") {
		trim := strings.TrimRight(l, "\n")
		if strings.HasSuffix(trim, googleTag) {
			continue
		}
		b.WriteString(l)
		if !done && mainBlock.MatchString(trim) {
			for _, t := range googleTemplate {
				b.WriteString("    " + t + " " + googleTag + "\n")
			}
			done = true
		}
	}
	if !done {
		return "", fmt.Errorf("the Corefile has no main server block (.:53)")
	}
	// Without Root's lines (CorefileWithDNS), the main block answers the
	// local names itself.
	out = withLocalNames(b.String(), !strings.Contains(b.String(), rootTag))
	out = noUpstreamHealthCheck(out)
	if placed {
		return strings.TrimRight(out, "\n") + "\n", nil
	}
	return strings.TrimRight(out, "\n") + "\n" + googleBlock, nil
}

// SetGoogleDNS gives the CoreDNS of kubeconfig's cluster the google.internal
// block and the template (CorefileWithGoogle), and reports whether the
// Corefile changed. A changed Corefile restarts CoreDNS, so its pods
// answer from the new one at once rather than at their reload plugin's
// next check (up to 45 seconds): a pod that starts meanwhile, Pub/Sub's
// gcloud emulator among them, asks for the metadata server as it starts.
//
// It returns once the restart has rolled out: the old pods, which forward
// metadata.google.internal upstream, are out of the DNS Service until then,
// and up installs the components only after it returns. Without the wait
// a component's first pod asked an old one and looked Google's name up
// (main run 49052439799, managedkafka 7/11: 2 metadata.google.internal
// lookups during up, #2641); CoreDNS's Deployment was Available all along,
// which is all WaitClusterDNS asks.
func SetGoogleDNS(ctx context.Context, r Runner, kubeconfig string) (bool, error) {
	if r == nil {
		r = execRunner{}
	}
	kc := []string{"--kubeconfig", kubeconfig, "-n", "kube-system"}
	out, err := r.Run(ctx, "kubectl", append(kc, "get", "configmap", "coredns", "-o", "json")...)
	if err != nil {
		return false, fmt.Errorf("read CoreDNS's Corefile: %w", err)
	}
	var cm struct {
		Data map[string]string `json:"data"`
	}
	if err := json.Unmarshal([]byte(out), &cm); err != nil {
		return false, fmt.Errorf("read CoreDNS's Corefile: %w", err)
	}
	cur, ok := cm.Data["Corefile"]
	if !ok {
		return false, fmt.Errorf("CoreDNS's ConfigMap has no Corefile")
	}
	next, err := CorefileWithGoogle(cur)
	if err != nil {
		return false, err
	}
	if next == cur {
		return false, nil
	}
	patch, _ := json.Marshal(map[string]any{"data": map[string]string{"Corefile": next}})
	if _, err := r.Run(ctx, "kubectl", append(kc, "patch", "configmap", "coredns", "--type", "merge", "-p", string(patch))...); err != nil {
		return false, fmt.Errorf("write CoreDNS's Corefile: %w", err)
	}
	if _, err := r.Run(ctx, "kubectl", append(kc, "rollout", "restart", "deployment", "coredns")...); err != nil {
		return true, fmt.Errorf("restart CoreDNS: %w", err)
	}
	if out, err := r.Run(ctx, "kubectl", append(kc, "rollout", "status", "deployment", "coredns", "--timeout="+googleDNSRollout)...); err != nil {
		return true, fmt.Errorf("CoreDNS's restart did not roll out within %s: %w %s", googleDNSRollout, err, strings.TrimSpace(out))
	}
	return true, nil
}

// googleDNSRollout bounds SetGoogleDNS's wait for CoreDNS's new pods: two
// small pods on a node that already runs their image.
const googleDNSRollout = "3m"

// MetadataNodeScript is the shell script that makes a kind node of the
// instance's cluster serve the metadata server at 169.254.169.254:80, as a
// GKE node does for its pods (#2641): the address on the node's loopback,
// and a nat chain, CLOUDBURROW-METADATA, first in PREROUTING (the pods)
// and OUTPUT (the node and host-network pods), that sends its port 80 to
// $1, the address and port this machine's metadata server is reached at
// from the node. Re-running it replaces the chain.
//
// It first installs and runs the node's hold (metadataHoldScript, #2687),
// and makes the hold a systemd unit of the node that containerd and the
// kubelet require and start after. A node that restarts (the instance's
// stop and up, Docker restarting, the host rebooting) loses its
// addresses and iptables rules, and its kubelet starts its pods again at
// once, seconds before `up` runs this script again: in that window a pod
// that dialled 169.254.169.254 left the node for Google's metadata server
// (on a Linux host on Compute Engine, the real one). With the unit, the
// address is on the node, and refused there, before any pod can run; the
// destination is not kept, since the next up's may differ (a relay's
// port), and up points the address at it again.
const MetadataNodeScript = `set -e
mkdir -p /etc/cloudburrow /etc/systemd/system/containerd.service.requires /etc/systemd/system/kubelet.service.requires
cat > ` + metadataHoldPath + ` <<'CLOUDBURROW_EOF'
` + metadataHoldScript + `CLOUDBURROW_EOF
cat > /etc/systemd/system/` + metadataHoldUnit + ` <<'CLOUDBURROW_EOF'
` + metadataHoldUnitFile + `CLOUDBURROW_EOF
for u in containerd kubelet; do
  ln -sf ../` + metadataHoldUnit + ` /etc/systemd/system/$u.service.requires/` + metadataHoldUnit + `
done
sh ` + metadataHoldPath + `
iptables -t nat -N CLOUDBURROW-METADATA 2>/dev/null || iptables -t nat -F CLOUDBURROW-METADATA
iptables -t nat -A CLOUDBURROW-METADATA -d ` + MetadataIP + `/32 -p tcp --dport 80 -j DNAT --to-destination "$1"
for c in PREROUTING OUTPUT; do
  iptables -t nat -C "$c" -j CLOUDBURROW-METADATA 2>/dev/null || iptables -t nat -I "$c" 1 -j CLOUDBURROW-METADATA
done
`

// The node's hold of the metadata address (#2687): the script, and the
// systemd unit that runs it as the node boots.
const (
	metadataHoldPath = "/etc/cloudburrow/metadata-hold.sh"
	metadataHoldUnit = "cloudburrow-metadata-hold.service"
)

// metadataHoldScript puts 169.254.169.254 on the node's loopback, so a
// packet for it stays on the node, and refuses, in the filter table's
// CLOUDBURROW-METADATA-HOLD chain (first in INPUT, FORWARD and OUTPUT),
// every new connection to the address that the nat chain did not send
// elsewhere: all of them until up adds the nat chain, and afterwards
// those to a port other than 80. A reply is never NEW, and a connection
// the nat chain sent on no longer has the address as its destination
// there, so the chain stays in place once up has run.
const metadataHoldScript = `set -e
ip -4 addr show dev lo | grep -q ' ` + MetadataIP + `/32 ' || ip addr add ` + MetadataIP + `/32 dev lo
iptables -N CLOUDBURROW-METADATA-HOLD 2>/dev/null || iptables -F CLOUDBURROW-METADATA-HOLD
iptables -A CLOUDBURROW-METADATA-HOLD -d ` + MetadataIP + `/32 -p tcp -m conntrack --ctstate NEW -j REJECT --reject-with tcp-reset
iptables -A CLOUDBURROW-METADATA-HOLD -d ` + MetadataIP + `/32 -m conntrack --ctstate NEW -j REJECT
for c in INPUT FORWARD OUTPUT; do
  iptables -C "$c" -j CLOUDBURROW-METADATA-HOLD 2>/dev/null || iptables -I "$c" 1 -j CLOUDBURROW-METADATA-HOLD
done
`

// metadataHoldUnitFile runs the hold before containerd and the kubelet
// start, so before any pod (or its sandbox) exists; both require it, so a
// hold that failed starts neither, rather than pods without it. The unit
// leaves the default dependencies off to run as early as the root file
// system allows.
const metadataHoldUnitFile = `[Unit]
Description=CloudBurrow: hold ` + MetadataIP + ` on the node until up serves the metadata server there (#2687)
DefaultDependencies=no
After=local-fs.target
Before=containerd.service kubelet.service

[Service]
Type=oneshot
RemainAfterExit=yes
ExecStart=/bin/sh ` + metadataHoldPath + `

[Install]
RequiredBy=containerd.service kubelet.service
`
