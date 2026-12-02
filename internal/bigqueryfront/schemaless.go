package bigqueryfront

import (
	"encoding/json"
	"strings"
)

// A table made with no schema (#2368) is a table of no columns, as on
// BigQuery ("schema: Optional. Describes the schema of this table.",
// https://cloud.google.com/bigquery/docs/reference/rest/v2/tables); the
// engine makes it so (bigquery-emulator patch 0115). An external table is
// not so free: ExternalDataConfiguration's schema "is required for CSV and
// JSON formats if autodetect is not on" (same page). The engine, given
// neither, failed 500 on a nil pointer, which the Go client retried until
// its deadline; the front refuses it 400 first.

// externalSchemaMissing is why tables.insert of the table raw, a Table
// resource, is refused: an external table in CSV or newline-delimited
// JSON (CSV when sourceFormat is left out, the REST reference's default)
// with no schema, in the table or its externalDataConfiguration, and
// autodetect off. "" when it is not refused.
func externalSchemaMissing(raw []byte) string {
	var t struct {
		Schema *struct {
			Fields []json.RawMessage `json:"fields"`
		} `json:"schema"`
		External *struct {
			SourceFormat string `json:"sourceFormat"`
			Autodetect   bool   `json:"autodetect"`
			Schema       *struct {
				Fields []json.RawMessage `json:"fields"`
			} `json:"schema"`
		} `json:"externalDataConfiguration"`
	}
	if json.Unmarshal(raw, &t) != nil || t.External == nil || t.External.Autodetect {
		return ""
	}
	format := strings.ToUpper(t.External.SourceFormat)
	if format != "" && format != "CSV" && format != "NEWLINE_DELIMITED_JSON" {
		return ""
	}
	if t.Schema != nil && len(t.Schema.Fields) > 0 || t.External.Schema != nil && len(t.External.Schema.Fields) > 0 {
		return ""
	}
	if format == "" {
		format = "CSV"
	}
	// UNVERIFIED (re-read 2026-12-01): BigQuery's wording of this refusal is not
	// documented; the rule is the reference's.
	return "An external table in " + format + " needs a schema, or autodetect: the schema is required for CSV " +
		"and JSON formats if autodetect is not on."
}
