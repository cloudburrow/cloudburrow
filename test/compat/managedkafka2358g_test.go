//go:build compat

package compat

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	managedkafka "cloud.google.com/go/managedkafka/apiv1"
	mkpb "cloud.google.com/go/managedkafka/apiv1/managedkafkapb"
	schemaregistry "cloud.google.com/go/managedkafka/schemaregistry/apiv1"
	srpb "cloud.google.com/go/managedkafka/schemaregistry/apiv1/schemaregistrypb"
	"github.com/linkedin/goavro/v2"
	"github.com/twmb/franz-go/pkg/kadm"
	"github.com/twmb/franz-go/pkg/kgo"
	"github.com/twmb/franz-go/pkg/sr"
	"golang.org/x/oauth2"
	"google.golang.org/api/googleapi"
	"google.golang.org/api/option"
	"google.golang.org/grpc/codes"
)

// Managed Service for Apache Kafka's schema registry (#2358 round 6).

// mkRegistryClients are the official schema registry client over gRPC
// and over REST, with token ("" none).
func mkRegistryClients(t *testing.T, addr, token string) map[string]*schemaregistry.ManagedSchemaRegistryClient {
	t.Helper()
	ctx := context.Background()
	var auth []option.ClientOption
	if token == "" {
		auth = []option.ClientOption{option.WithoutAuthentication()}
	} else {
		auth = []option.ClientOption{option.WithTokenSource(oauth2.StaticTokenSource(&oauth2.Token{AccessToken: token, TokenType: "Bearer"}))}
	}
	g, err := schemaregistry.NewManagedSchemaRegistryClient(ctx, grpcAs(addr, token)...)
	if err != nil {
		t.Fatal(err)
	}
	r, err := schemaregistry.NewManagedSchemaRegistryRESTClient(ctx, append([]option.ClientOption{option.WithEndpoint("http://" + addr)}, auth...)...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = g.Close(); _ = r.Close() })
	return map[string]*schemaregistry.ManagedSchemaRegistryClient{"grpc": g, "rest": r}
}

const (
	mkUserV1 = `{"type":"record","name":"User","namespace":"com.google.example","fields":[{"name":"name","type":"string"}]}`
	mkUserV2 = `{"type":"record","name":"User","namespace":"com.google.example","fields":[{"name":"name","type":"string"},{"name":"age","type":"int","default":0}]}`
	// mkUserBad adds a field without a default: not backward compatible.
	mkUserBad = `{"type":"record","name":"User","namespace":"com.google.example","fields":[{"name":"name","type":"string"},{"name":"email","type":"string"}]}`
)

// TestManagedKafkaSchemaRegistry (#2358 round 6), with the official
// schema registry client over gRPC and REST: a registry created (an ID
// starting with a digit refused, a second create ALREADY_EXISTS) with its
// default context; AVRO versions registered, an equal schema answered its
// ID, an incompatible one refused under BACKWARD (the default) and
// checked by CheckCompatibility; a subject's config and mode; READONLY
// refusing a version; a PROTOBUF schema with a reference and the
// referencing schema's ID from ListReferencedSchemas; a JSON schema and
// DeleteSchemaMode refused as Google refuses them; a subject in a context;
// soft then hard deletes; the registry deleted.
//
// covers: google.cloud.managedkafka.schemaregistry.v1.ManagedSchemaRegistry/CreateSchemaRegistry, google.cloud.managedkafka.schemaregistry.v1.ManagedSchemaRegistry/GetSchemaRegistry, google.cloud.managedkafka.schemaregistry.v1.ManagedSchemaRegistry/ListSchemaRegistries, google.cloud.managedkafka.schemaregistry.v1.ManagedSchemaRegistry/DeleteSchemaRegistry, google.cloud.managedkafka.schemaregistry.v1.ManagedSchemaRegistry/GetContext, google.cloud.managedkafka.schemaregistry.v1.ManagedSchemaRegistry/ListContexts, google.cloud.managedkafka.schemaregistry.v1.ManagedSchemaRegistry/GetSchema, google.cloud.managedkafka.schemaregistry.v1.ManagedSchemaRegistry/GetRawSchema, google.cloud.managedkafka.schemaregistry.v1.ManagedSchemaRegistry/ListSchemaVersions, google.cloud.managedkafka.schemaregistry.v1.ManagedSchemaRegistry/ListSchemaTypes, google.cloud.managedkafka.schemaregistry.v1.ManagedSchemaRegistry/ListSubjects, google.cloud.managedkafka.schemaregistry.v1.ManagedSchemaRegistry/ListSubjectsBySchemaId, google.cloud.managedkafka.schemaregistry.v1.ManagedSchemaRegistry/DeleteSubject, google.cloud.managedkafka.schemaregistry.v1.ManagedSchemaRegistry/LookupVersion, google.cloud.managedkafka.schemaregistry.v1.ManagedSchemaRegistry/GetVersion, google.cloud.managedkafka.schemaregistry.v1.ManagedSchemaRegistry/GetRawSchemaVersion, google.cloud.managedkafka.schemaregistry.v1.ManagedSchemaRegistry/ListVersions, google.cloud.managedkafka.schemaregistry.v1.ManagedSchemaRegistry/CreateVersion, google.cloud.managedkafka.schemaregistry.v1.ManagedSchemaRegistry/DeleteVersion, google.cloud.managedkafka.schemaregistry.v1.ManagedSchemaRegistry/ListReferencedSchemas, google.cloud.managedkafka.schemaregistry.v1.ManagedSchemaRegistry/CheckCompatibility, google.cloud.managedkafka.schemaregistry.v1.ManagedSchemaRegistry/GetSchemaConfig, google.cloud.managedkafka.schemaregistry.v1.ManagedSchemaRegistry/UpdateSchemaConfig, google.cloud.managedkafka.schemaregistry.v1.ManagedSchemaRegistry/DeleteSchemaConfig, google.cloud.managedkafka.schemaregistry.v1.ManagedSchemaRegistry/GetSchemaMode, google.cloud.managedkafka.schemaregistry.v1.ManagedSchemaRegistry/UpdateSchemaMode, google.cloud.managedkafka.schemaregistry.v1.ManagedSchemaRegistry/DeleteSchemaMode (unimplemented)
// unverified: google.cloud.managedkafka.schemaregistry.v1.ManagedSchemaRegistry/CreateVersion FAILED_PRECONDITION: an incompatible schema's code and wording
// Docs re-read 2026-12-02, still unanswered: https://docs.cloud.google.com/managed-service-for-apache-kafka/docs/schema-registry/schema-registry-overview.
func TestManagedKafkaSchemaRegistry(t *testing.T) {
	h := New(t)
	addr := h.Endpoint(EnvManagedKafka)
	parent := "projects/" + h.Project() + "/locations/us-central1"
	for transport, c := range mkRegistryClients(t, addr, "") {
		t.Run(transport, func(t *testing.T) {
			ctx := h.Context()
			id := fmt.Sprintf("reg_%s_%d", transport, time.Now().UnixNano()%1e6)
			reg := parent + "/schemaRegistries/" + id
			_, err := c.CreateSchemaRegistry(ctx, &srpb.CreateSchemaRegistryRequest{Parent: parent, SchemaRegistryId: "9" + id})
			mkWant(t, "an ID starting with a digit", err, codes.InvalidArgument)
			got, err := c.CreateSchemaRegistry(ctx, &srpb.CreateSchemaRegistryRequest{Parent: parent, SchemaRegistryId: id})
			if err != nil || got.GetName() != reg || len(got.GetContexts()) != 1 || got.GetContexts()[0] != reg+"/contexts/." {
				t.Fatalf("CreateSchemaRegistry = %v, %v", got, err)
			}
			t.Cleanup(func() { _ = c.DeleteSchemaRegistry(context.Background(), &srpb.DeleteSchemaRegistryRequest{Name: reg}) })
			_, err = c.CreateSchemaRegistry(ctx, &srpb.CreateSchemaRegistryRequest{Parent: parent, SchemaRegistryId: id})
			mkWant(t, "a second create", err, codes.AlreadyExists)
			list, err := c.ListSchemaRegistries(ctx, &srpb.ListSchemaRegistriesRequest{Parent: parent})
			found := false
			for _, r := range list.GetSchemaRegistries() {
				found = found || r.GetName() == reg
			}
			if err != nil || !found {
				t.Fatalf("ListSchemaRegistries lacks %s: %v, %v", reg, list, err)
			}
			if types, err := c.ListSchemaTypes(ctx, &srpb.ListSchemaTypesRequest{Parent: reg}); err != nil || string(types.GetData()) != `["AVRO","PROTOBUF"]` {
				t.Errorf("ListSchemaTypes = %s, %v", types.GetData(), err)
			}

			subject := reg + "/subjects/users-value"
			v1, err := c.CreateVersion(ctx, &srpb.CreateVersionRequest{Parent: subject, Schema: mkUserV1, SchemaType: srpb.Schema_AVRO.Enum()})
			if err != nil || v1.GetId() != 1 {
				t.Fatalf("CreateVersion v1 = %v, %v", v1, err)
			}
			again, err := c.CreateVersion(ctx, &srpb.CreateVersionRequest{Parent: subject, Schema: strings.ReplaceAll(mkUserV1, ",", ", ")})
			if err != nil || again.GetId() != 1 {
				t.Errorf("the same schema again = %v, %v; want ID 1", again, err)
			}
			_, err = c.CreateVersion(ctx, &srpb.CreateVersionRequest{Parent: subject, Schema: mkUserBad})
			mkWant(t, "an incompatible schema", err, codes.FailedPrecondition)
			cc, err := c.CheckCompatibility(ctx, &srpb.CheckCompatibilityRequest{Name: reg + "/compatibility/subjects/users-value/versions/latest",
				Schema: mkUserBad, Verbose: googleapiBool(true)})
			if err != nil || cc.GetIsCompatible() || len(cc.GetMessages()) == 0 {
				t.Errorf("CheckCompatibility of the bad schema = %v, %v", cc, err)
			}
			if cc, err := c.CheckCompatibility(ctx, &srpb.CheckCompatibilityRequest{Name: reg + "/compatibility/subjects/users-value/versions", Schema: mkUserV2}); err != nil || !cc.GetIsCompatible() {
				t.Errorf("CheckCompatibility of v2 = %v, %v", cc, err)
			}
			v2, err := c.CreateVersion(ctx, &srpb.CreateVersionRequest{Parent: subject, Schema: mkUserV2})
			if err != nil || v2.GetId() != 2 {
				t.Fatalf("CreateVersion v2 = %v, %v", v2, err)
			}
			if b, err := c.ListVersions(ctx, &srpb.ListVersionsRequest{Parent: subject}); err != nil || string(b.GetData()) != "[1,2]" {
				t.Errorf("ListVersions = %s, %v", b.GetData(), err)
			}
			if b, err := c.ListSubjects(ctx, &srpb.ListSubjectsRequest{Parent: reg}); err != nil || string(b.GetData()) != `["users-value"]` {
				t.Errorf("ListSubjects = %s, %v", b.GetData(), err)
			}
			sv, err := c.GetVersion(ctx, &srpb.GetVersionRequest{Name: subject + "/versions/1"})
			if err != nil || sv.GetVersionId() != 1 || sv.GetSchemaId() != 1 || sv.GetSchemaPayload() != mkUserV1 || sv.GetSchemaType() != srpb.Schema_AVRO {
				t.Errorf("GetVersion 1 = %v, %v", sv, err)
			}
			if b, err := c.GetRawSchemaVersion(ctx, &srpb.GetVersionRequest{Name: subject + "/versions/latest"}); err != nil || string(b.GetData()) != mkUserV2 {
				t.Errorf("GetRawSchemaVersion latest = %s, %v", b.GetData(), err)
			}
			if s, err := c.GetSchema(ctx, &srpb.GetSchemaRequest{Name: reg + "/schemas/ids/2"}); err != nil || s.GetSchemaPayload() != mkUserV2 {
				t.Errorf("GetSchema 2 = %v, %v", s, err)
			}
			if b, err := c.GetRawSchema(ctx, &srpb.GetSchemaRequest{Name: reg + "/schemas/ids/1"}); err != nil || string(b.GetData()) != mkUserV1 {
				t.Errorf("GetRawSchema 1 = %s, %v", b.GetData(), err)
			}
			if b, err := c.ListSchemaVersions(ctx, &srpb.ListSchemaVersionsRequest{Parent: reg + "/schemas/ids/2"}); err != nil ||
				string(b.GetData()) != `[{"subject":"users-value","version":2}]` {
				t.Errorf("ListSchemaVersions = %s, %v", b.GetData(), err)
			}
			if b, err := c.ListSubjectsBySchemaId(ctx, &srpb.ListSubjectsBySchemaIdRequest{Parent: reg + "/schemas/ids/1"}); err != nil ||
				string(b.GetData()) != `["users-value"]` {
				t.Errorf("ListSubjectsBySchemaId = %s, %v", b.GetData(), err)
			}
			if lv, err := c.LookupVersion(ctx, &srpb.LookupVersionRequest{Parent: subject, Schema: mkUserV1}); err != nil || lv.GetVersionId() != 1 {
				t.Errorf("LookupVersion = %v, %v", lv, err)
			}
			_, err = c.GetSchema(ctx, &srpb.GetSchemaRequest{Name: reg + "/schemas/ids/99"})
			mkWant(t, "an unknown schema ID", err, codes.NotFound)

			// Config and mode, the registry's and the subject's.
			if cfg, err := c.GetSchemaConfig(ctx, &srpb.GetSchemaConfigRequest{Name: reg + "/config"}); err != nil ||
				cfg.GetCompatibility() != srpb.SchemaConfig_BACKWARD {
				t.Errorf("the registry's config = %v, %v", cfg, err)
			}
			_, err = c.GetSchemaConfig(ctx, &srpb.GetSchemaConfigRequest{Name: reg + "/config/users-value"})
			mkWant(t, "a subject's config, none set", err, codes.NotFound)
			if cfg, err := c.UpdateSchemaConfig(ctx, &srpb.UpdateSchemaConfigRequest{Name: reg + "/config/users-value",
				Compatibility: srpb.SchemaConfig_NONE.Enum()}); err != nil || cfg.GetCompatibility() != srpb.SchemaConfig_NONE {
				t.Errorf("UpdateSchemaConfig = %v, %v", cfg, err)
			}
			if v3, err := c.CreateVersion(ctx, &srpb.CreateVersionRequest{Parent: subject, Schema: mkUserBad}); err != nil || v3.GetId() != 3 {
				t.Errorf("under NONE, the incompatible schema = %v, %v", v3, err)
			}
			if cfg, err := c.DeleteSchemaConfig(ctx, &srpb.DeleteSchemaConfigRequest{Name: reg + "/config/users-value"}); err != nil ||
				cfg.GetCompatibility() != srpb.SchemaConfig_NONE {
				t.Errorf("DeleteSchemaConfig = %v, %v", cfg, err)
			}
			if m, err := c.GetSchemaMode(ctx, &srpb.GetSchemaModeRequest{Name: reg + "/mode"}); err != nil || m.GetMode() != srpb.SchemaMode_READWRITE {
				t.Errorf("the registry's mode = %v, %v", m, err)
			}
			if m, err := c.UpdateSchemaMode(ctx, &srpb.UpdateSchemaModeRequest{Name: reg + "/mode/users-value", Mode: srpb.SchemaMode_READONLY}); err != nil ||
				m.GetMode() != srpb.SchemaMode_READONLY {
				t.Errorf("UpdateSchemaMode READONLY = %v, %v", m, err)
			}
			_, err = c.CreateVersion(ctx, &srpb.CreateVersionRequest{Parent: subject, Schema: `{"type":"string"}`})
			mkWant(t, "a version of a READONLY subject", err, codes.FailedPrecondition)
			_, err = c.DeleteSchemaMode(ctx, &srpb.DeleteSchemaModeRequest{Name: reg + "/mode/users-value"})
			mkWant(t, "DeleteSchemaMode, which Google does not support", err, codes.Unimplemented)
			if _, err := c.UpdateSchemaMode(ctx, &srpb.UpdateSchemaModeRequest{Name: reg + "/mode/users-value", Mode: srpb.SchemaMode_READWRITE}); err != nil {
				t.Errorf("UpdateSchemaMode READWRITE: %v", err)
			}

			// Protocol Buffers with a reference; JSON refused.
			money := `syntax = "proto3"; package ex; message Money { int64 units = 1; string currency = 2; }`
			if _, err := c.CreateVersion(ctx, &srpb.CreateVersionRequest{Parent: reg + "/subjects/money", Schema: money, SchemaType: srpb.Schema_PROTOBUF.Enum()}); err != nil {
				t.Fatalf("CreateVersion money: %v", err)
			}
			order := `syntax = "proto3"; package ex; import "money.proto"; message Order { string id = 1; Money total = 2; }`
			ord, err := c.CreateVersion(ctx, &srpb.CreateVersionRequest{Parent: reg + "/subjects/orders", Schema: order, SchemaType: srpb.Schema_PROTOBUF.Enum(),
				References: []*srpb.Schema_SchemaReference{{Name: "money.proto", Subject: "money", Version: 1}}})
			if err != nil {
				t.Fatalf("CreateVersion orders with its reference: %v", err)
			}
			if b, err := c.ListReferencedSchemas(ctx, &srpb.ListReferencedSchemasRequest{Parent: reg + "/subjects/money/versions/1"}); err != nil ||
				string(b.GetData()) != fmt.Sprintf("[%d]", ord.GetId()) {
				t.Errorf("ListReferencedSchemas = %s, %v", b.GetData(), err)
			}
			_, err = c.CreateVersion(ctx, &srpb.CreateVersionRequest{Parent: reg + "/subjects/js", Schema: `{"type":"object"}`, SchemaType: srpb.Schema_JSON.Enum()})
			mkWant(t, "a JSON schema", err, codes.InvalidArgument)

			// A subject in a context.
			if v, err := c.CreateVersion(ctx, &srpb.CreateVersionRequest{Parent: reg + "/contexts/teama/subjects/orders-value", Schema: mkUserV1}); err != nil || v.GetId() != 1 {
				t.Errorf("CreateVersion in context teama = %v, %v", v, err)
			}
			if b, err := c.ListContexts(ctx, &srpb.ListContextsRequest{Parent: reg}); err != nil || string(b.GetData()) != `[".",".teama"]` {
				t.Errorf("ListContexts = %s, %v", b.GetData(), err)
			}
			if x, err := c.GetContext(ctx, &srpb.GetContextRequest{Name: reg + "/contexts/teama"}); err != nil || len(x.GetSubjects()) != 1 || x.GetSubjects()[0] != "orders-value" {
				t.Errorf("GetContext teama = %v, %v", x, err)
			}

			// Soft, then hard, deletes.
			_, err = c.DeleteVersion(ctx, &srpb.DeleteVersionRequest{Name: subject + "/versions/3", Permanent: googleapiBool(true)})
			mkWant(t, "a hard delete before the soft one", err, codes.FailedPrecondition)
			if b, err := c.DeleteVersion(ctx, &srpb.DeleteVersionRequest{Name: subject + "/versions/3"}); err != nil || string(b.GetData()) != "3" {
				t.Errorf("DeleteVersion 3 = %s, %v", b.GetData(), err)
			}
			if b, err := c.ListVersions(ctx, &srpb.ListVersionsRequest{Parent: subject, Deleted: googleapiBool(true)}); err != nil || string(b.GetData()) != "[1,2,3]" {
				t.Errorf("ListVersions with the deleted = %s, %v", b.GetData(), err)
			}
			if b, err := c.DeleteSubject(ctx, &srpb.DeleteSubjectRequest{Name: subject}); err != nil || string(b.GetData()) != "[1,2,3]" {
				t.Errorf("DeleteSubject = %s, %v", b.GetData(), err)
			}
			if _, err := c.DeleteSubject(ctx, &srpb.DeleteSubjectRequest{Name: subject, Permanent: googleapiBool(true)}); err != nil {
				t.Errorf("DeleteSubject permanent: %v", err)
			}
			_, err = c.GetVersion(ctx, &srpb.GetVersionRequest{Name: subject + "/versions/1"})
			mkWant(t, "a deleted subject's version", err, codes.NotFound)
			if err := c.DeleteSchemaRegistry(ctx, &srpb.DeleteSchemaRegistryRequest{Name: reg}); err != nil {
				t.Errorf("DeleteSchemaRegistry: %v", err)
			}
			_, err = c.GetSchemaRegistry(ctx, &srpb.GetSchemaRegistryRequest{Name: reg})
			mkWant(t, "a deleted registry", err, codes.NotFound)
		})
	}
}

func googleapiBool(b bool) *bool { return &b }

// mkUser is the Avro record of mkUserV2.
type mkUser struct {
	Name string
	Age  int
}

// mkAvroEncode is u's Avro binary encoding with the schema text.
func mkAvroEncode(text string, u mkUser) ([]byte, error) {
	codec, err := goavro.NewCodec(text)
	if err != nil {
		return nil, err
	}
	return codec.BinaryFromNative(nil, map[string]any{"name": u.Name, "age": int32(u.Age)})
}

// mkAvroDecode decodes b, all of it, into u with the schema text.
func mkAvroDecode(text string, b []byte, u *mkUser) error {
	codec, err := goavro.NewCodec(text)
	if err != nil {
		return err
	}
	native, rest, err := codec.NativeFromBinary(b)
	if err != nil {
		return err
	}
	if len(rest) != 0 {
		return fmt.Errorf("%d bytes after the record", len(rest))
	}
	m, ok := native.(map[string]any)
	if !ok {
		return fmt.Errorf("decoded %T, not a record", native)
	}
	name, ok1 := m["name"].(string)
	age, ok2 := m["age"].(int32)
	if !ok1 || !ok2 || len(m) != 2 {
		return fmt.Errorf("decoded %v, not a User", m)
	}
	*u = mkUser{Name: name, Age: int(age)}
	return nil
}

// TestManagedKafkaSchemaRegistrySerde (#2358 round 6): a Confluent-style
// serializer against the registry's REST API, as Google's quickstart
// configures one (schema.registry.url the registry's name under
// https://managedkafka.googleapis.com/v1/, a bearer token): franz-go's sr
// client registers mkUserV2 under the topic's value subject and looks up
// its ID, compatibility and mode; its Serde writes records in the
// Confluent wire format (magic byte, schema ID, Avro body), produced to a
// cluster's topic through its bootstrap address; a consumer reads them
// back and decodes them with the schema the registry answers for the ID
// in each record.
//
// covers: google.cloud.managedkafka.schemaregistry.v1.ManagedSchemaRegistry/CreateVersion, google.cloud.managedkafka.schemaregistry.v1.ManagedSchemaRegistry/GetSchema, google.cloud.managedkafka.schemaregistry.v1.ManagedSchemaRegistry/ListSchemaVersions, google.cloud.managedkafka.schemaregistry.v1.ManagedSchemaRegistry/CheckCompatibility, google.cloud.managedkafka.schemaregistry.v1.ManagedSchemaRegistry/GetSchemaMode, google.cloud.managedkafka.schemaregistry.v1.ManagedSchemaRegistry/GetSchemaConfig, google.cloud.managedkafka.schemaregistry.v1.ManagedSchemaRegistry/ListSubjects
func TestManagedKafkaSchemaRegistrySerde(t *testing.T) {
	h := New(t)
	addr := h.Endpoint(EnvManagedKafka)
	project := h.Project()
	mech, _, ts := mkOAuth(t)
	tok, err := ts.Token()
	if err != nil {
		t.Fatal(err)
	}
	parent := "projects/" + project + "/locations/us-central1"
	id := fmt.Sprintf("serde_%d", time.Now().UnixNano()%1e6)
	c := mkRegistryClients(t, addr, "")["grpc"]
	if _, err := c.CreateSchemaRegistry(h.Context(), &srpb.CreateSchemaRegistryRequest{Parent: parent, SchemaRegistryId: id}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = c.DeleteSchemaRegistry(context.Background(), &srpb.DeleteSchemaRegistryRequest{Name: parent + "/schemaRegistries/" + id})
	})
	reg, err := sr.NewClient(sr.URLs("http://"+addr+"/v1/"+parent+"/schemaRegistries/"+id), sr.BearerToken(tok.AccessToken))
	if err != nil {
		t.Fatal(err)
	}
	// Its cluster is created under ctx too: 25 s in most runs, 89 s on a
	// slow runner (main run 47631780522, managedkafka 7), past Context's
	// minute at CreateTopic.
	ctx := h.ContextWithin(4 * time.Minute)
	ss, err := reg.CreateSchema(ctx, "orders-value", sr.Schema{Schema: mkUserV2, Type: sr.TypeAvro})
	if err != nil || ss.ID != 1 || ss.Version != 1 || ss.Subject != "orders-value" {
		t.Fatalf("sr CreateSchema = %+v, %v", ss, err)
	}
	if subs, err := reg.Subjects(ctx); err != nil || len(subs) != 1 || subs[0] != "orders-value" {
		t.Errorf("sr Subjects = %v, %v", subs, err)
	}
	if res, err := reg.CheckCompatibility(ctx, "orders-value", -1, sr.Schema{Schema: mkUserBad}); err != nil || res.Is {
		t.Errorf("sr CheckCompatibility of the bad schema = %+v, %v", res, err)
	}
	if res, err := reg.CheckCompatibility(ctx, "orders-value", -1, sr.Schema{Schema: mkUserV2}); err != nil || !res.Is {
		t.Errorf("sr CheckCompatibility of the same schema = %+v, %v", res, err)
	}
	if modes := reg.Mode(ctx); len(modes) != 1 || modes[0].Err != nil || modes[0].Mode != sr.ModeReadWrite {
		t.Errorf("sr Mode = %+v", modes)
	}
	// GET /config answers Google's SchemaConfig, whose field is
	// compatibility, not Confluent's compatibilityLevel.
	var cfg struct {
		Compatibility string `json:"compatibility"`
	}
	if err := reg.Do(ctx, http.MethodGet, "/config", nil, &cfg); err != nil || cfg.Compatibility != "BACKWARD" {
		t.Errorf("sr GET /config = %+v, %v", cfg, err)
	}
	_, err = reg.CreateSchema(ctx, "orders-value", sr.Schema{Schema: mkUserBad, Type: sr.TypeAvro})
	var se *sr.ResponseError
	if !errors.As(err, &se) || se.StatusCode != http.StatusBadRequest {
		t.Errorf("sr CreateSchema of the bad schema = %v; want a 400 (FAILED_PRECONDITION)", err)
	}

	var serde sr.Serde
	serde.Register(ss.ID, mkUser{}, sr.EncodeFn(func(v any) ([]byte, error) { return mkAvroEncode(mkUserV2, v.(mkUser)) }),
		sr.DecodeFn(func(b []byte, v any) error { return mkAvroDecode(mkUserV2, b, v.(*mkUser)) }))

	cluster := mkCreate(t, h, mkClients(t, h)["grpc"], project, fmt.Sprintf("serde-%d", time.Now().UnixNano()%1e6))
	kc := mkKafka(t, h, cluster, mech, kgo.ConsumeTopics("orders"), kgo.ConsumeResetOffset(kgo.NewOffset().AtStart()))
	adm := kadm.NewClient(kc)
	if _, err := adm.CreateTopic(ctx, 1, 3, nil, "orders"); err != nil {
		t.Fatalf("CreateTopic: %v", err)
	}
	for _, u := range []mkUser{{"ada", 36}, {"grace", 45}} {
		b, err := serde.Encode(u)
		if err != nil {
			t.Fatal(err)
		}
		if b[0] != 0 {
			t.Fatalf("the wire format's magic byte = %d", b[0])
		}
		eventually(t, "produce "+u.Name, func() error { return mkProduce(ctx, kc, "orders", string(b)) })
	}
	var got []mkUser
	for len(got) < 2 {
		raw := []byte(mkConsumeOne(t, ctx, kc))
		sid, _, err := serde.DecodeID(raw)
		if err != nil {
			t.Fatal(err)
		}
		// The reader's schema is the one the registry answers for the ID.
		text, err := reg.SchemaTextByID(ctx, sid)
		if err != nil {
			t.Fatalf("sr SchemaTextByID(%d): %v", sid, err)
		}
		var u mkUser
		if err := mkAvroDecode(text, raw[5:], &u); err != nil {
			t.Fatalf("decode with the registry's schema %d: %v", sid, err)
		}
		got = append(got, u)
	}
	if got[0] != (mkUser{"ada", 36}) || got[1] != (mkUser{"grace", 45}) {
		t.Errorf("consumed %+v", got)
	}
}

// TestGcloudManagedKafkaSchemaRegistry (#2358 round 6): gcloud beta
// managed-kafka schema-registries create, list, describe (which reads the
// registry's mode and config) and delete; gcloud alpha's update of the
// registry's compatibility and its subjects describe and update.
//
// covers: google.cloud.managedkafka.schemaregistry.v1.ManagedSchemaRegistry/CreateSchemaRegistry, google.cloud.managedkafka.schemaregistry.v1.ManagedSchemaRegistry/ListSchemaRegistries, google.cloud.managedkafka.schemaregistry.v1.ManagedSchemaRegistry/GetSchemaRegistry, google.cloud.managedkafka.schemaregistry.v1.ManagedSchemaRegistry/GetSchemaMode, google.cloud.managedkafka.schemaregistry.v1.ManagedSchemaRegistry/GetSchemaConfig, google.cloud.managedkafka.schemaregistry.v1.ManagedSchemaRegistry/UpdateSchemaConfig, google.cloud.managedkafka.schemaregistry.v1.ManagedSchemaRegistry/UpdateSchemaMode, google.cloud.managedkafka.schemaregistry.v1.ManagedSchemaRegistry/DeleteSchemaRegistry
func TestGcloudManagedKafkaSchemaRegistry(t *testing.T) {
	h := New(t)
	run, project := gcloudManagedKafka(t, h)
	gc := func(args ...string) string {
		t.Helper()
		out, err := run(args...)
		if err != nil {
			t.Fatalf("gcloud %s: %v\n%s", strings.Join(args, " "), err, out)
		}
		return out
	}
	c := mkRegistryClients(t, h.Endpoint(EnvManagedKafka), "")["grpc"]
	ctx := h.Context()
	id := fmt.Sprintf("gc_reg_%d", time.Now().UnixNano()%1e6)
	loc := "--location=us-central1"
	name := "projects/" + project + "/locations/us-central1/schemaRegistries/" + id
	t.Cleanup(func() { _, _ = run("beta", "managed-kafka", "schema-registries", "delete", id, loc) })
	gc("beta", "managed-kafka", "schema-registries", "create", id, loc)
	if r, err := c.GetSchemaRegistry(ctx, &srpb.GetSchemaRegistryRequest{Name: name}); err != nil || r.GetName() != name {
		t.Fatalf("after create, GetSchemaRegistry = %v, %v", r, err)
	}
	if out := gc("beta", "managed-kafka", "schema-registries", "list", loc, "--format=value(name)"); !strings.Contains(out, id) {
		t.Errorf("list lacks %s:\n%s", id, out)
	}
	// describe prints "Describing schema registry [ID]." on stderr, then
	// the registry with the mode and config it read.
	var desc struct {
		Registry map[string]any `json:"schema_registry"`
	}
	out := gc("beta", "managed-kafka", "schema-registries", "describe", id, loc, "--format=json")
	err := json.Unmarshal([]byte(out[strings.Index(out, "{"):]), &desc)
	if r := desc.Registry; err != nil || r["name"] != name || r["mode"] != "READWRITE" || r["compatibility"] != "BACKWARD" {
		t.Errorf("describe = %s (%v)", out, err)
	}
	if _, err := c.CreateVersion(ctx, &srpb.CreateVersionRequest{Parent: name + "/subjects/users-value", Schema: mkUserV1}); err != nil {
		t.Fatal(err)
	}
	gc("alpha", "managed-kafka", "schema-registries", "update", id, loc, "--compatibility=FULL")
	if cfg, err := c.GetSchemaConfig(ctx, &srpb.GetSchemaConfigRequest{Name: name + "/config"}); err != nil || cfg.GetCompatibility() != srpb.SchemaConfig_FULL {
		t.Errorf("after update --compatibility=FULL, the config = %v, %v", cfg, err)
	}
	gc("alpha", "managed-kafka", "schema-registries", "subjects", "update", "users-value", "--registry="+id, loc, "--mode=READONLY")
	if m, err := c.GetSchemaMode(ctx, &srpb.GetSchemaModeRequest{Name: name + "/mode/users-value"}); err != nil || m.GetMode() != srpb.SchemaMode_READONLY {
		t.Errorf("after subjects update --mode=READONLY, the mode = %v, %v", m, err)
	}
	if out := gc("alpha", "managed-kafka", "schema-registries", "subjects", "describe", "users-value", "--registry="+id, loc, "--format=json"); !strings.Contains(out, "READONLY") {
		t.Errorf("subjects describe:\n%s", out)
	}
	gc("beta", "managed-kafka", "schema-registries", "delete", id, loc)
	_, err = c.GetSchemaRegistry(ctx, &srpb.GetSchemaRegistryRequest{Name: name})
	mkWant(t, "after delete", err, codes.NotFound)
}

// TestIAMEnforcementManagedKafkaSchemaRegistry (#2358 round 6), in the iam
// shard, with the official schema registry client over gRPC and REST and
// a token CloudBurrow minted for a service account of the test's own:
// without a role, GetSchemaRegistry is PERMISSION_DENIED naming
// managedkafka.schemaRegistries.get, over gRPC and as a 403 over JSON, and
// so is Managed Kafka's ListClusters; roles/managedkafka.schemaRegistryViewer
// on the project reads the registry and its subjects but cannot register a
// version (managedkafka.versions.create); roles/managedkafka.schemaRegistryEditor
// can.
//
// covers: google.cloud.managedkafka.schemaregistry.v1.ManagedSchemaRegistry/GetSchemaRegistry, google.cloud.managedkafka.schemaregistry.v1.ManagedSchemaRegistry/ListSubjects, google.cloud.managedkafka.schemaregistry.v1.ManagedSchemaRegistry/CreateVersion, google.cloud.managedkafka.v1.ManagedKafka/ListClusters
// unverified: google.cloud.managedkafka.schemaregistry.v1.ManagedSchemaRegistry/CreateVersion PERMISSION_DENIED: the denial's wording
// Docs re-read 2026-12-02, still unanswered: https://docs.cloud.google.com/managed-service-for-apache-kafka/docs/access-control.
func TestIAMEnforcementManagedKafkaSchemaRegistry(t *testing.T) {
	h := New(t)
	addr := h.Endpoint(EnvManagedKafka)
	h.Endpoint(EnvResourceManager)
	h.Endpoint(EnvMetadata)
	requireIAMEnforcement(t)
	project := iamProject(t, h, "mkiam-")
	p := newIAMPrincipal(t, h, project, "mkiam")
	ctx := h.Context()
	owner := mkRegistryClients(t, addr, "")["grpc"]
	parent := "projects/" + project + "/locations/us-central1"
	reg := parent + "/schemaRegistries/iam_reg"
	if _, err := owner.CreateSchemaRegistry(ctx, &srpb.CreateSchemaRegistryRequest{Parent: parent, SchemaRegistryId: "iam_reg"}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = owner.DeleteSchemaRegistry(context.Background(), &srpb.DeleteSchemaRegistryRequest{Name: reg})
	})
	if _, err := owner.CreateVersion(ctx, &srpb.CreateVersionRequest{Parent: reg + "/subjects/users-value", Schema: mkUserV1}); err != nil {
		t.Fatal(err)
	}
	as := mkRegistryClients(t, addr, p.token)
	denied := func(perm, resource string) string {
		return "Permission '" + perm + "' denied for resource '" + resource + "' (or it may not exist)."
	}
	_, err := as["grpc"].GetSchemaRegistry(ctx, &srpb.GetSchemaRegistryRequest{Name: reg})
	wantDenied(t, "GetSchemaRegistry without a role", err, denied("managedkafka.schemaRegistries.get", reg), "managedkafka.schemaRegistries.get", true)
	_, err = as["rest"].GetSchemaRegistry(ctx, &srpb.GetSchemaRegistryRequest{Name: reg})
	var ge *googleapi.Error
	if !errors.As(err, &ge) || ge.Code != http.StatusForbidden || !strings.Contains(ge.Error(), "managedkafka.schemaRegistries.get") {
		t.Errorf("GetSchemaRegistry over JSON without a role = %v; want 403 naming managedkafka.schemaRegistries.get", err)
	}
	kafka, err := managedkafka.NewClient(ctx, grpcAs(addr, p.token)...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = kafka.Close() })
	_, err = kafka.ListClusters(ctx, &mkpb.ListClustersRequest{Parent: parent}).Next()
	wantDenied(t, "ListClusters without a role", err, denied("managedkafka.clusters.list", parent), "managedkafka.clusters.list", true)

	p.grant("roles/managedkafka.schemaRegistryViewer")
	waitGranted(t, "GetSchemaRegistry as a viewer", func() error {
		_, err := as["grpc"].GetSchemaRegistry(ctx, &srpb.GetSchemaRegistryRequest{Name: reg})
		return err
	})
	for transport, c := range as {
		if b, err := c.ListSubjects(ctx, &srpb.ListSubjectsRequest{Parent: reg}); err != nil || string(b.GetData()) != `["users-value"]` {
			t.Errorf("%s: ListSubjects as a viewer = %s, %v", transport, b.GetData(), err)
		}
	}
	_, err = as["grpc"].CreateVersion(ctx, &srpb.CreateVersionRequest{Parent: reg + "/subjects/users-value", Schema: mkUserV2})
	wantDenied(t, "CreateVersion as a viewer", err, denied("managedkafka.versions.create", reg+"/subjects/users-value"),
		"managedkafka.versions.create", true)
	p.grant("roles/managedkafka.schemaRegistryEditor")
	waitGranted(t, "CreateVersion as an editor", func() error {
		_, err := as["rest"].CreateVersion(ctx, &srpb.CreateVersionRequest{Parent: reg + "/subjects/users-value", Schema: mkUserV2})
		return err
	})
}
