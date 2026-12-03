//go:build compat

package compat

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/container/apiv1/containerpb"
)

// TestGcloudContainerPrivateClusterFirewallRules2365 (#2365): gcloud,
// configured by gcloud-setup, egress to Google blocked, makes a private
// cluster (`--enable-private-nodes --master-ipv4-cidr`), whose describe
// shows the range and a private endpoint in it; `compute firewall-rules
// list` lists GKE's rules for it (-vms, -all, -master from the range,
// -inkubelet, -exkubelet); `firewall-rules update --enable-logging` turns
// logging on in -vms; an overlapping range is refused; and deleting the
// cluster removes the rules.
// covers: compute.firewalls.list, compute.firewalls.get, compute.firewalls.patch, google.container.v1.ClusterManager/CreateCluster, google.container.v1.ClusterManager/GetCluster, google.container.v1.ClusterManager/DeleteCluster
func TestGcloudContainerPrivateClusterFirewallRules2365(t *testing.T) {
	h := New(t)
	g, _ := gkeClients(t, h) // skips without CLOUDBURROW_TEST_GKE
	computeOpts(t, h)        // skips without CLOUDBURROW_TEST_COMPUTE
	shardEndpoint(h, "CLOUDBURROW_TEST_GKE_SERVICEUSAGE", EnvServiceUsage)
	gcloud := gcloudBinary(t)
	cli := os.Getenv(EnvCLI)
	if cli == "" {
		t.Skipf("%s is not set", EnvCLI)
	}
	gdir := t.TempDir()
	name := gcloudSetup(t, cli, gdir)
	conf, _ := os.ReadFile(filepath.Join(gdir, "configurations", "config_"+name))
	if !strings.Contains(string(conf), "container = http://") || !strings.Contains(string(conf), "compute = http://") {
		t.Fatalf("the configuration lacks the container or compute override:\n%s", conf)
	}
	run := func(args ...string) (string, error) {
		cmd := exec.Command(gcloud, append(args, "--project", h.Project(), "--quiet")...)
		cmd.Env = append(gcloudTargetEnv(toolEnv()), "CLOUDSDK_CONFIG="+gdir, "CLOUDSDK_ACTIVE_CONFIG_NAME="+name,
			"CLOUDSDK_CONTAINER_USE_CLIENT_CERTIFICATE=true", "KUBECONFIG="+filepath.Join(t.TempDir(), "kubeconfig"))
		b, err := cmd.CombinedOutput()
		return string(b), err
	}
	gc := func(args ...string) string {
		t.Helper()
		out, err := run(args...)
		if err != nil {
			t.Fatalf("gcloud %s: %v\n%s", strings.Join(args, " "), err, out)
		}
		return out
	}
	const zone, master = "us-central1-c", "172.16.11.0/28"
	cluster := fmt.Sprintf("gc-priv-%d", time.Now().UnixNano()%1e6)
	full := "projects/" + h.Project() + "/locations/" + zone + "/clusters/" + cluster
	t.Cleanup(func() {
		if op, err := g.DeleteCluster(context.Background(), &containerpb.DeleteClusterRequest{Name: full}); err == nil {
			gkeWait(t, g, h.Project(), zone, op)
		}
	})
	gc("container", "clusters", "create", cluster, "--zone", zone, "--num-nodes", "1", "--issue-client-certificate",
		"--enable-ip-alias", "--enable-private-nodes", "--master-ipv4-cidr", master)
	got := strings.Fields(gc("container", "clusters", "describe", cluster, "--zone", zone,
		"--format=value(privateClusterConfig.enablePrivateNodes,privateClusterConfig.masterIpv4CidrBlock,privateClusterConfig.privateEndpoint,id)"))
	if len(got) != 4 || got[0] != "True" || got[1] != master || !strings.HasPrefix(got[2], "172.16.11.") {
		t.Fatalf("clusters describe privateClusterConfig: %q", got)
	}
	prefix := "gke-" + cluster + "-" + got[3][:8]
	list := func() string {
		return gc("compute", "firewall-rules", "list", "--filter=name~^"+prefix+"-", "--sort-by=name",
			"--format=value(name,sourceRanges.list(),targetTags.list(),priority)")
	}
	rules := list()
	for _, want := range []string{
		prefix + "-all\t", prefix + "-exkubelet\t0.0.0.0/0\t" + prefix + "-node\t1000", prefix + "-inkubelet\t",
		prefix + "-master\t" + master + "\t" + prefix + "-node\t1000", prefix + "-vms\t",
	} {
		if !strings.Contains(rules, want) {
			t.Errorf("firewall-rules list lacks %q:\n%s", want, rules)
		}
	}
	gc("compute", "firewall-rules", "update", prefix+"-vms", "--enable-logging")
	if l := strings.TrimSpace(gc("compute", "firewall-rules", "describe", prefix+"-vms", "--format=value(logConfig.enable)")); l != "True" {
		t.Errorf("-vms logConfig.enable after update = %q", l)
	}
	// Another private cluster on the same range is refused.
	if out, err := run("container", "clusters", "create", cluster+"-b", "--zone", zone, "--num-nodes", "1",
		"--enable-ip-alias", "--enable-private-nodes", "--master-ipv4-cidr", master); err == nil || !strings.Contains(out, "master_ipv4_cidr_block") {
		t.Errorf("a second cluster on %s: %v\n%s", master, err, out)
	}
	gc("container", "clusters", "delete", cluster, "--zone", zone)
	if left := strings.TrimSpace(list()); left != "" {
		t.Errorf("GKE's rules after the cluster's deletion:\n%s", left)
	}
}
