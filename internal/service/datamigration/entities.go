package datamigration

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	dmspb "cloud.google.com/go/clouddms/apiv1/clouddmspb"
)

// A conversion workspace's DESTINATION tree (#2257), read from the
// destination's PostgreSQL catalog: each kind of entity in one query
// answering a JSON array, so code with newlines survives the server's
// row output. System schemas and what extensions own are left out.
// Entity names: a schema's short name is its name and it has no parent;
// every other entity's parent_entity is its schema, a column, constraint,
// index or trigger being in its table's body. The strings Google's
// reference gives as examples are used for constraint types (PRIMARY_KEY,
// FOREIGN_KEY, UNIQUE, CHECK, EXCLUDE), index types (the access method,
// upper case: BTREE) and trigger types ("BEFORE EACH ROW",
// "AFTER STATEMENT"); their exact spelling is UNVERIFIED.
// Docs re-read 2026-11-28, still unanswered: https://docs.cloud.google.com/database-migration/docs/reference/rest/v1/DatabaseEntity

const userSchemas = `n.nspname NOT IN ('pg_catalog', 'information_schema', 'pg_toast') AND n.nspname NOT LIKE 'pg\_temp\_%' AND n.nspname NOT LIKE 'pg\_toast\_temp\_%'`

const notExtension = `NOT EXISTS (SELECT 1 FROM pg_depend dep WHERE dep.objid = %s AND dep.deptype = 'e')`

var entityQueries = map[string]string{
	"schemas": `SELECT coalesce(jsonb_agg(n.nspname ORDER BY n.nspname), '[]') FROM pg_namespace n WHERE ` + userSchemas +
		` AND ` + fmt.Sprintf(notExtension, "n.oid"),
	"tables": `SELECT coalesce(jsonb_agg(jsonb_build_object(
  'schema', n.nspname, 'name', c.relname, 'comment', coalesce(obj_description(c.oid, 'pg_class'), ''),
  'columns', (SELECT coalesce(jsonb_agg(jsonb_build_object(
      'name', col.column_name, 'type', col.data_type, 'udt', col.udt_name, 'length', coalesce(col.character_maximum_length, 0),
      'precision', coalesce(col.numeric_precision, 0), 'scale', coalesce(col.numeric_scale, 0), 'fsp', coalesce(col.datetime_precision, 0),
      'nullable', col.is_nullable = 'YES', 'default', coalesce(col.column_default, ''), 'pos', col.ordinal_position,
      'generated', col.is_identity = 'YES' OR col.is_generated = 'ALWAYS', 'collation', coalesce(col.collation_name, ''),
      'comment', coalesce(col_description(c.oid, col.ordinal_position::int), '')) ORDER BY col.ordinal_position), '[]')
    FROM information_schema.columns col WHERE col.table_schema = n.nspname AND col.table_name = c.relname),
  'constraints', (SELECT coalesce(jsonb_agg(jsonb_build_object(
      'name', k.conname, 'type', k.contype,
      'cols', (SELECT coalesce(jsonb_agg(a.attname ORDER BY u.ord), '[]') FROM unnest(k.conkey) WITH ORDINALITY u(num, ord) JOIN pg_attribute a ON a.attrelid = k.conrelid AND a.attnum = u.num),
      'reftable', coalesce((SELECT rn.nspname || '.' || rc.relname FROM pg_class rc JOIN pg_namespace rn ON rn.oid = rc.relnamespace WHERE rc.oid = k.confrelid), ''),
      'refcols', (SELECT coalesce(jsonb_agg(a.attname ORDER BY u.ord), '[]') FROM unnest(k.confkey) WITH ORDINALITY u(num, ord) JOIN pg_attribute a ON a.attrelid = k.confrelid AND a.attnum = u.num),
      'def', pg_get_constraintdef(k.oid)) ORDER BY k.conname), '[]') FROM pg_constraint k WHERE k.conrelid = c.oid),
  'indexes', (SELECT coalesce(jsonb_agg(jsonb_build_object(
      'name', ic.relname, 'unique', i.indisunique, 'method', am.amname, 'def', pg_get_indexdef(i.indexrelid),
      'cols', (SELECT coalesce(jsonb_agg(pg_get_indexdef(i.indexrelid, g.ord, true) ORDER BY g.ord), '[]') FROM generate_series(1, i.indnkeyatts::int) g(ord)))
      ORDER BY ic.relname), '[]') FROM pg_index i JOIN pg_class ic ON ic.oid = i.indexrelid JOIN pg_am am ON am.oid = ic.relam WHERE i.indrelid = c.oid),
  'triggers', (SELECT coalesce(jsonb_agg(jsonb_build_object('name', tg.tgname, 'def', pg_get_triggerdef(tg.oid, true), 'bits', tg.tgtype) ORDER BY tg.tgname), '[]')
    FROM pg_trigger tg WHERE tg.tgrelid = c.oid AND NOT tg.tgisinternal)
  ) ORDER BY n.nspname, c.relname), '[]')
FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace WHERE c.relkind IN ('r', 'p') AND NOT c.relispartition AND ` + userSchemas +
		` AND ` + fmt.Sprintf(notExtension, "c.oid"),
	"views": `SELECT coalesce(jsonb_agg(jsonb_build_object('schema', n.nspname, 'name', c.relname, 'kind', c.relkind,
  'def', pg_get_viewdef(c.oid, true)) ORDER BY n.nspname, c.relname), '[]')
FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace WHERE c.relkind IN ('v', 'm') AND ` + userSchemas +
		` AND ` + fmt.Sprintf(notExtension, "c.oid"),
	"sequences": `SELECT coalesce(jsonb_agg(jsonb_build_object('schema', s.schemaname, 'name', s.sequencename,
  'start', s.start_value::text, 'min', s.min_value::text, 'max', s.max_value::text, 'inc', s.increment_by,
  'cycle', s.cycle, 'cache', s.cache_size) ORDER BY s.schemaname, s.sequencename), '[]')
FROM pg_sequences s JOIN pg_namespace n ON n.nspname = s.schemaname JOIN pg_class c ON c.relnamespace = n.oid AND c.relname = s.sequencename
WHERE ` + userSchemas + ` AND ` + fmt.Sprintf(notExtension, "c.oid"),
	"routines": `SELECT coalesce(jsonb_agg(jsonb_build_object('schema', n.nspname, 'name', p.proname, 'kind', p.prokind,
  'def', pg_get_functiondef(p.oid)) ORDER BY n.nspname, p.proname, p.oid), '[]')
FROM pg_proc p JOIN pg_namespace n ON n.oid = p.pronamespace WHERE p.prokind IN ('f', 'p') AND ` + userSchemas +
		` AND ` + fmt.Sprintf(notExtension, "p.oid"),
}

type pgColumn struct {
	Name, Type, UDT, Default, Collation, Comment string
	Length                                       int64
	Precision, Scale, FSP, Pos                   int32
	Nullable, Generated                          bool
}

type pgConstraint struct {
	Name, Type, RefTable, Def string
	Cols, RefCols             []string
}

type pgIndex struct {
	Name, Method, Def string
	Unique            bool
	Cols              []string
}

type pgTrigger struct {
	Name, Def string
	Bits      int
}

type pgTable struct {
	Schema, Name, Comment string
	Columns               []pgColumn
	Constraints           []pgConstraint
	Indexes               []pgIndex
	Triggers              []pgTrigger
}

type pgObject struct {
	Schema, Name, Kind, Def string
	Start, Min, Max         string
	Inc, Cache              int64
	Cycle                   bool
}

// readPostgresEntities reads a PostgreSQL server's database db ("" its
// default) as a DESTINATION tree.
func (s *Server) readPostgresEntities(ctx context.Context, t Target, db string) ([]*dmspb.DatabaseEntity, error) {
	read := func(kind string, into any) error {
		rows, err := s.opts.Backend.QueryTarget(ctx, t, db, entityQueries[kind])
		if err != nil {
			return fmt.Errorf("read the destination's %s: %w", kind, err)
		}
		var b strings.Builder
		for _, r := range rows {
			b.WriteString(strings.Join(r, ""))
		}
		if b.Len() == 0 {
			return nil
		}
		if err := json.Unmarshal([]byte(b.String()), into); err != nil {
			return fmt.Errorf("read the destination's %s: %w", kind, err)
		}
		return nil
	}
	var schemas []string
	var tables []pgTable
	var views, seqs, routines []pgObject
	for kind, into := range map[string]any{"schemas": &schemas, "tables": &tables, "views": &views, "sequences": &seqs, "routines": &routines} {
		if err := read(kind, into); err != nil {
			return nil, err
		}
	}
	tree := dmspb.DatabaseEntity_DESTINATION
	var out []*dmspb.DatabaseEntity
	for _, sc := range schemas {
		out = append(out, &dmspb.DatabaseEntity{ShortName: sc, Tree: tree, EntityType: dmspb.DatabaseEntityType_DATABASE_ENTITY_TYPE_SCHEMA,
			EntityBody: &dmspb.DatabaseEntity_Schema{Schema: &dmspb.SchemaEntity{}}})
	}
	for _, tb := range tables {
		body := &dmspb.TableEntity{Comment: tb.Comment}
		for _, c := range tb.Columns {
			col := &dmspb.ColumnEntity{Name: c.Name, DataType: c.Type, Length: c.Length, Precision: c.Precision, Scale: c.Scale,
				Nullable: c.Nullable, AutoGenerated: c.Generated, Collation: c.Collation, Comment: c.Comment, OrdinalPosition: c.Pos, DefaultValue: c.Default}
			if strings.Contains(c.Type, "time") {
				col.FractionalSecondsPrecision, col.Precision = c.FSP, 0
			}
			switch c.Type {
			case "ARRAY":
				col.Array, col.DataType = true, strings.TrimPrefix(c.UDT, "_")
			case "USER-DEFINED":
				col.Udt, col.DataType = true, c.UDT
			}
			body.Columns = append(body.Columns, col)
		}
		for _, k := range tb.Constraints {
			body.Constraints = append(body.Constraints, &dmspb.ConstraintEntity{Name: k.Name, Type: constraintType(k.Type),
				TableColumns: k.Cols, ReferenceTable: k.RefTable, ReferenceColumns: k.RefCols, TableName: tb.Schema + "." + tb.Name})
		}
		for _, i := range tb.Indexes {
			body.Indices = append(body.Indices, &dmspb.IndexEntity{Name: i.Name, Type: strings.ToUpper(i.Method), TableColumns: i.Cols, Unique: i.Unique})
		}
		for _, tg := range tb.Triggers {
			ev, when := triggerKind(tg.Bits)
			body.Triggers = append(body.Triggers, &dmspb.TriggerEntity{Name: tg.Name, TriggeringEvents: ev, TriggerType: when, SqlCode: tg.Def})
		}
		out = append(out, &dmspb.DatabaseEntity{ShortName: tb.Name, ParentEntity: tb.Schema, Tree: tree,
			EntityType: dmspb.DatabaseEntityType_DATABASE_ENTITY_TYPE_TABLE, EntityBody: &dmspb.DatabaseEntity_Table{Table: body}})
	}
	for _, v := range views {
		qn := quotePGName(v.Schema) + "." + quotePGName(v.Name)
		if v.Kind == "m" {
			out = append(out, &dmspb.DatabaseEntity{ShortName: v.Name, ParentEntity: v.Schema, Tree: tree,
				EntityType: dmspb.DatabaseEntityType_DATABASE_ENTITY_TYPE_MATERIALIZED_VIEW,
				EntityBody: &dmspb.DatabaseEntity_MaterializedView{MaterializedView: &dmspb.MaterializedViewEntity{SqlCode: "CREATE MATERIALIZED VIEW " + qn + " AS\n" + v.Def}}})
			continue
		}
		out = append(out, &dmspb.DatabaseEntity{ShortName: v.Name, ParentEntity: v.Schema, Tree: tree,
			EntityType: dmspb.DatabaseEntityType_DATABASE_ENTITY_TYPE_VIEW,
			EntityBody: &dmspb.DatabaseEntity_View{View: &dmspb.ViewEntity{SqlCode: "CREATE OR REPLACE VIEW " + qn + " AS\n" + v.Def}}})
	}
	for _, q := range seqs {
		out = append(out, &dmspb.DatabaseEntity{ShortName: q.Name, ParentEntity: q.Schema, Tree: tree,
			EntityType: dmspb.DatabaseEntityType_DATABASE_ENTITY_TYPE_SEQUENCE,
			EntityBody: &dmspb.DatabaseEntity_Sequence{Sequence: &dmspb.SequenceEntity{Increment: q.Inc, StartValue: []byte(q.Start),
				MinValue: []byte(q.Min), MaxValue: []byte(q.Max), Cycle: q.Cycle, Cache: q.Cache}}})
	}
	for _, r := range routines {
		if r.Kind == "p" {
			out = append(out, &dmspb.DatabaseEntity{ShortName: r.Name, ParentEntity: r.Schema, Tree: tree,
				EntityType: dmspb.DatabaseEntityType_DATABASE_ENTITY_TYPE_STORED_PROCEDURE,
				EntityBody: &dmspb.DatabaseEntity_StoredProcedure{StoredProcedure: &dmspb.StoredProcedureEntity{SqlCode: r.Def}}})
			continue
		}
		out = append(out, &dmspb.DatabaseEntity{ShortName: r.Name, ParentEntity: r.Schema, Tree: tree,
			EntityType: dmspb.DatabaseEntityType_DATABASE_ENTITY_TYPE_FUNCTION,
			EntityBody: &dmspb.DatabaseEntity_DatabaseFunction{DatabaseFunction: &dmspb.FunctionEntity{SqlCode: r.Def}}})
	}
	sort.SliceStable(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if a.GetParentEntity() != b.GetParentEntity() {
			return a.GetParentEntity() < b.GetParentEntity()
		}
		if a.GetEntityType() != b.GetEntityType() {
			return a.GetEntityType() < b.GetEntityType()
		}
		return a.GetShortName() < b.GetShortName()
	})
	return out, nil
}

func constraintType(c string) string {
	switch c {
	case "p":
		return "PRIMARY_KEY"
	case "f":
		return "FOREIGN_KEY"
	case "u":
		return "UNIQUE"
	case "c":
		return "CHECK"
	case "x":
		return "EXCLUDE"
	case "t":
		return "TRIGGER"
	}
	return strings.ToUpper(c)
}

// triggerKind decodes pg_trigger.tgtype: 1 ROW, 2 BEFORE, 4 INSERT,
// 8 DELETE, 16 UPDATE, 32 TRUNCATE, 64 INSTEAD.
func triggerKind(bits int) ([]string, string) {
	var ev []string
	for _, e := range []struct {
		bit  int
		name string
	}{{4, "INSERT"}, {16, "UPDATE"}, {8, "DELETE"}, {32, "TRUNCATE"}} {
		if bits&e.bit != 0 {
			ev = append(ev, e.name)
		}
	}
	when := "AFTER"
	switch {
	case bits&64 != 0:
		when = "INSTEAD OF"
	case bits&2 != 0:
		when = "BEFORE"
	}
	if bits&1 != 0 {
		return ev, when + " EACH ROW"
	}
	return ev, when + " STATEMENT"
}

func quotePGName(s string) string { return `"` + strings.ReplaceAll(s, `"`, `""`) + `"` }
