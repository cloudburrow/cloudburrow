package main

// BigQuery jobs in the console (#993): a load from Cloud Storage and an
// export (extract) to Cloud Storage, on a dataset's and a table's page, and
// the Job history screen, which lists every job of the served project and
// opens each one.
//
// The forms offer what the validating front (internal/bigqueryfront) serves
// and CloudBurrow's compat tests exercise, and nothing else
// (docs/compatibility.md, the BigQuery rows of #919, #931, #939, #944, #945,
// #952, #957, #960, #966, #970):
//
//   - a load: CSV, NEWLINE_DELIMITED_JSON, Parquet, Avro or ORC (#1713) from gs:// URIs, a
//     wildcard included; WRITE_APPEND or WRITE_TRUNCATE; a schema, autodetect
//     or neither (a table that exists keeps its own); for CSV,
//     skipLeadingRows, fieldDelimiter, quote, allowJaggedRows, nullMarker,
//     nullMarkers, allowQuotedNewlines, encoding (UTF-8, ISO-8859-1,
//     UTF-16BE, UTF-16LE, UTF-32BE or UTF-32LE, #1325), maxBadRecords,
//     ignoreUnknownValues, preserveAsciiControlCharacters,
//     sourceColumnMatch, timeZone and the date, datetime, time and
//     timestamp formats (#1325); for Avro, useAvroLogicalTypes (#1457);
//     and, for a table the load makes, time partitioning by a column or
//     by ingestion time, and clustering columns (#1457); jsonExtension
//     GEOJSON and hivePartitioningOptions (mode and sourceUriPrefix), for
//     newline-delimited JSON (and hive partitioning for Parquet, Avro and
//     ORC) (#1547, consolebigqueryloadextras.go).
//     WRITE_EMPTY is not offered.
//   - an export: a URI and More URIs (the front shares the rows out
//     between them), CSV, NEWLINE_DELIMITED_JSON, AVRO or PARQUET (the front
//     writes the Avro object container and Parquet files,
//     internal/bigqueryfront/extractavro.go and extractparquet.go), each
//     with the compressions BigQuery's export documentation lists for it
//     (GZIP for CSV and JSON; DEFLATE or SNAPPY for Avro; SNAPPY, GZIP or
//     ZSTD for Parquet), useAvroLogicalTypes for Avro, a one-character
//     delimiter and the header row for CSV. nativeGeographyExportEnabled is
//     not offered: the official Go client has no field for it.
//
// A JSON load with autodetect into a new table is detected by the front
// (#1324). A combination the front refuses (a Parquet load whose file has a column the table lacks, a JSON export of a NULL, a
// sourceColumnMatch NAME without one header row, ...) is sent as it is, and
// the refusal is shown in the API's words: the front is the authority, as it
// is for every BigQuery form (#874).
//
// The Job history screen reads jobs.list with the full projection, which the
// front completes (#958, #971, #972), and a job's page reads jobs.get over
// REST, because the generated client decodes a statistics.load.badRecords
// that was left out as 0, and a count the job does not report is not shown
// (#966). Delete job is jobs.delete; Cancel job is jobs.cancel, offered only
// on a job that is not DONE: every job the emulator and the front run is done
// by the time jobs.insert answers, and cancelling a done job leaves it as it
// is, which a button would not say.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"cloud.google.com/go/bigquery"
	bqv2 "google.golang.org/api/bigquery/v2"
	"google.golang.org/api/option"

	"github.com/cloudburrow/cloudburrow/internal/console"
)

// The choices the load and export forms offer.
var (
	bigqueryLoadFormats   = []string{"CSV", "NEWLINE_DELIMITED_JSON", "PARQUET", "AVRO", "ORC"}
	bigqueryPartitionings = []string{"DAY", "HOUR", "MONTH", "YEAR"}
	bigqueryWriteModes    = []string{"WRITE_APPEND", "WRITE_TRUNCATE"}
	bigqueryEncodings     = []string{"UTF-8", "ISO-8859-1", "UTF-16BE", "UTF-16LE", "UTF-32BE", "UTF-32LE"}
	bigqueryColumnMatches = []string{"POSITION", "NAME"}
	bigqueryExportFormats = []string{"CSV", "NEWLINE_DELIMITED_JSON", "AVRO", "PARQUET"}
	bigqueryCompressions  = []string{"NONE", "GZIP", "DEFLATE", "SNAPPY", "ZSTD"}
)

// bigqueryExportCompressions are the compressions BigQuery's export
// documentation lists for each export format, besides NONE ("Export formats
// and compression types", exporting-data), as the front serves them.
var bigqueryExportCompressions = map[string][]string{
	"CSV":                    {"GZIP"},
	"NEWLINE_DELIMITED_JSON": {"GZIP"},
	"AVRO":                   {"DEFLATE", "SNAPPY"},
	"PARQUET":                {"SNAPPY", "GZIP", "ZSTD"},
}

// bigqueryURIPattern is a Cloud Storage URI: gs://, a bucket, a slash and an
// object name, which may hold one * wildcard.
const bigqueryURIPattern = `^gs://[a-z0-9][a-z0-9._\-]*/.+$`

// bigqueryJobTimeout bounds one load or export, inside the minute the
// console gives an action.
const bigqueryJobTimeout = 50 * time.Second

// bigqueryJobsShown is how many of the newest jobs the history lists, as
// BigQuery's console shows the most recent ones first; a client reads the
// rest with jobs.list.
const bigqueryJobsShown = 50

// bigqueryLoadFields are Load from Cloud Storage's inputs. On a dataset's
// page the form names the destination table; on a table's page it is that
// table.
func bigqueryLoadFields(withTable bool) []console.Field {
	var fields []console.Field
	if withTable {
		fields = append(fields, console.Field{Name: "tableId", Label: "Table ID", Type: "text", Required: true,
			Pattern: bigqueryTableIDPattern,
			Help:    "The table to load into: made by the load if it does not exist."})
	}
	fields = append(fields,
		console.Field{Name: "uris", Label: "Source URIs", Type: "textarea", Required: true,
			Help: "One gs:// URI per line, in this instance's Cloud Storage. An object name may hold one * " +
				"wildcard, which reads every object it matches."},
		console.Field{Name: "format", Label: "File format", Type: "select", Options: bigqueryLoadFormats},
		console.Field{Name: "writeDisposition", Label: "Write preference", Type: "select", Options: bigqueryWriteModes,
			Help: "WRITE_APPEND adds the rows to the table; WRITE_TRUNCATE replaces what it holds."},
		console.Field{Name: "autodetect", Label: "Auto-detect the schema", Type: "checkbox", Section: "Schema",
			Help: "BigQuery reads the columns from the data: a CSV's header and values, or a JSON file's fields, " +
				"objects as RECORDs and arrays as REPEATED columns. Leave it off, with no fields below, to load into a " +
				"table that exists with its own schema."},
		console.Field{Name: "schema", Label: "Schema", Type: "schema", Options: bigqueryColumnTypes,
			Pattern: bigqueryFieldNamePattern, Section: "Schema",
			Help: "Optional: the columns of the loaded data, in order. " + bigqueryFieldNameHelp},
		console.Field{Name: "partitionType", Label: "Partitioning", Type: "select",
			Options: append([]string{"NONE"}, bigqueryPartitionings...), Section: "Partitioning and clustering",
			Help: "For a table the load makes: partition it by this unit of the column below, or of the load's " +
				"ingestion time when no column is named. A table that exists keeps its own."},
		console.Field{Name: "partitionField", Label: "Partitioning column", Type: "text", Section: "Partitioning and clustering",
			Help: "Optional: a DATE, TIMESTAMP or DATETIME column; empty partitions by ingestion time."},
		console.Field{Name: "clusteringFields", Label: "Clustering columns", Type: "text", Section: "Partitioning and clustering",
			Help: "Optional, for a table the load makes: up to four column names, separated by commas."},
		console.Field{Name: "useAvroLogicalTypes", Label: "Use Avro logical types", Type: "checkbox", Section: "Avro options",
			Help: "Avro only: date, time, timestamp and local-timestamp values load as DATE, TIME, TIMESTAMP and " +
				"DATETIME, rather than as the INTEGER underneath."},
		console.Field{Name: "maxBadRecords", Label: "Number of errors allowed", Type: "number", Section: "Advanced options",
			Help: "How many bad records the load leaves out before it fails. Each one left out is listed on the " +
				"job's page. Empty is 0."},
		console.Field{Name: "ignoreUnknownValues", Label: "Ignore unknown values", Type: "checkbox", Section: "Advanced options",
			Help: "A value for a column the table does not have is dropped rather than making its record bad."},
		console.Field{Name: "skipLeadingRows", Label: "Header rows to skip", Type: "number", Section: "CSV options",
			Help: "CSV only: rows at the top of each file that are not data. Empty is 0."},
		console.Field{Name: "fieldDelimiter", Label: "Field delimiter", Type: "text", Default: ",", Section: "CSV options",
			Help: "CSV only: one ASCII character, or \\t for a tab; with encoding ISO-8859-1, any one character of it."},
		console.Field{Name: "quote", Label: "Quote character", Type: "text", Default: `"`, Section: "CSV options",
			Help: "CSV only: one ASCII character (of several, the first); with encoding ISO-8859-1, any one " +
				"character of it. Empty: values are not quoted."},
		console.Field{Name: "nullMarker", Label: "Null marker", Type: "text", Section: "CSV options",
			Help: "CSV only: the text that stands for NULL, such as \\N."},
		console.Field{Name: "nullMarkers", Label: "Null markers", Type: "textarea", Section: "CSV options",
			Help: "CSV only: one per line, each loaded as NULL. Not with a null marker."},
		console.Field{Name: "encoding", Label: "Encoding", Type: "select", Options: bigqueryEncodings, Section: "CSV options"},
		console.Field{Name: "sourceColumnMatch", Label: "Source column match", Type: "select", Options: bigqueryColumnMatches,
			Section: "CSV options",
			Help: "CSV only: POSITION puts each value in the column at its place; NAME in the column its header " +
				"names, read from the last header row skipped."},
		console.Field{Name: "timeZone", Label: "Time zone", Type: "text", Section: "CSV options",
			Help: "CSV only: the zone of a TIMESTAMP value that names none, such as America/Los_Angeles or -08:00. " +
				"Empty is UTC."},
		console.Field{Name: "dateFormat", Label: "Date format", Type: "text", Section: "CSV options",
			Help: "CSV only: SQL-style format elements DATE values are written in, such as MM/DD/YYYY."},
		console.Field{Name: "datetimeFormat", Label: "Datetime format", Type: "text", Section: "CSV options",
			Help: "CSV only: the format of DATETIME values, such as MM/DD/YYYY HH24:MI:SS.FF3."},
		console.Field{Name: "timeFormat", Label: "Time format", Type: "text", Section: "CSV options",
			Help: "CSV only: the format of TIME values, such as HH24:MI:SS.FF3."},
		console.Field{Name: "timestampFormat", Label: "Timestamp format", Type: "text", Section: "CSV options",
			Help: "CSV only: the format of TIMESTAMP values, such as YYYY-MM-DD HH24:MI:SS TZH:TZM."},
		console.Field{Name: "allowJaggedRows", Label: "Allow jagged rows", Type: "checkbox", Section: "CSV options",
			Help: "CSV only: a row missing trailing columns loads them as NULL."},
		console.Field{Name: "allowQuotedNewlines", Label: "Allow quoted newlines", Type: "checkbox", Section: "CSV options",
			Help: "CSV only: a quoted value may span lines."},
		console.Field{Name: "preserveAsciiControlCharacters", Label: "Preserve ASCII control characters",
			Type: "checkbox", Section: "CSV options",
			Help: "CSV only: control characters other than tab and newline are loaded as they are."},
	)
	return append(fields, bigqueryLoadExtraFields()...) // #1547
}

// bigqueryExportFields are Export to Cloud Storage's inputs.
func bigqueryExportFields() []console.Field {
	return []console.Field{
		{Name: "uri", Label: "Destination URI", Type: "text", Required: true, Pattern: bigqueryURIPattern,
			Help: "One gs:// URI in this instance's Cloud Storage, in a bucket that exists. A * wildcard is " +
				"written as 000000000000."},
		{Name: "moreUris", Label: "More destination URIs", Type: "textarea",
			Help: "Optional: more gs:// URIs, one per line; the rows are shared out between all the URIs."},
		{Name: "format", Label: "Export format", Type: "select", Options: bigqueryExportFormats},
		{Name: "compression", Label: "Compression", Type: "select", Options: bigqueryCompressions,
			Help: "GZIP for CSV and JSON; DEFLATE or SNAPPY for Avro; SNAPPY, GZIP or ZSTD for Parquet."},
		{Name: "useAvroLogicalTypes", Label: "Use Avro logical types", Type: "checkbox",
			Help: "Avro only: DATE, TIME and DATETIME as Avro logical types rather than strings."},
		{Name: "fieldDelimiter", Label: "Field delimiter", Type: "text", Default: ",",
			Help: "CSV only: one printable ASCII character, or \\t for a tab."},
		{Name: "header", Label: "Print header", Type: "checkbox", Default: "true",
			Help: "CSV only: the column names as the first row."},
	}
}

// bigqueryCSVOnly are the load fields that apply to CSV and to no other
// format, with the value each holds when left alone.
var bigqueryCSVOnly = map[string]string{
	"skipLeadingRows": "", "fieldDelimiter": ",", "quote": `"`, "nullMarker": "", "nullMarkers": "",
	"encoding": "UTF-8", "sourceColumnMatch": "POSITION", "allowJaggedRows": "false",
	"timeZone": "", "dateFormat": "", "datetimeFormat": "", "timeFormat": "", "timestampFormat": "",
	"allowQuotedNewlines": "false", "preserveAsciiControlCharacters": "false",
}

// checked reads a checkbox's value.
func checked(values map[string]string, name string) bool { return values[name] == "true" }

// optionalCount reads a number field, empty being 0.
func optionalCount(values map[string]string, name, label string) (int64, error) {
	s := strings.TrimSpace(values[name])
	if s == "" {
		return 0, nil
	}
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil || n < 0 {
		return 0, fmt.Errorf("%s is a whole number of 0 or more, not %q", label, s)
	}
	return n, nil
}

// loadSource builds the load's source from the form: the URIs, the format
// and, for CSV, its options. A CSV option changed on a load of another
// format is refused, since only CSV reads them.
func loadSource(values map[string]string) (*bigquery.GCSReference, error) {
	var uris []string
	for _, line := range strings.Split(values["uris"], "\n") {
		if u := strings.TrimSpace(line); u != "" {
			uris = append(uris, u)
		}
	}
	if len(uris) == 0 {
		return nil, errors.New("at least one gs:// URI is required")
	}
	cfg, err := loadFileConfig(values)
	if err != nil {
		return nil, err
	}
	src := bigquery.NewGCSReference(uris...)
	src.FileConfig = *cfg
	return src, nil
}

// loadFileConfig is what a load reads its data as, from the form: the
// format, the schema and, for CSV, its options. Load from Cloud Storage and
// Load from a file (#999) share it, so the two forms offer the same options.
func loadFileConfig(values map[string]string) (*bigquery.FileConfig, error) {
	format := values["format"]
	if format == "" {
		format = "CSV"
	}
	if !slices.Contains(bigqueryLoadFormats, format) {
		return nil, fmt.Errorf("the file format is one of %s, not %q", strings.Join(bigqueryLoadFormats, ", "), format)
	}
	src := &bigquery.FileConfig{}
	src.SourceFormat = bigquery.DataFormat(format)
	src.AutoDetect = checked(values, "autodetect")
	if strings.TrimSpace(values["schema"]) != "" {
		schema, err := parseSchemaField(values["schema"])
		if err != nil {
			return nil, err
		}
		src.Schema = schema
	}
	var err error
	if src.MaxBadRecords, err = optionalCount(values, "maxBadRecords", "Number of errors allowed"); err != nil {
		return nil, err
	}
	src.IgnoreUnknownValues = checked(values, "ignoreUnknownValues")
	if checked(values, "useAvroLogicalTypes") {
		if format != "AVRO" {
			return nil, fmt.Errorf("useAvroLogicalTypes applies to Avro only, and this load is %s", format)
		}
		src.AvroOptions = &bigquery.AvroOptions{UseAvroLogicalTypes: true}
	}

	if format != "CSV" {
		names := make([]string, 0, len(bigqueryCSVOnly))
		for name, unset := range bigqueryCSVOnly {
			if v, ok := values[name]; ok && strings.TrimSpace(v) != strings.TrimSpace(unset) {
				names = append(names, name)
			}
		}
		if len(names) > 0 {
			sort.Strings(names)
			return nil, fmt.Errorf("%s applies to CSV only, and this load is %s", strings.Join(names, ", "), format)
		}
		return src, nil
	}
	if src.SkipLeadingRows, err = optionalCount(values, "skipLeadingRows", "Header rows to skip"); err != nil {
		return nil, err
	}
	// An option left at BigQuery's default is not sent, so the job holds
	// what the form changed, as a client that sets nothing sends it.
	if d, ok := values["fieldDelimiter"]; ok && d != "," {
		src.FieldDelimiter = d
	}
	if q, ok := values["quote"]; ok && q != `"` {
		// An empty quote is "no quoting", which the client sends only when
		// told to (ForceZeroQuote).
		src.Quote, src.ForceZeroQuote = q, q == ""
	}
	src.NullMarker = values["nullMarker"]
	for _, line := range strings.Split(values["nullMarkers"], "\n") {
		if m := strings.TrimRight(line, "\r"); m != "" {
			src.NullMarkers = append(src.NullMarkers, m)
		}
	}
	if e := values["encoding"]; e != "" {
		if !slices.Contains(bigqueryEncodings, e) {
			return nil, fmt.Errorf("the encoding is one of %s, not %q", strings.Join(bigqueryEncodings, ", "), e)
		}
		if e != "UTF-8" {
			src.Encoding = bigquery.Encoding(e)
		}
	}
	if m := values["sourceColumnMatch"]; m != "" {
		if !slices.Contains(bigqueryColumnMatches, m) {
			return nil, fmt.Errorf("the source column match is POSITION or NAME, not %q", m)
		}
		if m != "POSITION" {
			src.SourceColumnMatch = bigquery.SourceColumnMatch(m)
		}
	}
	src.TimeZone = strings.TrimSpace(values["timeZone"]) // #1325
	src.DateFormat = strings.TrimSpace(values["dateFormat"])
	src.DatetimeFormat = strings.TrimSpace(values["datetimeFormat"])
	src.TimeFormat = strings.TrimSpace(values["timeFormat"])
	src.TimestampFormat = strings.TrimSpace(values["timestampFormat"])
	src.AllowJaggedRows = checked(values, "allowJaggedRows")
	src.AllowQuotedNewlines = checked(values, "allowQuotedNewlines")
	src.PreserveASCIIControlCharacters = checked(values, "preserveAsciiControlCharacters")
	return src, nil
}

// loadTableOptions are the partitioning and clustering of the table a load
// makes, from the form (#1457).
func loadTableOptions(values map[string]string) (*bigquery.TimePartitioning, *bigquery.Clustering, error) {
	var tp *bigquery.TimePartitioning
	typ := strings.TrimSpace(values["partitionType"])
	field := strings.TrimSpace(values["partitionField"])
	switch {
	case typ == "" || typ == "NONE":
		if field != "" {
			return nil, nil, errors.New("a partitioning column needs a partitioning unit (DAY, HOUR, MONTH or YEAR)")
		}
	case slices.Contains(bigqueryPartitionings, typ):
		tp = &bigquery.TimePartitioning{Type: bigquery.TimePartitioningType(typ), Field: field}
	default:
		return nil, nil, fmt.Errorf("the partitioning is NONE, %s, not %q", strings.Join(bigqueryPartitionings, ", "), typ)
	}
	var cl *bigquery.Clustering
	for _, f := range strings.Split(values["clusteringFields"], ",") {
		if f = strings.TrimSpace(f); f != "" {
			if cl == nil {
				cl = &bigquery.Clustering{}
			}
			cl.Fields = append(cl.Fields, f)
		}
	}
	if cl != nil && len(cl.Fields) > 4 {
		return nil, nil, fmt.Errorf("a table is clustered by up to four columns, not %d", len(cl.Fields))
	}
	return tp, cl, nil
}

// loadJob runs Load from Cloud Storage into datasetID.tableID and waits for
// it. A job that fails is the error, in the API's words; one that succeeds
// is the result row, which links to its page in Job history.
func (p bigqueryProvider) loadJob(ctx context.Context, project, datasetID, tableID string, values map[string]string) (*console.Listing, error) {
	src, err := loadSource(values)
	if err != nil {
		return nil, err
	}
	extras, err := loadExtrasOf(values, true) // #1547
	if err != nil {
		return nil, err
	}
	write := values["writeDisposition"]
	if write == "" {
		write = "WRITE_APPEND"
	}
	if !slices.Contains(bigqueryWriteModes, write) {
		return nil, fmt.Errorf("the write preference is WRITE_APPEND or WRITE_TRUNCATE, not %q", write)
	}
	ctx, cancel := context.WithTimeout(ctx, bigqueryJobTimeout)
	defer cancel()
	c, err := p.loadClient(ctx, extras)
	if err != nil {
		return nil, err
	}
	defer c.Close()
	loader := c.Dataset(datasetID).Table(tableID).LoaderFrom(src)
	loader.WriteDisposition = bigquery.TableWriteDisposition(write)
	if loader.TimePartitioning, loader.Clustering, err = loadTableOptions(values); err != nil {
		return nil, err
	}
	if loader.ColumnNameCharacterMap, err = loadCharacterMap(values); err != nil { // #1547
		return nil, err
	}
	job, err := loader.Run(ctx)
	if err != nil {
		return nil, bigqueryRefusal(err)
	}
	return p.finishedJob(ctx, project, job)
}

// exportJob runs Export to Cloud Storage of datasetID.tableID and waits for
// it.
func (p bigqueryProvider) exportJob(ctx context.Context, project, datasetID, tableID string, values map[string]string) (*console.Listing, error) {
	uris := []string{strings.TrimSpace(values["uri"])}
	for _, line := range strings.Split(values["moreUris"], "\n") {
		if line = strings.TrimSpace(line); line != "" {
			uris = append(uris, line)
		}
	}
	for _, uri := range uris {
		if !strings.HasPrefix(uri, "gs://") {
			return nil, fmt.Errorf("each destination is a gs:// URI, not %q", uri)
		}
	}
	format := values["format"]
	if format == "" {
		format = "CSV"
	}
	if !slices.Contains(bigqueryExportFormats, format) {
		return nil, fmt.Errorf("the export format is CSV, NEWLINE_DELIMITED_JSON, AVRO or PARQUET, not %q", format)
	}
	compression := values["compression"]
	if compression == "" {
		compression = "NONE"
	}
	if !slices.Contains(bigqueryCompressions, compression) {
		return nil, fmt.Errorf("the compression is NONE, GZIP, DEFLATE, SNAPPY or ZSTD, not %q", compression)
	}
	if allowed := bigqueryExportCompressions[format]; compression != "NONE" && !slices.Contains(allowed, compression) {
		return nil, fmt.Errorf("a %s export is compressed with %s or not at all, not %s", format, strings.Join(allowed, " or "), compression)
	}
	if checked(values, "useAvroLogicalTypes") && format != "AVRO" {
		return nil, fmt.Errorf("Avro logical types apply to Avro only, and this export is %s", format)
	}
	dst := bigquery.NewGCSReference(uris...)
	dst.DestinationFormat = bigquery.DataFormat(format)
	dst.Compression = bigquery.Compression(compression)
	header := values["header"] != "false"
	if format == "CSV" {
		if d, ok := values["fieldDelimiter"]; ok {
			dst.FieldDelimiter = d
		}
	} else if d := values["fieldDelimiter"]; (d != "" && d != ",") || values["header"] == "false" {
		return nil, fmt.Errorf("the field delimiter and the header row apply to CSV only, and this export is %s", format)
	}
	ctx, cancel := context.WithTimeout(ctx, bigqueryJobTimeout)
	defer cancel()
	c, err := p.client(ctx)
	if err != nil {
		return nil, err
	}
	defer c.Close()
	extractor := c.Dataset(datasetID).Table(tableID).ExtractorTo(dst)
	extractor.DisableHeader = format == "CSV" && !header
	extractor.UseAvroLogicalTypes = checked(values, "useAvroLogicalTypes")
	job, err := extractor.Run(ctx)
	if err != nil {
		return nil, bigqueryRefusal(err)
	}
	return p.finishedJob(ctx, project, job)
}

// actCopyTable is Copy table on a table's page (#782): a copy job
// (Table.CopierFrom), which the front runs (the Copy jobs row of
// docs/compatibility.md).
const actCopyTable = "copytable"

// bigqueryCopyWrites are what Copy table offers when the destination exists.
var bigqueryCopyWrites = []string{"WRITE_EMPTY", "WRITE_TRUNCATE", "WRITE_APPEND"}

// bigqueryCopyOperations are Copy table's kinds of copy (#1002): a copy
// job's operationType. CLONE makes a writable clone, SNAPSHOT a read-only
// table snapshot, RESTORE a standard table of a snapshot.
var bigqueryCopyOperations = []string{"COPY", "CLONE", "SNAPSHOT", "RESTORE"}

// bigqueryCopyFields are Copy table's inputs.
func bigqueryCopyFields() []console.Field {
	return []console.Field{
		{Name: "operationType", Label: "Operation", Type: "select", Options: bigqueryCopyOperations,
			Help: "COPY copies the rows; CLONE makes a writable clone of this table, SNAPSHOT a read-only table snapshot, and RESTORE a standard table of this snapshot. Each makes a destination that does not exist."},
		{Name: "destProject", Label: "Destination project", Type: "text",
			Help: "Optional: another project of Resource Manager to copy into (#1767); this project when empty."},
		{Name: "datasetId", Label: "Destination dataset", Type: "text", Required: true, Pattern: bigqueryDatasetIDPattern,
			Help: "A dataset of the destination project that exists."},
		{Name: "tableId", Label: "Destination table", Type: "text", Required: true, Pattern: bigqueryTableIDPattern},
		{Name: "writeDisposition", Label: "If the destination exists", Type: "select", Options: bigqueryCopyWrites,
			Help: "WRITE_EMPTY refuses a destination that has rows."},
		{Name: "moreSources", Label: "More source tables", Type: "textarea",
			Help: "Optional: dataset.table, one per line, copied with this one into the destination (a multi-source copy). Every source must have the same schema."},
		{Name: "kmsKeyName", Label: "Customer-managed encryption key", Type: "text",
			Help: "Optional (#1762): projects/PROJECT/locations/LOCATION/keyRings/RING/cryptoKeys/KEY, in the destination dataset's location, to encrypt the destination with; empty for default encryption. A table that exists and is kept takes only its own key."},
	}
}

// copySources reads Copy table's More source tables: dataset.table, one per
// line, each named once and none the destination.
func copySources(raw string) ([][2]string, error) {
	var out [][2]string
	seen := map[string]bool{}
	for _, line := range strings.Split(raw, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		ds, tbl, ok := strings.Cut(line, ".")
		if !ok || ds == "" || tbl == "" || strings.Contains(tbl, ".") {
			return nil, fmt.Errorf("a source table is dataset.table, not %q", line)
		}
		if seen[line] {
			return nil, fmt.Errorf("%s is named twice", line)
		}
		seen[line] = true
		out = append(out, [2]string{ds, tbl})
	}
	return out, nil
}

// copyJob copies datasetID.tableID, and the More source tables with it (one
// copy job with several sourceTables, which the front appends in order), to
// the destination the form names and waits for the job.
func (p bigqueryProvider) copyJob(ctx context.Context, project, datasetID, tableID string, values map[string]string) (*console.Listing, error) {
	dstDataset, dstTable := strings.TrimSpace(values["datasetId"]), strings.TrimSpace(values["tableId"])
	if dstDataset == "" || dstTable == "" {
		return nil, errors.New("the destination dataset and table are required")
	}
	dstProject := strings.TrimSpace(values["destProject"])
	if dstProject == "" {
		dstProject = project
	}
	if dstProject == project && dstDataset == datasetID && dstTable == tableID {
		return nil, errors.New("the destination is the table itself")
	}
	write := values["writeDisposition"]
	if write == "" {
		write = "WRITE_EMPTY"
	}
	if !slices.Contains(bigqueryCopyWrites, write) {
		return nil, fmt.Errorf("the write preference is WRITE_EMPTY, WRITE_TRUNCATE or WRITE_APPEND, not %q", write)
	}
	op := values["operationType"]
	if op == "" {
		op = "COPY"
	}
	if !slices.Contains(bigqueryCopyOperations, op) {
		return nil, fmt.Errorf("the operation is COPY, CLONE, SNAPSHOT or RESTORE, not %q", op)
	}
	more, err := copySources(values["moreSources"])
	if err != nil {
		return nil, err
	}
	if op != "COPY" && len(more) > 0 {
		return nil, fmt.Errorf("%s takes this table alone: leave More source tables empty", op)
	}
	for _, s := range more {
		switch {
		case s == [2]string{datasetID, tableID}:
			return nil, fmt.Errorf("%s.%s is this table, already a source", datasetID, tableID)
		case dstProject == project && s == [2]string{dstDataset, dstTable}:
			return nil, errors.New("a source is the destination")
		}
	}
	ctx, cancel := context.WithTimeout(ctx, bigqueryJobTimeout)
	defer cancel()
	c, err := p.client(ctx)
	if err != nil {
		return nil, err
	}
	defer c.Close()
	sources := []*bigquery.Table{c.Dataset(datasetID).Table(tableID)}
	for _, s := range more {
		sources = append(sources, c.Dataset(s[0]).Table(s[1]))
	}
	copier := c.DatasetInProject(dstProject, dstDataset).Table(dstTable).CopierFrom(sources...)
	copier.WriteDisposition = bigquery.TableWriteDisposition(write)
	if op != "COPY" {
		copier.OperationType = bigquery.TableCopyOperationType(op)
	}
	if key := strings.TrimSpace(values["kmsKeyName"]); key != "" {
		copier.DestinationEncryptionConfig = &bigquery.EncryptionConfig{KMSKeyName: key}
	}
	job, err := copier.Run(ctx)
	if err != nil {
		return nil, bigqueryRefusal(err)
	}
	return p.finishedJob(ctx, project, job)
}

// Snapshot and Clone on a table's page, and Restore on a table snapshot's,
// as Google's console offers them (#1002): each a copy job with that
// operationType (Copy table's, copyJob), into a destination that does not
// exist, or (Restore) with a write preference. Snapshot's expiration is set
// on the snapshot, after the job, with tables.patch (the official client's
// Copier has no destinationExpirationTime), from the snapshot's
// creationTime: the instance's clock, not this machine's (#1558).
const (
	actSnapshotTable = "snapshottable"
	actCloneTable    = "clonetable"
	actRestoreTable  = "restoretable"
)

// bigquerySnapshotFields are Snapshot's, Clone's and Restore's inputs.
func bigquerySnapshotFields(action string) []console.Field {
	fields := []console.Field{
		{Name: "datasetId", Label: "Destination dataset", Type: "text", Required: true, Pattern: bigqueryDatasetIDPattern,
			Help: "A dataset of this project that exists."},
		{Name: "tableId", Label: "Destination table", Type: "text", Required: true, Pattern: bigqueryTableIDPattern,
			Help: "A table that does not exist."},
	}
	switch action {
	case actSnapshotTable:
		fields = append(fields, console.Field{Name: "expirationHours", Label: "Expiration (hours)", Type: "number",
			Help: "Optional: the snapshot expires this many hours from now. CloudBurrow keeps the expiration time and does not delete the snapshot when it passes."})
	case actRestoreTable:
		fields[1].Help = "WRITE_TRUNCATE below replaces a table that exists."
		fields = append(fields, console.Field{Name: "writeDisposition", Label: "If the destination exists", Type: "select",
			Options: bigqueryCopyWrites, Help: "WRITE_EMPTY refuses a destination that has rows."})
	}
	return fields
}

// snapshotCloneRestore carries out Snapshot, Clone or Restore of
// datasetID.tableID (above).
func (p bigqueryProvider) snapshotCloneRestore(ctx context.Context, project, datasetID, tableID, action string, values map[string]string) (*console.Listing, error) {
	copyValues := map[string]string{"datasetId": values["datasetId"], "tableId": values["tableId"],
		"writeDisposition": values["writeDisposition"]}
	var hours int64
	switch action {
	case actSnapshotTable:
		copyValues["operationType"] = "SNAPSHOT"
		if raw := strings.TrimSpace(values["expirationHours"]); raw != "" {
			n, err := strconv.ParseInt(raw, 10, 64)
			if err != nil || n <= 0 {
				return nil, fmt.Errorf("the expiration is a whole number of hours above 0, not %q", raw)
			}
			hours = n
		}
	case actCloneTable:
		copyValues["operationType"] = "CLONE"
	default:
		copyValues["operationType"] = "RESTORE"
	}
	out, err := p.copyJob(ctx, project, datasetID, tableID, copyValues)
	if err != nil || hours == 0 {
		return out, err
	}
	c, err := p.client(ctx)
	if err != nil {
		return nil, err
	}
	defer c.Close()
	tbl := c.Dataset(strings.TrimSpace(values["datasetId"])).Table(strings.TrimSpace(values["tableId"]))
	// "From now" by the instance's clock, which clock:advance moves and
	// BigQuery's times read (#1487, #1558), not this machine's: the
	// snapshot's creationTime, which the instance stamped as the job made it.
	md, err := tbl.Metadata(ctx)
	if err != nil {
		return nil, fmt.Errorf("the snapshot was made, but its expiration was not set: %w", bigqueryRefusal(err))
	}
	if md.CreationTime.IsZero() {
		return nil, fmt.Errorf("the snapshot was made, but its expiration was not set: tables.get answered no creationTime")
	}
	if _, err := tbl.Update(ctx, bigquery.TableMetadataToUpdate{ExpirationTime: md.CreationTime.Add(time.Duration(hours) * time.Hour)}, ""); err != nil {
		return nil, fmt.Errorf("the snapshot was made, but its expiration was not set: %w", bigqueryRefusal(err))
	}
	return out, nil
}

// finishedJob waits for a job and says how it ended: the API's error if it
// failed, else one row naming it, with what it did.
func (p bigqueryProvider) finishedJob(ctx context.Context, project string, job *bigquery.Job) (*console.Listing, error) {
	status, err := job.Wait(ctx)
	if err != nil {
		return nil, bigqueryRefusal(err)
	}
	if err := status.Err(); err != nil {
		return nil, jobRefusal(err)
	}
	fields := map[string]string{"State": "Succeeded"}
	out := &console.Listing{NameColumn: "Job", Noun: "jobs"}
	switch d := statusDetails(status).(type) {
	case *bigquery.LoadStatistics:
		out.Columns = []string{"State", "Output rows", "Input files"}
		fields["Output rows"] = strconv.FormatInt(d.OutputRows, 10)
		fields["Input files"] = strconv.FormatInt(d.InputFiles, 10)
	case *bigquery.ExtractStatistics:
		out.Columns = []string{"State", "Files written"}
		n := int64(0)
		for _, c := range d.DestinationURIFileCounts {
			n += c
		}
		fields["Files written"] = strconv.FormatInt(n, 10)
	default:
		out.Columns = []string{"State"}
	}
	if len(status.Errors) > 0 {
		noun := "records"
		if len(status.Errors) == 1 {
			noun = "record"
		}
		out.Note = fmt.Sprintf("The job left out %d bad %s; its page lists them.", len(status.Errors), noun)
	}
	out.Items = []console.Resource{{Name: job.ID(), Fields: fields,
		Link: "/bigquery-jobs/" + url.PathEscape(job.ID()) + "?project=" + url.QueryEscape(project)}}
	out.Total = 1
	return out, nil
}

func statusDetails(s *bigquery.JobStatus) bigquery.Statistics {
	if s == nil || s.Statistics == nil {
		return nil
	}
	return s.Statistics.Details
}

// jobRefusal is a failed job's errorResult in the API's words: its message,
// and where it applies when the API says.
func jobRefusal(err error) error {
	var e *bigquery.Error
	if errors.As(err, &e) && e.Message != "" {
		if e.Location != "" && !strings.Contains(e.Message, e.Location) {
			return fmt.Errorf("%s (%s)", e.Message, e.Location)
		}
		return errors.New(e.Message)
	}
	return bigqueryRefusal(err)
}

// ActAtResult implements console.ResultActor: a load and an export answer
// with the job they ran, and Insert rows with Skip invalid rows with the rows
// it skipped (#994); every other action with nothing.
func (p bigqueryProvider) ActAtResult(ctx context.Context, project string, path []string, action string, values map[string]string) (*console.Listing, error) {
	p = p.in(project) // #1764: the project chosen in the toolbar
	if err := p.writable(project); err != nil {
		return nil, err
	}
	path, err := createTableTarget(p.project, path, action, values) // #1861: Create table's Destination
	if err != nil {
		return nil, err
	}
	switch {
	case action == "createtable" && len(path) == 1 && values["source"] == bqSourceGCS:
		// Create table from Google Cloud Storage is a load into a new
		// table (#1861), as Load from Cloud Storage's.
		if err := refuseUnavailable(values, bigqueryTableFields()); err != nil {
			return nil, err
		}
		if t := strings.TrimSpace(values["tableType"]); t != "" && t != "TABLE" {
			return nil, errors.New("a table loaded from Cloud Storage is a native table: choose TABLE")
		}
		load := map[string]string{}
		for _, k := range []string{"uris", "format", "autodetect", "schema", "partitionType", "partitionField", "clusteringFields", "skipLeadingRows"} {
			if v, ok := values[k]; ok {
				load[k] = v
			}
		}
		return p.loadJob(ctx, project, path[0], strings.TrimSpace(values["tableId"]), load)
	case action == "load" && len(path) == 1:
		return p.loadJob(ctx, project, path[0], strings.TrimSpace(values["tableId"]), values)
	case action == "load" && len(path) == 2:
		return p.loadJob(ctx, project, path[0], path[1], values)
	case action == "export" && len(path) == 2:
		return p.exportJob(ctx, project, path[0], path[1], values)
	case action == actCopyTable && len(path) == 2:
		return p.copyJob(ctx, project, path[0], path[1], values)
	case (action == actSnapshotTable || action == actCloneTable || action == actRestoreTable) && len(path) == 2:
		return p.snapshotCloneRestore(ctx, project, path[0], path[1], action, values)
	case action == actLoadFile:
		// Its file is not in a JSON action: the form sends both to the
		// upload route, which calls ActAtFile.
		return nil, errors.New("Load from a file is sent with its file, to /api/actions/bigquery/upload")
	case action == "insertrows" && len(path) == 2:
		return p.insertRows(ctx, path[0], path[1], values)
	}
	return nil, p.ActAt(ctx, project, path, action, values)
}

// --- Job history ----------------------------------------------------------

// bigqueryJobsProvider is the Job history screen: every job of the served
// project, newest first, as jobs.list gives them, and each job's page.
type bigqueryJobsProvider struct {
	bq bigqueryProvider
}

// actRepeatLoad is Repeat load job (#1861).
const actRepeatLoad = "repeatload"

func (bigqueryJobsProvider) ID() string    { return "bigquery-jobs" }
func (bigqueryJobsProvider) Title() string { return "Job history" }

// service is the generated client, whose jobs.list gives each job's
// configuration and errorResult.
func (p bigqueryJobsProvider) service(ctx context.Context) (*bqv2.Service, error) {
	svc, err := bqv2.NewService(ctx, option.WithEndpoint("http://"+p.bq.endpoint), option.WithoutAuthentication())
	if err != nil {
		return nil, fmt.Errorf("cannot reach BigQuery: %w", err)
	}
	return svc, nil
}

func (p bigqueryJobsProvider) List(ctx context.Context, project string) (console.Listing, error) {
	p.bq = p.bq.in(project) // #1764: the project chosen in the toolbar
	base := console.Listing{
		Columns: []string{"Type", "Created", "Duration", "User", "Bytes processed", "Error"}, NameColumn: "Job ID", Noun: "jobs",
		RowsOpenable: true, AlwaysStatus: true,
	}
	if prompt := p.bq.scope(project); prompt != "" {
		base.Prompt = prompt
		return base, nil
	}
	// A list with each job's configuration can make the front read every
	// job from the emulator, which a busy engine answers slowly, so it gets
	// a job's time, not a schema read's (landing run 36434434965).
	ctx, cancel := context.WithTimeout(ctx, bigqueryJobTimeout)
	defer cancel()
	svc, err := p.service(ctx)
	if err != nil {
		base.Unavailable = err.Error()
		return base, nil
	}
	token := ""
	for {
		call := svc.Jobs.List(p.bq.project).Projection("full").MaxResults(int64(bigqueryJobsShown)).Context(ctx)
		if token != "" {
			call = call.PageToken(token)
		}
		page, err := call.Do()
		if projectNotFound(err, p.bq.project) {
			base.Prompt = notServed(p.bq.project) // #1764, as the datasets' screen
			return base, nil
		}
		if err != nil {
			base.Unavailable = "listing jobs: " + bigqueryRefusal(err).Error()
			return base, nil
		}
		for _, j := range page.Jobs {
			if j.JobReference == nil {
				continue
			}
			base.Items = append(base.Items, console.Resource{
				Name:   j.JobReference.JobId,
				Status: listedJobState(j),
				Fields: map[string]string{
					"Type":            jobType(j.Configuration),
					"Created":         jobTime(j.Statistics),
					"Duration":        bqJobDuration(j.Statistics),
					"User":            orDash(j.UserEmail),
					"Bytes processed": jobBytes(j.Statistics),
					"Error":           orDash(errorText(j.ErrorResult)),
				},
			})
			if len(base.Items) >= bigqueryJobsShown {
				base.Note = fmt.Sprintf("Showing the newest %d jobs. There may be more; a client lists them all with jobs.list.", bigqueryJobsShown)
				base.Total = len(base.Items)
				return base, nil
			}
		}
		if page.NextPageToken == "" || page.NextPageToken == token {
			break
		}
		token = page.NextPageToken
	}
	base.Total = len(base.Items)
	if base.Total == 0 {
		base.Note = "No jobs yet: a load, an export or a query job run here or by a client is listed here."
	}
	return base, nil
}

// jobStateWord is a job's state as the list shows it: a DONE job succeeded
// or failed, which the console's colours tell apart.
func jobStateWord(state string, errorResult *bqv2.ErrorProto) string {
	switch {
	case errorResult != nil:
		return "Failed"
	case state == "DONE":
		return "Succeeded"
	case state == "RUNNING":
		return "Running"
	case state == "PENDING":
		return "Pending"
	}
	return orDash(state)
}

// jobType is the configuration's jobType, or the kind of configuration it
// holds when it names none.
func jobType(c *bqv2.JobConfiguration) string {
	switch {
	case c == nil:
		return "—"
	case c.JobType != "":
		return c.JobType
	case c.Load != nil:
		return "LOAD"
	case c.Extract != nil:
		return "EXTRACT"
	case c.Query != nil:
		return "QUERY"
	case c.Copy != nil:
		return "COPY"
	}
	return "—"
}

// millis renders a time in milliseconds since the epoch, as BigQuery gives a
// job's times (#971), or "" for none.
func millis(ms int64) string {
	if ms <= 0 {
		return ""
	}
	return time.UnixMilli(ms).UTC().Format(time.RFC3339)
}

func jobTime(s *bqv2.JobStatistics) string {
	if s == nil {
		return "—"
	}
	return orDash(millis(s.CreationTime))
}

func errorText(e *bqv2.ErrorProto) string {
	if e == nil {
		return ""
	}
	return e.Message
}

// Detail opens one job.
func (p bigqueryJobsProvider) Detail(ctx context.Context, project string, path []string) (console.Detail, error) {
	p.bq = p.bq.in(project) // #1764: the project chosen in the toolbar
	if prompt := p.bq.scope(project); prompt != "" {
		return console.Detail{Prompt: prompt}, nil
	}
	if len(path) != 1 {
		return console.DeeperThan(1, path), nil
	}
	ctx, cancel := context.WithTimeout(ctx, dbTimeout)
	defer cancel()
	job, raw, err := p.getJob(ctx, path[0])
	if err != nil && strings.Contains(err.Error(), "project "+p.bq.project+" is not found") {
		return console.Detail{Prompt: notServed(p.bq.project)}, nil // #1764, as a dataset's page
	}
	if err != nil {
		return console.Detail{Unavailable: "cannot read the job: " + err.Error()}, nil
	}
	return bigqueryJobPage(p.bq.project, job, raw), nil
}

// rawJob is what a job's page needs from jobs.get beyond the generated
// client's decoding: the configuration as the API gave it, and which load
// statistics it reported, since a count left out decodes as 0.
type rawJob struct {
	Configuration json.RawMessage `json:"configuration"`
	Statistics    struct {
		Load  map[string]json.RawMessage `json:"load"`
		Query struct {
			// NumDmlAffectedRows and DmlStats are nil when the job did not
			// report them (#1041).
			NumDmlAffectedRows json.RawMessage            `json:"numDmlAffectedRows"`
			DmlStats           map[string]json.RawMessage `json:"dmlStats"`
		} `json:"query"`
	} `json:"statistics"`
}

// getJob reads jobs.get over REST.
func (p bigqueryJobsProvider) getJob(ctx context.Context, id string) (*bqv2.Job, rawJob, error) {
	u := "http://" + p.bq.endpoint + "/bigquery/v2/projects/" + url.PathEscape(p.bq.project) + "/jobs/" + url.PathEscape(id)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, rawJob{}, err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, rawJob{}, fmt.Errorf("cannot reach BigQuery: %w", err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return nil, rawJob{}, err
	}
	if resp.StatusCode != http.StatusOK {
		var e struct {
			Error struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		if json.Unmarshal(b, &e) == nil && e.Error.Message != "" {
			return nil, rawJob{}, errors.New(e.Error.Message)
		}
		return nil, rawJob{}, fmt.Errorf("jobs.get answered %d", resp.StatusCode)
	}
	var job bqv2.Job
	var raw rawJob
	if err := json.Unmarshal(b, &job); err != nil {
		return nil, rawJob{}, fmt.Errorf("reading the job: %w", err)
	}
	_ = json.Unmarshal(b, &raw)
	return &job, raw, nil
}

// bigqueryJobPage is a job's page: its state, what it was asked to do, what it
// did, and its errors.
func bigqueryJobPage(project string, job *bqv2.Job, raw rawJob) console.Detail {
	var errorResult *bqv2.ErrorProto
	var errs []*bqv2.ErrorProto
	state := ""
	if job.Status != nil {
		errorResult, errs, state = job.Status.ErrorResult, job.Status.Errors, job.Status.State
	}
	word := jobStateWord(state, errorResult)
	typ := jobType(job.Configuration)
	id := ""
	location := ""
	if job.JobReference != nil {
		id, location = job.JobReference.JobId, job.JobReference.Location
	}

	jobProps := []console.Property{
		{Label: "Job ID", Value: project + ":" + id},
		{Label: "Type", Value: typ},
		{Label: "State", Value: orDash(state)},
	}
	if location != "" {
		jobProps = append(jobProps, console.Property{Label: "Location", Value: location})
	}
	if s := job.Statistics; s != nil {
		for _, t := range []struct {
			label string
			ms    int64
		}{{"Created", s.CreationTime}, {"Started", s.StartTime}, {"Ended", s.EndTime}} {
			if v := millis(t.ms); v != "" {
				jobProps = append(jobProps, console.Property{Label: t.label, Value: v})
			}
		}
		if s.StartTime > 0 && s.EndTime >= s.StartTime {
			jobProps = append(jobProps, console.Property{Label: "Duration",
				Value: (time.Duration(s.EndTime-s.StartTime) * time.Millisecond).String()})
		}
	}
	// Google's job details name the user and, for a query, the bytes
	// processed and billed (https://docs.cloud.google.com/bigquery/docs/managing-jobs,
	// #1861).
	// A dash when the engine names no user, as Job history's column has.
	jobProps = append(jobProps, console.Property{Label: "User", Value: orDash(job.UserEmail)})
	// The job's labels (configuration.labels), as bq show -j's Labels
	// column lists them (https://docs.cloud.google.com/bigquery/docs/viewing-labels,
	// read 2026-12-02), e.g. an Agent Platform pipeline run's billing ID
	// label on a BigQuery ML component's job (#2387). Whether Google's
	// console names them on a job's details is not documented: that page
	// has no console tab for jobs (UNVERIFIED, re-read 2026-12-02).
	if job.Configuration != nil && len(job.Configuration.Labels) > 0 {
		jobProps = append(jobProps, console.Property{Label: "Labels", Value: formatLabels(job.Configuration.Labels)})
	}
	if s := job.Statistics; s != nil && (s.Query != nil || s.TotalBytesProcessed > 0) {
		jobProps = append(jobProps, console.Property{Label: "Bytes processed", Value: studioBytes(s.TotalBytesProcessed)})
		if s.Query != nil {
			jobProps = append(jobProps, console.Property{Label: "Bytes billed", Value: studioBytes(s.Query.TotalBytesBilled)})
		}
	}
	if errorResult != nil {
		jobProps = append(jobProps, console.Property{Label: "Error", Value: describeError(errorResult)})
	}
	groups := []console.PropertyGroup{{Heading: "Job", Properties: jobProps}}
	groups = append(groups, configurationGroups(job.Configuration)...)
	if g, ok := statisticsGroup(job.Statistics, raw); ok {
		groups = append(groups, g)
	}

	errList := console.Listing{Columns: []string{"Reason", "Location", "Message"}, NameColumn: "#", Noun: "errors"}
	for i, e := range errs {
		errList.Items = append(errList.Items, console.Resource{Name: strconv.Itoa(i + 1), Fields: map[string]string{
			"Reason": orDash(e.Reason), "Location": orDash(e.Location), "Message": orDash(e.Message),
		}})
	}
	errList.Total = len(errList.Items)
	switch {
	case errList.Total == 0:
		errList.Note = "The job reported no errors."
	case errorResult == nil:
		errList.Note = "The job succeeded and left out these bad records."
	}

	sections := []console.Section{
		{ID: "details", Label: "Details", Kind: console.KindProperties, Groups: groups},
		{ID: "errors", Label: "Errors", Listing: errList},
	}
	if len(raw.Configuration) > 0 {
		var pretty strings.Builder
		var v any
		if json.Unmarshal(raw.Configuration, &v) == nil {
			enc := json.NewEncoder(&pretty)
			enc.SetIndent("", "  ")
			enc.SetEscapeHTML(false)
			_ = enc.Encode(v)
			sections = append(sections, console.Section{ID: "configuration", Label: "Configuration",
				Kind: console.KindText, Text: strings.TrimRight(pretty.String(), "\n")})
		}
	}
	summary := []console.Property{{Label: "Type", Value: typ}, {Label: "State", Value: word}}
	if job.Statistics != nil {
		if v := millis(job.Statistics.CreationTime); v != "" {
			summary = append(summary, console.Property{Label: "Created", Value: v})
		}
	}
	return console.Detail{Summary: summary, Sections: sections}
}

func describeError(e *bqv2.ErrorProto) string {
	s := e.Message
	if e.Reason != "" {
		s = e.Reason + ": " + s
	}
	if e.Location != "" {
		s += " (" + e.Location + ")"
	}
	return s
}

// configurationGroups says what the job was asked to do, per kind.
func configurationGroups(c *bqv2.JobConfiguration) []console.PropertyGroup {
	if c == nil {
		return nil
	}
	add := func(props []console.Property, label, value string) []console.Property {
		if strings.TrimSpace(value) == "" {
			return props
		}
		return append(props, console.Property{Label: label, Value: value})
	}
	table := func(t *bqv2.TableReference) string {
		if t == nil {
			return ""
		}
		return t.ProjectId + "." + t.DatasetId + "." + t.TableId
	}
	var out []console.PropertyGroup
	if q := c.Query; q != nil {
		var props []console.Property
		props = add(props, "Query", q.Query)
		props = add(props, "Destination table", table(q.DestinationTable))
		props = add(props, "Write preference", q.WriteDisposition)
		out = append(out, console.PropertyGroup{Heading: "Query", Properties: props})
	}
	if l := c.Load; l != nil {
		var props []console.Property
		props = add(props, "Source URIs", strings.Join(l.SourceUris, "\n"))
		props = add(props, "File format", l.SourceFormat)
		props = add(props, "Destination table", table(l.DestinationTable))
		props = add(props, "Write preference", l.WriteDisposition)
		if l.Autodetect {
			props = add(props, "Auto-detect the schema", "Yes")
		}
		props = add(props, "Column name character map", l.ColumnNameCharacterMap) // #1547
		if l.Schema != nil && len(l.Schema.Fields) > 0 {
			names := make([]string, len(l.Schema.Fields))
			for i, f := range l.Schema.Fields {
				names[i] = f.Name + " " + f.Type
			}
			props = add(props, "Schema", strings.Join(names, ", "))
		}
		if l.SkipLeadingRows > 0 {
			props = add(props, "Header rows to skip", strconv.FormatInt(l.SkipLeadingRows, 10))
		}
		if l.MaxBadRecords > 0 {
			props = add(props, "Number of errors allowed", strconv.FormatInt(l.MaxBadRecords, 10))
		}
		props = add(props, "Field delimiter", l.FieldDelimiter)
		props = add(props, "Encoding", l.Encoding)
		out = append(out, console.PropertyGroup{Heading: "Load", Properties: props})
	}
	if e := c.Extract; e != nil {
		var props []console.Property
		props = add(props, "Source table", table(e.SourceTable))
		props = add(props, "Destination URIs", strings.Join(e.DestinationUris, "\n"))
		props = add(props, "Export format", e.DestinationFormat)
		props = add(props, "Compression", e.Compression)
		props = add(props, "Field delimiter", e.FieldDelimiter)
		out = append(out, console.PropertyGroup{Heading: "Export", Properties: props})
	}
	if cp := c.Copy; cp != nil {
		var props []console.Property
		props = add(props, "Source table", table(cp.SourceTable))
		props = add(props, "Destination table", table(cp.DestinationTable))
		out = append(out, console.PropertyGroup{Heading: "Copy", Properties: props})
	}
	var kept []console.PropertyGroup
	for _, g := range out {
		if len(g.Properties) > 0 {
			kept = append(kept, g)
		}
	}
	return kept
}

// statisticsGroup is what the job reported doing: a load's counts, each
// only if the job reported it, an export's files, and a query's statement
// type and, for DML, the rows it changed (#1041).
func statisticsGroup(s *bqv2.JobStatistics, raw rawJob) (console.PropertyGroup, bool) {
	if s == nil {
		return console.PropertyGroup{}, false
	}
	var props []console.Property
	if l := s.Load; l != nil {
		for _, c := range []struct {
			key, label string
			n          int64
		}{
			{"outputRows", "Output rows", l.OutputRows},
			{"badRecords", "Bad records", l.BadRecords},
			{"inputFiles", "Input files", l.InputFiles},
			{"inputFileBytes", "Input file bytes", l.InputFileBytes},
		} {
			if _, reported := raw.Statistics.Load[c.key]; reported {
				props = append(props, console.Property{Label: c.label, Value: strconv.FormatInt(c.n, 10)})
			}
		}
	}
	if e := s.Extract; e != nil && len(e.DestinationUriFileCounts) > 0 {
		counts := make([]string, len(e.DestinationUriFileCounts))
		for i, n := range e.DestinationUriFileCounts {
			counts[i] = strconv.FormatInt(n, 10)
		}
		props = append(props, console.Property{Label: "Files written per URI", Value: strings.Join(counts, ", ")})
	}
	if q := s.Query; q != nil {
		if q.StatementType != "" {
			props = append(props, console.Property{Label: "Statement type", Value: q.StatementType})
		}
		props = append(props, dmlProperties(q, raw)...)
	}
	if len(props) == 0 {
		return console.PropertyGroup{}, false
	}
	return console.PropertyGroup{Heading: "Statistics", Properties: props}, true
}

// dmlProperties are a DML job's row counts (#1041), as jobs.get reports
// them since #1008: numDmlAffectedRows, and dmlStats' inserted, updated and
// deleted rows, each only when the job reported it. BigQuery leaves a zero
// count out of dmlStats, so a DELETE that matched nothing shows 0 affected
// rows and no deleted count.
func dmlProperties(q *bqv2.JobStatistics2, raw rawJob) []console.Property {
	var props []console.Property
	if raw.Statistics.Query.NumDmlAffectedRows != nil {
		props = append(props, console.Property{Label: "Affected rows", Value: strconv.FormatInt(q.NumDmlAffectedRows, 10)})
	}
	if d := q.DmlStats; d != nil {
		for _, c := range []struct {
			key, label string
			n          int64
		}{
			{"insertedRowCount", "Inserted rows", d.InsertedRowCount},
			{"updatedRowCount", "Updated rows", d.UpdatedRowCount},
			{"deletedRowCount", "Deleted rows", d.DeletedRowCount},
		} {
			if _, reported := raw.Statistics.Query.DmlStats[c.key]; reported {
				props = append(props, console.Property{Label: c.label, Value: strconv.FormatInt(c.n, 10)})
			}
		}
	}
	return props
}

// Delete implements console.Deleter for a job row: jobs.delete, which
// deletes the job's record and nothing it wrote.
func (p bigqueryJobsProvider) Delete(ctx context.Context, project, name string) error {
	p.bq = p.bq.in(project) // #1764: the project chosen in the toolbar
	if err := p.bq.writable(project); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, dbTimeout)
	defer cancel()
	svc, err := p.service(ctx)
	if err != nil {
		return err
	}
	return bigqueryRefusal(svc.Jobs.Delete(p.bq.project, name).Context(ctx).Do())
}

// DetailActions offers Delete job on a job's page, and Cancel job on one
// that is not done.
func (p bigqueryJobsProvider) DetailActions(ctx context.Context, project string, path []string) []console.Action {
	p.bq = p.bq.in(project) // #1764: the project chosen in the toolbar
	if p.bq.writable(project) != nil || len(path) != 1 {
		return nil
	}
	actions := []console.Action{}
	ctx, cancel := context.WithTimeout(ctx, dbTimeout)
	defer cancel()
	job, _, err := p.getJob(ctx, path[0])
	if err == nil && job.Status != nil && job.Status.State != "DONE" {
		actions = append(actions, console.Action{ID: "cancel", Label: "Cancel job",
			Confirm: "The job is asked to stop; what it has already written stays."})
	}
	// Google's job details offer Open as new query on a query job and
	// Repeat load job on a load job; copy and extract jobs cannot be
	// repeated (#1861, https://docs.cloud.google.com/bigquery/docs/managing-jobs).
	if err == nil && job.Configuration != nil {
		if q := job.Configuration.Query; q != nil && q.Query != "" {
			actions = append(actions, console.Action{ID: "openquery", Label: "Open as new query",
				Href: "/bigquery-studio?query=" + url.QueryEscape(q.Query)})
		}
		if job.Configuration.Load != nil {
			actions = append(actions, console.Action{ID: actRepeatLoad, Label: "Repeat load job",
				Confirm: "The load runs again with the same configuration, as a new job: its rows are written to the table again."})
		}
	}
	return append(actions, console.Action{ID: "delete", Label: "Delete job", Destructive: true, Leaves: true,
		Confirm: "The job's record is deleted: Job history, jobs.get and jobs.list no longer find it. " +
			"Nothing the job wrote is deleted."})
}

// ActAt implements console.PathActor.
func (p bigqueryJobsProvider) ActAt(ctx context.Context, project string, path []string, action string, _ map[string]string) error {
	p.bq = p.bq.in(project) // #1764: the project chosen in the toolbar
	if err := p.bq.writable(project); err != nil {
		return err
	}
	if len(path) != 1 {
		return fmt.Errorf("unknown action %q", action)
	}
	switch action {
	case "delete":
		return p.Delete(ctx, project, path[0])
	case actRepeatLoad:
		ctx, cancel := context.WithTimeout(ctx, bigqueryJobTimeout)
		defer cancel()
		job, _, err := p.getJob(ctx, path[0])
		if err != nil {
			return bigqueryRefusal(err)
		}
		if job.Configuration == nil || job.Configuration.Load == nil {
			return errors.New("only a load job can be repeated")
		}
		svc, err := p.service(ctx)
		if err != nil {
			return err
		}
		again := &bqv2.Job{Configuration: &bqv2.JobConfiguration{Load: job.Configuration.Load, Labels: job.Configuration.Labels}}
		if job.JobReference != nil && job.JobReference.Location != "" {
			again.JobReference = &bqv2.JobReference{ProjectId: p.bq.project, Location: job.JobReference.Location}
		}
		done, err := svc.Jobs.Insert(p.bq.project, again).Context(ctx).Do()
		if err != nil {
			return bigqueryRefusal(err)
		}
		if done.Status != nil && done.Status.ErrorResult != nil {
			return errors.New(done.Status.ErrorResult.Message)
		}
		return nil
	case "cancel":
		ctx, cancel := context.WithTimeout(ctx, dbTimeout)
		defer cancel()
		svc, err := p.service(ctx)
		if err != nil {
			return err
		}
		_, err = svc.Jobs.Cancel(p.bq.project, path[0]).Context(ctx).Do()
		return bigqueryRefusal(err)
	}
	return fmt.Errorf("unknown action %q", action)
}

var (
	_ console.ResultActor = bigqueryProvider{}
	_ console.Driller     = bigqueryJobsProvider{}
	_ console.Deleter     = bigqueryJobsProvider{}
	_ console.PathActor   = bigqueryJobsProvider{}
)

// bqJobDuration is a job's end time less its start time, as Google's job
// details give it (#1861).
func bqJobDuration(s *bqv2.JobStatistics) string {
	if s == nil || s.StartTime <= 0 || s.EndTime < s.StartTime {
		return "—"
	}
	return (time.Duration(s.EndTime-s.StartTime) * time.Millisecond).String()
}

// jobBytes is a job's bytes processed, for a job that reports them.
func jobBytes(s *bqv2.JobStatistics) string {
	if s == nil || (s.Query == nil && s.TotalBytesProcessed == 0) {
		return "—"
	}
	return studioBytes(s.TotalBytesProcessed)
}
