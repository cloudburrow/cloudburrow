package managedkafka

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	srpb "cloud.google.com/go/managedkafka/schemaregistry/apiv1/schemaregistrypb"
)

// srCall is one JSON API request: its status and body.
func srCall(t *testing.T, base, method, path, body string) (int, string) {
	t.Helper()
	req, err := http.NewRequest(method, base+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/vnd.schemaregistry.v1+json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, strings.TrimSpace(string(b))
}

func srBody(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

const (
	userV1 = `{"type":"record","name":"User","namespace":"com.google.example","fields":[{"name":"name","type":"string"}]}`
	// userV2 adds a field with a default: backward compatible.
	userV2 = `{"type":"record","name":"User","namespace":"com.google.example","fields":[{"name":"name","type":"string"},{"name":"age","type":"int","default":0}]}`
	// userBad adds a field without a default: not backward compatible.
	userBad = `{"type":"record","name":"User","namespace":"com.google.example","fields":[{"name":"name","type":"string"},{"name":"email","type":"string"}]}`
)

// TestSchemaRegistryConfluentAPI (#2358 round 6): the registry's JSON API
// as a Confluent client calls it, under a registry's name.
func TestSchemaRegistryConfluentAPI(t *testing.T) {
	dir := t.TempDir()
	s, err := NewServer(Options{State: filepath.Join(dir, "managedkafka.json")})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	srv := httptest.NewServer(NewRESTHandler(s))
	defer srv.Close()
	const parent = "/v1/projects/p1/locations/us-central1"
	code, body := srCall(t, srv.URL, "POST", parent+"/schemaRegistries", `{"schemaRegistryId":"9bad"}`)
	if code != 400 {
		t.Fatalf("a registry ID starting with a digit: %d %s", code, body)
	}
	code, body = srCall(t, srv.URL, "POST", parent+"/schemaRegistries", `{"schemaRegistryId":"test_registry"}`)
	if code != 200 || !strings.Contains(body, `"projects/p1/locations/us-central1/schemaRegistries/test_registry/contexts/."`) {
		t.Fatalf("create: %d %s", code, body)
	}
	if code, _ := srCall(t, srv.URL, "POST", parent+"/schemaRegistries", `{"schemaRegistryId":"test_registry"}`); code != 409 {
		t.Errorf("a second create: %d, want 409", code)
	}
	base := srv.URL + parent + "/schemaRegistries/test_registry"
	call := func(method, path, body string) (int, string) { t.Helper(); return srCall(t, base, method, path, body) }

	code, body = call("GET", "/schemas/types", "")
	if code != 200 || body != `["AVRO","PROTOBUF"]` {
		t.Errorf("schemas/types: %d %s", code, body)
	}
	code, body = call("POST", "/subjects/newUsers-value/versions", srBody(t, map[string]any{"schema": userV1}))
	if code != 200 || body != `{"id":1}` {
		t.Fatalf("register v1: %d %s", code, body)
	}
	// The same schema again, written otherwise: its ID, no new version.
	code, body = call("POST", "/subjects/newUsers-value/versions", srBody(t, map[string]any{"schema": strings.ReplaceAll(userV1, ",", " , "), "schemaType": "AVRO"}))
	if code != 200 || body != `{"id":1}` {
		t.Errorf("register v1 again: %d %s", code, body)
	}
	code, body = call("POST", "/subjects/newUsers-value/versions", srBody(t, map[string]any{"schema": userBad}))
	if code != 400 || !strings.Contains(body, "incompatible") {
		t.Errorf("an incompatible schema: %d %s", code, body)
	}
	code, body = call("POST", "/compatibility/subjects/newUsers-value/versions/latest", srBody(t, map[string]any{"schema": userBad, "verbose": true}))
	// proto3 JSON leaves out a false isCompatible: the messages say why.
	if code != 200 || strings.Contains(strings.ToLower(body), `compatible":true`) || !strings.Contains(body, "email") {
		t.Errorf("compatibility of the bad schema: %d %s", code, body)
	}
	code, body = call("POST", "/compatibility/subjects/newUsers-value/versions", srBody(t, map[string]any{"schema": userV2}))
	if code != 200 || !strings.Contains(strings.ToLower(body), `compatible":true`) {
		t.Errorf("compatibility of v2: %d %s", code, body)
	}
	code, body = call("POST", "/subjects/newUsers-value/versions", srBody(t, map[string]any{"schema": userV2}))
	if code != 200 || body != `{"id":2}` {
		t.Fatalf("register v2: %d %s", code, body)
	}
	code, body = call("GET", "/subjects", "")
	if code != 200 || body != `["newUsers-value"]` {
		t.Errorf("subjects: %d %s", code, body)
	}
	code, body = call("GET", "/subjects/newUsers-value/versions", "")
	if code != 200 || body != `[1,2]` {
		t.Errorf("versions: %d %s", code, body)
	}
	code, body = call("GET", "/subjects/newUsers-value/versions/1", "")
	var v struct {
		Subject    string `json:"subject"`
		Version    int    `json:"version"`
		ID         int    `json:"id"`
		SchemaType string `json:"schemaType"`
		Schema     string `json:"schema"`
	}
	if code != 200 || json.Unmarshal([]byte(body), &v) != nil || v.Subject != "newUsers-value" || v.Version != 1 || v.ID != 1 || v.SchemaType != "AVRO" || v.Schema != userV1 {
		t.Errorf("version 1: %d %s", code, body)
	}
	code, body = call("GET", "/subjects/newUsers-value/versions/latest/schema", "")
	if code != 200 || body != userV2 {
		t.Errorf("the latest raw schema: %d %s", code, body)
	}
	code, body = call("GET", "/schemas/ids/2", "")
	if code != 200 || !strings.Contains(body, `\"age\"`) {
		t.Errorf("schemas/ids/2: %d %s", code, body)
	}
	code, body = call("GET", "/schemas/ids/2/versions", "")
	if code != 200 || body != `[{"subject":"newUsers-value","version":2}]` {
		t.Errorf("schemas/ids/2/versions: %d %s", code, body)
	}
	code, body = call("GET", "/schemas/ids/1/subjects", "")
	if code != 200 || body != `["newUsers-value"]` {
		t.Errorf("schemas/ids/1/subjects: %d %s", code, body)
	}
	if code, _ := call("GET", "/schemas/ids/9", ""); code != 404 {
		t.Errorf("an unknown schema ID: %d", code)
	}
	code, body = call("POST", "/subjects/newUsers-value", srBody(t, map[string]any{"schema": userV1}))
	if code != 200 || !strings.Contains(body, `"version":1`) {
		t.Errorf("lookup: %d %s", code, body)
	}

	// Config and mode: the registry's own (config/** and mode/** with no
	// segment) and a subject's.
	code, body = call("GET", "/config", "")
	if code != 200 || !strings.Contains(body, `"compatibility":"BACKWARD"`) {
		t.Errorf("config: %d %s", code, body)
	}
	if code, _ := call("GET", "/config/newUsers-value", ""); code != 404 {
		t.Errorf("a subject's config, none set: %d", code)
	}
	code, body = call("PUT", "/config/newUsers-value", `{"compatibility":"NONE"}`)
	if code != 200 || !strings.Contains(body, `"compatibility":"NONE"`) {
		t.Errorf("set a subject's config: %d %s", code, body)
	}
	if code, body := call("POST", "/subjects/newUsers-value/versions", srBody(t, map[string]any{"schema": userBad})); code != 200 || body != `{"id":3}` {
		t.Errorf("under NONE, the incompatible schema: %d %s", code, body)
	}
	if code, _ := call("PUT", "/config", `{"compatibility":"FULL","normalize":true}`); code != 400 {
		t.Errorf("normalize, which Google does not support: %d", code)
	}
	code, body = call("GET", "/mode", "")
	if code != 200 || body != `{"mode":"READWRITE"}` {
		t.Errorf("mode: %d %s", code, body)
	}
	if code, body := call("PUT", "/mode/newUsers-value", `{"mode":"READONLY"}`); code != 200 || body != `{"mode":"READONLY"}` {
		t.Errorf("set READONLY: %d %s", code, body)
	}
	if code, _ := call("POST", "/subjects/newUsers-value/versions", srBody(t, map[string]any{"schema": `{"type":"string"}`})); code != 400 {
		t.Errorf("a version of a READONLY subject: %d", code)
	}
	if code, _ := call("DELETE", "/mode/newUsers-value", ""); code != 501 {
		t.Errorf("DeleteSchemaMode, which Google does not support: %d", code)
	}
	if code, _ := call("PUT", "/mode/newUsers-value", `{"mode":"READWRITE"}`); code != 200 {
		t.Errorf("set READWRITE: %d", code)
	}

	// Contexts: a qualified subject is in its context.
	code, body = call("POST", "/subjects/:.teama:orders-value/versions", srBody(t, map[string]any{"schema": userV1}))
	if code != 200 || body != `{"id":1}` {
		t.Fatalf("register in context teama: %d %s", code, body)
	}
	code, body = call("GET", "/contexts", "")
	if code != 200 || body != `[".",".teama"]` {
		t.Errorf("contexts: %d %s", code, body)
	}
	code, body = call("GET", "/subjects", "")
	if code != 200 || body != `["newUsers-value",":.teama:orders-value"]` {
		t.Errorf("every context's subjects: %d %s", code, body)
	}
	code, body = call("GET", "/contexts/teama/subjects/orders-value/versions", "")
	if code != 200 || body != `[1]` {
		t.Errorf("the context's subject's versions: %d %s", code, body)
	}

	// Protocol Buffers, with a reference.
	common := `syntax = "proto3"; package ex; message Money { int64 units = 1; string currency = 2; }`
	if code, body := call("POST", "/subjects/money/versions", srBody(t, map[string]any{"schema": common, "schemaType": "PROTOBUF"})); code != 200 {
		t.Fatalf("register money: %d %s", code, body)
	}
	order := `syntax = "proto3"; package ex; import "money.proto"; message Order { string id = 1; Money total = 2; }`
	code, body = call("POST", "/subjects/orders/versions", srBody(t, map[string]any{"schema": order, "schemaType": "PROTOBUF",
		"references": []map[string]any{{"name": "money.proto", "subject": "money", "version": 1}}}))
	if code != 200 {
		t.Fatalf("register orders with its reference: %d %s", code, body)
	}
	orderID := strings.TrimSuffix(strings.TrimPrefix(body, `{"id":`), "}")
	code, body = call("GET", "/subjects/money/versions/1/referencedby", "")
	if code != 200 || body != "["+orderID+"]" {
		t.Errorf("referencedby: %d %s", code, body)
	}
	if code, _ := call("DELETE", "/subjects/money/versions/1", ""); code != 400 {
		t.Errorf("deleting a referenced version: %d", code)
	}
	changed := `syntax = "proto3"; package ex; import "money.proto"; message Order { int32 id = 1; Money total = 2; }`
	code, body = call("POST", "/subjects/orders/versions", srBody(t, map[string]any{"schema": changed, "schemaType": "PROTOBUF",
		"references": []map[string]any{{"name": "money.proto", "subject": "money", "version": 1}}}))
	if code != 400 || !strings.Contains(body, "FIELD_SCALAR_KIND_CHANGED") {
		t.Errorf("a field's type changed: %d %s", code, body)
	}
	if code, body := call("POST", "/subjects/bad/versions", srBody(t, map[string]any{"schema": "message {", "schemaType": "PROTOBUF"})); code != 400 {
		t.Errorf("an invalid .proto: %d %s", code, body)
	}
	if code, _ := call("POST", "/subjects/js/versions", srBody(t, map[string]any{"schema": `{"type":"object"}`, "schemaType": "JSON"})); code != 400 {
		t.Errorf("a JSON schema, which Google does not support: %d", code)
	}

	// Soft, then hard, deletes.
	if code, body := call("DELETE", "/subjects/newUsers-value/versions/3?permanent=true", ""); code != 400 {
		t.Errorf("a hard delete before the soft one: %d %s", code, body)
	}
	if code, body := call("DELETE", "/subjects/newUsers-value/versions/3", ""); code != 200 || body != "3" {
		t.Errorf("soft delete version 3: %d %s", code, body)
	}
	if code, body := call("GET", "/subjects/newUsers-value/versions", ""); body != "[1,2]" {
		t.Errorf("versions after the soft delete: %d %s", code, body)
	}
	if code, body := call("GET", "/subjects/newUsers-value/versions?deleted=true", ""); body != "[1,2,3]" {
		t.Errorf("versions with the deleted: %d %s", code, body)
	}
	if code, body := call("DELETE", "/subjects/newUsers-value", ""); code != 200 || body != "[1,2,3]" {
		t.Errorf("soft delete the subject: %d %s", code, body)
	}
	if code, body := call("DELETE", "/subjects/newUsers-value?permanent=true", ""); code != 200 {
		t.Errorf("hard delete the subject: %d %s", code, body)
	}
	if code, _ := call("GET", "/subjects/newUsers-value/versions", ""); code != 404 {
		t.Errorf("a deleted subject: %d", code)
	}

	// The registries survive a restart.
	s.Close()
	s2, err := NewServer(Options{State: filepath.Join(dir, "managedkafka.json")})
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()
	got, err := s2.Registry().GetVersion(context.Background(), &srpb.GetVersionRequest{Name: "projects/p1/locations/us-central1/schemaRegistries/test_registry/subjects/orders/versions/1"})
	if err != nil || got.GetSchemaType() != srpb.Schema_PROTOBUF || len(got.GetReferences()) != 1 {
		t.Errorf("after a restart: %v, %v", got, err)
	}
}

// TestSchemaCompatibilityRules (#2358 round 6): the levels, transitive
// ones against every version, and Protocol Buffers' wire-compatible
// changes.
func TestSchemaCompatibilityRules(t *testing.T) {
	parse := func(typ, s string) *srParsed {
		t.Helper()
		p, err := parseSchema(typ, s, nil, false)
		if err != nil {
			t.Fatalf("parse %s: %v", s, err)
		}
		return p
	}
	v1, v2, bad := parse(srAvro, userV1), parse(srAvro, userV2), parse(srAvro, userBad)
	for _, c := range []struct {
		level string
		s     *srParsed
		prev  []*srParsed
		ok    bool
	}{
		{"BACKWARD", v2, []*srParsed{v1}, true},
		{"BACKWARD", bad, []*srParsed{v1}, false},
		{"FORWARD", bad, []*srParsed{v1}, true}, // the old reader ignores email
		{"FULL", bad, []*srParsed{v1}, false},
		{"FULL", v2, []*srParsed{v1}, true},
		{"NONE", bad, []*srParsed{v1}, true},
		// Against the latest alone, bad -> v2 passes FORWARD; transitively
		// against v1 too.
		{"BACKWARD", v1, []*srParsed{bad, v2}, true},
		{"BACKWARD_TRANSITIVE", v1, []*srParsed{bad, v2}, true},
		{"FORWARD_TRANSITIVE", v1, []*srParsed{bad, v2}, false},
	} {
		if got := len(compatible(c.level, c.s, c.prev)) == 0; got != c.ok {
			t.Errorf("%s: compatible = %v, want %v (%v)", c.level, got, c.ok, compatible(c.level, c.s, c.prev))
		}
	}
	p1 := parse(srProtobuf, `syntax = "proto3"; message A { int32 a = 1; string s = 2; B b = 3; } message B { int32 x = 1; }`)
	for what, c := range map[string]struct {
		s  string
		ok bool
	}{
		"int32 to int64, a field added, a package added": {`syntax = "proto3"; package p; message A { int64 a = 1; string s = 2; B b = 3; bool n = 4; } message B { int32 x = 1; }`, true},
		"a field removed, one renamed":                   {`syntax = "proto3"; message A { int32 renamed = 1; B b = 3; } message B { int32 x = 1; }`, true},
		"string to bytes":                                {`syntax = "proto3"; message A { int32 a = 1; bytes s = 2; B b = 3; } message B { int32 x = 1; }`, true},
		"int32 to string":                                {`syntax = "proto3"; message A { string a = 1; string s = 2; B b = 3; } message B { int32 x = 1; }`, false},
		"a message removed":                              {`syntax = "proto3"; message A { int32 a = 1; string s = 2; }`, false},
		"a field's message type changed":                 {`syntax = "proto3"; message A { int32 a = 1; string s = 2; C b = 3; } message B { int32 x = 1; } message C { int32 x = 1; }`, false},
		"string made repeated":                           {`syntax = "proto3"; message A { int32 a = 1; repeated string s = 2; B b = 3; } message B { int32 x = 1; }`, false},
		"two fields moved into a new oneof":              {`syntax = "proto3"; message A { oneof o { int32 a = 1; string s = 2; } B b = 3; } message B { int32 x = 1; }`, false},
	} {
		if got := len(compatible("FULL", parse(srProtobuf, c.s), []*srParsed{p1})) == 0; got != c.ok {
			t.Errorf("%s: compatible = %v, want %v", what, got, c.ok)
		}
	}
}
