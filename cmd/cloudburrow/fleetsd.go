package main

import (
	"context"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/cluster"
	"github.com/cloudburrow/cloudburrow/internal/config"
	"github.com/cloudburrow/cloudburrow/internal/resource"
	"github.com/cloudburrow/cloudburrow/internal/service/gke"
	"github.com/cloudburrow/cloudburrow/internal/service/gkehub"
	"github.com/cloudburrow/cloudburrow/internal/service/servicedirectory"
)

// fleetSD is Service Directory for GKE (#2357 round 5): while a fleet's
// servicedirectory feature exists, each member cluster gets the
// ServiceDirectoryRegistrationPolicy CustomResourceDefinition, and the
// Services its namespaces' policies select are kept registered in Service
// Directory (servicedirectory.PlanServiceDirectory), at once when the feature
// changes and every five seconds for what a cluster cannot announce (a
// Service, a policy, a pod made or gone). A cluster leaving the fleet, or
// a feature disabled, takes its registrations with it. Each membership's
// outcome is its state in the feature (OK, WARNING naming what was left
// out, ERROR naming why the cluster could not be read).
type fleetSD struct {
	sd   *servicedirectory.Server
	gke  *gkeService
	kube *cluster.GKE
	logw io.Writer
	// crd is the kind clusters given the CustomResourceDefinition.
	crd map[string]bool
}

const fleetSDInterval = 5 * time.Second

func startFleetSD(ctx context.Context, cfg config.Config, sd *servicedirectory.Server, g *gkeService, logw io.Writer) {
	if g == nil || sd == nil {
		return
	}
	f := &fleetSD{sd: sd, gke: g, kube: &cluster.GKE{Dir: gkeDir(cfg)}, logw: logw, crd: map[string]bool{}}
	go f.loop(ctx)
}

func (f *fleetSD) loop(ctx context.Context) {
	t := time.NewTicker(fleetSDInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-f.gke.hubKick:
		}
		f.sync(ctx)
	}
}

// fleetNumber is a project's number.
func fleetNumber(project string) string {
	if _, err := strconv.ParseInt(project, 10, 64); err == nil {
		return project
	}
	return strconv.FormatInt(resource.ProjectNumber(project), 10)
}

// sync brings every member cluster's registrations in step once.
func (f *fleetSD) sync(ctx context.Context) {
	hub, api := f.gke.Hub(), f.gke.API()
	if hub == nil || api == nil {
		return
	}
	enabled := hub.Enabled(gkehub.ServiceDirectory)
	states := map[string]map[string]gkehub.MemberState{}
	for p := range enabled {
		states[p] = map[string]gkehub.MemberState{}
	}
	keep := map[string]bool{}
	for _, m := range api.FleetMembers() {
		num := fleetNumber(m.FleetProject)
		if !enabled[num] {
			continue
		}
		keep[m.Membership] = true
		key := "projects/" + num + "/locations/" + m.Region + "/memberships/" + m.Membership[strings.LastIndex(m.Membership, "/")+1:]
		if !m.Running {
			// Its registrations stay while it is busy.
			continue
		}
		states[num][key] = f.syncMember(ctx, m)
	}
	for _, mem := range f.sd.GKEMemberships() {
		if keep[mem] {
			continue
		}
		if _, err := f.sd.SyncGKE(mem, nil); err != nil {
			fmt.Fprintf(f.logw, "Service Directory for GKE: removing %s's registrations: %v\n", mem, err)
		}
	}
	for p, st := range states {
		hub.SetMemberStates(p, gkehub.ServiceDirectory, st)
	}
}

// syncMember registers m's cluster's services and answers its state.
func (f *fleetSD) syncMember(ctx context.Context, m gke.FleetMember) gkehub.MemberState {
	cctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if !f.crd[m.Kind] {
		if err := f.kube.ApplyManifest(cctx, m.Kind, "servicedirectory-crd.yaml", servicedirectory.PolicyCRD); err != nil {
			return gkehub.MemberState{Code: "ERROR", Description: "Installing the ServiceDirectoryRegistrationPolicy resource: " + err.Error()}
		}
		f.crd[m.Kind] = true
	}
	out, err := f.kube.GetAllJSON(cctx, m.Kind, servicedirectory.PolicyKinds)
	if err != nil {
		if strings.Contains(err.Error(), "servicedirectoryregistrationpolicies") {
			// Not established yet, or removed: install it again.
			f.crd[m.Kind] = false
		}
		return gkehub.MemberState{Code: "ERROR", Description: "Reading the cluster: " + err.Error()}
	}
	regs, problems, err := servicedirectory.PlanServiceDirectory([]byte(out), m)
	if err != nil {
		return gkehub.MemberState{Code: "ERROR", Description: err.Error()}
	}
	more, err := f.sd.SyncGKE(m.Membership, regs)
	if err != nil {
		return gkehub.MemberState{Code: "ERROR", Description: "Registering in Service Directory: " + err.Error()}
	}
	problems = append(problems, more...)
	if len(problems) > 0 {
		return gkehub.MemberState{Code: "WARNING", Description: strings.Join(problems, "; ")}
	}
	return gkehub.MemberState{Code: "OK"}
}
