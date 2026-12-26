//go:build browser

package browser

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/chromedp/chromedp"
	"github.com/chromedp/chromedp/kb"
)

// TestIAPAttributePropagationThroughTheBrowser1868 (#1868): an HTTPS
// resource's Settings panel has Google's Attribute propagation: its SAML
// Attributes and Credential types to pass show once Enable attribute
// propagation is checked; an invalid custom expression is refused by
// ValidateIapAttributeExpression and the panel stays open with the API's
// message; a list of names saves as the documented filter, read back
// through IAP's API on the Compute port, and the panel opens again on what
// was saved. The keyboard subtest checks Enable attribute propagation with
// Space; the WCAG subtest audits the open panel. Needs
// CLOUDBURROW_TEST_COMPUTE.
func TestIAPAttributePropagationThroughTheBrowser1868(t *testing.T) {
	needService(t, "security-iap")
	caddr := endpoint(t, envBDRCompute)
	project := uniqueProject(t)
	q := "?project=" + url.QueryEscape(project)
	lb := lb2160Fixture(t, project)
	bs := lb + "-backend-service"
	settings := func() map[string]any {
		t.Helper()
		resp, err := instanceHTTP.Get("http://" + caddr + "/v1/projects/" + project + "/iap_web/compute/services/" + bs + ":iapSettings")
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		var out map[string]any
		if err := json.Unmarshal(b, &out); err != nil || resp.StatusCode != http.StatusOK {
			t.Fatalf("GetIapSettings = %d %s", resp.StatusCode, b)
		}
		app, _ := out["applicationSettings"].(map[string]any)
		ap, _ := app["attributePropagationSettings"].(map[string]any)
		return ap
	}
	openSettings := func(p *tab) {
		p.t.Helper()
		p.navigate("/security/iap" + q)
		p.waitFor(rowReady(bs))
		find := fmt.Sprintf(`[...document.querySelectorAll("#view tbody tr")].find((r) => r.textContent.includes(%q))`, bs)
		p.eval(find+`.querySelector(".overflow-trigger").click()`, nil)
		p.clickText("#view .overflow-item, .overflow-item", "Settings")
		p.waitFor(`document.querySelector(".modal.is-open #f-attrEnable") !== null`)
	}
	shown := func(id string) string {
		return `(document.querySelector(".modal.is-open #f-` + id + `").offsetParent !== null)`
	}

	p := open(t)
	openSettings(p)
	var heads string
	p.eval(`[...document.querySelectorAll(".modal.is-open h2, .modal.is-open h3, .modal.is-open legend")].map((h) => h.textContent.trim()).join("|")`, &heads)
	if !strings.Contains(heads, "Attribute propagation") || !strings.Contains(heads, "Credential types to pass") {
		t.Errorf("the panel's headings = %s", heads)
	}
	p.waitFor(`!` + shown("attrSaml") + ` && !` + shown("credHeader"))
	p.clickExpr(`document.querySelector(".modal.is-open #f-attrEnable")`)
	p.waitFor(shown("attrSaml") + ` && ` + shown("credHeader") + ` && ` + shown("credJWT") + ` && ` + shown("credRCToken"))

	// An invalid custom expression: the API's refusal, the panel open.
	// Its 400 is the refusal the test asks for.
	p.expected = append(p.expected, "status of 400 (Bad Request) http://"+endpoint(t, envConsole)+"/api/actions/security-iap?project="+project)
	p.setField(".modal.is-open #f-attrSaml", "attributes.saml_attributes.filter(attribute, attribute.name in [")
	p.clickExpr(`document.querySelector(".modal.is-open #f-credHeader")`)
	p.run(chromedp.Click(chromedp.CSS(`.modal.is-open button[type="submit"]`)))
	p.waitFor(`document.querySelector(".modal.is-open") !== null && /unbalanced/i.test(document.querySelector(".modal.is-open").textContent)`)
	if ap := settings(); ap["enable"] == true {
		t.Fatalf("an invalid expression was saved: %v", ap)
	}

	// A list of names.
	p.setField(".modal.is-open #f-attrSaml", "department, cost_center")
	p.clickExpr(`document.querySelector(".modal.is-open #f-credJWT")`)
	p.run(chromedp.Click(chromedp.CSS(`.modal.is-open button[type="submit"]`)))
	p.waitFor(`document.querySelector(".modal.is-open") === null`)
	ap := settings()
	creds, _ := json.Marshal(ap["outputCredentials"])
	if ap["enable"] != true || ap["expression"] != `attributes.saml_attributes.filter(attribute, attribute.name in ["department", "cost_center"])` ||
		string(creds) != `["HEADER","JWT"]` {
		t.Fatalf("the saved attribute propagation = %v", ap)
	}
	openSettings(p)
	var state string
	p.eval(`(() => { const m = document.querySelector(".modal.is-open"); return [m.querySelector("#f-attrEnable").checked, m.querySelector("#f-attrSaml").value,
		m.querySelector("#f-credHeader").checked, m.querySelector("#f-credJWT").checked, m.querySelector("#f-credRCToken").checked].join("|"); })()`, &state)
	if state != "true|department, cost_center|true|true|false" {
		t.Errorf("the panel opens again on %s", state)
	}
	p.run(chromedp.KeyEvent(kb.Escape))
	p.waitFor(`document.querySelector(".modal.is-open") === null`)

	t.Run("keyboard", func(t *testing.T) {
		k := open(t)
		openSettings(k)
		// Turned off with the keyboard: the fields under it hide.
		k.run(chromedp.Focus(chromedp.CSS(`.modal.is-open #f-attrEnable`)), chromedp.KeyEvent(" "))
		k.waitFor(`!document.querySelector(".modal.is-open #f-attrEnable").checked && !` + shown("attrSaml"))
		k.run(chromedp.KeyEvent(kb.Escape))
		k.waitFor(`document.querySelector(".modal.is-open") === null`)
	})
	t.Run("wcag", func(t *testing.T) {
		auditScreens(t, []a11yPage{{"IAP settings with attribute propagation", "/security/iap" + q, rowReady(bs),
			fmt.Sprintf(`(() => { [...document.querySelectorAll("#view tbody tr")].find((r) => r.textContent.includes(%q)).querySelector(".overflow-trigger").click();
				const go = () => { const b = [...document.querySelectorAll(".overflow-item")].find((b) => b.textContent.trim() === "Settings");
					if (b) b.click(); else setTimeout(go, 100); }; go(); })()`, bs)}})
	})
}
