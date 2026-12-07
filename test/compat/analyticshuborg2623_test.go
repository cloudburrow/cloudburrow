//go:build compat

package compat

import (
	"context"
	"strings"
	"testing"

	"cloud.google.com/go/bigquery/analyticshub/apiv1/analyticshubpb"
	rmpb "cloud.google.com/go/resourcemanager/apiv3/resourcemanagerpb"
	"google.golang.org/api/iterator"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// TestAnalyticsHubListOrgDataExchanges2623 (#2623): ListOrgDataExchanges
// through Google's official cloud.google.com/go/bigquery/analyticshub/apiv1
// client, over gRPC and REST. Two projects of the instance's organization,
// made with the official Resource Manager client, one directly in the
// organization and one in a folder of it, each get a data exchange in us;
// ListOrgDataExchanges of organizations/{organization}/locations/us lists
// both ("Lists all data exchanges from projects in a given organization and
// location", the method's reference), page by page with page_size 1, and
// of locations/eu neither; a name that is not
// organizations/{organization}/locations/{location} is INVALID_ARGUMENT.
//
// covers: google.cloud.bigquery.analyticshub.v1.AnalyticsHubService/ListOrgDataExchanges
func TestAnalyticsHubListOrgDataExchanges2623(t *testing.T) {
	h := New(t)
	g, r := analyticsHubClients(t, h)
	ctx := h.Context()
	fc, _, pc := foldersClientsAt(t, h, rmOptionsAt(shardEndpoint(h, "CLOUDBURROW_TEST_BIGQUERY_RESOURCEMANAGER", EnvResourceManager)))

	fop, err := fc.CreateFolder(ctx, &rmpb.CreateFolderRequest{Folder: &rmpb.Folder{Parent: localOrg, DisplayName: folderLabel(h, "aho-")}})
	if err != nil {
		t.Fatalf("CreateFolder: %v", err)
	}
	folder, err := fop.Wait(ctx)
	if err != nil {
		t.Fatalf("CreateFolder: %v", err)
	}
	t.Cleanup(func() {
		_, _ = fc.DeleteFolder(context.Background(), &rmpb.DeleteFolderRequest{Name: folder.GetName()})
	})
	project := func(prefix, parent string) string {
		t.Helper()
		id := v1ID(h, prefix)
		op, err := pc.CreateProject(ctx, &rmpb.CreateProjectRequest{Project: &rmpb.Project{ProjectId: id, Parent: parent}})
		if err == nil {
			_, err = op.Wait(ctx)
		}
		if err != nil {
			t.Fatalf("CreateProject %s in %s: %v", id, parent, err)
		}
		t.Cleanup(func() {
			_, _ = pc.DeleteProject(context.Background(), &rmpb.DeleteProjectRequest{Name: "projects/" + id})
		})
		return id
	}
	inOrg, inFolder := project("aho-o-", localOrg), project("aho-f-", folder.GetName())

	var want []string
	for _, p := range []string{inOrg, inFolder} {
		ex, err := g.CreateDataExchange(ctx, &analyticshubpb.CreateDataExchangeRequest{Parent: "projects/" + p + "/locations/us",
			DataExchangeId: "org_" + strings.ReplaceAll(p, "-", "_"), DataExchange: &analyticshubpb.DataExchange{DisplayName: "org " + p}})
		if err != nil {
			t.Fatalf("CreateDataExchange in %s: %v", p, err)
		}
		t.Cleanup(func() {
			_ = g.DeleteDataExchange(context.Background(), &analyticshubpb.DeleteDataExchangeRequest{Name: ex.GetName()})
		})
		want = append(want, ex.GetName())
	}

	list := func(transport, location string, size int32) map[string]string {
		t.Helper()
		c := g
		if transport == "REST" {
			c = r
		}
		got := map[string]string{}
		it := c.ListOrgDataExchanges(ctx, &analyticshubpb.ListOrgDataExchangesRequest{Organization: localOrg + "/locations/" + location, PageSize: size})
		for {
			ex, err := it.Next()
			if err == iterator.Done {
				return got
			}
			if err != nil {
				t.Fatalf("%s ListOrgDataExchanges of %s: %v", transport, location, err)
			}
			got[ex.GetName()] = ex.GetDisplayName()
		}
	}
	for _, tr := range []string{"gRPC", "REST"} {
		us := list(tr, "us", 0)
		paged := list(tr, "us", 1)
		for _, name := range want {
			if us[name] == "" || paged[name] == "" {
				t.Errorf("%s ListOrgDataExchanges of us lacks %s (all: %v; page by page: %v)", tr, name, us, paged)
			}
		}
		if len(paged) != len(us) {
			t.Errorf("%s ListOrgDataExchanges page by page has %d exchanges, at once %d", tr, len(paged), len(us))
		}
		eu := list(tr, "eu", 0)
		for _, name := range want {
			if _, ok := eu[name]; ok {
				t.Errorf("%s ListOrgDataExchanges of eu lists %s, an exchange in us", tr, name)
			}
		}
	}
	it := g.ListOrgDataExchanges(ctx, &analyticshubpb.ListOrgDataExchangesRequest{Organization: localOrg})
	if _, err := it.Next(); status.Code(err) != codes.InvalidArgument {
		t.Errorf("ListOrgDataExchanges of %s with no location: %v, want INVALID_ARGUMENT", localOrg, err)
	}
}
