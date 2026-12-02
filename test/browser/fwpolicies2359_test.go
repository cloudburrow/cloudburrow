//go:build browser

package browser

import (
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/chromedp/chromedp"
	"github.com/chromedp/chromedp/kb"
)

// TestFirewallPoliciesThroughTheBrowser2359 (#2359): Firewall policies'
// Network firewall policies tab. Create makes a global policy, listed with
// its four predefined rules; its page's Create firewall rule adds a deny
// rule and Associate attaches it to the default network, both listed on the
// policy's page; the default network's page lists the policy under
// Effective firewalls. The Hierarchical firewall policies tab offers the
// organization as a parent. Its WCAG subtests check the rule form's controls
// are named and its contrast in both themes, and the keyboard one opens
// Create with Tab and Enter alone.
func TestFirewallPoliciesThroughTheBrowser2359(t *testing.T) {
	needService(t, "vpc-network-firewall-policies")
	project := uniqueProject(t)
	q := "?project=" + url.QueryEscape(project)
	const list = "/net-security/firewall-manager/firewall-policies/list"
	name := fmt.Sprintf("bfp-%d", time.Now().UnixNano()%1e6)
	t.Cleanup(func() {
		consoleDo(t, http.MethodPost, "/api/actions/vpc-network-firewall-policies"+q,
			fmt.Sprintf(`{"Path":["global",%q],"Action":"removeAssociation","Values":{"name":"network-default"}}`, name))
		consoleDo(t, http.MethodDelete, "/api/resources/vpc-network-firewall-policies"+q+"&name="+name, "")
	})
	createButton := `[...document.querySelectorAll("#view button")].find((b) => b.textContent.trim().startsWith("Create"))`

	p := open(t)
	p.navigate(list + q)
	p.waitFor(settled + ` && ` + createButton + ` !== undefined`)
	p.eval(`(() => { `+createButton+`.click(); return true; })()`, nil)
	p.submitForm(map[string]string{"name": name, "description": "made in the browser", "scope": "Global"}, "name")
	p.waitFor(`location.pathname === "` + list + `" && ` + listedRow(list, name))
	var row string
	p.eval(fmt.Sprintf(`[...document.querySelectorAll("#view tbody tr")].find((r) => r.textContent.includes(%q))?.textContent ?? ""`, name), &row)
	if !containsAll(row, "Global", "4") {
		t.Errorf("the policy's row = %q", row)
	}

	p.navigate(list + "/global/" + name + q)
	p.waitFor(`document.querySelector("#view").textContent.includes("Firewall rules") && [...document.querySelectorAll("#view button")].some((b) => b.textContent.trim() === "Create firewall rule")`)
	p.clickText("#view button", "Create firewall rule")
	p.submitForm(map[string]string{"priority": "100", "direction": "Ingress", "action": "Deny", "src": "10.0.0.0/8", "l4": "tcp:22"}, "priority")
	p.waitFor(`document.querySelector("#view").textContent.includes("tcp:22")`)
	var body string
	p.eval(`document.querySelector("#view").textContent`, &body)
	if !containsAll(body, "deny", "10.0.0.0/8", "goto_next", "2147483647") {
		t.Errorf("the policy's Firewall rules = %q", body)
	}
	p.clickText("#view button", "Associate")
	p.submitForm(map[string]string{"network": "default"}, "network")
	// The Associations tab.
	p.waitFor(`[...document.querySelectorAll("#view [role=tab], #view .tabs a, #view .tabs button")].some((e) => e.textContent.trim() === "Associations")`)
	p.eval(`(() => { [...document.querySelectorAll("#view [role=tab], #view .tabs a, #view .tabs button")].find((e) => e.textContent.trim() === "Associations").click(); return true; })()`, nil)
	p.waitFor(`document.querySelector("#view").textContent.includes("network-default")`)

	p.navigate("/networking/networks/list/default" + q)
	p.waitFor(`document.querySelector("#view").textContent.includes("Effective firewalls")`)
	code, eff := consoleDo(t, http.MethodGet, "/api/detail/vpc-networks"+q+"&name=default", "")
	if code != http.StatusOK || !strings.Contains(eff, `"effectiveFirewalls"`) || !strings.Contains(eff, name) {
		t.Errorf("the network's Effective firewalls do not list %s: %d %s", name, code, eff)
	}

	p.navigate("/net-security/firewall-manager/firewall-policies/hierarchical" + q)
	p.waitFor(settled + ` && ` + createButton + ` !== undefined`)
	p.eval(`(() => { `+createButton+`.click(); return true; })()`, nil)
	p.waitFor(`document.querySelector("#f-parent") !== null`)
	var parents string
	p.eval(`[...document.querySelectorAll("#f-parent option")].map((o) => o.value).join(",")`, &parents)
	if !strings.Contains(parents, "organizations/") {
		t.Errorf("the hierarchical policy's parents = %q", parents)
	}

	openRuleForm := func(p *tab) {
		p.navigate(list + "/global/" + name + q)
		p.waitFor(`[...document.querySelectorAll("#view button")].some((b) => b.textContent.trim() === "Create firewall rule")`)
		p.clickText("#view button", "Create firewall rule")
		p.waitFor(`document.querySelector("#f-priority") !== null`)
	}
	t.Run("names", func(t *testing.T) {
		p := open(t)
		openRuleForm(p)
		for _, u := range p.unnamedControls() {
			t.Errorf("an unnamed %s", u)
		}
	})
	for _, theme := range []string{"light", "dark"} {
		t.Run("contrast/"+theme, func(t *testing.T) {
			p := open(t)
			p.run(reducedMotion())
			p.navigate("/")
			p.waitFor(settled)
			p.setTheme(theme)
			openRuleForm(p)
			for _, fl := range p.contrastFailures() {
				t.Errorf("%s theme: %s", theme, fl)
			}
		})
	}
	t.Run("keyboard", func(t *testing.T) {
		k := open(t)
		k.navigate(list + q)
		k.waitFor(settled)
		k.tabTo(`a.tagName === "BUTTON" && a.textContent.trim().startsWith("Create")`)
		k.run(chromedp.KeyEvent(kb.Enter))
		k.waitFor(`document.querySelector("#f-name") !== null`)
	})
}
