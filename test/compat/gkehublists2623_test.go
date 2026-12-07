//go:build compat

package compat

import (
	"fmt"
	"strconv"
	"strings"
	"testing"
	"time"

	gkehub "google.golang.org/api/gkehub/v1"

	"github.com/cloudburrow/cloudburrow/internal/resource"
)

// TestFleetLocationsFeaturesAndOperationsLists2623 (#2623): the GKE Hub
// API's lists through Google's official google.golang.org/api/gkehub/v1
// client, on a project of the test's own. projects.locations.list answers
// global and the regions, projects.locations.get one of them and NOT_FOUND
// for a location that is not one; projects.locations.features.list lists
// the servicedirectory feature once it is created (by name, under the
// project's number, as Google names a feature) and pages by pageSize; and
// projects.locations.operations.list lists the create's and the delete's
// operations, done, newest first.
//
// covers: gkehub.projects.locations.list, gkehub.projects.locations.get, gkehub.projects.locations.features.list, gkehub.projects.locations.operations.list
func TestFleetLocationsFeaturesAndOperationsLists2623(t *testing.T) {
	h := New(t)
	if h.Endpoint(EnvGKE) == "" {
		t.Skip("no Kubernetes Engine endpoint")
	}
	hub := fleetClient(t, h)
	ctx := h.Context()
	p := fmt.Sprintf("ct-hub-%d", time.Now().UnixNano()%1e9)
	num := strconv.FormatInt(resource.ProjectNumber(p), 10)

	locs, err := hub.Projects.Locations.List("projects/" + p).Context(ctx).Do()
	if err != nil {
		t.Fatalf("locations.list: %v", err)
	}
	ids := map[string]bool{}
	for _, l := range locs.Locations {
		ids[l.LocationId] = true
		if want := "projects/" + p + "/locations/" + l.LocationId; l.Name != want {
			t.Errorf("location name %q, want %q", l.Name, want)
		}
	}
	if !ids["global"] || !ids["us-central1"] {
		t.Errorf("locations.list = %v, want global and us-central1 among them", ids)
	}
	for _, l := range []string{"global", "us-central1"} {
		got, err := hub.Projects.Locations.Get("projects/" + p + "/locations/" + l).Context(ctx).Do()
		if err != nil || got.LocationId != l || got.Name != "projects/"+p+"/locations/"+l {
			t.Errorf("locations.get %s = %+v, %v", l, got, err)
		}
	}
	if _, err := hub.Projects.Locations.Get("projects/" + p + "/locations/mars-north1").Context(ctx).Do(); googleapiCode(err) != 404 {
		t.Errorf("locations.get of a location that is not one: %v, want 404", err)
	}

	parent := "projects/" + p + "/locations/global"
	feature := parent + "/features/servicedirectory"
	t.Cleanup(func() { _, _ = hub.Projects.Locations.Features.Delete(feature).Force(true).Context(ctx).Do() })
	if fl, err := hub.Projects.Locations.Features.List(parent).Context(ctx).Do(); err != nil || len(fl.Resources) != 0 {
		t.Fatalf("features.list before create = %+v, %v; want none", fl, err)
	}
	cop, err := hub.Projects.Locations.Features.Create(parent, &gkehub.Feature{Labels: map[string]string{"k": "v"}}).
		FeatureId("servicedirectory").Context(ctx).Do()
	if err != nil {
		t.Fatalf("features.create: %v", err)
	}
	fl, err := hub.Projects.Locations.Features.List(parent).Context(ctx).Do()
	if err != nil || len(fl.Resources) != 1 {
		t.Fatalf("features.list = %+v, %v; want the feature", fl, err)
	}
	if f := fl.Resources[0]; f.Name != "projects/"+num+"/locations/global/features/servicedirectory" && f.Name != feature || f.Labels["k"] != "v" {
		t.Errorf("listed feature = %+v", f)
	}
	if fl, err := hub.Projects.Locations.Features.List("projects/" + p + "/locations/-").Context(ctx).Do(); err != nil || len(fl.Resources) != 1 {
		t.Errorf("features.list of locations/- = %+v, %v; want the feature", fl, err)
	}
	if fl, err := hub.Projects.Locations.Features.List(parent).PageSize(1).Context(ctx).Do(); err != nil || len(fl.Resources) != 1 || fl.NextPageToken != "" {
		t.Errorf("features.list pageSize 1 = %+v, %v; want one feature and no next page", fl, err)
	}

	dop, err := hub.Projects.Locations.Features.Delete(feature).Context(ctx).Do()
	if err != nil {
		t.Fatalf("features.delete: %v", err)
	}
	ol, err := hub.Projects.Locations.Operations.List(parent).Context(ctx).Do()
	if err != nil {
		t.Fatalf("operations.list: %v", err)
	}
	if len(ol.Operations) != 2 || ol.Operations[0].Name != dop.Name || ol.Operations[1].Name != cop.Name {
		names := []string{}
		for _, o := range ol.Operations {
			names = append(names, o.Name)
		}
		t.Fatalf("operations.list = %v; want the delete's %s then the create's %s", names, dop.Name, cop.Name)
	}
	for _, o := range ol.Operations {
		if !o.Done || !strings.Contains(string(o.Metadata), "google.cloud.gkehub.v1.OperationMetadata") {
			t.Errorf("listed operation %s: done %v, metadata %s", o.Name, o.Done, o.Metadata)
		}
	}
	if ol, err := hub.Projects.Locations.Operations.List(parent).PageSize(1).Context(ctx).Do(); err != nil || len(ol.Operations) != 1 || ol.NextPageToken == "" {
		t.Errorf("operations.list pageSize 1 = %+v, %v; want one and a next page", ol, err)
	} else if next, err := hub.Projects.Locations.Operations.List(parent).PageSize(1).PageToken(ol.NextPageToken).Context(ctx).Do(); err != nil ||
		len(next.Operations) != 1 || next.Operations[0].Name != cop.Name {
		t.Errorf("operations.list's second page = %+v, %v; want the create's", next, err)
	}
	if fl, err := hub.Projects.Locations.Features.List(parent).Context(ctx).Do(); err != nil || len(fl.Resources) != 0 {
		t.Errorf("features.list after delete = %+v, %v; want none", fl, err)
	}
}
