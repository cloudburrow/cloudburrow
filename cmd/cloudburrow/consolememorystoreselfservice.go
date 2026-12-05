package main

import (
	"context"
	"fmt"
	"strings"

	memorystorepb "cloud.google.com/go/memorystore/apiv1/memorystorepb"
	redispb "cloud.google.com/go/redis/apiv1/redispb"
	clusterpb "cloud.google.com/go/redis/cluster/apiv1/clusterpb"
	"google.golang.org/protobuf/types/known/fieldmaskpb"

	"github.com/cloudburrow/cloudburrow/internal/console"
	"github.com/cloudburrow/cloudburrow/internal/service/redisadmin"
)

// Self-service maintenance on the Memorystore for Redis instance and Redis
// Cluster pages (#2447), as Google's self-service-maintenance pages give
// the console's steps (docs.cloud.google.com/memorystore/docs/redis/self-service-maintenance
// and /cluster/self-service-maintenance, read 2026-12-03):
//
//   - the cluster's Maintenance card shows "the current maintenance
//     version ... Next to the Maintenance version field", and next to the
//     Self-service maintenance field "Update available" or "No updates are
//     available", with View and apply, which opens the Self-service
//     maintenance dialog: "From the Choose maintenance version menu, select
//     the version", then Apply;
//   - the instance's "Maintenance section of the Overview tab" shows
//     "Update available" where one is, and View and Apply opens "the
//     Choose Maintenance Version dropdown", then Apply.
//
// Apply is an update of the instance's maintenance_version (v1's proto
// field) or of the cluster's maintenanceVersion (the JSON API's alone, so
// it goes in process through redisadmin.WithClusterMaintenance), the
// version Memorystore moves it to "only ... to a newer version" (#2435).
//
// Simulate maintenance event is gcloud's `redis clusters update
// --simulate-maintenance-event` (docs.cloud.google.com/memorystore/docs/cluster/simulate-maintenance,
// re-read 2026-12-03 (#2452): it gives that command only, and no console
// steps): offered on the cluster page under the UI parity rule, not as a
// claim that Google's console has it.
//
// Settled (re-read 2026-12-03, #2452): the cluster page's Self-service
// maintenance field, its "Update available" and "No updates are available"
// statuses, View and apply, and the Choose maintenance version menu are
// the cluster page's own words. The Redis page's dropdown "lists all
// maintenance versions you can update to".
//
// The instance's maintenance version, Self-service maintenance and View
// and apply are in its Overview tab's Maintenance section, as Google's
// instance steps place them (#2452); the cluster's are on its Maintenance
// tab.
//
// A Memorystore for Valkey instance's (#2458) are in its Overview tab's
// Maintenance section too, standing for the Maintenance card of Google's
// "Instance at a glance" page, whose Self-service maintenance reads
// "Update available" or "No updates are available", with View and apply
// opening Choose maintenance version, then Apply
// (docs.cloud.google.com/memorystore/docs/valkey/self-service-maintenance,
// read 2026-12-03). Apply is an update of maintenance_version.
//
// UNVERIFIED (re-read 2026-12-03, neither page above gives them): the
// instance page's Self-service maintenance label and its "No updates are
// available" (the Redis page names only "Update available" and View and
// Apply, in the Overview tab's Maintenance section); what the dialog lists
// when no update is available, here the running version, which Apply then
// gets Memorystore's refusal for.

// memorystoreSelfServiceID is View and apply's action.
const memorystoreSelfServiceID = "self-service-maintenance"

// memorystoreSimulateID is Simulate maintenance event's action.
const memorystoreSimulateID = "simulate-maintenance-event"

// memorystoreSelfServiceProps are the Maintenance card's maintenance
// version and Self-service maintenance, with View and apply beside it.
func memorystoreSelfServiceProps(current string, available []string) []console.Property {
	if current == "" {
		return nil
	}
	status := "No updates are available"
	if len(available) > 0 {
		status = "Update available"
	}
	return []console.Property{
		{Label: "Maintenance version", Value: current},
		{Label: "Self-service maintenance", Value: status, Action: memorystoreSelfServiceID, ActionText: "View and apply"},
	}
}

// memorystoreSelfServiceAction is the Self-service maintenance dialog, nil
// for a resource with no maintenance version.
func memorystoreSelfServiceAction(what, current string, available []string) *console.Action {
	if current == "" {
		return nil
	}
	options := available
	help := "Current: " + current + ". Applying it updates the " + what + " to that version now; a maintenance version can be updated only to a newer one."
	def := ""
	if len(available) == 0 {
		options = []string{current}
		def = current
		help = "No updates are available: the " + what + " runs the latest maintenance version, " + current + "."
	} else {
		def = available[0]
		for _, v := range available {
			if v > def {
				def = v
			}
		}
	}
	return &console.Action{ID: memorystoreSelfServiceID, Label: "View and apply", Title: "Self-service maintenance", Submit: "Apply", Linked: true,
		Fields: []console.Field{{Name: "maintenanceVersion", Label: "Choose maintenance version", Type: "select", Required: true,
			Options: options, Default: def, Help: help}}}
}

// memorystoreSimulateAction is the cluster's Simulate maintenance event.
func memorystoreSimulateAction() console.Action {
	return console.Action{ID: memorystoreSimulateID, Label: "Simulate maintenance event",
		Confirm: "A maintenance event runs on the cluster now, as gcloud redis clusters update --simulate-maintenance-event starts one: " +
			"every node is replaced, shard by shard, with a planned failover for each primary. Run it on a test cluster or at a time of low traffic."}
}

// instanceSelfServiceAct applies View and apply on a Redis instance.
func (p memorystoreProvider) instanceSelfServiceAct(ctx context.Context, name string, v map[string]string) error {
	mv := strings.TrimSpace(v["maintenanceVersion"])
	if mv == "" {
		return fmt.Errorf("choose a maintenance version")
	}
	op, err := p.api().UpdateInstance(ctx, &redispb.UpdateInstanceRequest{UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"maintenance_version"}},
		Instance: &redispb.Instance{Name: name, MaintenanceVersion: mv}})
	if err != nil {
		return err
	}
	return p.wait(ctx, op.GetName())
}

// clusterSelfServiceAct runs View and apply or Simulate maintenance event
// on a Redis cluster; ok is false for another action.
func clusterSelfServiceAct(ctx context.Context, api *redisadmin.ClusterServer, srv *redisadmin.Server, name, action string, v map[string]string) (ok bool, err error) {
	var mctx context.Context
	var path string
	switch action {
	case memorystoreSelfServiceID:
		mv := strings.TrimSpace(v["maintenanceVersion"])
		if mv == "" {
			return true, fmt.Errorf("choose a maintenance version")
		}
		mctx, path = redisadmin.WithClusterMaintenance(ctx, mv, false), "maintenance_version"
	case memorystoreSimulateID:
		mctx, path = redisadmin.WithClusterMaintenance(ctx, "", true), "simulate_maintenance_event"
	default:
		return false, nil
	}
	op, err := api.UpdateCluster(mctx, &clusterpb.UpdateClusterRequest{UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{path}},
		Cluster: &clusterpb.Cluster{Name: name}})
	if err != nil {
		return true, err
	}
	return true, waitRedisOp(ctx, srv, op.GetName())
}

// valkeySelfServiceAct applies View and apply on a Memorystore for Valkey
// instance (#2458): an update of its maintenance_version, v1's proto field,
// waited for until its nodes run the version.
func valkeySelfServiceAct(ctx context.Context, api *redisadmin.MemorystoreServer, srv *redisadmin.Server, name string, v map[string]string) error {
	mv := strings.TrimSpace(v["maintenanceVersion"])
	if mv == "" {
		return fmt.Errorf("choose a maintenance version")
	}
	op, err := api.UpdateInstance(ctx, &memorystorepb.UpdateInstanceRequest{UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"maintenance_version"}},
		Instance: &memorystorepb.Instance{Name: name, MaintenanceVersion: &mv}})
	if err != nil {
		return err
	}
	return waitRedisOp(ctx, srv, op.GetName())
}
