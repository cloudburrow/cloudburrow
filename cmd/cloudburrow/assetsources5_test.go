package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// round5Source is restAssetSources5's source of api, served at base.
func round5Source(t *testing.T, api, base string) restSource {
	t.Helper()
	for _, s := range restAssetSources5 {
		if s.API == api {
			s.Base = func(assetDeps) string { return base }
			return s
		}
	}
	t.Fatalf("no round 5 source %s", api)
	return restSource{}
}

// TestRound5BigQuerySharingByLocation (#2366): BigQuery sharing refuses
// locations/- and has no ListLocations, so its exchanges are listed at
// each BigQuery location, the multi-regions among them, with their
// listings under them.
func TestRound5BigQuerySharingByLocation(t *testing.T) {
	const p = "projects/p/locations/us/dataExchanges"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/projects/p/locations/-/dataExchanges":
			http.Error(w, `{"error":{"code":400}}`, http.StatusBadRequest)
		case "/v1/" + p:
			_ = json.NewEncoder(w).Encode(map[string]any{"dataExchanges": []any{map[string]any{"name": p + "/x"}}})
		case "/v1/" + p + "/x/listings":
			_ = json.NewEncoder(w).Encode(map[string]any{"listings": []any{map[string]any{"name": p + "/x/listings/l"}}})
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{})
		}
	}))
	defer srv.Close()
	got, err := assetDeps{}.restAssets(round5Source(t, "analyticshub", srv.URL))(context.Background(), "p")
	if err != nil {
		t.Fatal(err)
	}
	names := map[string]string{}
	for _, r := range got {
		names[r.Name] = r.AssetType + " " + r.Location
	}
	if names["//analyticshub.googleapis.com/"+p+"/x"] != "analyticshub.googleapis.com/DataExchange us" ||
		names["//analyticshub.googleapis.com/"+p+"/x/listings/l"] != "analyticshub.googleapis.com/Listing us" || len(got) != 2 {
		t.Errorf("assets = %v", names)
	}
}

// TestRound5NameFormats (#2366): an API key's asset name has its
// project's ID though the API names it by number; Serverless VPC Access
// connectors and Monitoring's channels are named by number.
func TestRound5NameFormats(t *testing.T) {
	num := projectNumberName("p")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/v2/projects/p/locations/global/keys":
			_ = json.NewEncoder(w).Encode(map[string]any{"keys": []any{map[string]any{"name": num + "/locations/global/keys/k"}}})
		case r.URL.Path == "/v1/projects/p/locations/-/connectors":
			_ = json.NewEncoder(w).Encode(map[string]any{"connectors": []any{map[string]any{"name": "projects/p/locations/us-central1/connectors/c"}}})
		case r.URL.Path == "/v3/projects/p/notificationChannels":
			_ = json.NewEncoder(w).Encode(map[string]any{"notificationChannels": []any{map[string]any{"name": "projects/p/notificationChannels/7"}}})
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{})
		}
	}))
	defer srv.Close()
	for api, want := range map[string]string{
		"apikeys":    "//apikeys.googleapis.com/projects/p/locations/global/keys/k",
		"vpcaccess":  "//vpcaccess.googleapis.com/" + num + "/locations/us-central1/connectors/c",
		"monitoring": "//monitoring.googleapis.com/" + num + "/notificationChannels/7",
	} {
		got, err := assetDeps{}.restAssets(round5Source(t, api, srv.URL))(context.Background(), "p")
		if err != nil {
			t.Fatal(err)
		}
		var names []string
		for _, r := range got {
			names = append(names, r.Name)
		}
		if strings.Join(names, ",") != want {
			t.Errorf("%s: %v, want %s", api, names, want)
		}
	}
}
