package cluster

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// #2689: a Kubernetes Engine cluster's CoreDNS answers every googleapis.com
// name the rule's regexp takes with its own Service for the relay, AAAA
// with no records, and the rest of googleapis.com NXDOMAIN; Cloud DNS's
// rewrite of the Corefile keeps the address, and the instance's Corefile
// is refused.
func TestGKEGoogleAPIsRelay2689(t *testing.T) {
	t.Parallel()
	must := mustFor2689(t)
	got := must(CorefileWithGKEGoogleAPIs(kindCorefile136, "10.96.44.7"))
	for _, want := range []string{
		".:53 {\n    template IN A googleapis.com { " + googleAPIsTag + "\n        match " + googleAPIsName + " " + googleAPIsTag + "\n",
		`        answer "{{ .Name }} 30 IN A 10.96.44.7" ` + googleAPIsTag + "\n        fallthrough " + googleAPIsTag + "\n",
		"    template IN AAAA googleapis.com { " + googleAPIsTag + "\n        match " + googleAPIsName + " " + googleAPIsTag + "\n        rcode NOERROR " + googleAPIsTag + "\n",
		"    template ANY ANY googleapis.com { " + googleAPIsTag + "\n        rcode NXDOMAIN " + googleAPIsTag + "\n    } " + googleAPIsTag + "\n",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("no %q in:\n%s", want, got)
		}
	}
	if again := must(CorefileWithGKEGoogleAPIs(got, "10.96.44.7")); again != got {
		t.Errorf("not idempotent:\n%s", again)
	}
	moved := must(CorefileWithGKEGoogleAPIs(got, "10.96.0.99"))
	if strings.Contains(moved, "10.96.44.7") || strings.Count(moved, "IN A 10.96.0.99") != 1 {
		t.Errorf("not retargeted:\n%s", moved)
	}
	dns := must(CorefileWithDNS(got, DNSForward{Zones: []string{"corp.internal."}, Target: "10.96.0.20:53", View: "gke-x", Root: true}))
	if gkeGoogleAPIsIP(dns) != "10.96.44.7" || strings.Count(dns, "template IN A googleapis.com") != 1 {
		t.Errorf("Cloud DNS's rewrite lost the relay:\n%s", dns)
	}
	if _, err := CorefileWithGKEGoogleAPIs(got, "not-an-ip"); err == nil {
		t.Error("a non-address was taken")
	}
	if _, err := CorefileWithGKEGoogleAPIs(must(CorefileWithGoogle(kindCorefile136)), "10.96.44.7"); err == nil {
		t.Error("the instance's Corefile was taken")
	}
	node := must(NodeDNSCorefile(NodeDNS{Addr: "169.254.169.254", View: "gke-x", Target: "10.96.0.20:53", GoogleAPIs: "10.96.44.7"}))
	if !strings.Contains(node, "    template IN A googleapis.com {\n        match "+googleAPIsName+"\n        answer \"{{ .Name }} 30 IN A 10.96.44.7\"\n") ||
		strings.Index(node, "template ANY ANY googleapis.com") > strings.Index(node, "forward . ") {
		t.Errorf("the node DNS server does not answer with the relay:\n%s", node)
	}
}

// The Service for the relay: 443 and 80 to the relay's port, the Private
// Google Access addresses as external IPs, and an EndpointSlice at this
// machine's address.
func TestGKEGoogleAPIsManifest2689(t *testing.T) {
	t.Parallel()
	m := GKEGoogleAPIsManifest("192.168.65.254", 24123)
	for _, want := range []string{
		"name: " + GKEGoogleAPIsService + "\n  namespace: kube-system\n",
		`externalIPs: ["199.36.153.4", "199.36.153.5", "199.36.153.6", "199.36.153.7", "199.36.153.8", "199.36.153.9", "199.36.153.10", "199.36.153.11"]`,
		"- name: p443\n      port: 443\n      targetPort: 24123\n",
		"- name: p80\n      port: 80\n      targetPort: 24123\n",
		"kubernetes.io/service-name: " + GKEGoogleAPIsService + "\n",
		`addresses: ["192.168.65.254"]`,
	} {
		if !strings.Contains(m, want) {
			t.Errorf("no %q in:\n%s", want, m)
		}
	}
}

// gkeAPIsRunner is a cluster's kubectl: the CoreDNS ConfigMap and the
// relay's Service's cluster IP.
type gkeAPIsRunner struct {
	recordRunner
	ip string
}

func (r *gkeAPIsRunner) Run(ctx context.Context, name string, args ...string) (string, error) {
	joined := strings.Join(args, " ")
	if strings.Contains(joined, "get service "+GKEGoogleAPIsService) {
		r.calls = append(r.calls, name+" "+joined)
		return r.ip, nil
	}
	if strings.Contains(joined, "get deployment coredns") {
		r.calls = append(r.calls, name+" "+joined)
		return "registry.k8s.io/coredns/coredns:v1.12.0", nil
	}
	return r.recordRunner.Run(ctx, name, args...)
}

// SetGoogleAPIs applies the Service, writes the cluster IP into CoreDNS's
// Corefile and the node DNS server's, and refuses a cluster not ours.
func TestSetGoogleAPIs2689(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	kind := "cloudburrow-x-gke-a"
	if err := os.MkdirAll(filepath.Join(dir, kind), 0o700); err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(NodeDNS{Addr: "169.254.169.254", View: "gke-x", Target: "10.96.0.20:53"})
	if err := os.WriteFile(filepath.Join(dir, kind, "clouddns-node.json"), b, 0o600); err != nil {
		t.Fatal(err)
	}
	r := &gkeAPIsRunner{recordRunner: recordRunner{corefile: kindCorefile136}, ip: "10.96.44.7"}
	g := &GKE{Dir: dir, Runner: r}
	ip, err := g.SetGoogleAPIs(context.Background(), kind, "192.168.65.254", 24123)
	if err != nil || ip != "10.96.44.7" {
		t.Fatalf("SetGoogleAPIs: %q, %v", ip, err)
	}
	joined := strings.Join(r.calls, "\n")
	for _, want := range []string{"apply -f " + filepath.Join(dir, kind, GKEGoogleAPIsService+".yaml"), "patch configmap coredns",
		"IN A 10.96.44.7", "rollout restart deployment coredns", "apply -f " + filepath.Join(dir, kind, nodeDNSName+".json")} {
		if !strings.Contains(joined, want) {
			t.Errorf("no %q in:\n%s", want, joined)
		}
	}
	if d, _ := g.nodeDNS(kind); d.GoogleAPIs != "10.96.44.7" {
		t.Errorf("the node DNS server's address: %q", d.GoogleAPIs)
	}
	node, _ := os.ReadFile(filepath.Join(dir, kind, nodeDNSName+".json"))
	if !strings.Contains(string(node), "IN A 10.96.44.7") {
		t.Errorf("the node DNS server's Corefile lacks the relay")
	}
	// SetNodeDNS keeps the address.
	if err := g.SetNodeDNS(context.Background(), kind, NodeDNS{Addr: "169.254.169.254", View: "gke-x"}, false); err == nil {
		if d, _ := g.nodeDNS(kind); d.GoogleAPIs != "10.96.44.7" {
			t.Errorf("SetNodeDNS dropped the relay's address")
		}
	}
	if _, err := g.SetGoogleAPIs(context.Background(), "other", "192.168.65.254", 24123); err == nil {
		t.Error("a cluster not ours was set")
	}
}
