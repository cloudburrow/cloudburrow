//go:build compat

package compat

import (
	"testing"

	"cloud.google.com/go/bigquery/datatransfer/apiv1/datatransferpb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// TestBigQueryDataTransferUnenroll2623 (#2623): UnenrollDataSources
// through Google's official cloud.google.com/go/bigquery/datatransfer/apiv1
// client, over gRPC and REST. Enrolled in scheduled_query and
// cross_region_copy, the project unenrolls one over gRPC and the other over
// REST, each by projects/{project}/locations/{location}; unenrolling again
// succeeds, as it changes nothing; no data source at all is
// INVALID_ARGUMENT ("It is required to provide at least one data source
// id", the method's reference); a data source that does not exist is
// INVALID_ARGUMENT ("Data source with id ... not found.", the text
// EnrollDataSources answers) and a malformed name is INVALID_ARGUMENT over
// gRPC (over REST it matches no binding of the method). The
// served data sources are still listed afterwards: they read no third-party
// system, so nothing is enrolled to use them.
//
// covers: google.cloud.bigquery.datatransfer.v1.DataTransferService/UnenrollDataSources
func TestBigQueryDataTransferUnenroll2623(t *testing.T) {
	h := New(t)
	g, r := dataTransferClients(t, h)
	ctx := h.Context()
	project := h.Project()
	parent := "projects/" + project + "/locations/us"
	both := []string{"scheduled_query", "cross_region_copy"}
	if err := g.EnrollDataSources(ctx, &datatransferpb.EnrollDataSourcesRequest{Name: parent, DataSourceIds: both}); err != nil {
		t.Fatalf("EnrollDataSources: %v", err)
	}
	if err := g.UnenrollDataSources(ctx, &datatransferpb.UnenrollDataSourcesRequest{Name: parent, DataSourceIds: both[:1]}); err != nil {
		t.Fatalf("gRPC UnenrollDataSources: %v", err)
	}
	if err := r.UnenrollDataSources(ctx, &datatransferpb.UnenrollDataSourcesRequest{Name: parent, DataSourceIds: both[1:]}); err != nil {
		t.Fatalf("REST UnenrollDataSources: %v", err)
	}
	if err := g.UnenrollDataSources(ctx, &datatransferpb.UnenrollDataSourcesRequest{Name: parent, DataSourceIds: both}); err != nil {
		t.Errorf("UnenrollDataSources of sources not enrolled: %v", err)
	}
	if err := r.UnenrollDataSources(ctx, &datatransferpb.UnenrollDataSourcesRequest{Name: parent}); status.Code(err) != codes.InvalidArgument {
		t.Errorf("UnenrollDataSources of no data source: %v, want INVALID_ARGUMENT", err)
	}
	err := g.UnenrollDataSources(ctx, &datatransferpb.UnenrollDataSourcesRequest{Name: parent, DataSourceIds: []string{"no_such_source"}})
	if status.Code(err) != codes.InvalidArgument || status.Convert(err).Message() != "Data source with id no_such_source not found." {
		t.Errorf("UnenrollDataSources of an unknown source: %v, want INVALID_ARGUMENT", err)
	}
	if err := g.UnenrollDataSources(ctx, &datatransferpb.UnenrollDataSourcesRequest{Name: "projects/" + project + "/regions/us", DataSourceIds: both}); status.Code(err) != codes.InvalidArgument {
		t.Errorf("UnenrollDataSources with a malformed name: %v, want INVALID_ARGUMENT", err)
	}
	got := map[string]bool{}
	it := g.ListDataSources(ctx, &datatransferpb.ListDataSourcesRequest{Parent: parent})
	for d, err := it.Next(); err == nil; d, err = it.Next() {
		got[d.GetDataSourceId()] = true
	}
	if !got["scheduled_query"] || !got["cross_region_copy"] {
		t.Errorf("ListDataSources after unenrolling = %v", got)
	}
}
