package compute

import (
	"strings"
	"testing"
	"time"
)

const repairIGM = "zones/us-central1-a/instanceGroupManagers/web"

func repairGroup(t *testing.T, call func(method, path string, body obj) obj, size int, extra obj) map[string]any {
	t.Helper()
	b := obj{"name": "web", "instanceTemplate": "global/instanceTemplates/t", "targetSize": size}
	for k, v := range extra {
		b[k] = v
	}
	call("POST", "zones/us-central1-a/instanceGroupManagers", b)
	waitFor(t, "the group's VMs running", func() bool {
		mis := managedOf(call, repairIGM)
		if len(mis) != size {
			return false
		}
		for _, mi := range mis {
			if str(mi, "instanceStatus") != stRunning || str(mi, "currentAction") != "NONE" {
				return false
			}
		}
		return true
	})
	ids := map[string]any{}
	for _, mi := range managedOf(call, repairIGM) {
		ids[str(mi, "name")] = mi["id"]
	}
	return ids
}

func managedNamed(call func(method, path string, body obj) obj, name string) obj {
	for _, mi := range managedOf(call, repairIGM) {
		if str(mi, "name") == name {
			return mi
		}
	}
	return nil
}

// TestMIGLifecyclePolicyValidation: instanceLifecyclePolicy's defaults,
// its values, patch replacing the fields given, and repairs refused off
// with an autoscaler or with VMs the group stopped, and an autoscaler
// refused for a group whose repairs are off.
func TestMIGLifecyclePolicyValidation(t *testing.T) {
	s, _, _, call := autohealFixture(t)
	z := "zones/us-central1-a/instanceGroupManagers"
	call("POST", z, obj{"name": "g", "instanceTemplate": "global/instanceTemplates/t", "targetSize": 0})
	lc := objOf(call("GET", z+"/g", nil)["instanceLifecyclePolicy"])
	if str(lc, "defaultActionOnFailure") != "REPAIR" || str(lc, "forceUpdateOnRepair") != "NO" || str(lc, "onFailedHealthCheck") != "DEFAULT_ACTION" {
		t.Fatalf("defaults: %v", lc)
	}
	for _, c := range []struct {
		policy obj
		want   string
	}{
		{obj{"defaultActionOnFailure": "DELETE_IT"}, "defaultActionOnFailure"},
		{obj{"forceUpdateOnRepair": "MAYBE"}, "forceUpdateOnRepair"},
		{obj{"onFailedHealthCheck": "RESTART"}, "onFailedHealthCheck"},
	} {
		if err := tryCall(t, s, "POST", z, obj{"name": "bad", "instanceTemplate": "global/instanceTemplates/t", "instanceLifecyclePolicy": c.policy}); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%v: %v", c.policy, err)
		}
		if err := tryCall(t, s, "PATCH", z+"/g", obj{"instanceLifecyclePolicy": c.policy}); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("patch %v: %v", c.policy, err)
		}
	}
	call("POST", z, obj{"name": "h", "instanceTemplate": "global/instanceTemplates/t", "targetSize": 0,
		"instanceLifecyclePolicy": obj{"defaultActionOnFailure": "DO_NOTHING", "forceUpdateOnRepair": "YES"}})
	lc = objOf(call("GET", z+"/h", nil)["instanceLifecyclePolicy"])
	if str(lc, "defaultActionOnFailure") != "DO_NOTHING" || str(lc, "forceUpdateOnRepair") != "YES" || str(lc, "onFailedHealthCheck") != "DEFAULT_ACTION" {
		t.Fatalf("inserted: %v", lc)
	}
	call("PATCH", z+"/h", obj{"instanceLifecyclePolicy": obj{"onFailedHealthCheck": "REPAIR"}})
	lc = objOf(call("GET", z+"/h", nil)["instanceLifecyclePolicy"])
	if str(lc, "defaultActionOnFailure") != "DO_NOTHING" || str(lc, "forceUpdateOnRepair") != "YES" || str(lc, "onFailedHealthCheck") != "REPAIR" {
		t.Fatalf("patched one field: %v", lc)
	}
	// An autoscaler for a group whose repairs are off is refused, and
	// repairs cannot be turned off under one.
	if err := tryCall(t, s, "POST", "zones/us-central1-a/autoscalers", obj{"name": "as-h", "target": z + "/h",
		"autoscalingPolicy": obj{"maxNumReplicas": 2}}); err == nil || !strings.Contains(err.Error(), "repairs") {
		t.Fatalf("autoscaling a group with repairs off: %v", err)
	}
	call("POST", "zones/us-central1-a/autoscalers", obj{"name": "as-g", "target": z + "/g", "autoscalingPolicy": obj{"maxNumReplicas": 2, "minNumReplicas": 0}})
	if err := tryCall(t, s, "PATCH", z+"/g", obj{"instanceLifecyclePolicy": obj{"defaultActionOnFailure": "DO_NOTHING"}}); err == nil || !strings.Contains(err.Error(), "autoscaler") {
		t.Fatalf("repairs off under an autoscaler: %v", err)
	}
	call("DELETE", "zones/us-central1-a/autoscalers/as-g", nil)
	// Nor with a VM the group stopped.
	call("PATCH", z+"/h", obj{"instanceLifecyclePolicy": obj{"defaultActionOnFailure": "REPAIR"}})
	call("PATCH", z+"/h", obj{"targetSize": 1})
	waitFor(t, "h's VM running", func() bool {
		mis := managedOf(call, z+"/h")
		return len(mis) == 1 && str(mis[0], "instanceStatus") == stRunning && str(mis[0], "currentAction") == "NONE"
	})
	vm := str(managedOf(call, z+"/h")[0], "instance")
	call("POST", z+"/h/stopInstances", obj{"instances": []any{vm}})
	if err := tryCall(t, s, "PATCH", z+"/h", obj{"instanceLifecyclePolicy": obj{"defaultActionOnFailure": "DO_NOTHING"}}); err == nil || !strings.Contains(err.Error(), "stopped or suspended") {
		t.Fatalf("repairs off with a stopped VM: %v", err)
	}
}

// TestMIGRepairsFailedVMs: a VM stopped outside its group (instances.stop)
// is repaired, made again by its name from its own template; one deleted
// outside it is made again by its name; one the group stopped is not
// repaired; forceUpdateOnRepair YES repairs from the group's template.
func TestMIGRepairsFailedVMs(t *testing.T) {
	_, _, _, call := autohealFixture(t)
	ids := repairGroup(t, call, 2, nil)
	var names []string
	for n := range ids {
		names = append(names, n)
	}
	a, b := names[0], names[1]
	if a > b {
		a, b = b, a
	}
	// A template set for new VMs only (OPPORTUNISTIC): the repair keeps
	// the VM's own.
	call("POST", "global/instanceTemplates", obj{"name": "t2", "properties": obj{"machineType": "e2-medium",
		"disks":             []any{obj{"boot": true, "autoDelete": true, "initializeParams": obj{"sourceImage": "projects/debian-cloud/global/images/family/debian-12"}}},
		"networkInterfaces": []any{obj{"network": "global/networks/default"}}}})
	call("POST", repairIGM+"/setInstanceTemplate", obj{"instanceTemplate": "global/instanceTemplates/t2"})

	call("POST", "zones/us-central1-a/instances/"+a+"/stop", nil)
	waitFor(t, a+" repaired", func() bool {
		mi := managedNamed(call, a)
		return mi != nil && mi["id"] != nil && mi["id"] != ids[a] && str(mi, "instanceStatus") == stRunning && str(mi, "currentAction") == "NONE"
	})
	if tpl := str(objOf(managedNamed(call, a)["version"]), "instanceTemplate"); !strings.HasSuffix(tpl, "/instanceTemplates/t") {
		t.Fatalf("repaired from %s, not the VM's own template", tpl)
	}
	if managedNamed(call, b)["id"] != ids[b] {
		t.Fatal("the healthy VM was recreated too")
	}

	// Deleted outside the group: made again by its name.
	idA := managedNamed(call, a)["id"]
	call("DELETE", "zones/us-central1-a/instances/"+a, nil)
	waitFor(t, a+" made again after its deletion", func() bool {
		mi := managedNamed(call, a)
		return mi != nil && mi["id"] != nil && mi["id"] != idA && str(mi, "instanceStatus") == stRunning && str(mi, "currentAction") == "NONE"
	})
	if g := call("GET", repairIGM, nil); g["targetSize"] != 2.0 {
		t.Fatalf("targetSize = %v", g["targetSize"])
	}

	// Stopped by the group: not a failure.
	idB := ids[b]
	call("POST", repairIGM+"/stopInstances", obj{"instances": []any{"zones/us-central1-a/instances/" + b}})
	waitFor(t, b+" stopped by its group", func() bool {
		mi := managedNamed(call, b)
		return str(mi, "instanceStatus") == stTerminated && str(mi, "currentAction") == "NONE"
	})
	time.Sleep(time.Second)
	if mi := managedNamed(call, b); mi["id"] != idB || str(mi, "instanceStatus") != stTerminated {
		t.Fatalf("a VM its group stopped was repaired: %v", mi)
	}
	call("POST", repairIGM+"/startInstances", obj{"instances": []any{"zones/us-central1-a/instances/" + b}})
	waitFor(t, b+" started", func() bool { return str(managedNamed(call, b), "instanceStatus") == stRunning })

	// forceUpdateOnRepair YES: the repair applies the group's template.
	call("PATCH", repairIGM, obj{"instanceLifecyclePolicy": obj{"forceUpdateOnRepair": "YES"}})
	call("POST", "zones/us-central1-a/instances/"+b+"/stop", nil)
	waitFor(t, b+" repaired from the group's template", func() bool {
		mi := managedNamed(call, b)
		return mi != nil && mi["id"] != idB && str(mi, "instanceStatus") == stRunning && str(mi, "currentAction") == "NONE" &&
			strings.HasSuffix(str(objOf(mi["version"]), "instanceTemplate"), "/instanceTemplates/t2")
	})
}

// TestMIGRepairsOff: with defaultActionOnFailure DO_NOTHING a stopped VM
// stays stopped and a deleted one is not made again, targetSize kept.
func TestMIGRepairsOff(t *testing.T) {
	_, _, _, call := autohealFixture(t)
	ids := repairGroup(t, call, 2, obj{"instanceLifecyclePolicy": obj{"defaultActionOnFailure": "DO_NOTHING"}})
	var names []string
	for n := range ids {
		names = append(names, n)
	}
	call("POST", "zones/us-central1-a/instances/"+names[0]+"/stop", nil)
	call("DELETE", "zones/us-central1-a/instances/"+names[1], nil)
	// The stop and the delete are operations: wait until both are done (a
	// loaded runner took over a second, macOS rest-5 in run 46411429005),
	// then a second more to see neither VM repaired.
	waitFor(t, "the stop and the delete done", func() bool {
		mis := managedOf(call, repairIGM)
		return len(mis) == 1 && str(mis[0], "instanceStatus") == stTerminated
	})
	time.Sleep(time.Second)
	mis := managedOf(call, repairIGM)
	if len(mis) != 1 || str(mis[0], "name") != names[0] || mis[0]["id"] != ids[names[0]] || str(mis[0], "instanceStatus") != stTerminated {
		t.Fatalf("with repairs off: %v", mis)
	}
	g := call("GET", repairIGM, nil)
	if g["targetSize"] != 2.0 || objOf(g["status"])["isStable"] != false {
		t.Fatalf("group: targetSize %v status %v", g["targetSize"], g["status"])
	}
	// Turned on again, the failed VM is repaired, and the group made up
	// to its target size.
	call("PATCH", repairIGM, obj{"instanceLifecyclePolicy": obj{"defaultActionOnFailure": "REPAIR"}})
	waitFor(t, "the stopped VM repaired and the group stable", func() bool {
		mi := managedNamed(call, names[0])
		return mi != nil && mi["id"] != ids[names[0]] && str(mi, "instanceStatus") == stRunning &&
			len(managedOf(call, repairIGM)) == 2 && objOf(call("GET", repairIGM, nil)["status"])["isStable"] == true
	})
}

// TestMIGOnFailedHealthCheck: onFailedHealthCheck DO_NOTHING keeps probing
// and reporting an unhealthy VM without recreating it; REPAIR autoheals
// with failed-VM repairs off.
func TestMIGOnFailedHealthCheck(t *testing.T) {
	_, lb, _, call := autohealFixture(t)
	lb.setBad("*", true)
	call("POST", "zones/us-central1-a/instanceGroupManagers", obj{"name": "web", "instanceTemplate": "global/instanceTemplates/t", "targetSize": 1,
		"autoHealingPolicies":     []any{obj{"healthCheck": "global/healthChecks/hc", "initialDelaySec": 0}},
		"instanceLifecyclePolicy": obj{"onFailedHealthCheck": "DO_NOTHING"}})
	waitFor(t, "the VM unhealthy", func() bool {
		mis := managedOf(call, repairIGM)
		return len(mis) == 1 && healthOf(mis[0]) == "UNHEALTHY" && str(mis[0], "currentAction") == "NONE"
	})
	id := managedOf(call, repairIGM)[0]["id"]
	time.Sleep(time.Second)
	if mi := managedOf(call, repairIGM)[0]; mi["id"] != id || healthOf(mi) != "UNHEALTHY" {
		t.Fatalf("recreated with onFailedHealthCheck DO_NOTHING: %v", mi)
	}
	call("PATCH", repairIGM, obj{"instanceLifecyclePolicy": obj{"defaultActionOnFailure": "DO_NOTHING", "onFailedHealthCheck": "REPAIR"}})
	waitFor(t, "the unhealthy VM autohealed", func() bool {
		mis := managedOf(call, repairIGM)
		return len(mis) == 1 && mis[0]["id"] != nil && mis[0]["id"] != id
	})
	// DEFAULT_ACTION follows defaultActionOnFailure, DO_NOTHING here.
	call("PATCH", repairIGM, obj{"instanceLifecyclePolicy": obj{"onFailedHealthCheck": "DEFAULT_ACTION"}})
	waitFor(t, "the new VM unhealthy, past verifying", func() bool {
		mis := managedOf(call, repairIGM)
		return len(mis) == 1 && mis[0]["id"] != nil && healthOf(mis[0]) == "UNHEALTHY" && str(mis[0], "currentAction") == "NONE"
	})
	id = managedOf(call, repairIGM)[0]["id"]
	time.Sleep(time.Second)
	if mi := managedOf(call, repairIGM)[0]; mi["id"] != id {
		t.Fatalf("recreated with repairs off by default: %v", mi)
	}
}
