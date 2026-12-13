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

// TestNodeLocalCorefile2862: the cache listens on 169.254.20.10 (and on
// a kube-dns cluster on the kube-dns Service's address), sends the
// cluster domain to kube-dns over TCP and the rest to Cloud DNS as the
// node DNS server does, caps cached answers at 30 s and NXDOMAIN at 5 s,
// and serves health on 8080 and metrics on 9253
// (kubernetes-engine/docs/how-to/nodelocal-dns-cache, re-read 2026-12-13).
func TestNodeLocalCorefile2862(t *testing.T) {
	kube := NodeDNS{Project: "p1", View: "gke=kind-c1", Target: "172.18.0.1:20053", KubeDNS: "10.96.0.10", NodeLocal: true}
	cf, err := NodeLocalCorefile(kube, "10.96.0.20", "kind-c1-control-plane")
	if err != nil {
		t.Fatal(err)
	}
	for _, l := range []string{
		"kind-c1-control-plane:53 {\n    bind 169.254.20.10 10.96.0.10\n",
		"cluster.local:53 {\n    bind 169.254.20.10 10.96.0.10\n    errors\n    cache {\n        success 9984 30\n        denial 9984 5\n    }\n    forward . 10.96.0.20 {\n        force_tcp\n    }\n",
		".:53 {\n    bind 169.254.20.10 10.96.0.10\n",
		"edns0 local set " + dnsViewOption + " gke=kind-c1",
		"rewrite edns0 subnet set 32 128",
		"forward . 172.18.0.1:20053 {",
		"health 169.254.20.10:8080",
		"prometheus :9253",
	} {
		if !strings.Contains(cf, l) {
			t.Errorf("kube-dns Corefile lacks %q:\n%s", l, cf)
		}
	}
	cloud := NodeDNS{Addr: NodeLocalAddr, Domain: "cluster.local", Project: "p1", View: "gke=kind-c1", Target: "172.18.0.1:20053", NodeLocal: true}
	cf, err = NodeLocalCorefile(cloud, "")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(cf, "cluster.local:53") || !strings.Contains(cf, ".:53 {\n    bind 169.254.20.10\n") {
		t.Errorf("Cloud DNS Corefile:\n%s", cf)
	}
	if _, err := NodeLocalCorefile(NodeDNS{View: "a b", Target: "x"}, ""); err == nil {
		t.Error("a view with a space: no error")
	}
	// googleapis.com names: the relay's Service or NXDOMAIN as the node
	// DNS server answers them (#2689), never Cloud DNS.
	cloud.GoogleAPIs = "10.96.44.7"
	cf, err = NodeLocalCorefile(cloud, "")
	if err != nil {
		t.Fatal(err)
	}
	node, err := NodeDNSCorefile(cloud)
	if err != nil {
		t.Fatal(err)
	}
	for _, l := range gkeGoogleAPIs(cloud.GoogleAPIs) {
		if !strings.Contains(cf, "    "+l+"\n") || !strings.Contains(node, "    "+l+"\n") {
			t.Errorf("googleapis line %q not in both Corefiles:\n%s", l, cf)
		}
	}
	if !strings.Contains(cf, "IN A 10.96.44.7") || strings.Index(cf, "googleapis.com") > strings.Index(cf, "forward . 172.18.0.1:20053") {
		t.Errorf("the relay's answer is not before Cloud DNS:\n%s", cf)
	}
	cloud.GoogleAPIs = "x y"
	if _, err := NodeLocalCorefile(cloud, ""); err == nil {
		t.Error("a relay address that is no address: no error")
	}
	cloud.GoogleAPIs = ""
	m := nodeLocalManifest("x", "img", "d")
	for _, l := range []string{`"name":"node-local-dns"`, `"nodeSelector":{"addon.gke.io/node-local-dns-ds-ready":"true"}`, `"hostNetwork":true`,
		`"path":"` + nodeUpstreamResolv + `"`} {
		if !strings.Contains(m, l) {
			t.Errorf("manifest lacks %s:\n%s", l, m)
		}
	}
	if got := nodeLocalAddrs(kube, false); got != nil {
		t.Errorf("a node without the cache: %v", got)
	}
	if got := strings.Join(nodeLocalAddrs(cloud, true), " "); got != "169.254.20.10" {
		t.Errorf("Cloud DNS cache addresses %q", got)
	}
}

// TestSetNodeDNSNodeLocal2862: a new cluster's pool nodes are labelled and
// get the cache's addresses; an update leaves each node as it is, only
// the kubelet-config ConfigMap and the DaemonSet change; the DaemonSet goes
// once no node runs the cache.
func TestSetNodeDNSNodeLocal2862(t *testing.T) {
	kind := OwnerPrefix + "gke-2862"
	cp := kind + "-control-plane"
	r := newRunner()
	g := &GKE{Dir: t.TempDir(), Runner: r}
	if err := os.MkdirAll(filepath.Join(g.Dir, kind), 0o700); err != nil {
		t.Fatal(err)
	}
	kc := "kubectl --kubeconfig " + g.kubeconfig(kind)
	cm, _ := json.Marshal(map[string]any{"data": map[string]string{"kubelet": "clusterDNS:\n- 10.96.0.10\nresolvConf: /etc/resolv.conf\n"}})
	r.script(kc+" -n kube-system get configmap kubelet-config", string(cm), nil)
	r.script(kc+" -n kube-system get service kube-dns", "10.96.0.10", nil)
	r.script(kc+" -n kube-system get service kube-dns-upstream", "10.96.0.20", nil)
	r.script(kc+" -n kube-system get deployment coredns", "registry.k8s.io/coredns/coredns:v1.12.0", nil)
	r.script(kc+" get nodes", cp+"\tus-central1-a\t\tnode-role.kubernetes.io/control-plane\n"+kind+"-default-pool-1\tus-central1-a\t\t\n", nil)
	r.script("docker exec "+kind, "clusterDNS:\n- 10.96.0.10\n", nil)
	d := NodeDNS{Project: "p1", View: "gke=" + kind, Target: "172.18.0.1:20053", NodeLocal: true}
	if err := g.SetNodeDNS(context.Background(), kind, d, true); err != nil {
		t.Fatal(err)
	}
	if !r.ran(kc+" label node "+kind+"-default-pool-1 "+NodeLocalLabel+"=true") || r.ran("label node "+cp) {
		t.Errorf("labels: %v", r.calls)
	}
	saved, _ := g.nodeDNS(kind)
	if saved.KubeDNS != "10.96.0.10" || saved.V != 2 {
		t.Errorf("saved %+v", saved)
	}
	if !r.ran("169.254.20.10 10.96.0.10 169.254.169.254") {
		t.Errorf("the pool node's script lacks the cache's addresses: %v", r.calls)
	}
	if !r.ran(kc + " -n kube-system apply -f " + filepath.Join(g.Dir, kind, nodeLocalName+".json")) {
		t.Errorf("DaemonSet not applied: %v", r.calls)
	}

	// Disabled by an update: the labelled node keeps the cache and the
	// DaemonSet stays; with no labelled node left it goes.
	r.calls = nil
	r.script(kc+" get nodes", cp+"\tus-central1-a\t\n"+kind+"-default-pool-1\tus-central1-a\ttrue\n", nil)
	d.NodeLocal = false
	if err := g.SetNodeDNS(context.Background(), kind, d, false); err != nil {
		t.Fatal(err)
	}
	if !r.ran("169.254.20.10 10.96.0.10 169.254.169.254") || r.ran("delete daemonset") {
		t.Errorf("the labelled node lost its cache: %v", r.calls)
	}
	r.calls = nil
	r.script(kc+" get nodes", cp+"\tus-central1-a\t\n"+kind+"-default-pool-2\tus-central1-a\t\n", nil)
	if err := g.SyncNodeLocalDNS(context.Background(), kind); err != nil {
		t.Fatal(err)
	}
	if !r.ran(kc + " -n kube-system delete daemonset/node-local-dns configmap/node-local-dns service/kube-dns-upstream --ignore-not-found") {
		t.Errorf("DaemonSet not deleted: %v", r.calls)
	}

	// Autopilot's node is the kind control plane, untainted: it runs the
	// cache, and its pods get 169.254.20.10.
	r.calls = nil
	r.script(kc+" get nodes", cp+"\tus-central1\t\t\n", nil)
	ap := NodeDNS{Addr: NodeLocalAddr, Domain: "cluster.local", Project: "p1", View: "gke=" + kind, Target: "172.18.0.1:20053", NodeLocal: true}
	if err := g.SetNodeDNS(context.Background(), kind, ap, true); err != nil {
		t.Fatal(err)
	}
	if !r.ran(kc + " label node " + cp + " " + NodeLocalLabel + "=true") {
		t.Errorf("Autopilot's node not labelled: %v", r.calls)
	}
}

// TestNodeDNSScriptIntercept2862: a node that runs the cache gets its
// addresses and keeps their DNS traffic out of connection tracking, once
// however often the script runs.
func TestNodeDNSScriptIntercept2862(t *testing.T) {
	root := t.TempDir()
	bin := filepath.Join(root, "bin")
	etc := filepath.Join(root, "etc")
	for _, dir := range []string{bin, etc} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	write := func(path, s string, mode os.FileMode) {
		t.Helper()
		if err := os.WriteFile(path, []byte(s), mode); err != nil {
			t.Fatal(err)
		}
	}
	rules := filepath.Join(root, "rules")
	write(rules, "", 0o644)
	write(filepath.Join(bin, "ip"), "#!/bin/sh\necho \"$@\" >> "+filepath.Join(root, "ip.log")+"\n", 0o755)
	write(filepath.Join(bin, "getent"), "#!/bin/sh\nexit 2\n", 0o755)
	// iptables: -C succeeds when the rule was added, -I adds it.
	write(filepath.Join(bin, "iptables"), `#!/bin/sh
op="$3"; shift 3
rule="$*"
case "$op" in
-C) grep -qxF -- "$rule" `+rules+` ;;
-I) chain="$1"; shift 2; echo "$chain $*" >> `+rules+` ;;
esac
`, 0o755)
	write(filepath.Join(etc, "resolv.conf"), "nameserver 172.18.0.1\n", 0o644)
	write(filepath.Join(etc, "hosts"), "127.0.0.1\tlocalhost\n", 0o644)
	script := strings.ReplaceAll(nodeDNSScript, "/etc/", etc+"/")
	d := NodeDNS{Project: "p1", KubeDNS: "10.96.0.10"}
	args := nodeDNSArgs("kind-c1", "us-central1-a", d, true)
	args[2] = strings.Replace(args[2], "/etc/", etc+"/", 1)
	args[3] = strings.Replace(args[3], "/etc/", etc+"/", 1)
	for run := 1; run <= 2; run++ {
		cmd := exec.Command("sh", append([]string{"-c", script, "sh"}, args...)...)
		cmd.Env = append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"))
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("run %d: %v\n%s", run, err, out)
		}
	}
	b, _ := os.ReadFile(rules)
	got := string(b)
	if n := strings.Count(got, "\n"); n != 20 {
		t.Errorf("%d rules, want 20 (2 addresses x 2 protocols x 5):\n%s", n, got)
	}
	for _, l := range []string{"-d 10.96.0.10/32 -p udp --dport 53 -j NOTRACK", "-s 169.254.20.10/32 -p tcp --sport 53 -j ACCEPT"} {
		if !strings.Contains(got, l) {
			t.Errorf("rules lack %q:\n%s", l, got)
		}
	}
	ipl, _ := os.ReadFile(filepath.Join(root, "ip.log"))
	if !strings.Contains(string(ipl), "addr replace 10.96.0.10/32 dev lo") || !strings.Contains(string(ipl), "addr replace 169.254.20.10/32 dev lo") {
		t.Errorf("ip calls %q", ipl)
	}
}
