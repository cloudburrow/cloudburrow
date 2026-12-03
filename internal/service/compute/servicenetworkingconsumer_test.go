package compute

import (
	"context"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"google.golang.org/api/option"
	sn "google.golang.org/api/servicenetworking/v1"

	"github.com/cloudburrow/cloudburrow/internal/resource"
)

// TestServiceNetworkingConsumerConfig2482 through Google's discovery
// client: networks.get is NOT_FOUND before the connection and then gives
// the ConsumerConfig (the reserved ranges with address and prefix length,
// the peering active, the producer network by number, the used addresses
// with includeUsedIpRanges); updateConsumerConfig sets the consumer flags
// on the network's peering and the producer flags; the VPC Service
// Controls switch is read back after enable and disable.
func TestServiceNetworkingConsumerConfig2482(t *testing.T) {
	s, err := New(Options{})
	if err != nil {
		t.Fatal(err)
	}
	const project = "sn-cfg"
	if _, err := s.Call("POST", project, "global/networks", nil, map[string]any{"name": "app", "autoCreateSubnetworks": false}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Call("POST", project, "global/addresses", nil, map[string]any{"name": "psa", "addressType": "INTERNAL", "purpose": "VPC_PEERING",
		"network": "global/networks/app", "address": "10.95.0.0", "prefixLength": float64(20)}); err != nil {
		t.Fatal(err)
	}
	rel := "projects/" + project + "/global/networks/app"
	s.SetServiceNetworkingUsers(func(network string) []string {
		if network == rel {
			return []string{"10.95.0.5", "10.1.1.1"}
		}
		return nil
	})
	hs := httptest.NewServer(s.ServiceNetworkingHandler())
	defer hs.Close()
	c, err := sn.NewService(context.Background(), option.WithEndpoint(hs.URL+"/"), option.WithoutAuthentication())
	if err != nil {
		t.Fatal(err)
	}
	num := strconv.FormatInt(resource.ProjectNumber(project), 10)
	const svc = "services/servicenetworking.googleapis.com"
	name := svc + "/projects/" + num + "/global/networks/app"
	if _, err := c.Services.Projects.Global.Networks.Get(name).Do(); err == nil || !strings.Contains(err.Error(), "404") {
		t.Fatalf("networks.get before the connection = %v, want 404", err)
	}
	if _, err := c.Services.Projects.Global.Networks.GetVpcServiceControls(name).Do(); err == nil || !strings.Contains(err.Error(), "404") {
		t.Fatalf("getVpcServiceControls before the connection = %v, want 404", err)
	}
	if err := s.CreateServiceNetworkingConnection(rel, []string{"psa"}); err != nil {
		t.Fatal(err)
	}
	cfg, err := c.Services.Projects.Global.Networks.Get(name).IncludeUsedIpRanges(true).Do()
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.ConsumerPeeringActive || len(cfg.ReservedRanges) != 1 || cfg.ReservedRanges[0].Name != "psa" || cfg.ReservedRanges[0].Address != "10.95.0.0" ||
		cfg.ReservedRanges[0].IpPrefixLength != 20 || !strings.HasSuffix(cfg.ProducerNetwork, "/global/networks/servicenetworking") ||
		strings.Join(cfg.UsedIpRanges, ",") != "10.95.0.5/32" || cfg.ConsumerExportCustomRoutes || cfg.ProducerImportCustomRoutes {
		t.Errorf("networks.get = %+v", cfg)
	}
	op, err := c.Services.Projects.Global.Networks.UpdateConsumerConfig(name, &sn.UpdateConsumerConfigRequest{ConsumerConfig: &sn.ConsumerConfig{
		ConsumerExportCustomRoutes: true, ConsumerImportCustomRoutes: true, ProducerImportCustomRoutes: true}}).Do()
	if err != nil || !op.Done || op.Error != nil {
		t.Fatalf("updateConsumerConfig = %+v, %v", op, err)
	}
	cfg, err = c.Services.Projects.Global.Networks.Get(name).Do()
	if err != nil || !cfg.ConsumerExportCustomRoutes || !cfg.ConsumerImportCustomRoutes || !cfg.ProducerImportCustomRoutes ||
		cfg.ProducerExportCustomRoutes || cfg.UsedIpRanges != nil {
		t.Errorf("networks.get after updateConsumerConfig = %+v, %v", cfg, err)
	}
	// The consumer flags are the peering's own, as Compute Engine lists it.
	n, err := s.Call("GET", project, "global/networks/app", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	peered := false
	for _, e := range n["peerings"].([]any) {
		if p := e.(map[string]any); p["name"] == ServiceNetworkingPeering {
			peered = p["exportCustomRoutes"] == true && p["importCustomRoutes"] == true
		}
	}
	if !peered {
		t.Errorf("the peering's custom routes flags are not set: %v", n)
	}
	for _, on := range []bool{true, false} {
		call := c.Services.DisableVpcServiceControls(svc, &sn.DisableVpcServiceControlsRequest{ConsumerNetwork: "projects/" + num + "/global/networks/app"})
		var op *sn.Operation
		if on {
			op, err = c.Services.EnableVpcServiceControls(svc, &sn.EnableVpcServiceControlsRequest{ConsumerNetwork: "projects/" + num + "/global/networks/app"}).Do()
		} else {
			op, err = call.Do()
		}
		if err != nil || !op.Done {
			t.Fatalf("VPC Service Controls %v = %+v, %v", on, op, err)
		}
		got, err := c.Services.Projects.Global.Networks.GetVpcServiceControls(name).Do()
		if err != nil || got.Enabled != on {
			t.Errorf("getVpcServiceControls after %v = %+v, %v", on, got, err)
		}
	}
}
