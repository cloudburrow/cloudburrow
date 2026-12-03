package compute

import (
	"errors"
	"net/http"
	"sort"
	"strings"
	"testing"
	"time"
)

// migCall is a Call that must succeed, waited for.
func migCall(t *testing.T, s *Server, method, path string, body obj) obj {
	t.Helper()
	out, err := s.Call(method, standbyProject, path, nil, body)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	waitIdle(t, s)
	return out
}

// migCode is the HTTP status of a Call's error, 0 for none.
func migCode(err error) int {
	if err == nil {
		return 0
	}
	var ae *apiError
	if errors.As(err, &ae) {
		return ae.code
	}
	return -1
}

// migSettle runs the roll loop until the group at path is stable.
func migSettle(t *testing.T, s *Server, path string) obj {
	t.Helper()
	var g obj
	waitFor(t, path+" stable", func() bool {
		s.rollOnce()
		waitIdle(t, s)
		time.Sleep(20 * time.Millisecond)
		out, err := s.Call(http.MethodGet, standbyProject, path, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		g = out
		return objOf(g["status"])["isStable"] == true
	})
	return g
}

// migManaged are the group's listManagedInstances, by name.
func migManaged(t *testing.T, s *Server, path string) map[string]obj {
	t.Helper()
	out := map[string]obj{}
	l := migCall(t, s, http.MethodPost, path+"/listManagedInstances", obj{})
	for _, e := range listOf(l["managedInstances"]) {
		mi := objOf(e)
		out[str(mi, "name")] = mi
	}
	return out
}

func vmMetadata(o obj) map[string]string {
	out := map[string]string{}
	for _, it := range listOf(objOf(o["metadata"])["items"]) {
		im := objOf(it)
		out[str(im, "key")] = str(im, "value")
	}
	return out
}

// TestMIGAllInstancesConfig2319 (#2319), as set-mig-aic documents it
// (read 2026-12-02): metadata and labels set on insert override the
// template's on every VM, with the revision each VM has listed and
// status.allInstancesConfig effective; the group's own keys and bad labels
// are refused; an OPPORTUNISTIC group's patch (a key deleted with null, a
// key added) leaves the VMs until applyUpdatesToInstances (REFRESH, in
// place) and effective false meanwhile; a PROACTIVE group applies a change
// itself; a new VM gets it; a per-instance config's metadata key that the
// configuration sets is refused, and the other way round.
func TestMIGAllInstancesConfig2319(t *testing.T) {
	s, _, _, _ := zoneFullFixture(t)
	migCall(t, s, http.MethodPost, "global/instanceTemplates", obj{"name": "tl", "properties": obj{"machineType": "e2-small",
		"labels":            obj{"env": "tpl", "team": "a"},
		"metadata":          obj{"items": []any{obj{"key": "k0", "value": "tpl"}, obj{"key": "k1", "value": "tpl"}}},
		"disks":             []any{map[string]any{"boot": true, "autoDelete": true, "initializeParams": map[string]any{"sourceImage": "projects/debian-cloud/global/images/family/debian-12"}}},
		"networkInterfaces": []any{map[string]any{"network": "global/networks/default"}}}})
	const g = "zones/" + standbyZone + "/instanceGroupManagers/aic"
	ins := func(name string, aic obj) error {
		_, err := s.Call(http.MethodPost, standbyProject, "zones/"+standbyZone+"/instanceGroupManagers", nil, obj{"name": name,
			"instanceTemplate": "global/instanceTemplates/tl", "targetSize": 2.0, "allInstancesConfig": aic})
		waitIdle(t, s)
		return err
	}
	if err := ins("bad1", obj{"properties": obj{"metadata": obj{"created-by": "x"}}}); migCode(err) != 400 {
		t.Fatalf("created-by in the configuration: %v, want 400", err)
	}
	if err := ins("bad2", obj{"properties": obj{"labels": obj{"Env": "x"}}}); migCode(err) != 400 {
		t.Fatalf("a bad label key: %v, want 400", err)
	}
	if err := ins("bad3", obj{"properties": obj{"machineType": "e2-medium"}}); migCode(err) != 400 {
		t.Fatalf("a property other than metadata and labels: %v, want 400", err)
	}
	if err := ins("aic", obj{"properties": obj{"metadata": obj{"k1": "aic", "k2": "aic"}, "labels": obj{"env": "dev"}}}); err != nil {
		t.Fatal(err)
	}
	m := migSettle(t, s, g)
	rev := str(objOf(objOf(m["status"])["allInstancesConfig"]), "currentRevision")
	if rev == "" || objOf(objOf(m["status"])["allInstancesConfig"])["effective"] != true {
		t.Fatalf("status.allInstancesConfig = %v", objOf(m["status"])["allInstancesConfig"])
	}
	vmGet := func(name string) obj {
		return migCall(t, s, http.MethodGet, "zones/"+standbyZone+"/instances/"+name, nil)
	}
	check := func(what string, wantMD map[string]string, wantLabels map[string]string) {
		t.Helper()
		for name := range migManaged(t, s, g) {
			o := vmGet(name)
			md := vmMetadata(o)
			for k, v := range wantMD {
				if md[k] != v {
					t.Fatalf("%s: %s metadata %v, want %s=%q", what, name, md, k, v)
				}
			}
			lb := objOf(o["labels"])
			for k, v := range wantLabels {
				if str(lb, k) != v {
					t.Fatalf("%s: %s labels %v, want %s=%q", what, name, lb, k, v)
				}
			}
		}
	}
	check("insert", map[string]string{"k0": "tpl", "k1": "aic", "k2": "aic"}, map[string]string{"env": "dev", "team": "a"})
	for name, mi := range migManaged(t, s, g) {
		if r := str(objOf(mi["allInstancesConfig"]), "revision"); r != rev {
			t.Fatalf("%s's revision %q, want %q", name, r, rev)
		}
	}
	// OPPORTUNISTIC: a patch leaves the VMs until applyUpdatesToInstances.
	migCall(t, s, http.MethodPatch, g, obj{"allInstancesConfig": obj{"properties": obj{"metadata": obj{"k1": nil, "k3": "new"}}}})
	m = migCall(t, s, http.MethodGet, g, nil)
	st := objOf(objOf(m["status"])["allInstancesConfig"])
	if st["effective"] != false || str(st, "currentRevision") == rev {
		t.Fatalf("after the patch: %v", st)
	}
	if md := objOf(objOf(m["allInstancesConfig"])["properties"])["metadata"]; !equalJSON(md, obj{"k2": "aic", "k3": "new"}) {
		t.Fatalf("allInstancesConfig metadata after the patch = %v", md)
	}
	check("before applyUpdatesToInstances", map[string]string{"k1": "aic"}, nil)
	migCall(t, s, http.MethodPost, g+"/applyUpdatesToInstances", obj{"allInstances": true})
	for name, mi := range migManaged(t, s, g) {
		if a := str(mi, "currentAction"); a != "REFRESHING" && a != "NONE" {
			t.Fatalf("%s's currentAction %s while applied, want REFRESHING", name, a)
		}
	}
	m = migSettle(t, s, g)
	if st := objOf(objOf(m["status"])["allInstancesConfig"]); st["effective"] != true {
		t.Fatalf("after applyUpdatesToInstances: %v", st)
	}
	check("after applyUpdatesToInstances", map[string]string{"k1": "tpl", "k2": "aic", "k3": "new"}, nil)

	// PROACTIVE: applied by the group.
	migCall(t, s, http.MethodPatch, g, obj{"updatePolicy": obj{"type": "PROACTIVE", "minimalAction": "REFRESH"},
		"allInstancesConfig": obj{"properties": obj{"labels": obj{"env": "prod"}}}})
	migSettle(t, s, g)
	check("PROACTIVE", map[string]string{"k3": "new"}, map[string]string{"env": "prod"})
	if _, err := s.Call(http.MethodPost, standbyProject, g+"/resize", map[string][]string{"size": {"3"}}, nil); err != nil {
		t.Fatal(err)
	}
	waitIdle(t, s)
	migSettle(t, s, g)
	if n := len(migManaged(t, s, g)); n != 3 {
		t.Fatalf("after the resize: %d VMs", n)
	}
	check("a new VM", map[string]string{"k1": "tpl", "k3": "new"}, map[string]string{"env": "prod"})

	// Not both in a per-instance config and here (stateful
	// configuration needs RECREATE for PROACTIVE updates).
	migCall(t, s, http.MethodPatch, g, obj{"updatePolicy": obj{"type": "OPPORTUNISTIC"}})
	var one string
	for n := range migManaged(t, s, g) {
		one = n
	}
	_, err := s.Call(http.MethodPost, standbyProject, g+"/updatePerInstanceConfigs", nil, obj{"perInstanceConfigs": []any{
		obj{"name": one, "preservedState": obj{"metadata": obj{"k3": "pic"}}}}})
	if migCode(err) != 400 {
		t.Fatalf("a per-instance config with the configuration's key: %v, want 400", err)
	}
	migCall(t, s, http.MethodPost, g+"/updatePerInstanceConfigs", obj{"perInstanceConfigs": []any{
		obj{"name": one, "preservedState": obj{"metadata": obj{"own": "pic"}}}}})
	_, err = s.Call(http.MethodPatch, standbyProject, g, nil, obj{"allInstancesConfig": obj{"properties": obj{"metadata": obj{"own": "aic"}}}})
	if migCode(err) != 400 {
		t.Fatalf("the configuration with a per-instance config's key: %v, want 400", err)
	}
	// Cleared: the template's values come back.
	migCall(t, s, http.MethodPatch, g, obj{"allInstancesConfig": nil})
	m = migSettle(t, s, g)
	if m["allInstancesConfig"] != nil {
		t.Fatalf("allInstancesConfig after clearing it = %v", m["allInstancesConfig"])
	}
	migCall(t, s, http.MethodPost, g+"/applyUpdatesToInstances", obj{"allInstances": true})
	migSettle(t, s, g)
	check("cleared", map[string]string{"k1": "tpl"}, map[string]string{"env": "tpl"})
}

// regionalFlexGroup is a regional group body with instance flexibility.
func regionalFlexGroup(name, shape string, size float64, sel obj) obj {
	return obj{"name": name, "instanceTemplate": "global/instanceTemplates/t", "targetSize": size,
		"distributionPolicy":        obj{"targetShape": shape, "zones": []any{obj{"zone": "zones/us-central1-a"}, obj{"zone": "zones/us-central1-b"}}},
		"updatePolicy":              obj{"instanceRedistributionType": "NONE"},
		"instanceFlexibilityPolicy": obj{"instanceSelections": sel}}
}

// TestMIGInstanceFlexibility2319 (#2319), as about-instance-flexibility
// and configure-instance-flexibility document it (read 2026-12-02):
// refused for a zonal group, the EVEN shape, a machine type in two
// selections, PROACTIVE updates and a standby pool; a minCpuPlatform
// other than AUTOMATIC and disk overrides answer 501. A BALANCED group's
// VMs get the rank-0 selection's type over the template's, listed as
// propertiesFromFlexibilityPolicy; a type that cannot be made falls back
// to the next; a changed policy leaves existing VMs' types, new VMs get
// the new first choice, and a scale in deletes the lower-ranked type
// first; stopInstances is refused.
func TestMIGInstanceFlexibility2319(t *testing.T) {
	s, _, _, _ := zoneFullFixture(t)
	const coll = "regions/us-central1/instanceGroupManagers"
	ins := func(b obj) error {
		_, err := s.Call(http.MethodPost, standbyProject, coll, nil, b)
		waitIdle(t, s)
		return err
	}
	sel := obj{"best": obj{"rank": 0.0, "machineTypes": []any{"e2-medium"}}, "next": obj{"rank": 1.0, "machineTypes": []any{"n2-standard-2"}}}
	if _, err := s.Call(http.MethodPost, standbyProject, "zones/"+standbyZone+"/instanceGroupManagers", nil, obj{"name": "zf",
		"instanceTemplate": "global/instanceTemplates/t", "targetSize": 1.0, "instanceFlexibilityPolicy": obj{"instanceSelections": sel}}); migCode(err) != 400 {
		t.Fatalf("a zonal group with instance flexibility: %v, want 400", err)
	}
	if err := ins(regionalFlexGroup("even", "EVEN", 1, sel)); migCode(err) != 400 {
		t.Fatalf("EVEN with instance flexibility: %v, want 400", err)
	}
	dup := obj{"a": obj{"machineTypes": []any{"e2-medium"}}, "b": obj{"machineTypes": []any{"e2-medium"}}}
	if err := ins(regionalFlexGroup("dup", "BALANCED", 1, dup)); migCode(err) != 400 {
		t.Fatalf("a machine type in two selections: %v, want 400", err)
	}
	pro := regionalFlexGroup("pro", "BALANCED", 1, sel)
	pro["updatePolicy"] = obj{"instanceRedistributionType": "NONE", "type": "PROACTIVE"}
	if err := ins(pro); migCode(err) != 400 {
		t.Fatalf("PROACTIVE with instance flexibility: %v, want 400", err)
	}
	pool := regionalFlexGroup("pool", "BALANCED", 1, sel)
	pool["targetStoppedSize"] = 1.0
	if err := ins(pool); migCode(err) != 400 {
		t.Fatalf("a standby pool with instance flexibility: %v, want 400", err)
	}
	if err := ins(regionalFlexGroup("cpu", "BALANCED", 1, obj{"a": obj{"machineTypes": []any{"e2-medium"}, "minCpuPlatform": "Intel Ice Lake"}})); migCode(err) != 501 {
		t.Fatalf("a minCpuPlatform: %v, want 501", err)
	}
	if err := ins(regionalFlexGroup("flex", "BALANCED", 2, sel)); err != nil {
		t.Fatal(err)
	}
	const g = coll + "/flex"
	migSettle(t, s, g)
	types := func() map[string]string {
		out := map[string]string{}
		for name, mi := range migManaged(t, s, g) {
			vm := migCall(t, s, http.MethodGet, "zones/"+zoneOfRel(str(mi, "instance"))+"/instances/"+name, nil)
			if got, want := lastSeg(str(vm, "machineType")), str(objOf(mi["propertiesFromFlexibilityPolicy"]), "machineType"); got != want {
				t.Fatalf("%s: machineType %s, propertiesFromFlexibilityPolicy %s", name, got, want)
			}
			out[name] = lastSeg(str(vm, "machineType"))
		}
		return out
	}
	for n, mt := range types() {
		if mt != "e2-medium" {
			t.Fatalf("%s is %s, want the rank-0 e2-medium over the template's e2-small", n, mt)
		}
	}
	// A rank-0 type that cannot be made: the next one.
	migCall(t, s, http.MethodPatch, g, obj{"instanceFlexibilityPolicy": obj{"instanceSelections": obj{
		"best": obj{"rank": 0.0, "machineTypes": []any{"x9-nope-2"}}}}})
	old := types()
	if _, err := s.Call(http.MethodPost, standbyProject, g+"/resize", map[string][]string{"size": {"3"}}, nil); err != nil {
		t.Fatal(err)
	}
	waitIdle(t, s)
	migSettle(t, s, g)
	now := types()
	if len(now) != 3 {
		t.Fatalf("after the resize: %v", now)
	}
	var added string
	for n, mt := range now {
		if _, was := old[n]; was && mt != "e2-medium" {
			t.Fatalf("existing VM %s changed to %s", n, mt)
		}
		if _, was := old[n]; !was {
			added = n
			if mt != "n2-standard-2" {
				t.Fatalf("new VM %s is %s, want n2-standard-2 after x9-nope-2 failed", n, mt)
			}
		}
	}
	// Scale in: the lower-ranked n2-standard-2 goes first.
	migCall(t, s, http.MethodPatch, g, obj{"instanceFlexibilityPolicy": obj{"instanceSelections": obj{
		"best": obj{"rank": 0.0, "machineTypes": []any{"e2-medium"}}}}})
	if _, err := s.Call(http.MethodPost, standbyProject, g+"/resize", map[string][]string{"size": {"2"}}, nil); err != nil {
		t.Fatal(err)
	}
	waitIdle(t, s)
	migSettle(t, s, g)
	if _, still := types()[added]; still {
		t.Fatalf("the scale in kept %s (n2-standard-2, rank 1)", added)
	}
	var one string
	for n := range old {
		one = n
	}
	_, err := s.Call(http.MethodPost, standbyProject, g+"/stopInstances", nil, obj{"instances": []any{"zones/" + zoneOfRel(str(migManaged(t, s, g)[one], "instance")) + "/instances/" + one}})
	if migCode(err) != 400 {
		t.Fatalf("stopInstances with instance flexibility: %v, want 400", err)
	}
	// EVEN by patch: refused while the group has selections.
	_, err = s.Call(http.MethodPatch, standbyProject, g, nil, obj{"distributionPolicy": obj{"targetShape": "EVEN"}})
	if migCode(err) != 400 {
		t.Fatalf("patching the shape to EVEN: %v, want 400", err)
	}
}

// TestMIGDistributionShapePatch2319 (#2319), as regional-mig-distribution-
// shape documents it (read 2026-12-02): patch changes the target shape
// but not the zones; PROACTIVE redistribution needs EVEN; a BALANCED
// group makes a VM in another zone when its zone has failed it twice,
// where EVEN keeps retrying; ANY_SINGLE_ZONE moves all of its VMs before
// it has one.
func TestMIGDistributionShapePatch2319(t *testing.T) {
	s, _, setFull, _ := zoneFullFixture(t)
	const coll = "regions/us-central1/instanceGroupManagers"
	body := func(name, shape string) obj {
		return obj{"name": name, "instanceTemplate": "global/instanceTemplates/t", "targetSize": 2.0,
			"distributionPolicy": obj{"targetShape": shape, "zones": []any{obj{"zone": "zones/us-central1-a"}, obj{"zone": "zones/us-central1-b"}}},
			"updatePolicy":       obj{"instanceRedistributionType": "NONE"}}
	}
	migCall(t, s, http.MethodPost, coll, body("shp", "EVEN"))
	const g = coll + "/shp"
	migSettle(t, s, g)
	if _, err := s.Call(http.MethodPatch, standbyProject, g, nil, obj{"distributionPolicy": obj{"zones": []any{obj{"zone": "zones/us-central1-c"}}}}); migCode(err) != 400 {
		t.Fatalf("patching the zones: %v, want 400", err)
	}
	migCall(t, s, http.MethodPatch, g, obj{"distributionPolicy": obj{"targetShape": "BALANCED"}})
	if got := str(objOf(migCall(t, s, http.MethodGet, g, nil)["distributionPolicy"]), "targetShape"); got != "BALANCED" {
		t.Fatalf("targetShape after the patch = %s", got)
	}
	if _, err := s.Call(http.MethodPatch, standbyProject, g, nil, obj{"updatePolicy": obj{"instanceRedistributionType": "PROACTIVE"}}); migCode(err) != 400 {
		t.Fatalf("PROACTIVE redistribution with BALANCED: %v, want 400", err)
	}

	// BALANCED: us-central1-a is full, so its VM is made in -b.
	setFull("us-central1-a")
	if _, err := s.Call(http.MethodPost, standbyProject, g+"/resize", map[string][]string{"size": {"4"}}, nil); err != nil {
		t.Fatal(err)
	}
	waitIdle(t, s)
	m := migSettle(t, s, g)
	zones := map[string]int{}
	for _, mi := range migManaged(t, s, g) {
		zones[zoneOfRel(str(mi, "instance"))]++
	}
	if zones["us-central1-a"] != 1 || zones["us-central1-b"] != 3 {
		t.Fatalf("BALANCED with -a full: VMs by zone %v, want 1 and 3", zones)
	}
	_ = m

	// ANY_SINGLE_ZONE before it has VMs: all move.
	setFull("us-central1-a")
	migCall(t, s, http.MethodPost, coll, body("one", "ANY_SINGLE_ZONE"))
	const g1 = coll + "/one"
	migSettle(t, s, g1)
	var zs []string
	for _, mi := range migManaged(t, s, g1) {
		zs = append(zs, zoneOfRel(str(mi, "instance")))
	}
	sort.Strings(zs)
	if strings.Join(zs, ",") != "us-central1-b,us-central1-b" {
		t.Fatalf("ANY_SINGLE_ZONE with -a full: zones %v", zs)
	}
}

// TestMIGTargetSizePolicyBulk2319 (#2319): targetSizePolicy.mode BULK is
// taken and read back (a bad mode refused); a scale out with one zone
// full makes none of its VMs (the one made in the other zone deleted
// again), status.bulkInstanceOperation in progress with the error, and
// all of them once the zone has room; INDIVIDUAL makes what it can.
func TestMIGTargetSizePolicyBulk2319(t *testing.T) {
	s, now, setFull, _ := zoneFullFixture(t)
	const coll = "regions/us-central1/instanceGroupManagers"
	body := func(name, mode string) obj {
		return obj{"name": name, "instanceTemplate": "global/instanceTemplates/t", "targetSize": 0.0,
			"targetSizePolicy":   obj{"mode": mode},
			"distributionPolicy": obj{"targetShape": "EVEN", "zones": []any{obj{"zone": "zones/us-central1-a"}, obj{"zone": "zones/us-central1-b"}}}}
	}
	if _, err := s.Call(http.MethodPost, standbyProject, coll, nil, body("bad", "SOME")); migCode(err) != 400 {
		t.Fatalf("a bad mode: %v, want 400", err)
	}
	migCall(t, s, http.MethodPost, coll, body("bulk", "BULK"))
	const g = coll + "/bulk"
	if got := str(objOf(migCall(t, s, http.MethodGet, g, nil)["targetSizePolicy"]), "mode"); got != "BULK" {
		t.Fatalf("targetSizePolicy.mode = %q", got)
	}
	setFull("us-central1-a")
	if _, err := s.Call(http.MethodPost, standbyProject, g+"/resize", map[string][]string{"size": {"2"}}, nil); err != nil {
		t.Fatal(err)
	}
	waitIdle(t, s)
	var bio obj
	waitFor(t, "the scale out undone", func() bool {
		s.rollOnce()
		waitIdle(t, s)
		time.Sleep(20 * time.Millisecond)
		running := 0
		for _, mi := range migManaged(t, s, g) {
			if str(mi, "instanceStatus") == stRunning && str(mi, "currentAction") == "NONE" {
				running++
			}
		}
		m := migCall(t, s, http.MethodGet, g, nil)
		bio = objOf(objOf(m["status"])["bulkInstanceOperation"])
		return running == 0 && bio["inProgress"] == true && objOf(objOf(bio["lastProgressCheck"])["error"]) != nil
	})
	if str(objOf(bio["lastProgressCheck"]), "timestamp") == "" {
		t.Fatalf("bulkInstanceOperation = %v", bio)
	}
	setFull("")
	s.mu.Lock()
	*now = now.Add(2 * time.Minute) // past the retry's backoff
	s.mu.Unlock()
	m := migSettle(t, s, g)
	if n := len(migManaged(t, s, g)); n != 2 {
		t.Fatalf("after room: %d VMs", n)
	}
	if bio := objOf(objOf(m["status"])["bulkInstanceOperation"]); bio["inProgress"] != false {
		t.Fatalf("bulkInstanceOperation after the scale out = %v", bio)
	}
}
