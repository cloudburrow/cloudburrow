package cluster

import (
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/cloudburrow/cloudburrow/internal/service/dns"
)

// localTemplateNX is what the main block's localTemplate answers name
// (absolute, lower case) with, as CoreDNS's template plugin runs it: each
// template in turn, for a name in its zones; its match expressions (Go's
// regexp, which the plugin uses), all names without one; NXDOMAIN on a
// match, the next template on fallthrough, and a template without
// fallthrough ends the walk for a name of its zones.
func localTemplateNX(t *testing.T, name string) bool {
	t.Helper()
	type tmpl struct {
		zones []string
		match []*regexp.Regexp
		fall  bool
	}
	var all []tmpl
	var cur *tmpl
	for _, l := range localTemplate {
		l = strings.TrimSpace(l)
		switch {
		case strings.HasPrefix(l, "template ANY ANY "):
			all = append(all, tmpl{zones: strings.Fields(strings.TrimSuffix(strings.TrimPrefix(l, "template ANY ANY "), "{"))})
			cur = &all[len(all)-1]
		case strings.HasPrefix(l, "match "):
			q, err := strconv.Unquote(strings.TrimPrefix(l, "match "))
			if err != nil {
				// The Corefile's quoting keeps backslashes as they are.
				q = strings.Trim(strings.TrimPrefix(l, "match "), `"`)
			}
			cur.match = append(cur.match, regexp.MustCompile(q))
		case l == "fallthrough":
			cur.fall = true
		}
	}
	for _, tp := range all {
		in := false
		for _, z := range tp.zones {
			z = strings.TrimSuffix(z, ".") + "."
			if z == "." || name == z || strings.HasSuffix(name, "."+z) {
				in = true
			}
		}
		if !in {
			continue
		}
		if len(tp.match) == 0 {
			return true
		}
		for _, re := range tp.match {
			if re.MatchString(name) {
				return true
			}
		}
		if !tp.fall {
			return false
		}
	}
	return false
}

// #2755: the names the cluster's CoreDNS answers itself rather than send
// to the node's resolver, the same as Cloud DNS's (dns.LocalNXDomain),
// for every kind of name main run 49052439799 saw leave the cluster, and
// none of the cluster's own or the internet's.
func TestLocalTemplateMatchesCloudDNS2755(t *testing.T) {
	t.Parallel()
	var zones []string
	for _, l := range localTemplate {
		if strings.HasPrefix(l, "template ANY ANY ") && !strings.Contains(l, "example.com") && !strings.Contains(l, "ANY . {") {
			for _, z := range strings.Fields(strings.TrimSuffix(strings.TrimPrefix(l, "template ANY ANY "), "{")) {
				zones = append(zones, z+".")
			}
		}
	}
	if !slices.Equal(zones, dns.LocalZones) {
		t.Errorf("the template's zones %v, Cloud DNS's %v", zones, dns.LocalZones)
	}
	for name, want := range map[string]bool{
		// Seen leaving the cluster.
		"db.job3363656.internal.": true,
		"geo.rt6721134.internal.": true,
		"cloudburrow-host.cloudburrow.svc.cluster.local.us-central1-a.c.cb-browser-465552517374.internal.": true,
		"2e51d21ceeb4.usuysd6ay7vf4.us-central1.sql-psc.goog.":                                             true,
		"40456d6e46d8.ck7lins5saqiq.us-central1.sql.goog.":                                                 true,
		"primary.db192011.example.com.":                                                                    true,
		"www.pub998301.example.com.":                                                                       true,
		"example.invalid.":                                                                                 true,
		"net-kourier-controller.knative-serving.":                                                          true,
		"x.kube-system.": true,
		"a.b-c.":         true,
		"a.ab-c.":        true,
		"a.abc-d.":       true,
		"onion.":         true, "x.test.": true, "corp.example.": true, "h.home.arpa.": true,
		"web.example.net.": true, "w.example.org.": true, "wwww.example.com.": true, "ww.example.com.": true,
		// Not the cluster's to answer.
		"example.com.": false, "www.example.com.": false, "www.example.org.": false,
		"storage.googleapis.com.":               false,
		"registry-1.docker.io.":                 false,
		"kubernetes.default.svc.cluster.local.": false,
		"foo.xn--p1ai.":                         false, // an IDN top-level domain
		"foo.xn--80asehdb.":                     false,
		"cloud.goog.":                           false,
		"api.sql.goog.example.":                 true,
		"sqlgoog.":                              false,
		"notexample.com.":                       false,
		"1.0.244.10.in-addr.arpa.":              false, // the reverse block's, not the template's
		"metadata.google.internal.":             true,  // the google.internal block answers it first
	} {
		if got := localTemplateNX(t, name); got != want {
			t.Errorf("the template answers %s NXDOMAIN: %v, want %v", name, got, want)
		}
		if strings.HasSuffix(name, ".in-addr.arpa.") || name == "metadata.google.internal." {
			continue
		}
		if got := dns.LocalNXDomain(name); got != want {
			t.Errorf("Cloud DNS answers %s NXDOMAIN: %v, want %v", name, got, want)
		}
	}
}

// #2755: CorefileWithGoogle adds the cluster's reverse block and the main
// block's local template, idempotently; Cloud DNS's Root takes the
// template out (Cloud DNS answers those names first) and its end puts it
// back; the reverse zones are served once, whatever Cloud DNS forwards.
func TestCorefileLocalNames2755(t *testing.T) {
	t.Parallel()
	got, err := CorefileWithGoogle(kindCorefile136)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(got, ReverseZonesBlock) {
		t.Errorf("no reverse block:\n%s", got)
	}
	tmplAt := strings.Index(got, "template ANY ANY internal ")
	if tmplAt < 0 || tmplAt < strings.LastIndex(got[:strings.Index(got, "kubernetes cluster.local in-addr.arpa")], googleTag) ||
		!strings.Contains(got, "    "+localTemplate[0]+" "+localTag+"\n") {
		t.Errorf("the local template is not after the google template in the main block:\n%s", got)
	}
	if strings.Count(got, localTag) != len(localTemplate) {
		t.Errorf("%d local lines, want %d:\n%s", strings.Count(got, localTag), len(localTemplate), got)
	}
	again, err := CorefileWithGoogle(got)
	if err != nil || again != got {
		t.Errorf("a second rewrite changed it (%v):\n%s", err, again)
	}
	served := servedZones(got)
	for _, z := range append([]string{".", "google.internal."}, ClusterReverseZones...) {
		if !served[z] {
			t.Errorf("zone %s is not served: %v", z, served)
		}
	}

	f := DNSForward{Zones: []string{"c.p1.internal.", "244.10.in-addr.arpa.", "0.128.10.in-addr.arpa."}, Target: "10.96.0.20:53", Root: true}
	root, err := CorefileWithDNS(got, f)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(root, localTag) {
		t.Errorf("Root kept the local template:\n%s", root)
	}
	if strings.Count(root, "244.10.in-addr.arpa:53") != 1 || !strings.Contains(root, "\n0.128.10.in-addr.arpa:53 {") {
		t.Errorf("the reverse zones' blocks:\n%s", root)
	}
	if g, _ := CorefileWithGoogle(root); strings.Contains(g, localTag) {
		t.Errorf("the google rewrite put the local template back under Root:\n%s", g)
	}
	f.Root = false
	back, err := CorefileWithDNS(root, f)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(back, localTag) != len(localTemplate) {
		t.Errorf("without Root the local template is not back:\n%s", back)
	}
	if g, _ := CorefileWithGoogle(back); g != back {
		t.Errorf("the google rewrite changed Cloud DNS's Corefile:\n%s\nfrom\n%s", g, back)
	}
	// A Kubernetes Engine cluster's Corefile (no google rewrite) gets none.
	gke, err := CorefileWithDNS(kindCorefile136, DNSForward{Zones: []string{"corp.internal."}, Target: "10.96.0.20:53"})
	if err != nil || strings.Contains(gke, localTag) {
		t.Errorf("a Corefile without the google rewrite got the local template (%v):\n%s", err, gke)
	}
}
