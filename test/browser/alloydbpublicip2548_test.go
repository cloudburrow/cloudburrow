//go:build browser

package browser

import (
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"
)

// TestAlloyDBUseMyIPThroughThePage2548 (#2548), in the sql shard. A
// primary made by Create cluster with public IP; its row's Edit has Use
// my IP beside Authorized external networks, which adds the browser's
// IPv4 address (this machine's, 127.0.0.1) as a /32, and Outbound Public
// IP Connectivity's Enable Outbound Public IP; Update instance gives the
// instance both, and its two outbound addresses, and the row's View
// connectivity configuration shows them.
func TestAlloyDBUseMyIPThroughThePage2548(t *testing.T) {
	needService(t, "alloydb")
	project := uniqueProject(t)
	cluster := "projects/" + project + "/locations/us-central1/clusters/myip-cl"
	instance := cluster + "/instances/primary"
	type netConfig struct {
		EnablePublicIP bool `json:"enablePublicIp"`
		Outbound       bool `json:"enableOutboundPublicIp"`
		Authorized     []struct {
			CidrRange string `json:"cidrRange"`
		} `json:"authorizedExternalNetworks"`
	}
	var in struct {
		State         string    `json:"state"`
		NetworkConfig netConfig `json:"networkConfig"`
		Outbound      []string  `json:"outboundPublicIpAddresses"`
	}
	waitReady := func(what string, ok func() bool) {
		t.Helper()
		for deadline := time.Now().Add(8 * time.Minute); ; {
			in.State, in.NetworkConfig, in.Outbound = "", netConfig{}, nil
			if r, err := instanceHTTP.Get("http://" + endpoint(t, envAlloyDBBrowser) + "/v1/" + instance); err == nil {
				_ = json.NewDecoder(r.Body).Decode(&in)
				r.Body.Close()
			}
			if in.State == "READY" && ok() {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("%s: the primary is %s, %+v", what, in.State, in.NetworkConfig)
			}
			time.Sleep(3 * time.Second)
		}
	}

	p := open(t)
	p.navigate("/alloydb/clusters/create?project=" + project)
	alloyDBSubmitCluster(p, map[string]string{"clusterId": "myip-cl", "password": "burrow-pw", "version": "POSTGRES_16", "instanceId": "primary",
		"publicIp": "true", "authorizedNetworks": "203.0.113.0/24"})
	p.waitFor(listedRow("/alloydb/clusters", "myip-cl"))
	t.Cleanup(func() {
		b, _ := json.Marshal(map[string]any{"Path": []string{cluster}, "Action": "delete", "Values": map[string]string{}})
		_, _ = consoleDo(t, http.MethodPost, "/api/actions/alloydb?project="+url.QueryEscape(project), string(b))
	})
	waitReady("after Create cluster", func() bool { return in.NetworkConfig.EnablePublicIP })

	p.navigate("/alloydb/clusters?project=" + project)
	p.waitFor(listedRow("/alloydb/clusters", "myip-cl"))
	p.follow(cluster)
	var clusterPath string
	p.eval(`location.pathname + location.search`, &clusterPath)
	p.navigate(clusterPath + "&tab=instances")
	rowItem := func(label string) string {
		return `(() => { const r = [...document.querySelectorAll("#view tbody tr")].find((r) => [...r.querySelectorAll("td, th")].some((c) => c.textContent.trim() === "primary"));
		r.querySelector(".overflow-trigger").click();
		[...document.querySelectorAll(".overflow-item")].find((b) => b.textContent.trim() === "` + label + `").click(); })()`
	}
	p.waitFor(`document.querySelector("#view tbody tr .overflow-trigger") !== null`)
	p.eval(rowItem("Edit"), nil)
	p.waitFor(`document.querySelector(".modal.is-open #myip-authorizedNetworks") !== null && document.querySelector(".modal.is-open #f-outboundPublicIp") !== null`)
	var heading bool
	p.eval(`[...document.querySelectorAll(".modal.is-open legend, .modal.is-open h3, .modal.is-open h4")].some((e) => e.textContent.includes("Outbound Public IP Connectivity"))`, &heading)
	if !heading {
		t.Error(`Edit has no "Outbound Public IP Connectivity" heading`)
	}
	p.clickText(".modal.is-open button", "Use my IP")
	p.waitFor(`document.querySelector(".modal.is-open #f-authorizedNetworks").value.includes("/32")`)
	var nets string
	p.eval(`document.querySelector(".modal.is-open #f-authorizedNetworks").value`, &nets)
	if nets != "203.0.113.0/24,127.0.0.1/32" {
		t.Errorf("after Use my IP the list is %q, want 203.0.113.0/24,127.0.0.1/32", nets)
	}
	p.setField(".modal.is-open #f-outboundPublicIp", "true")
	p.clickText(".modal.is-open button[type=submit]", "Update instance")
	p.waitForWithin(`document.querySelector(".modal.is-open") === null`, 3*time.Minute)
	waitReady("after Update instance", func() bool { return in.NetworkConfig.Outbound && len(in.Outbound) == 2 })
	if a := in.NetworkConfig.Authorized; len(a) != 2 || a[1].CidrRange != "127.0.0.1/32" {
		t.Errorf("the primary's authorized external networks = %+v, want 203.0.113.0/24 and 127.0.0.1/32", a)
	}

	// View connectivity configuration shows the outbound addresses.
	p.navigate(clusterPath + "&tab=instances")
	p.waitFor(`document.querySelector("#view tbody tr .overflow-trigger") !== null`)
	p.eval(rowItem("View connectivity configuration"), nil)
	p.waitForWithin(`document.querySelector(".modal.is-open .reveal-value") !== null`, time.Minute)
	var shown string
	p.eval(`document.querySelector(".modal.is-open .reveal-value").textContent`, &shown)
	for _, want := range []string{"Outbound Public IP: Enabled", "Outbound public IP addresses: " + strings.Join(in.Outbound, ", "),
		"Authorized external networks: 203.0.113.0/24, 127.0.0.1/32", "Public IP Connectivity: Enabled"} {
		if !strings.Contains(shown, want) {
			t.Errorf("View connectivity configuration has no %q:\n%s", want, shown)
		}
	}
	p.clickText(".modal.is-open button", "Done")

	auditScreens(t, []a11yPage{
		{"AlloyDB Edit instance with Use my IP and outbound public IP", clusterPath + "&tab=instances", settled + ` && document.querySelector("#view tbody tr .overflow-trigger") !== null`,
			rowItem("Edit")},
	})
}
