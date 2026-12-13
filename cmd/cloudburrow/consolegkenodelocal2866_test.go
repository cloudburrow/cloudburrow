package main

import (
	"context"
	"testing"
	"time"

	"cloud.google.com/go/container/apiv1/containerpb"

	"github.com/cloudburrow/cloudburrow/internal/console"
	"github.com/cloudburrow/cloudburrow/internal/service/gke"
)

// TestGKENodeLocalDNSCacheOnTheConsole2866: Create cluster's Standard
// Networking has Enable NodeLocal DNSCache under Advanced networking
// options, which sends addonsConfig.dnsCacheConfig.enabled; the details
// page shows NodeLocal DNSCache, and Edit DNS provider on the DNS
// provider row turns it off and on again (an UPDATE_CLUSTER each). An
// Autopilot cluster shows it enabled, with no edit.
func TestGKENodeLocalDNSCacheOnTheConsole2866(t *testing.T) {
	ctx := context.Background()
	api, err := gke.NewServer(&consoleGKEBackend{}, gke.Options{Instance: "cloudburrow-t", Versions: []gke.Version{{GKE: "1.36.4-gke.0", Image: "kindest/node:v1.36.4"}}})
	if err != nil {
		t.Fatal(err)
	}
	defer api.Close()
	p := gkeClustersProvider{name: "cloudburrow-t", kubeconfig: "/nonexistent", svc: &gkeService{api: api}, gkeDir: t.TempDir()}

	_, fields := p.CreateForm()
	var box *console.Field
	for i := range fields {
		if fields[i].Name == "nodeLocal" {
			box = &fields[i]
		}
	}
	if box == nil || box.Label != "Enable NodeLocal DNSCache" || box.Type != "checkbox" || box.Section != "Networking" ||
		box.Subsection != "Advanced networking options" || box.ShowWhen != "mode=Standard" || box.Default != "true" {
		t.Fatalf("Create cluster's NodeLocal DNSCache field: %+v", box)
	}

	wait := func(name string) *containerpb.Cluster {
		t.Helper()
		deadline := time.Now().Add(10 * time.Second)
		for {
			c, err := api.GetCluster(ctx, &containerpb.GetClusterRequest{Name: name})
			if err == nil && c.GetStatus() == containerpb.Cluster_RUNNING {
				return c
			}
			if time.Now().After(deadline) {
				t.Fatalf("%s is not running: %v %v", name, c.GetStatus(), err)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	row := func(name string) string {
		t.Helper()
		d, err := p.Detail(ctx, "pc", []string{name})
		if err != nil {
			t.Fatal(err)
		}
		for _, s := range d.Sections {
			for _, g := range s.Groups {
				for _, prop := range g.Properties {
					if prop.Label == "DNS provider" && prop.Action != "dnsprovider" {
						t.Errorf("DNS provider's action = %q", prop.Action)
					}
					if prop.Label == "NodeLocal DNSCache" {
						return prop.Value
					}
				}
			}
		}
		t.Fatal("no NodeLocal DNSCache row")
		return ""
	}
	action := func(name string) console.Action {
		t.Helper()
		for _, a := range p.DetailActions(ctx, "pc", []string{name}) {
			if a.ID == "dnsprovider" {
				return a
			}
		}
		t.Fatal("no Edit DNS provider")
		return console.Action{}
	}
	defaults := func(a console.Action) map[string]string {
		out := map[string]string{}
		for _, f := range a.Fields {
			out[f.Name] = f.Default
		}
		return out
	}

	// Standard, checked.
	if _, err := p.Create(ctx, "pc", map[string]string{"mode": "Standard", "name": "nl-1", "locationType": "Zonal", "zone": "us-central1-a", "nodes": "1", "nodeLocal": "true"}); err != nil {
		t.Fatal(err)
	}
	name := "projects/pc/locations/us-central1-a/clusters/nl-1"
	if c := wait(name); !c.GetAddonsConfig().GetDnsCacheConfig().GetEnabled() {
		t.Fatalf("the checked box's cluster: addonsConfig %v", c.GetAddonsConfig())
	}
	if got := row("nl-1"); got != "Enabled" {
		t.Errorf("NodeLocal DNSCache row = %q, want Enabled", got)
	}
	a := action("nl-1")
	v := defaults(a)
	if a.Unavailable != "" || a.Submit != "Save changes" || v["dns"] != "Kube-dns" || v["nodeLocal"] != "true" {
		t.Fatalf("Edit DNS provider: %+v", a)
	}
	v["nodeLocal"] = "false"
	if err := p.ActAt(ctx, "pc", []string{"nl-1"}, "dnsprovider", v); err != nil {
		t.Fatalf("disabling: %v", err)
	}
	if c := wait(name); c.GetAddonsConfig().GetDnsCacheConfig().GetEnabled() {
		t.Errorf("after disabling: addonsConfig %v", c.GetAddonsConfig())
	}
	if got := row("nl-1"); got != "Disabled" {
		t.Errorf("NodeLocal DNSCache row after disabling = %q", got)
	}
	ops, _ := api.ListOperations(ctx, &containerpb.ListOperationsRequest{Parent: "projects/pc/locations/-"})
	updates := 0
	for _, op := range ops.GetOperations() {
		if op.GetOperationType() == containerpb.Operation_UPDATE_CLUSTER && op.GetTargetLink() != "" {
			updates++
		}
	}
	if updates == 0 {
		t.Error("disabling ran no UPDATE_CLUSTER operation")
	}
	// Saving with nothing changed is no update.
	if err := p.ActAt(ctx, "pc", []string{"nl-1"}, "dnsprovider", defaults(action("nl-1"))); err != nil {
		t.Errorf("an unchanged save: %v", err)
	}

	// Standard, unchecked: the add-on disabled, although 1.36.4-gke.0
	// enables it by default (#2880).
	if _, err := p.Create(ctx, "pc", map[string]string{"mode": "Standard", "name": "nl-2", "locationType": "Zonal", "zone": "us-central1-a", "nodes": "1"}); err != nil {
		t.Fatal(err)
	}
	if c := wait("projects/pc/locations/us-central1-a/clusters/nl-2"); c.GetAddonsConfig().GetDnsCacheConfig() == nil || c.GetAddonsConfig().GetDnsCacheConfig().GetEnabled() {
		t.Errorf("the unchecked box's cluster: addonsConfig %v", c.GetAddonsConfig())
	}
	if got := row("nl-2"); got != "Disabled" {
		t.Errorf("NodeLocal DNSCache row = %q, want Disabled", got)
	}

	// Autopilot: always on, no edit.
	if _, err := p.Create(ctx, "pc", map[string]string{"mode": "Autopilot", "name": "nl-3", "locationType": "Regional", "region": "us-central1", "nodeLocal": "false"}); err != nil {
		t.Fatal(err)
	}
	wait("projects/pc/locations/us-central1/clusters/nl-3")
	if got := row("nl-3"); got != "Enabled" {
		t.Errorf("Autopilot's NodeLocal DNSCache row = %q, want Enabled", got)
	}
	if a := action("nl-3"); a.Unavailable == "" {
		t.Error("Autopilot's Edit DNS provider is offered")
	}
	if err := p.ActAt(ctx, "pc", []string{"nl-3"}, "dnsprovider", map[string]string{"dns": "Cloud DNS", "nodeLocal": "false"}); err == nil {
		t.Error("Autopilot's DNS provider was saved")
	}
}

// TestGKEWantedDNSConfig2866: the dialog's provider and scope as the
// update the API takes, nil when unchanged.
func TestGKEWantedDNSConfig2866(t *testing.T) {
	kube := &containerpb.Cluster{}
	cloud := &containerpb.Cluster{NetworkConfig: &containerpb.NetworkConfig{DnsConfig: &containerpb.DNSConfig{
		ClusterDns: containerpb.DNSConfig_CLOUD_DNS, ClusterDnsScope: containerpb.DNSConfig_CLUSTER_SCOPE}}}
	if w, err := gkeWantedDNSConfig(kube, map[string]string{"dns": "Kube-dns"}); w != nil || err != nil {
		t.Errorf("kube-dns unchanged: %v %v", w, err)
	}
	if w, _ := gkeWantedDNSConfig(kube, map[string]string{"dns": "Cloud DNS", "dnsScope": "Cluster scope"}); w.GetClusterDns() != containerpb.DNSConfig_CLOUD_DNS ||
		w.GetClusterDnsScope() != containerpb.DNSConfig_CLUSTER_SCOPE {
		t.Errorf("to Cloud DNS: %v", w)
	}
	if _, err := gkeWantedDNSConfig(kube, map[string]string{"dns": "Cloud DNS", "dnsScope": "VPC scope"}); err == nil {
		t.Error("VPC scope without a domain was taken")
	}
	if w, _ := gkeWantedDNSConfig(kube, map[string]string{"dns": "Cloud DNS", "dnsScope": "VPC scope", "dnsDomain": " my.example "}); w.GetClusterDnsDomain() != "my.example" {
		t.Errorf("VPC scope: %v", w)
	}
	if w, err := gkeWantedDNSConfig(cloud, map[string]string{"dns": "Cloud DNS", "dnsScope": "Cluster scope"}); w != nil || err != nil {
		t.Errorf("Cloud DNS unchanged: %v %v", w, err)
	}
	if w, _ := gkeWantedDNSConfig(cloud, map[string]string{"dns": "Kube-dns"}); w.GetClusterDns() != containerpb.DNSConfig_KUBE_DNS {
		t.Errorf("back to kube-dns: %v", w)
	}
}
