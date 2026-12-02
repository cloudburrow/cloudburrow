package main

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// TestCloudSQLConsoleCreateTags (#1524): Create instance has a Tags field,
// in the Labels section, and sends it as DatabaseInstance.tags, which the
// Admin API binds through Resource Manager; tags that are not a map are
// refused before anything is sent.
func TestCloudSQLConsoleCreateTags(t *testing.T) {
	var mu sync.Mutex
	var body string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		if r.Method == http.MethodPost {
			mu.Lock()
			body = string(b)
			mu.Unlock()
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"kind":"sql#operation","name":"op","status":"DONE"}`)
	}))
	defer ts.Close()
	p := cloudSQLInstancesProvider{endpoint: strings.TrimPrefix(ts.URL, "http://"), versions: []string{"POSTGRES_17"}}
	_, fields := p.CreateForm()
	found := false
	for _, f := range fields {
		if f.Name == "tags" && f.Type == "map" && f.Section == "Labels" {
			found = true
		}
	}
	if !found {
		t.Fatal("Create instance has no Tags map field in Labels")
	}
	ctx := context.Background()
	if _, err := p.Create(ctx, "proj", map[string]string{"name": "tg", "databaseVersion": "POSTGRES_17", "tier": "t",
		"tags": `{"100000000001/env":"prod"}`}); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	got := body
	body = ""
	mu.Unlock()
	if !strings.Contains(got, `"tags":{"100000000001/env":"prod"}`) {
		t.Errorf("insert body %s; want the tags", got)
	}
	if _, err := p.Create(ctx, "proj", map[string]string{"name": "tg", "databaseVersion": "POSTGRES_17", "tier": "t",
		"tags": `not a map`}); err == nil || !strings.Contains(err.Error(), "tags") {
		t.Errorf("Create with bad tags: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if body != "" {
		t.Errorf("bad tags were sent: %s", body)
	}
}
