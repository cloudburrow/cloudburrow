//go:build browser

package browser

import (
	"net/url"
	"strings"
	"testing"
)

// TestPacketMirroringThroughTheBrowser2562 (#2562): VPC network's Packet
// mirroring page lists the project's policies, and its Create policy form
// asks for the policy name, enforcement, network, mirrored sources,
// collector destination and mirrored traffic (protocols, IP ranges and
// direction once filtered), every control named. Creating with no
// collector configured for Packet Mirroring shows the API's refusal.
func TestPacketMirroringThroughTheBrowser2562(t *testing.T) {
	needService(t, "vpc-packet-mirroring")
	project := uniqueProject(t)
	q := "?project=" + url.QueryEscape(project)
	const list = "/networking/packetmirroring/list"
	createButton := `[...document.querySelectorAll("#view button")].find((b) => b.textContent.trim().startsWith("Create"))`

	p := open(t)
	p.navigate(list + q)
	p.waitFor(settled + ` && ` + createButton + ` !== undefined`)
	var body string
	p.eval(`document.querySelector("#view").textContent`, &body)
	if !strings.Contains(body, "Collector destination") {
		t.Errorf("the Packet mirroring list = %q", body)
	}
	p.eval(`(() => { `+createButton+`.click(); return true; })()`, nil)
	p.waitFor(`document.querySelector("#f-name") !== null && document.querySelector("#f-collector") !== null`)
	for _, id := range []string{"f-enable", "f-network", "f-subnets", "f-tags", "f-instances", "f-traffic"} {
		var ok bool
		p.eval(`document.querySelector("#`+id+`, [name='`+strings.TrimPrefix(id, "f-")+`']") !== null`, &ok)
		if !ok {
			t.Errorf("Create policy has no %s", id)
		}
	}
	for _, u := range p.unnamedControls() {
		t.Errorf("Create policy: an unnamed %s", u)
	}
	// The API's refusal, which the page shows, is the create's 400.
	p.expected = append(p.expected, "status of 400 (Bad Request) http://"+endpoint(t, envConsole)+"/api/resources/vpc-packet-mirroring?project="+url.QueryEscape(project))
	p.submitForm(map[string]string{"name": "bpm", "tags": "web", "collector": "us-central1/none"}, "name")
	p.waitFor(`document.querySelector("#view").textContent.includes("forwardingRules/none")`)
}
