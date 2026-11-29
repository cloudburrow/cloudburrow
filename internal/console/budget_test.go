package console

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"
)

// budgetProvider records the deadline its create was given.
type budgetProvider struct {
	fakeProvider
	budget time.Duration
	left   *time.Duration
}

func (budgetProvider) CreateForm() (string, []Field) {
	return "Create", []Field{{Name: "name", Label: "Name", Type: "text"}}
}

func (p budgetProvider) Create(ctx context.Context, _ string, _ map[string]string) (string, error) {
	if d, ok := ctx.Deadline(); ok {
		*p.left = time.Until(d)
	}
	return "made", nil
}

func (p budgetProvider) MutationBudget() time.Duration { return p.budget }

// A provider whose create waits on a rollout gets its own budget, and every
// other keeps the default minute; a budget under the default is ignored
// (#1348: a Cloud Run instance's create waits until it is ready).
func TestMutationBudgetIsTheProviders(t *testing.T) {
	for _, tc := range []struct {
		budget time.Duration
		min    time.Duration
		max    time.Duration
	}{
		{0, 55 * time.Second, mutationBudget},
		{time.Second, 55 * time.Second, mutationBudget},
		{5*time.Minute + 30*time.Second, 5 * time.Minute, 5*time.Minute + 30*time.Second},
	} {
		var left time.Duration
		srv := serve(t, budgetProvider{fakeProvider: fakeProvider{id: "b", title: "B"}, budget: tc.budget, left: &left})
		resp, err := http.Post(srv.URL+"/api/resources/b?project=p", "application/json", strings.NewReader(`{"name":"x"}`))
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK || left < tc.min || left > tc.max {
			t.Errorf("budget %v: create = %d with %v left; want between %v and %v", tc.budget, resp.StatusCode, left, tc.min, tc.max)
		}
	}
}

// The services list carries a provider's budget where it is over the
// default minute, as mutationBudgetMs, and nothing for the rest, so the
// page's deadline on that provider's mutations is its budget and slack
// rather than the default 70 s (#2259: a Cloud Run deploy still pulling its
// image onto a remote compute host was cut off at 70 s). The page's side:
// writeDeadlineFor in send.
func TestServicesListTheirMutationBudget(t *testing.T) {
	var left time.Duration
	srv := serve(t,
		budgetProvider{fakeProvider: fakeProvider{id: "slow", title: "Slow"}, budget: 5*time.Minute + 30*time.Second, left: &left},
		budgetProvider{fakeProvider: fakeProvider{id: "short", title: "Short"}, budget: time.Second, left: &left},
		fakeProvider{id: "plain", title: "Plain"})
	code, body := get(t, srv, "/api/services", nil)
	if code != http.StatusOK {
		t.Fatalf("GET /api/services = %d %s", code, body)
	}
	var listed struct {
		Services []map[string]any `json:"services"`
	}
	if err := json.Unmarshal([]byte(body), &listed); err != nil {
		t.Fatal(err)
	}
	got := map[string]any{}
	for _, s := range listed.Services {
		got[s["id"].(string)] = s["mutationBudgetMs"]
	}
	if got["slow"] != float64(330000) || got["short"] != nil || got["plain"] != nil {
		t.Errorf("mutationBudgetMs = %v; want slow 330000 and none for short or plain", got)
	}

	src := consoleAsset(t, "console.js")
	for _, want := range []string{
		"function writeDeadlineFor(path)",
		"capabilityOf(decodeURIComponent(m[1])).mutationBudgetMs",
		"budget + 10000",
		"deadline: writeDeadlineFor(path),",
	} {
		if !strings.Contains(src, want) {
			t.Errorf("console.js send is missing %q", want)
		}
	}
}
