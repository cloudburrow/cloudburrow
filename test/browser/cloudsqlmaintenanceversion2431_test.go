//go:build browser

package browser

import (
	"bytes"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/chromedp/chromedp"
	"github.com/chromedp/chromedp/kb"
	sqladmin "google.golang.org/api/sqladmin/v1"
)

// TestCloudSQLSelfServiceMaintenanceThroughThePage2431 (#2431), in the sql
// shard. A POSTGRES_16 instance put on the older release
// POSTGRES_16_14.R20260708.00_00 (CloudBurrow's control endpoint): the
// Overview's Maintenance card shows its Maintenance version with Update
// beside it and the available version; Update, reached and opened by the
// keyboard, is Self-service maintenance with the Maintenance version
// select, the newest chosen. The Overview and the dialog meet WCAG 2.1 AA
// (names, contrast in both themes, a keyboard Tab walk, reflow). Update
// runs a SELF_SERVICE_MAINTENANCE operation: the instance is on
// POSTGRES_16_15.R20260921.00_00 with none left, and the card has no
// Update.
func TestCloudSQLSelfServiceMaintenanceThroughThePage2431(t *testing.T) {
	needService(t, "cloudsql-instances")
	const old, cur = "POSTGRES_16_14.R20260708.00_00", "POSTGRES_16_15.R20260921.00_00"
	svc := sqlAdminSDK(t)
	project := servedProject(t)
	name := fmt.Sprintf("browser-ssm-%d", time.Now().UnixNano()%1e6)
	createSQL(t, svc, project, &sqladmin.DatabaseInstance{Name: name, DatabaseVersion: "POSTGRES_16", RootPassword: "Root-pass1",
		Settings: &sqladmin.Settings{Tier: "db-custom-1-3840"}})
	url := "http://" + endpoint(t, envSQLAdmin) + "/cloudburrow/v1/projects/" + project + "/instances/" + name + ":setMaintenanceVersion"
	res, err := instanceHTTP.Post(url, "application/json", bytes.NewBufferString(`{"maintenanceVersion":"`+old+`"}`))
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusOK {
		t.Fatalf("setMaintenanceVersion: %d", res.StatusCode)
	}
	waitSQLInstance(t, svc, project, name, "on the old release", func(in *sqladmin.DatabaseInstance) bool {
		return in.State == "RUNNABLE" && in.MaintenanceVersion == old && len(in.AvailableMaintenanceVersions) == 1
	})

	page := "/cloudsql-instances/" + name + "?project=" + project
	overview := page + "&tab=overview"
	update := `[...document.querySelectorAll("#view a.property-action")].find((a) => a.textContent.trim() === "Update")`
	card := `(() => { const h = [...document.querySelectorAll("#view h2, #view h3")].find((h) => h.textContent.trim() === "Maintenance");
		const c = h && h.closest(".card, section, .property-group"); return c ? c.textContent : ""; })()`

	p := open(t)
	p.navigate(overview)
	p.waitFor(update + ` !== undefined`)
	var text string
	p.eval(card, &text)
	for _, want := range []string{"Maintenance version", old, "Available maintenance versions", cur, "Update"} {
		if !strings.Contains(text, want) {
			t.Errorf("the Maintenance card has no %q: %q", want, text)
		}
	}
	var label string
	p.eval(update+`.getAttribute("aria-label")`, &label)
	if label != "Update maintenance version" {
		t.Errorf("Update's accessible name: %q", label)
	}

	t.Run("keyboard", func(t *testing.T) {
		k := open(t)
		k.navigate(overview)
		k.waitFor(update + ` !== undefined`)
		k.tabTo(`document.activeElement.classList.contains("property-action") && document.activeElement.textContent.trim() === "Update"`)
		k.run(chromedp.KeyEvent(kb.Enter))
		k.waitFor(`document.querySelector(".modal.is-open #f-maintenanceVersion") !== null`)
		k.waitFor(`document.querySelector(".modal.is-open").contains(document.activeElement)`)
		var title, value string
		k.eval(`document.querySelector(".modal.is-open h2").textContent.trim()`, &title)
		k.eval(`document.querySelector(".modal.is-open #f-maintenanceVersion").value`, &value)
		if !strings.HasPrefix(title, "Self-service maintenance") || value != cur {
			t.Errorf("the dialog: %q, version %q", title, value)
		}
		k.tabTo(`document.activeElement.tagName === "BUTTON" && document.activeElement.textContent.trim() === "Update"`)
		k.run(chromedp.KeyEvent(kb.Escape))
		k.waitFor(`document.querySelector(".modal.is-open") === null`)
	})

	auditScreens(t, []a11yPage{
		{"Cloud SQL instance overview with an update", overview, settled + ` && ` + update + ` !== undefined`, ""},
		{"self-service maintenance dialog", overview, settled + ` && ` + update + ` !== undefined`, update + `.click()`},
	})

	p.navigate(overview)
	p.waitFor(update + ` !== undefined`)
	p.eval(update+`.click()`, nil)
	p.waitFor(`document.querySelector(".modal.is-open #f-maintenanceVersion") !== null`)
	p.clickText(".modal.is-open button[type=submit]", "Update")
	p.waitForWithin(`document.querySelector(".modal.is-open") === null ||
		[...document.querySelectorAll(".modal.is-open .form-error")].some((e) => !e.hidden && e.textContent)`, 5*time.Minute)
	var refusal string
	p.eval(`[...document.querySelectorAll(".modal.is-open .form-error")].filter((e) => !e.hidden).map((e) => e.textContent).join(" ")`, &refusal)
	if refusal != "" {
		t.Fatalf("Update was refused: %s", refusal)
	}
	waitSQLInstance(t, svc, project, name, "after self-service maintenance", func(in *sqladmin.DatabaseInstance) bool {
		return in.State == "RUNNABLE" && in.MaintenanceVersion == cur && len(in.AvailableMaintenanceVersions) == 0 &&
			in.DatabaseInstalledVersion == "POSTGRES_16_15"
	})
	ops, err := svc.Operations.List(project).Instance(name).Do()
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, o := range ops.Items {
		found = found || (o.OperationType == "SELF_SERVICE_MAINTENANCE" && o.Status == "DONE" && o.Error == nil)
	}
	if !found {
		t.Errorf("no finished SELF_SERVICE_MAINTENANCE operation in %d operations", len(ops.Items))
	}
	p.navigate(overview)
	p.waitFor(settled + ` && document.querySelector("#view").textContent.includes(` + fmt.Sprintf("%q", cur) + `)`)
	var still bool
	p.eval(update+` !== undefined`, &still)
	if still {
		t.Error("the card still offers Update with no version available")
	}
}
