package cluster

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// TestKubeDNSClusterKeepsClusterDNS2851: a kube-dns cluster's NodeDNS
// (Addr "") leaves the kubelet's clusterDNS (the kube-dns Service) and
// cluster domain alone, and sets only its resolvConf.
func TestKubeDNSClusterKeepsClusterDNS2851(t *testing.T) {
	d := NodeDNS{Project: "p1"}
	in := "apiVersion: kubelet.config.k8s.io/v1beta1\nclusterDNS:\n- 10.96.0.10\nclusterDomain: cluster.local\nkind: KubeletConfiguration\nresolvConf: /etc/resolv.conf\n"
	want := "apiVersion: kubelet.config.k8s.io/v1beta1\nclusterDNS:\n- 10.96.0.10\nclusterDomain: cluster.local\nkind: KubeletConfiguration\nresolvConf: /etc/cloudburrow/resolv.conf\n"
	if got := KubeletConfigWithDNS(in, d); got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
	if got := KubeletConfigWithDNS("kind: KubeletConfiguration\n", d); strings.Contains(got, "clusterDNS") || !strings.Contains(got, "resolvConf: /etc/cloudburrow/resolv.conf") {
		t.Errorf("added config:\n%s", got)
	}
}

// TestPodAndNodeResolvConf2851: the kubelet's resolvConf gives pods GKE's
// search line (cluster domains, then c.PROJECT.internal google.internal,
// kubernetes-engine/docs/concepts/kube-dns), and the node's own file is a
// Compute Engine VM's with zonal DNS (compute/docs/internal-dns).
func TestPodAndNodeResolvConf2851(t *testing.T) {
	for _, d := range []NodeDNS{{Project: "p1"}, {Addr: "169.254.169.254", Project: "p1"}, {Addr: "169.254.20.10", Project: "p1"}} {
		if got := nodeResolv(d); got != "nameserver 169.254.169.254\nsearch c.p1.internal google.internal\n" {
			t.Errorf("%+v: kubelet resolv.conf %q", d, got)
		}
		if got := nodeHostResolv(d, "us-central1-b"); got != "nameserver 169.254.169.254\nsearch us-central1-b.c.p1.internal c.p1.internal google.internal\n" {
			t.Errorf("%+v: node resolv.conf %q", d, got)
		}
	}
	if got := nodeHostResolv(NodeDNS{Project: "p1"}, ""); got != "nameserver 169.254.169.254\nsearch c.p1.internal google.internal\n" {
		t.Errorf("no zone: %q", got)
	}
	// The node DNS server listens on the metadata server's address, and on
	// NodeLocal DNSCache's too when that is the pods' name server.
	for addr, want := range map[string]string{"": "bind 169.254.169.254\n", "169.254.169.254": "bind 169.254.169.254\n", "169.254.20.10": "bind 169.254.20.10 169.254.169.254\n"} {
		cf, err := NodeDNSCorefile(NodeDNS{Addr: addr, Project: "p1", View: "gke=kind-c1", Target: "172.18.0.1:20053"}, "kind-c1-control-plane")
		if err != nil {
			t.Fatal(err)
		}
		if strings.Count(cf, want) != 2 {
			t.Errorf("Addr %q: want two %q:\n%s", addr, want, cf)
		}
	}
	// Its fallback is the node's saved upstream resolver, never the node's
	// own resolv.conf, which names the server itself.
	m := nodeDNSManifest("x", "img", "d")
	if !strings.Contains(m, `"path":"`+nodeUpstreamResolv+`"`) || strings.Contains(m, `"path":"/etc/resolv.conf"`) {
		t.Errorf("host-resolv volume:\n%s", m)
	}
}

// TestSetNodeDNSOnKubeDNSCluster2851: a kube-dns cluster's nodes get the
// script with the control plane's name, both files and the metadata
// server's address, and their kubelet's clusterDNS is not touched.
func TestSetNodeDNSOnKubeDNSCluster2851(t *testing.T) {
	kind := OwnerPrefix + "gke-2851"
	r := newRunner()
	g := &GKE{Dir: t.TempDir(), Runner: r}
	kc := "kubectl --kubeconfig " + g.kubeconfig(kind)
	cm, _ := json.Marshal(map[string]any{"data": map[string]string{"kubelet": "clusterDNS:\n- 10.96.0.10\nclusterDomain: cluster.local\nresolvConf: /etc/resolv.conf\n"}})
	r.script(kc+" -n kube-system get configmap kubelet-config", string(cm), nil)
	r.script(kc+" get nodes", kind+"-control-plane\tus-central1-a\n", nil)
	r.script("docker exec "+kind+"-control-plane cat", "clusterDNS:\n- 10.96.0.10\nresolvConf: /etc/resolv.conf\n", nil)
	if err := g.SetNodeDNS(context.Background(), kind, NodeDNS{Project: "p1"}, true); err != nil {
		t.Fatal(err)
	}
	if !g.HasNodeDNS(kind) {
		t.Error("HasNodeDNS false for a kube-dns cluster's NodeDNS")
	}
	if !r.ran("resolvConf: /etc/cloudburrow/resolv.conf") || r.ran("clusterDNS:\\n- 169.254") {
		t.Errorf("kubelet-config patch: %v", r.calls)
	}
	want := strings.Join(nodeDNSArgs(kind, "us-central1-a", NodeDNS{Project: "p1"}), " ")
	if !r.ran(want) || !strings.HasSuffix(want, " 169.254.169.254") || !strings.HasPrefix(want, kind+"-control-plane ") {
		t.Errorf("node script args %q not run: %v", want, r.calls)
	}
	for _, c := range r.calls {
		if strings.Contains(c, "patch configmap kubelet-config") && strings.Contains(c, "169.254") {
			t.Errorf("clusterDNS changed: %s", c)
		}
	}
}

// TestNodeDNSScript2851 runs the node script against a fake /etc: the
// node's resolv.conf becomes a GKE node's, Docker's is saved as the
// upstream once, the control plane's name is pinned in /etc/hosts, and a
// second run (an instance's restart) is idempotent.
func TestNodeDNSScript2851(t *testing.T) {
	root := t.TempDir()
	bin := filepath.Join(root, "bin")
	etc := filepath.Join(root, "etc")
	for _, dir := range []string{bin, etc} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	// ip records its calls; getent answers the control plane's name.
	write := func(path, s string, mode os.FileMode) {
		t.Helper()
		if err := os.WriteFile(path, []byte(s), mode); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(bin, "ip"), "#!/bin/sh\necho \"$@\" >> "+filepath.Join(root, "ip.log")+"\n", 0o755)
	write(filepath.Join(bin, "getent"), "#!/bin/sh\n[ \"$2\" = kind-c1-control-plane ] && echo '172.18.0.3      kind-c1-control-plane'\n", 0o755)
	docker := "nameserver 172.18.0.1\noptions ndots:0\n"
	write(filepath.Join(etc, "resolv.conf"), docker, 0o644)
	write(filepath.Join(etc, "hosts"), "127.0.0.1\tlocalhost\n", 0o644)
	script := strings.ReplaceAll(nodeDNSScript, "/etc/", etc+"/")
	d := NodeDNS{Project: "p1"}
	args := nodeDNSArgs("kind-c1", "us-central1-a", d)
	args[2] = strings.Replace(args[2], "/etc/", etc+"/", 1)
	args[3] = strings.Replace(args[3], "/etc/", etc+"/", 1)
	for run := 1; run <= 2; run++ {
		cmd := exec.Command("sh", append([]string{"-c", script, "sh"}, args...)...)
		cmd.Env = append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"))
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("run %d: %v\n%s", run, err, out)
		}
		read := func(p string) string {
			b, err := os.ReadFile(filepath.Join(etc, p))
			if err != nil {
				t.Fatal(err)
			}
			return string(b)
		}
		if got := read("resolv.conf"); got != nodeHostResolv(d, "us-central1-a") {
			t.Errorf("run %d: node resolv.conf %q", run, got)
		}
		if got := read("cloudburrow/upstream-resolv.conf"); got != docker {
			t.Errorf("run %d: upstream %q", run, got)
		}
		if got := read("cloudburrow/resolv.conf"); got != nodeResolv(d) {
			t.Errorf("run %d: kubelet resolv.conf %q", run, got)
		}
		if got := read("hosts"); got != "127.0.0.1\tlocalhost\n172.18.0.3\tkind-c1-control-plane\n" {
			t.Errorf("run %d: hosts %q", run, got)
		}
	}
	b, _ := os.ReadFile(filepath.Join(root, "ip.log"))
	if string(b) != "addr replace 169.254.169.254/32 dev lo\naddr replace 169.254.169.254/32 dev lo\n" {
		t.Errorf("ip calls %q", b)
	}
}
