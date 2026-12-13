//go:build browser

package browser

import (
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"
)

// TestFirewallPolicyFQDNsThroughTheBrowser2561 (#2561): a global network
// firewall policy's Create firewall rule form has Source FQDNs for an
// ingress rule and Destination FQDNs for an egress rule; rules made with
// them list their names on the policy's page and keep them in the API; a
// wildcard name is refused with Google's error on the form. The form's
// FQDN fields are named.
func TestFirewallPolicyFQDNsThroughTheBrowser2561(t *testing.T) {
	needService(t, "vpc-network-firewall-policies")
	project := uniqueProject(t)
	q := "?project=" + url.QueryEscape(project)
	const list = "/net-security/firewall-manager/firewall-policies/list"
	name := fmt.Sprintf("bfq-%d", time.Now().UnixNano()%1e6)
	t.Cleanup(func() {
		consoleDo(t, http.MethodDelete, "/api/resources/vpc-network-firewall-policies"+q+"&name="+name, "")
	})
	if code, body := consoleDo(t, http.MethodPost, "/api/resources/vpc-network-firewall-policies"+q,
		fmt.Sprintf(`{"name":%q,"scope":"Global"}`, name)); code != http.StatusOK {
		t.Fatalf("create the policy = %d: %s", code, body)
	}

	p := open(t)
	openForm := func() {
		p.navigate(list + "/global/" + name + q)
		p.waitFor(`[...document.querySelectorAll("#view button")].some((b) => b.textContent.trim() === "Create firewall rule")`)
		p.clickText("#view button", "Create firewall rule")
		p.waitFor(`document.querySelector("#f-priority") !== null`)
	}
	openForm()
	for _, u := range p.unnamedControls() {
		t.Errorf("the rule form: an unnamed %s", u)
	}
	p.submitForm(map[string]string{"priority": "100", "direction": "Ingress", "action": "Allow",
		"srcFqdns": "db.corp.internal, cache.corp.internal", "l4": "tcp:5432"}, "priority")
	p.waitFor(`document.querySelector("#view").textContent.includes("cache.corp.internal")`)
	openForm()
	p.submitForm(map[string]string{"priority": "101", "direction": "Egress", "action": "Deny",
		"destFqdns": "blocked.example.com", "l4": "tcp:443"}, "priority")
	p.waitFor(`document.querySelector("#view").textContent.includes("blocked.example.com")`)
	var body string
	p.eval(`document.querySelector("#view").textContent`, &body)
	if !containsAll(body, "db.corp.internal", "tcp:5432", "blocked.example.com", "tcp:443") {
		t.Errorf("the policy's Firewall rules = %q", body)
	}
	code, got := consoleDo(t, http.MethodGet, "/api/detail/vpc-network-firewall-policies"+q+"&name=global&name="+url.QueryEscape(name), "")
	if code != http.StatusOK || !strings.Contains(got, "blocked.example.com") || !strings.Contains(got, "cache.corp.internal") {
		t.Errorf("the policy's detail does not hold the rules' names: %d %s", code, got)
	}

	// A wildcard is refused on the form, its 400 the one error the page
	// reports.
	p.expected = append(p.expected, "status of 400 (Bad Request) http://"+endpoint(t, envConsole)+"/api/actions/vpc-network-firewall-policies?project="+project)
	openForm()
	p.submitForm(map[string]string{"priority": "102", "direction": "Ingress", "action": "Allow",
		"srcFqdns": "*.corp.internal", "l4": "tcp:80"}, "priority")
	p.waitFor(`[...document.querySelectorAll(".form-error")].some((e) => !e.hidden && e.textContent.includes("wildcard"))`)
}
