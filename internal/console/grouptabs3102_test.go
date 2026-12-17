package console

import (
	"encoding/json"
	"strings"
	"testing"
)

// TestStackedGroupDrawsEveryMember3102 holds console.js to drawing a
// stacked group (Section.Stacked) as Google's Dataform Releases &
// Scheduling tab is: every member in the group's tab, each under its label
// with its own actions, and no strip, so a later member's actions (Create
// workflow configuration) are on the tab with the first's (#3102, after
// #3095 took later members out of the page's strip).
func TestStackedGroupDrawsEveryMember3102(t *testing.T) {
	b, _ := json.Marshal(Section{ID: "a", Label: "A", Group: "G", Stacked: true})
	if !strings.Contains(string(b), `"stacked":true`) {
		t.Errorf("Stacked is not sent to the page: %s", b)
	}
	if b, _ = json.Marshal(Section{ID: "a"}); strings.Contains(string(b), "stacked") {
		t.Errorf("an unstacked section sends stacked: %s", b)
	}
	js, err := assets.ReadFile("assets/console.js")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		// Every member is drawn, each into its own body, with its heading.
		"for (const { m, body } of parts) {\n      drawSectionInto(body, m);",
		"el(\"h2\", { class: \"group-member-heading\", id: `member-heading-${m.id}`, text: m.label }), body)",
		// Each member's list poll keeps running.
		"registerListPoll(() => ticks.forEach((tick) => tick()))",
		// No strip for a stacked group.
		"if (!section.group || stacked(section)) return null;",
	} {
		if !strings.Contains(string(js), want) {
			t.Errorf("console.js lacks %q", want)
		}
	}
}
