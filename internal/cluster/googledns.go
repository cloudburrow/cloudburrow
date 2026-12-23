package cluster

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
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
//     serving); or an underscore: systemd's synthetic _gateway (#2874),
//     which a Cloud SQL for MySQL server's reverse lookup of the address
//     a client came from (10.244.0.1, its pod's default gateway) returns
//     from the image's nss-myhostname, and whose forward check, dns
//     before myhostname in the image's nsswitch.conf, asked the node's
//     resolver. Every zone Cloud DNS serves the cluster is a server block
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
// third and fourth characters are not "--" (an IDN's xn--), or with an
// underscore (#2874: _gateway).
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
	`    match "(?i)^([a-z0-9_-]+\.)*[a-z0-9-]*_[a-z0-9_-]*\.$"`,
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
//
// googleAPIs, when set, is the Service every googleapis.com name is
// answered with (CorefileWithGoogleAPIs, #2689).
//
// It changes CoreDNS after, never alongside, Cloud DNS's change to it
// (changeCoreDNS, #2998).
func SetGoogleDNS(ctx context.Context, r Runner, kubeconfig, googleAPIs string) (bool, error) {
	cur, next, err := changeCoreDNS(ctx, r, kubeconfig, coreDNSChange{
		edit: func(cur string) (string, error) {
			next, err := CorefileWithGoogle(cur)
			if err != nil {
				return "", err
			}
			return CorefileWithGoogleAPIs(next, googleAPIs)
		},
		restart: func(cur, next string) bool { return next != cur },
		wait:    googleDNSRollout,
	})
	return next != cur, err
}

// googleDNSRollout bounds SetGoogleDNS's wait for CoreDNS's new pods: two
// small pods on a node that already runs their image.
const googleDNSRollout = "3m"

// MetadataNodeScript is the shell script that makes a kind node of the
// instance's cluster serve the metadata server at 169.254.169.254:80, as a
// GKE node does for its pods (#2641): the address on the node's loopback,
// and the node's metadata relay listening there (#3388), a systemd unit,
// cloudburrow-metadata-relay, that hands each connection on to $1, the
// address and port this machine's metadata server is reached at from the
// node, beginning it with a PROXY protocol version 2 header that carries
// the pod's address and the node's relay token (MetadataRelayTokenPath,
// root-only, which up copies to the node before it runs the script):
// how the metadata server tells a pod, which it names its own account,
// from a process on this machine, which it mints nothing for
// (internal/metadata's podchannel.go). Re-running it replaces the relay's
// destination and restarts it.
//
// The nat chain CLOUDBURROW-METADATA, which sent the port to $1 by address
// translation before the relay, is kept empty (an older node's rule is
// flushed): a pod's connection is delivered to the relay on the node.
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
// relay is not started with the node, since the next up's destination
// may differ (a relay's port), and only once up has started it does the
// hold let port 80 through to it.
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
for c in PREROUTING OUTPUT; do
  iptables -t nat -C "$c" -j CLOUDBURROW-METADATA 2>/dev/null || iptables -t nat -I "$c" 1 -j CLOUDBURROW-METADATA
done
test -s ` + MetadataRelayTokenPath + `
chown root:root ` + MetadataRelayTokenPath + ` 2>/dev/null || true
chmod 600 ` + MetadataRelayTokenPath + `
LISTEN=` + MetadataIP + `:80
case "${2:-}" in
  ''|80) ;;
  *[!0-9]*) echo "the legacy metadata port $2 is not a port" >&2; exit 1 ;;
  *) LISTEN="$LISTEN,` + MetadataIP + `:$2"
     iptables -C ` + metadataHoldChain + ` -d ` + MetadataIP + `/32 -p tcp --dport "$2" -j RETURN 2>/dev/null || iptables -I ` + metadataHoldChain + ` 1 -d ` + MetadataIP + `/32 -p tcp --dport "$2" -j RETURN ;;
esac
cat > ` + metadataRelayPath + ` <<'CLOUDBURROW_EOF'
` + metadataRelayScript + `CLOUDBURROW_EOF
cat > /etc/systemd/system/` + metadataRelayUnit + ` <<CLOUDBURROW_EOF
[Unit]
Description=CloudBurrow: the metadata server at ` + MetadataIP + `:80 for this node's pods (#3388)
After=network.target

[Service]
ExecStart=/usr/bin/perl ` + metadataRelayPath + ` $LISTEN $1 ` + MetadataRelayTokenPath + `
Restart=always
RestartSec=1
CLOUDBURROW_EOF
systemctl daemon-reload
systemctl restart ` + metadataRelayUnit + `
iptables -C ` + metadataHoldChain + ` -d ` + MetadataIP + `/32 -p tcp --dport 80 -j RETURN 2>/dev/null || iptables -I ` + metadataHoldChain + ` 1 -d ` + MetadataIP + `/32 -p tcp --dport 80 -j RETURN
i=0
until perl -MIO::Socket::INET -e 'exit(IO::Socket::INET->new(PeerAddr => "` + MetadataIP + `:80", Timeout => 1) ? 0 : 1)'; do
  i=$((i+1))
  if [ "$i" -ge 50 ]; then
    echo "the metadata relay is not listening at ` + MetadataIP + `:80" >&2
    systemctl status --no-pager ` + metadataRelayUnit + ` >&2 || true
    exit 1
  fi
  sleep 0.2
done
`

// ServeMetadataOnNode makes node serve the metadata server at
// 169.254.169.254:80 to its pods (MetadataNodeScript), through its relay
// to dest: it first copies tokenFile, the node's relay token, a file on
// this machine, to MetadataRelayTokenPath on the node, so the token is on
// no command line (another user's ps would show it).
//
// legacyPort, when not 0, is the metadata server's port as pods dial it
// at cloudburrow-host: the relay listens at 169.254.169.254 on it too, for
// the workloads of releases before #3388, whose account hosts up points at
// the relay (migrateLegacyAccountHosts).
func ServeMetadataOnNode(ctx context.Context, r Runner, node, dest, tokenFile string, legacyPort int) error {
	if _, _, err := net.SplitHostPort(dest); err != nil || strings.ContainsAny(dest, " \t\n'\"$`;&|<>\\") {
		return fmt.Errorf("the metadata server's address %q", dest)
	}
	if out, err := r.Run(ctx, "docker", "exec", node, "mkdir", "-p", filepath.Dir(MetadataRelayTokenPath)); err != nil {
		return fmt.Errorf("%w %s", err, strings.TrimSpace(out))
	}
	if out, err := r.Run(ctx, "docker", "cp", tokenFile, node+":"+MetadataRelayTokenPath); err != nil {
		return fmt.Errorf("copy the relay token: %w %s", err, strings.TrimSpace(out))
	}
	if legacyPort < 0 || legacyPort > 65535 {
		return fmt.Errorf("the legacy metadata port %d", legacyPort)
	}
	port := ""
	if legacyPort != 0 {
		port = strconv.Itoa(legacyPort)
	}
	if out, err := r.Run(ctx, "docker", "exec", node, "sh", "-c", MetadataNodeScript, "sh", dest, port); err != nil {
		return fmt.Errorf("%w %s", err, strings.TrimSpace(out))
	}
	return nil
}

// The node's metadata relay (#3388): its token, its program and its unit.
const (
	// MetadataRelayTokenPath is the node's relay token
	// (metadata.Credentials.NodeRelayToken), which up copies to the node
	// before it runs MetadataNodeScript.
	MetadataRelayTokenPath = "/etc/cloudburrow/metadata-relay.token"
	metadataRelayPath      = "/etc/cloudburrow/metadata-relay.pl"
	metadataRelayUnit      = "cloudburrow-metadata-relay.service"
	metadataHoldChain      = "CLOUDBURROW-METADATA-HOLD"
)

// metadataRelayScript is the relay: Perl, which every kind node image has
// (perl-base, with IO::Socket::INET and IO::Select), as it has no socat or
// netcat. It listens at its first argument; for each connection, in a
// child of its own, it dials its second, writes a PROXY protocol version
// 2 header (internal/vmrelay's: the PROXY command, TCP over IPv4, the
// pod's address and port, the address it dialled, and the token in a TLV
// of type 0xE0), and copies bytes both ways until both sides have closed.
// The token is read from the file its third argument names.
const metadataRelayScript = `use strict;
use warnings;
use IO::Socket::INET;
use IO::Select;
use Socket qw(inet_aton);

my ($listen, $dest, $tokfile) = @ARGV;
open(my $fh, '<', $tokfile) or die "read $tokfile: $!\n";
my $tok = do { local $/; <$fh> };
close $fh;
$tok =~ s/\s+\z//;
die "$tokfile is empty\n" unless length $tok;
my @srv;
for my $l (split /,/, $listen) {
	my ($lhost, $lport) = split /:/, $l;
	my $s = IO::Socket::INET->new(LocalAddr => $lhost, LocalPort => $lport, Listen => 512,
		ReuseAddr => 1, Proto => 'tcp') or die "listen $l: $!\n";
	push @srv, $s;
}
my $listeners = IO::Select->new(@srv);
$SIG{CHLD} = 'IGNORE';

sub write_all {
	my ($s, $b) = @_;
	my $off = 0;
	while ($off < length $b) {
		my $w = syswrite($s, $b, length($b) - $off, $off);
		return 0 unless $w;
		$off += $w;
	}
	return 1;
}

sub serve;
while (1) {
	for my $l ($listeners->can_read) {
		my $c = $l->accept or next;
		my $pid = fork;
		if (!defined $pid || $pid) {
			close $c;
			next;
		}
		close $_ for @srv;
		serve($c);
	}
}

sub serve {
	my ($c) = @_;
	my $src = inet_aton($c->peerhost // '');
	my $dst = inet_aton($c->sockhost // '');
	exit 0 unless defined $src && defined $dst && length($src) == 4 && length($dst) == 4;
	my $u = IO::Socket::INET->new(PeerAddr => $dest, Proto => 'tcp', Timeout => 10) or exit 0;
	my $body = $src . $dst . pack('nn', $c->peerport, $c->sockport) . pack('Cn', 0xE0, length $tok) . $tok;
	write_all($u, "\r\n\r\n\x00\r\nQUIT\n" . pack('CCn', 0x21, 0x11, length $body) . $body) or exit 0;
	my $sel = IO::Select->new($c, $u);
	while ($sel->count) {
		for my $h ($sel->can_read) {
			my $o = $h == $c ? $u : $c;
			my $n = sysread($h, my $buf, 65536);
			if (!$n) {
				$sel->remove($h);
				shutdown($o, 1);
				next;
			}
			write_all($o, $buf) or exit 0;
		}
	}
	exit 0;
}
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
//
// DNS (port 53, UDP and TCP) to the address is let through, as Google's
// metadata server answers DNS there: a Kubernetes Engine node with Cloud
// DNS serves its pods' resolver at the address (NodeDNS, the
// cloud-dns-node DaemonSet, #2350). The address is on the node's
// loopback before the chain exists, so such a packet is delivered on the
// node and never leaves it; with no server there, the node refuses it
// (port unreachable) as before. Main run 49135698956: #2689 ran the hold
// on GKE nodes too, and every pod lookup of a Cloud DNS cluster was
// refused or timed out.
const metadataHoldScript = `set -e
ip -4 addr show dev lo | grep -q ' ` + MetadataIP + `/32 ' || ip addr add ` + MetadataIP + `/32 dev lo
iptables -N CLOUDBURROW-METADATA-HOLD 2>/dev/null || iptables -F CLOUDBURROW-METADATA-HOLD
iptables -A CLOUDBURROW-METADATA-HOLD -d ` + MetadataIP + `/32 -p udp --dport 53 -j RETURN
iptables -A CLOUDBURROW-METADATA-HOLD -d ` + MetadataIP + `/32 -p tcp --dport 53 -j RETURN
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

// The Google API names (#2689): every *.googleapis.com name a pod asks the
// cluster's DNS is answered with the instance's shared Google API relay
// (internal/googlerelay), whose Service is target, rather than sent on to
// the node's resolver: the relay serves each API the instance serves and
// refuses the rest, so a client that dials one of Google's API names,
// whatever its settings, never reaches Google, on a user's machine too,
// which has no egress block. A pod's host aliases (Managed Kafka Connect's
// relay, Cloud Trace's, AlloyDB Omni's) still answer first: /etc/hosts is
// read before DNS. The two kinds of name googleTemplate answers NXDOMAIN
// keep that answer (the rewrite runs before the template, so its regexp
// leaves them out): gRPC's _grpclb._tcp lookups (a label with an
// underscore) and the names under p.googleapis.com (the label before
// googleapis.com is "p"). A zone Cloud DNS binds for the cluster
// (CorefileWithDNS) is a server block of its own and answers its names
// first, as the network's private zone does on Google.

// googleAPIsTag ends the main block's googleAPIsRule line (and a
// Kubernetes Engine cluster's gkeGoogleAPIs lines). It must not contain
// googleTag, which CorefileWithDNS looks for to tell the instance's
// Corefile from a Kubernetes Engine cluster's.
const googleAPIsTag = "# cloudburrow-apis"

// googleAPIsName is the rule's regexp: one or more labels of letters,
// digits and hyphens, the last not "p", then googleapis.com. It has no
// space or brace, which the Corefile's lexer would split it at.
const googleAPIsName = `(?i)^([a-z0-9-]+\.)*([a-oq-z0-9-]|[a-z0-9-][a-z0-9-]+)\.googleapis\.com\.?$`

// GoogleAPIsRule is the CoreDNS rule that answers every googleapis.com
// name with target's address (a Service's name), the answer's name the
// one asked.
func GoogleAPIsRule(target string) string {
	return `rewrite stop name regex ` + googleAPIsName + ` ` + target + ` answer auto`
}

// CorefileWithGoogleAPIs is corefile with the main block's GoogleAPIsRule
// for target, replacing the one it has (none when target is ""). The rule
// follows the main block's google and local lines, where neither
// CorefileWithGoogle nor CorefileWithDNS moves it: a Corefile that has it
// comes back unchanged.
func CorefileWithGoogleAPIs(corefile, target string) (string, error) {
	var b strings.Builder
	done := target == ""
	pending := false
	for _, l := range strings.SplitAfter(corefile, "\n") {
		trim := strings.TrimRight(l, "\n")
		if strings.HasSuffix(trim, googleAPIsTag) {
			continue
		}
		if pending && !strings.HasSuffix(trim, googleTag) && !strings.HasSuffix(trim, localTag) {
			b.WriteString("    " + GoogleAPIsRule(target) + " " + googleAPIsTag + "\n")
			pending, done = false, true
		}
		b.WriteString(l)
		if !done && mainBlock.MatchString(trim) {
			pending = true
		}
	}
	if !done {
		return "", fmt.Errorf("the Corefile has no main server block (.:53)")
	}
	return b.String(), nil
}

// PrivateGoogleAccessIPs are the addresses of private.googleapis.com
// (199.36.153.8/30) and restricted.googleapis.com (199.36.153.4/30), which
// a Private Google Access private zone for googleapis.com answers with
// ("private.googleapis.com ... 199.36.153.8/30", "restricted.googleapis.com
// ... 199.36.153.4/30", re-read 2026-12-13:
// https://docs.cloud.google.com/vpc/docs/configure-private-google-access#domain-options).
// On Google a VM or pod that dials them reaches Google's front ends; here
// the relay's Service carries them as external IPs (kube-proxy sends a
// pod's or node's connection to one to the Service's endpoint), so they
// reach the shared relay (#2689) and never Google.
var PrivateGoogleAccessIPs = []string{
	"199.36.153.4", "199.36.153.5", "199.36.153.6", "199.36.153.7",
	"199.36.153.8", "199.36.153.9", "199.36.153.10", "199.36.153.11",
}

// gkeGoogleAPIs are the lines a Kubernetes Engine cluster's CoreDNS (and
// its node DNS server, NodeDNSCorefile) answers every googleapis.com name
// with, before the tag (#2689). The instance's relay is the instance
// cluster's Service, which these clusters' pods cannot reach; each
// cluster has a Service of its own for it (GKEGoogleAPIsManifest), whose
// cluster IP, ip, every name the rule's regexp takes is answered with
// (an A record; AAAA has no records, as the instance's Service's name has
// none). Every other googleapis.com name, gRPC's _grpclb._tcp lookups and
// the names under p.googleapis.com among them, and every name before the
// Service has its address (ip ""), is answered NXDOMAIN: never by Cloud
// DNS, which would ask public DNS, nor by the node's resolver. A zone
// Cloud DNS binds for the cluster is a server block of its own and
// answers first.
func gkeGoogleAPIs(ip string) []string {
	var out []string
	if ip != "" {
		out = append(out,
			`template IN A googleapis.com {`,
			`    match `+googleAPIsName,
			`    answer "{{ .Name }} 30 IN A `+ip+`"`,
			`    fallthrough`,
			`}`,
			`template IN AAAA googleapis.com {`,
			`    match `+googleAPIsName,
			`    rcode NOERROR`,
			`    fallthrough`,
			`}`,
			// The metadata server's name, as a GKE node's DNS answers it
			// (#2689; the nodes serve the address, GKE.ServeMetadata,
			// before these lines are written), and the rest of its zone
			// NXDOMAIN, as the instance's google.internal block does.
			`template IN A google.internal {`,
			`    match "(?i)^metadata\.google\.internal\.$"`,
			`    answer "{{ .Name }} 30 IN A `+MetadataIP+`"`,
			`    fallthrough`,
			`}`,
			`template ANY ANY google.internal {`,
			`    match "(?i)^metadata\.google\.internal\.$"`,
			`    rcode NOERROR`,
			`    fallthrough`,
			`}`,
			`template ANY ANY google.internal {`,
			`    rcode NXDOMAIN`,
			`}`)
	}
	return append(out,
		`template ANY ANY googleapis.com {`,
		`    rcode NXDOMAIN`,
		`}`)
}

// gkeGoogleAPIsIP is the relay's address in the gkeGoogleAPIs lines of
// corefile, "" when it has none.
func gkeGoogleAPIsIP(corefile string) string {
	for _, l := range strings.Split(corefile, "\n") {
		t := strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(l), googleAPIsTag))
		if rest, ok := strings.CutPrefix(t, `answer "{{ .Name }} 30 IN A `); ok {
			return strings.TrimSuffix(strings.TrimSpace(rest), `"`)
		}
	}
	return ""
}

// withGKEGoogleAPIs is corefile with gkeGoogleAPIs(ip) at the top of its
// main block, replacing the ones it has; corefile unchanged without one.
// An ip of "" keeps the address the lines it replaces had.
func withGKEGoogleAPIs(corefile, ip string) string {
	if ip == "" {
		ip = gkeGoogleAPIsIP(corefile)
	}
	return withGoogleAPIs(corefile, gkeGoogleAPIs(ip))
}

// CorefileWithGKEGoogleAPIs is a Kubernetes Engine cluster's corefile
// answering every googleapis.com name with ip, the cluster's own Service
// for the relay (GKEGoogleAPIsManifest).
func CorefileWithGKEGoogleAPIs(corefile, ip string) (string, error) {
	if net.ParseIP(ip) == nil {
		return "", fmt.Errorf("%q is not an address", ip)
	}
	if strings.Contains(corefile, googleTag) {
		return "", fmt.Errorf("the instance's Corefile, not a Kubernetes Engine cluster's")
	}
	out := withGKEGoogleAPIs(corefile, ip)
	if !strings.Contains(out, googleAPIsTag) {
		return "", fmt.Errorf("the Corefile has no main server block (.:53)")
	}
	return out, nil
}

// GKEGoogleAPIsService is the Service, in kube-system, that a Kubernetes
// Engine cluster's pods reach the shared relay at (#2689).
const GKEGoogleAPIsService = "cloudburrow-googleapis"

// GoogleAPIsServicePorts are the relay's Service's ports: HTTPS's, which
// every client of a Google API name dials, and HTTP's, which a Private
// Google Access address also answers on Google (here the relay, which
// speaks TLS only, so a plain-HTTP request fails locally).
var GoogleAPIsServicePorts = []int{443, 80}

// GKEGoogleAPIsManifest is a Kubernetes Engine cluster's selector-less
// Service for the relay and its EndpointSlice: ports 443 and 80, and the
// Private Google Access addresses as external IPs, all to address:port,
// the relay as the cluster's nodes reach this machine.
func GKEGoogleAPIsManifest(address string, port int) string {
	var svc, eps strings.Builder
	for _, p := range GoogleAPIsServicePorts {
		fmt.Fprintf(&svc, "    - name: p%d\n      port: %d\n      targetPort: %d\n      protocol: TCP\n", p, p, port)
		fmt.Fprintf(&eps, "  - name: p%d\n    port: %d\n    protocol: TCP\n", p, port)
	}
	return fmt.Sprintf(`apiVersion: v1
kind: Service
metadata:
  name: %[1]s
  namespace: kube-system
  labels:
    cloudburrow.dev/owned: "true"
spec:
  externalIPs: [%[2]s]
  ports:
%[3]s---
apiVersion: discovery.k8s.io/v1
kind: EndpointSlice
metadata:
  name: %[1]s
  namespace: kube-system
  labels:
    kubernetes.io/service-name: %[1]s
    endpointslice.kubernetes.io/managed-by: cloudburrow.dev
    cloudburrow.dev/owned: "true"
addressType: IPv4
endpoints:
  - addresses: [%[4]q]
ports:
%[5]s`, GKEGoogleAPIsService, quotedList(PrivateGoogleAccessIPs), svc.String(), address, eps.String())
}

// quotedList is ss as a YAML flow sequence's items.
func quotedList(ss []string) string {
	q := make([]string, len(ss))
	for i, s := range ss {
		q[i] = strconv.Quote(s)
	}
	return strings.Join(q, ", ")
}

// SetGoogleAPIs gives Kubernetes Engine cluster kind's pods the shared
// relay (#2689), which its nodes reach at address:port: the cluster's
// Service for it (GKEGoogleAPIsManifest), and its CoreDNS's and its node
// DNS server's answer for every googleapis.com name, the Service's
// cluster IP. It returns that IP.
func (g *GKE) SetGoogleAPIs(ctx context.Context, kind, address string, port int) (string, error) {
	if !strings.HasPrefix(kind, OwnerPrefix) {
		return "", fmt.Errorf("%w: %q", ErrNotOwned, kind)
	}
	if net.ParseIP(address) == nil || port <= 0 {
		return "", fmt.Errorf("the relay's address %q:%d", address, port)
	}
	r := g.runner()
	kc := g.kubeconfig(kind)
	file := filepath.Join(g.Dir, kind, GKEGoogleAPIsService+".yaml")
	if err := os.WriteFile(file, []byte(GKEGoogleAPIsManifest(address, port)), 0o600); err != nil {
		return "", err
	}
	kcs := []string{"--kubeconfig", kc, "-n", "kube-system"}
	if _, err := r.Run(ctx, "kubectl", append(kcs, "apply", "-f", file)...); err != nil {
		return "", fmt.Errorf("apply the relay's Service: %w", err)
	}
	out, err := r.Run(ctx, "kubectl", append(kcs, "get", "service", GKEGoogleAPIsService, "-o", "jsonpath={.spec.clusterIP}")...)
	ip := strings.TrimSpace(out)
	if err != nil || net.ParseIP(ip) == nil {
		return "", errors.Join(fmt.Errorf("read the relay's Service's cluster IP %q", ip), err)
	}
	if _, _, err := changeCoreDNS(ctx, r, kc, coreDNSChange{
		edit:    func(cur string) (string, error) { return CorefileWithGKEGoogleAPIs(cur, ip) },
		mark:    true,
		restart: firstWriteRestarts,
		wait:    dnsForwardsRollout,
	}); err != nil {
		return "", err
	}
	if err := g.setNodeDNSGoogleAPIs(ctx, kind, ip); err != nil {
		return "", err
	}
	return ip, nil
}

// setNodeDNSGoogleAPIs gives cluster kind's node DNS server and NodeLocal
// DNSCache (#2862) ip as every googleapis.com name's answer, and saves it
// once both are applied. Both are applied on every call, the address
// changed or not: a call that failed after the address was saved, its
// cache's manifest overwritten by a concurrent apply ("no objects passed
// to apply"), left the cache answering NXDOMAIN while the record said it
// had the address, and the retry changed nothing (main run 49184785455,
// TestGKEUpgradeMasterThenNodePool). The caller calls it again until it
// succeeds. A cluster with no NodeDNS is left alone.
func (g *GKE) setNodeDNSGoogleAPIs(ctx context.Context, kind, ip string) error {
	defer g.lockNodeDNS(kind)()
	d, ok := g.nodeDNS(kind)
	if !ok {
		return nil
	}
	d.GoogleAPIs = ip
	if err := g.applyNodeDNSServer(ctx, kind, d); err != nil {
		return err
	}
	// NodeLocal DNSCache answers them too (#2862).
	if err := g.applyNodeLocalDNS(ctx, kind, d); err != nil {
		return err
	}
	b, _ := json.Marshal(d)
	return os.WriteFile(g.nodeDNSFile(kind), b, 0o600)
}
