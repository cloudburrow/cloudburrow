//go:build browser

package browser

import (
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"testing"
)

// openAddEndpoint clicks a service page's Add endpoint.
const openAddEndpoint = `[...document.querySelectorAll("#view button")].find((b) => b.textContent.trim() === "Add endpoint" && b.getClientRects().length).click()`

// openEndpointEdit opens the e1 endpoint's menu on a service's page and
// chooses Edit.
const openEndpointEdit = `[...document.querySelectorAll("#view tbody tr")].find((r) => r.textContent.includes("e1"))
	.querySelector(".overflow-trigger").click();
	[...document.querySelectorAll("#view .overflow-item")].find((b) => b.textContent.trim() === "Edit").click()`

// TestServiceDirectoryThroughTheBrowser2357 (#2357), in the vpcvms
// browser shard: Service Directory's Namespaces tab, Create namespace in
// its dialog; the Services tab, Register service on its page with the
// namespace chosen; the service's page, Add endpoint, the endpoint's Edit
// and Delete from the row's menu; the service and the namespace deleted
// from their lists' row menus. Each step is read back through the console
// API.
func TestServiceDirectoryThroughTheBrowser2357(t *testing.T) {
	needService(t, "netservices-sd-services")
	project := uniqueProject(t)
	q := "?project=" + url.QueryEscape(project)
	p := open(t)
	p.navigate("/net-services/service-directory/namespaces" + q)
	p.clickText("#view button", "Create namespace")
	p.submitForm(map[string]string{"region": "us-east1", "name": "browser-ns"}, "name")
	p.waitFor(`document.querySelector(".modal.is-open") === null && ` + rowReady("browser-ns"))
	full := "projects/" + project + "/locations/us-east1/namespaces/browser-ns"

	p.navigate("/net-services/service-directory/services" + q)
	p.clickText("#view button", "Register service")
	p.submitForm(map[string]string{"namespace": full, "name": "web"}, "name")
	p.waitFor(`location.pathname.startsWith("/net-services/service-directory/services") && ` + rowReady("web"))
	code, body := consoleDo(t, http.MethodGet, "/api/resources/netservices-sd-services"+q, "")
	if code != http.StatusOK || !strings.Contains(body, `"Namespace":"browser-ns"`) || !strings.Contains(body, `"Region":"us-east1"`) {
		t.Fatalf("the service registered on the page = %d: %s", code, body)
	}

	p.navigate("/net-services/service-directory/services/us-east1/browser-ns/web" + q)
	p.waitFor(`[...document.querySelectorAll("#view button")].some((b) => b.textContent.trim() === "Add endpoint")`)
	p.eval(openAddEndpoint+"; true", nil)
	p.submitForm(map[string]string{"name": "e1", "address": "10.9.0.1", "port": "8080"}, "name")
	p.waitFor(`document.querySelector(".modal.is-open") === null && ` + rowReady("10.9.0.1"))
	vmRowMenu(p, "e1", "Edit", map[string]string{"address": "10.9.0.2", "port": "9090"}, "")
	p.waitFor(rowReady("10.9.0.2"))
	code, body = consoleDo(t, http.MethodGet, "/api/detail/netservices-sd-services"+q+"&name=us-east1&name=browser-ns&name=web", "")
	if code != http.StatusOK || !strings.Contains(body, `"Port":"9090"`) || !strings.Contains(body, "10.9.0.2") {
		t.Errorf("the edited endpoint = %d: %s", code, body)
	}
	vmRowMenu(p, "e1", "Delete", nil, byButton)
	p.waitFor(`!` + rowReady("10.9.0.2"))

	p.navigate("/net-services/service-directory/services" + q)
	vmRowMenu(p, "web", "Delete", nil, byButton)
	p.waitFor(`!` + rowReady("browser-ns"))
	p.navigate("/net-services/service-directory/namespaces" + q)
	vmRowMenu(p, "browser-ns", "Delete", nil, byButton)
	p.waitFor(`!` + rowReady("browser-ns"))
}

// TestServiceDirectoryMeetsWCAG2357 (#2357): Service Directory's Services
// and Namespaces tabs, Register service, Create namespace, a namespace's
// page, a service's page, its Add endpoint and an endpoint's Edit dialogs
// meet WCAG (names, contrast in both themes, keyboard, motion, reflow).
func TestServiceDirectoryMeetsWCAG2357(t *testing.T) {
	needService(t, "netservices-sd-services")
	project := uniqueProject(t)
	q := "?project=" + url.QueryEscape(project)
	if code, body := consoleDo(t, http.MethodPost, "/api/resources/netservices-sd-namespaces"+q, `{"region":"us-east1","name":"a11y-ns"}`); code != http.StatusOK {
		t.Fatalf("create a namespace through the console API = %d: %s", code, body)
	}
	if code, body := consoleDo(t, http.MethodPost, "/api/resources/netservices-sd-services"+q, `{"namespace":"us-east1/a11y-ns","name":"web"}`); code != http.StatusOK {
		t.Fatalf("register a service through the console API = %d: %s", code, body)
	}
	b, _ := json.Marshal(map[string]any{"Path": []string{"us-east1", "a11y-ns", "web"}, "Action": "addendpoint",
		"Values": map[string]string{"name": "e1", "address": "10.9.0.1", "port": "80"}})
	if code, body := consoleDo(t, http.MethodPost, "/api/actions/netservices-sd-services"+q, string(b)); code != http.StatusOK {
		t.Fatalf("add an endpoint through the console API = %d: %s", code, body)
	}
	svc := "/net-services/service-directory/services/us-east1/a11y-ns/web" + q
	pages := listAndCreate("Service Directory", "/net-services/service-directory/services", project)
	pages = append(pages,
		screen("Service Directory namespaces", "/net-services/service-directory/namespaces", project),
		a11yPage{"namespace page", "/net-services/service-directory/namespaces/us-east1/a11y-ns" + q, rowReady("web"), ""},
		a11yPage{"service page", svc, rowReady("10.9.0.1"), ""},
		a11yPage{"add endpoint dialog", svc, rowReady("10.9.0.1"), openAddEndpoint},
		a11yPage{"edit endpoint dialog", svc, rowReady("10.9.0.1"), openEndpointEdit})
	auditScreens(t, pages)
}

// TestServiceDirectoryRegistrationsThroughTheBrowser2357 (#2357 round 2),
// in the vpcvms browser shard: a service page's Add endpoint with its
// Network chosen, read back in Service Directory's form; Private Service
// Connect's Connect endpoint for All Google APIs with a Service Directory
// region and namespace, whose services then list in that namespace on the
// Services tab, and whose page shows the namespace and region; deleting
// the endpoint takes the namespace.
func TestServiceDirectoryRegistrationsThroughTheBrowser2357(t *testing.T) {
	needService(t, "netservices-sd-services")
	needService(t, "netservices-psc-endpoints")
	project := uniqueProject(t)
	q := "?project=" + url.QueryEscape(project)
	if code, body := consoleDo(t, http.MethodPost, "/api/resources/netservices-sd-namespaces"+q, `{"region":"us-east1","name":"net-ns"}`); code != http.StatusOK {
		t.Fatalf("create a namespace through the console API = %d: %s", code, body)
	}
	if code, body := consoleDo(t, http.MethodPost, "/api/resources/netservices-sd-services"+q, `{"namespace":"us-east1/net-ns","name":"web"}`); code != http.StatusOK {
		t.Fatalf("register a service through the console API = %d: %s", code, body)
	}
	p := open(t)
	p.navigate("/net-services/service-directory/services/us-east1/net-ns/web" + q)
	p.waitFor(`[...document.querySelectorAll("#view button")].some((b) => b.textContent.trim() === "Add endpoint")`)
	p.eval(openAddEndpoint+"; true", nil)
	p.submitForm(map[string]string{"name": "e1", "address": "10.9.0.1", "port": "80", "network": "default"}, "name")
	p.waitFor(`document.querySelector(".modal.is-open") === null && ` + rowReady("10.9.0.1"))
	code, body := consoleDo(t, http.MethodGet, "/api/detail/netservices-sd-services"+q+"&name=us-east1&name=net-ns&name=web", "")
	if code != http.StatusOK || !strings.Contains(body, `/locations/global/networks/default"`) {
		t.Errorf("the endpoint's network = %d: %s", code, body)
	}

	p.navigate("/net-services/psc/list/consumers" + q)
	p.clickText("#view button", "Connect endpoint")
	p.submitForm(map[string]string{"name": "sdapis", "network": "default", "ipAddress": "10.255.255.249",
		"serviceDirectoryRegion": "us-east1", "serviceDirectoryNamespace": "browser-apis"}, "name")
	p.waitFor(`location.pathname === "/net-services/psc/list/consumers" && ` + rowReady("sdapis"))
	code, body = consoleDo(t, http.MethodGet, "/api/resources/netservices-sd-services"+q, "")
	if code != http.StatusOK || !strings.Contains(body, `"storage-sdapis"`) || !strings.Contains(body, `"Namespace":"browser-apis"`) {
		t.Errorf("the endpoint's services = %d: %s", code, body)
	}
	p.navigate("/net-services/psc/list/consumers/global/sdapis" + q)
	p.waitFor(`document.querySelector("#view").textContent.includes("Service Directory namespace")`)
	var text string
	p.eval(`document.querySelector("#view").textContent`, &text)
	if !strings.Contains(text, "browser-apis") || !strings.Contains(text, "us-east1") {
		t.Errorf("the endpoint's page lacks its registration: %s", text)
	}
	p.navigate("/net-services/psc/list/consumers" + q)
	vmRowMenu(p, "sdapis", "Delete", nil, byButton)
	p.waitFor(`!` + rowReady("sdapis"))
	code, body = consoleDo(t, http.MethodGet, "/api/resources/netservices-sd-namespaces"+q, "")
	if code != http.StatusOK || strings.Contains(body, "browser-apis") {
		t.Errorf("the namespace after the endpoint = %d: %s", code, body)
	}
}
