package admin

import (
	"encoding/json"
	"math/rand/v2"
	"net/http"
	"strings"
	"testing"

	"github.com/cloudburrow/cloudburrow/internal/portrange"
)

// TestInstanceInfoSaysWhatResetSeedAndStateAccept (#801): GET /admin/instance
// lists the reset components in reset order with whether each can be scoped
// to a project, the startup seed's components (none until up records one),
// the seedable components, and the manifest an export would carry; and what
// it says is what the handlers do: a project reset of a component it marks
// unscoped is refused, one it marks scoped succeeds, and reseed is refused
// while it lists no startup seed.
func TestInstanceInfoSaysWhatResetSeedAndStateAccept(t *testing.T) {
	a, _, _ := stateAPI()
	calls := []string{}
	a.RegisterResetter(projectResetter{fakeResetter{name: "tasks", calls: &calls}}, fakeResetter{name: "logging"})
	a.RegisterSeeder(fakeSeeder{name: "tasks"})
	a.RegisterSeeder(fakeSeeder{name: "secretmanager"})
	srv := serve(a)
	defer srv.Close()

	info := func() InstanceInfo {
		t.Helper()
		resp, err := http.Get(srv.URL + "/admin/instance")
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var got InstanceInfo
		if err := json.NewDecoder(resp.Body).Decode(&got); err != nil || resp.StatusCode != http.StatusOK {
			t.Fatalf("GET /admin/instance = %d: %v", resp.StatusCode, err)
		}
		return got
	}
	got := info()
	if len(got.Reset) != 2 || got.Reset[0] != (ResetTarget{"tasks", true}) || got.Reset[1] != (ResetTarget{"logging", false}) {
		t.Errorf("reset = %+v, want tasks (by project) then logging", got.Reset)
	}
	if strings.Join(got.Seed, ",") != "secretmanager,tasks" || len(got.Reseed) != 0 {
		t.Errorf("seed = %q, reseed = %q", got.Seed, got.Reseed)
	}
	var names []string
	for _, s := range got.State.Services {
		names = append(names, s.Name)
		if s.Name == "pubsub" && (s.Captured || s.Reason == "") {
			t.Errorf("pubsub = %+v, want not captured with its reason", s)
		}
	}
	if strings.Join(names, ",") != "pubsub,secretmanager,tasks" || !got.State.ContainsSecretValues || got.State.Format != StateFormat {
		t.Errorf("state = %+v", got.State)
	}

	if code, body := post(t, srv.URL+"/admin/reset?reseed=true", ""); code != http.StatusBadRequest {
		t.Errorf("reseed with no startup seed listed = %d %s, want 400", code, body)
	}
	if code, body := post(t, srv.URL+"/admin/reset?service=logging&project=p", ""); code != http.StatusBadRequest {
		t.Errorf("a project reset of logging, listed as unscoped = %d %s, want 400", code, body)
	}
	if code, body := post(t, srv.URL+"/admin/reset?service=tasks&project=p", ""); code != http.StatusOK || strings.Join(calls, ",") != "tasks@p" {
		t.Errorf("a project reset of tasks, listed as scoped = %d %s, calls %q", code, body, calls)
	}

	plan, err := a.PlanSeed([]byte(`{"components":{"tasks":{}}}`), true)
	if err != nil {
		t.Fatal(err)
	}
	a.SetStartupSeed(plan)
	if got := info(); strings.Join(got.Reseed, ",") != "tasks" {
		t.Errorf("reseed after up recorded a startup seed = %q, want tasks", got.Reseed)
	}
}

// TestInstanceInfoNeedsTheToken: the route is behind the admin token like
// every other (#553).
func TestInstanceInfoNeedsTheToken(t *testing.T) {
	a := NewAPI(NewRecorder(10, nil))
	a.RequireToken("tok")
	srv := serve(a)
	defer srv.Close()
	resp, err := http.Get(srv.URL + "/admin/instance")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("GET /admin/instance without the token = %d, want 401", resp.StatusCode)
	}
}

// GET /admin/instance and GET /admin/ports carry the instance's port range
// and the ports of it handed out (#2376), which the console's Instance page
// shows.
func TestInstanceInfoShowsThePortRange(t *testing.T) {
	t.Cleanup(portrange.Reset)
	portrange.Reset()
	a, _, _ := stateAPI()
	srv := serve(a)
	defer srv.Close()
	get := func(path string, v any) {
		t.Helper()
		resp, err := http.Get(srv.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if err := json.NewDecoder(resp.Body).Decode(v); err != nil || resp.StatusCode != http.StatusOK {
			t.Fatalf("GET %s = %d: %v", path, resp.StatusCode, err)
		}
	}
	var info InstanceInfo
	get("/admin/instance", &info)
	if info.Ports.Range != "" || info.Ports.InUse == nil {
		t.Errorf("with no range, ports = %+v", info.Ports)
	}
	r := portrange.Range{Lo: 20000 + rand.IntN(11000)}
	r.Hi = r.Lo + 9
	portrange.Configure(r, []int{r.Lo})
	p, err := portrange.Pick("127.0.0.1")
	if err != nil {
		t.Fatal(err)
	}
	get("/admin/instance", &info)
	var ports portrange.Use
	get("/admin/ports", &ports)
	for _, u := range []portrange.Use{info.Ports, ports} {
		if u.Range != r.String() || u.Size != 10 || u.Fixed != 1 || len(u.InUse) != 1 || u.InUse[0] != p || u.Free != 8 {
			t.Errorf("ports = %+v; want %s with %d handed out", u, r, p)
		}
	}
}
