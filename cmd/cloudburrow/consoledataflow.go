package main

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"cloud.google.com/go/dataflow/apiv1beta3/dataflowpb"
	loggingpb "cloud.google.com/go/logging/apiv2/loggingpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/cloudburrow/cloudburrow/internal/console"
	"github.com/cloudburrow/cloudburrow/internal/service/dataflow"
)

// The console's Dataflow pages (#2215), as Google's: the Jobs list (name,
// type, end time, elapsed time, start time, status, SDK version, job ID,
// region), Create job from template, and a job's page with its Job info
// beside the Job graph, Execution details, Job metrics, Autoscaling, Job
// logs and Worker logs (the job's dataflow_step entries in Cloud
// Logging), and Stop (Cancel, or Drain for a streaming job). Console names
// are REGION/JOB_ID.

const dataflowNotStarted = "Dataflow has not started"

var dataflowJobNameRE = regexp.MustCompile(`^[a-z]([a-z0-9\-]*[a-z0-9])?$`)

type dataflowProvider struct {
	svc     *dataflowService
	logging *loggingService
}

func (dataflowProvider) ID() string    { return "dataflow" }
func (dataflowProvider) Title() string { return "Jobs" }

func (p dataflowProvider) api() (*dataflow.Server, error) {
	if s := p.svc.API(); s != nil {
		return s, nil
	}
	return nil, errors.New(dataflowNotStarted)
}

// dataflowState is Google's word for a job state: "Running", "Cancelled".
func dataflowState(st dataflowpb.JobState) string {
	s := strings.TrimPrefix(st.String(), "JOB_STATE_")
	if s == "UNKNOWN" || s == "" {
		return "Not started"
	}
	return strings.ToUpper(s[:1]) + strings.ToLower(strings.ReplaceAll(s[1:], "_", " "))
}

func dataflowType(t dataflowpb.JobType) string {
	switch t {
	case dataflowpb.JobType_JOB_TYPE_STREAMING:
		return "Streaming"
	case dataflowpb.JobType_JOB_TYPE_BATCH:
		return "Batch"
	}
	return "—"
}

func dataflowTerminal(st dataflowpb.JobState) bool {
	switch st {
	case dataflowpb.JobState_JOB_STATE_DONE, dataflowpb.JobState_JOB_STATE_FAILED, dataflowpb.JobState_JOB_STATE_CANCELLED,
		dataflowpb.JobState_JOB_STATE_UPDATED, dataflowpb.JobState_JOB_STATE_DRAINED:
		return true
	}
	return false
}

// dataflowElapsed is the time from the job's start to its end, or to now
// while it runs, as "1 hr 2 min 3 sec".
func dataflowElapsed(j *dataflowpb.Job, now time.Time) string {
	start := j.GetStartTime()
	if start == nil {
		start = j.GetCreateTime()
	}
	if start == nil {
		return "—"
	}
	end := now
	if dataflowTerminal(j.GetCurrentState()) && j.GetCurrentStateTime() != nil {
		end = j.GetCurrentStateTime().AsTime()
	}
	d := end.Sub(start.AsTime()).Round(time.Second)
	if d < 0 {
		d = 0
	}
	h, m, sec := int(d.Hours()), int(d.Minutes())%60, int(d.Seconds())%60
	switch {
	case h > 0:
		return fmt.Sprintf("%d hr %d min %d sec", h, m, sec)
	case m > 0:
		return fmt.Sprintf("%d min %d sec", m, sec)
	}
	return fmt.Sprintf("%d sec", sec)
}

func dataflowEnd(j *dataflowpb.Job) string {
	if dataflowTerminal(j.GetCurrentState()) {
		return kmsTime(j.GetCurrentStateTime())
	}
	return "—"
}

func dataflowSDK(j *dataflowpb.Job) string {
	v := j.GetJobMetadata().GetSdkVersion()
	if v.GetVersion() == "" {
		return "—"
	}
	if v.GetVersionDisplayName() != "" {
		return v.GetVersionDisplayName() + " " + v.GetVersion()
	}
	return v.GetVersion()
}

func (p dataflowProvider) List(_ context.Context, project string) (console.Listing, error) {
	s, err := p.api()
	if err != nil {
		return console.Listing{}, err
	}
	l := console.Listing{Columns: []string{"Type", "End time", "Elapsed time", "Start time", "Status", "SDK version", "Job ID", "Region"},
		NameColumn: "Name", Noun: "jobs"}
	if project == "" {
		l.Prompt = "Dataflow lists jobs per project. Choose one in the toolbar."
		return l, nil
	}
	now := time.Now()
	for _, j := range s.Jobs(project) {
		st := dataflowState(j.GetCurrentState())
		l.Items = append(l.Items, console.Resource{Name: j.GetName(), Status: st, Opens: []string{j.GetLocation() + "/" + j.GetId()},
			Fields: map[string]string{"Type": dataflowType(j.GetType()), "End time": dataflowEnd(j), "Elapsed time": dataflowElapsed(j, now),
				"Start time": kmsTime(j.GetCreateTime()), "Status": st, "SDK version": dataflowSDK(j), "Job ID": j.GetId(), "Region": j.GetLocation()}})
	}
	l.Total = len(l.Items)
	return l, nil
}

// CreateForm is Google's Create job from template page, for a classic
// template in Cloud Storage (Custom Template).
func (dataflowProvider) CreateForm() (string, []console.Field) {
	return "Create job from template", []console.Field{
		{Name: "jobName", Label: "Job name", Type: "text", Required: true, Pattern: dataflowJobNameRE.String(),
			Help: "Lowercase letters, digits and dashes, starting with a letter and ending with a letter or digit. It must be unique among the project's running jobs."},
		{Name: "region", Label: "Regional endpoint", Type: "text", Required: true, Default: dataflow.DefaultLocation,
			Help: "The region the job runs in and its metadata is kept."},
		{Name: "template", Label: "Dataflow template", Type: "select", Default: "custom",
			Options: []string{"custom", "flex/Yaml_Template", "Bulk_Compress_GCS_Files", "Bulk_Decompress_GCS_Files", "Spanner_to_GCS_Text",
				"Cloud_Spanner_to_GCS_Avro", "GCS_Avro_to_Cloud_Spanner", "GCS_Text_to_Cloud_Spanner", "Cloud_BigQuery_to_GCS_TensorFlow_Records",
				"flex/GCS_Text_to_BigQuery_Flex", "flex/PubSub_to_BigQuery_Flex", "flex/Cloud_PubSub_to_GCS_Text_Flex",
				"Jdbc_to_BigQuery", "flex/Jdbc_to_BigQuery_Flex", "flex/Jdbc_to_PubSub", "flex/Pubsub_to_Jdbc", "flex/BigQuery_to_Parquet",
				"flex/File_Format_Conversion", "flex/Cloud_Spanner_to_BigQuery_Flex", "flex/BigQuery_to_Bigtable",
				"flex/Cloud_PubSub_to_Avro_Flex", "flex/PubSub_Avro_to_BigQuery", "flex/PubSub_Proto_to_BigQuery_Flex",
				"flex/Stream_GCS_Text_to_BigQuery_Flex", "flex/MySQL_to_BigQuery", "flex/PostgreSQL_to_BigQuery", "flex/Streaming_Data_Generator",
				"flex/Spanner_Change_Streams_to_BigQuery", "flex/Spanner_Change_Streams_to_Google_Cloud_Storage", "flex/Spanner_Change_Streams_to_PubSub",
				"flex/Bigtable_Change_Streams_to_BigQuery", "flex/Bigtable_Change_Streams_to_Google_Cloud_Storage", "flex/Bigtable_Change_Streams_to_PubSub",
				"flex/Bigtable_Change_Streams_to_Vector_Search",
				"flex/Cloud_PubSub_to_Redis", "flex/Dataplex_File_Format_Conversion", "flex/Dataplex_JDBC_Ingestion", "flex/Kafka_to_BigQuery_Flex", "flex/Kafka_to_Gcs_Flex", "flex/Kafka_to_Kafka", "flex/Jms_to_PubSub", "flex/Mqtt_to_PubSub", "flex/GCS_Text_to_BigQuery_Xlang",
				"flex/PubSub_to_BigQuery_Xlang", "flex/PubSub_Proto_to_BigQuery_Xlang", "flex/Stream_GCS_Text_to_BigQuery_Xlang", "flex/Cloud_Firestore_to_Firestore",
				"flex/Stream_DLP_GCS_Text_to_BigQuery_Flex",
				"flex/GCS_to_Elasticsearch", "flex/BigQuery_to_Elasticsearch", "flex/PubSub_to_Elasticsearch_Flex", "flex/GCS_to_Elasticsearch_Xlang",
				"flex/BigQuery_to_Elasticsearch_Xlang", "flex/PubSub_to_Elasticsearch_Xlang",
				"flex/MongoDB_to_BigQuery", "flex/MongoDB_to_BigQuery_CDC", "flex/BigQuery_to_MongoDB", "flex/Cloud_PubSub_to_MongoDB",
				"flex/Cloud_PubSub_to_MongoDB_Xlang", "flex/Mongodb_To_Mongodb", "flex/BigQuery_to_ClickHouse", "flex/PubSub_to_ClickHouse", "flex/Sourcedb_to_Spanner_Flex", "flex/Spanner_to_SourceDb", "flex/Avro_to_Spanner_Data_Validator",
				"flex/Bigtable_Change_Streams_to_HBase", "flex/Managed_IO_to_Managed_IO", "flex/Cdc_Data_Generator",
				"flex/Kafka_to_BigQuery_Yaml", "flex/Kafka_To_Bigtable_Yaml", "flex/Kafka_To_Spanner_Yaml", "flex/MySQL_To_BigQuery_Yaml", "flex/PostgreSQL_to_BigQuery_Yaml",
				"flex/PubSub_To_Spanner_Yaml", "flex/PubSub_To_Bigtable_Yaml", "flex/PubSub_Subscription_To_BigQuery_Yaml", "flex/PubSub_Topic_To_BigQuery_Yaml",
				"flex/PubSub_Subscription_to_PubSub_Topic_Yaml", "flex/GCS_Text_to_BigQuery_Yaml", "flex/GCS_CSV_to_BigQuery_Yaml", "flex/Word_Count_Yaml",
				"flex/PubSub_To_Iceberg_Yaml", "flex/Iceberg_To_Bigtable_Yaml",
				"flex/Kafka_To_Iceberg_Yaml", "flex/MySQL_To_Iceberg_Yaml", "flex/PostgreSQL_To_Iceberg_Yaml", "flex/Iceberg_To_MySql_Yaml", "flex/Iceberg_To_PostgreSQL_Yaml",
				"flex/Iceberg_To_AlloyDB_Yaml",
				"GCS_CSV_to_BigQuery", "Stream_GCS_Text_to_BigQuery", "Stream_GCS_Text_to_Cloud_PubSub", "Cloud_PubSub_to_Cloud_PubSub", "Cloud_PubSub_to_Avro",
				"Datastore_to_GCS_Text", "Firestore_to_GCS_Text", "GCS_Text_to_Datastore", "GCS_Text_to_Firestore", "Datastore_to_Datastore_Delete",
				"Firestore_to_Firestore_Delete", "Cloud_Bigtable_to_GCS_Avro", "Cloud_Bigtable_to_GCS_Json", "Cloud_Bigtable_to_GCS_Parquet",
				"GCS_Avro_to_Cloud_Bigtable", "Cloud_Bigtable_to_GCS_SequenceFile", "GCS_SequenceFile_to_Cloud_Bigtable",
				"Cloud_Spanner_vectors_to_Cloud_Storage", "Cloud_Bigtable_to_Vector_Embeddings",
				"Cassandra_To_Cloud_Bigtable", "GCS_Text_to_Cloud_PubSub", "Cloud_PubSub_to_GCS_Text", "PubSub_Subscription_to_BigQuery", "PubSub_to_BigQuery",
				"GCS_Text_to_BigQuery", "Word_Count"},
			OptionLabels: map[string]string{"custom": "Custom Template", "PubSub_Subscription_to_BigQuery": "Pub/Sub Subscription to BigQuery",
				"PubSub_to_BigQuery": "Pub/Sub Topic to BigQuery", "GCS_Text_to_BigQuery": "Text Files on Cloud Storage to BigQuery",
				"Word_Count": "Word Count", "Bulk_Compress_GCS_Files": "Bulk Compress Files on Cloud Storage",
				"Bulk_Decompress_GCS_Files":                            "Bulk Decompress Files on Cloud Storage",
				"Spanner_to_GCS_Text":                                  "Cloud Spanner to Text Files on Cloud Storage",
				"GCS_Text_to_Cloud_PubSub":                             "Cloud Storage Text File to Pub/Sub (Batch)",
				"Cloud_PubSub_to_GCS_Text":                             "Pub/Sub to Text Files on Cloud Storage",
				"Cloud_Spanner_to_GCS_Avro":                            "Cloud Spanner to Avro Files on Cloud Storage",
				"GCS_Avro_to_Cloud_Spanner":                            "Avro Files on Cloud Storage to Cloud Spanner",
				"GCS_Text_to_Cloud_Spanner":                            "Text Files on Cloud Storage to Cloud Spanner",
				"Cloud_BigQuery_to_GCS_TensorFlow_Records":             "BigQuery to TensorFlow Records",
				"flex/GCS_Text_to_BigQuery_Flex":                       "Text Files on Cloud Storage to BigQuery with BigQuery Storage API support",
				"flex/PubSub_to_BigQuery_Flex":                         "Pub/Sub to BigQuery",
				"flex/Cloud_PubSub_to_GCS_Text_Flex":                   "Pub/Sub Subscription or Topic to Text Files on Cloud Storage",
				"Jdbc_to_BigQuery":                                     "JDBC to BigQuery (Legacy)",
				"flex/Jdbc_to_BigQuery_Flex":                           "JDBC to BigQuery with BigQuery Storage API support",
				"flex/Jdbc_to_PubSub":                                  "JDBC to Pub/Sub",
				"flex/Pubsub_to_Jdbc":                                  "Pub/Sub to JDBC",
				"flex/BigQuery_to_Parquet":                             "BigQuery export to Parquet (via Storage API)",
				"flex/File_Format_Conversion":                          "Convert file formats between Avro, Parquet & CSV",
				"flex/Cloud_Spanner_to_BigQuery_Flex":                  "Spanner to BigQuery",
				"flex/Yaml_Template":                                   "YAML",
				"flex/BigQuery_to_Bigtable":                            "BigQuery to Bigtable",
				"flex/Cloud_PubSub_to_Avro_Flex":                       "Pub/Sub to Avro Files on Cloud Storage",
				"flex/PubSub_Avro_to_BigQuery":                         "Pub/Sub Avro to BigQuery",
				"flex/PubSub_Proto_to_BigQuery_Flex":                   "Pub/Sub Proto to BigQuery",
				"flex/Stream_GCS_Text_to_BigQuery_Flex":                "Cloud Storage Text to BigQuery (Stream)",
				"flex/MySQL_to_BigQuery":                               "MySQL to BigQuery",
				"flex/PostgreSQL_to_BigQuery":                          "PostgreSQL to BigQuery",
				"flex/Streaming_Data_Generator":                        "Streaming Data Generator",
				"flex/Spanner_Change_Streams_to_BigQuery":              "Cloud Spanner change streams to BigQuery",
				"flex/Spanner_Change_Streams_to_Google_Cloud_Storage":  "Cloud Spanner change streams to Cloud Storage",
				"flex/Spanner_Change_Streams_to_PubSub":                "Cloud Spanner change streams to Pub/Sub",
				"flex/Bigtable_Change_Streams_to_BigQuery":             "Cloud Bigtable change streams to BigQuery",
				"flex/Bigtable_Change_Streams_to_Google_Cloud_Storage": "Cloud Bigtable change streams to Cloud Storage",
				"flex/Bigtable_Change_Streams_to_PubSub":               "Cloud Bigtable change streams to Pub/Sub",
				"flex/Bigtable_Change_Streams_to_Vector_Search":        "Bigtable Change Streams to Vector Search",
				"flex/Cloud_PubSub_to_Redis":                           "Pub/Sub to Redis",
				"flex/Dataplex_File_Format_Conversion":                 "Dataplex: Convert Cloud Storage File Format",
				"flex/Dataplex_JDBC_Ingestion":                         "Dataplex JDBC Ingestion",
				"flex/Kafka_to_BigQuery_Flex":                          "Kafka to BigQuery",
				"flex/Kafka_to_Gcs_Flex":                               "Kafka to Cloud Storage",
				"flex/Kafka_to_Kafka":                                  "Kafka to Kafka",
				"flex/Jms_to_PubSub":                                   "JMS to Pub/Sub",
				"flex/Mqtt_to_PubSub":                                  "MQTT to Pub/Sub",
				"flex/GCS_Text_to_BigQuery_Xlang":                      "Text Files on Cloud Storage to BigQuery with BigQuery Storage API & Python UDF support",
				"flex/PubSub_to_BigQuery_Xlang":                        "Pub/Sub to BigQuery with Python UDFs",
				"flex/PubSub_Proto_to_BigQuery_Xlang":                  "Pub/Sub Proto to BigQuery with Python UDF",
				"flex/Stream_GCS_Text_to_BigQuery_Xlang":               "Cloud Storage Text to BigQuery (Stream) with Python UDF",
				"flex/Cloud_Firestore_to_Firestore":                    "Firestore to Firestore",
				"flex/Stream_DLP_GCS_Text_to_BigQuery_Flex":            "Data Masking/Tokenization from Cloud Storage to BigQuery (using Cloud DLP) with BQ Storage Write API support",
				"flex/GCS_to_Elasticsearch":                            "Cloud Storage to Elasticsearch",
				"flex/BigQuery_to_Elasticsearch":                       "BigQuery to Elasticsearch",
				"flex/PubSub_to_Elasticsearch_Flex":                    "Pub/Sub to Elasticsearch",
				"flex/GCS_to_Elasticsearch_Xlang":                      "Cloud Storage to Elasticsearch with Python UDFs",
				"flex/BigQuery_to_Elasticsearch_Xlang":                 "BigQuery to Elasticsearch with Python UDFs",
				"flex/PubSub_to_Elasticsearch_Xlang":                   "Pub/Sub to Elasticsearch With Python UDFs",
				"flex/MongoDB_to_BigQuery":                             "MongoDB to BigQuery",
				"flex/MongoDB_to_BigQuery_CDC":                         "MongoDB (CDC) to BigQuery",
				"flex/BigQuery_to_MongoDB":                             "BigQuery to MongoDB",
				"flex/Cloud_PubSub_to_MongoDB":                         "Pub/Sub to MongoDB",
				"flex/Cloud_PubSub_to_MongoDB_Xlang":                   "Pub/Sub to MongoDB with Python UDFs",
				"flex/Mongodb_To_Mongodb":                              "MongoDB to MongoDB",
				"flex/BigQuery_to_ClickHouse":                          "BigQuery to ClickHouse",
				"flex/PubSub_to_ClickHouse":                            "Pub/Sub to ClickHouse",
				"flex/Sourcedb_to_Spanner_Flex":                        "Sourcedb to Spanner",
				"flex/Spanner_to_SourceDb":                             "Spanner Change Streams to Source Database",
				"flex/Avro_to_Spanner_Data_Validator":                  "Cloud Storage Avro files to Spanner Data Validation",
				"flex/Bigtable_Change_Streams_to_HBase":                "Bigtable Change Streams to HBase Replicator",
				"flex/Managed_IO_to_Managed_IO":                        "Managed I/O to Managed I/O",
				// Its README's title (DataflowTemplates 2026-11-18-00_RC00, read 2026-12-02).
				"flex/Cdc_Data_Generator": "CDC Data Generator",
				// The yaml module's display_name (DataflowTemplates 2026-11-18-00_RC00, read 2026-12-02).
				"Cassandra_To_Cloud_Bigtable":      "Cassandra to Cloud Bigtable",
				"flex/Kafka_to_BigQuery_Yaml":      "Kafka to BigQuery (YAML)",
				"flex/Kafka_To_Bigtable_Yaml":      "Kafka to Bigtable (YAML)",
				"flex/Kafka_To_Spanner_Yaml":       "Kafka to Spanner (YAML)",
				"flex/MySQL_To_BigQuery_Yaml":      "MySQL to BigQuery (YAML)",
				"flex/PostgreSQL_to_BigQuery_Yaml": "PostgreSQL to BigQuery (YAML)",
				// #2256 round 5: their display names (DataflowTemplates 2026-11-18-00_RC00, read 2026-12-02).
				"flex/PubSub_To_Spanner_Yaml":                   "Pub/Sub to Spanner (YAML)",
				"flex/PubSub_To_Bigtable_Yaml":                  "Pub/Sub to Bigtable (YAML)",
				"flex/PubSub_Subscription_To_BigQuery_Yaml":     "Pub/Sub subscription to BigQuery (YAML)",
				"flex/PubSub_Topic_To_BigQuery_Yaml":            "Pub/Sub topic to BigQuery (YAML)",
				"flex/PubSub_Subscription_to_PubSub_Topic_Yaml": "Pub/Sub subscription to Pub/Sub topic (YAML)",
				"flex/GCS_Text_to_BigQuery_Yaml":                "Text files on Cloud Storage to BigQuery (YAML)",
				"flex/GCS_CSV_to_BigQuery_Yaml":                 "CSV files on Cloud Storage to BigQuery (YAML)",
				"flex/Word_Count_Yaml":                          "Word Count (YAML)",
				"flex/PubSub_To_Iceberg_Yaml":                   "Pub/Sub to Iceberg (YAML)",
				"flex/Iceberg_To_Bigtable_Yaml":                 "Iceberg to Bigtable (YAML)",
				// #2408: their display names (DataflowTemplates 2026-11-18-00_RC00, read 2026-12-03).
				"flex/Kafka_To_Iceberg_Yaml":             "Kafka to Iceberg (YAML)",
				"flex/MySQL_To_Iceberg_Yaml":             "MySQL to Iceberg (YAML)",
				"flex/PostgreSQL_To_Iceberg_Yaml":        "PostgreSQL to Iceberg (YAML)",
				"flex/Iceberg_To_MySql_Yaml":             "Iceberg to MySql (YAML)",
				"flex/Iceberg_To_PostgreSQL_Yaml":        "Iceberg to PostgreSQL (YAML)",
				"flex/Iceberg_To_AlloyDB_Yaml":           "Iceberg to AlloyDB (YAML)",
				"GCS_CSV_to_BigQuery":                    "CSV Files on Cloud Storage to BigQuery",
				"Stream_GCS_Text_to_BigQuery":            "Cloud Storage Text to BigQuery (Stream) Classic",
				"Stream_GCS_Text_to_Cloud_PubSub":        "Text Files on Cloud Storage to Pub/Sub",
				"Cloud_PubSub_to_Cloud_PubSub":           "Pub/Sub to Pub/Sub",
				"Cloud_PubSub_to_Avro":                   "Pub/Sub to Avro Files on Cloud Storage",
				"Datastore_to_GCS_Text":                  "Datastore to Text Files on Cloud Storage [Deprecated]",
				"Firestore_to_GCS_Text":                  "Firestore (Datastore mode) to Text Files on Cloud Storage",
				"GCS_Text_to_Datastore":                  "Text Files on Cloud Storage to Datastore [Deprecated]",
				"GCS_Text_to_Firestore":                  "Text Files on Cloud Storage to Firestore (Datastore mode)",
				"Datastore_to_Datastore_Delete":          "Bulk Delete Entities in Datastore [Deprecated]",
				"Firestore_to_Firestore_Delete":          "Bulk Delete Entities in Firestore (Datastore mode)",
				"Cloud_Bigtable_to_GCS_Avro":             "Cloud Bigtable to Avro Files in Cloud Storage",
				"Cloud_Bigtable_to_GCS_Json":             "Cloud Bigtable to JSON",
				"Cloud_Bigtable_to_GCS_Parquet":          "Cloud Bigtable to Parquet Files on Cloud Storage",
				"GCS_Avro_to_Cloud_Bigtable":             "Avro Files on Cloud Storage to Cloud Bigtable",
				"Cloud_Bigtable_to_GCS_SequenceFile":     "Cloud Bigtable to SequenceFile Files on Cloud Storage",
				"GCS_SequenceFile_to_Cloud_Bigtable":     "SequenceFile Files on Cloud Storage to Cloud Bigtable",
				"Cloud_Spanner_vectors_to_Cloud_Storage": "Cloud Spanner vectors to Cloud Storage for Vertex Vector Search",
				"Cloud_Bigtable_to_Vector_Embeddings":    "Cloud Bigtable to Vector Embeddings"},
			Help: "A Google-provided template (gs://dataflow-templates-REGION/latest/NAME, built here from Google's DataflowTemplates sources), or a Custom Template: a classic template staged in Cloud Storage, such as one the Beam SDK writes with --template_location, or a Flex Template's spec. Give a template's parameters under Additional parameters."},
		{Name: "gcsPath", Label: "Template path", Type: "text", Required: true, Pattern: `^gs://[^\/]+\/.+$`, Section: "Required parameters",
			VisibleWhen: map[string]string{"template": "custom"},
			Help:        "gs://BUCKET/PATH of the template file. Its metadata, if any, is read from PATH_metadata."},
		{Name: "tempLocation", Label: "Temporary location", Type: "text", Required: true, Pattern: `^gs://[^\/]+(\/.*)?$`, Section: "Required parameters",
			Help: "gs://BUCKET/PATH for the job's temporary files."},
		{Name: "parameters", Label: "Additional parameters", Type: "map", Section: "Optional parameters",
			Help: "The template's parameters, by name."},
		{Name: "maxWorkers", Label: "Max workers", Type: "number", Pattern: `^([1-9][0-9]{0,2}|1000)?$`, Section: "Optional parameters",
			Help: "The most workers autoscaling may use, 1 to 1000."},
		{Name: "numWorkers", Label: "Number of workers", Type: "number", Pattern: `^([1-9][0-9]{0,2}|1000)?$`, Section: "Optional parameters",
			Help: "The workers the job starts with."},
		{Name: "network", Label: "Network", Type: "text", Section: "Optional parameters",
			Help: "The VPC network the workers run on (default: the network named default). They reach the private IPs of its Cloud SQL instances."},
		{Name: "subnetwork", Label: "Subnetwork", Type: "text", Section: "Optional parameters",
			Help: "The subnetwork the workers run on: regions/REGION/subnetworks/NAME, or its complete URL."},
	}
}

func (dataflowProvider) CreateTitle() string  { return "Create job from template" }
func (dataflowProvider) CreateSubmit() string { return "Run job" }
func (dataflowProvider) CreateLayout() string { return console.CreateLayoutPage }
func (dataflowProvider) CreateOnPage() bool   { return true }

func (p dataflowProvider) Create(ctx context.Context, project string, values map[string]string) (string, error) {
	s, err := p.api()
	if err != nil {
		return "", err
	}
	params, err := console.ParseMap(values["parameters"])
	if err != nil {
		return "", err
	}
	env := &dataflowpb.RuntimeEnvironment{TempLocation: strings.TrimSpace(values["tempLocation"]),
		Network: strings.TrimSpace(values["network"]), Subnetwork: strings.TrimSpace(values["subnetwork"])}
	for _, f := range []struct {
		key string
		to  *int32
	}{{"maxWorkers", &env.MaxWorkers}, {"numWorkers", &env.NumWorkers}} {
		if v := strings.TrimSpace(values[f.key]); v != "" {
			n, err := strconv.Atoi(v)
			if err != nil {
				return "", fmt.Errorf("%s %q is not a number", f.key, v)
			}
			*f.to = int32(n)
		}
	}
	region := strings.TrimSpace(values["region"])
	gcsPath := strings.TrimSpace(values["gcsPath"])
	if t := strings.TrimSpace(values["template"]); t != "" && t != "custom" {
		// A Google-provided template, from Google's regional path (a Flex
		// Template's spec under flex/).
		gcsPath = "gs://dataflow-templates-" + region + "/latest/" + t
	}
	// A Custom Template's path is a classic template's file or a Flex
	// Template's spec; Google's page launches either.
	if t, err := s.GetTemplate(ctx, &dataflowpb.GetTemplateRequest{ProjectId: project, Location: region,
		Template: &dataflowpb.GetTemplateRequest_GcsPath{GcsPath: gcsPath}}); err == nil && t.GetTemplateType() == dataflowpb.GetTemplateResponse_FLEX {
		resp, err := s.LaunchFlexTemplate(ctx, &dataflowpb.LaunchFlexTemplateRequest{ProjectId: project, Location: region,
			LaunchParameter: &dataflowpb.LaunchFlexTemplateParameter{JobName: strings.TrimSpace(values["jobName"]), Parameters: params,
				Template: &dataflowpb.LaunchFlexTemplateParameter_ContainerSpecGcsPath{ContainerSpecGcsPath: gcsPath},
				Environment: &dataflowpb.FlexTemplateRuntimeEnvironment{TempLocation: env.GetTempLocation(), MaxWorkers: env.GetMaxWorkers(), NumWorkers: env.GetNumWorkers(),
					Network: env.GetNetwork(), Subnetwork: env.GetSubnetwork()}}})
		if err != nil {
			return "", err
		}
		return resp.GetJob().GetLocation() + "/" + resp.GetJob().GetId(), nil
	}
	resp, err := s.LaunchTemplate(ctx, &dataflowpb.LaunchTemplateRequest{ProjectId: project, Location: region,
		Template:         &dataflowpb.LaunchTemplateRequest_GcsPath{GcsPath: gcsPath},
		LaunchParameters: &dataflowpb.LaunchTemplateParameters{JobName: strings.TrimSpace(values["jobName"]), Parameters: params, Environment: env}})
	if err != nil {
		return "", err
	}
	return resp.GetJob().GetLocation() + "/" + resp.GetJob().GetId(), nil
}

// job is the job a console name names, in full.
func (p dataflowProvider) job(ctx context.Context, project, name string) (*dataflow.Server, *dataflowpb.Job, error) {
	s, err := p.api()
	if err != nil {
		return nil, nil, err
	}
	loc, id, ok := strings.Cut(name, "/")
	if !ok || loc == "" || id == "" {
		return nil, nil, fmt.Errorf("%q is not REGION/JOB_ID", name)
	}
	j, err := s.GetJob(ctx, &dataflowpb.GetJobRequest{ProjectId: project, Location: loc, JobId: id, View: dataflowpb.JobView_JOB_VIEW_ALL})
	return s, j, err
}

func (p dataflowProvider) Detail(ctx context.Context, project string, path []string) (console.Detail, error) {
	if len(path) != 1 {
		return console.DeeperThan(1, path), nil
	}
	s, j, err := p.job(ctx, project, path[0])
	if err != nil {
		return console.Detail{Unavailable: "cannot read the job: " + consoleErr(err)}, nil
	}
	pid, loc, id := j.GetProjectId(), j.GetLocation(), j.GetId()
	metrics, _ := s.GetJobMetrics(ctx, &dataflowpb.GetJobMetricsRequest{ProjectId: pid, Location: loc, JobId: id})
	counts := dataflowElementCounts(metrics)
	msgs, _ := s.ListJobMessages(ctx, &dataflowpb.ListJobMessagesRequest{ProjectId: pid, Location: loc, JobId: id,
		MinimumImportance: dataflowpb.JobMessageImportance_JOB_MESSAGE_DETAILED, PageSize: 1000})
	exec, _ := s.GetJobExecutionDetails(ctx, &dataflowpb.GetJobExecutionDetailsRequest{ProjectId: pid, Location: loc, JobId: id})

	workers := "0"
	if ev := msgs.GetAutoscalingEvents(); len(ev) > 0 {
		workers = strconv.FormatInt(ev[len(ev)-1].GetTargetNumWorkers(), 10)
	}
	info := []console.Property{
		{Label: "Job name", Value: j.GetName()}, {Label: "Job ID", Value: j.GetId(), Copy: "Copy job ID"},
		{Label: "Job type", Value: dataflowType(j.GetType())}, {Label: "Job status", Value: dataflowState(j.GetCurrentState())},
		{Label: "SDK version", Value: dataflowSDK(j)}, {Label: "Job region", Value: j.GetLocation()},
		{Label: "Worker location", Value: j.GetLocation()}, {Label: "Current workers", Value: workers},
		{Label: "Start time", Value: kmsTime(j.GetCreateTime())}, {Label: "Elapsed time", Value: dataflowElapsed(j, time.Now())},
		{Label: "Encryption type", Value: "Google-managed key"},
	}
	if j.GetReplacedByJobId() != "" {
		info = append(info, console.Property{Label: "Replaced by", Value: j.GetReplacedByJobId()})
	}
	if j.GetReplaceJobId() != "" {
		info = append(info, console.Property{Label: "Replaces", Value: j.GetReplaceJobId()})
	}
	var options []console.Property
	opts := j.GetEnvironment().GetSdkPipelineOptions().GetFields()["options"].GetStructValue().GetFields()
	keys := make([]string, 0, len(opts))
	for k := range opts {
		// Each option once, by Google's camelCase name: the service keeps
		// a snake_case option's camelCase twin beside it.
		if strings.Contains(k, "_") && opts[dataflowCamel(k)] != nil {
			continue
		}
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		v := opts[k]
		text := v.GetStringValue()
		if text == "" {
			if b, err := v.MarshalJSON(); err == nil {
				text = string(b)
			}
		}
		options = append(options, console.Property{Label: k, Value: text})
	}
	groups := []console.PropertyGroup{{Heading: "Job info", Properties: info}}
	if len(options) > 0 {
		groups = append(groups, console.PropertyGroup{Heading: "Pipeline options", Properties: options})
	}
	if labels := j.GetLabels(); len(labels) > 0 {
		groups = append(groups, console.PropertyGroup{Heading: "Labels", Properties: []console.Property{{Label: "Labels", Value: labelsText(labels)}}})
	}

	return console.Detail{
		Summary: info[:4],
		Sections: []console.Section{
			{ID: "graph", Label: "Job graph", Kind: console.KindGraph, JobGraph: dataflowGraph(j, counts)},
			{ID: "execution", Label: "Execution details", Listing: dataflowStages(j, exec)},
			{ID: "metrics", Label: "Job metrics", Listing: dataflowMetricsListing(metrics)},
			{ID: "autoscaling", Label: "Autoscaling", Listing: dataflowAutoscaling(msgs)},
			{ID: "info", Label: "Job info", Kind: console.KindProperties, Groups: groups},
			{ID: "joblogs", Label: "Job logs", Group: "Logs", Listing: dataflowJobLogs(msgs)},
			{ID: "workerlogs", Label: "Worker logs", Group: "Logs", Listing: p.workerLogs(ctx, j)},
		},
	}, nil
}

// dataflowElementCounts is each PCollection's ElementCount, by name.
func dataflowElementCounts(m *dataflowpb.JobMetrics) map[string]int64 {
	out := map[string]int64{}
	for _, u := range m.GetMetrics() {
		n := u.GetName()
		if n.GetName() != "ElementCount" || n.GetContext()["tentative"] != "" {
			continue
		}
		if pc, ok := strings.CutSuffix(n.GetContext()["original_name"], "-ElementCount"); ok {
			out[pc] += int64(u.GetScalar().GetNumberValue())
		}
	}
	return out
}

var dataflowKindLabels = map[dataflowpb.KindType]string{
	dataflowpb.KindType_PAR_DO_KIND: "ParDo", dataflowpb.KindType_GROUP_BY_KEY_KIND: "GroupByKey", dataflowpb.KindType_FLATTEN_KIND: "Flatten",
	dataflowpb.KindType_READ_KIND: "Read", dataflowpb.KindType_WRITE_KIND: "Write", dataflowpb.KindType_CONSTANT_KIND: "Constant",
	dataflowpb.KindType_SINGLETON_KIND: "Singleton", dataflowpb.KindType_SHUFFLE_KIND: "Shuffle", dataflowpb.KindType_UNKNOWN_KIND: "Composite",
}

// dataflowGraph is the job's top-level transforms (the user's steps; a
// composite's parts are named under it), each reading the steps that
// produce its inputs.
func dataflowGraph(j *dataflowpb.Job, counts map[string]int64) *console.JobGraph {
	ts := j.GetPipelineDescription().GetOriginalPipelineTransform()
	top := func(name string) string { t, _, _ := strings.Cut(name, "/"); return t }
	producer := map[string]string{}
	for _, t := range ts {
		for _, o := range t.GetOutputCollectionName() {
			if _, ok := producer[o]; !ok || !strings.Contains(t.GetName(), "/") {
				producer[o] = top(t.GetName())
			}
		}
	}
	state := dataflowState(j.GetCurrentState())
	g := &console.JobGraph{Steps: []console.JobGraphStep{}}
	for _, t := range ts {
		if strings.Contains(t.GetName(), "/") {
			continue
		}
		var parts int
		for _, u := range ts {
			if strings.HasPrefix(u.GetName(), t.GetName()+"/") {
				parts++
			}
		}
		seen := map[string]bool{}
		var inputs []string
		for _, in := range t.GetInputCollectionName() {
			if p, ok := producer[in]; ok && p != t.GetName() && !seen[p] {
				seen[p] = true
				inputs = append(inputs, p)
			}
		}
		var out int64
		for _, o := range t.GetOutputCollectionName() {
			out += counts[o]
		}
		kind := dataflowKindLabels[t.GetKind()]
		if parts > 0 && t.GetKind() == dataflowpb.KindType_UNKNOWN_KIND {
			kind = "Composite"
		}
		props := []console.Property{{Label: "Elements added", Value: strconv.FormatInt(out, 10)},
			{Label: "Input collections", Value: strings.Join(t.GetInputCollectionName(), ", ")},
			{Label: "Output collections", Value: strings.Join(t.GetOutputCollectionName(), ", ")}}
		if parts > 0 {
			props = append(props, console.Property{Label: "Substeps", Value: strconv.Itoa(parts)})
		}
		g.Steps = append(g.Steps, console.JobGraphStep{ID: t.GetName(), Name: t.GetName(), Kind: kind, State: state, Inputs: inputs, Properties: props})
	}
	return g
}

func dataflowExecState(st dataflowpb.ExecutionState) string {
	s := strings.TrimPrefix(st.String(), "EXECUTION_STATE_")
	return strings.ToUpper(s[:1]) + strings.ToLower(strings.ReplaceAll(s[1:], "_", " "))
}

func dataflowStages(j *dataflowpb.Job, exec *dataflowpb.JobExecutionDetails) console.Listing {
	l := console.Listing{Columns: []string{"Stage name", "Status", "Start time", "End time", "Steps"}, NameColumn: "Stage ID", Noun: "stages"}
	names := map[string]*dataflowpb.ExecutionStageSummary{}
	for _, st := range j.GetPipelineDescription().GetExecutionPipelineStage() {
		names[st.GetId()] = st
	}
	for _, st := range exec.GetStages() {
		var steps []string
		for _, c := range names[st.GetStageId()].GetComponentTransform() {
			steps = append(steps, c.GetUserName())
		}
		l.Items = append(l.Items, console.Resource{Name: st.GetStageId(), Status: dataflowExecState(st.GetState()), Fields: map[string]string{
			"Stage name": names[st.GetStageId()].GetName(), "Status": dataflowExecState(st.GetState()),
			"Start time": kmsTime(st.GetStartTime()), "End time": dataflowTimeOrDash(st.GetEndTime()), "Steps": strings.Join(steps, ", ")}})
	}
	l.Total = len(l.Items)
	if l.Total == 0 {
		l.Note = "The job's stages are listed once its pipeline has been read."
	}
	return l
}

func dataflowTimeOrDash(t *timestamppb.Timestamp) string {
	if t == nil {
		return "—"
	}
	return kmsTime(t)
}

func dataflowMetricsListing(m *dataflowpb.JobMetrics) console.Listing {
	l := console.Listing{Columns: []string{"Origin", "Step", "Collection", "Value", "Updated"}, NameColumn: "Metric", Noun: "metrics"}
	for _, u := range m.GetMetrics() {
		n := u.GetName()
		if n.GetContext()["tentative"] != "" {
			continue
		}
		step := n.GetContext()["step"]
		if step == "" {
			step = strings.TrimSuffix(n.GetContext()["output_user_name"], ".out0")
		}
		value := strconv.FormatFloat(u.GetScalar().GetNumberValue(), 'f', -1, 64)
		if d := u.GetDistribution().GetStructValue().GetFields(); d != nil {
			value = fmt.Sprintf("count %v, min %v, max %v, sum %v", d["count"].GetNumberValue(), d["min"].GetNumberValue(),
				d["max"].GetNumberValue(), d["sum"].GetNumberValue())
		}
		l.Items = append(l.Items, console.Resource{Name: n.GetName(), Fields: map[string]string{"Origin": n.GetOrigin(), "Step": kmsOrDash(step),
			"Collection": kmsOrDash(strings.TrimSuffix(n.GetContext()["original_name"], "-ElementCount")), "Value": value,
			"Updated": dataflowTimeOrDash(u.GetUpdateTime())}})
	}
	l.Total = len(l.Items)
	if l.Total == 0 {
		l.Note = "The job has reported no metrics yet."
	}
	return l
}

func dataflowAutoscaling(msgs *dataflowpb.ListJobMessagesResponse) console.Listing {
	l := console.Listing{Columns: []string{"Event", "Workers", "Description"}, NameColumn: "Time", Noun: "autoscaling events"}
	for _, e := range msgs.GetAutoscalingEvents() {
		l.Items = append(l.Items, console.Resource{Name: kmsTime(e.GetTime()), Fields: map[string]string{
			"Event":   strings.ToLower(strings.ReplaceAll(strings.TrimPrefix(e.GetEventType().String(), "TYPE_"), "_", " ")),
			"Workers": fmt.Sprintf("%d → %d", e.GetCurrentNumWorkers(), e.GetTargetNumWorkers()), "Description": e.GetDescription().GetMessageText()}})
	}
	l.Total = len(l.Items)
	return l
}

func dataflowImportance(i dataflowpb.JobMessageImportance) string {
	switch i {
	case dataflowpb.JobMessageImportance_JOB_MESSAGE_ERROR:
		return "Error"
	case dataflowpb.JobMessageImportance_JOB_MESSAGE_WARNING:
		return "Warning"
	case dataflowpb.JobMessageImportance_JOB_MESSAGE_BASIC:
		return "Info"
	}
	return "Detailed"
}

func dataflowJobLogs(msgs *dataflowpb.ListJobMessagesResponse) console.Listing {
	l := console.Listing{Columns: []string{"Severity", "Message"}, NameColumn: "Time", Noun: "job log entries"}
	ms := msgs.GetJobMessages()
	for i := len(ms) - 1; i >= 0; i-- {
		m := ms[i]
		l.Items = append(l.Items, console.Resource{Name: kmsTime(m.GetTime()), Fields: map[string]string{
			"Severity": dataflowImportance(m.GetMessageImportance()), "Message": m.GetMessageText()}})
	}
	l.Total = len(l.Items)
	return l
}

// workerLogs is the job's dataflow_step entries in the instance's Cloud
// Logging, newest first.
func (p dataflowProvider) workerLogs(ctx context.Context, j *dataflowpb.Job) console.Listing {
	l := console.Listing{Columns: []string{"Severity", "Message"}, NameColumn: "Time", Noun: "worker log entries"}
	if p.logging == nil || p.logging.api == nil {
		l.Unavailable = "Cloud Logging is not served, so the workers' lines are not kept."
		return l
	}
	resp, err := p.logging.api.ListLogEntries(ctx, &loggingpb.ListLogEntriesRequest{ResourceNames: []string{"projects/" + j.GetProjectId()},
		Filter:  fmt.Sprintf(`resource.type="dataflow_step" AND resource.labels.job_id=%q`, j.GetId()),
		OrderBy: "timestamp desc", PageSize: 200})
	if err != nil {
		l.Unavailable = "cannot read the worker logs: " + consoleErr(err)
		return l
	}
	for _, e := range resp.GetEntries() {
		l.Items = append(l.Items, console.Resource{Name: kmsTime(e.GetTimestamp()), Fields: map[string]string{
			"Severity": consoleSeverityLabel(e.GetSeverity().String()), "Message": console.Redact(entryMessage(e))}})
	}
	l.Total = len(l.Items)
	l.Note = fmt.Sprintf(`The Logs Explorer shows them with resource.type="dataflow_step" AND resource.labels.job_id="%s".`, j.GetId())
	return l
}

func consoleSeverityLabel(s string) string {
	if s == "" || s == "DEFAULT" {
		return "Default"
	}
	return strings.ToUpper(s[:1]) + strings.ToLower(s[1:])
}

// DetailActions is the job page's Stop: Cancel, and Drain for a streaming
// job, while the job runs.
func (p dataflowProvider) DetailActions(ctx context.Context, project string, path []string) []console.Action {
	if len(path) != 1 {
		return nil
	}
	_, j, err := p.job(ctx, project, path[0])
	if err != nil || dataflowTerminal(j.GetCurrentState()) || j.GetCurrentState() == dataflowpb.JobState_JOB_STATE_CANCELLING ||
		j.GetCurrentState() == dataflowpb.JobState_JOB_STATE_DRAINING {
		return nil
	}
	modes := []string{"cancel"}
	labels := map[string]string{"cancel": "Cancel", "drain": "Drain"}
	help := "Cancel stops the job at once; data in flight is lost."
	if j.GetType() == dataflowpb.JobType_JOB_TYPE_STREAMING {
		modes = append(modes, "drain")
		help += " Drain stops reading new data, finishes what has been read, closes the open windows, and then stops the job."
	}
	acts := []console.Action{{ID: "stop", Label: "Stop", Title: "Stop job", Submit: "Stop job", Destructive: true, Fields: []console.Field{
		{Name: "mode", Label: "Stop the job by", Type: "radio", Default: "cancel", Options: modes, OptionLabels: labels, Help: help}}}}
	if j.GetType() == dataflowpb.JobType_JOB_TYPE_STREAMING && j.GetCurrentState() == dataflowpb.JobState_JOB_STATE_RUNNING {
		// guides/using-snapshots: a running streaming job's Create snapshot.
		acts = append(acts, console.Action{ID: "snapshot", Label: "Create snapshot", Title: "Create a snapshot", Submit: "Create", Fields: []console.Field{
			{Name: "description", Label: "Description", Help: "Optional. A description of the snapshot."},
			{Name: "sources", Label: "Snapshot", Type: "radio", Default: "without", Options: []string{"without", "with"},
				OptionLabels: map[string]string{"without": "Without data sources", "with": "With data sources"},
				Help:         "With data sources also snapshots the job's Pub/Sub sources."}}})
	}
	return acts
}

func (p dataflowProvider) ActAt(ctx context.Context, project string, path []string, action string, values map[string]string) error {
	if len(path) != 1 || (action != "stop" && action != "snapshot") {
		return errors.New("no such action")
	}
	s, j, err := p.job(ctx, project, path[0])
	if err != nil {
		return err
	}
	if action == "snapshot" {
		_, err := s.SnapshotJob(ctx, &dataflowpb.SnapshotJobRequest{ProjectId: j.GetProjectId(), Location: j.GetLocation(), JobId: j.GetId(),
			Description: values["description"], SnapshotSources: values["sources"] == "with"})
		return err
	}
	st := dataflowpb.JobState_JOB_STATE_CANCELLED
	if values["mode"] == "drain" {
		st = dataflowpb.JobState_JOB_STATE_DRAINED
	}
	_, err = s.UpdateJob(ctx, &dataflowpb.UpdateJobRequest{ProjectId: j.GetProjectId(), Location: j.GetLocation(), JobId: j.GetId(),
		Job: &dataflowpb.Job{RequestedState: st}})
	return err
}

// dataflowCamel is a snake_case pipeline option's camelCase name.
func dataflowCamel(k string) string {
	parts := strings.Split(k, "_")
	for i := 1; i < len(parts); i++ {
		if parts[i] != "" {
			parts[i] = strings.ToUpper(parts[i][:1]) + parts[i][1:]
		}
	}
	return strings.Join(parts, "")
}
