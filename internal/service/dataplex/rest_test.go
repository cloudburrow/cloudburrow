package dataplex

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"cloud.google.com/go/longrunning/autogen/longrunningpb"
	"google.golang.org/genproto/googleapis/api/annotations"

	"github.com/cloudburrow/cloudburrow/internal/transport/rest"
)

// TestTemplateRESTCalls (#3041): the JSON calls Google's Dataplex
// templates' CloudDataplex client makes, as it makes them: zones.get,
// assets.get, entities.list with a quoted data_path filter (no
// nextPageToken when there is no more), entities.create (409 for a taken
// ID), entities.get?view=FULL, entities.update (PUT, the whole entity),
// partitions.create (a 400 saying "already exists" for taken values),
// partitions.delete by ENTITY/partitions/VALUES and partitions.list; and
// an operation polled at its JSON binding.
func TestTemplateRESTCalls(t *testing.T) {
	s := newTestServer(t)
	tr := &rest.Transcoder{Packages: []string{Package}, Mixins: []*annotations.HttpRule{
		{Selector: "google.longrunning.Operations.GetOperation", Pattern: &annotations.HttpRule_Get{Get: "/v1/{name=projects/*/locations/*/operations/*}"}}}}
	for _, i := range s.Services() {
		tr.RegisterService(i.Desc, i.Impl)
	}
	tr.RegisterService(&longrunningpb.Operations_ServiceDesc, s.Operations())
	srv := httptest.NewServer(tr)
	defer srv.Close()
	call := func(method, path, body string) (int, map[string]any) {
		t.Helper()
		req, _ := http.NewRequest(method, srv.URL+path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		var out map[string]any
		_ = json.Unmarshal(b, &out)
		return resp.StatusCode, out
	}
	code, op := call("POST", "/v1/"+parent+"/lakes?lakeId=json", `{"displayName":"J"}`)
	if code != 200 || op["done"] == true {
		t.Fatalf("create lake %d %v", code, op)
	}
	if code, got := call("GET", "/v1/"+op["name"].(string), ""); code != 200 || got["done"] != true {
		t.Fatalf("operation %d %v", code, got)
	}
	lake := parent + "/lakes/json"
	code, _ = call("POST", "/v1/"+lake+"/zones?zoneId=curated", `{"type":"CURATED","resourceSpec":{"locationType":"SINGLE_REGION"},"discoverySpec":{"enabled":false}}`)
	if code != 200 {
		t.Fatalf("create zone %d", code)
	}
	zone := lake + "/zones/curated"
	code, _ = call("POST", "/v1/"+zone+"/assets?assetId=out", `{"resourceSpec":{"type":"STORAGE_BUCKET","name":"projects/proj-a/buckets/out-b"},"discoverySpec":{"enabled":false}}`)
	if code != 200 {
		t.Fatalf("create asset %d", code)
	}
	if code, z := call("GET", "/v1/"+zone, ""); code != 200 || z["type"] != "CURATED" {
		t.Fatalf("zones.get %d %v", code, z)
	}
	code, a := call("GET", "/v1/"+zone+"/assets/out", "")
	if spec, _ := a["resourceSpec"].(map[string]any); code != 200 || spec["type"] != "STORAGE_BUCKET" || spec["name"] != "out-b" {
		t.Fatalf("assets.get %d %v", code, a)
	}
	filter := url.QueryEscape(`data_path="gs://out-b/t1"`)
	if code, l := call("GET", "/v1/"+zone+"/entities?filter="+filter+"&pageSize=500", ""); code != 200 || l["nextPageToken"] != nil || l["entities"] != nil {
		t.Fatalf("entities.list %d %v", code, l)
	}
	entity := `{"id":"t1","asset":"out","dataPath":"gs://out-b/t1","type":"TABLE","system":"CLOUD_STORAGE",
		"format":{"mimeType":"application/x-parquet","compressionFormat":"COMPRESSION_FORMAT_UNSPECIFIED"},
		"schema":{"userManaged":true,"fields":[{"name":"a","type":"STRING","mode":"NULLABLE"}],
		"partitionFields":[{"name":"p","type":"STRING"}],"partitionStyle":"HIVE_COMPATIBLE"}}`
	code, e := call("POST", "/v1/"+zone+"/entities", entity)
	if code != 200 || e["name"] != zone+"/entities/t1" {
		t.Fatalf("entities.create %d %v", code, e)
	}
	code, dup := call("POST", "/v1/"+zone+"/entities", entity)
	if errBody, _ := dup["error"].(map[string]any); code != 409 || !strings.Contains(errBody["message"].(string), "already exists") {
		t.Fatalf("taken ID %d %v", code, dup)
	}
	code, full := call("GET", "/v1/"+zone+"/entities/t1?view=FULL", "")
	if code != 200 || full["schema"] == nil {
		t.Fatalf("entities.get FULL %d %v", code, full)
	}
	full["description"] = "tiered"
	b, _ := json.Marshal(full)
	if code, up := call("PUT", "/v1/"+zone+"/entities/t1", string(b)); code != 200 || up["description"] != "tiered" {
		t.Fatalf("entities.update %d %v", code, up)
	}
	part := `{"values":["2026"],"location":"gs://out-b/t1/p=2026"}`
	if code, p := call("POST", "/v1/"+zone+"/entities/t1/partitions", part); code != 200 || p["name"] != zone+"/entities/t1/partitions/2026" {
		t.Fatalf("partitions.create %d %v", code, p)
	}
	code, dup = call("POST", "/v1/"+zone+"/entities/t1/partitions", part)
	if errBody, _ := dup["error"].(map[string]any); code != 400 || !strings.Contains(strings.ToLower(errBody["message"].(string)), "already exists") {
		t.Fatalf("taken partition %d %v", code, dup)
	}
	if code, _ := call("DELETE", "/v1/"+zone+"/entities/t1/partitions/2026", ""); code != 200 {
		t.Fatalf("partitions.delete %d", code)
	}
	if code, l := call("GET", "/v1/"+zone+"/entities/t1/partitions", ""); code != 200 || l["partitions"] != nil || l["nextPageToken"] != nil {
		t.Fatalf("partitions.list %d %v", code, l)
	}
	// Data scans are served (#3064); the catalog is not yet.
	if code, l := call("GET", "/v1/"+parent+"/dataScans", ""); code != 200 || l["dataScans"] != nil {
		t.Errorf("dataScans.list = %d %v, want 200 and none", code, l)
	}
	if code, _ := call("GET", "/v1/"+parent+"/entryGroups", ""); code != 501 {
		t.Errorf("entryGroups.list = %d, want 501", code)
	}
}
