//go:build compat

package compat

import (
	"testing"

	"cloud.google.com/go/bigquery"
)

// covers: google.dataflow.v1beta3.FlexTemplatesService/LaunchFlexTemplate
//
// TestDataflowProvidedPubSubCDCToBigQuery (#2256): Google's hidden
// PubSub_CDC_to_BigQuery (Pub/Sub CDC to BigQuery), launched at Google's
// path, streams each JSON change record of its subscription into the
// table its outputTableNameTemplate names from the record's own field
// ({_metadata_table}), with BigQuery streaming inserts, and, with
// autoMapTables (its default), first adds to the table each column a
// record has and the table does not (its BigQueryMapper). A template in
// the table's name needs outputDeadletterTable, which the template's
// default (<outputTableNameTemplate>_error_records) is not then.
func TestDataflowProvidedPubSubCDCToBigQuery(t *testing.T) {
	_, x, cancel := newXlangStream(t, "pscdc")
	defer cancel()
	for _, tbl := range []string{"people", "pets"} {
		if err := x.bq.Dataset(x.ds).Table(tbl).Create(x.ctx, &bigquery.TableMetadata{Schema: bigquery.Schema{
			{Name: "name", Type: bigquery.StringFieldType}}}); err != nil {
			t.Fatal(err)
		}
	}
	topic, sub := x.topicSub("pscdc")
	id := x.launch("PubSub_CDC_to_BigQuery", "provided-ps-cdc", map[string]string{"inputSubscription": sub,
		"outputDatasetTemplate": x.ds, "outputTableNameTemplate": "{_metadata_table}",
		"outputDeadletterTable": x.project + ":" + x.ds + ".cdc_errors"})
	x.running("PubSub_CDC_to_BigQuery", id)
	published := false
	x.rowsWithin(id, "SELECT name, age FROM `"+x.project+"."+x.ds+".people` ORDER BY name", "Ada=36,Grace=45", func() {
		if !published {
			x.publish(topic, []byte(`{"_metadata_table": "people", "name": "Ada", "age": 36}`),
				[]byte(`{"_metadata_table": "people", "name": "Grace", "age": 45}`),
				[]byte(`{"_metadata_table": "pets", "name": "Rex"}`))
			published = true
		}
	})
	x.rowsWithin(id, "SELECT name, 1 FROM `"+x.project+"."+x.ds+".pets`", "Rex=1", nil)
	x.cancelJob(id)
}
