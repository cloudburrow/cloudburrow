package compute

import (
	"strings"
	"testing"
)

// TestGlobalInternalDNS (#2350, round 4): VmDnsSetting GlobalDefault in a
// project's metadata, or a VM's, gives global internal names, the global
// search path and hostname, and projects.get's vmDnsSetting; under
// ZonalOnly a global name reaches only VMs of the asker's region and
// project.
func TestGlobalInternalDNS(t *testing.T) {
	s, _ := newTestServer(t, Options{VMs: fakeVMs{}})
	s.SetInternalDNS(true)
	vm := func(name, zone string, meta map[string]string) {
		t.Helper()
		var items []any
		for k, v := range meta {
			items = append(items, obj{"key": k, "value": v})
		}
		if _, err := s.Call("POST", "gd", "zones/"+zone+"/instances", nil, obj{"name": name, "machineType": "zones/" + zone + "/machineTypes/e2-small",
			"disks":             []any{obj{"boot": true, "initializeParams": obj{"sourceImage": "projects/debian-cloud/global/images/family/debian-12"}}},
			"networkInterfaces": []any{obj{"network": "global/networks/default"}}, "metadata": obj{"items": items}}); err != nil {
			t.Fatal(err)
		}
	}
	vm("a", "us-central1-a", nil)
	vm("b", "us-central1-b", nil)
	vm("c", "europe-west1-b", nil)
	vm("g", "europe-west1-b", map[string]string{"VmDnsSetting": "GlobalDefault"})
	const network = "projects/gd/global/networks/default"
	resolves := func(asker InternalAsker, fqdn string) bool {
		_, ok := s.InternalGlobalHost(network, fqdn, asker)
		return ok
	}
	a := InternalAsker{Project: "gd", Zone: "us-central1-a", Name: "a"}
	if !resolves(a, "b.c.gd.internal.") || resolves(a, "c.c.gd.internal.") || resolves(a, "nope.c.gd.internal.") {
		t.Error("zonal DNS: a global name reaches the VMs of the asker's region alone")
	}
	if g := (InternalAsker{Project: "gd", Zone: "europe-west1-b", Name: "g"}); !resolves(g, "a.c.gd.internal.") {
		t.Error("a VM with GlobalDefault reaches every VM by its global name")
	}
	if resolves(InternalAsker{}, "a.c.gd.internal.") {
		t.Error("a pod of a zonal project")
	}
	// A Kubernetes Engine pod asks through its node, a VM of the cluster's
	// project in its zone (#2851): the global names of its region's VMs.
	pod := InternalAsker{Project: "gd", Zone: "us-central1-c", GKEPod: true}
	if !resolves(pod, "a.c.gd.internal.") || !resolves(pod, "b.c.gd.internal.") || resolves(pod, "c.c.gd.internal.") {
		t.Error("a GKE pod under zonal DNS: the global names of its region's VMs alone")
	}
	if resolves(InternalAsker{Project: "other", Zone: "us-central1-c", GKEPod: true}, "a.c.gd.internal.") ||
		resolves(InternalAsker{Project: "gd", GKEPod: true}, "a.c.gd.internal.") {
		t.Error("a GKE pod of another project, or of no zone, reached a zonal project's global name")
	}
	conf := func(name, zone string) string {
		s.mu.Lock()
		defer s.mu.Unlock()
		inst := s.res["projects/gd/zones/"+zone+"/instances/"+name]
		inst["status"] = stRunning
		c, _ := s.vpcConfigLocked(inst, "10.244.0.9")
		return c
	}
	if c := conf("a", "us-central1-a"); !strings.Contains(c, "search us-central1-a.c.gd.internal c.gd.internal google.internal\n") ||
		!strings.Contains(c, " a.us-central1-a.c.gd.internal a\n") {
		t.Errorf("a zonal VM's configuration:\n%s", c)
	}
	if c := conf("g", "europe-west1-b"); !strings.Contains(c, "search c.gd.internal google.internal\n") ||
		!strings.Contains(c, " g.c.gd.internal g.europe-west1-b.c.gd.internal g\n") {
		t.Errorf("a global VM's configuration:\n%s", c)
	}
	p, err := s.Call("GET", "gd", "", nil, nil)
	if err != nil || str(p, "vmDnsSetting") != "ZONAL_ONLY" {
		t.Fatalf("projects.get: %v %v", p, err)
	}
	if _, err := s.Call("POST", "gd", "setCommonInstanceMetadata", nil, obj{"items": []any{obj{"key": "VmDnsSetting", "value": "GlobalDefault"}}}); err != nil {
		t.Fatal(err)
	}
	if p, _ := s.Call("GET", "gd", "", nil, nil); str(p, "vmDnsSetting") != "GLOBAL_DEFAULT" {
		t.Errorf("projects.get after GlobalDefault: %v", p["vmDnsSetting"])
	}
	if !resolves(a, "c.c.gd.internal.") || !resolves(InternalAsker{}, "a.c.gd.internal.") {
		t.Error("a project with GlobalDefault: every VM by its global name")
	}
}

// TestAutomatedPSCRecords (#2350, round 4): Cloud SQL's DNS automation
// records are its automatic endpoints' alone, for Cloud DNS to answer.
func TestAutomatedPSCRecords(t *testing.T) {
	const attach = "projects/123456789012/regions/us-central1/serviceAttachments/a-psc"
	const name = "0123456789ab.abcdefghijklm.us-central1.sql-psc.goog"
	s, _ := newTestServer(t, Options{ServiceAttachment: func(link, consumer string) (PrivateService, bool, bool) {
		if link != attach {
			return PrivateService{}, false, false
		}
		return PrivateService{Port: 5432, TargetIP: "10.96.7.7", TargetPort: 5432, DNSNames: []string{name}}, true, true
	}})
	if _, err := s.Call("POST", "proj", "regions/us-central1/forwardingRules", nil, obj{"name": "manual-ep", "network": "global/networks/default", "target": attach}); err != nil {
		t.Fatal(err)
	}
	auto, err := s.CreateAutoEndpoint(AutoEndpoint{Project: "proj", Region: "us-central1", Name: "sca-auto", Network: "projects/proj/global/networks/default",
		Subnetworks: []string{"projects/proj/regions/us-central1/subnetworks/default"}, Target: attach})
	if err != nil {
		t.Fatal(err)
	}
	recs := s.AutomatedPSCRecords()
	if len(recs) != 1 || recs[0] != (PSCRecord{Network: "projects/proj/global/networks/default", Project: "proj", Name: name + ".", IP: auto.IP}) {
		t.Fatalf("records: %+v", recs)
	}
}
