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

// TestAlloyDBPublicIPThroughThePage2462 (#2462), in the sql shard. Public
// IP as Google's pages have it (connect-public-ip): Create cluster's
// primary with Connectivity's Enable Public IP and an Authorized external
// network, which the Admin API answers as the instance's network_config
// with a public IP address, shown in the cluster's Connectivity; the
// primary row's Edit refuses a private network on the form, and clearing
// Enable Public IP, Update instance, takes the address and the list away.
// The Edit dialog with public IP on meets WCAG 2.1 AA.
func TestAlloyDBPublicIPThroughThePage2462(t *testing.T) {
	needService(t, "alloydb")
	project := uniqueProject(t)
	cluster := "projects/" + project + "/locations/us-central1/clusters/pip-cl"
	instance := cluster + "/instances/primary"
	type netConfig struct {
		EnablePublicIP bool `json:"enablePublicIp"`
		Authorized     []struct {
			CidrRange string `json:"cidrRange"`
		} `json:"authorizedExternalNetworks"`
	}
	var in struct {
		State           string    `json:"state"`
		PublicIPAddress string    `json:"publicIpAddress"`
		NetworkConfig   netConfig `json:"networkConfig"`
	}
	read := func() {
		t.Helper()
		in.State, in.PublicIPAddress, in.NetworkConfig = "", "", netConfig{}
		if r, err := instanceHTTP.Get("http://" + endpoint(t, envAlloyDBBrowser) + "/v1/" + instance); err == nil {
			_ = json.NewDecoder(r.Body).Decode(&in)
			r.Body.Close()
		}
	}
	waitReady := func(what string, ok func() bool) {
		t.Helper()
		for deadline := time.Now().Add(8 * time.Minute); ; {
			read()
			if in.State == "READY" && ok() {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("%s: the primary is %s, %+v, public IP %q", what, in.State, in.NetworkConfig, in.PublicIPAddress)
			}
			time.Sleep(3 * time.Second)
		}
	}

	p := open(t)
	p.navigate("/alloydb/clusters/create?project=" + project)
	alloyDBSubmitCluster(p, map[string]string{"clusterId": "pip-cl", "password": "burrow-pw", "version": "POSTGRES_16", "instanceId": "primary",
		"publicIp": "true", "authorizedNetworks": "203.0.113.0/24"})
	p.waitFor(listedRow("/alloydb/clusters", "pip-cl"))
	t.Cleanup(func() {
		b, _ := json.Marshal(map[string]any{"Path": []string{cluster}, "Action": "delete", "Values": map[string]string{}})
		_, _ = consoleDo(t, http.MethodPost, "/api/actions/alloydb?project="+url.QueryEscape(project), string(b))
	})
	waitReady("after Create cluster", func() bool { return in.NetworkConfig.EnablePublicIP && in.PublicIPAddress != "" })
	if a := in.NetworkConfig.Authorized; len(a) != 1 || a[0].CidrRange != "203.0.113.0/24" {
		t.Errorf("the primary's authorized external networks = %+v, want 203.0.113.0/24", a)
	}
	public := in.PublicIPAddress

	// The cluster's Connectivity shows the address and the list.
	code, body := consoleDo(t, http.MethodGet, "/api/detail/alloydb?"+url.Values{"project": {project}, "name": {cluster}}.Encode(), "")
	if code != http.StatusOK {
		t.Fatalf("the cluster's detail = %d: %s", code, body)
	}
	for _, want := range []string{`"Public IP Connectivity"`, `"Public IP address"`, `"` + public + `"`, `"203.0.113.0/24"`} {
		if !strings.Contains(body, want) {
			t.Errorf("the cluster's Connectivity has no %s: %.3000s", want, body)
		}
	}

	p.navigate("/alloydb/clusters?project=" + project)
	p.waitFor(listedRow("/alloydb/clusters", "pip-cl"))
	p.follow(cluster)
	var clusterPath string
	p.eval(`location.pathname + location.search`, &clusterPath)
	p.navigate(clusterPath + "&tab=instances")
	openInstanceEdit := `(() => { const r = [...document.querySelectorAll("#view tbody tr")].find((r) => [...r.querySelectorAll("td, th")].some((c) => c.textContent.trim() === "primary"));
		r.querySelector(".overflow-trigger").click();
		[...document.querySelectorAll(".overflow-item")].find((b) => b.textContent.trim() === "Edit").click(); })()`
	p.waitFor(`document.querySelector("#view tbody tr .overflow-trigger") !== null`)
	p.eval(openInstanceEdit, nil)
	p.waitFor(`document.querySelector(".modal.is-open #f-publicIp") !== null`)
	var filled struct {
		On   bool
		Nets string
	}
	p.eval(`({ On: document.querySelector(".modal.is-open #f-publicIp").checked, Nets: document.querySelector(".modal.is-open #f-authorizedNetworks").value })`, &filled)
	if !filled.On || filled.Nets != "203.0.113.0/24" {
		t.Errorf("Edit's Connectivity is filled with %+v, want Enable Public IP checked and 203.0.113.0/24", filled)
	}
	// A private network is refused, on the form: the action's 400 is
	// that refusal (first run 2026-12-05, #2548).
	p.expected = append(p.expected, "status of 400 (Bad Request) http://"+endpoint(t, envConsole)+"/api/actions/alloydb?project="+project)
	p.setField(".modal.is-open #f-authorizedNetworks", "10.0.0.0/8")
	p.clickText(".modal.is-open button[type=submit]", "Update instance")
	p.waitForWithin(`[...document.querySelectorAll(".modal.is-open .form-error")].some((e) => !e.hidden && e.textContent.includes("private network"))`, 2*time.Minute)
	read()
	if a := in.NetworkConfig.Authorized; len(a) != 1 || a[0].CidrRange != "203.0.113.0/24" {
		t.Errorf("the refused Edit changed the authorized networks: %+v", a)
	}
	// Clearing Enable Public IP takes the address and the list away.
	p.setField(".modal.is-open #f-publicIp", "false")
	p.clickText(".modal.is-open button[type=submit]", "Update instance")
	p.waitForWithin(`document.querySelector(".modal.is-open") === null`, 3*time.Minute)
	waitReady("after clearing Enable Public IP", func() bool { return !in.NetworkConfig.EnablePublicIP })
	if in.PublicIPAddress != "" || len(in.NetworkConfig.Authorized) != 0 {
		t.Errorf("public IP disabled, the primary still has address %q and networks %+v", in.PublicIPAddress, in.NetworkConfig.Authorized)
	}

	auditScreens(t, []a11yPage{
		{"AlloyDB Edit instance with public IP", clusterPath + "&tab=instances", settled + ` && document.querySelector("#view tbody tr .overflow-trigger") !== null`,
			`(() => { ` + strings.TrimSuffix(strings.TrimPrefix(openInstanceEdit, "(() => { "), " })()") + `;
				setTimeout(() => { const f = document.querySelector(".modal.is-open #f-publicIp");
					if (f) { f.checked = true; f.dispatchEvent(new Event("change", { bubbles: true })); } }, 200); })()`},
	})
}
