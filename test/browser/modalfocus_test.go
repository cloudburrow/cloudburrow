//go:build browser

package browser

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/chromedp/chromedp"
	"github.com/chromedp/chromedp/kb"

	"github.com/cloudburrow/cloudburrow/internal/console"
)

// TestADialogKeepsFocusWhenItsFieldsChange (Landing 170 run 46073901317,
// TestCloudRunFunctionsEventarcTriggersDeliverThroughTheBrowser: "key 3 of
// a Tab walk took focus out of the dialog"): a dialog's focus stays trapped
// while its fields change under the keyboard user, as an aria-modal dialog
// must (WCAG 2.1.2, 2.4.3). The focused field hidden (a ShowWhen turning
// it off) or removed drops focus to the document; the next Tab goes to the
// field after it, Shift+Tab to the one before, never to what lies outside
// the dialog, such as a snackbar's Dismiss, which stays out of the page's
// inert. Focus moved outside by script comes back into the dialog.
func TestADialogKeepsFocusWhenItsFieldsChange(t *testing.T) {
	p := open(t)
	p.navigate("/")
	p.waitFor(settled)
	p.eval(`(() => {
		notify("a snackbar outside the dialog", "error");
		const { dialog } = openModal({ labelledBy: "focus-probe-title" });
		dialog.append(el("div", { class: "modal-body" }, el("h2", { id: "focus-probe-title", text: "Focus probe" }),
			...["a", "b", "c", "d"].map((n) => el("input", { id: "probe-" + n, "aria-label": n })),
			el("div", { class: "modal-actions" }, el("button", { type: "button", id: "probe-done", text: "Done" }))));
		return true; })()`, nil)
	p.waitFor(`document.querySelector(".modal.is-open #probe-a") !== null`)
	active := func() string {
		var id string
		p.eval(`(() => { const m = document.querySelector(".modal.is-open"); const a = document.activeElement;
			return m && m.contains(a) && a !== m ? a.id : "outside:" + (a ? a.tagName + "#" + a.id + "." + a.className : "none"); })()`, &id)
		return id
	}
	tab := func(back bool) {
		if back {
			p.run(chromedp.KeyEvent(kb.Tab, chromedp.KeyModifiers(chromedp.ModifierShift)))
		} else {
			p.run(chromedp.KeyEvent(kb.Tab))
		}
	}

	p.eval(`document.getElementById("probe-b").focus(); document.getElementById("probe-b").hidden = true; true`, nil)
	tab(false)
	if got := active(); got != "probe-c" {
		t.Errorf("Tab after the focused field was hidden went to %s, want probe-c", got)
	}
	p.eval(`document.getElementById("probe-c").remove(); true`, nil)
	tab(true)
	if got := active(); got != "probe-a" {
		t.Errorf("Shift+Tab after the focused field was removed went to %s, want probe-a", got)
	}
	p.eval(`document.querySelector("#snackbars .snackbar-close").focus(); true`, nil)
	if got := active(); got == "" || got[0] == 'o' {
		t.Errorf("focus moved to the snackbar outside the dialog stayed there: %s", got)
	}
	// The trap still wraps at both ends.
	p.eval(`document.getElementById("probe-done").focus(); true`, nil)
	tab(false)
	if got := active(); got != "probe-a" {
		t.Errorf("Tab from the last control went to %s, want probe-a", got)
	}
	tab(true)
	if got := active(); got != "probe-done" {
		t.Errorf("Shift+Tab from the first control went to %s, want probe-done", got)
	}
}

// TestADialogKeepsFocusWhatItsContentDoes (#2934, main run 49221467433:
// "key 4 of a Tab walk took focus out of the dialog", in the same Add
// trigger with Cloud Audit Logs dialog): a dialog's trap holds whatever
// the dialog's content does, and whenever it does it. Its body arrives
// after it opened, or is redrawn under the focused control; controls the
// browser does not stop on (a hidden input, one hidden by its style, an
// unchecked radio of a group) sit at either end. A Tab walk either way of
// each never leaves the dialog. It runs on a console of its own, in
// process, so it needs no instance.
func TestADialogKeepsFocusWhatItsContentDoes(t *testing.T) {
	s := console.New("", func(context.Context) console.Status { return console.Status{} })
	srv := httptest.NewServer(s.Handler())
	t.Cleanup(srv.Close)
	p := openAt(t, strings.TrimPrefix(srv.URL, "http://"))
	// This console has no Resource Manager, so the project picker's read
	// is a 404, and Chrome's own background requests are sinkholed: neither
	// is the dialog under test.
	t.Cleanup(p.forgive)
	p.navigate("/")
	p.waitFor(`typeof openModal === "function" && document.readyState === "complete"`)
	// body(suffix, before, after) is a dialog body: a heading, then a field,
	// a list and a button, with what else is given before and after them.
	const body = `const body = (suffix, before = [], after = []) => el("div", { class: "modal-body" },
		el("h2", { id: "probe-title", text: "Focus probe" }), ...before,
		el("input", { id: "first" + suffix, "aria-label": "first" }),
		el("select", { id: "middle" + suffix, "aria-label": "middle" }, el("option", { text: "one" })),
		el("button", { type: "button", id: "last" + suffix, text: "Done" }), ...after);
		const { dialog } = openModal({ labelledBy: "probe-title" });`
	cases := []struct {
		name, js string
	}{
		{"its body arriving after it opened",
			`setTimeout(() => dialog.append(body("")), 50);`},
		{"its body redrawn under the focused first control",
			`dialog.append(body("-old")); document.getElementById("first-old").focus();
			setTimeout(() => setChildren(dialog, body("")), 50);`},
		{"its body redrawn under the focused last control",
			`dialog.append(body("-old")); document.getElementById("last-old").focus();
			setTimeout(() => setChildren(dialog, body("")), 50);`},
		{"controls the browser skips at its ends",
			`dialog.append(body("",
				[el("button", { type: "button", id: "unseen", style: "visibility:hidden", text: "unseen" }),
				 el("input", { type: "hidden", id: "carried", value: "x" })],
				[el("input", { type: "hidden", id: "carried-2", value: "y" }),
				 el("button", { type: "button", id: "styled-off", style: "display:none", text: "off" }),
				 el("details", {}, el("summary", { id: "more", text: "More" }), el("button", { type: "button", id: "folded", text: "folded" }))]));
			document.getElementById("first").focus();`},
		{"an unchecked radio group last",
			`dialog.append(body("", [], ["a", "b", "c"].map((v) => el("input", { type: "radio", name: "probe-radio", value: v, id: "radio-" + v, "aria-label": v }))));
			document.getElementById("first").focus();`},
	}
	inside := `(() => { const m = document.querySelector(".modal.is-open"); const a = document.activeElement;
		return m && m.contains(a) && a !== m ? a.id : "outside:" + (a ? a.tagName + "#" + a.id : "none"); })()`
	for _, c := range cases {
		for _, back := range []bool{false, true} {
			p.eval(`(() => { for (const m of document.querySelectorAll(".modal")) m.remove(); OPEN_MODALS.length = 0;
				document.getElementById("main").focus(); `+body+c.js+` return true; })()`, nil)
			p.waitFor(`document.querySelector(".modal.is-open #last") !== null`)
			var stops []string
			for i := 0; i < 8; i++ {
				if back {
					p.run(chromedp.KeyEvent(kb.Tab, chromedp.KeyModifiers(chromedp.ModifierShift)))
				} else {
					p.run(chromedp.KeyEvent(kb.Tab))
				}
				var id string
				p.eval(inside, &id)
				stops = append(stops, id)
				if strings.HasPrefix(id, "outside:") {
					t.Errorf("%s, Shift=%v: key %d of a Tab walk took focus out of the dialog: %v", c.name, back, i+1, stops)
					break
				}
				if id == "unseen" || id == "carried" || id == "carried-2" || id == "styled-off" || id == "folded" || id == "radio-b" {
					t.Errorf("%s, Shift=%v: key %d of a Tab walk stopped on %s, which the browser never stops on: %v", c.name, back, i+1, id, stops)
					break
				}
			}
			// Every control the browser stops on is reached.
			for _, want := range []string{"first", "middle", "last"} {
				if !slices.Contains(stops, want) {
					t.Errorf("%s, Shift=%v: the Tab walk never reached %s: %v", c.name, back, want, stops)
				}
			}
		}
	}
}

// TestADialogKeepsFocusWhenAChoiceHidesTheFocusedField (#3272, main run
// 50653369764: "key 3 of a Tab walk took focus out of the dialog", the
// same Add trigger with Cloud Audit Logs dialog a third time, after
// #2934's key 4 and Landing 170's key 3): a choice made while focus is on
// a field it hides, with no key pressed after it, leaves focus in the
// dialog. The audit chooses the dialog's provider, event type and
// resource as it opens; under load that landed during its Tab walk, after
// focus had gone on to Cloud Pub/Sub's Event type (key 3) or topic (key
// 4), which the choice of Secret Manager hides. Chrome moved focus from
// the hidden field to the page's body, outside the dialog, and the trap,
// which acted only on a key, left it there until the next one. Here the
// dialog is an action form with Add trigger's ShowWhen fields, walked
// both ways; each change is made between two keys, and focus is read
// once Chrome has had time to move it, before the next key: it is on the
// control now in the hidden one's place.
func TestADialogKeepsFocusWhenAChoiceHidesTheFocusedField(t *testing.T) {
	s := console.New("", func(context.Context) console.Status { return console.Status{} })
	srv := httptest.NewServer(s.Handler())
	t.Cleanup(srv.Close)
	p := openAt(t, strings.TrimPrefix(srv.URL, "http://"))
	t.Cleanup(p.forgive)
	p.run(reducedMotion())
	p.navigate("/")
	p.waitFor(`typeof openActionForm === "function" && document.readyState === "complete"`)
	// Add trigger's pane, cut down: two providers, each with its event
	// type, Cloud Pub/Sub with its topic, Secret Manager's audit event with
	// its Resource and the resource name a path pattern asks for.
	const on = "triggerType=Google Sources&provider="
	const sm = on + "secretmanager.googleapis.com&eventType.secretmanager.googleapis.com=google.cloud.audit.log.v1.written"
	fields := []console.Field{
		{Name: "name", Label: "Trigger name", Type: "text", Required: true},
		{Name: "triggerType", Label: "Trigger type", Type: "select", Options: []string{"Google Sources", "Custom"}, Default: "Google Sources"},
		{Name: "provider", Label: "Event provider", Type: "select", ShowWhen: "triggerType=Google Sources",
			Options: []string{"pubsub.googleapis.com", "secretmanager.googleapis.com"}, Default: "pubsub.googleapis.com"},
		{Name: "eventType.pubsub.googleapis.com", Label: "Event type", Type: "select", ShowWhen: on + "pubsub.googleapis.com",
			Options: []string{"google.cloud.pubsub.topic.v1.messagePublished"}},
		{Name: "topic", Label: "Select a Cloud Pub/Sub topic", Type: "select", ShowWhen: on + "pubsub.googleapis.com", Options: []string{"", "orders"}},
		{Name: "eventType.secretmanager.googleapis.com", Label: "Event type", Type: "select", ShowWhen: on + "secretmanager.googleapis.com",
			Options: []string{"google.cloud.audit.log.v1.written"}},
		{Name: "resource.secretmanager.googleapis.com", Label: "Resource", Type: "select", ShowWhen: sm,
			Options: []string{"Any resource", "Specific resource", "Path pattern"}, Default: "Any resource"},
		{Name: "filter.secretmanager.googleapis.com.resourceName", Label: "Resource name or path pattern", Type: "text",
			ShowWhen: sm + "&resource.secretmanager.googleapis.com=Specific resource|Path pattern"},
		{Name: "region", Label: "Region", Type: "select", Options: []string{"us-central1"}},
		{Name: "path", Label: "Service URL path", Type: "text"},
	}
	action, err := json.Marshal(console.Action{ID: "add-trigger", Label: "Add trigger", Submit: "Save trigger", Fields: fields})
	if err != nil {
		t.Fatal(err)
	}
	// choose is the audit's choice of Secret Manager's audit event with a
	// path pattern, as its dialog page makes it.
	const choose = `const m = document.querySelector(".modal.is-open");
		const set = (sel, v) => { const f = m.querySelector(sel); f.value = v; f.dispatchEvent(new Event("change", { bubbles: true })); };
		set("#f-provider", "secretmanager.googleapis.com");
		set("#f-eventType\\.secretmanager\\.googleapis\\.com", "google.cloud.audit.log.v1.written");
		set("#f-resource\\.secretmanager\\.googleapis\\.com", "Path pattern");`
	cases := []struct {
		name string
		// focus is the field focus is on when the change is made, as the
		// walk reached it; back walks with Shift+Tab.
		focus  string
		back   bool
		change string
	}{
		{"the provider chosen while focus is on Cloud Pub/Sub's Event type", "f-eventType.pubsub.googleapis.com", false, choose},
		{"the provider chosen while focus is on Cloud Pub/Sub's topic", "f-topic", false, choose},
		{"the provider chosen while Shift+Tab is on Cloud Pub/Sub's topic", "f-topic", true, choose},
		{"the focused field removed", "f-topic", false, `document.activeElement.closest(".form-row").remove();`},
		{"the form redrawn under the focused field", "f-provider", false,
			`const m = document.querySelector(".modal.is-open"); m.querySelector("form").replaceWith(m.querySelector("form").cloneNode(true));`},
	}
	inside := `(() => { const m = document.querySelector(".modal.is-open"); const a = document.activeElement;
		return m && m.contains(a) && a !== m ? a.id || a.tagName : "outside:" + (a ? a.tagName + "#" + a.id : "none"); })()`
	for _, c := range cases {
		p.eval(`(() => { for (const m of document.querySelectorAll(".modal")) m.remove(); OPEN_MODALS.length = 0;
			document.getElementById("main").focus();
			openActionForm({ service: "run" }, ["svc"], `+string(action)+`, () => {}); return true; })()`, nil)
		p.waitFor(`document.querySelector(".modal.is-open #f-name") !== null && document.activeElement.id === "f-name"`)
		var stops []string
		key := func() string {
			if c.back {
				p.run(chromedp.KeyEvent(kb.Tab, chromedp.KeyModifiers(chromedp.ModifierShift)))
			} else {
				p.run(chromedp.KeyEvent(kb.Tab))
			}
			var id string
			p.eval(inside, &id)
			stops = append(stops, id)
			return id
		}
		// The walk to the field the change is made on.
		for i := 0; i < 12; i++ {
			if id := key(); id == c.focus || strings.HasPrefix(id, "outside:") {
				break
			}
		}
		if len(stops) == 0 || stops[len(stops)-1] != c.focus {
			t.Errorf("%s: the Tab walk never reached %s: %v", c.name, c.focus, stops)
			continue
		}
		// The change, with no key pressed after it; then two frames and a
		// moment, by which Chrome has moved focus off a hidden field.
		p.eval(`(() => { `+c.change+` return true; })()`, nil)
		p.eval(`new Promise((r) => requestAnimationFrame(() => requestAnimationFrame(() => setTimeout(() => r(true), 100))))`, nil, awaitPromise)
		var id string
		p.eval(inside, &id)
		if strings.HasPrefix(id, "outside:") {
			t.Errorf("%s: focus left the dialog with no key pressed: %s, after %v", c.name, id, stops)
			continue
		}
		// And the walk goes on inside it, both ways round its ends.
		for i := 0; i < 10; i++ {
			if got := key(); strings.HasPrefix(got, "outside:") {
				t.Errorf("%s: key %d after the change took focus out of the dialog: %v", c.name, i+1, stops)
				break
			}
		}
	}
}
