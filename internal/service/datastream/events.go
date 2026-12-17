package datastream

import (
	"bytes"
	"compress/gzip"
	"crypto/sha1" //nolint:gosec // a file name's hash, not a security
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"path"
	"regexp"
	"strconv"
	"strings"
	"time"

	pb "cloud.google.com/go/datastream/apiv1/datastreampb"
	"github.com/linkedin/goavro/v2"
)

// The event format (https://docs.cloud.google.com/datastream/docs/events-and-streams,
// re-read 2026-12-16): stream_name, read_method, object, uuid,
// read_timestamp, source_timestamp, schema_key, sort_keys,
// source_metadata (MySQL: database, table, change_type, is_deleted,
// primary_keys, log_file and log_position, or binlog_file,
// binlog_position and gtid for the GTID method; PostgreSQL: schema,
// table, change_type, is_deleted, primary_keys, tx_id, lsn) and payload,
// the whole row. Google's one example (Oracle's) writes object as
// SCHEMA.TABLE and the timestamps as text; the payload's value forms for
// MySQL and PostgreSQL are UNVERIFIED (no published example): numbers as
// JSON numbers, NUMERIC/DECIMAL as JSON numbers, binary as base64,
// DATETIME and TIMESTAMP as RFC 3339 text.

const timeLayout = "2006-01-02T15:04:05.000Z"

var nonAlnum = regexp.MustCompile(`[^A-Za-z0-9]`)

// fieldName is a column's name in a file: "Each non-alphanumeric character
// in a source column name is replaced by an underscore" (Cloud Storage
// destination).
func fieldName(s string) string { return nonAlnum.ReplaceAllString(s, "_") }

// event is a change as Datastream writes it.
type event struct {
	c          change
	stream     string
	uuid       string
	readTime   time.Time
	mysql      bool
	gtid       bool
	schemaKey  string
	objectPath string
}

// objectName is the event's object: SCHEMA.TABLE, as Google's example.
func objectName(t *table) string { return t.Schema + "." + t.Name }

// objectFolder is the object's folder in a bucket: "the schema name
// followed by the table name (separated by an underscore '_')".
func objectFolder(t *table) string { return t.Schema + "_" + t.Name }

func (e event) sourceMetadata() map[string]any {
	c := e.c
	m := map[string]any{"table": c.table.Name, "change_type": c.changeType,
		"is_deleted": c.changeType == "DELETE" || c.changeType == "UPDATE-DELETE", "primary_keys": c.table.primaryKeys()}
	if e.mysql {
		m["database"] = c.table.Schema
		if e.gtid {
			m["binlog_file"], m["binlog_position"], m["gtid"] = c.meta["log_file"], c.meta["log_position"], c.meta["gtid"]
		} else {
			m["log_file"], m["log_position"] = c.meta["log_file"], c.meta["log_position"]
		}
	} else {
		m["schema"] = c.table.Schema
		m["tx_id"], m["lsn"] = c.meta["tx_id"], c.meta["lsn"]
	}
	return m
}

// jsonValue is a value's JSON form.
func jsonValue(v any) any {
	switch x := v.(type) {
	case nil:
		return nil
	case decimal:
		return json.Number(string(x))
	case []byte:
		return base64.StdEncoding.EncodeToString(x)
	case time.Time:
		return x.UTC().Format(time.RFC3339Nano)
	case float64:
		if math.IsNaN(x) || math.IsInf(x, 0) {
			return strconv.FormatFloat(x, 'g', -1, 64)
		}
	}
	return v
}

func (e event) sortKeys() []any {
	out := make([]any, len(e.c.sortKeys))
	copy(out, e.c.sortKeys)
	return out
}

// jsonRecord is the event as a line of a JSON file.
func (e event) jsonRecord() map[string]any {
	payload := map[string]any{}
	for _, col := range e.c.table.Columns {
		if v, ok := e.c.values[col.Name]; ok {
			payload[fieldName(col.Name)] = jsonValue(v)
		}
	}
	return map[string]any{
		"uuid": e.uuid, "read_timestamp": e.readTime.UTC().Format(timeLayout),
		"source_timestamp": e.c.sourceTime.UTC().Format(timeLayout), "object": objectName(e.c.table),
		"read_method": e.c.readMethod, "stream_name": e.stream, "schema_key": e.schemaKey,
		"sort_keys": e.sortKeys(), "source_metadata": e.sourceMetadata(), "payload": payload,
	}
}

// schemaKey is the table's unified schema's identifier: a hash of its
// columns and types.
func schemaKey(t *table) string {
	h := sha1.New() //nolint:gosec
	for _, c := range t.Columns {
		fmt.Fprintf(h, "%s:%s:%v\n", c.Name, c.Type, c.Nullable)
	}
	return hex.EncodeToString(h.Sum(nil))
}

// avroType is a column's Avro type (UNVERIFIED: Datastream's unified
// types are not published): integers long, floating point double,
// booleans boolean, binary bytes, the rest (NUMERIC, dates, times) string.
// Docs re-read 2026-12-16 (#3040), still unanswered.
func avroType(c column) string {
	switch c.Type {
	case "tinyint", "smallint", "mediumint", "int", "integer", "year", "bit", "int2", "int4", "int8", "bigint", "oid", "serial", "bigserial", "smallserial":
		if c.Type == "bigint" && strings.Contains(c.Full, "unsigned") {
			return "string"
		}
		return "long"
	case "float", "double", "real", "double precision", "float4", "float8":
		return "double"
	case "boolean", "bool":
		return "boolean"
	case "binary", "varbinary", "tinyblob", "blob", "mediumblob", "longblob", "bytea":
		return "bytes"
	}
	return "string"
}

// avroSchema is the table's events' Avro schema.
func avroSchema(t *table, mysql, gtid bool) string {
	var payload []map[string]any
	for _, c := range t.Columns {
		payload = append(payload, map[string]any{"name": fieldName(c.Name), "type": []any{"null", avroType(c)}, "default": nil})
	}
	str := func(n string) map[string]any {
		return map[string]any{"name": n, "type": []any{"null", "string"}, "default": nil}
	}
	lng := func(n string) map[string]any {
		return map[string]any{"name": n, "type": []any{"null", "long"}, "default": nil}
	}
	meta := []map[string]any{str("table"), str("change_type"), {"name": "is_deleted", "type": "boolean"},
		{"name": "primary_keys", "type": map[string]any{"type": "array", "items": "string"}}}
	if mysql {
		meta = append(meta, str("database"))
		if gtid {
			meta = append(meta, str("binlog_file"), lng("binlog_position"), str("gtid"))
		} else {
			meta = append(meta, str("log_file"), lng("log_position"))
		}
	} else {
		meta = append(meta, str("schema"), str("tx_id"), str("lsn"))
	}
	ts := map[string]any{"type": "long", "logicalType": "timestamp-millis"}
	name := "datastream_" + fieldName(t.Schema) + "_" + fieldName(t.Name)
	s := map[string]any{"type": "record", "name": name, "namespace": "com.google.cloud.datastream.v1", "fields": []any{
		map[string]any{"name": "uuid", "type": "string"},
		map[string]any{"name": "read_timestamp", "type": ts},
		map[string]any{"name": "source_timestamp", "type": ts},
		map[string]any{"name": "object", "type": "string"},
		map[string]any{"name": "read_method", "type": "string"},
		map[string]any{"name": "stream_name", "type": "string"},
		map[string]any{"name": "schema_key", "type": "string"},
		map[string]any{"name": "sort_keys", "type": map[string]any{"type": "array", "items": []any{"string", "long"}}},
		map[string]any{"name": "source_metadata", "type": map[string]any{"type": "record", "name": "source_metadata", "fields": meta}},
		map[string]any{"name": "payload", "type": map[string]any{"type": "record", "name": "payload", "fields": payload}},
	}}
	b, _ := json.Marshal(s)
	return string(b)
}

func avroUnion(typ string, v any) any {
	if v == nil {
		return nil
	}
	return map[string]any{typ: v}
}

func avroValue(c column, v any) any {
	if v == nil {
		return nil
	}
	typ := avroType(c)
	switch typ {
	case "long":
		switch x := v.(type) {
		case int64:
			return avroUnion(typ, x)
		case uint64:
			return avroUnion(typ, int64(x))
		case bool:
			if x {
				return avroUnion(typ, int64(1))
			}
			return avroUnion(typ, int64(0))
		}
	case "double":
		if x, ok := v.(float64); ok {
			return avroUnion(typ, x)
		}
	case "boolean":
		if x, ok := v.(bool); ok {
			return avroUnion(typ, x)
		}
	case "bytes":
		if x, ok := v.([]byte); ok {
			return avroUnion(typ, x)
		}
	}
	switch x := v.(type) {
	case time.Time:
		return avroUnion("string", x.UTC().Format(time.RFC3339Nano))
	case []byte:
		return avroUnion("string", string(x))
	case decimal:
		return avroUnion("string", string(x))
	}
	return avroUnion("string", fmt.Sprint(v))
}

func (e event) avroRecord() map[string]any {
	payload := map[string]any{}
	for _, col := range e.c.table.Columns {
		payload[fieldName(col.Name)] = avroValue(col, e.c.values[col.Name])
	}
	meta := e.sourceMetadata()
	am := map[string]any{"table": avroUnion("string", meta["table"]), "change_type": avroUnion("string", meta["change_type"]),
		"is_deleted": meta["is_deleted"], "primary_keys": meta["primary_keys"]}
	if e.mysql {
		am["database"] = avroUnion("string", meta["database"])
		for _, k := range []string{"log_file", "binlog_file", "gtid"} {
			if v, ok := meta[k]; ok {
				am[k] = avroUnion("string", nonEmpty(v))
			}
		}
		for _, k := range []string{"log_position", "binlog_position"} {
			if v, ok := meta[k]; ok {
				am[k] = avroUnion("long", toInt64(v))
			}
		}
	} else {
		am["schema"] = avroUnion("string", meta["schema"])
		am["tx_id"] = avroUnion("string", nonEmpty(meta["tx_id"]))
		am["lsn"] = avroUnion("string", nonEmpty(meta["lsn"]))
	}
	var sk []any
	for _, k := range e.c.sortKeys {
		switch x := k.(type) {
		case int64:
			sk = append(sk, map[string]any{"long": x})
		default:
			sk = append(sk, map[string]any{"string": fmt.Sprint(x)})
		}
	}
	if sk == nil {
		sk = []any{}
	}
	return map[string]any{"uuid": e.uuid, "read_timestamp": e.readTime.UTC(), "source_timestamp": e.c.sourceTime.UTC(),
		"object": objectName(e.c.table), "read_method": e.c.readMethod, "stream_name": e.stream, "schema_key": e.schemaKey,
		"sort_keys": sk, "source_metadata": am, "payload": payload}
}

func nonEmpty(v any) any {
	if v == nil {
		return nil
	}
	if s := fmt.Sprint(v); s != "" {
		return s
	}
	return nil
}

func toInt64(v any) any {
	switch x := v.(type) {
	case int64:
		return x
	case int:
		return int64(x)
	case uint32:
		return int64(x)
	}
	return nil
}

// fileFormat is how a Cloud Storage stream writes its files.
type fileFormat struct {
	avro   bool
	gzip   bool
	schema bool // a .schema file beside each JSON file (AVRO_SCHEMA_FILE)
}

func formatOf(g *pb.GcsDestinationConfig) fileFormat {
	if g.GetAvroFileFormat() != nil {
		return fileFormat{avro: true}
	}
	j := g.GetJsonFileFormat()
	return fileFormat{gzip: j.GetCompression() == pb.JsonFileFormat_GZIP, schema: j.GetSchemaFileFormat() == pb.JsonFileFormat_AVRO_SCHEMA_FILE}
}

// encode writes events as one file's bytes.
func (f fileFormat) encode(t *table, mysql, gtid bool, evs []event) ([]byte, string, error) {
	if f.avro {
		var buf bytes.Buffer
		w, err := goavro.NewOCFWriter(goavro.OCFConfig{W: &buf, Schema: avroSchema(t, mysql, gtid)})
		if err != nil {
			return nil, "", err
		}
		recs := make([]any, 0, len(evs))
		for _, e := range evs {
			recs = append(recs, e.avroRecord())
		}
		if err := w.Append(recs); err != nil {
			return nil, "", err
		}
		return buf.Bytes(), "application/octet-stream", nil
	}
	var buf bytes.Buffer
	for _, e := range evs {
		b, err := json.Marshal(e.jsonRecord())
		if err != nil {
			return nil, "", err
		}
		buf.Write(b)
		buf.WriteByte('\n')
	}
	if !f.gzip {
		return buf.Bytes(), "application/json", nil
	}
	var z bytes.Buffer
	zw := gzip.NewWriter(&z)
	_, _ = zw.Write(buf.Bytes())
	_ = zw.Close()
	return z.Bytes(), "application/gzip", nil
}

func (f fileFormat) ext() string {
	switch {
	case f.avro:
		return ".avro"
	case f.gzip:
		return ".jsonl.gz"
	}
	return ".jsonl"
}

// filePath is a file's object name: "[prefix]/[object name]/yyyy/mm/dd/hh/mm/[filename]",
// the minute the source timestamp of its first event. The file name's
// form (a hash, the read method and numbers) is UNVERIFIED: no page
// publishes it.
// Docs re-read 2026-12-16 (#3040), still unanswered.
func filePath(prefix string, t *table, first time.Time, hash, readMethod string, seq, n int, f fileFormat) string {
	first = first.UTC()
	dir := path.Join(strings.Trim(prefix, "/"), objectFolder(t), first.Format("2006/01/02/15/04"))
	name := fmt.Sprintf("%s_%s_%d_%d_%d%s", hash, readMethod, first.Unix(), seq, n, f.ext())
	return strings.TrimPrefix(dir+"/"+name, "/")
}

// ---- BigQuery ----

// bqType is a source column's BigQuery type (Datastream's type mapping,
// https://docs.cloud.google.com/datastream/docs/bq-map-data-types,
// re-read 2026-12-16). TIME and INTERVAL map to BigQuery's INTERVAL there; this
// BigQuery writes them as STRING (UNVERIFIED in its emulator).
func bqType(c column, mysql bool) string {
	t := c.Type
	if mysql {
		switch t {
		case "bigint":
			if strings.Contains(c.Full, "unsigned") {
				return "NUMERIC"
			}
			return "INT64"
		case "bit", "bool", "boolean", "int", "integer", "mediumint", "smallint", "tinyint", "year":
			return "INT64"
		case "binary", "blob", "longblob", "mediumblob", "tinyblob", "varbinary":
			return "STRING"
		case "date":
			return "DATE"
		case "datetime":
			return "DATETIME"
		case "timestamp":
			return "TIMESTAMP"
		case "decimal", "numeric":
			if c.Precision <= 38 && c.Scale <= 9 {
				return "NUMERIC"
			}
			return "BIGNUMERIC"
		case "double", "float", "real":
			return "FLOAT64"
		case "json":
			return "JSON"
		}
		return "STRING"
	}
	switch t {
	case "array", "json", "jsonb":
		return "JSON"
	case "bigint", "integer", "smallint", "oid":
		return "INT64"
	case "bit", "bit varying", "bytea":
		return "BYTES"
	case "boolean":
		return "BOOL"
	case "date":
		return "DATE"
	case "double precision", "real", "money":
		return "FLOAT64"
	case "numeric":
		if c.Precision == 0 {
			return "STRING"
		}
		if c.Precision <= 38 && c.Scale <= 9 {
			return "NUMERIC"
		}
		return "BIGNUMERIC"
	case "timestamp without time zone", "timestamp with time zone":
		return "TIMESTAMP"
	case "time without time zone", "time with time zone":
		return "TIME"
	}
	return "STRING"
}

// bqSchema is a table's BigQuery schema: its columns and
// datastream_metadata, which in merge mode is uuid and source_timestamp
// (and is_deleted without a primary key), and in append-only mode adds
// change_sequence_number, change_type and sort_keys.
func bqSchema(t *table, mysql, merge bool) []BQField {
	var out []BQField
	for _, c := range t.Columns {
		out = append(out, BQField{Name: fieldName(c.Name), Type: bqType(c, mysql)})
	}
	meta := []BQField{{Name: "uuid", Type: "STRING"}, {Name: "source_timestamp", Type: "INT64"}}
	switch {
	case merge && len(t.primaryKeys()) == 0:
		meta = append(meta, BQField{Name: "is_deleted", Type: "BOOL"})
	case !merge:
		meta = append(meta, BQField{Name: "change_sequence_number", Type: "STRING"}, BQField{Name: "change_type", Type: "STRING"},
			BQField{Name: "sort_keys", Type: "STRING", Repeated: true})
	}
	return append(out, BQField{Name: "datastream_metadata", Type: "RECORD", Fields: meta})
}

// bqValue is a value as a BigQuery row's: MySQL's binary as hex text.
func bqValue(c column, mysql bool, v any) any {
	switch x := v.(type) {
	case nil:
		return nil
	case decimal:
		return string(x)
	case []byte:
		if bqType(c, mysql) == "STRING" {
			return hex.EncodeToString(x)
		}
		return x
	case time.Time:
		if bqType(c, mysql) == "DATETIME" {
			return x.Format("2006-01-02 15:04:05.999999")
		}
		return x.UTC()
	case uint64:
		return strconv.FormatUint(x, 10)
	case bool:
		if bqType(c, mysql) == "INT64" {
			if x {
				return int64(1)
			}
			return int64(0)
		}
	}
	return v
}

// bqRow is the event as a BigQuery row.
func (e event) bqRow(merge bool, seq int64) map[string]any {
	row := map[string]any{}
	for _, c := range e.c.table.Columns {
		if v, ok := e.c.values[c.Name]; ok {
			row[fieldName(c.Name)] = bqValue(c, e.mysql, v)
		}
	}
	meta := map[string]any{"uuid": e.uuid, "source_timestamp": e.c.sourceTime.UnixMilli()}
	deleted := e.c.changeType == "DELETE" || e.c.changeType == "UPDATE-DELETE"
	nopk := len(e.c.table.primaryKeys()) == 0
	switch {
	case merge && nopk:
		meta["is_deleted"] = deleted
	case !merge:
		meta["change_sequence_number"] = fmt.Sprintf("%016x", seq)
		meta["change_type"] = e.c.changeType
		sk := []string{}
		for _, k := range e.c.sortKeys {
			sk = append(sk, fmt.Sprint(k))
		}
		meta["sort_keys"] = sk
	}
	row["datastream_metadata"] = meta
	if merge && !nopk {
		row["_deleted"] = deleted
	}
	return row
}

// bqName is a table's or dataset's name: ".", "$", "/", "@" and "+"
// become "_".
func bqName(s string) string {
	return strings.NewReplacer(".", "_", "$", "_", "/", "_", "@", "_", "+", "_").Replace(s)
}
