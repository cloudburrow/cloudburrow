package console

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"testing"
)

// fakeCommunication keeps opted-in users as the Cloud SQL Admin API does.
type fakeCommunication struct{ in map[string]map[string]bool }

func (f *fakeCommunication) MaintenanceNotificationEmails(project string) []string {
	out := []string{}
	for e := range f.in[project] {
		out = append(out, e)
	}
	sort.Strings(out)
	return out
}

func (f *fakeCommunication) SetMaintenanceNotification(project, email string, enabled bool) ([]string, error) {
	if email == "refuse@example.com" {
		return nil, errors.New("refused")
	}
	if f.in[project] == nil {
		f.in[project] = map[string]bool{}
	}
	if enabled {
		f.in[project][email] = true
	} else {
		delete(f.in[project], email)
	}
	return f.MaintenanceNotificationEmails(project), nil
}

// TestCommunicationAPI (#2480): the Communication page's notifications,
// with whether the user's email gets each on a project, and Email turned
// on and off for one user on one project only.
func TestCommunicationAPI(t *testing.T) {
	c := New("127.0.0.1:0", nil)
	srv := httptest.NewServer(c.Handler())
	t.Cleanup(srv.Close)
	call := func(method, path, body string) (int, map[string]any) {
		t.Helper()
		req, _ := http.NewRequest(method, srv.URL+path, strings.NewReader(body))
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		var out map[string]any
		_ = json.Unmarshal(b, &out)
		return resp.StatusCode, out
	}
	email := func(out map[string]any) bool {
		rows, _ := out["notifications"].([]any)
		if len(rows) != 1 {
			t.Fatalf("notifications = %v", out)
		}
		r := rows[0].(map[string]any)
		if r["id"] != "cloudsql-maintenance-window" || r["product"] != "Cloud SQL" || r["name"] != "Maintenance window" {
			t.Fatalf("the row = %v", r)
		}
		return r["email"] == true
	}
	if code, _ := call("GET", "/api/communication?project=p1", ""); code != http.StatusServiceUnavailable {
		t.Fatalf("with no Cloud SQL = %d", code)
	}
	f := &fakeCommunication{in: map[string]map[string]bool{}}
	c.SetCommunication(f)
	if code, out := call("GET", "/api/communication?project=p1&email=ana@example.com", ""); code != 200 || email(out) {
		t.Fatalf("before opting in = %d %v", code, out)
	}
	for _, bad := range []string{`{"project":"p1","email":"ana","id":"cloudsql-maintenance-window","enabled":true}`,
		`{"project":"","email":"ana@example.com","id":"cloudsql-maintenance-window","enabled":true}`,
		`{"project":"p1","email":"ana@example.com","id":"cloudsql-maintenance-window"}`} {
		if code, _ := call("POST", "/api/communication", bad); code != http.StatusBadRequest {
			t.Errorf("%s = %d, want 400", bad, code)
		}
	}
	if code, _ := call("POST", "/api/communication", `{"project":"p1","email":"ana@example.com","id":"other","enabled":true}`); code != http.StatusNotFound {
		t.Errorf("an unknown notification = %d", code)
	}
	if code, out := call("POST", "/api/communication", `{"project":"p1","email":"ana@example.com","id":"cloudsql-maintenance-window","enabled":true}`); code != 200 || !email(out) {
		t.Fatalf("Email On = %d %v", code, out)
	}
	if got := f.MaintenanceNotificationEmails("p1"); len(got) != 1 || got[0] != "ana@example.com" {
		t.Fatalf("opted in = %v", got)
	}
	// Another user, and another project, are not opted in.
	if _, out := call("GET", "/api/communication?project=p1&email=bo@example.com", ""); email(out) {
		t.Error("another user reads On")
	}
	if _, out := call("GET", "/api/communication?project=p2&email=ana@example.com", ""); email(out) {
		t.Error("another project reads On")
	}
	if code, _ := call("POST", "/api/communication", `{"project":"p1","email":"refuse@example.com","id":"cloudsql-maintenance-window","enabled":true}`); code != http.StatusBadRequest {
		t.Errorf("a refusal = %d", code)
	}
	if code, out := call("POST", "/api/communication", `{"project":"p1","email":"ana@example.com","id":"cloudsql-maintenance-window","enabled":false}`); code != 200 || email(out) {
		t.Fatalf("Email Off = %d %v", code, out)
	}
	if got := f.MaintenanceNotificationEmails("p1"); len(got) != 0 {
		t.Fatalf("after Off = %v", got)
	}
}
