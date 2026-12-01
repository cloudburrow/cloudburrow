package run

import (
	"context"
	"sort"
	"strings"

	runpb "cloud.google.com/go/run/apiv2/runpb"
)

// Cloud Asset's IAM policy analysis (#2112) enumerates a project's
// resources that keep allow policies, in every location: Cloud Run's
// services and jobs, Cloud Run functions and Artifact Registry
// repositories, named as their APIs name them (and as Cloud Asset
// Inventory's run.googleapis.com/Service and Job,
// cloudfunctions.googleapis.com/Function and
// artifactregistry.googleapis.com/Repository assets are). Worker pools
// keep policies too, but run.googleapis.com/WorkerPool is "Not available
// in the analysis APIs" (supported-asset-types, read 2026-11-21), so they
// are not listed.

// ProjectResourceNames are the project's services and jobs, in every
// location, by name.
func (s *Server) ProjectResourceNames(ctx context.Context, project string) []string {
	var out []string
	if svcs, _, err := s.v1Services(ctx, v1Scope{project: project}); err == nil {
		for _, svc := range svcs {
			out = append(out, svc.GetName())
		}
	}
	prefix := "projects/" + project + "/locations/"
	if cms, err := listObjects[kconfigMap](ctx, s.kn, resConfigMap, labelOwned+"=true,"+labelKind+"="+kindRunJob); err == nil {
		for _, cm := range cms {
			if n := cm.Metadata.Annotations[annRunName]; strings.HasPrefix(n, prefix) && strings.Contains(n, "/jobs/") {
				out = append(out, n)
			}
		}
	}
	sort.Strings(out)
	return out
}

// RepositoryNames are the project's Artifact Registry repositories, in
// every location, by name.
func RepositoryNames(project string) []string {
	repositories.mu.Lock()
	defer repositories.mu.Unlock()
	var out []string
	for name := range repositories.repos {
		if strings.HasPrefix(name, "projects/"+project+"/locations/") {
			out = append(out, name)
		}
	}
	sort.Strings(out)
	return out
}

// AssetObject is one Cloud Run resource for Cloud Asset Inventory
// (#2361): its v2 name (projects/P/locations/L/services/S) and its
// representation.
type AssetObject struct {
	Name string
	Data any
}

// AssetObjects are the project's services and revisions in every
// location, in Cloud Run Admin API v1's (Knative) representation, as
// Cloud Asset Inventory's run.googleapis.com/Service and Revision data
// are, and its jobs in v2's.
func (s *Server) AssetObjects(ctx context.Context, project string) (services, revisions, jobs []AssetObject) {
	sc := v1Scope{project: project}
	if svcs, raw, err := s.v1Services(ctx, sc); err == nil {
		for _, svc := range svcs {
			services = append(services, AssetObject{Name: svc.GetName(), Data: toV1Service(svc, raw[svc.GetName()])})
			items, err := s.kn.Revisions(ctx, raw[svc.GetName()].Metadata.Name)
			if err != nil {
				continue
			}
			for _, kr := range items {
				rev := FromKnativeRevision(kr, svc.GetName())
				revisions = append(revisions, AssetObject{Name: rev.GetName(), Data: toV1Revision(rev, kr)})
			}
		}
	}
	for _, n := range s.ProjectResourceNames(ctx, project) {
		if !strings.Contains(n, "/jobs/") {
			continue
		}
		if j, err := s.Jobs().GetJob(ctx, &runpb.GetJobRequest{Name: n}); err == nil {
			jobs = append(jobs, AssetObject{Name: j.GetName(), Data: j})
		}
	}
	return services, revisions, jobs
}
