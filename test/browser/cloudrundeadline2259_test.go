//go:build browser

package browser

import (
	"encoding/json"
	"net/http"
	"testing"
)

// TestCloudRunDeployDeadlineIsTheServersBudget (#2259): the page waits on a
// Cloud Run deploy for as long as the console's server may, its budget plus
// the same 10 s of slack every mutation has, and not the default 70 s. A
// deploy waits until its revision is ready, which on a remote compute host
// still pulling the image took longer than 70 s, and the page answered
// "did not answer within 70s" while the server went on to finish it
// (TestByocWalkThroughMovesAcrossClouds, run 46287396989; now
// TestByocWalkThroughCarriesAServiceAcrossClouds). A service
// without a budget of its own keeps the 70 s.
func TestCloudRunDeployDeadlineIsTheServersBudget(t *testing.T) {
	code, body := consoleDo(t, http.MethodGet, "/api/services", "")
	if code != http.StatusOK {
		t.Fatalf("GET /api/services = %d %s", code, body)
	}
	var listed struct {
		Services []struct {
			ID               string `json:"id"`
			MutationBudgetMs int64  `json:"mutationBudgetMs"`
		} `json:"services"`
	}
	if err := json.Unmarshal([]byte(body), &listed); err != nil {
		t.Fatalf("GET /api/services: %v: %s", err, body)
	}
	var runBudget int64
	plain := ""
	for _, s := range listed.Services {
		switch {
		case s.ID == "run":
			runBudget = s.MutationBudgetMs
		case plain == "" && s.MutationBudgetMs == 0:
			plain = s.ID
		}
	}
	// The instance's readyTimeout (5 minutes unless set) and 30 s for the
	// operation's own answer, as a Cloud Run instance's create has.
	if runBudget <= 60000 {
		t.Fatalf("Cloud Run's mutationBudgetMs = %d; want the adapter's ready timeout and 30 s, over the default minute", runBudget)
	}
	if plain == "" {
		t.Fatal("every service has a budget of its own; want one with the default to compare")
	}

	p := open(t)
	p.navigate("/run")
	p.waitFor(`typeof SERVICES !== "undefined" && SERVICES.some((s) => s.id === "run")`)
	var got struct {
		Create, Delete, Action, Plain int64
	}
	p.eval(`({
		Create: writeDeadlineFor("/api/resources/run?project=p"),
		Delete: writeDeadlineFor("/api/resources/run?project=p&name=s"),
		Action: writeDeadlineFor("/api/actions/run?project=p"),
		Plain: writeDeadlineFor("/api/resources/`+plain+`?project=p"),
	})`, &got)
	want := runBudget + 10000
	if got.Create != want || got.Delete != want || got.Action != want {
		t.Errorf("Cloud Run's create, delete and action deadlines = %d, %d, %d ms; want its budget %d ms and 10 s, %d",
			got.Create, got.Delete, got.Action, runBudget, want)
	}
	if got.Plain != 70000 {
		t.Errorf("%s's mutation deadline = %d ms; want the default 70000", plain, got.Plain)
	}
}
