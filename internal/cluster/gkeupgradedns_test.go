package cluster

import (
	"context"
	"encoding/json"
	"net"
	"regexp"
	"strings"
	"testing"
)

// Main run 49135698956 (Landing 208): kubeadm's upgrade preflight refused
// a Kubernetes Engine cluster's Corefile, "Plugin "template" is
// unsupported by this migration tool", once #2689 gave it template lines.
// kubeadm reads the Corefile with those lines held, as rewrite rules it
// can migrate, and they come back after each of its steps.

// coreDNSFake answers a cluster's CoreDNS ConfigMap reads and writes, and
// records the Corefile each other command ran with.
type coreDNSFake struct {
	corefile string
	at       map[string]string
}

func (f *coreDNSFake) answer(cmd string) (string, bool) {
	switch {
	case strings.Contains(cmd, " get configmap coredns -o json"):
		b, _ := json.Marshal(map[string]any{"data": map[string]string{"Corefile": f.corefile}})
		return string(b), true
	case strings.Contains(cmd, " annotate pods -l k8s-app=kube-dns "):
		return "", true
	case strings.Contains(cmd, " patch configmap coredns "):
		_, p, _ := strings.Cut(cmd, " -p ")
		var cm struct {
			Data map[string]string `json:"data"`
		}
		if err := json.Unmarshal([]byte(p), &cm); err == nil {
			f.corefile = cm.Data["Corefile"]
		}
		return "", true
	}
	if f.at != nil {
		f.at[cmd] = f.corefile
	}
	return "", false
}

// kindCorefileJSON is CoreDNS's ConfigMap with kind's Corefile, as
// kubectl get -o json prints it.
var kindCorefileJSON = func() string {
	b, _ := json.Marshal(map[string]any{"data": map[string]string{"Corefile": kindCorefile136}})
	return string(b)
}()

// gkeCorefile is a Kubernetes Engine cluster's Corefile with the relay's
// lines (#2689).
func gkeCorefile(t *testing.T) string {
	t.Helper()
	c, err := CorefileWithGKEGoogleAPIs(strings.Replace(kindCorefile136, "    reload\n", "    reload 2s 1s\n", 1), "10.96.44.7")
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// migratablePlugins are the plugins kubeadm's corefile-migration knows
// (github.com/coredns/corefile-migration, migration/versions.go, 1.13.0
// to 1.14.x): any other plugin fails kubeadm upgrade's preflight.
var migratablePlugins = map[string]bool{
	"errors": true, "log": true, "health": true, "ready": true, "autopath": true, "kubernetes": true,
	"k8s_external": true, "prometheus": true, "forward": true, "cache": true, "loop": true, "reload": true,
	"loadbalance": true, "hosts": true, "rewrite": true, "transfer": true,
}

// hostsOptions are the hosts plugin's named options corefile-migration
// knows (migration/plugins.go).
var hostsOptions = map[string]bool{"ttl": true, "no_reverse": true, "reload": true, "fallthrough": true}

// unmigratable is the plugins of corefile's server blocks kubeadm cannot
// migrate.
func unmigratable(corefile string) []string {
	var bad []string
	depth, plugin := 0, ""
	for _, l := range strings.Split(corefile, "\n") {
		t := strings.TrimSpace(l)
		if i := strings.Index(t, "#"); i >= 0 {
			t = strings.TrimSpace(t[:i])
		}
		if t == "" {
			continue
		}
		if depth == 1 && t != "}" {
			plugin = strings.Fields(t)[0]
			if !migratablePlugins[plugin] {
				bad = append(bad, plugin)
			}
		}
		// The hosts plugin's options corefile-migration knows: its named
		// ones and an address's line.
		if depth == 2 && plugin == "hosts" && t != "}" {
			o := strings.Fields(t)[0]
			if !hostsOptions[o] && net.ParseIP(o) == nil {
				bad = append(bad, "hosts "+o)
			}
		}
		depth += strings.Count(t, "{") - strings.Count(t, "}")
	}
	return bad
}

// TestHeldGoogleAPIsAreMigratable: the held Corefile has only plugins
// kubeadm migrates, keeps every Google name off the forward line, and the
// lines come back byte for byte, also when a migration dropped the held
// lines' tags.
func TestHeldGoogleAPIsAreMigratable(t *testing.T) {
	t.Parallel()
	orig := gkeCorefile(t)
	if bad := unmigratable(orig); len(bad) == 0 {
		t.Fatalf("the cluster's Corefile has no template lines to hold:\n%s", orig)
	}
	for _, c := range []string{orig, withGoogleAPIs(kindCorefile136, gkeGoogleAPIs(""))} {
		ip := gkeGoogleAPIsIP(c)
		held := withGoogleAPIs(c, heldGoogleAPIs(gkeGoogleAPIsIP(c)))
		if bad := unmigratable(held); len(bad) != 0 {
			t.Errorf("ip %q: the held Corefile has %q, which kubeadm cannot migrate:\n%s", ip, bad, held)
		}
		if !strings.Contains(held, " "+heldNXDomain+" answer auto "+googleAPIsTag+"\n") {
			t.Errorf("ip %q: no NXDOMAIN rule for the other Google names:\n%s", ip, held)
		}
		relay := GoogleAPIsRule(GKEGoogleAPIsService + ".kube-system.svc.cluster.local")
		if got := strings.Contains(held, relay); got != (ip != "") {
			t.Errorf("ip %q: the relay's rule held: %v:\n%s", ip, got, held)
		}
		// Each rule is in the main block before its forward line.
		if strings.Index(held, heldNXDomain) > strings.Index(held, "forward . ") || strings.Index(held, ".:53 {") > strings.Index(held, heldNXDomain) {
			t.Errorf("ip %q: the held rules are not in the main block before forward:\n%s", ip, held)
		}
		if back := withGoogleAPIs(held, gkeGoogleAPIs(gkeGoogleAPIsIP(c))); back != c {
			t.Errorf("ip %q: put back\n%s\nnot\n%s", ip, back, c)
		}
		untagged := strings.ReplaceAll(held, " "+googleAPIsTag, "")
		if back := withGoogleAPIs(untagged, gkeGoogleAPIs(gkeGoogleAPIsIP(c))); back != c {
			t.Errorf("ip %q: put back from untagged held lines\n%s\nnot\n%s", ip, back, c)
		}
		// A later write (CorefileWithDNS) on a Corefile left held drops
		// the held lines too.
		if w := withGKEGoogleAPIs(held, "10.96.44.7"); strings.Contains(w, heldNXDomain) {
			t.Errorf("ip %q: withGKEGoogleAPIs kept held lines:\n%s", ip, w)
		}
	}
}

// TestUpgradeHoldsGoogleAPIsForKubeadm: kubeadm's preflight and addon
// phase see the held Corefile; every other step, and the cluster after
// the upgrade, the relay's lines.
func TestUpgradeHoldsGoogleAPIsForKubeadm(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	orig := gkeCorefile(t)
	f := &coreDNSFake{corefile: orig, at: map[string]string{}}
	calls, _ := upgradeRun(t, ctx, func(cmd string) (string, error, bool) {
		if out, ok := f.answer(cmd); ok {
			return out, nil, true
		}
		if strings.Contains(cmd, " get --raw /readyz") {
			cancel()
			return "", errStopAfterImport, true
		}
		return "", nil, false
	})
	saw := map[string]bool{}
	for _, c := range calls {
		cf, ok := f.at[c]
		if !ok {
			continue
		}
		kubeadm := strings.Contains(c, "kubeadm upgrade apply phase preflight") || strings.Contains(c, "kubeadm upgrade apply phase addon")
		if kubeadm {
			saw[c] = true
			if bad := unmigratable(cf); len(bad) != 0 || !strings.Contains(cf, heldNXDomain) {
				t.Errorf("%q ran on a Corefile with %q:\n%s", c, bad, cf)
			}
		} else if cf != orig {
			t.Errorf("%q ran on the held Corefile:\n%s", c, cf)
		}
	}
	if len(saw) != 2 {
		t.Errorf("kubeadm's preflight and addon phase not both seen: %v\n%q", saw, calls)
	}
	if f.corefile != orig {
		t.Errorf("after the upgrade the Corefile is\n%s\nnot\n%s", f.corefile, orig)
	}
}

// TestUpgradePutsGoogleAPIsBackAfterAFailedPreflight: a failed preflight
// still leaves the relay's lines in place; a Corefile without them, and
// the instance's, are never written.
func TestUpgradePutsGoogleAPIsBackAfterAFailedPreflight(t *testing.T) {
	orig := gkeCorefile(t)
	f := &coreDNSFake{corefile: orig}
	_, err := upgradeRun(t, context.Background(), func(cmd string) (string, error, bool) {
		if out, ok := f.answer(cmd); ok {
			return out, nil, true
		}
		if strings.Contains(cmd, "phase preflight") {
			return "", errStopAfterImport, true
		}
		return "", nil, false
	})
	if err == nil || f.corefile != orig {
		t.Errorf("a failed preflight: %v, Corefile\n%s", err, f.corefile)
	}
	inst, err := CorefileWithGoogle(kindCorefile136)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []string{kindCorefile136, inst} {
		f := &coreDNSFake{corefile: c}
		calls, _ := upgradeRun(t, context.Background(), func(cmd string) (string, error, bool) {
			if out, ok := f.answer(cmd); ok {
				return out, nil, true
			}
			if strings.Contains(cmd, "phase kubelet-config") {
				return "", errStopAfterImport, true
			}
			return "", nil, false
		})
		if i := indexOf(calls, "patch configmap coredns"); i >= 0 {
			t.Errorf("wrote a Corefile with no relay lines: %q", calls[i])
		}
	}
}

// dnsAnswer is how CoreDNS answers a query: "A <address>", "NODATA"
// (NOERROR, no records), "NXDOMAIN", or "next" (the Corefile's later
// plugins: kubernetes, then forward).
type dnsAnswer string

// templateAnswer is how the gkeGoogleAPIs lines' template plugins answer
// name (absolute) for qtype: each template in turn whose zone, class and
// type take the query and whose match expressions (none: every name)
// take the name answers it, with its answer or its rcode.
func templateAnswer(t *testing.T, lines []string, name, qtype string) dnsAnswer {
	t.Helper()
	type tmpl struct {
		typ, zone, answer, rcode string
		match                    []*regexp.Regexp
	}
	var all []*tmpl
	for _, l := range lines {
		f := strings.Fields(l)
		switch {
		case len(f) > 0 && f[0] == "template":
			all = append(all, &tmpl{typ: f[2], zone: f[3]})
		case len(f) > 1 && f[0] == "match":
			all[len(all)-1].match = append(all[len(all)-1].match, regexp.MustCompile(strings.Trim(f[1], `"`)))
		case len(f) > 0 && f[0] == "answer":
			all[len(all)-1].answer = f[len(f)-1]
		case len(f) > 1 && f[0] == "rcode":
			all[len(all)-1].rcode = f[1]
		}
	}
	// CoreDNS matches the zones and the expressions on the name in lower
	// case (request.Request.Name).
	name = strings.ToLower(name)
	for _, tp := range all {
		z := tp.zone + "."
		if (name != z && !strings.HasSuffix(name, "."+z)) || (tp.typ != "ANY" && tp.typ != qtype) {
			continue
		}
		ok := len(tp.match) == 0
		for _, re := range tp.match {
			ok = ok || re.MatchString(name)
		}
		if !ok {
			continue
		}
		switch {
		case tp.answer != "":
			return dnsAnswer("A " + strings.TrimSuffix(tp.answer, `"`))
		case tp.rcode == "NXDOMAIN":
			return "NXDOMAIN"
		default:
			return "NODATA"
		}
	}
	return "next"
}

// heldAnswer is how the heldGoogleAPIs lines answer name (absolute) for
// qtype, A or AAAA: the first rewrite rule whose regexp takes the name
// renames it (stop); then the hosts block, for a name of its zone (an
// address for its name's A, NODATA for its other types, NXDOMAIN for
// another name of the zone); then the kubernetes plugin, for the relay's
// Service (its cluster IP, relayIP, for A; NODATA for AAAA) and for
// heldNXDomain (NXDOMAIN).
func heldAnswer(t *testing.T, lines []string, name, qtype, relayIP string) dnsAnswer {
	t.Helper()
	cur := name
	for _, l := range lines {
		f := strings.Fields(l)
		if len(f) >= 6 && f[0] == "rewrite" && f[3] == "regex" {
			if regexp.MustCompile(f[4]).MatchString(cur) {
				cur = strings.ToLower(strings.TrimSuffix(f[5], ".")) + "."
				break
			}
		}
	}
	zone, hosts := "", map[string]string{}
	for i, l := range lines {
		f := strings.Fields(l)
		if len(f) > 0 && f[0] == "hosts" {
			zone = f[2] + "."
			for _, o := range lines[i+1:] {
				g := strings.Fields(o)
				if g[0] == "}" {
					break
				}
				if net.ParseIP(g[0]) != nil {
					hosts[g[1]+"."] = g[0]
				}
			}
		}
	}
	lc := strings.ToLower(cur)
	if zone != "" && (lc == zone || strings.HasSuffix(lc, "."+zone)) {
		ip, ok := hosts[lc]
		switch {
		case !ok:
			return "NXDOMAIN"
		case qtype == "A":
			return dnsAnswer("A " + ip)
		default:
			return "NODATA"
		}
	}
	switch lc {
	case GKEGoogleAPIsService + ".kube-system.svc.cluster.local.":
		if qtype == "A" {
			return dnsAnswer("A " + relayIP)
		}
		return "NODATA"
	case heldNXDomain + ".":
		return "NXDOMAIN"
	}
	return "next"
}

// TestHeldGoogleAPIsAnswerAsTheTemplates: while kubeadm reads the
// Corefile, every name the template lines answer, metadata.google.internal
// among them, is answered the same for A and AAAA, and every other name
// goes on to the rest of the Corefile as before.
func TestHeldGoogleAPIsAnswerAsTheTemplates(t *testing.T) {
	t.Parallel()
	names := []string{
		"storage.googleapis.com.", "STORAGE.GoogleAPIs.com.", "a.b-c.googleapis.com.", "_grpclb._tcp.storage.googleapis.com.",
		"p.googleapis.com.", "x.p.googleapis.com.", "googleapis.com.",
		"metadata.google.internal.", "METADATA.Google.Internal.", "x.metadata.google.internal.",
		"foo.google.internal.", "google.internal.", "computemetadata.google.internal.",
		"example.com.", "kubernetes.default.svc.cluster.local.", "googleapis.com.evil.example.",
	}
	for _, ip := range []string{"10.96.44.7", ""} {
		tl, hl := gkeGoogleAPIs(ip), heldGoogleAPIs(ip)
		for _, n := range names {
			for _, q := range []string{"A", "AAAA"} {
				want, got := templateAnswer(t, tl, n, q), heldAnswer(t, hl, n, q, ip)
				if got != want {
					t.Errorf("relay %q: %s %s: held %q, the templates %q", ip, n, q, got, want)
				}
			}
		}
	}
	// The model reads the lines as written: the metadata server's name is
	// answered with its address, by both.
	if a := heldAnswer(t, heldGoogleAPIs("10.96.44.7"), "metadata.google.internal.", "A", "10.96.44.7"); a != dnsAnswer("A "+MetadataIP) {
		t.Errorf("metadata.google.internal held: %q", a)
	}
}
