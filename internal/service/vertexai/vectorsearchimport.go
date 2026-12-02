package vertexai

// An index's batch import (#2360): the files under metadata.contentsDeltaUri,
// as "Input data format and structure" lays them out
// (https://docs.cloud.google.com/vertex-ai/docs/vector-search/setup/format-structure,
// read 2026-12-01):
//
//   - data files directly under the URI, named *.json (one JSON object a
//     line), *.csv or *.avro; at most 5000; gzip is not read, and "Other
//     subdirectories aren't allowed";
//   - a delete subdirectory of text files, one datapoint ID a line, whose
//     IDs the import removes; an ID may not be both upserted and deleted;
//   - a record: id, embedding (dense), sparse_embedding {values,
//     dimensions}, restricts [{namespace, allow, deny}], numeric_restricts
//     [{namespace, value_int | value_float | value_double}] (no op in a
//     datapoint), crowding_tag, embedding_metadata;
//   - a CSV record: ID, the dense values, then dimension:value sparse
//     values, then name=value token restricts (name=!value denies),
//     #name=VALUE numeric restricts whose suffix i, f or d is the type,
//     and crowding_tag=TAG;
//   - with isCompleteOverwrite, the import replaces the index's datapoints.
//
// An invalid record is counted in the operation's content_validation_stats
// with its error, and the valid ones are imported (UNVERIFIED (re-read 2026-12-01): Google
// documents the statistics, not whether an import with invalid records
// fails; one with no valid record and nothing to delete fails here).

import (
	"bufio"
	"bytes"
	"context"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"path"
	"strconv"
	"strings"

	"cloud.google.com/go/aiplatform/apiv1/aiplatformpb"
	"github.com/linkedin/goavro/v2"
	"google.golang.org/protobuf/types/known/structpb"

	"github.com/cloudburrow/cloudburrow/internal/apierror"
)

type recErr = aiplatformpb.NearestNeighborSearchOperationMetadata_RecordError_RecordErrorType

const (
	errJSON     = aiplatformpb.NearestNeighborSearchOperationMetadata_RecordError_INVALID_JSON_SYNTAX
	errCSV      = aiplatformpb.NearestNeighborSearchOperationMetadata_RecordError_INVALID_CSV_SYNTAX
	errAvro     = aiplatformpb.NearestNeighborSearchOperationMetadata_RecordError_INVALID_AVRO_SYNTAX
	errID       = aiplatformpb.NearestNeighborSearchOperationMetadata_RecordError_INVALID_EMBEDDING_ID
	errSize     = aiplatformpb.NearestNeighborSearchOperationMetadata_RecordError_EMBEDDING_SIZE_MISMATCH
	errNS       = aiplatformpb.NearestNeighborSearchOperationMetadata_RecordError_NAMESPACE_MISSING
	errParse    = aiplatformpb.NearestNeighborSearchOperationMetadata_RecordError_PARSING_ERROR
	errOp       = aiplatformpb.NearestNeighborSearchOperationMetadata_RecordError_OP_IN_DATAPOINT
	errMulti    = aiplatformpb.NearestNeighborSearchOperationMetadata_RecordError_MULTIPLE_VALUES
	errNumeric  = aiplatformpb.NearestNeighborSearchOperationMetadata_RecordError_INVALID_NUMERIC_VALUE
	errSparseD  = aiplatformpb.NearestNeighborSearchOperationMetadata_RecordError_INVALID_SPARSE_DIMENSIONS
	errSparse   = aiplatformpb.NearestNeighborSearchOperationMetadata_RecordError_INVALID_SPARSE_EMBEDDING
	errEmbed    = aiplatformpb.NearestNeighborSearchOperationMetadata_RecordError_INVALID_EMBEDDING
	errEmpty    = aiplatformpb.NearestNeighborSearchOperationMetadata_RecordError_EMPTY_LINE
	errEncoding = aiplatformpb.NearestNeighborSearchOperationMetadata_RecordError_INVALID_ENCODING
)

// vsRecordError is one invalid record.
type vsRecordError struct {
	typ recErr
	msg string
}

func (e *vsRecordError) Error() string { return e.msg }

func recordErr(t recErr, format string, a ...any) *vsRecordError {
	return &vsRecordError{typ: t, msg: fmt.Sprintf(format, a...)}
}

// vsMaxPartialErrors bounds the record errors one file's statistics keep.
const vsMaxPartialErrors = 50

// vsCheckURI checks a contentsDeltaUri: a gs:// directory.
func vsCheckURI(uri string) error {
	rest, ok := strings.CutPrefix(uri, "gs://")
	bucket, _, _ := strings.Cut(rest, "/")
	if !ok || bucket == "" {
		return apierror.InvalidArgument("index.metadata.contentsDeltaUri %q must be a Cloud Storage directory, gs://BUCKET/PATH", uri)
	}
	return nil
}

// importInto reads cfg's contentsDeltaUri into v: on create, or with
// isCompleteOverwrite, its datapoints become the files'; otherwise the
// files' are upserted and the delete files' IDs removed.
func (st *vsStore) importInto(ctx context.Context, v *vsIndex, cfg vsConfig, create bool) (*aiplatformpb.NearestNeighborSearchOperationMetadata, error) {
	st.mu.Lock()
	objects := st.objects
	sp := v.space
	st.mu.Unlock()
	if objects == nil {
		return nil, apierror.FailedPrecondition("index.metadata.contentsDeltaUri is read from Cloud Storage, which this instance does not serve")
	}
	rest := strings.TrimPrefix(cfg.contentsDeltaURI, "gs://")
	bucket, prefix, _ := strings.Cut(rest, "/")
	prefix = strings.TrimSuffix(prefix, "/")
	if prefix != "" {
		prefix += "/"
	}
	names, err := objects.ListObjects(ctx, bucket, prefix)
	if err != nil {
		return nil, apierror.FailedPrecondition("reading contentsDeltaUri %s: %v", cfg.contentsDeltaURI, err)
	}
	var data, deletes []string
	for _, n := range names {
		rel := strings.TrimPrefix(n, prefix)
		if rel == "" || strings.HasSuffix(rel, "/") {
			continue // a folder placeholder
		}
		dir, file := path.Split(rel)
		switch dir {
		case "":
			switch strings.ToLower(path.Ext(file)) {
			case ".json", ".csv", ".avro":
				data = append(data, n)
			default:
				return nil, apierror.InvalidArgument("contentsDeltaUri %s holds %s: a data file's name ends in .json, .csv or .avro "+
					"(gzip is not supported)", cfg.contentsDeltaURI, "gs://"+bucket+"/"+n)
			}
		case "delete/":
			deletes = append(deletes, n)
		default:
			return nil, apierror.InvalidArgument("contentsDeltaUri %s has the subdirectory %s: only data files and a delete subdirectory are allowed",
				cfg.contentsDeltaURI, "gs://"+bucket+"/"+prefix+strings.TrimSuffix(dir, "/"))
		}
	}
	if len(data)+len(deletes) > vsMaxFiles {
		return nil, apierror.InvalidArgument("contentsDeltaUri %s holds %d files; at most %d are read", cfg.contentsDeltaURI, len(data)+len(deletes), vsMaxFiles)
	}
	meta := &aiplatformpb.NearestNeighborSearchOperationMetadata{}
	upserts := map[string]*aiplatformpb.IndexDatapoint{}
	valid := 0
	for _, n := range data {
		b, err := objects.ReadObject(ctx, bucket, n, 0)
		if err != nil {
			return meta, apierror.FailedPrecondition("reading gs://%s/%s: %v", bucket, n, err)
		}
		meta.DataBytesCount += int64(len(b))
		stats := &aiplatformpb.NearestNeighborSearchOperationMetadata_ContentValidationStats{SourceGcsUri: "gs://" + bucket + "/" + n}
		meta.ContentValidationStats = append(meta.ContentValidationStats, stats)
		add := func(dp *aiplatformpb.IndexDatapoint, raw string, rerr *vsRecordError) {
			sparse := dp != nil && len(dp.GetSparseEmbedding().GetDimensions()) > 0
			if rerr == nil {
				if err := sp.checkDatapoint("datapoint", dp, true); err != nil {
					t := errEmbed
					if strings.Contains(err.Error(), "dimensions; the index has") {
						t = errSize
					}
					rerr = recordErr(t, "%s", apierror.From(err).Message)
				}
			}
			if rerr == nil {
				if _, dup := upserts[dp.GetDatapointId()]; dup {
					rerr = recordErr(errID, "datapoint %q appears more than once in the batch", dp.GetDatapointId())
				}
			}
			if rerr != nil {
				if sparse {
					stats.InvalidSparseRecordCount++
				} else {
					stats.InvalidRecordCount++
				}
				if len(stats.PartialErrors) < vsMaxPartialErrors {
					re := &aiplatformpb.NearestNeighborSearchOperationMetadata_RecordError{ErrorType: rerr.typ, ErrorMessage: rerr.msg,
						SourceGcsUri: stats.SourceGcsUri, RawRecord: raw}
					if dp != nil {
						re.EmbeddingId = dp.GetDatapointId()
					}
					stats.PartialErrors = append(stats.PartialErrors, re)
				}
				return
			}
			if sparse {
				stats.ValidSparseRecordCount++
			}
			if len(dp.GetFeatureVector()) > 0 || !sparse {
				stats.ValidRecordCount++
			}
			upserts[dp.GetDatapointId()] = dp
			valid++
		}
		switch strings.ToLower(path.Ext(n)) {
		case ".json":
			parseVSJSON(b, add)
		case ".csv":
			parseVSCSV(b, add)
		case ".avro":
			if err := parseVSAvro(b, add); err != nil {
				return meta, apierror.InvalidArgument("gs://%s/%s is not an Avro object container file: %v", bucket, n, err)
			}
		}
	}
	var removals []string
	for _, n := range deletes {
		b, err := objects.ReadObject(ctx, bucket, n, 0)
		if err != nil {
			return meta, apierror.FailedPrecondition("reading gs://%s/%s: %v", bucket, n, err)
		}
		meta.DataBytesCount += int64(len(b))
		sc := bufio.NewScanner(bytes.NewReader(b))
		sc.Buffer(make([]byte, 64<<10), 1<<20)
		for sc.Scan() {
			id := strings.TrimSpace(sc.Text())
			if id == "" {
				continue
			}
			if _, both := upserts[id]; both {
				return meta, apierror.InvalidArgument("datapoint %q is both in a data file and in gs://%s/%s: an ID cannot be upserted and deleted in one batch",
					id, bucket, n)
			}
			removals = append(removals, id)
		}
	}
	if valid == 0 && len(removals) == 0 {
		var first string
		for _, s := range meta.ContentValidationStats {
			if len(s.GetPartialErrors()) > 0 {
				first = ": " + s.GetPartialErrors()[0].GetErrorMessage() + " (" + s.GetSourceGcsUri() + ")"
				break
			}
		}
		if len(data) == 0 {
			return meta, apierror.InvalidArgument("contentsDeltaUri %s holds no .json, .csv or .avro data file and no delete file", cfg.contentsDeltaURI)
		}
		return meta, apierror.InvalidArgument("contentsDeltaUri %s holds no valid record%s", cfg.contentsDeltaURI, first)
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	if create || cfg.completeOverwrite {
		v.points = map[string]*vsPoint{}
	}
	for id, dp := range upserts {
		v.points[id] = newVSPoint(sp, dp)
	}
	for _, id := range removals {
		delete(v.points, id)
	}
	return meta, nil
}

// ---- records

// vsRecord converts a JSON or Avro record (its field names the format's)
// to a datapoint.
func vsRecord(m map[string]any) (*aiplatformpb.IndexDatapoint, *vsRecordError) {
	dp := &aiplatformpb.IndexDatapoint{}
	switch id := m["id"].(type) {
	case string:
		dp.DatapointId = id
	case json.Number:
		dp.DatapointId = id.String()
	case nil:
		return nil, recordErr(errID, "the record has no id")
	default:
		return nil, recordErr(errID, "the record's id is not a string")
	}
	if dp.DatapointId == "" {
		return nil, recordErr(errID, "the record's id is empty")
	}
	if e, ok := m["embedding"]; ok && e != nil {
		vals, err := floats(e)
		if err != nil {
			return dp, recordErr(errEmbed, "embedding: %v", err)
		}
		dp.FeatureVector = vals
	}
	if se, ok := unwrap(m["sparse_embedding"]).(map[string]any); ok {
		vals, err := floats(unwrap(se["values"]))
		if err != nil {
			return dp, recordErr(errSparse, "sparse_embedding.values: %v", err)
		}
		dims, err := ints(unwrap(se["dimensions"]))
		if err != nil {
			return dp, recordErr(errSparseD, "sparse_embedding.dimensions: %v", err)
		}
		if len(vals) != len(dims) {
			return dp, recordErr(errSparse, "sparse_embedding has %d values and %d dimensions", len(vals), len(dims))
		}
		if len(dims) > 0 {
			dp.SparseEmbedding = &aiplatformpb.IndexDatapoint_SparseEmbedding{Values: vals, Dimensions: dims}
		}
	}
	if rs, ok := unwrap(m["restricts"]).([]any); ok {
		for _, r := range rs {
			rm, ok := unwrap(r).(map[string]any)
			if !ok {
				return dp, recordErr(errParse, "a restricts entry is not an object")
			}
			ns, _ := rm["namespace"].(string)
			if ns == "" {
				return dp, recordErr(errNS, "a restricts entry has no namespace")
			}
			allow, err := strs(unwrap(rm["allow"]))
			if err != nil {
				return dp, recordErr(errParse, "restricts %q allow: %v", ns, err)
			}
			deny, err := strs(unwrap(rm["deny"]))
			if err != nil {
				return dp, recordErr(errParse, "restricts %q deny: %v", ns, err)
			}
			dp.Restricts = append(dp.Restricts, &aiplatformpb.IndexDatapoint_Restriction{Namespace: ns, AllowList: allow, DenyList: deny})
		}
	}
	if rs, ok := unwrap(m["numeric_restricts"]).([]any); ok {
		seen := map[string]bool{}
		for _, r := range rs {
			rm, ok := unwrap(r).(map[string]any)
			if !ok {
				return dp, recordErr(errParse, "a numeric_restricts entry is not an object")
			}
			ns, _ := rm["namespace"].(string)
			if ns == "" {
				return dp, recordErr(errNS, "a numeric_restricts entry has no namespace")
			}
			if _, ok := rm["op"]; ok {
				return dp, recordErr(errOp, "numeric_restricts %q sets op, which only a query sets", ns)
			}
			if seen[ns] {
				return dp, recordErr(errMulti, "numeric_restricts names %q more than once", ns)
			}
			seen[ns] = true
			nr := &aiplatformpb.IndexDatapoint_NumericRestriction{Namespace: ns}
			n := 0
			for _, k := range []string{"value_int", "value_float", "value_double"} {
				raw := unwrap(rm[k])
				if raw == nil {
					continue
				}
				n++
				f, err := number(raw)
				if err != nil {
					return dp, recordErr(errNumeric, "numeric_restricts %q %s: %v", ns, k, err)
				}
				switch k {
				case "value_int":
					if f != math.Trunc(f) {
						return dp, recordErr(errNumeric, "numeric_restricts %q value_int %v is not an integer", ns, f)
					}
					nr.Value = &aiplatformpb.IndexDatapoint_NumericRestriction_ValueInt{ValueInt: int64(f)}
					if jn, ok := raw.(json.Number); ok {
						if i, err := jn.Int64(); err == nil {
							nr.Value = &aiplatformpb.IndexDatapoint_NumericRestriction_ValueInt{ValueInt: i}
						}
					}
				case "value_float":
					nr.Value = &aiplatformpb.IndexDatapoint_NumericRestriction_ValueFloat{ValueFloat: float32(f)}
				default:
					nr.Value = &aiplatformpb.IndexDatapoint_NumericRestriction_ValueDouble{ValueDouble: f}
				}
			}
			if n != 1 {
				return dp, recordErr(errNumeric, "numeric_restricts %q sets %d of value_int, value_float and value_double; it takes one", ns, n)
			}
			dp.NumericRestricts = append(dp.NumericRestricts, nr)
		}
	}
	if c := unwrap(m["crowding_tag"]); c != nil {
		s, ok := c.(string)
		if !ok {
			return dp, recordErr(errParse, "crowding_tag must be a string")
		}
		dp.CrowdingTag = &aiplatformpb.IndexDatapoint_CrowdingTag{CrowdingAttribute: s}
	}
	if em := unwrap(m["embedding_metadata"]); em != nil {
		v, err := structpb.NewValue(jsonable(em))
		if err != nil || v.GetStructValue() == nil {
			return dp, recordErr(errParse, "embedding_metadata must be an object")
		}
		dp.EmbeddingMetadata = v.GetStructValue()
	}
	return dp, nil
}

// unwrap returns an Avro union's value: goavro decodes a non-null union
// value as a map of its one type name to the value.
func unwrap(v any) any {
	m, ok := v.(map[string]any)
	if !ok || len(m) != 1 {
		return v
	}
	for k, x := range m {
		switch k {
		case "values", "dimensions", "namespace", "allow", "deny", "value_int", "value_float", "value_double", "id", "embedding":
			return v
		}
		switch x.(type) {
		case map[string]any, []any, string, float32, float64, int32, int64:
			return x
		}
	}
	return v
}

// jsonable converts json.Number and Avro's numbers for structpb.
func jsonable(v any) any {
	switch x := v.(type) {
	case json.Number:
		f, _ := x.Float64()
		return f
	case float32:
		return float64(x)
	case int32:
		return float64(x)
	case int64:
		return float64(x)
	case map[string]any:
		out := map[string]any{}
		for k, e := range x {
			out[k] = jsonable(unwrap(e))
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, e := range x {
			out[i] = jsonable(e)
		}
		return out
	}
	return v
}

func number(v any) (float64, error) {
	switch x := v.(type) {
	case json.Number:
		return x.Float64()
	case float64:
		return x, nil
	case float32:
		return float64(x), nil
	case int32:
		return float64(x), nil
	case int64:
		return float64(x), nil
	case int:
		return float64(x), nil
	}
	return 0, fmt.Errorf("%v is not a number", v)
}

func floats(v any) ([]float32, error) {
	if v == nil {
		return nil, nil
	}
	l, ok := v.([]any)
	if !ok {
		return nil, errors.New("not a list of numbers")
	}
	out := make([]float32, len(l))
	for i, e := range l {
		f, err := number(e)
		if err != nil {
			return nil, err
		}
		if math.IsNaN(f) || math.IsInf(f, 0) {
			return nil, fmt.Errorf("%v is not a finite number", f)
		}
		out[i] = float32(f)
	}
	return out, nil
}

func ints(v any) ([]int64, error) {
	fs, err := func() ([]float64, error) {
		if v == nil {
			return nil, nil
		}
		l, ok := v.([]any)
		if !ok {
			return nil, errors.New("not a list of integers")
		}
		out := make([]float64, len(l))
		for i, e := range l {
			f, err := number(e)
			if err != nil {
				return nil, err
			}
			out[i] = f
		}
		return out, nil
	}()
	if err != nil {
		return nil, err
	}
	out := make([]int64, len(fs))
	for i, f := range fs {
		if f != math.Trunc(f) || f < 0 {
			return nil, fmt.Errorf("%v is not a non-negative integer", f)
		}
		out[i] = int64(f)
	}
	return out, nil
}

func strs(v any) ([]string, error) {
	if v == nil {
		return nil, nil
	}
	l, ok := v.([]any)
	if !ok {
		return nil, errors.New("not a list of strings")
	}
	out := make([]string, len(l))
	for i, e := range l {
		s, ok := e.(string)
		if !ok {
			return nil, fmt.Errorf("%v is not a string", e)
		}
		out[i] = s
	}
	return out, nil
}

type addFunc func(dp *aiplatformpb.IndexDatapoint, raw string, err *vsRecordError)

// parseVSJSON reads JSON Lines: one object a line; blank lines are
// skipped.
func parseVSJSON(b []byte, add addFunc) {
	sc := bufio.NewScanner(bytes.NewReader(b))
	sc.Buffer(make([]byte, 64<<10), 64<<20)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		raw := line
		if len(raw) > 1024 {
			raw = raw[:1024]
		}
		if !utf8Valid(line) {
			add(nil, raw, recordErr(errEncoding, "the line is not UTF-8"))
			continue
		}
		dec := json.NewDecoder(strings.NewReader(line))
		dec.UseNumber()
		var m map[string]any
		if err := dec.Decode(&m); err != nil || dec.More() {
			if err == nil {
				err = errors.New("more than one JSON value on the line")
			}
			add(nil, raw, recordErr(errJSON, "invalid JSON: %v", err))
			continue
		}
		dp, rerr := vsRecord(m)
		add(dp, raw, rerr)
	}
	if err := sc.Err(); err != nil {
		add(nil, "", recordErr(errJSON, "reading the file: %v", err))
	}
}

func utf8Valid(s string) bool { return strings.ToValidUTF8(s, "�") == s }

// javaFloat parses a Java floating-point literal: 1, 1.5, -2e3, 1.5f, 2d.
func javaFloat(s string) (float64, error) {
	t := strings.TrimRight(strings.TrimSpace(s), "fFdD")
	return strconv.ParseFloat(t, 64)
}

// parseVSCSV reads CSV records: ID, dense values, sparse dim:value pairs,
// then name=value, name=!value, #name=VALUE{i,f,d} and crowding_tag=TAG.
func parseVSCSV(b []byte, add addFunc) {
	r := csv.NewReader(bytes.NewReader(b))
	r.FieldsPerRecord = -1
	r.ReuseRecord = false
	for {
		rec, err := r.Read()
		if err == io.EOF {
			return
		}
		if err != nil {
			add(nil, "", recordErr(errCSV, "invalid CSV: %v", err))
			var pe *csv.ParseError
			if errors.As(err, &pe) {
				continue
			}
			return
		}
		raw := strings.Join(rec, ",")
		if len(raw) > 1024 {
			raw = raw[:1024]
		}
		dp, rerr := csvRecord(rec)
		add(dp, raw, rerr)
	}
}

func csvRecord(rec []string) (*aiplatformpb.IndexDatapoint, *vsRecordError) {
	if len(rec) == 0 || (len(rec) == 1 && strings.TrimSpace(rec[0]) == "") {
		return nil, recordErr(errEmpty, "empty line")
	}
	dp := &aiplatformpb.IndexDatapoint{DatapointId: strings.TrimSpace(rec[0])}
	if dp.DatapointId == "" {
		return nil, recordErr(errID, "the record's ID is empty")
	}
	stage := 0 // 0 dense, 1 sparse, 2 restricts
	tokens := map[string]*aiplatformpb.IndexDatapoint_Restriction{}
	var order []string
	numeric := map[string]bool{}
	for _, f := range rec[1:] {
		f = strings.TrimSpace(f)
		switch {
		case strings.Contains(f, "="):
			stage = 2
			name, val, _ := strings.Cut(f, "=")
			switch {
			case name == "crowding_tag":
				if dp.CrowdingTag != nil {
					return dp, recordErr(errMulti, "crowding_tag appears more than once")
				}
				dp.CrowdingTag = &aiplatformpb.IndexDatapoint_CrowdingTag{CrowdingAttribute: val}
			case strings.HasPrefix(name, "#"):
				ns := strings.TrimPrefix(name, "#")
				if ns == "" {
					return dp, recordErr(errNS, "a numeric restrict %q has no name", f)
				}
				if numeric[ns] {
					return dp, recordErr(errMulti, "the numeric restrict %q appears more than once", ns)
				}
				numeric[ns] = true
				nr := &aiplatformpb.IndexDatapoint_NumericRestriction{Namespace: ns}
				if val == "" {
					return dp, recordErr(errNumeric, "the numeric restrict %q has no value", ns)
				}
				body := val[:len(val)-1]
				switch val[len(val)-1] {
				case 'i':
					i, err := strconv.ParseInt(body, 10, 64)
					if err != nil {
						return dp, recordErr(errNumeric, "the numeric restrict %q value %q is not an integer", ns, val)
					}
					nr.Value = &aiplatformpb.IndexDatapoint_NumericRestriction_ValueInt{ValueInt: i}
				case 'f':
					x, err := strconv.ParseFloat(body, 32)
					if err != nil {
						return dp, recordErr(errNumeric, "the numeric restrict %q value %q is not a float", ns, val)
					}
					nr.Value = &aiplatformpb.IndexDatapoint_NumericRestriction_ValueFloat{ValueFloat: float32(x)}
				case 'd':
					x, err := strconv.ParseFloat(body, 64)
					if err != nil {
						return dp, recordErr(errNumeric, "the numeric restrict %q value %q is not a double", ns, val)
					}
					nr.Value = &aiplatformpb.IndexDatapoint_NumericRestriction_ValueDouble{ValueDouble: x}
				default:
					return dp, recordErr(errNumeric, "the numeric restrict %q value %q has no type suffix: i, f or d", ns, val)
				}
				dp.NumericRestricts = append(dp.NumericRestricts, nr)
			default:
				if name == "" {
					return dp, recordErr(errNS, "the restrict %q has no name", f)
				}
				t, ok := tokens[name]
				if !ok {
					t = &aiplatformpb.IndexDatapoint_Restriction{Namespace: name}
					tokens[name] = t
					order = append(order, name)
				}
				if d, ok := strings.CutPrefix(val, "!"); ok {
					t.DenyList = append(t.DenyList, d)
				} else {
					t.AllowList = append(t.AllowList, val)
				}
			}
		case strings.Contains(f, ":"):
			if stage > 1 {
				return dp, recordErr(errCSV, "the sparse value %q comes after a restrict", f)
			}
			stage = 1
			ds, vs, _ := strings.Cut(f, ":")
			d, err := strconv.ParseInt(strings.TrimSpace(ds), 10, 64)
			if err != nil || d < 0 {
				return dp, recordErr(errSparseD, "the sparse dimension %q is not a non-negative integer", ds)
			}
			x, err := javaFloat(vs)
			if err != nil {
				return dp, recordErr(errSparse, "the sparse value %q is not a number", vs)
			}
			if dp.SparseEmbedding == nil {
				dp.SparseEmbedding = &aiplatformpb.IndexDatapoint_SparseEmbedding{}
			}
			dp.SparseEmbedding.Dimensions = append(dp.SparseEmbedding.Dimensions, d)
			dp.SparseEmbedding.Values = append(dp.SparseEmbedding.Values, float32(x))
		default:
			if stage > 0 {
				return dp, recordErr(errCSV, "the dense value %q comes after the sparse values or a restrict", f)
			}
			x, err := javaFloat(f)
			if err != nil || math.IsNaN(x) || math.IsInf(x, 0) {
				return dp, recordErr(errEmbed, "the embedding value %q is not a finite number", f)
			}
			dp.FeatureVector = append(dp.FeatureVector, float32(x))
		}
	}
	for _, n := range order {
		dp.Restricts = append(dp.Restricts, tokens[n])
	}
	return dp, nil
}

// parseVSAvro reads an Avro object container file of FeatureVector
// records.
func parseVSAvro(b []byte, add addFunc) error {
	r, err := goavro.NewOCFReader(bytes.NewReader(b))
	if err != nil {
		return err
	}
	for r.Scan() {
		d, err := r.Read()
		if err != nil {
			add(nil, "", recordErr(errAvro, "reading a record: %v", err))
			return nil
		}
		m, ok := d.(map[string]any)
		if !ok {
			add(nil, "", recordErr(errAvro, "a record is not an Avro record"))
			continue
		}
		raw, _ := json.Marshal(jsonable(m))
		s := string(raw)
		if len(s) > 1024 {
			s = s[:1024]
		}
		dp, rerr := vsRecord(m)
		add(dp, s, rerr)
	}
	return r.Err()
}
