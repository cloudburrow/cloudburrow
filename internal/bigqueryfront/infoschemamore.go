package bigqueryfront

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// A dataset's INFORMATION_SCHEMA PARTITIONS, ROUTINE_OPTIONS,
// TABLE_SNAPSHOTS, TABLE_CONSTRAINTS, KEY_COLUMN_USAGE,
// CONSTRAINT_COLUMN_USAGE and the search and vector index views (#1328),
// answered as TABLES is (infoschema.go): each reference becomes a subquery
// with BigQuery's documented columns and types
// (https://cloud.google.com/bigquery/docs/information-schema-partitions,
// -routine-options, -snapshots, -table-constraints, -key-column-usage,
// -constraint-column-usage, -indexes, -index-columns, -index-options,
// -vector-indexes, -vector-index-columns, -vector-index-options).
// Measured first: the engine failed each 400 "Table not found"; the front
// refused them 501.
//
// PARTITIONS has one row per partition that holds rows (and one, its
// partition_id NULL, per table that is not partitioned; a snapshot's too,
// UNVERIFIED), counted by a
// query of the table, its partition_id as the partition decorator names it
// (partitionreads.go: YYYYMMDD by the time unit, an integer range's start,
// __NULL__, __UNPARTITIONED__). total_logical_bytes is the partition's
// rows' logical bytes by BigQuery's documented data type sizes
// (logicalbytes.go, #1458), and so is total_billable_bytes but in a
// dataset billed by physical bytes, where it is NULL. last_modified_time,
// "the most recent time that data was written to the partition", is the
// partition's last write the engine holds, in its change table or, since
// googlesqlite patch 0090, its kept table (partitionlastwrites.go), the
// engine's transaction time, by the instance clock (#1487); NULL where no
// record is left (one let go of before patch 0090). An ingestion-time
// partitioned table's change table keeps each change's _PARTITIONTIME
// (googlesqlite patch 0050, #1458); one made before that patch has none,
// and its partitions' last_modified_time is NULL. storage_tier is ACTIVE
// for a table made in the last 90 days (no partition of it can have gone
// 90 days unmodified, https://cloud.google.com/bigquery/pricing#storage),
// and otherwise by the partition's last write: ACTIVE within 90 days,
// LONG_TERM after, NULL where it is unknown. An ingestion-time partitioned
// table's partitions are
// its rows' _PARTITIONTIME, which CloudBurrow's engine keeps (#1277).
//
// The constraint views read each table's tableConstraints: the primary
// key, named "<table>.pk$" as BigQuery names it, and its foreign keys.
// ROUTINE_OPTIONS gives a routine's description and library. The search
// index views are always empty: the instance makes no search index
// (CREATE SEARCH INDEX fails in the engine). The vector index views give
// the indexes CREATE VECTOR INDEX makes (vectorindex.go, #1952).
//
// MATERIALIZED_VIEWS and SCHEMATA_OPTIONS: infoschemaschemata.go (#1351).
// OBJECT_PRIVILEGES and SCHEMATA_LINKS, region-qualified: infoschemaprivileges.go (#1355).
// Docs re-read 2026-10-17, still unanswered: https://docs.cloud.google.com/bigquery/docs/information-schema-partitions

func init() {
	for k, v := range map[string]func(front, *http.Request, string, *datasetMeta) (string, int, string){
		"PARTITIONS":              front.partitionsRows,
		"ROUTINE_OPTIONS":         routineRowsOf(routineOptionsColumns, routineOptionsRows),
		"TABLE_SNAPSHOTS":         tableRowsOf(snapshotsColumns, snapshotsRows),
		"TABLE_CONSTRAINTS":       tableRowsOf(tableConstraintsColumns, tableConstraintsRows),
		"KEY_COLUMN_USAGE":        tableRowsOf(keyColumnUsageColumns, keyColumnUsageRows),
		"CONSTRAINT_COLUMN_USAGE": tableRowsOf(constraintColumnUsageColumns, constraintColumnUsageRows),
		"SEARCH_INDEXES":          emptyRows(searchIndexesColumns),
		"SEARCH_INDEX_COLUMNS":    emptyRows(indexColumnsColumns),
		"SEARCH_INDEX_OPTIONS":    emptyRows(indexOptionsColumns),
		"VECTOR_INDEXES":          vectorIndexRowsOf("VECTOR_INDEXES"), // vectorindex.go, #1952
		"VECTOR_INDEX_COLUMNS":    vectorIndexRowsOf("VECTOR_INDEX_COLUMNS"),
		"VECTOR_INDEX_OPTIONS":    vectorIndexRowsOf("VECTOR_INDEX_OPTIONS"),
	} {
		infoSchemaBuilders[k] = v
		delete(unbuiltInfoSchema, k)
	}
}

// emptyRows is a view the instance never has a row of, of a dataset that
// exists.
func emptyRows(columns string) func(front, *http.Request, string, *datasetMeta) (string, int, string) {
	return func(f front, r *http.Request, dataset string, _ *datasetMeta) (string, int, string) {
		if st, _ := f.get(r, "/datasets/"+url.PathEscape(dataset)); st == http.StatusNotFound {
			return "", http.StatusNotFound, fmt.Sprintf("Not found: Dataset %s:%s", projectOf(f.base), dataset)
		}
		return rowsSubquery(columns, nil), 0, ""
	}
}

const partitionsColumns = "STRUCT<table_catalog STRING, table_schema STRING, table_name STRING, partition_id STRING, " +
	"total_rows INT64, total_logical_bytes INT64, total_billable_bytes INT64, last_modified_time TIMESTAMP, storage_tier STRING>"

// partitionIDExpr is the SQL of a row's partition_id in a table with m, or
// "" for a table that is not partitioned.
func partitionIDExpr(m partitionMeta) (string, bool) {
	switch {
	case m.RangePartitioning != nil:
		rp := m.RangePartitioning
		col := quoteName(rp.Field)
		if rp.Range.Start == "" {
			rp.Range.Start = "0" // the emulator drops a start of 0 (partitionddl.go)
		}
		start, e1 := strconv.ParseInt(rp.Range.Start, 10, 64)
		end, e2 := strconv.ParseInt(rp.Range.End, 10, 64)
		step, e3 := strconv.ParseInt(rp.Range.Interval, 10, 64)
		if e1 != nil || e2 != nil || e3 != nil || step <= 0 {
			return "", false
		}
		return fmt.Sprintf("CASE WHEN %s IS NULL THEN '__NULL__' WHEN %s < %d OR %s >= %d THEN '__UNPARTITIONED__' "+
			"ELSE CAST(%d + DIV(%s - %d, %d) * %d AS STRING) END", col, col, start, col, end, start, col, start, step, step), true
	case m.TimePartitioning == nil:
		return "", true
	}
	tp := m.TimePartitioning
	format := map[string]string{"HOUR": "%Y%m%d%H", "MONTH": "%Y%m", "YEAR": "%Y"}[strings.ToUpper(tp.Type)]
	if format == "" {
		format = "%Y%m%d"
	}
	if m.ingestion() {
		// The engine keeps each row's _PARTITIONTIME (#1277).
		return "CASE WHEN _PARTITIONTIME IS NULL THEN '__UNPARTITIONED__' ELSE FORMAT_TIMESTAMP('" + format +
			"', _PARTITIONTIME, 'UTC') END", true
	}
	col := quoteName(tp.Field)
	expr := col
	for _, fl := range m.Schema.Fields {
		if strings.EqualFold(fl.Name, tp.Field) && (strings.EqualFold(fl.Type, "DATE") || strings.EqualFold(fl.Type, "DATETIME")) {
			expr = "TIMESTAMP(" + col + ", 'UTC')" // in UTC whatever the default_time_zone (#1456)
		}
	}
	return fmt.Sprintf("CASE WHEN %s IS NULL THEN '__NULL__' WHEN %s < TIMESTAMP '1960-01-01 00:00:00+00' OR %s >= TIMESTAMP '2160-01-01 00:00:00+00' "+
		"THEN '__UNPARTITIONED__' ELSE FORMAT_TIMESTAMP('%s', %s, 'UTC') END", col, expr, expr, format, expr), true
}

// partitionsTableCap is how many tables a query of PARTITIONS can read
// (partitionsRows).
const partitionsTableCap = 1000

// partitionsTableCapRefusal is why a query of PARTITIONS that reads tables
// (those of type TABLE) is refused, or "" (partitionsRows).
func partitionsTableCapRefusal(tables []infoTable) string {
	read := 0
	for _, t := range tables {
		if str(t, "type") == "TABLE" || str(t, "type") == "" {
			read++
		}
	}
	if read > partitionsTableCap {
		return "INFORMATION_SCHEMA.PARTITIONS query attempted to read too many tables. Please add more restrictive filters."
	}
	return ""
}

// partitionsRows returns the subquery of dataset's tables' partitions.
func (f front) partitionsRows(r *http.Request, dataset string, m *datasetMeta) (string, int, string) {
	tables, st, msg := f.tablesOf(r, dataset, m)
	if st != 0 {
		return "", st, msg
	}
	project := projectOf(f.base)
	now := f.buffers.clock()
	hours, _, ok := f.timeTravelHours(r, dataset)
	if !ok {
		hours = 168
	}
	// total_billable_bytes is the logical bytes but in a dataset billed by
	// physical bytes, where it is NULL (physical bytes are not kept).
	billable := "p.b"
	if f.physicalBilling(r, dataset) {
		billable = "CAST(NULL AS INT64)"
	}
	// "Querying is limited to 1000 tables" (#1458, read 2026-11-29:
	// https://docs.cloud.google.com/bigquery/docs/information-schema-partitions):
	// the tables the query can read, after a table_name the WHERE names
	// (infoschemanames.go), which the page advises narrowing by. Status
	// and reason UNVERIFIED (docs re-read 2026-11-29: the page gives the
	// message only).
	if msg := partitionsTableCapRefusal(tables); msg != "" {
		return "", http.StatusBadRequest, msg
	}
	r = f.partitionsProbes(withFrozenNow(r, now), project, dataset, tables, hours) // #2306: in batches
	var selects []string
	for _, t := range tables {
		if str(t, "type") != "TABLE" && str(t, "type") != "" {
			continue
		}
		raw, err := json.Marshal(t)
		var pm partitionMeta
		if err != nil || json.Unmarshal(raw, &pm) != nil {
			return "", http.StatusInternalServerError, "cloudburrow: could not read a table's partitioning"
		}
		name := str(t, "tableId")
		id, ok := partitionIDExpr(pm)
		if !ok {
			return "", http.StatusInternalServerError, "cloudburrow: could not read the range partitioning of " + name
		}
		// storage_tier: ACTIVE for a table made less than 90 days ago
		// (none of its partitions can have gone 90 days unmodified), else
		// by the partition's last write (partitionlastwrites.go),
		// LONG_TERM once 90 days old, NULL where it is unknown.
		cut := "TIMESTAMP_MICROS(" + strconv.FormatInt(now.Add(-90*24*time.Hour).UnixMicro(), 10) + ")"
		tier := "CASE WHEN c.t IS NULL THEN CAST(NULL AS STRING) WHEN c.t > " + cut + " THEN 'ACTIVE' ELSE 'LONG_TERM' END"
		if ms, err := strconv.ParseInt(fmt.Sprint(t["creationTime"]), 10, 64); err == nil && now.Sub(time.UnixMilli(ms)) < 90*24*time.Hour {
			tier = "'ACTIVE'"
		}
		head := sqlString(project) + " AS table_catalog, " + sqlString(dataset) + " AS table_schema, " + sqlString(name) +
			" AS table_name, "
		path := quotePath([]string{project, dataset, name})
		pid := id
		if pid == "" {
			pid = "CAST(NULL AS STRING)"
		}
		bytes := "CAST(NULL AS INT64)"
		if e := f.tableBytesExpr(r, path, pm.Schema.Fields); e != "" {
			bytes = "IFNULL(SUM(" + e + "), 0)"
		}
		parts := "SELECT " + pid + " AS pid, COUNT(*) AS n, " + bytes + " AS b FROM " + path
		if id != "" {
			parts += " GROUP BY 1"
		}
		// last_modified_time: the partition's last write the engine
		// holds, in its change table or kept table (partitionlastwrites.go),
		// NULL where it holds none.
		changed := "SELECT CAST(NULL AS STRING) AS pid, CAST(NULL AS TIMESTAMP) AS t"
		if c := f.lastWrites(r, project, dataset, name, pm, pid, hours); c != "" {
			changed = "SELECT * FROM " + c
		}
		sel := "SELECT " + head + "p.pid AS partition_id, p.n AS total_rows, p.b AS total_logical_bytes, " +
			billable + " AS total_billable_bytes, c.t AS last_modified_time, " + tier + " AS storage_tier FROM (" + parts + ") AS p LEFT JOIN (" +
			changed + ") AS c ON p.pid = c.pid OR p.pid IS NULL AND c.pid IS NULL"
		// __UNPARTITIONED__ holding both tiers is a row of each
		// (partitionlastwrites.go, #1458).
		if tier != "'ACTIVE'" && id != "" {
			e := f.tableBytesExpr(r, path, pm.Schema.Fields)
			if tiers, ok := f.unpartitionedTiers(r, project, dataset, name, pm, pid, e); ok {
				sel += " WHERE p.pid IS NULL OR p.pid != '__UNPARTITIONED__'"
				for _, tp := range tiers {
					b := strconv.FormatInt(tp.bytes, 10)
					tb := b
					if billable != "p.b" {
						tb = billable
					}
					sel += " UNION ALL SELECT " + head + "'__UNPARTITIONED__', " + strconv.FormatInt(tp.rows, 10) + ", " + b + ", " + tb +
						", TIMESTAMP_MICROS(" + strconv.FormatInt(tp.last, 10) + "), " + sqlString(tp.tier)
				}
			}
		}
		selects = append(selects, sel)
	}
	if len(selects) == 0 {
		return rowsSubquery(partitionsColumns, nil), 0, ""
	}
	return unionAll(selects), 0, ""
}

// unionGroup is how many SELECTs unionAll joins in one compound SELECT.
const unionGroup = 100

// unionAll is the subquery of the rows of selects, each a SELECT of the
// same columns (and, at most, a few more joined with UNION ALL), in
// compound SELECTs of unionGroup each, joined by one more: SQLite takes at
// most 500 terms in a compound SELECT, and a query of PARTITIONS over
// more than 500 tables failed "too many terms in compound SELECT" (#2306).
func unionAll(selects []string) string {
	if len(selects) <= unionGroup {
		return "(SELECT * FROM (" + strings.Join(selects, " UNION ALL ") + "))"
	}
	var groups []string
	for i := 0; i < len(selects); i += unionGroup {
		groups = append(groups, "SELECT * FROM "+unionAll(selects[i:min(i+unionGroup, len(selects))]))
	}
	return unionAll(groups)
}

// partitionsProbes reads, in batches (withScalars), the queries
// partitionsRows makes of each table of tables it reads: whether its
// logical bytes can be counted, whether it has a change table and a kept
// table, and of a kept table the records keptCompact deletes.
func (f front) partitionsProbes(r *http.Request, project, dataset string, tables []infoTable, hours int64) *http.Request {
	type probed struct {
		pm   partitionMeta
		name string
		pid  string
		kept string
	}
	var all []probed
	var sqls []string
	for _, t := range tables {
		if str(t, "type") != "TABLE" && str(t, "type") != "" {
			continue
		}
		raw, err := json.Marshal(t)
		var pm partitionMeta
		if err != nil || json.Unmarshal(raw, &pm) != nil {
			continue
		}
		name := str(t, "tableId")
		id, ok := partitionIDExpr(pm)
		if !ok {
			continue
		}
		pid := id
		if pid == "" {
			pid = "CAST(NULL AS STRING)"
		}
		path := quotePath([]string{project, dataset, name})
		kept := writesProbe(quotePath([]string{project, dataset, name + keptTableSuffix}), pm.ingestion())
		sqls = append(sqls, tableBytesProbe(path, pm.Schema.Fields), kept,
			writesProbe(quotePath([]string{project, dataset, name + changeTableSuffix}), pm.ingestion()))
		all = append(all, probed{pm: pm, name: name, pid: pid, kept: kept})
	}
	r = f.withScalars(r, sqls)
	sqls = sqls[:0]
	for _, p := range all {
		if res, ok := cachedScalar(r, p.kept); ok && res.ok {
			_, _, count, _ := f.keptCompactQuery(r, project, dataset, p.name, p.pm, p.pid, hours)
			sqls = append(sqls, count)
		}
	}
	return f.withScalars(r, sqls)
}

// physicalBilling reports whether dataset's storageBillingModel is
// PHYSICAL.
func (f front) physicalBilling(r *http.Request, dataset string) bool {
	st, got := f.get(r, "/datasets/"+url.PathEscape(dataset))
	var ds struct {
		Model string `json:"storageBillingModel"`
	}
	return st == http.StatusOK && json.Unmarshal(got, &ds) == nil && strings.EqualFold(ds.Model, "PHYSICAL")
}

// changeWrites is the subquery of the changes the engine's change table of
// a table holds (googlesqlite patch 0036, changehistory.go): every row
// inserted, deleted or updated, with its column values and
// _CHANGE_TIMESTAMP, the time of its transaction, kept seven days. It is
// "" for a table that has no change table (one made before the engine
// kept them). With partitionTime (an ingestion-time partitioned table)
// it also has each change's _PARTITIONTIME, a pseudo-column of the change
// table (googlesqlite patch 0050, #1458), and is "" for a change table
// made before that patch, which keeps none.
func (f front) changeWrites(r *http.Request, project, dataset, table string, partitionTime bool) string {
	path := quotePath([]string{project, dataset, table + changeTableSuffix})
	if _, msg := f.scalar(r, writesProbe(path, partitionTime)); msg != "" {
		return ""
	}
	return "(SELECT " + writesColumns(partitionTime) + " FROM " + path + " WHERE _CHANGE_TYPE != 'START')"
}

// writesColumns are the columns changeWrites and keptWrites read.
func writesColumns(partitionTime bool) string {
	if partitionTime {
		return "*, _PARTITIONTIME"
	}
	return "*"
}

// writesProbe is the query changeWrites and keptWrites check that path,
// a change table or a kept table, is there with.
func writesProbe(path string, partitionTime bool) string {
	return "SELECT COUNT(*) FROM (SELECT " + writesColumns(partitionTime) + " FROM " + path + " WHERE FALSE)"
}

const routineOptionsColumns = "STRUCT<specific_catalog STRING, specific_schema STRING, specific_name STRING, " +
	"option_name STRING, option_type STRING, option_value STRING>"

func routineOptionsRows(project, dataset string, def map[string]any) [][]string {
	ref, _ := def["routineReference"].(map[string]any)
	h := []string{sqlString(project), sqlString(dataset), sqlString(str(ref, "routineId"))}
	var rows [][]string
	if d := str(def, "description"); d != "" {
		rows = append(rows, append(append([]string{}, h...), sqlString("description"), sqlString("STRING"), sqlString(strconv.Quote(d))))
	}
	if raw, _ := def["importedLibraries"].([]any); len(raw) > 0 {
		var libs []string
		for _, x := range raw {
			libs = append(libs, strconv.Quote(fmt.Sprint(x)))
		}
		rows = append(rows, append(append([]string{}, h...), sqlString("library"), sqlString("ARRAY<STRING>"),
			sqlString("["+strings.Join(libs, ", ")+"]")))
	}
	return rows
}

const snapshotsColumns = "STRUCT<table_catalog STRING, table_schema STRING, table_name STRING, base_table_catalog STRING, " +
	"base_table_schema STRING, base_table_name STRING, snapshot_time TIMESTAMP>"

func snapshotsRows(project, dataset string, t infoTable) [][]string {
	base, _ := t["snapshotDefinition"].(map[string]any)
	if base == nil {
		return nil
	}
	ref, _ := base["baseTableReference"].(map[string]any)
	snap := "NULL"
	if ts, err := time.Parse(time.RFC3339Nano, str(base, "snapshotTime")); err == nil {
		snap = "TIMESTAMP_MICROS(" + strconv.FormatInt(ts.UnixMicro(), 10) + ")"
	}
	return [][]string{{sqlString(project), sqlString(dataset), sqlString(str(t, "tableId")), sqlOrNull(str(ref, "projectId")),
		sqlOrNull(str(ref, "datasetId")), sqlOrNull(str(ref, "tableId")), snap}}
}

// constraintsOf is a table's primary key columns and foreign keys.
type infoForeignKey struct {
	name                     string
	refProject, refDS, refTb string
	columns, refColumns      []string
}

func constraintsOf(t infoTable) (pk []string, fks []infoForeignKey) {
	tc, _ := t["tableConstraints"].(map[string]any)
	if p, _ := tc["primaryKey"].(map[string]any); p != nil {
		cols, _ := p["columns"].([]any)
		for _, c := range cols {
			pk = append(pk, fmt.Sprint(c))
		}
	}
	raw, _ := tc["foreignKeys"].([]any)
	for _, x := range raw {
		m, _ := x.(map[string]any)
		ref, _ := m["referencedTable"].(map[string]any)
		fk := infoForeignKey{name: str(m, "name"), refProject: str(ref, "projectId"), refDS: str(ref, "datasetId"), refTb: str(ref, "tableId")}
		cr, _ := m["columnReferences"].([]any)
		for _, y := range cr {
			c, _ := y.(map[string]any)
			fk.columns = append(fk.columns, str(c, "referencingColumn"))
			fk.refColumns = append(fk.refColumns, str(c, "referencedColumn"))
		}
		fks = append(fks, fk)
	}
	return pk, fks
}

const tableConstraintsColumns = "STRUCT<constraint_catalog STRING, constraint_schema STRING, constraint_name STRING, " +
	"table_catalog STRING, table_schema STRING, table_name STRING, constraint_type STRING, is_deferrable STRING, " +
	"initially_deferred STRING, enforced STRING>"

func tableConstraintsRows(project, dataset string, t infoTable) [][]string {
	pk, fks := constraintsOf(t)
	name := str(t, "tableId")
	row := func(constraint, typ string) []string {
		return []string{sqlString(project), sqlString(dataset), sqlString(constraint), sqlString(project), sqlString(dataset),
			sqlString(name), sqlString(typ), sqlString("NO"), sqlString("NO"), sqlString("NO")}
	}
	var rows [][]string
	if len(pk) > 0 {
		rows = append(rows, row(name+".pk$", "PRIMARY KEY"))
	}
	for _, fk := range fks {
		rows = append(rows, row(fk.name, "FOREIGN KEY"))
	}
	return rows
}

const keyColumnUsageColumns = "STRUCT<constraint_catalog STRING, constraint_schema STRING, constraint_name STRING, " +
	"table_catalog STRING, table_schema STRING, table_name STRING, column_name STRING, ordinal_position INT64, " +
	"position_in_unique_constraint INT64>"

func keyColumnUsageRows(project, dataset string, t infoTable) [][]string {
	pk, fks := constraintsOf(t)
	name := str(t, "tableId")
	row := func(constraint, column string, i int, unique string) []string {
		return []string{sqlString(project), sqlString(dataset), sqlString(constraint), sqlString(project), sqlString(dataset),
			sqlString(name), sqlString(column), strconv.Itoa(i + 1), unique}
	}
	var rows [][]string
	for i, c := range pk {
		rows = append(rows, row(name+".pk$", c, i, "NULL"))
	}
	for _, fk := range fks {
		for i, c := range fk.columns {
			rows = append(rows, row(fk.name, c, i, strconv.Itoa(i+1)))
		}
	}
	return rows
}

const constraintColumnUsageColumns = "STRUCT<table_catalog STRING, table_schema STRING, table_name STRING, column_name STRING, " +
	"constraint_catalog STRING, constraint_schema STRING, constraint_name STRING>"

// constraintColumnUsageRows: a primary key's columns, and the referenced
// (primary key) table's columns of each foreign key.
func constraintColumnUsageRows(project, dataset string, t infoTable) [][]string {
	pk, fks := constraintsOf(t)
	name := str(t, "tableId")
	var rows [][]string
	for _, c := range pk {
		rows = append(rows, []string{sqlString(project), sqlString(dataset), sqlString(name), sqlString(c), sqlString(project),
			sqlString(dataset), sqlString(name + ".pk$")})
	}
	for _, fk := range fks {
		p, d := fk.refProject, fk.refDS
		if p == "" {
			p = project
		}
		if d == "" {
			d = dataset
		}
		for _, c := range fk.refColumns {
			rows = append(rows, []string{sqlString(p), sqlString(d), sqlString(fk.refTb), sqlString(c), sqlString(project),
				sqlString(dataset), sqlString(fk.name)})
		}
	}
	return rows
}

const searchIndexesColumns = "STRUCT<index_catalog STRING, index_schema STRING, table_name STRING, index_name STRING, " +
	"index_status STRING, creation_time TIMESTAMP, last_modification_time TIMESTAMP, last_refresh_time TIMESTAMP, " +
	"disable_time TIMESTAMP, disable_reason STRING, ddl STRING, coverage_percentage INT64, unindexed_row_count INT64, " +
	"total_logical_bytes INT64, total_storage_bytes INT64, analyzer STRING, index_usage_mode STRING>"

const vectorIndexesColumns = "STRUCT<index_catalog STRING, index_schema STRING, table_name STRING, index_name STRING, " +
	"index_status STRING, creation_time TIMESTAMP, last_modification_time TIMESTAMP, last_refresh_time TIMESTAMP, " +
	"disable_time TIMESTAMP, disable_reason STRING, ddl STRING, coverage_percentage INT64, unindexed_row_count INT64, " +
	"total_logical_bytes INT64, total_storage_bytes INT64, last_index_alteration_info STRUCT<status STRING, " +
	"message STRUCT<reason STRING, location STRING, debug_info STRING, message STRING>, new_coverage_percentage INT64, " +
	"start_time TIMESTAMP, end_time TIMESTAMP, ddl STRING>, last_model_build_time TIMESTAMP>"

const indexColumnsColumns = "STRUCT<index_catalog STRING, index_schema STRING, table_name STRING, index_name STRING, " +
	"index_column_name STRING, index_field_path STRING>"

const indexOptionsColumns = "STRUCT<index_catalog STRING, index_schema STRING, table_name STRING, index_name STRING, " +
	"option_name STRING, option_type STRING, option_value STRING>"
