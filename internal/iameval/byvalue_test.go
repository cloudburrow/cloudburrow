package iameval

import (
	"net/http/httptest"
	"strings"
	"testing"

	pb "cloud.google.com/go/dataplex/apiv1/dataplexpb"
)

// TestByValue (#3064): Dataplex's GetDataScan and GetDataScanJob need
// dataplex.datascans.getData for the FULL view, read from the gRPC
// request's enum or the JSON request's view query parameter.
func TestByValue(t *testing.T) {
	_, m := ForMethod(Dataplex, "/google.cloud.dataplex.v1.DataScanService/GetDataScan")
	if m == nil || m.ByValue == nil {
		t.Fatal("GetDataScan has no view-dependent permission")
	}
	for view, want := range map[pb.GetDataScanRequest_DataScanView]bool{
		pb.GetDataScanRequest_DATA_SCAN_VIEW_UNSPECIFIED: false, pb.GetDataScanRequest_BASIC: false, pb.GetDataScanRequest_FULL: true,
	} {
		req := &pb.GetDataScanRequest{Name: "projects/p/locations/l/dataScans/s", View: view}
		if got := m.ByValue.matches(scalarValue(req.ProtoReflect(), "view")); got != want {
			t.Errorf("view %v: getData = %v; want %v", view, got, want)
		}
	}
	for q, want := range map[string]bool{"": false, "?view=BASIC": false, "?view=FULL": true, "?view=full": true, "?view=10": true} {
		r := httptest.NewRequest("GET", "/v1/projects/p/locations/l/dataScans/s"+q, nil)
		if got := m.ByValue.matches(jsonValue(r, nil, "", "view")); got != want {
			t.Errorf("JSON %q: getData = %v; want %v", q, got, want)
		}
	}
	r := httptest.NewRequest("POST", "/x", strings.NewReader(""))
	if v := jsonValue(r, []byte(`{"displayName":"d"}`), "data_scan", "data_scan.display_name"); v != "d" {
		t.Errorf("body value = %q", v)
	}
	if v := scalarValue((&pb.UpdateDataScanRequest{DataScan: &pb.DataScan{DisplayName: "d"}}).ProtoReflect(), "data_scan.display_name"); v != "d" {
		t.Errorf("nested value = %q", v)
	}
	for _, method := range []string{"CreateDataScan", "ListDataScans", "UpdateDataScan", "DeleteDataScan", "RunDataScan", "GetDataScanJob",
		"ListDataScanJobs", "CancelDataScanJob", "GenerateDataQualityRules"} {
		if _, m := ForMethod(Dataplex, "/google.cloud.dataplex.v1.DataScanService/"+method); m == nil || !strings.HasPrefix(m.Permission, "dataplex.datascans.") {
			t.Errorf("%s has no dataplex.datascans permission", method)
		}
	}
}
