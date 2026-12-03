// Package mssqlsource reads a SQL Server database as a Database Migration
// Service heterogeneous migration's source (#2257 round 7): its catalog
// (sys.*), the settings a verification checks, its rows under snapshot
// isolation and its change data capture tables (cdc.fn_cdc_get_all_changes_*),
// every value as PostgreSQL's text input of it.
//
// The source is the user's SQL Server; CloudBurrow runs none of its own
// for this. UNVERIFIED (re-read 2026-12-02): no test here ran against a SQL
// Server; TestDataMigrationSQLServerToPostgres runs it only with
// CLOUDBURROW_ACCEPT_MSSQL_EULA=Y.
package mssqlsource

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"fmt"
	"strings"

	"github.com/cloudburrow/cloudburrow/internal/service/datamigration"
)

// Source is a connection to one database.
type Source struct {
	db *sql.DB
	// onClose runs after the database is closed (an SSH tunnel's).
	onClose func()
}

var _ datamigration.MSSource = (*Source)(nil)

// Open connects through c, checking the database answers.
func Open(ctx context.Context, c driver.Connector, onClose func()) (*Source, error) {
	db := sql.OpenDB(c)
	db.SetMaxOpenConns(4)
	if err := db.PingContext(ctx); err != nil {
		db.Close()
		if onClose != nil {
			onClose()
		}
		return nil, err
	}
	return &Source{db: db, onClose: onClose}, nil
}

func (s *Source) Close() error {
	err := s.db.Close()
	if s.onClose != nil {
		s.onClose()
	}
	return err
}

// rows runs q and scans each row's columns as strings ("" NULL).
func (s *Source) rows(ctx context.Context, q string, args ...any) ([][]string, error) {
	r, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer r.Close()
	cols, err := r.Columns()
	if err != nil {
		return nil, err
	}
	var out [][]string
	for r.Next() {
		vals := make([]sql.NullString, len(cols))
		ptrs := make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := r.Scan(ptrs...); err != nil {
			return nil, err
		}
		row := make([]string, len(cols))
		for i, v := range vals {
			row[i] = v.String
		}
		out = append(out, row)
	}
	return out, r.Err()
}

func atoi(s string) int64 {
	var n int64
	fmt.Sscan(s, &n)
	return n
}

// userSchemas excludes the system schemas and the database roles'.
const userSchemas = `s.name NOT IN ('sys','INFORMATION_SCHEMA','guest','cdc') AND s.name NOT LIKE 'db[_]%'`

// Catalog reads the database's user schemas, tables (their columns,
// keys, checks, indexes and triggers), views, sequences, procedures and
// functions.
func (s *Source) Catalog(ctx context.Context) (*datamigration.MSCatalog, error) {
	c := &datamigration.MSCatalog{}
	rows, err := s.rows(ctx, `SELECT s.name FROM sys.schemas s WHERE `+userSchemas+` AND (s.name = 'dbo' OR s.schema_id < 16384) ORDER BY s.name`)
	if err != nil {
		return nil, fmt.Errorf("schemas: %w", err)
	}
	for _, r := range rows {
		c.Schemas = append(c.Schemas, r[0])
	}
	tables := map[string]*datamigration.MSTable{}
	var order []string
	rows, err = s.rows(ctx, `SELECT t.object_id, s.name, t.name, t.temporal_type, t.is_memory_optimized,
  CASE WHEN EXISTS (SELECT 1 FROM sys.indexes i WHERE i.object_id = t.object_id AND i.type IN (5,6)) THEN 1 ELSE 0 END
FROM sys.tables t JOIN sys.schemas s ON s.schema_id = t.schema_id
WHERE t.is_ms_shipped = 0 AND `+userSchemas+` ORDER BY s.name, t.name`)
	if err != nil {
		return nil, fmt.Errorf("tables: %w", err)
	}
	for _, r := range rows {
		tables[r[0]] = &datamigration.MSTable{Schema: r[1], Name: r[2], Temporal: r[3] != "0", MemoryOptimized: r[4] == "true" || r[4] == "1", ColumnStore: r[5] == "1"}
		order = append(order, r[0])
	}
	// Columns: a user-defined alias type is its base system type; CLR
	// types (hierarchyid, geometry, geography) are their own names.
	rows, err = s.rows(ctx, `SELECT c.object_id, c.name,
  CASE WHEN ty.is_user_defined = 1 AND ty.is_assembly_type = 0 THEN TYPE_NAME(ty.system_type_id) ELSE ty.name END,
  CASE WHEN c.max_length = -1 THEN -1 WHEN TYPE_NAME(c.system_type_id) IN ('nchar','nvarchar') THEN c.max_length / 2 ELSE c.max_length END,
  c.precision, c.scale, c.is_nullable, c.is_identity,
  CONVERT(bigint, ic.seed_value), CONVERT(bigint, ic.increment_value),
  dc.definition, cc.definition, c.is_sparse, c.collation_name, c.column_id
FROM sys.columns c
JOIN sys.tables t ON t.object_id = c.object_id
JOIN sys.types ty ON ty.user_type_id = c.user_type_id
LEFT JOIN sys.identity_columns ic ON ic.object_id = c.object_id AND ic.column_id = c.column_id
LEFT JOIN sys.default_constraints dc ON dc.object_id = c.default_object_id
LEFT JOIN sys.computed_columns cc ON cc.object_id = c.object_id AND cc.column_id = c.column_id
WHERE t.is_ms_shipped = 0 ORDER BY c.object_id, c.column_id`)
	if err != nil {
		return nil, fmt.Errorf("columns: %w", err)
	}
	for _, r := range rows {
		t := tables[r[0]]
		if t == nil {
			continue
		}
		t.Columns = append(t.Columns, datamigration.MSColumn{Name: r[1], Type: r[2], MaxLength: atoi(r[3]), Precision: int32(atoi(r[4])),
			Scale: int32(atoi(r[5])), Nullable: truth(r[6]), Identity: truth(r[7]), IdentitySeed: atoi(r[8]), IdentityIncrement: atoi(r[9]),
			Default: r[10], Computed: r[11], Sparse: truth(r[12]), Collation: r[13], Position: int32(atoi(r[14]))})
	}
	// Primary keys and unique constraints, their columns in key order.
	rows, err = s.rows(ctx, `SELECT kc.parent_object_id, kc.type, kc.name, col.name
FROM sys.key_constraints kc
JOIN sys.index_columns ic ON ic.object_id = kc.parent_object_id AND ic.index_id = kc.unique_index_id
JOIN sys.columns col ON col.object_id = ic.object_id AND col.column_id = ic.column_id
ORDER BY kc.parent_object_id, kc.name, ic.key_ordinal`)
	if err != nil {
		return nil, fmt.Errorf("keys: %w", err)
	}
	for _, r := range rows {
		t := tables[r[0]]
		if t == nil {
			continue
		}
		if r[1] == "PK" {
			if t.PrimaryKey == nil {
				t.PrimaryKey = &datamigration.MSKey{Name: r[2]}
			}
			t.PrimaryKey.Columns = append(t.PrimaryKey.Columns, r[3])
			continue
		}
		if n := len(t.Uniques); n == 0 || t.Uniques[n-1].Name != r[2] {
			t.Uniques = append(t.Uniques, datamigration.MSKey{Name: r[2]})
		}
		t.Uniques[len(t.Uniques)-1].Columns = append(t.Uniques[len(t.Uniques)-1].Columns, r[3])
	}
	rows, err = s.rows(ctx, `SELECT fk.parent_object_id, fk.name, pc.name, rs.name, rt.name, rc.name,
  fk.delete_referential_action_desc, fk.update_referential_action_desc
FROM sys.foreign_keys fk
JOIN sys.foreign_key_columns fkc ON fkc.constraint_object_id = fk.object_id
JOIN sys.columns pc ON pc.object_id = fkc.parent_object_id AND pc.column_id = fkc.parent_column_id
JOIN sys.tables rt ON rt.object_id = fkc.referenced_object_id
JOIN sys.schemas rs ON rs.schema_id = rt.schema_id
JOIN sys.columns rc ON rc.object_id = fkc.referenced_object_id AND rc.column_id = fkc.referenced_column_id
ORDER BY fk.parent_object_id, fk.name, fkc.constraint_column_id`)
	if err != nil {
		return nil, fmt.Errorf("foreign keys: %w", err)
	}
	for _, r := range rows {
		t := tables[r[0]]
		if t == nil {
			continue
		}
		if n := len(t.ForeignKeys); n == 0 || t.ForeignKeys[n-1].Name != r[1] {
			t.ForeignKeys = append(t.ForeignKeys, datamigration.MSForeignKey{Name: r[1], RefSchema: r[3], RefTable: r[4], OnDelete: r[6], OnUpdate: r[7]})
		}
		f := &t.ForeignKeys[len(t.ForeignKeys)-1]
		f.Columns, f.RefColumns = append(f.Columns, r[2]), append(f.RefColumns, r[5])
	}
	rows, err = s.rows(ctx, `SELECT parent_object_id, name, definition FROM sys.check_constraints ORDER BY parent_object_id, name`)
	if err != nil {
		return nil, fmt.Errorf("check constraints: %w", err)
	}
	for _, r := range rows {
		if t := tables[r[0]]; t != nil {
			t.Checks = append(t.Checks, datamigration.MSCheck{Name: r[1], Definition: r[2]})
		}
	}
	rows, err = s.rows(ctx, `SELECT i.object_id, i.name, i.type_desc, i.is_unique, col.name
FROM sys.indexes i
JOIN sys.index_columns ic ON ic.object_id = i.object_id AND ic.index_id = i.index_id AND ic.is_included_column = 0
JOIN sys.columns col ON col.object_id = ic.object_id AND col.column_id = ic.column_id
WHERE i.type IN (1,2) AND i.is_primary_key = 0 AND i.is_unique_constraint = 0 AND i.is_hypothetical = 0
ORDER BY i.object_id, i.name, ic.key_ordinal`)
	if err != nil {
		return nil, fmt.Errorf("indexes: %w", err)
	}
	for _, r := range rows {
		t := tables[r[0]]
		if t == nil {
			continue
		}
		if n := len(t.Indexes); n == 0 || t.Indexes[n-1].Name != r[1] {
			t.Indexes = append(t.Indexes, datamigration.MSIndex{Name: r[1], Type: r[2], Unique: truth(r[3])})
		}
		x := &t.Indexes[len(t.Indexes)-1]
		x.Columns = append(x.Columns, r[4])
	}
	rows, err = s.rows(ctx, `SELECT tr.parent_id, tr.name, OBJECT_DEFINITION(tr.object_id), tr.is_instead_of_trigger,
  ISNULL(STUFF((SELECT ',' + te.type_desc FROM sys.trigger_events te WHERE te.object_id = tr.object_id FOR XML PATH('')), 1, 1, ''), '')
FROM sys.triggers tr WHERE tr.parent_class = 1 AND tr.is_ms_shipped = 0 ORDER BY tr.parent_id, tr.name`)
	if err != nil {
		return nil, fmt.Errorf("triggers: %w", err)
	}
	for _, r := range rows {
		if t := tables[r[0]]; t != nil {
			var ev []string
			if r[4] != "" {
				ev = strings.Split(r[4], ",")
			}
			t.Triggers = append(t.Triggers, datamigration.MSModule{Schema: t.Schema, Name: r[1], Definition: r[2], InsteadOf: truth(r[3]), Events: ev})
		}
	}
	// Change data capture instances, on a database that has CDC.
	if rows, err = s.rows(ctx, `IF (SELECT is_cdc_enabled FROM sys.databases WHERE database_id = DB_ID()) = 1
  EXEC('SELECT source_object_id, capture_instance FROM cdc.change_tables ORDER BY create_date')`); err == nil {
		for _, r := range rows {
			if t := tables[r[0]]; t != nil {
				// The newest instance of a table that has two.
				t.CaptureInstance = r[1]
			}
		}
	}
	for _, id := range order {
		c.Tables = append(c.Tables, *tables[id])
	}
	mods := func(where string) ([]datamigration.MSModule, error) {
		rows, err := s.rows(ctx, `SELECT s.name, o.name, OBJECT_DEFINITION(o.object_id) FROM sys.objects o JOIN sys.schemas s ON s.schema_id = o.schema_id
WHERE o.is_ms_shipped = 0 AND `+userSchemas+` AND `+where+` ORDER BY s.name, o.name`)
		var out []datamigration.MSModule
		for _, r := range rows {
			out = append(out, datamigration.MSModule{Schema: r[0], Name: r[1], Definition: r[2]})
		}
		return out, err
	}
	if c.Views, err = mods(`o.type = 'V'`); err != nil {
		return nil, fmt.Errorf("views: %w", err)
	}
	if c.Procedures, err = mods(`o.type = 'P'`); err != nil {
		return nil, fmt.Errorf("procedures: %w", err)
	}
	if c.Functions, err = mods(`o.type IN ('FN','IF','TF')`); err != nil {
		return nil, fmt.Errorf("functions: %w", err)
	}
	rows, err = s.rows(ctx, `SELECT s.name, q.name, CONVERT(bigint, q.start_value), CONVERT(bigint, q.minimum_value), CONVERT(bigint, q.maximum_value),
  CONVERT(bigint, q.increment), ISNULL(q.cache_size, 0), q.is_cycling
FROM sys.sequences q JOIN sys.schemas s ON s.schema_id = q.schema_id WHERE `+userSchemas+` ORDER BY s.name, q.name`)
	if err != nil {
		return nil, fmt.Errorf("sequences: %w", err)
	}
	for _, r := range rows {
		c.Sequences = append(c.Sequences, datamigration.MSSequence{Schema: r[0], Name: r[1], Start: atoi(r[2]), Min: atoi(r[3]), Max: atoi(r[4]),
			Increment: atoi(r[5]), Cache: atoi(r[6]), Cycle: truth(r[7])})
	}
	return c, nil
}

func truth(s string) bool { return s == "1" || strings.EqualFold(s, "true") }

// Prerequisites reads the database's settings a verification checks.
func (s *Source) Prerequisites(ctx context.Context) (datamigration.MSPrerequisites, error) {
	var p datamigration.MSPrerequisites
	rows, err := s.rows(ctx, `SELECT CONVERT(nvarchar(128), SERVERPROPERTY('ProductVersion')), CONVERT(nvarchar(128), SERVERPROPERTY('Edition')),
  is_cdc_enabled, snapshot_isolation_state, delayed_durability FROM sys.databases WHERE database_id = DB_ID()`)
	if err != nil {
		return p, err
	}
	if len(rows) == 1 {
		r := rows[0]
		p.Version, p.Edition, p.CDCEnabled, p.SnapshotIsolation = r[0], r[1], truth(r[2]), r[3] == "1"
		// delayed_durability: 0 disabled, 1 allowed, 2 forced.
		p.DelayedDurability = r[4] == "2"
	}
	// is_accelerated_database_recovery_on is SQL Server 2019's.
	if rows, err := s.rows(ctx, `SELECT is_accelerated_database_recovery_on FROM sys.databases WHERE database_id = DB_ID()`); err == nil && len(rows) == 1 {
		p.AcceleratedRecovery = truth(rows[0][0])
	}
	// SQL Server Agent's session, when the user may see sessions (VIEW
	// SERVER STATE); unknown otherwise.
	if rows, err := s.rows(ctx, `SELECT COUNT(*) FROM sys.dm_exec_sessions WHERE program_name LIKE N'SQLAgent%'`); err == nil && len(rows) == 1 {
		p.AgentKnown, p.AgentRunning = true, rows[0][0] != "0"
	}
	return p, nil
}

// MaxLSN is sys.fn_cdc_get_max_lsn() in hex, "" without CDC.
func (s *Source) MaxLSN(ctx context.Context) (string, error) {
	rows, err := s.rows(ctx, `SELECT CONVERT(varchar(22), sys.fn_cdc_get_max_lsn(), 2)`)
	if err != nil {
		return "", err
	}
	if len(rows) == 0 {
		return "", nil
	}
	return strings.ToUpper(rows[0][0]), nil
}

func quoteName(n string) string { return "[" + strings.ReplaceAll(n, "]", "]]") + "]" }

// expr is a column's value as PostgreSQL's text input of it.
func expr(c datamigration.MSRead) string {
	if c.Skip {
		return "CONVERT(nvarchar(max), NULL)"
	}
	q := quoteName(c.Name)
	switch strings.ToLower(c.Type) {
	case "bit":
		return "CASE WHEN " + q + " IS NULL THEN NULL WHEN " + q + " = 1 THEN 'true' ELSE 'false' END"
	case "datetime", "datetime2", "smalldatetime", "datetimeoffset":
		return "CONVERT(varchar(40), " + q + ", 126)"
	case "date":
		return "CONVERT(varchar(10), " + q + ", 23)"
	case "time":
		return "CONVERT(varchar(16), " + q + ")"
	case "binary", "varbinary", "image", "timestamp", "rowversion":
		return "'\\x' + CONVERT(varchar(max), CONVERT(varbinary(max), " + q + "), 2)"
	case "money", "smallmoney":
		return "CONVERT(varchar(40), " + q + ", 2)"
	case "float", "real":
		return "CONVERT(varchar(40), " + q + ", 3)"
	case "text", "ntext":
		return "CONVERT(nvarchar(max), CONVERT(nvarchar(max), " + q + "))"
	}
	return "CONVERT(nvarchar(max), " + q + ")"
}

func selectList(cols []datamigration.MSRead) string {
	out := make([]string, len(cols))
	for i, c := range cols {
		out[i] = expr(c)
	}
	return strings.Join(out, ", ")
}

func scan(r *sql.Rows, n, skip int) ([]*string, error) {
	vals := make([]sql.NullString, n+skip)
	ptrs := make([]any, len(vals))
	for i := range vals {
		ptrs[i] = &vals[i]
	}
	if err := r.Scan(ptrs...); err != nil {
		return nil, err
	}
	out := make([]*string, n)
	for i := 0; i < n; i++ {
		if v := vals[skip+i]; v.Valid {
			s := strings.ReplaceAll(v.String, "\x00", "")
			out[i] = &s
		}
	}
	return out, nil
}

// ReadTable reads a table in one snapshot transaction ("the full dump
// ... under SNAPSHOT isolation").
func (s *Source) ReadTable(ctx context.Context, schema, table string, cols []datamigration.MSRead, row func([]*string) error) error {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelSnapshot, ReadOnly: true})
	if err != nil {
		return err
	}
	defer tx.Rollback()
	r, err := tx.QueryContext(ctx, "SELECT "+selectList(cols)+" FROM "+quoteName(schema)+"."+quoteName(table))
	if err != nil {
		return err
	}
	defer r.Close()
	for r.Next() {
		v, err := scan(r, len(cols), 0)
		if err != nil {
			return err
		}
		if err := row(v); err != nil {
			return err
		}
	}
	return r.Err()
}

// Changes reads a capture instance's changes after LSN after (from its
// first when after is ""), up to upTo.
func (s *Source) Changes(ctx context.Context, ci string, cols []datamigration.MSRead, after, upTo string) ([]datamigration.MSChange, error) {
	if strings.ContainsAny(ci, "[]'\" ;") {
		return nil, fmt.Errorf("capture instance %q is not a name", ci)
	}
	q := `DECLARE @to binary(10) = CONVERT(binary(10), @p1, 2);
DECLARE @min binary(10) = sys.fn_cdc_get_min_lsn(@p3);
DECLARE @from binary(10) = CASE WHEN @p2 = '' THEN @min ELSE sys.fn_cdc_increment_lsn(CONVERT(binary(10), @p2, 2)) END;
IF @from < @min SET @from = @min;
IF @from <= @to
  SELECT __$operation, ` + selectList(cols) + `
  FROM cdc.fn_cdc_get_all_changes_` + ci + `(@from, @to, N'all update old')
  ORDER BY __$start_lsn, __$seqval, __$operation`
	r, err := s.db.QueryContext(ctx, q, upTo, after, ci)
	if err != nil {
		return nil, err
	}
	defer r.Close()
	var out []datamigration.MSChange
	for r.Next() {
		var op int
		vals := make([]sql.NullString, len(cols))
		ptrs := []any{&op}
		for i := range vals {
			ptrs = append(ptrs, &vals[i])
		}
		if err := r.Scan(ptrs...); err != nil {
			return nil, err
		}
		ch := datamigration.MSChange{Op: op, Values: make([]*string, len(cols))}
		for i, v := range vals {
			if v.Valid {
				s := strings.ReplaceAll(v.String, "\x00", "")
				ch.Values[i] = &s
			}
		}
		out = append(out, ch)
	}
	return out, r.Err()
}
