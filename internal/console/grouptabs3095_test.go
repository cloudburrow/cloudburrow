package console

import (
	"regexp"
	"strings"
	"testing"
)

// TestGroupedSectionsAreOneTab3095 holds console.js to drawing sections that
// share a Group as one tab in the page's strip (#1845, #3095): a group's
// members after its first get no tab there, not even a hidden one, which a
// reader of the strip took for a top-level tab (the BigQuery table's
// Lineage tab showed as Lineage and List). Their labels go on the strip
// inside the group's tab, which an unavailable member keeps as well.
func TestGroupedSectionsAreOneTab3095(t *testing.T) {
	b, err := assets.ReadFile("assets/console.js")
	if err != nil {
		t.Fatal(err)
	}
	js := string(b)
	if regexp.MustCompile(`hidden:\s*leadOf\(`).MatchString(js) {
		t.Error("console.js draws a group's later members as hidden tabs in the page's strip")
	}
	if !strings.Contains(js, "const tabs = sections.map((section, i) => leadOf(i) !== i ? null :") {
		t.Error("console.js no longer draws one tab per group in the page's strip")
	}
	if !strings.Contains(js, "text: section.group ? section.group : section.label") {
		t.Error("a group's tab is not named after its group")
	}
	fail := regexp.MustCompile(`if \(failure\) \{[^}]*return setChildren\(panel, groupStrip\(section\),`)
	if !fail.MatchString(js) {
		t.Error("an unavailable grouped section drops its group's strip, leaving its siblings unreachable")
	}
	if !strings.Contains(js, `const sub = groupStrip(section);`) {
		t.Error("a grouped section does not draw its group's strip")
	}
}
