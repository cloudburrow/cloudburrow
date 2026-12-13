package cluster

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestNodeDNSAnswersTheControlPlaneName (#2794 follow-up, main run
// 49089741994): a Cloud DNS cluster's node DNS server sends the kind
// control plane's container name, which kube-proxy and kindnet (host-network
// pods on it) reach the API server by, to the node's resolver alone. Cloud
// DNS answers that one-label hyphenated name NXDOMAIN (#2755), so through
// it a new node's kube-proxy never reached the API server, kindnet never
// wrote the CNI configuration, and the node stayed NotReady.
func TestNodeDNSAnswersTheControlPlaneName(t *testing.T) {
	kind := OwnerPrefix + "-gke-dns"
	r := newRunner().script("kubectl --kubeconfig", "registry.k8s.io/coredns/coredns:v1.13.1", nil)
	g := &GKE{Dir: t.TempDir(), Runner: r}
	if err := os.MkdirAll(filepath.Join(g.Dir, kind), 0o700); err != nil {
		t.Fatal(err)
	}
	d := NodeDNS{Addr: "169.254.169.254", Project: "p1", View: "gke=" + kind, Target: "172.18.0.1:20053"}
	if err := g.applyNodeDNSServer(context.Background(), kind, d); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(filepath.Join(g.Dir, kind, nodeDNSName+".json"))
	if err != nil {
		t.Fatal(err)
	}
	var list struct {
		Items []struct {
			Kind string            `json:"kind"`
			Data map[string]string `json:"data"`
		} `json:"items"`
	}
	if err := json.Unmarshal(b, &list); err != nil {
		t.Fatal(err)
	}
	cf := ""
	for _, it := range list.Items {
		if it.Kind == "ConfigMap" {
			cf = it.Data["Corefile"]
		}
	}
	block := kind + "-control-plane:53 {\n    bind 169.254.169.254\n    errors\n    forward . /host/etc/resolv.conf\n}\n"
	if !strings.HasPrefix(cf, block) {
		t.Fatalf("the Corefile does not send %s-control-plane to the node's resolver first:\n%s", kind, cf)
	}
	// Every other name still goes to Cloud DNS first.
	if !strings.Contains(cf, ".:53 {\n    bind 169.254.169.254\n") || !strings.Contains(cf, "forward . 172.18.0.1:20053 {") {
		t.Errorf("the main block is gone:\n%s", cf)
	}
	if _, err := NodeDNSCorefile(d, "a:b"); err == nil {
		t.Error("a local name with a colon: no error")
	}
}
