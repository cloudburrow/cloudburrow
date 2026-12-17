//go:build compat

package compat

import (
	"context"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/dataflow/apiv1beta3/dataflowpb"
	dlp "cloud.google.com/go/dlp/apiv2"
	dlppb "cloud.google.com/go/dlp/apiv2/dlppb"
)

// dlpTokenizeTemplates creates, in project, the de-identification template
// the Data Masking/Tokenization templates name (a crypto hash of name and
// card masked to its last four digits; every other column's email
// addresses replaced by their infoType) and an inspection template of
// email addresses, and answers their names.
func dlpTokenizeTemplates(t *testing.T, ctx context.Context, h *Harness, project string) (deid, inspect string) {
	t.Helper()
	c, err := dlp.NewClient(ctx, rmOptionsAt(h.Endpoint(EnvResourceManager))...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	parent := "projects/" + project
	key := &dlppb.CryptoKey{Source: &dlppb.CryptoKey_Unwrapped{Unwrapped: &dlppb.UnwrappedCryptoKey{Key: []byte("0123456789abcdef0123456789abcdef")}}}
	cfg := &dlppb.DeidentifyConfig{Transformation: &dlppb.DeidentifyConfig_RecordTransformations{RecordTransformations: &dlppb.RecordTransformations{
		FieldTransformations: []*dlppb.FieldTransformation{
			{Fields: []*dlppb.FieldId{{Name: "name"}}, Transformation: &dlppb.FieldTransformation_PrimitiveTransformation{PrimitiveTransformation: &dlppb.PrimitiveTransformation{
				Transformation: &dlppb.PrimitiveTransformation_CryptoHashConfig{CryptoHashConfig: &dlppb.CryptoHashConfig{CryptoKey: key}}}}},
			{Fields: []*dlppb.FieldId{{Name: "card"}}, Transformation: &dlppb.FieldTransformation_PrimitiveTransformation{PrimitiveTransformation: &dlppb.PrimitiveTransformation{
				Transformation: &dlppb.PrimitiveTransformation_CharacterMaskConfig{CharacterMaskConfig: &dlppb.CharacterMaskConfig{NumberToMask: -4,
					CharactersToIgnore: []*dlppb.CharsToIgnore{{Characters: &dlppb.CharsToIgnore_CharactersToSkip{CharactersToSkip: "-"}}}}}}}},
			{Fields: []*dlppb.FieldId{{Name: "notes"}}, Transformation: &dlppb.FieldTransformation_InfoTypeTransformations{InfoTypeTransformations: &dlppb.InfoTypeTransformations{
				Transformations: []*dlppb.InfoTypeTransformations_InfoTypeTransformation{{PrimitiveTransformation: dlpReplaceWithInfoType()}}}}},
		}}}}
	d, err := c.CreateDeidentifyTemplate(ctx, &dlppb.CreateDeidentifyTemplateRequest{Parent: parent, DeidentifyTemplate: &dlppb.DeidentifyTemplate{
		DisplayName: "tokenize", DeidentifyConfig: cfg}})
	if err != nil {
		t.Fatalf("CreateDeidentifyTemplate: %v", err)
	}
	i, err := c.CreateInspectTemplate(ctx, &dlppb.CreateInspectTemplateRequest{Parent: parent, InspectTemplate: &dlppb.InspectTemplate{
		DisplayName: "emails", InspectConfig: &dlppb.InspectConfig{InfoTypes: []*dlppb.InfoType{{Name: "EMAIL_ADDRESS"}}}}})
	if err != nil {
		t.Fatalf("CreateInspectTemplate: %v", err)
	}
	t.Cleanup(func() {
		_ = c.DeleteDeidentifyTemplate(context.Background(), &dlppb.DeleteDeidentifyTemplateRequest{Name: d.GetName()})
		_ = c.DeleteInspectTemplate(context.Background(), &dlppb.DeleteInspectTemplateRequest{Name: i.GetName()})
	})
	return d.GetName(), i.GetName()
}

// dlpPeopleCSV is the file both tests drop; its table is "people". It is
// one batch (batchSize 100, the default): the templates' CSVReader counts
// rows in a field of the DoFn that is never reset (lineCount, at
// 2026-11-18-00_RC00), so once an instance has read batchSize rows, the
// later batches it reads are empty, on Google as here; a test of several
// batches would test that bug.
const dlpPeopleCSV = "name,card,notes\nAda,4111-1111-1111-1111,write to ada@example.com\nGrace,5555-5555-5555-4444,no contact\n"

// dlpTokenized reads the people table back as "card=notes" rows, and
// checks every name is a 44-character hash, not the name.
func dlpTokenized(t *testing.T, e *providedEnv, project, ds string) func() string {
	bq, _ := bigqueryClient(t, e.h)
	return func() string {
		got := providedRows(t, e.ctx, bq, "SELECT card, notes FROM `"+project+"."+ds+".people` ORDER BY card")
		names := providedRows(t, e.ctx, bq, "SELECT LENGTH(name), name IN ('Ada', 'Grace') FROM `"+project+"."+ds+".people`")
		if names != "44=false,44=false" {
			return got + " (names " + names + ")"
		}
		return got
	}
}

const dlpWant = "****-****-****-1111=write to [EMAIL_ADDRESS],****-****-****-4444=no contact"

// covers: google.dataflow.v1beta3.FlexTemplatesService/LaunchFlexTemplate, google.privacy.dlp.v2.DlpService/DeidentifyContent
//
// TestDataflowProvidedDLPTextToBigQuery (#2571): Google's
// Stream_DLP_GCS_Text_to_BigQuery_Flex (module
// v2/googlecloud-to-googlecloud, templates/provided/dlp-text-to-bigquery),
// launched through LaunchFlexTemplate at Google's path, watches a file
// pattern, sends each new CSV file's rows in batches, as a table with the
// header's columns, to the DLP API's deidentifyContent with the
// de-identification and inspection templates it is given (its workers'
// DlpServiceClient dials dlp.googleapis.com:443, which the job's relay
// answers with the instance's DLP API on the Resource Manager port), and
// writes the de-identified rows to a table of the dataset named after the
// file, every column a STRING.
func TestDataflowProvidedDLPTextToBigQuery(t *testing.T) {
	e := newProvidedEnv(t, "dataflow-prov-dlp", EnvBigQuery, EnvResourceManager)
	bq, project := bigqueryClient(t, e.h)
	e.project = project
	ds := "provided_dlp_" + e.suffix
	if err := bq.Dataset(ds).Create(e.ctx, nil); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = bq.Dataset(ds).DeleteWithContents(context.Background()) })
	deid, inspect := dlpTokenizeTemplates(t, e.ctx, e.h, project)
	id := launchProvidedFlex(t, e.ctx, e.c, project, "Stream_DLP_GCS_Text_to_BigQuery_Flex", "provided-dlp-"+e.suffix, "gs://"+e.bucket+"/tmp",
		map[string]string{"inputFilePattern": "gs://" + e.bucket + "/in/*.csv", "deidentifyTemplateName": deid, "inspectTemplateName": inspect,
			"batchSize": "100", "datasetName": ds, "dlpProjectId": project})
	cancelOnFailure(t, e.c, project, id)
	streamingRunning(t, e.ctx, e.c, project, "Stream_DLP_GCS_Text_to_BigQuery_Flex", id)
	e.put(t, "in/people.csv", dlpPeopleCSV)
	kafkaWait(t, e.ctx, e.c, project, id, "the people table", dlpWant, 6*time.Minute, dlpTokenized(t, e, project, ds))
	endJob(t, e.ctx, e.c, project, id, dataflowpb.JobState_JOB_STATE_CANCELLED)
}

// covers: google.dataflow.v1beta3.TemplatesService/LaunchTemplate, google.privacy.dlp.v2.DlpService/DeidentifyContent
//
// TestDataflowProvidedDLPTextToBigQueryClassic (#2571): Google's classic
// Stream_DLP_GCS_Text_to_BigQuery (v1 module; hidden in Google's console,
// as here, but launchable at its path) does the same, with its parameters
// as ValueProviders.
func TestDataflowProvidedDLPTextToBigQueryClassic(t *testing.T) {
	e := newProvidedEnv(t, "dataflow-prov-dlpc", EnvBigQuery, EnvResourceManager)
	bq, project := bigqueryClient(t, e.h)
	e.project = project
	ds := "provided_dlpc_" + e.suffix
	if err := bq.Dataset(ds).Create(e.ctx, nil); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = bq.Dataset(ds).DeleteWithContents(context.Background()) })
	deid, inspect := dlpTokenizeTemplates(t, e.ctx, e.h, project)
	id := e.launch(t, "Stream_DLP_GCS_Text_to_BigQuery", "provided-dlpc", map[string]string{
		"inputFilePattern": "gs://" + e.bucket + "/in/*.csv", "deidentifyTemplateName": deid, "inspectTemplateName": inspect,
		"batchSize": "100", "datasetName": ds, "dlpProjectId": project})
	cancelOnFailure(t, e.c, project, id)
	classicStreaming(t, e, "Stream_DLP_GCS_Text_to_BigQuery", id)
	e.put(t, "in/people.csv", dlpPeopleCSV)
	kafkaWait(t, e.ctx, e.c, project, id, "the people table", dlpWant, 6*time.Minute, dlpTokenized(t, e, project, ds))
	if !strings.HasPrefix(deid, "projects/"+project+"/deidentifyTemplates/") {
		t.Errorf("template %s", deid)
	}
	endJob(t, e.ctx, e.c, project, id, dataflowpb.JobState_JOB_STATE_CANCELLED)
}
