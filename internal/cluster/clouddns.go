package cluster

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strings"
)

// Cloud DNS's private zones (#2350) reach a cluster's pods through the
// cluster's own resolver: its CoreDNS forwards to CloudBurrow's Cloud DNS
// server over TCP, each query marked with who asked (an EDNS Client
// Subnet option of the asking pod's address, or a local option naming the
// cluster).
//
// The instance's cluster, whose pods are the VMs, and every Kubernetes
// Engine cluster send every name their kubernetes plugin does not answer
// to Cloud DNS first (Root), as a VM's metadata server and a GKE pod's
// resolver are Cloud DNS itself; the node's resolver is asked only when
// Cloud DNS answers REFUSED (forwardViewTo). The instance's Corefile
// then holds no block of a zone and does not change when a zone is made,
// bound or deleted (#2986): kind runs two CoreDNS pods, each loading a
// rewritten Corefile on its own a few seconds apart, and with one block
// per zone a VM's queries for a zone just made alternated between the
// pod that had loaded the zone's block (the zone's answer) and the one
// that had not (the main block's NXDOMAIN for .internal, the node's
// resolver for any other name): TestCloudDNSRound3FromVMs2350, main run
// 49494834870, "weighted round robin from the VM: NXDOMAIN" right after
// the right answer. A done change is answered from the zone by every pod
// at once.
//
// A Kubernetes Engine cluster's Corefile still gets one block per zone
// its pods see (Zones); the blocks sit between two marker lines of the
// Corefile and are rewritten whole, and CoreDNS's reload plugin picks the
// new Corefile up.

const (
	dnsBlockBegin = "# cloudburrow cloud dns: begin"
	dnsBlockEnd   = "# cloudburrow cloud dns: end"
	// dnsViewOption is internal/service/dns.ViewOption.
	dnsViewOption = "0xffee"
	// dnsAnnotation is set on CoreDNS's pods to the Corefile's digest, so
	// the kubelet refreshes their ConfigMap volume at once rather than at
	// its next periodic sync.
	dnsAnnotation = "cloudburrow.dev/clouddns-corefile"
)

// DNSForward is what a cluster's CoreDNS forwards to Cloud DNS.
type DNSForward struct {
	// Zones are the zones' DNS names, absolute.
	Zones []string
	// Target is Cloud DNS's server as the cluster's pods reach it, IP:port.
	Target string
	// View, when set, marks each query with it as an EDNS local option;
	// empty marks each with the asking pod's address (EDNS Client Subnet).
	View string
	// Root forwards every name to Cloud DNS first, as a server policy's
	// alternative name servers take all of a network's queries: the main
	// server block's forward asks Target, then the node's resolver.
	Root bool
	// Sealed are the zones of Zones (absolute) whose names never leave
	// the VPC on Google (internal/service/dns, LocalNXDomain: Compute
	// Engine's c.PROJECT.internal and google.internal, RFC 1918's reverse
	// zones, a private zone under .internal): their blocks ask Cloud DNS
	// alone, never the node's resolver (#2839). Cloud DNS answers every
	// such name itself (NXDOMAIN when nothing holds it), so the node's
	// resolver was reached only when the exchange with Cloud DNS failed:
	// across an instance's restart, before CloudBurrow's Cloud DNS server
	// listened again, a Compute Engine guest's search walk
	// (cloudburrow-host.cloudburrow.svc.cluster.local.ZONE.c.PROJECT.internal)
	// went to public DNS, whose answer the guest then dialled (main run
	// 49123174743, computevms 1/12: 75 such lookups and 46 connections to
	// the kind egress block's sink). On Google the metadata server answers
	// these names itself (compute/docs/internal-dns); here a failed
	// exchange is SERVFAIL, which a resolver's search walk goes past.
	Sealed []string
}

// sealedForward is the forward of a Sealed zone's block, open for the
// caller's closing brace like forwardTo's: Cloud DNS alone, over TCP.
func sealedForward(indent, target string) string {
	return fmt.Sprintf("%sforward . %s {\n%s    force_tcp\n%s    max_fails 0\n", indent, target, indent, indent)
}

// rootTag ends each line of the main server block that Root changes or
// adds, so the next rewrite can undo it.
const rootTag = "# cloudburrow-clouddns"

// mainForward is the main server block's forward line, as kind writes it.
var mainForward = regexp.MustCompile(`^(\s*)forward \. /etc/resolv\.conf \{\s*$`)

// forwardTo is the forward directive of a Cloud DNS block: Cloud DNS
// first, over TCP, then the node's resolver only when Cloud DNS answers
// REFUSED, a name none of its zones, policies or rules answers for that
// pod (forwardViewTo), for the instance's cluster as for a Kubernetes
// Engine cluster's. A failed exchange with Cloud DNS is never sent on to
// the node's resolver: the instance's cluster's forward to Cloud DNS was
// "policy sequential" with the node's resolver, and Cloud DNS closed the
// connection of a name it did not answer, so a connection cut for any
// other reason sent a private zone's name to public DNS too.
func forwardTo(indent, target, tag string) string {
	t := ""
	if tag != "" {
		t = " " + tag
	}
	return forwardViewTo(indent, target, "/etc/resolv.conf", t)
}

// forwardViewTo is a Kubernetes Engine cluster's Cloud DNS forward, open
// for the caller's lines and closing brace like forwardTo's: Cloud DNS
// alone, over TCP, and the node's resolver (resolvConf) in a second
// forward that CoreDNS reaches only through next REFUSED, the answer
// Cloud DNS gives a query marked with a cluster's view that nothing of
// its answers (internal/service/dns, resolver.go). A query whose exchange
// with Cloud DNS fails (a connection CoreDNS's reload of a changed
// Corefile cut, a timeout) is retried against Cloud DNS until forward's
// deadline and is at worst SERVFAIL; with Cloud DNS and the node's
// resolver in one forward under policy sequential it went on to the
// node's resolver, and a name of a zone bound to the cluster got public
// DNS's answer while the cluster's CoreDNS reloaded the Corefile a
// rebinding of another zone wrote (TestGKEPodsResolveCloudDNSPrivateZones2350,
// main run 47593152474: "the cluster's own zone after the rebinding:
// 198.18.0.1"). Google's resolver answers a bound zone's names from the
// zone throughout. Needs CoreDNS 1.12.0's next (every served Kubernetes
// Engine version's CoreDNS has it, components.GKENodeImages).
//
// The node's resolver is asked with max_fails 0 too (#2765): it is the
// forward's one upstream, which forward asks even when it is marked down,
// so its health check (a ". IN NS" query every half second after any
// failed exchange, until one is answered) decides nothing, and each such
// query leaves the machine (noUpstreamHealthCheck).
func forwardViewTo(indent, target, resolvConf, t string) string {
	return fmt.Sprintf("%sforward . %s {%s\n%s    force_tcp%s\n%s    max_fails 0%s\n%s    next REFUSED%s\n%s}%s\n%sforward . %s {%s\n%s    max_fails 0%s\n",
		indent, target, t, indent, t, indent, t, indent, t, indent, t, indent, resolvConf, t, indent, t)
}

func rewriteLine(indent string, f DNSForward, tag string) string {
	t := ""
	if tag != "" {
		t = " " + tag
	}
	if f.View != "" {
		return fmt.Sprintf("%srewrite edns0 local set %s %s%s\n", indent, dnsViewOption, f.View, t)
	}
	return fmt.Sprintf("%srewrite edns0 subnet set 32 128%s\n", indent, t)
}

// withRoot undoes a previous Root change of the main block and, when f
// asks, makes it again.
func withRoot(corefile string, f DNSForward) string {
	lines := strings.SplitAfter(corefile, "\n")
	var b strings.Builder
	for _, l := range lines {
		trim := strings.TrimRight(l, "\n")
		if strings.HasSuffix(trim, rootTag) {
			if i := strings.Index(trim, "forward . "); i >= 0 && strings.Contains(trim, "/etc/resolv.conf {") {
				b.WriteString(trim[:i] + "forward . /etc/resolv.conf {\n")
			}
			if m := rootCache.FindStringSubmatch(trim); m != nil {
				b.WriteString(m[1] + "cache " + m[2] + "\n")
			}
			continue
		}
		b.WriteString(l)
	}
	out := b.String()
	if !f.Root {
		return out
	}
	lines = strings.SplitAfter(out, "\n")
	b.Reset()
	done, cached, cacheIndent := false, false, ""
	for _, l := range lines {
		if m := mainForward.FindStringSubmatch(strings.TrimRight(l, "\n")); m != nil && !done {
			b.WriteString(rewriteLine(m[1], f, rootTag))
			b.WriteString(forwardTo(m[1], f.Target, rootTag))
			done = true
			continue
		}
		trim := strings.TrimRight(l, "\n")
		// The instance's cluster caches none of Cloud DNS's answers
		// (#2986), as its Cloud DNS blocks never did: CoreDNS's cache is
		// keyed by the question alone, not by the asking pod's address,
		// so a VM on a network a private zone is not bound to got the
		// zone's answer another VM's query had left in the cache
		// (TestCloudDNSPrivateZonesFromVMs2350), and each pod caches its
		// own, so a name asked before a change made it
		// (TestCloudDNSRound3FromVMs2350's polls of wrr. before its record
		// set was added) stayed NXDOMAIN from one pod for up to the
		// cache's 30 seconds while the other answered the record. kind's
		// cache is "cache 30" or, from Kubernetes 1.35, a block that
		// disables both caches for cluster.local; the last disable line
		// of each kind in a block is the one CoreDNS keeps. A Kubernetes
		// Engine cluster's (view set) asks Cloud DNS as one cluster and
		// keeps its cache.
		if done && !cached && f.View == "" {
			if m := mainCache.FindStringSubmatch(trim); m != nil {
				cached = true
				fmt.Fprintf(&b, "%scache %s { %s\n%s    disable success %s\n%s    disable denial %s\n%s} %s\n", m[1], m[2], rootTag, m[1], rootTag, m[1], rootTag, m[1], rootTag)
				continue
			}
			if m := mainCacheBlock.FindStringSubmatch(trim); m != nil {
				cached, cacheIndent = true, m[1]
			}
		} else if cacheIndent != "" && trim == cacheIndent+"}" {
			fmt.Fprintf(&b, "%s    disable success %s\n%s    disable denial %s\n", cacheIndent, rootTag, cacheIndent, rootTag)
			cacheIndent = ""
		}
		b.WriteString(l)
	}
	return b.String()
}

// rootCache is the first line of the cache withRoot wrote.
var rootCache = regexp.MustCompile(`^(\s*)cache (\d+) \{ ` + rootTag + `$`)

// mainCache and mainCacheBlock are the main server block's cache line,
// as kind writes it: alone, or opening a block.
var (
	mainCache      = regexp.MustCompile(`^(\s*)cache (\d+)\s*$`)
	mainCacheBlock = regexp.MustCompile(`^(\s*)cache \d+ \{\s*$`)
)

// reloadLine is the reload plugin's line of kind's Corefile.
var reloadLine = regexp.MustCompile(`(?m)^(\s*)reload\s*$`)

// zoneToken is a Corefile server block's zone: letters, digits, hyphens,
// underscores and dots only, as a zone's DNS name has.
var zoneToken = regexp.MustCompile(`^[A-Za-z0-9_.-]+\.$`)

// CorefileWithDNS is corefile with its Cloud DNS blocks replaced by f's.
// The reload plugin checks every 2 seconds rather than 30, so a zone made
// or bound is resolvable within seconds.
func CorefileWithDNS(corefile string, f DNSForward) (string, error) {
	out := corefile
	if i := strings.Index(out, dnsBlockBegin); i >= 0 {
		j := strings.Index(out, dnsBlockEnd)
		if j < i {
			return "", fmt.Errorf("the Corefile's Cloud DNS block has no end marker")
		}
		out = strings.TrimRight(out[:i], "\n") + "\n" + strings.TrimLeft(out[j+len(dnsBlockEnd):], "\n")
	}
	out = reloadLine.ReplaceAllString(out, "${1}reload 2s 1s")
	if f.View != "" && strings.ContainsAny(f.View, " \t\n{}#\"") {
		return "", fmt.Errorf("view %q cannot be a Corefile token", f.View)
	}
	if f.Root && strings.ContainsAny(f.Target, " \t\n{}#\"") {
		return "", fmt.Errorf("target %q cannot be a Corefile token", f.Target)
	}
	out = withRoot(out, f)
	// A Kubernetes Engine cluster's Corefile (no google rewrite lines):
	// its pods never send a googleapis.com name to Cloud DNS, which would
	// ask public DNS, or to the node's resolver (#2689, gkeGoogleAPIs).
	if !strings.Contains(out, googleTag) {
		out = withGKEGoogleAPIs(out, "")
	}
	out = noUpstreamHealthCheck(out)
	// The main block answers the local names (CorefileWithGoogle) only
	// without Root, and only where the google rewrite put its lines: a
	// Kubernetes Engine cluster's Corefile has none.
	if strings.Contains(out, googleTag) {
		out = withLocalNames(out, !f.Root)
	}
	// A zone another server block of the Corefile already serves (the
	// google.internal block, CorefileWithGoogle) gets no block here:
	// CoreDNS refuses a Corefile that defines a zone twice ("cannot serve
	// dns://google.internal.:53 - it is already defined"), and its reload
	// plugin then keeps the last Corefile it could load, so no zone made
	// or bound afterwards, a peered DNS domain's among them (#2507),
	// reached the cluster's pods.
	served := servedZones(out)
	var zones []string
	for _, z := range f.Zones {
		if !served[strings.ToLower(z)] {
			zones = append(zones, z)
		}
	}
	sort.Strings(zones)
	if len(zones) == 0 {
		return out, nil
	}
	sealed := map[string]bool{}
	for _, z := range f.Sealed {
		sealed[strings.ToLower(z)] = true
	}
	var b strings.Builder
	b.WriteString(strings.TrimRight(out, "\n"))
	b.WriteString("\n" + dnsBlockBegin + "\n")
	for _, z := range zones {
		if !zoneToken.MatchString(z) {
			return "", fmt.Errorf("zone %q cannot be a Corefile server block", z)
		}
		fmt.Fprintf(&b, "%s:53 {\n", strings.TrimSuffix(z, "."))
		b.WriteString(rewriteLine("    ", f, ""))
		if sealed[strings.ToLower(z)] {
			b.WriteString(sealedForward("    ", f.Target))
		} else {
			b.WriteString(forwardTo("    ", f.Target, ""))
		}
		b.WriteString("    }\n}\n")
	}
	b.WriteString(dnsBlockEnd + "\n")
	return b.String(), nil
}

// serverBlock is a server block's first line, as kind and CorefileWithDNS
// write it: the zone, port 53 and the opening brace.
var serverBlock = regexp.MustCompile(`(?m)^([A-Za-z0-9_.-]*):53\s*\{\s*$`)

// serverBlocks is a server block's first line with one zone or more,
// each with port 53 (ReverseZonesBlock's).
var serverBlocks = regexp.MustCompile(`(?m)^((?:[A-Za-z0-9_.-]*:53\s+)*[A-Za-z0-9_.-]*:53)\s*\{\s*$`)

// servedZones are the zones of corefile's server blocks, lower case and
// absolute.
func servedZones(corefile string) map[string]bool {
	out := map[string]bool{}
	for _, m := range serverBlocks.FindAllStringSubmatch(corefile, -1) {
		for _, k := range strings.Fields(m[1]) {
			out[strings.ToLower(strings.TrimSuffix(strings.TrimSuffix(k, ":53"), "."))+"."] = true
		}
	}
	return out
}

// withoutDNSBlock is corefile without the Cloud DNS block of zone
// (absolute), the rest of the Cloud DNS blocks as they are.
func withoutDNSBlock(corefile, zone string) string {
	i := strings.Index(corefile, dnsBlockBegin)
	j := strings.Index(corefile, dnsBlockEnd)
	if i < 0 || j < i {
		return corefile
	}
	head := strings.ToLower(strings.TrimSuffix(zone, ".")) + ":53 {"
	var b strings.Builder
	skip := false
	for _, l := range strings.SplitAfter(corefile[i:j], "\n") {
		trim := strings.TrimRight(l, "\n")
		switch {
		case skip:
			skip = trim != "}"
		case strings.ToLower(trim) == head:
			skip = true
		default:
			b.WriteString(l)
		}
	}
	return corefile[:i] + b.String() + corefile[j:]
}

// SetDNSForwards gives the cluster of kubeconfig's CoreDNS f's blocks.
// It changes nothing when they are already there.
//
// The first write after the cluster is made restarts CoreDNS, as a
// Kubernetes Engine cluster's does ((*GKE).SetDNSForwards): its pods still
// check kind's Corefile every 30 seconds with up to 15 seconds' jitter,
// so for most of a minute one could send a zone's names to the node's
// resolver while the other sent them to Cloud DNS.
func SetDNSForwards(ctx context.Context, r Runner, kubeconfig string, f DNSForward) error {
	if r == nil {
		r = execRunner{}
	}
	slow, err := setDNSForwards(ctx, r, kubeconfig, f)
	if err != nil || !slow {
		return err
	}
	return restartCoreDNS(ctx, r, kubeconfig)
}

// InstanceDNSForward is what the instance's cluster's CoreDNS forwards to
// Cloud DNS at target: every name its kubernetes plugin does not answer,
// first (Root), with the asking pod's address, so the Corefile is the
// same whatever zones exist (#2986). Of zones (the zones Cloud DNS serves
// the cluster), only those whose names the main block answers itself,
// before its forward, get a block of their own, since only through it are
// they reached:
//   - a zone at or under googleapis.com: the google template's NXDOMAIN
//     for p.googleapis.com and the rewrite to the Google API relay
//     (CorefileWithGoogle, CorefileWithGoogleAPIs), so Private Service
//     Connect's p.googleapis.com among them;
//   - a zone at or under one of own, the domains of the rules the caller
//     put in the main block (cmd/cloudburrow's Managed Service for Apache
//     Kafka rule rewrites every *.managedkafka.PROJECT.cloud.goog name to
//     the cloudburrow-host Service, own "cloud.goog."): without its block,
//     a VM on a cluster's connected subnet got that Service's cluster IP
//     for the bootstrap name rather than the subnet's endpoint address
//     Cloud DNS answers it (#2989, TestManagedKafkaFromVMs).
func InstanceDNSForward(target string, zones []string, own ...string) DNSForward {
	domains := append([]string{"googleapis.com."}, own...)
	var blocks []string
	for _, z := range zones {
		l := strings.ToLower(z)
		for _, d := range domains {
			if d = strings.ToLower(d); l == d || strings.HasSuffix(l, "."+d) {
				blocks = append(blocks, z)
				break
			}
		}
	}
	return DNSForward{Target: target, Root: true, Zones: blocks}
}

// setDNSForwards is SetDNSForwards, and whether the Corefile it replaced
// still had kind's plain reload line: CoreDNS then checks the file every
// 30 seconds with up to 15 seconds' jitter, so each pod takes up to 45
// seconds, each on its own, to load f's blocks.
func setDNSForwards(ctx context.Context, r Runner, kubeconfig string, f DNSForward) (bool, error) {
	return patchCorefile(ctx, r, kubeconfig, func(cur string) (string, error) { return CorefileWithDNS(cur, f) })
}

// patchCorefile writes edit's Corefile for the cluster of kubeconfig's
// CoreDNS, when it differs, and marks CoreDNS's pods with its digest. It
// returns whether the Corefile it replaced still had kind's plain reload
// line (setDNSForwards).
func patchCorefile(ctx context.Context, r Runner, kubeconfig string, edit func(string) (string, error)) (bool, error) {
	if r == nil {
		r = execRunner{}
	}
	kc := []string{"--kubeconfig", kubeconfig, "-n", "kube-system"}
	out, err := r.Run(ctx, "kubectl", append(kc, "get", "configmap", "coredns", "-o", "json", "--request-timeout=30s")...)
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
	next, err := edit(cur)
	if err != nil {
		return false, err
	}
	if next != cur {
		patch, _ := json.Marshal(map[string]any{"data": map[string]string{"Corefile": next}})
		if _, err := r.Run(ctx, "kubectl", append(kc, "patch", "configmap", "coredns", "--type", "merge", "-p", string(patch))...); err != nil {
			return false, fmt.Errorf("write CoreDNS's Corefile: %w", err)
		}
	}
	sum := sha256.Sum256([]byte(next))
	digest := fmt.Sprintf("%x", sum[:8])
	if _, err := r.Run(ctx, "kubectl", append(kc, "annotate", "pods", "-l", "k8s-app=kube-dns", "--overwrite",
		dnsAnnotation+"="+digest)...); err != nil {
		return false, fmt.Errorf("refresh CoreDNS's Corefile: %w", err)
	}
	return reloadLine.MatchString(cur), nil
}

// SetDNSForwards gives the Kubernetes Engine cluster kind's CoreDNS f's
// blocks.
func (g *GKE) SetDNSForwards(ctx context.Context, kind string, f DNSForward) error {
	if !strings.HasPrefix(kind, OwnerPrefix) {
		return fmt.Errorf("%w: %q", ErrNotOwned, kind)
	}
	r := g.runner()
	kc := g.kubeconfig(kind)
	slow, err := setDNSForwards(ctx, r, kc, f)
	if err != nil || !slow {
		return err
	}
	// The first write after the cluster is made: its CoreDNS pods still
	// check the Corefile every 30 seconds (up to 45 with the jitter),
	// so one could answer from kubeadm's Corefile, every name to the
	// node's resolver, for most of a minute after a zone is bound
	// (TestGKEPodsResolveCloudDNSPrivateZones2350, main run 47593152474:
	// "the cluster's own zone after the rebinding: 198.18.0.1", while
	// the other pod had loaded the zone's block). Restarted, they load
	// the new Corefile, which checks every 2 seconds, at once.
	return restartCoreDNS(ctx, r, kc)
}

// restartCoreDNS restarts the CoreDNS of the cluster of kubeconfig and
// waits for it.
func restartCoreDNS(ctx context.Context, r Runner, kubeconfig string) error {
	kcs := []string{"--kubeconfig", kubeconfig, "-n", "kube-system"}
	if _, err := r.Run(ctx, "kubectl", append(kcs, "rollout", "restart", "deployment", "coredns")...); err != nil {
		return fmt.Errorf("restart CoreDNS: %w", err)
	}
	if _, err := r.Run(ctx, "kubectl", append(kcs, "rollout", "status", "deployment", "coredns", "--timeout=25s")...); err != nil {
		return fmt.Errorf("restart CoreDNS: %w", err)
	}
	return nil
}
