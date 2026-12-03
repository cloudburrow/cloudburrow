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

// TestAvroSchemas (#2358 round 6): the Avro parser, normalized form and
// resolution checks that replaced github.com/hamba/avro/v2 (GO-2026-5046,
// -5047, -5048) keep its results; the expected values are hamba/avro
// v2.31.0's, compared case by case when the port was made (2026-12-03).
func TestAvroSchemas(t *testing.T) {
	node := ` { "type" : "record", "name" : "Node", "namespace" : "com.example", "doc" : "a list", "fields" : [ { "name" : "v", "type" : { "type" : "int", "logicalType" : "date" }, "doc" : "x" }, { "name" : "kind", "type" : { "type" : "enum", "name" : "Kind", "symbols" : [ "A", "B" ], "default" : "A" } }, { "name" : "next", "type" : [ "null", "Node" ], "default" : null }, { "name" : "k2", "type" : "Kind" }, { "name" : "id", "type" : { "type" : "fixed", "name" : "Id", "size" : 16, "logicalType" : "decimal", "precision" : 4, "scale" : 2 } }, { "name" : "tags", "type" : { "type" : "map", "values" : { "type" : "array", "items" : "string" } } } ] } `
	want := `{"name":"com.example.Node","type":"record","fields":[{"name":"v","type":{"type":"int","logicalType":"date"}},{"name":"kind","type":{"name":"com.example.Kind","type":"enum","symbols":["A","B"]}},{"name":"next","type":["null","com.example.Node"]},{"name":"k2","type":"com.example.Kind"},{"name":"id","type":{"name":"com.example.Id","type":"fixed","size":16,"logicalType":"decimal","precision":4,"scale":2}},{"name":"tags","type":{"type":"map","values":{"type":"array","items":"string"}}}]}`
	for in, out := range map[string]string{
		node:                                   want,
		`string`:                               `"string"`,
		`{"type":"long","logicalType":"date"}`: `"long"`, // a logical type the type does not support is ignored
		`{"type":"bytes","logicalType":"decimal","precision":4,"scale":5}`:                                 `"bytes"`,
		`{"type":"fixed","name":"a.b.F","namespace":"x","size":3,"aliases":["G"]}`:                         `{"name":"a.b.F","type":"fixed","size":3}`,
		`{"type":"error","name":"R","namespace":"n.s","fields":[{"name":"a","type":"int","default":1.5}]}`: `{"name":"n.s.R","type":"error","fields":[{"name":"a","type":"int"}]}`,
	} {
		p, err := parseSchema(srAvro, in, nil, true)
		if err != nil || p.identity != out || p.avro.String() != out {
			t.Errorf("normalize %s = %v, %v; want %s", in, p, err, out)
		}
	}
	// A reference's named types, defined where first used.
	refs := []srResolvedRef{
		{Name: "e", Type: srAvro, Payload: `{"type":"enum","name":"E","namespace":"p","symbols":["A"]}`},
		{Name: "s", Type: srAvro, Payload: `{"type":"record","name":"S","namespace":"p","fields":[{"name":"e","type":"E"}]}`},
	}
	if p, err := parseSchema(srAvro, `{"type":"record","name":"R","fields":[{"name":"e","type":"p.E"},{"name":"f","type":"p.E"},{"name":"s","type":"p.S"}]}`, refs, true); err != nil ||
		p.identity != `{"name":"R","type":"record","fields":[{"name":"e","type":{"name":"p.E","type":"enum","symbols":["A"]}},{"name":"f","type":"p.E"},{"name":"s","type":{"name":"p.S","type":"record","fields":[{"name":"e","type":"p.E"}]}}]}` {
		t.Errorf("with references: %v, %v", p, err)
	}
	if _, err := parseSchema(srAvro, `{"type":"record","name":"R","fields":[{"name":"s","type":"S"}]}`, refs, false); err == nil {
		t.Error("a reference's type by a name outside its namespace parsed")
	}
	for _, bad := range []string{
		`["null","null"]`, `[["int"]]`, `{"type":"fixed","name":"F"}`, `{"type":"fixed","name":"F","size":-1}`,
		`{"type":"enum","name":"E","symbols":["A","B"],"default":"C"}`, `{"type":"enum","name":"E","symbols":[]}`,
		`{"type":"enum","name":"E","symbols":["A","A"]}`, `{"type":"enum","name":"E","symbols":["1"]}`, `{"type":"enum","name":"9E","symbols":["A"]}`,
		`{"type":"array"}`, `{"type":"map"}`, `{"type":"record","name":"R"}`, `{"type":"record","fields":[]}`,
		`{"type":"record","name":"R","fields":[{"name":"a","type":"int","default":"x"}]}`,
		`{"type":"record","name":"R","fields":[{"name":"a","type":["null","int"],"default":1}]}`,
		`{"type":"record","name":"R","fields":[{"name":"a","type":"bytes","default":"Ā"}]}`,
		`{"type":"record","name":"R","fields":[{"name":"a","type":"int"},{"name":"a","type":"long"}]}`,
		`{"type":"record","name":"R","fields":[{"name":"a"}]}`, `{"type":"record","name":"R","fields":[{"name":"a","type":"int","order":"weird"}]}`,
		`{"type":"record","name":"R","fields":[{"name":"x","type":{"type":"enum","name":"E","symbols":["A"]}},{"name":"y","type":{"type":"enum","name":"E","symbols":["A"]}}]}`,
		`{"type":"record","name":"R","fields":[{"name":"r","type":{"type":"record","name":"S","fields":[{"name":"q","type":"int"}]},"default":{}}]}`,
		`{"type":"record","name":"R","fields":[{"name":"u","type":[{"type":"int","logicalType":"date"},{"type":"int","logicalType":"date"}]}]}`,
		`{"type":"record","name":"R","doc":3,"fields":[]}`, `{"type":"record","name":"a..R","fields":[]}`, `{"type":"bogus"}`, `{"name":"x"}`, `3`,
	} {
		if _, err := parseSchema(srAvro, bad, nil, false); err == nil {
			t.Errorf("parsed the invalid schema %s", bad)
		}
	}
	// Resolution: the reader first.
	rec := func(fields string) string {
		return `{"type":"record","name":"R","fields":[` + fields + `]}`
	}
	for _, c := range []struct {
		reader, writer string
		ok             bool
	}{
		{`"long"`, `"int"`, true}, {`"double"`, `"long"`, true}, {`"double"`, `"float"`, true}, {`"bytes"`, `"string"`, true}, {`"string"`, `"bytes"`, true},
		{`"int"`, `"long"`, false}, {`"float"`, `"double"`, false},
		{`["int","string","double"]`, `["string","long"]`, true}, {`["string","long"]`, `["int","string","double"]`, false},
		{`["null","long"]`, `"int"`, true}, {`"long"`, `["null","int"]`, false},
		{rec(`{"name":"e","type":{"type":"enum","name":"E","symbols":["A"]}}`), rec(`{"name":"e","type":{"type":"enum","name":"E","symbols":["A","B"]}}`), false},
		{rec(`{"name":"e","type":{"type":"enum","name":"E","symbols":["A"],"default":"A"}}`), rec(`{"name":"e","type":{"type":"enum","name":"E","symbols":["A","B"]}}`), true},
		{rec(`{"name":"e","type":{"type":"fixed","name":"E","size":4}}`), rec(`{"name":"e","type":{"type":"fixed","name":"E","size":5}}`), false},
		{rec(`{"name":"e","type":{"type":"fixed","name":"F","size":4}}`), rec(`{"name":"e","type":{"type":"fixed","name":"E","size":4}}`), false},
		{rec(`{"name":"e","type":{"type":"array","items":"float"}}`), rec(`{"name":"e","type":{"type":"array","items":"int"}}`), true},
		{rec(`{"name":"next","type":["null","R"]},{"name":"v","type":"double"}`), rec(`{"name":"next","type":["null","R"]},{"name":"v","type":"int"}`), true},
		{rec(`{"name":"next","type":["null","R"]},{"name":"v","type":"int"}`), rec(`{"name":"next","type":["null","R"]},{"name":"v","type":"double"}`), false},
		// Matched by unqualified name, or by the reader's aliases.
		{`{"type":"record","name":"User","namespace":"other","fields":[{"name":"name","type":"bytes"},{"name":"age","type":"long","default":0}]}`, userV1, true},
		{`{"type":"record","name":"User2","aliases":["com.google.example.User"],"fields":[{"name":"nm","aliases":["name"],"type":"string"}]}`, userV1, true},
		{`{"type":"record","name":"User2","fields":[{"name":"name","type":"string"}]}`, userV1, false},
	} {
		r, err1 := parseSchema(srAvro, c.reader, nil, false)
		w, err2 := parseSchema(srAvro, c.writer, nil, false)
		if err1 != nil || err2 != nil {
			t.Fatalf("parse: %v, %v", err1, err2)
		}
		if got := len(oneWay(r, w, "BACKWARD")) == 0; got != c.ok {
			t.Errorf("reader %s, writer %s: compatible = %v, want %v (%v)", c.reader, c.writer, got, c.ok, oneWay(r, w, "BACKWARD"))
		}
	}
}
