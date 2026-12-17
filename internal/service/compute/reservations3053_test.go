package compute

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"cloud.google.com/go/orgpolicy/apiv2/orgpolicypb"

	"github.com/cloudburrow/cloudburrow/internal/orgpolicy"
)

// resCall is one call as project, its operation waited for.
func resCall(t *testing.T, s *Server, project, method, path string, body obj) (obj, error) {
	t.Helper()
	out, err := s.Call(method, project, path, nil, body)
	if err == nil && out != nil && out["kind"] == "compute#operation" && out["status"] != "DONE" {
		s.waitOp(context.Background(), str(out, "selfLink"))
	}
	return out, err
}

func resMust(t *testing.T, s *Server, project, method, path string, body obj) obj {
	t.Helper()
	out, err := resCall(t, s, project, method, path, body)
	if err != nil {
		t.Fatalf("%s %s %s: %v", project, method, path, err)
	}
	return out
}

func resWant(t *testing.T, s *Server, project string, code int, want, method, path string, body obj) {
	t.Helper()
	_, err := resCall(t, s, project, method, path, body)
	if ErrorStatus(err) != code || !strings.Contains(fmt.Sprint(err), want) {
		t.Errorf("%s %s %s: %v; want %d with %q", project, method, path, err, code, want)
	}
}

func resVM(name, mt string, aff obj) obj {
	b := obj{"name": name, "machineType": "zones/us-central1-a/machineTypes/" + mt,
		"disks":             []any{obj{"boot": true, "initializeParams": obj{"sourceImage": "projects/debian-cloud/global/images/family/debian-12"}}},
		"networkInterfaces": []any{obj{"network": "global/networks/default"}}}
	if aff != nil {
		b["reservationAffinity"] = aff
	}
	return b
}

func specific(v string) obj {
	return obj{"consumeReservationType": "SPECIFIC_RESERVATION", "key": reservationNameKey, "values": []any{v}}
}

func reservationBody(name, mt string, count int, extra obj) obj {
	b := obj{"name": name, "specificReservation": obj{"count": fmt.Sprint(count), "instanceProperties": obj{"machineType": mt}}}
	for k, v := range extra {
		b[k] = v
	}
	return b
}

// TestReservationsOfIssue3053: reservations' insert checks (Google's
// documented messages), their accounting as VMs of each reservation
// affinity start, stop, suspend, resume and are deleted, resize, update,
// delete and auto-delete.
func TestReservationsOfIssue3053(t *testing.T) {
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	var mu sync.Mutex
	clock := func() time.Time { mu.Lock(); defer mu.Unlock(); return now }
	s, err := New(Options{VMs: fakeVMs{}, Now: clock,
		ProjectOrganization: func(p string) (string, bool) {
			switch p {
			case "lone":
				return "", true
			case "other-org":
				return "organizations/2", true
			case "missing":
				return "", false
			}
			return "organizations/1", true
		}})
	if err != nil {
		t.Fatal(err)
	}
	const z = "zones/us-central1-a/"
	rz := z + "reservations"
	inUse := func(project, name string) string {
		t.Helper()
		o := resMust(t, s, project, "GET", rz+"/"+name, nil)
		return str(objOf(o["specificReservation"]), "inUseCount")
	}
	consumed := func(project, vm string) string {
		t.Helper()
		o := resMust(t, s, project, "GET", z+"instances/"+vm, nil)
		return str(objOf(objOf(o["resourceStatus"])["reservationConsumptionInfo"]), "consumedReservation")
	}

	// Insert's checks.
	for _, c := range []struct {
		body obj
		code int
		want string
	}{
		{reservationBody("r", "n2-standard-2", 0, nil), 400, "Must be greater than or equal to 1"},
		{reservationBody("r", "n2-standard-2", 1001, nil), 400, "Invalid value for field 'resource.specificReservation.count': 1001. Must be less than or equal to 1000"},
		{reservationBody("r", "nope-1", 1, nil), 400, "does not exist in zone"},
		{obj{"name": "r", "specificReservation": obj{"count": "1", "sourceInstanceTemplate": "global/instanceTemplates/t",
			"instanceProperties": obj{"machineType": "e2-small"}}}, 400, "Reservation cannot override properties populated by source resource."},
		{obj{"name": "r", "specificReservation": obj{"count": "1", "sourceInstanceTemplate": "global/instanceTemplates/none"}}, 400, "Source resource reference provided invalid."},
		{obj{"name": "r", "specificReservation": obj{"count": "1", "sourceInstanceTemplate": "projects/q/global/instanceTemplates/t"}}, 400, "Cross project referencing is not allowed for this resource."},
		{reservationBody("r", "n2-standard-2", 1, obj{"deploymentType": "DENSE"}), 501, "deploymentType"},
		{reservationBody("r", "n2-standard-2", 1, obj{"shareSettings": obj{"shareType": "SPECIFIC_PROJECTS"}}), 400, "Have to share with at least 1 project."},
		{reservationBody("r", "n2-standard-2", 1, obj{"shareSettings": obj{"shareType": "SPECIFIC_PROJECTS", "projectMap": obj{"p": obj{"projectId": "p"}}}}),
			400, "Project p which is the owner project of this reservation is always included in the share projects, please do not add it."},
		{reservationBody("r", "n2-standard-2", 1, obj{"shareSettings": obj{"shareType": "SPECIFIC_PROJECTS", "projectMap": obj{"other-org": obj{}}}}),
			400, "Project other-org doesn't exist or doesn't belong to the same organization of the current project."},
		{reservationBody("r", "n2-standard-2", 1, obj{"shareSettings": obj{"shareType": "SPECIFIC_PROJECTS", "projectMap": obj{"missing": obj{}}}}),
			400, "Project missing doesn't exist"},
		{reservationBody("r", "n2-standard-2", 1, obj{"deleteAtTime": "2026-12-16T11:00:00Z"}), 400, "in the future"},
	} {
		resWant(t, s, "p", c.code, c.want, "POST", rz, c.body)
	}
	many := obj{}
	for i := 0; i <= maxShareProjects; i++ {
		many[fmt.Sprintf("c%d", i)] = obj{}
	}
	resWant(t, s, "p", 400, "Can only share with at most 100 projects.", "POST", rz,
		reservationBody("r", "n2-standard-2", 1, obj{"shareSettings": obj{"shareType": "SPECIFIC_PROJECTS", "projectMap": many}}))
	resWant(t, s, "lone", 400, "Cannot create Shared Reservations in a project that does not belong to an organization.", "POST", rz,
		reservationBody("r", "n2-standard-2", 1, obj{"shareSettings": obj{"shareType": "SPECIFIC_PROJECTS", "projectMap": obj{"c": obj{}}}}))
	resWant(t, s, "p", 404, "", "GET", rz+"/r", nil)

	// An automatically consumed reservation of two n2-standard-2.
	resMust(t, s, "p", "POST", rz, reservationBody("auto", "n2-standard-2", 2, obj{"description": "d"}))
	resWant(t, s, "p", 409, "already exists", "POST", rz, reservationBody("auto", "n2-standard-2", 2, nil))
	r := resMust(t, s, "p", "GET", rz+"/auto", nil)
	if r["kind"] != "compute#reservation" || r["status"] != "READY" || r["specificReservationRequired"] != false ||
		str(objOf(r["shareSettings"]), "shareType") != "LOCAL" || str(objOf(r["specificReservation"]), "count") != "2" ||
		str(objOf(objOf(r["specificReservation"])["instanceProperties"]), "machineType") != "n2-standard-2" {
		t.Fatalf("reservation: %v", r)
	}
	if _, ok := r["_props"]; ok {
		t.Error("an internal field is returned")
	}
	resMust(t, s, "p", "POST", z+"instances", resVM("a1", "n2-standard-2", nil))
	if got := consumed("p", "a1"); got != "projects/p/zones/us-central1-a/reservations/auto" {
		t.Errorf("a1 consumes %q", got)
	}
	if o := resMust(t, s, "p", "GET", z+"instances/a1", nil); str(objOf(o["reservationAffinity"]), "consumeReservationType") != "ANY_RESERVATION" {
		t.Errorf("default affinity: %v", o["reservationAffinity"])
	}
	resMust(t, s, "p", "POST", z+"instances", resVM("other", "e2-small", nil)) // another machine type
	resMust(t, s, "p", "POST", z+"instances", resVM("none", "n2-standard-2", obj{"consumeReservationType": "NO_RESERVATION"}))
	resMust(t, s, "p", "POST", z+"instances", resVM("a2", "n2-standard-2", nil))
	if consumed("p", "other") != "" || consumed("p", "none") != "" || consumed("p", "a2") == "" {
		t.Errorf("other %q none %q a2 %q", consumed("p", "other"), consumed("p", "none"), consumed("p", "a2"))
	}
	if inUse("p", "auto") != "2" {
		t.Fatalf("inUseCount = %s, want 2", inUse("p", "auto"))
	}
	// Full: the next VM runs on demand.
	resMust(t, s, "p", "POST", z+"instances", resVM("a3", "n2-standard-2", nil))
	if consumed("p", "a3") != "" {
		t.Errorf("a3 consumes %q from a full reservation", consumed("p", "a3"))
	}
	// Stop releases, start consumes again; suspend and resume alike.
	resMust(t, s, "p", "POST", z+"instances/a1/stop", nil)
	if inUse("p", "auto") != "1" || consumed("p", "a1") != "" {
		t.Errorf("after stop: inUseCount %s, a1 consumes %q", inUse("p", "auto"), consumed("p", "a1"))
	}
	resMust(t, s, "p", "POST", z+"instances/a1/start", nil)
	if inUse("p", "auto") != "2" {
		t.Errorf("after start: inUseCount %s", inUse("p", "auto"))
	}
	resMust(t, s, "p", "POST", z+"instances/a1/suspend", nil)
	if inUse("p", "auto") != "1" {
		t.Errorf("after suspend: inUseCount %s", inUse("p", "auto"))
	}
	resMust(t, s, "p", "POST", z+"instances/a1/resume", nil)
	if inUse("p", "auto") != "2" {
		t.Errorf("after resume: inUseCount %s", inUse("p", "auto"))
	}
	// Resize: 1 to 1000; smaller than its consumers, the last run on.
	resWant(t, s, "p", 400, "Must be less than or equal to 1000", "POST", rz+"/auto/resize", obj{"specificSkuCount": "1001"})
	resWant(t, s, "p", 400, "Must be greater than or equal to 1", "POST", rz+"/auto/resize", obj{"specificSkuCount": "0"})
	resMust(t, s, "p", "POST", rz+"/auto/resize", obj{"specificSkuCount": "1"})
	if inUse("p", "auto") != "1" || consumed("p", "a1") == "" || consumed("p", "a2") != "" {
		t.Errorf("after resize to 1: inUseCount %s, a1 %q, a2 %q", inUse("p", "auto"), consumed("p", "a1"), consumed("p", "a2"))
	}
	resMust(t, s, "p", "POST", rz+"/auto/resize", obj{"specificSkuCount": "3"})

	// Spot VMs consume none.
	sp := resVM("spot2", "n2-standard-2", nil)
	sp["scheduling"] = obj{"provisioningModel": "SPOT"}
	resMust(t, s, "p", "POST", z+"instances", sp)
	if consumed("p", "spot2") != "" {
		t.Error("a Spot VM consumes a reservation")
	}
	sp = resVM("spot3", "n2-standard-2", specific("auto"))
	sp["scheduling"] = obj{"provisioningModel": "SPOT"}
	resWant(t, s, "p", 400, "Spot VMs and preemptible VMs can't consume reservations", "POST", z+"instances", sp)

	// A specifically targeted reservation: ANY never consumes it.
	resMust(t, s, "p", "POST", rz, reservationBody("spec", "e2-small", 1, obj{"specificReservationRequired": true}))
	resMust(t, s, "p", "POST", z+"instances", resVM("any-e2", "e2-small", nil))
	if consumed("p", "any-e2") != "" {
		t.Error("an ANY_RESERVATION VM consumes a specifically targeted reservation")
	}
	for _, c := range []struct {
		aff  obj
		want string
	}{
		{specific("nope"), "No available resources in specified reservations [nope]"},
		{obj{"consumeReservationType": "SPECIFIC_RESERVATION", "key": "x", "values": []any{"spec"}}, reservationNameKey},
		{obj{"consumeReservationType": "ANY_RESERVATION", "key": reservationNameKey}, "only with consumeReservationType SPECIFIC_RESERVATION"},
		{obj{"consumeReservationType": "SOME"}, "Must be ANY_RESERVATION"},
	} {
		resWant(t, s, "p", 400, c.want, "POST", z+"instances", resVM("bad", "e2-small", c.aff))
	}
	resWant(t, s, "p", 400, "No available resources in specified reservations [spec]: the VM's machine type n2-standard-2", "POST", z+"instances", resVM("bad", "n2-standard-2", specific("spec")))
	resMust(t, s, "p", "POST", z+"instances", resVM("s1", "e2-small", specific("spec")))
	if consumed("p", "s1") != "projects/p/zones/us-central1-a/reservations/spec" {
		t.Errorf("s1 consumes %q", consumed("p", "s1"))
	}
	resWant(t, s, "p", 400, "No available resources in specified reservations [spec]: all 1 VMs", "POST", z+"instances", resVM("s2", "e2-small", specific("spec")))
	resWant(t, s, "p", 404, "", "GET", z+"instances/s2", nil)
	// Its consumers block delete, resize below them and a change of how
	// it is consumed.
	resWant(t, s, "p", 400, "already being used by 'projects/p/zones/us-central1-a/instances/s1'", "DELETE", rz+"/spec", nil)
	resMust(t, s, "p", "POST", rz, reservationBody("spec2", "e2-micro", 2, obj{"specificReservationRequired": true}))
	resMust(t, s, "p", "POST", z+"instances", resVM("m1", "e2-micro", specific("spec2")))
	resMust(t, s, "p", "POST", z+"instances", resVM("m2", "e2-micro", specific("spec2")))
	resWant(t, s, "p", 400, "2 VMs consume the specifically targeted reservation", "POST", rz+"/spec2/resize", obj{"specificSkuCount": "1"})
	resMust(t, s, "p", "DELETE", z+"instances/m2", nil)
	resMust(t, s, "p", "POST", rz+"/spec2/resize", obj{"specificSkuCount": "1"})
	resMust(t, s, "p", "DELETE", z+"instances/m1", nil)
	resMust(t, s, "p", "DELETE", rz+"/spec2", nil)
	resMust(t, s, "p", "POST", z+"instances/s1/stop", nil)
	resMust(t, s, "p", "POST", z+"instances", resVM("s2", "e2-small", specific("spec")))
	// s1 can't start again while s2 holds the only slot.
	resWant(t, s, "p", 400, "No available resources in specified reservations [spec]", "POST", z+"instances/s1/start", nil)
	if o := resMust(t, s, "p", "GET", z+"instances/s1", nil); o["status"] != stTerminated {
		t.Errorf("s1 is %v", o["status"])
	}
	upd := func(project, name, paths string, body obj) (obj, error) {
		t.Helper()
		var q map[string][]string
		if paths != "" {
			q = map[string][]string{"paths": strings.Split(paths, "&")}
		}
		out, err := s.Call("PATCH", project, rz+"/"+name, q, body)
		if err == nil && out["status"] != "DONE" {
			s.waitOp(context.Background(), str(out, "selfLink"))
		}
		return out, err
	}
	if _, err := upd("p", "spec", "specificReservationRequired", obj{"specificReservationRequired": false}); ErrorStatus(err) != 400 {
		t.Errorf("changing consumption while consumed: %v", err)
	}
	if _, err := upd("p", "spec", "specificReservation.count", obj{}); ErrorStatus(err) != 400 || !strings.Contains(err.Error(), "create a new reservation") {
		t.Errorf("update of count: %v", err)
	}
	if _, err := upd("p", "spec", "", obj{}); ErrorStatus(err) != 400 {
		t.Errorf("update with no paths: %v", err)
	}
	resMust(t, s, "p", "DELETE", z+"instances/s2", nil)
	if _, err := upd("p", "spec", "specificReservationRequired", obj{"specificReservationRequired": false}); err != nil {
		t.Fatalf("specificReservationRequired: %v", err)
	}
	resMust(t, s, "p", "POST", z+"instances/s1/start", nil)
	resMust(t, s, "p", "POST", z+"instances/any-e2/stop", nil)
	resMust(t, s, "p", "POST", z+"instances/any-e2/start", nil)
	if consumed("p", "any-e2") != "" { // s1 holds the slot
		t.Errorf("any-e2 consumes %q", consumed("p", "any-e2"))
	}
	resMust(t, s, "p", "DELETE", z+"instances/s1", nil)
	if inUse("p", "spec") != "0" {
		t.Errorf("after delete: inUseCount %s", inUse("p", "spec"))
	}

	// Shared reservations: consumed by the consumer projects' VMs only.
	resMust(t, s, "p", "POST", rz, reservationBody("shared", "e2-medium", 2,
		obj{"shareSettings": obj{"shareType": "SPECIFIC_PROJECTS", "projectMap": obj{"c1": obj{"projectId": "c1"}}}}))
	resMust(t, s, "c1", "POST", z+"instances", resVM("c1vm", "e2-medium", specific("projects/p/reservations/shared")))
	if consumed("c1", "c1vm") != "projects/p/zones/us-central1-a/reservations/shared" {
		t.Errorf("c1vm consumes %q", consumed("c1", "c1vm"))
	}
	resWant(t, s, "c2", 400, "is not shared with project c2", "POST", z+"instances", resVM("c2vm", "e2-medium", specific("projects/p/reservations/shared")))
	resMust(t, s, "c2", "POST", z+"instances", resVM("c2any", "e2-medium", nil))
	if consumed("c2", "c2any") != "" {
		t.Error("a VM of a project the reservation is not shared with consumes it")
	}
	// Share it with c2 too, then stop sharing with c1: c1's VM runs on,
	// on demand.
	if _, err := upd("p", "shared", "shareSettings.projectMap.c2", obj{"shareSettings": obj{"projectMap": obj{"c2": obj{"projectId": "c2"}}}}); err != nil {
		t.Fatal(err)
	}
	resMust(t, s, "c2", "POST", z+"instances", resVM("c2vm", "e2-medium", specific("projects/p/reservations/shared")))
	if _, err := upd("p", "shared", "shareSettings.projectMap.c1", obj{}); err != nil {
		t.Fatal(err)
	}
	r = resMust(t, s, "p", "GET", rz+"/shared", nil)
	if pm := objOf(objOf(r["shareSettings"])["projectMap"]); len(pm) != 1 || pm["c2"] == nil {
		t.Errorf("projectMap = %v", pm)
	}
	if consumed("c1", "c1vm") != "" || inUse("p", "shared") != "1" {
		t.Errorf("c1vm consumes %q; inUseCount %s", consumed("c1", "c1vm"), inUse("p", "shared"))
	}
	if _, err := upd("p", "shared", "shareSettings.projectMap.c2", obj{}); ErrorStatus(err) != 400 || !strings.Contains(err.Error(), "Have to share with at least 1 project.") {
		t.Errorf("removing the last project: %v", err)
	}
	// ORGANIZATION: every project of the owner's organization.
	resMust(t, s, "p", "POST", rz, reservationBody("org", "e2-standard-2", 1, obj{"shareSettings": obj{"shareType": "ORGANIZATION"}}))
	resMust(t, s, "c3", "POST", z+"instances", resVM("c3vm", "e2-standard-2", nil))
	if consumed("c3", "c3vm") != "projects/p/zones/us-central1-a/reservations/org" {
		t.Errorf("c3vm consumes %q", consumed("c3", "c3vm"))
	}

	// aggregatedList and list carry inUseCount.
	agg := resMust(t, s, "p", "GET", "aggregated/reservations", nil)
	l, _ := objOf(objOf(agg["items"])["zones/us-central1-a"])["reservations"].([]any)
	if agg["kind"] != "compute#reservationAggregatedList" || len(l) != 4 {
		t.Fatalf("aggregatedList: %v", agg)
	}
	list := resMust(t, s, "p", "GET", rz, nil)
	for _, e := range list["items"].([]any) {
		if o := objOf(e); str(o, "name") == "shared" && str(objOf(o["specificReservation"]), "inUseCount") != "1" {
			t.Errorf("list: %v", o)
		}
	}

	// Delete of an automatically consumed reservation: its VMs run on.
	resMust(t, s, "p", "DELETE", rz+"/auto", nil)
	if o := resMust(t, s, "p", "GET", z+"instances/a1", nil); o["status"] != stRunning || consumed("p", "a1") != "" {
		t.Errorf("a1 after its reservation's deletion: %v %q", o["status"], consumed("p", "a1"))
	}

	// Auto-delete.
	resMust(t, s, "p", "POST", rz, reservationBody("temp", "e2-micro", 1, obj{"deleteAfterDuration": obj{"seconds": "3600"}}))
	if r := resMust(t, s, "p", "GET", rz+"/temp", nil); r["deleteAtTime"] != "2026-12-16T13:00:00Z" {
		t.Errorf("deleteAtTime = %v", r["deleteAtTime"])
	}
	if _, err := upd("p", "temp", "deleteAtTime&deleteAfterDuration", obj{}); err != nil {
		t.Fatal(err)
	}
	if r := resMust(t, s, "p", "GET", rz+"/temp", nil); r["deleteAtTime"] != nil {
		t.Errorf("auto-delete off: %v", r["deleteAtTime"])
	}
	if _, err := upd("p", "temp", "deleteAtTime", obj{"deleteAtTime": "2026-12-16T12:30:00Z"}); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	now = now.Add(31 * time.Minute)
	mu.Unlock()
	resWant(t, s, "p", 404, "", "GET", rz+"/temp", nil)

	// IAM.
	resMust(t, s, "p", "POST", rz+"/spec/setIamPolicy", obj{"policy": obj{"bindings": []any{obj{"role": "roles/compute.viewer", "members": []any{"user:a@example.com"}}}}})
	if pol := resMust(t, s, "p", "GET", rz+"/spec/getIamPolicy", nil); len(listOf(pol["bindings"])) != 1 {
		t.Errorf("getIamPolicy: %v", pol)
	}
	resWant(t, s, "p", 501, "", "POST", rz+"/spec/performMaintenance", obj{})
}

// TestReservationTemplatesOfIssue3053: a reservation made from an instance
// template, and a template's reservationAffinity reaching its VMs.
func TestReservationTemplatesOfIssue3053(t *testing.T) {
	s, err := New(Options{VMs: fakeVMs{}})
	if err != nil {
		t.Fatal(err)
	}
	const z = "zones/us-central1-a/"
	tpl := func(name string, aff obj) obj {
		p := obj{"machineType": "e2-small", "disks": []any{obj{"boot": true, "initializeParams": obj{"sourceImage": "projects/debian-cloud/global/images/family/debian-12"}}}}
		if aff != nil {
			p["reservationAffinity"] = aff
		}
		return obj{"name": name, "properties": p}
	}
	mustCall(t, s, "POST", "global/instanceTemplates", tpl("t", nil))
	mustCall(t, s, "POST", "regions/europe-west1/instanceTemplates", tpl("eu", nil))
	wantStatus(t, s, 400, "Must be ANY_RESERVATION", "POST", "global/instanceTemplates", tpl("bad", obj{"consumeReservationType": "X"}))
	wantStatus(t, s, 400, "Reservation cannot be created outside the zone/region of source resource.", "POST", z+"reservations",
		obj{"name": "r", "specificReservation": obj{"count": "1", "sourceInstanceTemplate": "regions/europe-west1/instanceTemplates/eu"}})
	mustCall(t, s, "POST", z+"reservations", obj{"name": "fromtpl", "specificReservationRequired": true,
		"specificReservation": obj{"count": "1", "sourceInstanceTemplate": "global/instanceTemplates/t"}})
	r := mustCall(t, s, "GET", z+"reservations/fromtpl", nil)
	tp := mustCall(t, s, "GET", "global/instanceTemplates/t", nil)
	if !strings.HasSuffix(str(objOf(r["specificReservation"]), "sourceInstanceTemplate"), "projects/p/global/instanceTemplates/t") ||
		str(objOf(objOf(r["resourceStatus"])["specificSkuAllocation"]), "sourceInstanceTemplateId") != str(tp, "id") {
		t.Fatalf("reservation: %v", r)
	}
	mustCall(t, s, "POST", "global/instanceTemplates", tpl("ts", specific("fromtpl")))
	if _, err := s.Call("POST", "p", z+"instances", map[string][]string{"sourceInstanceTemplate": {"global/instanceTemplates/ts"}}, obj{"name": "v1"}); err != nil {
		t.Fatal(err)
	}
	o := mustCall(t, s, "GET", z+"instances/v1", nil)
	if str(objOf(objOf(o["resourceStatus"])["reservationConsumptionInfo"]), "consumedReservation") != "projects/p/zones/us-central1-a/reservations/fromtpl" {
		t.Errorf("v1: %v", o["resourceStatus"])
	}
	// A template made from the VM keeps its affinity.
	mustCall(t, s, "POST", "global/instanceTemplates", obj{"name": "fromvm", "sourceInstance": z + "instances/v1"})
	if p := objOf(mustCall(t, s, "GET", "global/instanceTemplates/fromvm", nil)["properties"]); str(objOf(p["reservationAffinity"]), "consumeReservationType") != "SPECIFIC_RESERVATION" {
		t.Errorf("template from the VM: %v", p["reservationAffinity"])
	}
}

// ownerSource is an org policy source with compute.sharedReservationsOwnerProjects
// set on one project, none elsewhere.
type ownerSource struct{ project, value string }

func (o ownerSource) Effective(_ context.Context, resource, constraint string) (orgpolicy.Effective, error) {
	if constraint != SharedReservationsOwnerProjects || resource != "projects/"+o.project {
		return orgpolicy.Effective{}, nil
	}
	return orgpolicy.Effective{Spec: &orgpolicypb.PolicySpec{Rules: []*orgpolicypb.PolicySpec_PolicyRule{{
		Kind: &orgpolicypb.PolicySpec_PolicyRule_Values{Values: &orgpolicypb.PolicySpec_PolicyRule_StringValues{AllowedValues: []string{o.value}}}}}}}, nil
}

// TestSharedReservationsOwnerProjectsOfIssue3053: with org policies in
// force, only a project compute.sharedReservationsOwnerProjects allows may
// own a shared reservation ("This allowlist is empty by default"); a
// local reservation needs none.
func TestSharedReservationsOwnerProjectsOfIssue3053(t *testing.T) {
	orgpolicy.Use(ownerSource{project: "owner", value: "projects/owner"})
	t.Cleanup(func() { orgpolicy.Use(nil) })
	s, err := New(Options{VMs: fakeVMs{}})
	if err != nil {
		t.Fatal(err)
	}
	const rz = "zones/us-central1-a/reservations"
	shared := reservationBody("r", "e2-small", 1, obj{"shareSettings": obj{"shareType": "SPECIFIC_PROJECTS", "projectMap": obj{"c": obj{}}}})
	resWant(t, s, "p", 412, "Constraint constraints/compute.sharedReservationsOwnerProjects violated for project projects/", "POST", rz, shared)
	resMust(t, s, "p", "POST", rz, reservationBody("local", "e2-small", 1, nil))
	resMust(t, s, "owner", "POST", rz, shared)
}
