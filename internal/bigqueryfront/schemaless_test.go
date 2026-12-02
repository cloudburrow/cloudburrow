package bigqueryfront

import "testing"

// TestExternalSchemaMissing (#2368): an external table in CSV or
// newline-delimited JSON needs a schema, in the table or its
// externalDataConfiguration, or autodetect; other formats, and tables that
// are not external, may have none.
func TestExternalSchemaMissing(t *testing.T) {
	for body, refused := range map[string]bool{
		`{"tableReference":{"tableId":"t"}}`:                                                                      false,
		`{"externalDataConfiguration":{"sourceUris":["gs://b/o.csv"]}}`:                                           true,
		`{"externalDataConfiguration":{"sourceFormat":"CSV","sourceUris":["gs://b/o.csv"]}}`:                      true,
		`{"externalDataConfiguration":{"sourceFormat":"NEWLINE_DELIMITED_JSON","sourceUris":["gs://b/o.json"]}}`:  true,
		`{"externalDataConfiguration":{"sourceFormat":"CSV","schema":{}}}`:                                        true,
		`{"schema":{"fields":[]},"externalDataConfiguration":{"sourceFormat":"CSV"}}`:                             true,
		`{"externalDataConfiguration":{"sourceFormat":"CSV","autodetect":true}}`:                                  false,
		`{"externalDataConfiguration":{"sourceFormat":"CSV","schema":{"fields":[{"name":"a","type":"STRING"}]}}}`: false,
		`{"schema":{"fields":[{"name":"a","type":"STRING"}]},"externalDataConfiguration":{"sourceFormat":"CSV"}}`: false,
		`{"externalDataConfiguration":{"sourceFormat":"PARQUET","sourceUris":["gs://b/o.parquet"]}}`:              false,
		`{"externalDataConfiguration":{"sourceFormat":"AVRO","sourceUris":["gs://b/o.avro"]}}`:                    false,
	} {
		if got := externalSchemaMissing([]byte(body)) != ""; got != refused {
			t.Errorf("externalSchemaMissing(%s) refused %v, want %v", body, got, refused)
		}
	}
}
