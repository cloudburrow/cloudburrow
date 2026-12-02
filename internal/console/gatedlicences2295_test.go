package console

import (
	"strings"
	"testing"

	"github.com/cloudburrow/cloudburrow/internal/modelgarden"
)

// TestConsoleGatedLicences (#2295): Query settings' checkboxes name the
// licences the instance's pinned models are published under, link them,
// say plainly that they forbid production and commercial use, start
// unchecked, and are sent with the query.
func TestConsoleGatedLicences(t *testing.T) {
	src := consoleAsset(t, "console.js")
	for _, key := range []string{modelgarden.TermsTimesFM, modelgarden.TermsTabFM} {
		licence, url := modelgarden.LicenceOf(key, modelgarden.DefaultTabFMVersion)
		for _, want := range []string{licence, url} {
			if !strings.Contains(src, want) {
				t.Errorf("console.js has no %q", want)
			}
		}
	}
	for _, want := range []string{"forbids production and commercial use", "I accept the ",
		`acceptTimesFMTerms: settings.acceptTimesFMTerms === true`, `acceptTabFMTerms: settings.acceptTabFMTerms === true`,
		"box.checked = settings[l.key] === true", "licenceSet,"} {
		if !strings.Contains(src, want) {
			t.Errorf("console.js has no %q", want)
		}
	}
}
