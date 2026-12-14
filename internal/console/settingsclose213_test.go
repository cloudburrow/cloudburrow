package console

import (
	"regexp"
	"strings"
	"testing"
)

// TestSettingsPanelClosesBehindItsLinks (main run 49172733506): the pages
// Settings and utilities links to (Communication, Mail, Instance) close its
// panel through closeSettingsPanel, which reads open from the button's
// aria-expanded too. is-open lands a frame after the panel is shown, so a
// page that asked only overlayOpen left the panel open when its link was
// followed before that frame (TestCloudSQLCommunicationPageOptIn2480).
func TestSettingsPanelClosesBehindItsLinks(t *testing.T) {
	src := consoleAsset(t, "console.js")
	if regexp.MustCompile(`if \(settings && overlayOpen\(settings\)\)`).MatchString(src) {
		t.Error("console.js closes the settings panel on overlayOpen alone; use closeSettingsPanel")
	}
	for _, fn := range []string{"renderCommunication", "renderMail", "renderInstance"} {
		i := strings.Index(src, "async function "+fn+"(view")
		if i < 0 {
			t.Fatalf("console.js has no %s", fn)
		}
		body := src[i:]
		if j := strings.Index(body[1:], "\nasync function "); j >= 0 {
			body = body[:j+1]
		}
		if !strings.Contains(body, "closeSettingsPanel();") {
			t.Errorf("%s does not call closeSettingsPanel", fn)
		}
	}
	i := strings.Index(src, "function closeSettingsPanel()")
	if i < 0 || !strings.Contains(src[i:i+600], `button.getAttribute("aria-expanded") === "true"`) {
		t.Error("closeSettingsPanel no longer reads open from the settings button")
	}
}
