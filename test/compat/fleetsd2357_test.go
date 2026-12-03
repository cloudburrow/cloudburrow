//go:build compat

package compat

import (
	"context"
	"encoding/json"
	"net/url"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/container/apiv1/containerpb"
	sdpb "cloud.google.com/go/servicedirectory/apiv1/servicedirectorypb"
	dnsv1 "google.golang.org/api/dns/v1"
	gkehub "google.golang.org/api/gkehub/v1"
	"google.golang.org/api/option"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/fieldmaskpb"

	"github.com/cloudburrow/cloudburrow/internal/resource"
)

// fleetClient is the official google.golang.org/api/gkehub/v1 client, at
// the Kubernetes Engine port's /gkehub/, without credentials.
func fleetClient(t *testing.T, h *Harness) *gkehub.Service {
	t.Helper()
	addr := h.Endpoint(EnvGKE)
	svc, err := gkehub.NewService(context.Background(), option.WithEndpoint("http://"+addr+"/gkehub/"), option.WithoutAuthentication())
	if err != nil {
		t.Fatal(err)
	}
	return svc
}

// TestGKEServicesRegisteredInServiceDirectory2357 (#2357 round 5, gke
// shard): Service Directory for GKE end to end with the official clients.
// A cluster made with fleet.project is its fleet's membership (gkehub/v1
// memberships); the servicedirectory feature (gkehub/v1 features) gives
// it the ServiceDirectoryRegistrationPolicy resource; a policy selecting
// labelled Services registers a ClusterIP Service (its cluster IP, the
// synced annotation, the cluster's network) and a NodePort one (the node
// running its pods, the node port) in the fleet project's namespace of
// the Kubernetes namespace's name (servicedirectory/apiv1), which the API
// cannot change; a Service Directory zone on that namespace answers a pod
// with the Service's cluster IP; the feature reports the membership OK;
// unlabelling a Service withdraws it, and disabling the feature the rest.
//
// covers: gkehub.projects.locations.memberships.get, gkehub.projects.locations.memberships.list, gkehub.projects.locations.features.create, gkehub.projects.locations.features.get, gkehub.projects.locations.features.delete, gkehub.projects.locations.operations.get
func TestGKEServicesRegisteredInServiceDirectory2357(t *testing.T) {
	h := New(t)
	g, _ := gkeClients(t, h)
	hub := fleetClient(t, h)
	dnsSvc := dnsClient(t, h)
	sd := sdClients(t, h)["grpc"]
	if _, err := exec.LookPath("kubectl"); err != nil {
		t.Skip("kubectl is required")
	}
	instance := strings.TrimSpace(os.Getenv("CLOUDBURROW_TEST_CLUSTER"))
	if instance == "" {
		t.Skip("CLOUDBURROW_TEST_CLUSTER is not set: the probe is loaded into the cluster by kind")
	}
	ctx := context.Background()
	p := h.Project()
	num := strconv.FormatInt(resource.ProjectNumber(p), 10)
	sfx := dnsSuffix()
	const zone, cluster, region = "us-central1-c", "sdgke-2357", "us-central1"
	parent := "projects/" + p + "/locations/" + zone
	name := parent + "/clusters/" + cluster
	feature := "projects/" + p + "/locations/global/features/servicedirectory"
	sdNS := "projects/" + p + "/locations/" + region + "/namespaces/upgrade"
	sdZone := "ct-sdgke-" + sfx
	t.Cleanup(func() {
		dnsDeleteZone(dnsSvc, p, sdZone)
		_, _ = hub.Projects.Locations.Features.Delete(feature).Force(true).Do()
		if op, err := g.DeleteCluster(context.Background(), &containerpb.DeleteClusterRequest{Name: name}); err == nil {
			gkeWait(t, g, p, zone, op)
		}
		_ = sd.reg.DeleteNamespace(context.Background(), &sdpb.DeleteNamespaceRequest{Name: sdNS})
	})
	op, err := g.CreateCluster(ctx, &containerpb.CreateClusterRequest{Parent: parent, Cluster: &containerpb.Cluster{
		Name: cluster, MaintenancePolicy: gkeNoAutoUpgrade(), Fleet: &containerpb.Fleet{Project: p},
		MasterAuth: &containerpb.MasterAuth{ClientCertificateConfig: &containerpb.ClientCertificateConfig{IssueClientCertificate: true}},
		NodePools:  []*containerpb.NodePool{{Name: "default-pool", InitialNodeCount: 1}}}})
	if err != nil {
		t.Fatal(err)
	}
	gkeWait(t, g, p, zone, op)
	c, err := g.GetCluster(ctx, &containerpb.GetClusterRequest{Name: name})
	if err != nil {
		t.Fatal(err)
	}
	membership := "projects/" + p + "/locations/" + region + "/memberships/" + cluster
	if want := "//gkehub.googleapis.com/projects/" + num + "/locations/" + region + "/memberships/" + cluster; c.GetFleet().GetMembership() != want {
		t.Errorf("fleet.membership = %q, want %q", c.GetFleet().GetMembership(), want)
	}
	m, err := hub.Projects.Locations.Memberships.Get(membership).Do()
	if err != nil {
		t.Fatal(err)
	}
	if m.Endpoint == nil || m.Endpoint.GkeCluster == nil || m.Endpoint.GkeCluster.ResourceLink != "//container.googleapis.com/"+name || m.State.Code != "READY" {
		t.Errorf("membership = %+v", m)
	}
	ml, err := hub.Projects.Locations.Memberships.List("projects/" + p + "/locations/-").Do()
	if err != nil || len(ml.Resources) != 1 {
		t.Errorf("memberships list = %+v, %v", ml, err)
	}
	if _, err := hub.Projects.Locations.Memberships.Create("projects/"+p+"/locations/"+region, &gkehub.Membership{}).MembershipId("x").Do(); err == nil ||
		!strings.Contains(err.Error(), "501") {
		t.Errorf("membership create: %v, want 501", err)
	}

	// The feature.
	fop, err := hub.Projects.Locations.Features.Create("projects/"+p+"/locations/global", &gkehub.Feature{}).FeatureId("servicedirectory").Do()
	if err != nil {
		t.Fatal(err)
	}
	if !fop.Done {
		t.Errorf("feature operation = %+v", fop)
	}
	if got, err := hub.Projects.Locations.Operations.Get(fop.Name).Do(); err != nil || !got.Done {
		t.Errorf("operation get = %+v, %v", got, err)
	}
	if _, err := hub.Projects.Locations.Features.Create("projects/"+p+"/locations/global", &gkehub.Feature{}).FeatureId("servicedirectory").Do(); err == nil ||
		!strings.Contains(err.Error(), "409") {
		t.Errorf("second create: %v, want 409", err)
	}

	kc := gkeKubeconfig(t, c)
	gkeDeployProbe(ctx, t, instance, name, kc)
	// The CustomResourceDefinition comes with the feature.
	if !dnsEventually(60*time.Second, func() bool {
		return exec.Command("kubectl", "--kubeconfig", kc, "get", "crd", "servicedirectoryregistrationpolicies.networking.gke.io").Run() == nil
	}) {
		t.Fatal("the ServiceDirectoryRegistrationPolicy resource was not installed")
	}
	gkeKubectl(t, kc, `apiVersion: networking.gke.io/v1alpha1
kind: ServiceDirectoryRegistrationPolicy
metadata: {name: default, namespace: upgrade}
spec:
  resources:
  - kind: Service
    selector:
      matchLabels: {sd-import: "true"}
    annotationsToSync: [tier]
---
apiVersion: v1
kind: Service
metadata: {name: probe-np, namespace: upgrade, labels: {sd-import: "true"}}
spec:
  type: NodePort
  selector: {app: probe}
  ports: [{port: 80, targetPort: 8080}]
`, "apply", "-f", "-")
	gkeKubectl(t, kc, "", "-n", "upgrade", "label", "service", "probe", "sd-import=true")
	gkeKubectl(t, kc, "", "-n", "upgrade", "annotate", "service", "probe", "tier=frontend", "other=no")
	clusterIP := gkeKubectl(t, kc, "", "-n", "upgrade", "get", "service", "probe", "-o", "jsonpath={.spec.clusterIP}")
	nodePort := gkeKubectl(t, kc, "", "-n", "upgrade", "get", "service", "probe-np", "-o", "jsonpath={.spec.ports[0].nodePort}")
	// The nodes running the probe's pods, by internal address.
	nodeIPs := map[string]bool{}
	for _, n := range strings.Fields(gkeKubectl(t, kc, "", "-n", "upgrade", "get", "pods", "-l", "app=probe", "-o", "jsonpath={.items[*].spec.nodeName}")) {
		nodeIPs[gkeKubectl(t, kc, "", "get", "node", n, "-o", `jsonpath={.status.addresses[?(@.type=="InternalIP")].address}`)] = true
	}
	network := "projects/" + num + "/locations/global/networks/default"

	resolve := func(svc string) []*sdpb.Endpoint {
		r, err := sd.lookup.ResolveService(ctx, &sdpb.ResolveServiceRequest{Name: sdNS + "/services/" + svc})
		if err != nil {
			return nil
		}
		return r.GetService().GetEndpoints()
	}
	if !dnsEventually(90*time.Second, func() bool {
		eps := resolve("probe")
		return len(eps) == 1 && eps[0].GetAddress() == clusterIP
	}) {
		t.Fatalf("the ClusterIP Service resolves to %v; want %s:80", resolve("probe"), clusterIP)
	}
	ep := resolve("probe")[0]
	if ep.GetPort() != 80 || ep.GetNetwork() != network || ep.GetAnnotations()["tier"] != "frontend" || ep.GetAnnotations()["other"] != "" ||
		!strings.HasPrefix(ep.GetName(), sdNS+"/services/probe/endpoints/"+cluster+"-") {
		t.Errorf("the ClusterIP Service's endpoint = %v", ep)
	}
	if !dnsEventually(60*time.Second, func() bool {
		eps := resolve("probe-np")
		if len(eps) != len(nodeIPs) {
			return false
		}
		for _, e := range eps {
			if !nodeIPs[e.GetAddress()] || strconv.Itoa(int(e.GetPort())) != nodePort {
				return false
			}
		}
		return true
	}) {
		t.Errorf("the NodePort Service resolves to %v; want the nodes %v at port %s", resolve("probe-np"), nodeIPs, nodePort)
	}
	// What the integration registered is not the API's to change.
	_, err = sd.reg.UpdateEndpoint(ctx, &sdpb.UpdateEndpointRequest{Endpoint: &sdpb.Endpoint{Name: ep.GetName(), Port: 81},
		UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"port"}}})
	if status.Code(err) != codes.FailedPrecondition {
		t.Errorf("updating a registered endpoint: %v, want FAILED_PRECONDITION", err)
	}
	// The feature's state for the membership.
	if !dnsEventually(30*time.Second, func() bool {
		f, err := hub.Projects.Locations.Features.Get(feature).Do()
		if err != nil {
			return false
		}
		st, ok := f.MembershipStates["projects/"+num+"/locations/"+region+"/memberships/"+cluster]
		return ok && st.State != nil && st.State.Code == "OK"
	}) {
		f, _ := hub.Projects.Locations.Features.Get(feature).Do()
		t.Errorf("the feature's membership states = %+v", f)
	}

	// A pod resolves the Service through a Service Directory zone.
	sdDomain := "sdgke" + sfx + ".internal."
	if _, err := dnsSvc.ManagedZones.Create(p, &dnsv1.ManagedZone{Name: sdZone, DnsName: sdDomain, Description: "", Visibility: "private",
		PrivateVisibilityConfig: &dnsv1.ManagedZonePrivateVisibilityConfig{Networks: []*dnsv1.ManagedZonePrivateVisibilityConfigNetwork{{NetworkUrl: c.GetNetworkConfig().GetNetwork()}}},
		ServiceDirectoryConfig: &dnsv1.ManagedZoneServiceDirectoryConfig{Namespace: &dnsv1.ManagedZoneServiceDirectoryConfigNamespace{
			NamespaceUrl: "https://servicedirectory.googleapis.com/v1/" + sdNS}}}).Do(); err != nil {
		t.Fatal(err)
	}
	lookup := func(host string) string {
		out, err := exec.Command("kubectl", "--kubeconfig", kc, "get", "--raw",
			"/api/v1/namespaces/upgrade/services/probe:80/proxy/lookup?name="+url.QueryEscape(host)).CombinedOutput()
		if err != nil {
			return "kubectl: " + err.Error() + ": " + string(out)
		}
		var v struct {
			Addrs []string `json:"addrs"`
			Error string   `json:"error"`
		}
		if err := json.Unmarshal(out, &v); err != nil {
			return string(out)
		}
		if v.Error != "" {
			return "error: " + v.Error
		}
		return strings.Join(v.Addrs, ",")
	}
	if !dnsEventually(90*time.Second, func() bool { return lookup("probe."+sdDomain) == clusterIP }) {
		t.Errorf("the pod resolves probe.%s to %q; want %s", sdDomain, lookup("probe."+sdDomain), clusterIP)
	}

	// Unlabelled, the Service is withdrawn.
	gkeKubectl(t, kc, "", "-n", "upgrade", "label", "service", "probe", "sd-import-")
	if !dnsEventually(60*time.Second, func() bool {
		_, err := sd.reg.GetService(ctx, &sdpb.GetServiceRequest{Name: sdNS + "/services/probe"})
		return status.Code(err) == codes.NotFound
	}) {
		t.Error("the unlabelled Service is still registered")
	}
	// Disabled, the feature takes the rest with it.
	if _, err := hub.Projects.Locations.Features.Delete(feature).Do(); err != nil {
		t.Fatal(err)
	}
	if !dnsEventually(60*time.Second, func() bool {
		_, err := sd.reg.GetService(ctx, &sdpb.GetServiceRequest{Name: sdNS + "/services/probe-np"})
		return status.Code(err) == codes.NotFound
	}) {
		t.Error("the NodePort Service is still registered after the feature was disabled")
	}
}
