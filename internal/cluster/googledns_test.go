package cluster

import (
	"context"
	"encoding/json"
	"os/exec"
	"strings"
	"testing"
)

// kindCorefile136 is kind's Corefile, as kind v0.31 (CoreDNS 1.14) writes it.
const kindCorefile136 = `.:53 {
    errors
    health {
       lameduck 5s
    }
    ready
    kubernetes cluster.local in-addr.arpa ip6.arpa {
       pods insecure
       fallthrough in-addr.arpa ip6.arpa
       ttl 30
    }
    prometheus :9153
    forward . /etc/resolv.conf {
       max_concurrent 1000
    }
    cache 30 {
       disable success cluster.local
       disable denial cluster.local
    }
    loop
    reload
    loadbalance
}
`

// #2641: metadata.google.internal answered in the cluster, the grpclb and
// p.googleapis.com names NXDOMAIN, idempotently, and the Cloud DNS blocks
// and the Managed Kafka rules left as they are, in either order.
func TestCorefileWithGoogle(t *testing.T) {
	t.Parallel()
	got, err := CorefileWithGoogle(kindCorefile136)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		".:53 {\n    template ANY ANY googleapis.com { " + googleTag + "\n",
		`match "(?i)^_grpclb\._tcp\.([a-z0-9-]+\.)+googleapis\.com\.$" ` + googleTag,
		`match "(?i)^([a-z0-9-]+\.)+p\.googleapis\.com\.$" ` + googleTag,
		"        rcode NXDOMAIN " + googleTag + "\n        fallthrough " + googleTag + "\n",
		googleBlockBegin + "\ngoogle.internal:53 {\n",
		`answer "{{ .Name }} 30 IN A 169.254.169.254"`,
		"    forward . /etc/resolv.conf {\n",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("the Corefile lacks %q:\n%s", want, got)
		}
	}
	again, err := CorefileWithGoogle(got)
	if err != nil || again != got {
		t.Errorf("a second rewrite changed it (%v):\n%s", err, again)
	}
	if strings.Count(got, "google.internal:53") != 1 || strings.Count(got, "template ANY ANY googleapis.com") != 1 {
		t.Errorf("blocks repeated:\n%s", got)
	}

	// Cloud DNS's blocks, after and before.
	f := DNSForward{Zones: []string{"p.googleapis.com.", "corp.example."}, Target: "10.96.0.20:53"}
	withDNS, err := CorefileWithDNS(got, f)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(withDNS, googleBlock) || !strings.Contains(withDNS, "template ANY ANY googleapis.com { "+googleTag) {
		t.Errorf("Cloud DNS's rewrite dropped the google lines:\n%s", withDNS)
	}
	both, err := CorefileWithGoogle(withDNS)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(both, dnsBlockBegin+"\ncorp.example:53 {") || strings.Count(both, "google.internal:53") != 1 {
		t.Errorf("the google rewrite disturbed Cloud DNS's blocks:\n%s", both)
	}
	if !strings.Contains(both, "\np.googleapis.com:53 {") {
		t.Errorf("the network's p.googleapis.com block is gone:\n%s", both)
	}

	if _, err := CorefileWithGoogle("example.:53 {\n}\n"); err == nil {
		t.Error("a Corefile without a main block was accepted")
	}
	if _, err := CorefileWithGoogle(kindCorefile136 + googleBlockBegin + "\n"); err == nil {
		t.Error("a google.internal block without its end marker was accepted")
	}
}

type recordRunner struct {
	corefile string
	calls    []string
}

func (r *recordRunner) Run(_ context.Context, name string, args ...string) (string, error) {
	r.calls = append(r.calls, name+" "+strings.Join(args, " "))
	if len(args) > 4 && args[4] == "get" {
		b, _ := json.Marshal(map[string]any{"data": map[string]string{"Corefile": r.corefile}})
		return string(b), nil
	}
	return "", nil
}

// SetGoogleDNS writes and restarts CoreDNS once, and leaves a Corefile
// that has the lines alone.
func TestSetGoogleDNS(t *testing.T) {
	t.Parallel()
	r := &recordRunner{corefile: kindCorefile136}
	changed, err := SetGoogleDNS(context.Background(), r, "/kc")
	if err != nil || !changed {
		t.Fatalf("SetGoogleDNS: %v, %v", changed, err)
	}
	joined := strings.Join(r.calls, "\n")
	for _, want := range []string{"patch configmap coredns", "rollout restart deployment coredns", "--kubeconfig /kc -n kube-system"} {
		if !strings.Contains(joined, want) {
			t.Errorf("no %q in\n%s", want, joined)
		}
	}
	done, _ := CorefileWithGoogle(kindCorefile136)
	r2 := &recordRunner{corefile: done}
	if changed, err := SetGoogleDNS(context.Background(), r2, "/kc"); err != nil || changed || len(r2.calls) != 1 {
		t.Errorf("an up-to-date Corefile: %v, %v, calls %q", changed, err, r2.calls)
	}
}

// The node script is valid shell.
func TestMetadataNodeScriptParses(t *testing.T) {
	t.Parallel()
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("no sh")
	}
	if out, err := exec.Command(sh, "-n", "-c", MetadataNodeScript).CombinedOutput(); err != nil {
		t.Fatalf("sh -n: %v %s", err, out)
	}
	for _, want := range []string{"ip addr add 169.254.169.254/32 dev lo", "--dport 80 -j DNAT --to-destination \"$1\"", "-I \"$c\" 1 -j CLOUDBURROW-METADATA"} {
		if !strings.Contains(MetadataNodeScript, want) {
			t.Errorf("the script lacks %q", want)
		}
	}
}
