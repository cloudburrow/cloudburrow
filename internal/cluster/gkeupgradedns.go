package cluster

import (
	"context"
	"errors"
	"strings"
)

// A Kubernetes Engine cluster's Corefile and kubeadm's upgrade (main run
// 49135698956, Landing 208, TestGKEServedUpgradeThroughTheBrowser: "[ERROR
// CoreDNSUnsupportedPlugins]: CoreDNS cannot migrate the following plugins:
// Plugin "template" is unsupported by this migration tool in 1.13.2 ...").
//
// kubeadm upgrade apply migrates CoreDNS's Corefile to the new CoreDNS
// version with corefile-migration, which knows only a set of plugins
// (errors, log, health, ready, autopath, kubernetes, k8s_external,
// prometheus, forward, cache, loop, reload, loadbalance, hosts, rewrite,
// transfer) and not template, which the cluster's googleapis.com and
// google.internal answers are (gkeGoogleAPIs, #2689). Its preflight then
// fails the upgrade; with that check ignored, its addon phase keeps the
// Corefile but also keeps the old CoreDNS Deployment, so CoreDNS would
// never be upgraded. On GKE a control-plane upgrade never fails on the
// cluster's DNS configuration, and its DNS moves to the new version.
//
// So kubeadm's two steps that read the Corefile, its preflight and its
// addon phase, see the cluster's Corefile with the gkeGoogleAPIs lines
// held: replaced by heldGoogleAPIs, rewrite rules and a hosts block that
// kubeadm can migrate and that answer every name as the template lines
// do (the relay's names, the metadata server's, NXDOMAIN for the rest),
// so no Google name reaches the node's resolver meanwhile. After
// each step the lines come back as they were (on the Corefile kubeadm
// migrated, after the addon phase), and CoreDNS's pods are marked so
// that they load it at once (patchCorefile).

// heldNXDomain is a name in the cluster's own zone that its CoreDNS's
// kubernetes plugin answers NXDOMAIN (no such namespace), so a name
// rewritten to it is answered NXDOMAIN, never forwarded.
const heldNXDomain = "nxdomain.cloudburrow-held.svc.cluster.local"

// heldGoogleAPIsName is every googleapis.com and google.internal name.
const heldGoogleAPIsName = `(?i)^(.+\.)?(googleapis\.com|google\.internal)\.?$`

// heldMetadataName is the metadata server's name, any case, absolute or
// not: the name gkeGoogleAPIs answers with MetadataIP.
const heldMetadataName = `(?i)^metadata\.google\.internal\.?$`

// heldHostsLine starts the held hosts block, which answers the metadata
// server's name alone (its zone; /etc/hosts's own names are outside it).
const heldHostsLine = `hosts /etc/hosts metadata.google.internal {`

// heldGoogleAPIs are the lines that stand for gkeGoogleAPIs(ip) while
// kubeadm reads the Corefile, with the same answers for A and AAAA
// queries:
//   - the names the relay answers go to the relay's Service by name, as
//     the instance's own Corefile does (GoogleAPIsRule): its cluster IP,
//     ip, and no AAAA records;
//   - metadata.google.internal is answered by a hosts block for its zone
//     alone, MetadataIP with gkeGoogleAPIs's 30 s TTL, no AAAA records
//     (the hosts plugin answers NODATA for a name it has another type
//     of). A Service cannot carry the address: the API refuses a
//     link-local address in an EndpointSlice, and an ExternalName takes
//     a DNS name. The rewrite rule before the catch-all keeps the name
//     as it is, so the catch-all leaves it to the hosts block;
//   - every other googleapis.com and google.internal name is NXDOMAIN.
//
// Without ip (the relay's Service has no address yet) gkeGoogleAPIs
// answers every googleapis.com name NXDOMAIN and leaves google.internal
// to the rest of the Corefile, and so do these lines.
func heldGoogleAPIs(ip string) []string {
	if ip == "" {
		return []string{`rewrite stop name regex ` + googleAPIsNXName + ` ` + heldNXDomain + ` answer auto`}
	}
	return []string{
		GoogleAPIsRule(GKEGoogleAPIsService + ".kube-system.svc.cluster.local"),
		`rewrite stop name regex ` + heldMetadataName + ` metadata.google.internal answer auto`,
		`rewrite stop name regex ` + heldGoogleAPIsName + ` ` + heldNXDomain + ` answer auto`,
		heldHostsLine,
		`    ` + MetadataIP + ` metadata.google.internal`,
		`    ttl 30`,
		`}`,
	}
}

// googleAPIsNXName is every googleapis.com name: what gkeGoogleAPIs("")
// answers NXDOMAIN.
const googleAPIsNXName = `(?i)^(.+\.)?googleapis\.com\.?$`

// isGoogleAPIsLine reports whether l is one of the lines withGoogleAPIs
// replaces: tagged, or a held rule whose tag a migration dropped.
func isGoogleAPIsLine(l string) bool {
	t := strings.TrimSpace(l)
	if strings.HasSuffix(t, googleAPIsTag) {
		return true
	}
	return strings.HasPrefix(t, "rewrite stop name regex ") &&
		(strings.Contains(t, " "+heldNXDomain+" ") || strings.Contains(t, " "+GKEGoogleAPIsService+".kube-system.svc.cluster.local ") ||
			strings.HasPrefix(t, "rewrite stop name regex "+heldMetadataName+" "))
}

// withGoogleAPIs is corefile with lines, each tagged, at the top of its
// main block, in place of the ones isGoogleAPIsLine finds and of the held
// hosts block (heldHostsLine to its closing brace), tagged or not.
func withGoogleAPIs(corefile string, lines []string) string {
	var b strings.Builder
	done, inHosts := false, false
	for _, l := range strings.SplitAfter(corefile, "\n") {
		trim := strings.TrimRight(l, "\n")
		t := strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(trim), googleAPIsTag))
		if inHosts {
			inHosts = t != "}"
			continue
		}
		if t == heldHostsLine {
			inHosts = true
			continue
		}
		if isGoogleAPIsLine(trim) {
			continue
		}
		b.WriteString(l)
		if !done && mainBlock.MatchString(trim) {
			for _, t := range lines {
				b.WriteString("    " + t + " " + googleAPIsTag + "\n")
			}
			done = true
		}
	}
	return b.String()
}

// holdGoogleAPIs replaces the gkeGoogleAPIs lines of Kubernetes Engine
// cluster kind's Corefile with heldGoogleAPIs, and returns what puts them
// back: gkeGoogleAPIs with the address they had, on whatever Corefile the
// cluster has then. A Corefile without them is left alone, and so is the
// instance's (its google lines are not a Kubernetes Engine cluster's).
func (g *GKE) holdGoogleAPIs(ctx context.Context, kind string) (func(context.Context) error, error) {
	r := g.runner()
	kc := g.kubeconfig(kind)
	held, ip := false, ""
	if _, err := patchCorefile(ctx, r, kc, func(cur string) (string, error) {
		if strings.Contains(cur, googleTag) || !strings.Contains(cur, googleAPIsTag) {
			return cur, nil
		}
		held, ip = true, gkeGoogleAPIsIP(cur)
		return withGoogleAPIs(cur, heldGoogleAPIs(ip)), nil
	}); err != nil {
		return nil, err
	}
	if !held {
		return func(context.Context) error { return nil }, nil
	}
	return func(ctx context.Context) error {
		_, err := patchCorefile(ctx, r, kc, func(cur string) (string, error) {
			return withGoogleAPIs(cur, gkeGoogleAPIs(ip)), nil
		})
		return err
	}, nil
}

// withGoogleAPIsHeld runs step with kind's Corefile's gkeGoogleAPIs lines
// held (holdGoogleAPIs), and puts them back whatever step returns.
func (g *GKE) withGoogleAPIsHeld(ctx context.Context, kind string, step func() error) error {
	restore, err := g.holdGoogleAPIs(ctx, kind)
	if err != nil {
		return err
	}
	err = step()
	if rerr := restore(context.WithoutCancel(ctx)); rerr != nil {
		return errors.Join(err, rerr)
	}
	return err
}
