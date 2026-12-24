//go:build compat

package compat

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	mkpb "cloud.google.com/go/managedkafka/apiv1/managedkafkapb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/cloudburrow/cloudburrow/internal/metadata"
	"github.com/cloudburrow/cloudburrow/internal/resource"
	mk "github.com/cloudburrow/cloudburrow/internal/service/managedkafka"
)

// TestManagedKafkaResetRemovesConnectWorkers (#2401): `cloudburrow reset
// --service managedkafka --project P` removes a running Connect cluster's
// worker pods, and its Kafka cluster's brokers, with their Services and
// volumes: no pod, Service or claim of the project's clusters is left in
// the instance's namespace, and the clusters are gone from the API.
//
// unverified: google.cloud.managedkafka.v1.ManagedKafkaConnect/GetConnectCluster NOT_FOUND: a Connect cluster removed by a project-scoped /admin/reset
// Docs re-read 2026-12-02, still unanswered: https://docs.cloud.google.com/managed-service-for-apache-kafka/docs/connect-cluster/create-connect-cluster
func TestManagedKafkaResetRemovesConnectWorkers(t *testing.T) {
	h := New(t)
	h.Endpoint(EnvManagedKafkaBrokers)
	kc := strings.TrimSpace(os.Getenv(envKubeconfig))
	if kc == "" {
		t.Skipf("%s is not set", envKubeconfig)
	}
	ns := strings.TrimSpace(os.Getenv("CLOUDBURROW_TEST_NAMESPACE"))
	if ns == "" {
		ns = "cloudburrow"
	}
	project := h.Project()
	g := mkClients(t, h)["grpc"]
	cc, _ := mkConnectClients(t, h)
	ctx, cancel := context.WithTimeout(context.Background(), 13*time.Minute)
	defer cancel()
	cl := mkCreate(t, h, g, project, fmt.Sprintf("kr-%d", time.Now().UnixNano()%1e6))
	parent := "projects/" + project + "/locations/us-central1"
	ccName := parent + "/connectClusters/" + fmt.Sprintf("cr-%d", time.Now().UnixNano()%1e6)
	op, err := cc.CreateConnectCluster(ctx, &mkpb.CreateConnectClusterRequest{Parent: parent, ConnectClusterId: ccName[strings.LastIndex(ccName, "/")+1:],
		ConnectCluster: &mkpb.ConnectCluster{KafkaCluster: cl.GetName(),
			CapacityConfig: &mkpb.CapacityConfig{VcpuCount: 3, MemoryBytes: 3 << 30},
			PlatformConfig: &mkpb.ConnectCluster_GcpConfig{GcpConfig: &mkpb.ConnectGcpConfig{AccessConfig: &mkpb.ConnectAccessConfig{
				NetworkConfigs: []*mkpb.ConnectNetworkConfig{{PrimarySubnet: "projects/" + project + "/regions/us-central1/subnetworks/default"}}}}}}})
	if err != nil {
		t.Fatalf("CreateConnectCluster: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
		defer cancel()
		if op, err := cc.DeleteConnectCluster(ctx, &mkpb.DeleteConnectClusterRequest{Name: ccName}); err == nil {
			_ = op.Wait(ctx)
		}
	})
	if got, err := op.Wait(ctx); err != nil || got.GetState() != mkpb.ConnectCluster_ACTIVE {
		t.Fatalf("CreateConnectCluster's operation = %v, %v", got, err)
	}

	brokers, workers := mk.ServerName(cl.GetName()), mk.ConnectServerName(ccName)
	// The workers reach the metadata server as the project's service agent
	// through an alias Service of its own. Its name is an HMAC of the
	// agent's email under the instance's metadata key (#3388), which this
	// process does not hold, so the alias is the Service the provisioner
	// labelled as one and annotated with the agent's email.
	agent := fmt.Sprintf("service-%d@gcp-sa-managedkafka.iam.gserviceaccount.com", resource.ProjectNumber(project))
	alias := ""
	{
		out, err := kubectlRun(kc, "", time.Minute, "-n", ns, "get", "services", "-l", "managedkafka.cloudburrow.dev/metadata-alias=true",
			"-o", `jsonpath={range .items[*]}{.metadata.name}{"\t"}{.metadata.annotations.managedkafka\.cloudburrow\.dev/service-account}{"\n"}{end}`)
		if err != nil {
			t.Fatalf("kubectl get the metadata aliases: %v: %s", err, out)
		}
		for _, l := range strings.Split(strings.TrimSpace(out), "\n") {
			if name, email, ok := strings.Cut(l, "\t"); ok && email == agent && strings.HasPrefix(name, metadata.AccountHostPrefix) {
				alias = name
			}
		}
		if alias == "" {
			t.Fatalf("before the reset, no metadata alias Service in %s names the service agent %s:\n%s", ns, agent, out)
		}
	}
	mine := func(kind string) []string {
		out, err := kubectlRun(kc, "", time.Minute, "-n", ns, "get", kind, "-o", "name")
		if err != nil {
			t.Fatalf("kubectl get %s: %v: %s", kind, err, out)
		}
		var left []string
		for _, n := range strings.Fields(out) {
			short := n[strings.Index(n, "/")+1:]
			if strings.HasPrefix(short, brokers+"-") || short == workers || strings.HasPrefix(short, workers+"-") || short == alias {
				left = append(left, n)
			}
		}
		return left
	}
	if pods := mine("pods"); len(pods) < 1+mk.ConnectWorkers {
		t.Fatalf("before the reset, the clusters' pods = %v: want the brokers and %d workers", pods, mk.ConnectWorkers)
	}
	if svcs := strings.Join(mine("services"), " "); !strings.Contains(svcs, "/"+alias) {
		t.Fatalf("before the reset, the clusters' Services = %s: want the service agent's alias %s", svcs, alias)
	}

	code, body := adminReset(t, h.Endpoint(EnvControl), "service=managedkafka&project="+project)
	if code != http.StatusOK {
		t.Fatalf("reset: %d %s", code, body)
	}
	if _, err := cc.GetConnectCluster(ctx, &mkpb.GetConnectClusterRequest{Name: ccName}); status.Code(err) != codes.NotFound {
		t.Errorf("GetConnectCluster after the project's reset = %v, want NotFound", err)
	}
	if _, err := g.GetCluster(ctx, &mkpb.GetClusterRequest{Name: cl.GetName()}); status.Code(err) != codes.NotFound {
		t.Errorf("GetCluster after the project's reset = %v, want NotFound", err)
	}
	// The pods terminate in their grace period.
	deadline := time.Now().Add(3 * time.Minute)
	var left []string
	for {
		left = nil
		for _, kind := range []string{"pods", "deployments", "services", "persistentvolumeclaims"} {
			left = append(left, mine(kind)...)
		}
		if len(left) == 0 || time.Now().After(deadline) {
			break
		}
		time.Sleep(3 * time.Second)
	}
	if len(left) > 0 {
		t.Errorf("after the project's reset, %s still holds %v", ns, left)
	}
}
