package main

// Set auto-repair delay (a CloudBurrow extension) on the Kubernetes
// clusters list (#2499).
//
// Google's console has no such setting: GKE repairs a node NotReady for
// "approximately 10 minutes" (kubernetes-engine/docs/how-to/
// node-auto-repair), as every instance does by default. The API shortens
// it for tests (POST /cloudburrow/v1/autoRepair:setDelay on its port),
// and here, by the UI parity rule, a list action whose label and help say
// it is local only.

import (
	"fmt"
	"strings"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/console"
)

const actGKERepairDelay = "set-gke-repair-delay"

const gkeRepairDelayConfirm = "This is a CloudBurrow test extension, not a Kubernetes Engine API: it changes how long a node of a pool " +
	"with auto-repair must be NotReady before it is repaired, for every cluster of every project. GKE's is about ten minutes, " +
	"and 0s puts it back. It lives in memory: cloudburrow up starts it at GKE's ten minutes."

func gkeRepairDelayAction(api bool) console.Action {
	a := console.Action{ID: actGKERepairDelay, Label: "Set auto-repair delay (CloudBurrow extension)", Confirm: gkeRepairDelayConfirm,
		Fields: []console.Field{{Name: "delay", Label: "Repair after NotReady for", Type: "text", Required: true, Default: "0s",
			Pattern: advancePattern,
			Help: "Days, hours, minutes and seconds, such as 30s; 0s is GKE's ten minutes. A CloudBurrow test extension: " +
				"Google's Kubernetes Engine has no such call (POST /cloudburrow/v1/autoRepair:setDelay)."}}}
	if !api {
		a.Unavailable = gkeNoAPI
	}
	return a
}

// gkeSetRepairDelay is the action's result: the delay now in force.
func (p gkeClustersProvider) gkeSetRepairDelay(values map[string]string) (*console.Listing, error) {
	api := p.gkeAPI()
	if api == nil {
		return nil, fmt.Errorf("%s", gkeNoAPI)
	}
	var d time.Duration
	if raw := strings.TrimSpace(values["delay"]); raw != "0s" && raw != "0" {
		var err error
		if d, err = parseAdvance(raw); err != nil {
			return nil, err
		}
	}
	got, err := api.SetRepairAfter(d)
	if err != nil {
		return nil, err
	}
	return &console.Listing{NameColumn: "Setting", Noun: "settings", Columns: []string{"Repair after"}, Total: 1,
		Items: []console.Resource{{Name: "Auto-repair delay", Fields: map[string]string{"Repair after": formatIdle(got)}}},
		Note:  fmt.Sprintf("A node of a pool with auto-repair is now repaired once it has been NotReady for %s.", formatIdle(got))}, nil
}
