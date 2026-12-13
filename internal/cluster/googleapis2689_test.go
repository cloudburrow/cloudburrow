package cluster

import (
	"context"
	"regexp"
	"strings"
	"testing"
)

const relayTarget2689 = "cloudburrow-host-googleapis.cloudburrow.svc.cluster.local"

// #2689: the rule's regexp, as CoreDNS's rewrite plugin runs it on the
// asked name (fully qualified), takes every googleapis.com name but the
// grpclb lookups and the p.googleapis.com names, which the template
// answers NXDOMAIN, and nothing outside googleapis.com.
func TestGoogleAPIsRuleNames2689(t *testing.T) {
	t.Parallel()
	re := regexp.MustCompile(googleAPIsName)
	for name, want := range map[string]bool{
		"storage.googleapis.com.":                         true,
		"STORAGE.GoogleAPIs.com.":                         true,
		"storage.googleapis.com":                          true,
		"us-central1-aiplatform.googleapis.com.":          true,
		"pubsub.us-east1.rep.googleapis.com.":             true,
		"zz-unlisted-8f3a1c.googleapis.com.":              true,
		"oauth2.googleapis.com.":                          true,
		"www.googleapis.com.":                             true,
		"a.b.c.d.googleapis.com.":                         true,
		"p2.googleapis.com.":                              true,
		"pp.googleapis.com.":                              true,
		"_grpclb._tcp.pubsub.googleapis.com.":             false,
		"_grpclb._tcp.googleapis.com.":                    false,
		"storage-x.p.googleapis.com.":                     false,
		"a.b.p.googleapis.com.":                           false,
		"p.googleapis.com.":                               false,
		"googleapis.com.":                                 false,
		"storage.googleapis.com.evil.example.":            false,
		"storagegoogleapis.com.":                          false,
		"notgoogleapis.com.":                              false,
		"metadata.google.internal.":                       false,
		"accounts.google.com.":                            false,
		"x.managedkafka.p.cloud.goog.":                    false,
		"cloudburrow-host.cloudburrow.svc.cluster.local.": false,
	} {
		if got := re.MatchString(name); got != want {
			t.Errorf("%s: matched %v, want %v", name, got, want)
		}
	}
	// The Corefile's lexer splits a token at a space or a brace.
	if strings.ContainsAny(googleAPIsName, " \t{}\"#") {
		t.Errorf("the regexp %q cannot be one Corefile token", googleAPIsName)
	}
}

// The rule is in the main block, once, idempotently, next to the google
// rewrite, the Cloud DNS blocks and the Managed Kafka rules in any order;
// an empty target takes it out.
func TestCorefileWithGoogleAPIs2689(t *testing.T) {
	t.Parallel()
	must := mustFor2689(t)
	g := must(CorefileWithGoogle(kindCorefile136))
	c := must(CorefileWithGoogleAPIs(g, relayTarget2689))
	rule := "    " + GoogleAPIsRule(relayTarget2689) + " " + googleAPIsTag + "\n"
	if !strings.Contains(c, localTag+"\n"+rule+"    errors\n") || strings.Count(c, googleAPIsTag) != 1 {
		t.Fatalf("the rule does not follow the main block's google and local lines:\n%s", c)
	}
	if !strings.Contains(rule, "rewrite stop name regex ") || !strings.Contains(rule, " "+relayTarget2689+" answer auto") {
		t.Errorf("rule %q", rule)
	}
	if again := must(CorefileWithGoogleAPIs(c, relayTarget2689)); again != c {
		t.Errorf("not idempotent:\n%s", again)
	}
	if again := must(CorefileWithGoogle(c)); again != c {
		t.Errorf("the google rewrite changed the rule's Corefile:\n%s", again)
	}
	other := must(CorefileWithGoogleAPIs(c, "other.ns.svc.cluster.local"))
	if strings.Contains(other, relayTarget2689) || strings.Count(other, googleAPIsTag) != 1 {
		t.Errorf("a new target does not replace the old:\n%s", other)
	}
	if off := must(CorefileWithGoogleAPIs(c, "")); off != g {
		t.Errorf("an empty target leaves:\n%s\nwant\n%s", off, g)
	}
	// Cloud DNS's blocks, with and without Root, keep the rule, and add no
	// Kubernetes Engine template to the instance's Corefile.
	for _, root := range []bool{false, true} {
		d := must(CorefileWithDNS(c, DNSForward{Zones: []string{"corp.example."}, Target: "10.96.0.20:53", Root: root}))
		if !strings.Contains(d, rule) || strings.Count(d, googleAPIsTag) != 1 {
			t.Errorf("Root %v: Cloud DNS dropped the rule:\n%s", root, d)
		}
		if back := must(CorefileWithGoogleAPIs(d, relayTarget2689)); back != d {
			t.Errorf("Root %v: the rule moved after Cloud DNS:\n%s", root, back)
		}
	}
	// The rule never hides the main block from the grpclb template.
	if !strings.Contains(c, `match "(?i)^_grpclb\._tcp\.([a-z0-9-]+\.)+googleapis\.com\.$" `+googleTag) {
		t.Errorf("the grpclb template is gone:\n%s", c)
	}
	if _, err := CorefileWithGoogleAPIs("example.:53 {\n}\n", relayTarget2689); err == nil {
		t.Error("a Corefile without a main block was accepted")
	}
}

// SetGoogleDNS writes the rule with the rest, in one restart.
func TestSetGoogleDNSGoogleAPIs2689(t *testing.T) {
	t.Parallel()
	must := mustFor2689(t)
	r := &recordRunner{corefile: kindCorefile136}
	if changed, err := SetGoogleDNS(context.Background(), r, "/kc", relayTarget2689); err != nil || !changed {
		t.Fatalf("SetGoogleDNS: %v, %v", changed, err)
	}
	joined := strings.Join(r.calls, "\n")
	if !strings.Contains(joined, "rewrite stop name regex") || !strings.Contains(joined, relayTarget2689) {
		t.Errorf("the patch lacks the rule:\n%s", joined)
	}
	if n := strings.Count(joined, "rollout restart deployment coredns"); n != 1 {
		t.Errorf("%d restarts", n)
	}
	done := must(CorefileWithGoogleAPIs(must(CorefileWithGoogle(kindCorefile136)), relayTarget2689))
	r2 := &recordRunner{corefile: done}
	if changed, err := SetGoogleDNS(context.Background(), r2, "/kc", relayTarget2689); err != nil || changed || len(r2.calls) != 1 {
		t.Errorf("an up-to-date Corefile: %v, %v, calls %q", changed, err, r2.calls)
	}
}

// A Kubernetes Engine cluster's CoreDNS (no google rewrite lines) and its
// node DNS server answer every googleapis.com name NXDOMAIN, never asking
// Cloud DNS (which asks public DNS) or the node's resolver; a zone Cloud
// DNS binds still has its own block.
func TestGKEGoogleAPIsNXDomain2689(t *testing.T) {
	t.Parallel()
	must := mustFor2689(t)
	gke := must(CorefileWithDNS(kindCorefile136, DNSForward{Zones: []string{"googleapis.com.", "corp.internal."},
		Target: "10.96.0.20:53", View: "gke-x", Root: true}))
	want := ".:53 {\n    template ANY ANY googleapis.com { " + googleAPIsTag + "\n        rcode NXDOMAIN " + googleAPIsTag + "\n    } " + googleAPIsTag + "\n"
	if !strings.Contains(gke, want) || strings.Count(gke, googleAPIsTag) != 3 {
		t.Fatalf("no NXDOMAIN template at the top of the main block:\n%s", gke)
	}
	if !strings.Contains(gke, "\ngoogleapis.com:53 {\n") {
		t.Errorf("a bound googleapis.com zone lost its block:\n%s", gke)
	}
	if again := must(CorefileWithDNS(gke, DNSForward{Zones: []string{"corp.internal."}, Target: "10.96.0.20:53", View: "gke-x", Root: true})); strings.Count(again, googleAPIsTag) != 3 {
		t.Errorf("not idempotent:\n%s", again)
	}
	node, err := NodeDNSCorefile(NodeDNS{Addr: "169.254.20.10", View: "gke-x", Target: "10.96.0.20:53"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(node, "    template ANY ANY googleapis.com {\n        rcode NXDOMAIN\n    }\n") {
		t.Errorf("the node DNS server forwards googleapis.com:\n%s", node)
	}
}

func mustFor2689(t *testing.T) func(string, error) string {
	return func(s string, err error) string {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
}
