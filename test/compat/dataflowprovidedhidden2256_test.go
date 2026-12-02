//go:build compat

package compat

import (
	"fmt"
	"testing"

	"cloud.google.com/go/bigquery"
	"cloud.google.com/go/dataflow/apiv1beta3/dataflowpb"
	"cloud.google.com/go/datastore"
)

// Google-provided templates Google marks hidden (#2256): their @Template
// is hidden, "hidden from the UI" (DataflowTemplates' Template
// annotation), and Google's templates-maven-plugin stages each at its
// path like any other (TemplatesStageMojo: only the launcher image's
// track tag differs, no-new-use-public-image-latest), so a launch by path
// runs them. Here they are staged at Google's paths too, and the
// console's template list leaves them out (beamrun.ProvidedHidden).

// firestoreBQEnv is a Datastore kind of the project's (default) database
// holding three entities, and a BigQuery table of their names and
// quantities, for the Firestore (Datastore mode) to BigQuery templates.
type firestoreBQEnv struct {
	*providedEnv
	bq    *bigquery.Client
	bqp   string
	kind  string
	ds    string
	table string
}

func newFirestoreBQEnv(t *testing.T, prefix string) *firestoreBQEnv {
	t.Helper()
	e := newProvidedEnv(t, prefix, EnvDatastore, EnvBigQuery)
	bq, bqp := bigqueryClient(t, e.h)
	f := &firestoreBQEnv{providedEnv: e, bq: bq, bqp: bqp, kind: "Fruit" + e.suffix, ds: prefix + "_" + e.suffix}
	f.table = bqp + ":" + f.ds + ".fruit"
	dc := datastoreClient(t, e.h, e.project)
	type fruit struct {
		Name string `datastore:"name"`
		Qty  int64  `datastore:"qty"`
	}
	var keys []*datastore.Key
	var vals []*fruit
	for _, v := range []fruit{{"apple", 3}, {"kiwi", 5}, {"plum", 7}} {
		keys = append(keys, datastore.NameKey(f.kind, v.Name, nil))
		vals = append(vals, &fruit{v.Name, v.Qty})
	}
	if _, err := dc.PutMulti(e.ctx, keys, vals); err != nil {
		t.Fatalf("PutMulti: %v", err)
	}
	if err := bq.Dataset(f.ds).Create(e.ctx, nil); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = bq.Dataset(f.ds).DeleteWithContents(e.ctx) })
	if err := bq.Dataset(f.ds).Table("fruit").Create(e.ctx, &bigquery.TableMetadata{Schema: bigquery.Schema{
		{Name: "name", Type: bigquery.StringFieldType}, {Name: "qty", Type: bigquery.IntegerFieldType}}}); err != nil {
		t.Fatal(err)
	}
	return f
}

func (f *firestoreBQEnv) rows(t *testing.T) string {
	t.Helper()
	return providedRows(t, f.ctx, f.bq, fmt.Sprintf("SELECT name, qty FROM `%s.%s.fruit` ORDER BY name", f.bqp, f.ds))
}

// covers: google.dataflow.v1beta3.FlexTemplatesService/LaunchFlexTemplate
//
// TestDataflowProvidedFirestoreToBigQuery (#2256): Google's hidden
// Firestore_to_BigQuery_Flex (Firestore (Datastore mode) to BigQuery,
// templates/provided/datastore-to-bigquery), launched at Google's path,
// reads a kind with a GQL query through DatastoreIO, runs each entity's
// JSON through a JavaScript UDF and appends the rows to an existing table.
func TestDataflowProvidedFirestoreToBigQuery(t *testing.T) {
	f := newFirestoreBQEnv(t, "fsbq")
	// Hidden from the console, served by path.
	tm, err := f.c.tmpl.GetTemplate(f.ctx, &dataflowpb.GetTemplateRequest{ProjectId: f.project, Location: "us-central1",
		Template: &dataflowpb.GetTemplateRequest_GcsPath{GcsPath: "gs://dataflow-templates-us-central1/latest/flex/Firestore_to_BigQuery_Flex"}})
	if err != nil {
		t.Fatalf("GetTemplate(Firestore_to_BigQuery_Flex): %v", err)
	}
	params := map[string]bool{}
	for _, p := range tm.GetMetadata().GetParameters() {
		params[p.GetName()] = true
	}
	if tm.GetTemplateType() != dataflowpb.GetTemplateResponse_FLEX || !params["firestoreReadGqlQuery"] || !params["outputTableSpec"] {
		t.Errorf("GetTemplate(Firestore_to_BigQuery_Flex) = %v; want a FLEX template with its parameters", tm)
	}
	f.put(t, "udf/udf.js", "function flatten(json) {\n  var p = JSON.parse(json).properties;\n"+
		"  return JSON.stringify({name: p.name.stringValue.toUpperCase(), qty: Number(p.qty.integerValue)});\n}\n")
	id := launchProvidedFlex(t, f.ctx, f.c, f.project, "Firestore_to_BigQuery_Flex", "provided-fs-bq-"+f.suffix, "gs://"+f.bucket+"/tmp",
		map[string]string{"firestoreReadGqlQuery": "SELECT * FROM " + f.kind, "firestoreReadProjectId": f.project,
			"outputTableSpec": f.table, "bigQueryLoadingTemporaryDirectory": "gs://" + f.bucket + "/bqtmp", "createDisposition": "CREATE_NEVER",
			"javascriptTextTransformGcsPath": "gs://" + f.bucket + "/udf/udf.js", "javascriptTextTransformFunctionName": "flatten"})
	f.done(t, "Firestore_to_BigQuery_Flex", id)
	if got := f.rows(t); got != "APPLE=3,KIWI=5,PLUM=7" {
		t.Fatalf("the table holds %q, want APPLE=3,KIWI=5,PLUM=7", got)
	}
}

// covers: google.dataflow.v1beta3.FlexTemplatesService/LaunchFlexTemplate
//
// TestDataflowProvidedXlangFirestoreToBigQuery (#2256): Google's hidden
// Firestore_to_BigQuery_Xlang (Firestore (Datastore mode) to BigQuery with
// Python UDF), launched at Google's path, reads the kind with a GQL query
// and runs each entity's JSON through a Python UDF, in a Python SDK
// harness beside the Java one, before the rows are appended.
func TestDataflowProvidedXlangFirestoreToBigQuery(t *testing.T) {
	f := newFirestoreBQEnv(t, "fsbqx")
	f.put(t, "udf/udf.py", "import json\n\ndef flatten(entity):\n  p = json.loads(entity)['properties']\n"+
		"  return json.dumps({'name': p['name']['stringValue'].upper(), 'qty': int(p['qty']['integerValue'])})\n")
	id := launchProvidedFlex(t, f.ctx, f.c, f.project, "Firestore_to_BigQuery_Xlang", "provided-fs-bq-x-"+f.suffix, "gs://"+f.bucket+"/tmp",
		map[string]string{"firestoreReadGqlQuery": "SELECT * FROM " + f.kind, "firestoreReadProjectId": f.project,
			"outputTableSpec": f.table, "bigQueryLoadingTemporaryDirectory": "gs://" + f.bucket + "/bqtmp", "createDisposition": "CREATE_NEVER",
			"pythonExternalTextTransformGcsPath": "gs://" + f.bucket + "/udf/udf.py", "pythonExternalTextTransformFunctionName": "flatten"})
	f.done(t, "Firestore_to_BigQuery_Xlang", id)
	if got := f.rows(t); got != "APPLE=3,KIWI=5,PLUM=7" {
		t.Fatalf("the table holds %q, want APPLE=3,KIWI=5,PLUM=7", got)
	}
}

// covers: google.dataflow.v1beta3.FlexTemplatesService/LaunchFlexTemplate
//
// TestDataflowProvidedPubSubToBigQueryAuto (#2256): Google's hidden
// PubSub_to_BigQuery_Auto (Pub/Sub to BigQuery Auto), launched at
// Google's path, streams each JSON message of its subscription into an
// existing table, and a message that is not JSON into the dead-letter
// table it names <table>_error_records when outputDeadletterTable is not
// given (its DefaultDLQProvider).
func TestDataflowProvidedPubSubToBigQueryAuto(t *testing.T) {
	_, x, cancel := newXlangStream(t, "psauto")
	defer cancel()
	schema := bigquery.Schema{{Name: "name", Type: bigquery.StringFieldType}, {Name: "age", Type: bigquery.IntegerFieldType}}
	if err := x.bq.Dataset(x.ds).Table("people").Create(x.ctx, &bigquery.TableMetadata{Schema: schema}); err != nil {
		t.Fatal(err)
	}
	topic, sub := x.topicSub("psauto")
	id := x.launch("PubSub_to_BigQuery_Auto", "provided-ps-bq-auto", map[string]string{"inputSubscription": sub,
		"outputTableSpec": x.project + ":" + x.ds + ".people"})
	x.running("PubSub_to_BigQuery_Auto", id)
	published := false
	x.rowsWithin(id, "SELECT DISTINCT name, age FROM `"+x.project+"."+x.ds+".people` ORDER BY name", "Ada=36,Grace=45", func() {
		if !published {
			x.publish(topic, []byte(`{"name": "Ada", "age": 36}`), []byte(`{"name": "Grace", "age": 45}`), []byte(`not json`))
			published = true
		}
	})
	x.rowsWithin(id, "SELECT DISTINCT payloadString, errorMessage != '' FROM `"+x.project+"."+x.ds+".people_error_records`", "not json=true", nil)
	x.cancelJob(id)
}
