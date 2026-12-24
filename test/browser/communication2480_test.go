//go:build browser

package browser

import (
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/chromedp/chromedp"
	"github.com/chromedp/chromedp/kb"
)

// TestCloudSQLCommunicationPageOptIn2480 (#2480), in the sql
// shard: Google's Communication page (/user-preferences/communication),
// reached by the keyboard from Settings and utilities > Preferences, has
// the row "Cloud SQL, Maintenance window" with radio buttons On and Off
// under Email. With an email address given, turning Email on by the
// keyboard opts that user in to the project's maintenance notifications
// (CloudBurrow's control endpoint lists the address), saved at once and
// kept on reload; turning it off opts out. The page meets WCAG 2.1 AA:
// names and table headers, contrast in the light and dark themes, a
// keyboard Tab walk, reduced motion, and reflow at 320 and 640 px.
func TestCloudSQLCommunicationPageOptIn2480(t *testing.T) {
	needService(t, "cloudsql-instances")
	project := servedProject(t)
	addr := fmt.Sprintf("comm-%d@example.com", time.Now().UnixNano()%1e6)
	control := "http://" + endpoint(t, envSQLAdmin) + "/cloudburrow/v1/projects/" + project + "/maintenanceNotifications"
	optedIn := func() []string {
		t.Helper()
		res, err := instanceHTTP.Get(control)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		var got struct {
			Emails []string `json:"emails"`
		}
		if res.StatusCode != http.StatusOK || json.NewDecoder(res.Body).Decode(&got) != nil {
			t.Fatalf("GET %s = %d", control, res.StatusCode)
		}
		return got.Emails
	}
	t.Cleanup(func() {
		res, err := instanceHTTP.Post(control, "application/json", strings.NewReader(`{"email":"`+addr+`","enabled":false}`))
		if err == nil {
			res.Body.Close()
		}
	})

	page := "/user-preferences/communication?project=" + project
	on := `document.querySelector("#communication-cloudsql-maintenance-window-email-on")`
	off := `document.querySelector("#communication-cloudsql-maintenance-window-email-off")`
	// Ready once the row is there and usable: an empty address is filled
	// in first, as a user types theirs.
	fill := fmt.Sprintf(`(() => { const i = document.querySelector("#communication-email");
		if (i && i.value === "") { i.value = %q; i.dispatchEvent(new Event("change")); }
		return !!i && %s !== null && !%s.disabled; })()`, addr, on, on)

	p := open(t)
	// Reached from Settings and utilities, by the keyboard.
	p.navigate("/?project=" + project)
	p.waitFor(settled)
	p.tabTo(`a.id === "settings"`)
	p.run(chromedp.KeyEvent(kb.Enter))
	p.waitFor(`!document.querySelector("#settings-panel").hidden`)
	p.tabTo(`a.id === "settings-communication-link"`)
	p.run(chromedp.KeyEvent(kb.Enter))
	p.waitFor(`location.pathname === "/user-preferences/communication" && new URLSearchParams(location.search).get("project") === ` +
		fmt.Sprintf("%q", project) + ` && document.querySelector("#communication-email") !== null`)
	// The panel closes behind the link, as Mail's and Instance's do.
	p.waitFor(`!document.querySelector("#settings-panel").classList.contains("is-open")`)
	var head, cols, row, legend string
	p.eval(`document.querySelector("#view h1").textContent.trim()`, &head)
	if head != "Communication" {
		t.Errorf("the page's title: %q", head)
	}
	p.waitFor(`document.querySelector("#communication-table") !== null`)
	p.eval(`[...document.querySelectorAll("#communication-table thead th")].map((h) => h.textContent.trim()).join("|")`, &cols)
	p.eval(`[...document.querySelectorAll("#communication-table tbody tr")].map((r) => r.textContent).join("\n")`, &row)
	p.eval(`document.querySelector("#communication-cloudsql-maintenance-window-email legend").textContent`, &legend)
	if cols != "Product|Notification|Description|Email" || !strings.Contains(row, "Cloud SQL") || !strings.Contains(row, "Maintenance window") ||
		legend != "Cloud SQL, Maintenance window: Email" {
		t.Errorf("the table: columns %q, rows %q, the Email choice %q", cols, row, legend)
	}
	var usable bool
	p.eval(`document.querySelector("#communication-email").value === "" && !`+on+`.disabled`, &usable)
	if usable {
		t.Error("Email can be turned on before an email address is given")
	}

	// The address, typed; then Email On by the keyboard (the radio group's
	// arrow keys), saved at once.
	p.run(chromedp.SendKeys(chromedp.CSS(`#communication-email`), addr))
	p.run(chromedp.KeyEvent(kb.Tab))
	p.waitFor(on + ` !== null && !` + on + `.disabled`)
	p.navigate(page)
	p.waitFor(on + ` !== null && !` + on + `.disabled`)
	p.tabTo(`a.name === "communication-cloudsql-maintenance-window-email"`)
	var checked bool
	p.eval(off+`.checked && document.activeElement === `+off, &checked)
	if !checked {
		t.Error("Email is not Off, and focused, before opting in")
	}
	p.run(chromedp.KeyEvent(kb.ArrowLeft))
	p.waitForWithin(on+`.checked`, 10*time.Second)
	deadline := time.Now().Add(10 * time.Second)
	for !slices.Contains(optedIn(), addr) {
		if time.Now().After(deadline) {
			t.Fatalf("Email On did not opt %s in: %v", addr, optedIn())
		}
		time.Sleep(200 * time.Millisecond)
	}
	// Kept: the address is remembered and the row reads On after a reload.
	p.navigate(page)
	p.waitFor(on + ` !== null && !` + on + `.disabled`)
	p.eval(on+`.checked && document.querySelector("#communication-email").value === `+fmt.Sprintf("%q", addr), &checked)
	if !checked {
		t.Error("after a reload the row is not On for the remembered address")
	}
	var status string
	p.eval(`document.querySelector("#communication-status").textContent`, &status)
	if !strings.Contains(status, addr) || !strings.Contains(status, "Mail") {
		t.Errorf("the status line: %q", status)
	}

	// Off by the keyboard: opted out.
	p.tabTo(`a.name === "communication-cloudsql-maintenance-window-email"`)
	p.run(chromedp.KeyEvent(kb.ArrowRight))
	deadline = time.Now().Add(10 * time.Second)
	for slices.Contains(optedIn(), addr) {
		if time.Now().After(deadline) {
			t.Fatalf("Email Off did not opt %s out: %v", addr, optedIn())
		}
		time.Sleep(200 * time.Millisecond)
	}

	auditScreens(t, []a11yPage{
		{"Communication", page, settled + ` && ` + fill, ""},
	})
}
