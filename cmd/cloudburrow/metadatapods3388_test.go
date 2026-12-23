package main

import (
	"context"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cloudburrow/cloudburrow/internal/config"
	"github.com/cloudburrow/cloudburrow/internal/metadata"
)

// A pod at an address of the instance's cluster is told the account its
// containers' GCE_METADATA_HOST names, when that is an account host the
// instance issued (#3388); any other pod, a pod on its node's network, two
// pods at one address, or a pod of another cluster, nobody (the server then
// names the Compute Engine default service account).
func TestMetadataPodsResolve3388(t *testing.T) {
	const sa = "runner@demo.iam.gserviceaccount.com"
	label := metadata.AccountHostLabel(sa)
	known := func(l string) (string, bool) { return sa, l == label }
	pod := func(host, phase string, hostNet bool) string {
		hn := "false"
		if hostNet {
			hn = "true"
		}
		return `{"spec":{"hostNetwork":` + hn + `,"containers":[{"env":[{"name":"X","value":"y"},{"name":"GCE_METADATA_HOST","value":"` + host + `"}]},{"env":[]}]},"status":{"phase":"` + phase + `"}}`
	}
	list := func(items ...string) string { return `{"items":[` + strings.Join(items, ",") + `]}` }
	for _, tc := range []struct {
		name, list string
		want       string
	}{
		{"a Cloud Run revision", list(pod(label+".cloudburrow-run.svc.cluster.local:9004", "Running", false)), sa},
		{"pending", list(pod(label+".cloudburrow-run.svc.cluster.local:9004", "Pending", false)), sa},
		{"with a finished pod of the address", list(pod("x", "Succeeded", false), pod(label+":9004", "Running", false)), sa},
		{"an unkeyed label", list(pod("cloudburrow-sa-0123456789abcdef.cloudburrow-run.svc.cluster.local:9004", "Running", false)), ""},
		{"cloudburrow-host", list(pod("cloudburrow-host.cloudburrow.svc.cluster.local:9004", "Running", false)), ""},
		{"on the node's network", list(pod(label+":9004", "Running", true)), ""},
		{"two live pods", list(pod(label+":9004", "Running", false), pod("x", "Running", false)), ""},
		{"none", list(), ""},
		{"not JSON", "nope", ""},
	} {
		got, ok := podAccountFromList(tc.list, known)
		if got != tc.want || ok != (tc.want != "") {
			t.Errorf("%s: %q %v, want %q", tc.name, got, ok, tc.want)
		}
	}

	// kubectl is asked with the instance's own kubeconfig, by the pod's
	// address, and only for the instance's cluster.
	cfg := config.Default()
	cfg.Name = "demo"
	cfg.StateDir = t.TempDir()
	r := &recordingKubectl{out: list(pod(label+":9004", "Running", false))}
	p := &metadataPods{cfg: cfg, docker: r, label: known}
	if got, ok := p.resolve(context.Background(), cfg.ClusterName(), netip.MustParseAddr("10.244.0.7")); !ok || got != sa {
		t.Errorf("resolve = %q %v", got, ok)
	}
	if len(r.calls) != 1 || !strings.Contains(r.calls[0], "--kubeconfig "+cfg.KubeconfigPath()) || !strings.Contains(r.calls[0], "--field-selector status.podIP=10.244.0.7") {
		t.Errorf("kubectl calls = %q", r.calls)
	}
	if _, ok := p.resolve(context.Background(), "cloudburrow-other", netip.MustParseAddr("10.244.0.7")); ok || len(r.calls) != 1 {
		t.Error("a pod of another cluster was looked up in the instance's")
	}

	// The node relay token files are owner-only.
	creds, err := metadata.LoadOrCreate(filepath.Join(cfg.StateDir, "creds"), "demo", "http://127.0.0.1:1/token")
	if err != nil {
		t.Fatal(err)
	}
	f, err := metadataRelayTokenFile(cfg, creds, cfg.ClusterName())
	if err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(f)
	fi, _ := os.Stat(f)
	di, _ := os.Stat(filepath.Dir(f))
	if strings.TrimSpace(string(b)) != creds.NodeRelayToken(cfg.ClusterName()) || fi.Mode().Perm() != 0o600 || di.Mode().Perm() != 0o700 {
		t.Errorf("the token file: mode %v, dir %v", fi.Mode(), di.Mode())
	}
	if _, err := metadataRelayTokenFile(cfg, creds, "../x"); err == nil {
		t.Error("a cluster name with a path was written")
	}
}

type recordingKubectl struct {
	out   string
	calls []string
}

func (r *recordingKubectl) Run(_ context.Context, name string, args ...string) (string, error) {
	r.calls = append(r.calls, name+" "+strings.Join(args, " "))
	return r.out, nil
}
