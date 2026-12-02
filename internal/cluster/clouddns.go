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
// cluster's own resolver: its CoreDNS gets one server block per private
// zone the cluster's pods see, forwarding the zone's names to CloudBurrow's
// Cloud DNS server over TCP, each query marked with who asked (an EDNS
// Client Subnet option of the asking pod's address, or a local option
// naming the cluster). Every other name keeps CoreDNS's own path. The
// blocks sit between two marker lines of the Corefile and are rewritten
// whole; CoreDNS's reload plugin picks the new Corefile up.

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
}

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
	zones := append([]string(nil), f.Zones...)
	sort.Strings(zones)
	if len(zones) == 0 {
		return out, nil
	}
	if f.View != "" && strings.ContainsAny(f.View, " \t\n{}#\"") {
		return "", fmt.Errorf("view %q cannot be a Corefile token", f.View)
	}
	var b strings.Builder
	b.WriteString(strings.TrimRight(out, "\n"))
	b.WriteString("\n" + dnsBlockBegin + "\n")
	for _, z := range zones {
		if !zoneToken.MatchString(z) {
			return "", fmt.Errorf("zone %q cannot be a Corefile server block", z)
		}
		fmt.Fprintf(&b, "%s:53 {\n", strings.TrimSuffix(z, "."))
		if f.View != "" {
			fmt.Fprintf(&b, "    rewrite edns0 local set %s %s\n", dnsViewOption, f.View)
		} else {
			b.WriteString("    rewrite edns0 subnet set 32 128\n")
		}
		fmt.Fprintf(&b, "    forward . %s {\n        force_tcp\n    }\n}\n", f.Target)
	}
	b.WriteString(dnsBlockEnd + "\n")
	return b.String(), nil
}

// SetDNSForwards gives the cluster of kubeconfig's CoreDNS f's blocks.
// It changes nothing when they are already there.
func SetDNSForwards(ctx context.Context, r Runner, kubeconfig string, f DNSForward) error {
	if r == nil {
		r = execRunner{}
	}
	kc := []string{"--kubeconfig", kubeconfig, "-n", "kube-system"}
	out, err := r.Run(ctx, "kubectl", append(kc, "get", "configmap", "coredns", "-o", "json")...)
	if err != nil {
		return fmt.Errorf("read CoreDNS's Corefile: %w", err)
	}
	var cm struct {
		Data map[string]string `json:"data"`
	}
	if err := json.Unmarshal([]byte(out), &cm); err != nil {
		return fmt.Errorf("read CoreDNS's Corefile: %w", err)
	}
	cur, ok := cm.Data["Corefile"]
	if !ok {
		return fmt.Errorf("CoreDNS's ConfigMap has no Corefile")
	}
	next, err := CorefileWithDNS(cur, f)
	if err != nil {
		return err
	}
	if next != cur {
		patch, _ := json.Marshal(map[string]any{"data": map[string]string{"Corefile": next}})
		if _, err := r.Run(ctx, "kubectl", append(kc, "patch", "configmap", "coredns", "--type", "merge", "-p", string(patch))...); err != nil {
			return fmt.Errorf("write CoreDNS's Corefile: %w", err)
		}
	}
	sum := sha256.Sum256([]byte(next))
	digest := fmt.Sprintf("%x", sum[:8])
	if _, err := r.Run(ctx, "kubectl", append(kc, "annotate", "pods", "-l", "k8s-app=kube-dns", "--overwrite",
		dnsAnnotation+"="+digest)...); err != nil {
		return fmt.Errorf("refresh CoreDNS's Corefile: %w", err)
	}
	return nil
}

// SetDNSForwards gives the Kubernetes Engine cluster kind's CoreDNS f's
// blocks.
func (g *GKE) SetDNSForwards(ctx context.Context, kind string, f DNSForward) error {
	if !strings.HasPrefix(kind, OwnerPrefix) {
		return fmt.Errorf("%w: %q", ErrNotOwned, kind)
	}
	return SetDNSForwards(ctx, g.runner(), g.kubeconfig(kind), f)
}
