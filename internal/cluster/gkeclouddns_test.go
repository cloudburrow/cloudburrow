package cluster

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
)

// TestKubeletConfigWithDNS (#2350, round 7): clusterDNS, clusterDomain
// and resolvConf are replaced, or added when kubeadm wrote none.
func TestKubeletConfigWithDNS(t *testing.T) {
	d := NodeDNS{Addr: "169.254.169.254", Domain: "cluster.local", Project: "p1"}
	in := "apiVersion: kubelet.config.k8s.io/v1beta1\nclusterDNS:\n- 10.96.0.10\nclusterDomain: cluster.local\nkind: KubeletConfiguration\nresolvConf: /run/systemd/resolve/resolv.conf\n"
	want := "apiVersion: kubelet.config.k8s.io/v1beta1\nclusterDNS:\n- 169.254.169.254\nclusterDomain: cluster.local\nkind: KubeletConfiguration\nresolvConf: /etc/cloudburrow/resolv.conf\n"
	if got := KubeletConfigWithDNS(in, d); got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
	if got := KubeletConfigWithDNS(want, d); got != want {
		t.Fatalf("not idempotent:\n%s", got)
	}
	d.Domain = "vpc.example"
	got := KubeletConfigWithDNS("kind: KubeletConfiguration\n", d)
	for _, l := range []string{"clusterDNS:\n- 169.254.169.254", "clusterDomain: vpc.example", "resolvConf: /etc/cloudburrow/resolv.conf"} {
		if !strings.Contains(got, l) {
			t.Errorf("added config lacks %q:\n%s", l, got)
		}
	}
}

func TestNodeResolvAndCorefile(t *testing.T) {
	d := NodeDNS{Addr: "169.254.20.10", Project: "p1", View: "gke=kind-c1", Target: "172.18.0.1:20053"}
	if got := nodeResolv(d); got != "nameserver 169.254.169.254\nsearch c.p1.internal google.internal\n" {
		t.Fatalf("the kubelet's resolv.conf %q", got)
	}
	if got := nodeHostResolv(d, "us-central1-a"); got != "nameserver 169.254.169.254\nsearch us-central1-a.c.p1.internal c.p1.internal google.internal\n" {
		t.Fatalf("the node's resolv.conf %q", got)
	}
	cf, err := NodeDNSCorefile(d)
	if err != nil {
		t.Fatal(err)
	}
	for _, l := range []string{"bind 169.254.20.10 169.254.169.254\n", "edns0 local set " + dnsViewOption + " gke=kind-c1", "forward . 172.18.0.1:20053 {\n        force_tcp\n        max_fails 0\n        next REFUSED\n    }\n    forward . /host/etc/resolv.conf {\n        max_fails 0\n    }"} {
		if !strings.Contains(cf, l) {
			t.Errorf("Corefile lacks %q:\n%s", l, cf)
		}
	}
	d.View = "a b"
	if _, err := NodeDNSCorefile(d); err == nil {
		t.Error("a view with a space: no error")
	}
}

// TestGKEFirstDNSForwardsRestartCoreDNS: the first Corefile write of a
// Kubernetes Engine cluster restarts its CoreDNS, whose pods would take
// up to 45 seconds each to load it with kind's plain reload line; later
// writes, under reload 2s 1s, do not.
func TestGKEFirstDNSForwardsRestartCoreDNS(t *testing.T) {
	for _, tc := range []struct {
		corefile string
		restart  bool
	}{{kindCorefile, true}, {strings.Replace(kindCorefile, "    reload\n", "    reload 2s 1s\n", 1), false}} {
		cm, _ := json.Marshal(map[string]any{"data": map[string]string{"Corefile": tc.corefile}})
		r := newRunner()
		g := &GKE{Dir: t.TempDir(), Runner: r}
		kind := OwnerPrefix + "gke-1"
		r.script("kubectl --kubeconfig "+g.kubeconfig(kind)+" -n kube-system get configmap coredns", string(cm), nil)
		f := DNSForward{Zones: []string{"corp.internal."}, Target: "192.168.65.254:9077", View: "gke=" + kind, Root: true}
		if err := g.SetDNSForwards(context.Background(), kind, f); err != nil {
			t.Fatal(err)
		}
		if got := r.ran("rollout restart deployment coredns"); got != tc.restart {
			t.Errorf("restarted %v, want %v; calls %v", got, tc.restart, r.calls)
		}
		if tc.restart && !r.ran("rollout status deployment coredns") {
			t.Errorf("no wait for the restart: %v", r.calls)
		}
	}
}
