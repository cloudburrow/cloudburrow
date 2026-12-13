package cluster

import (
	"os"
	"testing"

	"sigs.k8s.io/yaml"
)

// clusterConfigPatches are a kind configuration's ClusterConfiguration
// patches by kubeadm API version, each with its controller manager's
// arguments and its API server's certSANs.
func clusterConfigPatches(t *testing.T, path string) map[string]struct {
	args map[string]string
	sans []string
} {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var cfg struct {
		Patches []string `json:"kubeadmConfigPatches"`
	}
	if err := yaml.Unmarshal(b, &cfg); err != nil {
		t.Fatalf("parse %s: %v", path, err)
	}
	out := map[string]struct {
		args map[string]string
		sans []string
	}{}
	for _, p := range cfg.Patches {
		var doc struct {
			APIVersion string `json:"apiVersion"`
			Kind       string `json:"kind"`
			APIServer  struct {
				CertSANs []string `json:"certSANs"`
			} `json:"apiServer"`
			ControllerManager struct {
				ExtraArgs any `json:"extraArgs"`
			} `json:"controllerManager"`
		}
		if err := yaml.Unmarshal([]byte(p), &doc); err != nil {
			t.Fatalf("parse patch %q: %v", p, err)
		}
		if doc.Kind != "ClusterConfiguration" {
			continue
		}
		args := map[string]string{}
		switch a := doc.ControllerManager.ExtraArgs.(type) {
		case []any: // v1beta4: a list of name and value
			for _, e := range a {
				m, _ := e.(map[string]any)
				n, _ := m["name"].(string)
				v, _ := m["value"].(string)
				args[n] = v
			}
		case map[string]any: // v1beta3: a map
			for n, v := range a {
				args[n], _ = v.(string)
			}
		}
		out[doc.APIVersion] = struct {
			args map[string]string
			sans []string
		}{args, doc.APIServer.CertSANs}
	}
	return out
}

// TestKindConfigPatchesEveryKubeadmVersion2794 (#2794): kind v0.33 writes
// a v1beta3 ClusterConfiguration for Kubernetes 1.35 (a Kubernetes Engine
// cluster of the previous minor version, GKEPreviousNodeImage) and v1beta4
// for 1.36, and patches only the document of the patch's own apiVersion.
// Both get the controller manager's arguments, in their own format (node
// IPAM off, the dual-stack node mask, no leader election), and the API
// server's certSANs; a v1beta4 patch alone left a 1.35 cluster's node IPAM
// on, which refused its control plane's pod range, outside the cluster's.
func TestKindConfigPatchesEveryKubeadmVersion2794(t *testing.T) {
	for _, c := range []struct {
		o    ConfigOptions
		want map[string]string
	}{
		{ConfigOptions{PodSubnet: "10.0.0.0/14", NodePodRanges: true},
			map[string]string{"allocate-node-cidrs": "false", "leader-elect": "false", "enable-hostpath-provisioner": "true"}},
		{ConfigOptions{PodSubnet: "10.4.0.0/14,2600:1900:4000:1::/96", NodePodRanges: true},
			map[string]string{"allocate-node-cidrs": "false", "leader-elect": "false"}},
		{ConfigOptions{PodSubnet: "10.4.0.0/14,2600:1900:4000:7f3c:ffff:1234::/96"},
			map[string]string{"node-cidr-mask-size-ipv6": "112", "leader-elect": "false"}},
		{ConfigOptions{PodSubnet: "10.0.0.0/14"},
			map[string]string{"leader-elect": "false", "enable-hostpath-provisioner": "true"}},
	} {
		path, err := WriteConfigOptions(t.TempDir(), c.o)
		if err != nil {
			t.Fatal(err)
		}
		if err := addCertSANs(path, []string{"172.16.0.2"}); err != nil {
			t.Fatal(err)
		}
		patches := clusterConfigPatches(t, path)
		for _, v := range []string{"kubeadm.k8s.io/v1beta3", "kubeadm.k8s.io/v1beta4"} {
			p, ok := patches[v]
			if !ok {
				t.Errorf("%+v: no %s ClusterConfiguration patch", c.o, v)
				continue
			}
			for n, want := range c.want {
				if got, ok := p.args[n]; !ok || got != want {
					t.Errorf("%+v: %s controller manager %s = %q (set %v), want %q", c.o, v, n, got, ok, want)
				}
			}
			if _, on := p.args["allocate-node-cidrs"]; on != c.o.NodePodRanges {
				t.Errorf("%+v: %s sets allocate-node-cidrs %v", c.o, v, on)
			}
			if len(p.sans) != 1 || p.sans[0] != "172.16.0.2" {
				t.Errorf("%+v: %s certSANs %v", c.o, v, p.sans)
			}
		}
	}
}
