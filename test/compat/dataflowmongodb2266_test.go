//go:build compat

package compat

import (
	"context"
	"fmt"
	"net/url"
	"sort"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/dataflow/apiv1beta3/dataflowpb"
	adminpb "cloud.google.com/go/firestore/apiv1/admin/adminpb"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
)

// Google's MongoDB templates (#2266), modules v2/googlecloud-and-mongodb
// and v2/mongodb-to-mongodb, against Firestore with MongoDB
// compatibility. Their guides want a MongoDB "accessible from the
// Dataflow worker machines" (templates/provided/mongodb-to-bigquery, read
// 2026-12-01); a Firestore with MongoDB compatibility database is served
// at UID.LOCATION.firestore.goog:443 over TLS
// (firestore/mongodb-compatibility/docs/connect, read 2026-12-01), which
// the job's workers and launcher dial as on Google: the job's relay
// answers the name and relays to the instance's endpoint. MongoDB's own
// server is SSPL-licensed and is not run.

// mongoDataflowDB is a Firestore with MongoDB compatibility database for
// a job: Local reaches it from the test, URI is the connection string
// Google documents for its host, which the job is given.
type mongoDataflowDB struct {
	ID, Host, URI string
	Local         *mongo.Database
}

// newMongoDataflowDB makes an Enterprise edition database id in project,
// a user credential app-user with roles/datastore.user on it, and
// answers it.
func newMongoDataflowDB(t *testing.T, h *Harness, project, id string) *mongoDataflowDB {
	t.Helper()
	ep, ca := mongoEndpoint(h)
	h.Endpoint(EnvFirestore)
	ctx := h.Context()
	admin := firestoreAdmin(t, h)
	op, err := admin.CreateDatabase(ctx, &adminpb.CreateDatabaseRequest{Parent: "projects/" + project, DatabaseId: id,
		Database: &adminpb.Database{LocationId: "nam5", Type: adminpb.Database_FIRESTORE_NATIVE, DatabaseEdition: adminpb.Database_ENTERPRISE}})
	if err != nil {
		t.Fatalf("CreateDatabase (ENTERPRISE): %v", err)
	}
	db, err := op.Wait(ctx)
	if err != nil {
		t.Fatalf("CreateDatabase's operation: %v", err)
	}
	t.Cleanup(func() {
		if op, err := admin.DeleteDatabase(context.Background(), &adminpb.DeleteDatabaseRequest{Name: db.Name}); err == nil {
			_, _ = op.Wait(context.Background())
		}
	})
	uc, err := admin.CreateUserCreds(authed(t, h, ctx), &adminpb.CreateUserCredsRequest{Parent: db.Name, UserCredsId: "app-user", UserCreds: &adminpb.UserCreds{}})
	if err != nil {
		t.Fatalf("CreateUserCreds: %v", err)
	}
	local := mongoConnect(t, mongoURI("app-user", uc.SecurePassword, ep, id, ca)).Database(id)
	grantUserCreds(t, h, db.Name, "app-user", local, "roles/datastore.user")
	if db.GetUid() == "" || db.GetLocationId() != "nam5" {
		t.Fatalf("the database's uid %q and location %q", db.GetUid(), db.GetLocationId())
	}
	host := db.GetUid() + ".nam5.firestore.goog"
	return &mongoDataflowDB{ID: id, Host: host, Local: local,
		URI: fmt.Sprintf("mongodb://app-user:%s@%s:443/%s?loadBalanced=true&authMechanism=SCRAM-SHA-256&tls=true&retryWrites=false",
			url.PathEscape(uc.SecurePassword), host, id)}
}

// docs answers coll's documents' fields, each document's "k=v" sorted
// and joined with ";", sorted and joined with ",".
func (m *mongoDataflowDB) docs(t *testing.T, ctx context.Context, coll string, fields ...string) string {
	t.Helper()
	cur, err := m.Local.Collection(coll).Find(ctx, bson.D{})
	if err != nil {
		return "find: " + err.Error()
	}
	var all []bson.M
	if err := cur.All(ctx, &all); err != nil {
		return "cursor: " + err.Error()
	}
	var out []string
	for _, d := range all {
		var kv []string
		for _, f := range fields {
			kv = append(kv, fmt.Sprintf("%s=%v", f, d[f]))
		}
		out = append(out, strings.Join(kv, ";"))
	}
	sort.Strings(out)
	return strings.Join(out, ",")
}

// fruitDocs are the documents the tests start from.
var fruitDocs = []any{
	bson.D{{Key: "_id", Value: "apple"}, {Key: "name", Value: "Apple"}, {Key: "qty", Value: int32(3)}},
	bson.D{{Key: "_id", Value: "kiwi"}, {Key: "name", Value: "Kiwi"}, {Key: "qty", Value: int32(5)}},
	bson.D{{Key: "_id", Value: "plum"}, {Key: "name", Value: "Plum"}, {Key: "qty", Value: int32(7)}},
}

// covers: google.dataflow.v1beta3.FlexTemplatesService/LaunchFlexTemplate
//
// TestDataflowProvidedMongoDBToBigQuery (#2266): Google's
// MongoDB_to_BigQuery, launched at Google's path with a Firestore with
// MongoDB compatibility database's connection string (its
// UID.LOCATION.firestore.goog host, SCRAM-SHA-256, TLS), copies a
// collection into BigQuery with userOption FLATTEN: its launcher reads a
// document for the table's columns, and the workers read the collection
// (Beam's MongoDbIO, whose collStats the database answers). Then
// MongoDB_to_BigQuery_CDC writes each change event published to its topic
// as a row of id and source_data (userOption NONE).
func TestDataflowProvidedMongoDBToBigQuery(t *testing.T) {
	h, x, cancel := newXlangStream(t, "mongobq")
	defer cancel()
	m := newMongoDataflowDB(t, h, x.project, "mongo-bq-"+x.suffix)
	if _, err := m.Local.Collection("fruit").InsertMany(x.ctx, fruitDocs); err != nil {
		t.Fatalf("InsertMany: %v", err)
	}
	var stats bson.M
	if err := m.Local.RunCommand(x.ctx, bson.D{{Key: "collStats", Value: "fruit"}}).Decode(&stats); err != nil ||
		fmt.Sprint(stats["count"]) != "3" || fmt.Sprint(stats["size"]) == "0" {
		t.Fatalf("collStats fruit = %v, %v; want count 3 and a size", stats, err)
	}

	id := x.launch("MongoDB_to_BigQuery", "provided-mongo-bq", map[string]string{"mongoDbUri": m.URI, "database": m.ID,
		"collection": "fruit", "userOption": "FLATTEN", "outputTableSpec": x.project + ":" + x.ds + ".fruit"})
	if j := waitDataflowJob(t, x.ctx, x.c, x.project, id, dataflowpb.JobState_JOB_STATE_DONE, dataflowpb.JobState_JOB_STATE_FAILED); j.CurrentState != dataflowpb.JobState_JOB_STATE_DONE {
		t.Fatalf("MongoDB_to_BigQuery's job is %s:\n%s", j.CurrentState, jobMessages(t, x.ctx, x.c, x.project, id))
	}
	sql := fmt.Sprintf("SELECT _id, CONCAT(name, ':', CAST(qty AS STRING)) FROM `%s.%s.fruit` ORDER BY _id", x.project, x.ds)
	if got := providedRows(t, x.ctx, x.bq, sql); got != "apple=Apple:3,kiwi=Kiwi:5,plum=Plum:7" {
		t.Fatalf("%s = %q", sql, got)
	}

	topic, _ := x.topicSub("mongocdc")
	id = x.launch("MongoDB_to_BigQuery_CDC", "provided-mongo-cdc", map[string]string{"mongoDbUri": m.URI, "database": m.ID,
		"collection": "fruit", "userOption": "NONE", "inputTopic": topic, "outputTableSpec": x.project + ":" + x.ds + ".changes"})
	x.running("MongoDB_to_BigQuery_CDC", id)
	sql = fmt.Sprintf("SELECT id, JSON_VALUE(source_data, '$.name') FROM `%s.%s.changes` ORDER BY id", x.project, x.ds)
	x.rowsWithin(id, sql, "fig=Fig,pear=Pear", func() {
		x.publish(topic, []byte(`{"_id": "fig", "name": "Fig", "qty": 2}`), []byte(`{"_id": "pear", "name": "Pear", "qty": 4}`))
	})
	x.cancelJob(id)
}

// covers: google.dataflow.v1beta3.FlexTemplatesService/LaunchFlexTemplate
//
// TestGcloudDataflowProvidedBigQueryToMongoDB (#2266): `gcloud dataflow
// flex-template run` of Google's BigQuery_to_MongoDB, as its guide gives
// it, writes each row of a BigQuery table as a document of a Firestore
// with MongoDB compatibility database's collection.
func TestGcloudDataflowProvidedBigQueryToMongoDB(t *testing.T) {
	e := newProvidedEnv(t, "bqmongo", EnvBigQuery, EnvFirestore)
	bq, bqp := bigqueryClient(t, e.h)
	e.project = bqp
	ds := "bq_mongo_" + e.suffix
	if err := bq.Dataset(ds).Create(e.ctx, nil); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = bq.Dataset(ds).DeleteWithContents(context.Background()) })
	if _, err := bq.Query(fmt.Sprintf("CREATE TABLE `%s.%s.people` AS SELECT 'Ada' AS name, 36 AS age UNION ALL SELECT 'Grace', 45", bqp, ds)).Read(e.ctx); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(time.Minute); ; time.Sleep(2 * time.Second) {
		if md, err := bq.Dataset(ds).Table("people").Metadata(e.ctx); err == nil && md.NumRows == 2 {
			break
		} else if time.Now().After(deadline) {
			t.Fatalf("the table people: %v", err)
		}
	}
	m := newMongoDataflowDB(t, e.h, bqp, "bq-mongo-"+e.suffix)
	gc := gcloudDataflow(t, e.h, bqp)
	out, err := gc("dataflow", "flex-template", "run", "provided-bq-mongo-"+e.suffix, "--region=us-central1",
		"--template-file-gcs-location=gs://dataflow-templates-us-central1/latest/flex/BigQuery_to_MongoDB",
		"--temp-location=gs://"+e.bucket+"/tmp",
		"--parameters=^~^mongoDbUri="+m.URI+"~database="+m.ID+"~collection=people~inputTableSpec="+bqp+":"+ds+".people",
		"--format=value(job.id)")
	if err != nil {
		t.Fatalf("gcloud dataflow flex-template run: %v\n%s", err, out)
	}
	id := strings.TrimSpace(out)
	e.done(t, "BigQuery_to_MongoDB", id)
	if got := m.docs(t, e.ctx, "people", "name", "age"); got != "name=Ada;age=36,name=Grace;age=45" {
		t.Fatalf("the collection people holds %q", got)
	}
}

// covers: google.dataflow.v1beta3.FlexTemplatesService/LaunchFlexTemplate
//
// TestDataflowProvidedPubSubToMongoDB (#2266): Google's
// Cloud_PubSub_to_MongoDB, launched at Google's path, inserts each JSON
// message of its subscription as a document of a Firestore with MongoDB
// compatibility database's collection; Cloud_PubSub_to_MongoDB_Xlang
// inserts each message a Python UDF transforms, run in a Python SDK
// harness beside the Java one, and a message the UDF fails on goes to the
// dead-letter table.
func TestDataflowProvidedPubSubToMongoDB(t *testing.T) {
	h, x, cancel := newXlangStream(t, "psmongo")
	defer cancel()
	m := newMongoDataflowDB(t, h, x.project, "ps-mongo-"+x.suffix)
	topic, sub := x.topicSub("psmongo")
	id := x.launch("Cloud_PubSub_to_MongoDB", "provided-ps-mongo", map[string]string{"inputSubscription": sub, "mongoDBUri": m.URI,
		"database": m.ID, "collection": "fruit", "deadletterTable": x.project + ":" + x.ds + ".dlq", "batchSize": "1"})
	x.running("Cloud_PubSub_to_MongoDB", id)
	x.publish(topic, []byte(`{"name": "apple", "qty": 3}`), []byte(`{"name": "kiwi", "qty": 5}`))
	kafkaWait(t, x.ctx, x.c, x.project, id, "the collection fruit", "name=apple;qty=3,name=kiwi;qty=5", 6*time.Minute,
		func() string { return m.docs(t, x.ctx, "fruit", "name", "qty") })
	x.cancelJob(id)

	x.put("udf/udf.py", pythonJSONUDF)
	topic2, sub2 := x.topicSub("psmongo2")
	id = x.launch("Cloud_PubSub_to_MongoDB_Xlang", "provided-ps-mongo-x", map[string]string{"inputSubscription": sub2, "mongoDBUri": m.URI,
		"database": m.ID, "collection": "loud", "deadletterTable": x.project + ":" + x.ds + ".dlq_x", "batchSize": "1",
		"pythonExternalTextTransformGcsPath": "gs://" + x.bucket + "/udf/udf.py", "pythonExternalTextTransformFunctionName": "transform"})
	x.running("Cloud_PubSub_to_MongoDB_Xlang", id)
	x.publish(topic2, []byte(`{"name": "plum", "qty": 7}`), []byte(`{"name": "boom", "qty": 0}`))
	kafkaWait(t, x.ctx, x.c, x.project, id, "the collection loud", "name=PLUM;qty=7", 6*time.Minute,
		func() string { return m.docs(t, x.ctx, "loud", "name", "qty") })
	x.cancelJob(id)
}

// covers: google.dataflow.v1beta3.FlexTemplatesService/LaunchFlexTemplate
//
// TestGcloudDataflowProvidedMongoDBToMongoDB (#2266): `gcloud dataflow
// flex-template run` of Google's Mongodb_To_Mongodb in its default
// BACKFILL mode copies a collection of one Firestore with MongoDB
// compatibility database into another (one split: a collection of at most
// 5,000 documents, estimatedDocumentCount, is not sampled; its _id type
// probes are covered find queries) and ends DONE. The template runs as a
// streaming job on Dataflow; its backfill read is bounded, so the job ends
// once the read has, and its writes' GroupIntoBatches flushes its last batch
// as the global window expires (@OnWindowExpiration), which the runner's
// stateful stages now do (third_party/apache-beam/PROVENANCE.md).
func TestGcloudDataflowProvidedMongoDBToMongoDB(t *testing.T) {
	e := newProvidedEnv(t, "mongomongo", EnvFirestore)
	src := newMongoDataflowDB(t, e.h, e.project, "mongo-src-"+e.suffix)
	dst := newMongoDataflowDB(t, e.h, e.project, "mongo-dst-"+e.suffix)
	if _, err := src.Local.Collection("fruit").InsertMany(e.ctx, fruitDocs); err != nil {
		t.Fatalf("InsertMany: %v", err)
	}
	gc := gcloudDataflow(t, e.h, e.project)
	out, err := gc("dataflow", "flex-template", "run", "provided-mongo-mongo-"+e.suffix, "--region=us-central1",
		"--template-file-gcs-location=gs://dataflow-templates-us-central1/latest/flex/Mongodb_To_Mongodb",
		"--temp-location=gs://"+e.bucket+"/tmp",
		"--parameters=^~^sourceUri="+src.URI+"~targetUri="+dst.URI+"~sourceDatabase="+src.ID+"~targetDatabase="+dst.ID+
			"~sourceCollection=fruit~targetCollection=fruit_copy",
		"--format=value(job.id)")
	if err != nil {
		t.Fatalf("gcloud dataflow flex-template run: %v\n%s", err, out)
	}
	id := strings.TrimSpace(out)
	cancelOnFailure(t, e.c, e.project, id)
	e.done(t, "Mongodb_To_Mongodb", id)
	if got := dst.docs(t, e.ctx, "fruit_copy", "_id", "name", "qty"); got != "_id=apple;name=Apple;qty=3,_id=kiwi;name=Kiwi;qty=5,_id=plum;name=Plum;qty=7" {
		t.Fatalf("the target's fruit_copy holds %q:\n%s", got, jobMessages(t, e.ctx, e.c, e.project, id))
	}
}
