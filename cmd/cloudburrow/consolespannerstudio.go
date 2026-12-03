package main

// Spanner's console pages as Google's console has them (#1859): the
// database's catalogue (tables, indexes, views, change streams, sequences)
// read from INFORMATION_SCHEMA in either dialect, Spanner Studio's calls
// (the Explorer, Run and Explain) through POST /api/studio/spanner, Create
// database on the instance's Overview (GoogleSQL or PostgreSQL), and a
// table's Data tab with Insert row, Edit row and Delete row.
//
// Measured on the emulator (cloud-spanner-emulator 1.5.58, 2026-11-19): a
// PostgreSQL-dialect database is created and queried, the catalogue's views
// list views, change streams and sequences, and labels are kept on an
// instance.
//
// Query plans (#2029): Run runs a query in PROFILE mode, as Google's
// Spanner Studio does, and Explain in PLAN mode (AnalyzeQuery). Run's
// drop-down, as Google's has it, changes that to Results only (NORMAL mode)
// or Explanation only (PLAN mode). The Spanner
// front serves both with the plan it builds from the query and the schema
// (internal/spannerfront/plan.go), PROFILE with every operator's execution
// statistics and the query's; the Explanation tab draws the plan as
// Google's query plan visualizer does. A query the front's planner does not
// plan is refused UNIMPLEMENTED: Run then runs it in WITH_STATS mode and
// the Explanation tab says why there is no plan.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"cloud.google.com/go/spanner"
	database "cloud.google.com/go/spanner/admin/database/apiv1"
	databasepb "cloud.google.com/go/spanner/admin/database/apiv1/databasepb"
	sppb "cloud.google.com/go/spanner/apiv1/spannerpb"
	"google.golang.org/api/iterator"
	"google.golang.org/grpc/codes"
	"google.golang.org/protobuf/encoding/protojson"

	"github.com/cloudburrow/cloudburrow/internal/console"
)

// spannerCatalog is what a database holds, from its INFORMATION_SCHEMA.
type spannerCatalog struct {
	Dialect       string                `json:"dialect"`
	Tables        []spannerCatalogTable `json:"tables"`
	Indexes       [][4]string           `json:"indexes"`       // table, index, unique, state
	Views         [][2]string           `json:"views"`         // name, definition
	ChangeStreams [][2]string           `json:"changeStreams"` // name, all
	Sequences     [][2]string           `json:"sequences"`     // name, type
	// Models are the database's ML models (GoogleSQL's only), the
	// Explorer's Models node: name and whether the model is remote.
	Models [][2]string `json:"models"`
	// Roles are the database's roles, the Explorer's Roles node: those
	// CREATE ROLE made, then the system roles.
	Roles []string `json:"roles"`
	// Schemas are the database's named schemas (#2304), the Explorer's
	// Schemas node: a table, view, index, sequence, change stream, model or
	// graph in one is named schema.name, as a query names it
	// (<https://docs.cloud.google.com/spanner/docs/named-schemas>).
	Schemas []string `json:"schemas"`
	// Graphs are the database's property graphs (GoogleSQL's only), the
	// Explorer's Graphs node with each graph's Nodes and Edges.
	Graphs []spannerGraph `json:"graphs"`
	// Placements are the database's geo-partitioning placements (#2342),
	// the Explorer's Placements node, from INFORMATION_SCHEMA.PLACEMENTS and
	// PLACEMENT_OPTIONS.
	Placements []spannerPlacement `json:"placements"`
	// Errors names the part that could not be read, by its key.
	Errors map[string]string `json:"errors,omitempty"`
}

// spannerCatalogTable is a table as the Explorer lists it: its name
// (schema.name in a named schema), its interleaving parent, its columns
// (name, type) and its Indexes and keys (#2342).
type spannerCatalogTable struct {
	Name    string       `json:"name"`
	Parent  string       `json:"parent,omitempty"`
	Columns [][2]string  `json:"columns"`
	Keys    []spannerKey `json:"keys"`
}

// spannerKey is one of a table's Indexes and keys: its primary key
// (PRIMARY_KEY, Spanner's name for the primary key's index), each of its
// secondary indexes, and each foreign key it declares, with its key columns
// (DESC where descending, as DDL writes them) and, for a foreign key, the
// table and columns it references and its ON DELETE action. Google's
// console names the group "Indexes and keys"
// (<https://docs.cloud.google.com/spanner/docs/manage-data-using-console>);
// how it draws each entry is not documented.
type spannerKey struct {
	Name    string `json:"name"`
	Kind    string `json:"kind"` // Primary key, Index, Unique index, Foreign key
	Columns string `json:"columns"`
	// References is a foreign key's referenced table and columns,
	// "Singers (SingerId)".
	References string `json:"references,omitempty"`
	// Detail is a foreign key's ON DELETE CASCADE and NOT ENFORCED.
	Detail string `json:"detail,omitempty"`
}

// spannerPlacement is a placement as the Explorer lists it: its name,
// whether it is the database's default placement, and its options.
type spannerPlacement struct {
	Name              string `json:"name"`
	Default           bool   `json:"default,omitempty"`
	InstancePartition string `json:"instancePartition,omitempty"`
	DefaultLeader     string `json:"defaultLeader,omitempty"`
}

// spannerGraph is a property graph as the Explorer lists it: its name
// (schema.name in a named schema) and its node and edge tables' element
// names.
type spannerGraph struct {
	Name  string   `json:"name"`
	Nodes []string `json:"nodes"`
	Edges []string `json:"edges"`
}

// spannerSystemSchemas are the schemas the catalogue leaves out: Spanner's
// own, read-only ("System-level views in the INFORMATION_SCHEMA and
// SPANNER_SYS schemas are read-only",
// <https://docs.cloud.google.com/spanner/docs/manage-data-using-console>).
const (
	spannerSystemSchemasSQL = "('INFORMATION_SCHEMA', 'SPANNER_SYS')"
	spannerSystemSchemasPG  = "('information_schema', 'spanner_sys', 'pg_catalog')"
)

// spannerQualified is an object's name as a query names it: name in the
// default schema (empty in GoogleSQL, public in PostgreSQL), schema.name in a
// named one.
func spannerQualified(pg bool, schema, name string) string {
	if schema == "" || pg && schema == "public" {
		return name
	}
	return schema + "." + name
}

// spannerSplitName is spannerQualified's inverse. A Spanner identifier has
// no dot, so the first one separates the schema.
func spannerSplitName(pg bool, qualified string) (schema, name string) {
	if s, n, ok := strings.Cut(qualified, "."); ok {
		return s, n
	}
	if pg {
		return "public", qualified
	}
	return "", qualified
}

// spannerRows runs sql and renders every cell as text.
func spannerRows(ctx context.Context, c *spanner.Client, sql string) ([][]string, error) {
	it := c.Single().Query(ctx, spanner.Statement{SQL: sql})
	defer it.Stop()
	var out [][]string
	for {
		row, err := it.Next()
		if errors.Is(err, iterator.Done) {
			return out, nil
		}
		if err != nil {
			return out, err
		}
		cells := make([]string, row.Size())
		for i := range cells {
			var v spanner.GenericColumnValue
			if err := row.Column(i, &v); err != nil {
				return out, err
			}
			cells[i] = renderSpannerValue(v)
			if cells[i] == "—" {
				cells[i] = ""
			}
		}
		out = append(out, cells)
	}
}

// spannerCatalogSQL is each part's query, per dialect: a PostgreSQL
// database's catalogue is information_schema with lowercase names and the
// public schema.
var spannerCatalogSQL = map[string]map[string]string{
	"GOOGLE_STANDARD_SQL": {
		"tables": "SELECT TABLE_SCHEMA, TABLE_NAME, IFNULL(PARENT_TABLE_NAME, '') FROM INFORMATION_SCHEMA.TABLES " +
			"WHERE TABLE_SCHEMA NOT IN " + spannerSystemSchemasSQL + " AND TABLE_TYPE = 'BASE TABLE' ORDER BY TABLE_SCHEMA, TABLE_NAME",
		"columns": "SELECT TABLE_SCHEMA, TABLE_NAME, COLUMN_NAME, SPANNER_TYPE FROM INFORMATION_SCHEMA.COLUMNS " +
			"WHERE TABLE_SCHEMA NOT IN " + spannerSystemSchemasSQL + " ORDER BY TABLE_SCHEMA, TABLE_NAME, ORDINAL_POSITION",
		"indexes": "SELECT TABLE_SCHEMA, TABLE_NAME, INDEX_NAME, IS_UNIQUE, IFNULL(INDEX_STATE, '') FROM INFORMATION_SCHEMA.INDEXES " +
			"WHERE TABLE_SCHEMA NOT IN " + spannerSystemSchemasSQL + " AND INDEX_TYPE = 'INDEX' ORDER BY TABLE_SCHEMA, TABLE_NAME, INDEX_NAME",
		"views": "SELECT TABLE_SCHEMA, TABLE_NAME, IFNULL(VIEW_DEFINITION, '') FROM INFORMATION_SCHEMA.VIEWS " +
			"WHERE TABLE_SCHEMA NOT IN " + spannerSystemSchemasSQL + " ORDER BY TABLE_SCHEMA, TABLE_NAME",
		"changeStreams": "SELECT CHANGE_STREAM_SCHEMA, CHANGE_STREAM_NAME, `ALL` FROM INFORMATION_SCHEMA.CHANGE_STREAMS " +
			"ORDER BY CHANGE_STREAM_SCHEMA, CHANGE_STREAM_NAME",
		"sequences": "SELECT `SCHEMA`, NAME, DATA_TYPE FROM INFORMATION_SCHEMA.SEQUENCES ORDER BY `SCHEMA`, NAME",
		"models":    "SELECT MODEL_SCHEMA, MODEL_NAME, IS_REMOTE FROM INFORMATION_SCHEMA.MODELS ORDER BY MODEL_SCHEMA, MODEL_NAME",
		"schemas": "SELECT SCHEMA_NAME FROM INFORMATION_SCHEMA.SCHEMATA " +
			"WHERE SCHEMA_NAME != '' AND SCHEMA_NAME NOT IN " + spannerSystemSchemasSQL + " ORDER BY SCHEMA_NAME",
		// A table's Indexes and keys (#2342): every index's key columns
		// (the primary key's index is PRIMARY_KEY), the foreign keys with
		// the constraint they reference, and every constraint's columns.
		"indexColumns": "SELECT TABLE_SCHEMA, TABLE_NAME, INDEX_NAME, COLUMN_NAME, IFNULL(COLUMN_ORDERING, '') FROM INFORMATION_SCHEMA.INDEX_COLUMNS " +
			"WHERE TABLE_SCHEMA NOT IN " + spannerSystemSchemasSQL + " AND ORDINAL_POSITION IS NOT NULL ORDER BY TABLE_SCHEMA, TABLE_NAME, INDEX_NAME, ORDINAL_POSITION",
		"foreignKeys": "SELECT tc.TABLE_SCHEMA, tc.TABLE_NAME, tc.CONSTRAINT_SCHEMA, tc.CONSTRAINT_NAME, rc.UNIQUE_CONSTRAINT_SCHEMA, rc.UNIQUE_CONSTRAINT_NAME, " +
			"ref.TABLE_SCHEMA, ref.TABLE_NAME, IFNULL(rc.DELETE_RULE, ''), IFNULL(tc.ENFORCED, '') FROM INFORMATION_SCHEMA.TABLE_CONSTRAINTS AS tc " +
			"JOIN INFORMATION_SCHEMA.REFERENTIAL_CONSTRAINTS AS rc ON tc.CONSTRAINT_SCHEMA = rc.CONSTRAINT_SCHEMA AND tc.CONSTRAINT_NAME = rc.CONSTRAINT_NAME " +
			"JOIN INFORMATION_SCHEMA.TABLE_CONSTRAINTS AS ref ON rc.UNIQUE_CONSTRAINT_SCHEMA = ref.CONSTRAINT_SCHEMA AND rc.UNIQUE_CONSTRAINT_NAME = ref.CONSTRAINT_NAME " +
			"WHERE tc.CONSTRAINT_TYPE = 'FOREIGN KEY' AND tc.TABLE_SCHEMA NOT IN " + spannerSystemSchemasSQL + " ORDER BY tc.TABLE_SCHEMA, tc.TABLE_NAME, tc.CONSTRAINT_NAME",
		"keyColumns": "SELECT CONSTRAINT_SCHEMA, CONSTRAINT_NAME, COLUMN_NAME, IFNULL(POSITION_IN_UNIQUE_CONSTRAINT, 0) FROM INFORMATION_SCHEMA.KEY_COLUMN_USAGE " +
			"WHERE CONSTRAINT_SCHEMA NOT IN " + spannerSystemSchemasSQL + " ORDER BY CONSTRAINT_SCHEMA, CONSTRAINT_NAME, ORDINAL_POSITION",
		// The emulator has neither view: the Spanner front answers them
		// from the database's CREATE PLACEMENT statements.
		"placements": "SELECT p.PLACEMENT_NAME, p.IS_DEFAULT, IFNULL(o.OPTION_NAME, ''), IFNULL(o.OPTION_VALUE, '') FROM INFORMATION_SCHEMA.PLACEMENTS AS p " +
			"LEFT JOIN INFORMATION_SCHEMA.PLACEMENT_OPTIONS AS o ON p.PLACEMENT_NAME = o.PLACEMENT_NAME ORDER BY p.PLACEMENT_NAME, o.OPTION_NAME",
		"graphs": "SELECT PROPERTY_GRAPH_SCHEMA, PROPERTY_GRAPH_NAME, TO_JSON_STRING(PROPERTY_GRAPH_METADATA_JSON) " +
			"FROM INFORMATION_SCHEMA.PROPERTY_GRAPHS ORDER BY PROPERTY_GRAPH_SCHEMA, PROPERTY_GRAPH_NAME",
	},
	"POSTGRESQL": {
		"tables": "SELECT table_schema, table_name, COALESCE(parent_table_name, '') FROM information_schema.tables " +
			"WHERE table_schema NOT IN " + spannerSystemSchemasPG + " AND table_type = 'BASE TABLE' ORDER BY table_schema, table_name",
		"columns": "SELECT table_schema, table_name, column_name, spanner_type FROM information_schema.columns " +
			"WHERE table_schema NOT IN " + spannerSystemSchemasPG + " ORDER BY table_schema, table_name, ordinal_position",
		"indexes": "SELECT table_schema, table_name, index_name, is_unique, COALESCE(index_state, '') FROM information_schema.indexes " +
			"WHERE table_schema NOT IN " + spannerSystemSchemasPG + " AND index_type = 'INDEX' ORDER BY table_schema, table_name, index_name",
		"views": "SELECT table_schema, table_name, COALESCE(view_definition, '') FROM information_schema.views " +
			"WHERE table_schema NOT IN " + spannerSystemSchemasPG + " ORDER BY table_schema, table_name",
		"changeStreams": `SELECT change_stream_schema, change_stream_name, "all" FROM information_schema.change_streams ` +
			"ORDER BY change_stream_schema, change_stream_name",
		// information_schema.sequences names its columns sequence_schema
		// and sequence_name in PostgreSQL
		// (<https://docs.cloud.google.com/spanner/docs/information-schema-pg>).
		"sequences": "SELECT sequence_schema, sequence_name, data_type FROM information_schema.sequences ORDER BY sequence_schema, sequence_name",
		"schemas": "SELECT schema_name FROM information_schema.schemata " +
			"WHERE schema_name != 'public' AND schema_name NOT IN " + spannerSystemSchemasPG + " ORDER BY schema_name",
		"indexColumns": "SELECT table_schema, table_name, index_name, column_name, COALESCE(column_ordering, '') FROM information_schema.index_columns " +
			"WHERE table_schema NOT IN " + spannerSystemSchemasPG + " AND ordinal_position IS NOT NULL ORDER BY table_schema, table_name, index_name, ordinal_position",
		"foreignKeys": "SELECT tc.table_schema, tc.table_name, tc.constraint_schema, tc.constraint_name, rc.unique_constraint_schema, rc.unique_constraint_name, " +
			"ref.table_schema, ref.table_name, COALESCE(rc.delete_rule, ''), COALESCE(tc.enforced, '') FROM information_schema.table_constraints AS tc " +
			"JOIN information_schema.referential_constraints AS rc ON tc.constraint_schema = rc.constraint_schema AND tc.constraint_name = rc.constraint_name " +
			"JOIN information_schema.table_constraints AS ref ON rc.unique_constraint_schema = ref.constraint_schema AND rc.unique_constraint_name = ref.constraint_name " +
			"WHERE tc.constraint_type = 'FOREIGN KEY' AND tc.table_schema NOT IN " + spannerSystemSchemasPG + " ORDER BY tc.table_schema, tc.table_name, tc.constraint_name",
		"keyColumns": "SELECT constraint_schema, constraint_name, column_name, COALESCE(position_in_unique_constraint, 0) FROM information_schema.key_column_usage " +
			"WHERE constraint_schema NOT IN " + spannerSystemSchemasPG + " ORDER BY constraint_schema, constraint_name, ordinal_position",
		"placements": "SELECT p.placement_name, p.is_default, COALESCE(o.option_name, ''), COALESCE(o.option_value, '') FROM information_schema.placements AS p " +
			"LEFT JOIN information_schema.placement_options AS o ON p.placement_name = o.placement_name ORDER BY p.placement_name, o.option_name",
	},
}

// readSpannerCatalog reads every part; a part that fails is named in Errors
// and the others are still read.
func readSpannerCatalog(ctx context.Context, c *spanner.Client, dialect string) spannerCatalog {
	if dialect != "POSTGRESQL" {
		dialect = "GOOGLE_STANDARD_SQL"
	}
	rows, errs := map[string][][]string{}, map[string]string{}
	for key, sql := range spannerCatalogSQL[dialect] {
		r, err := spannerRows(ctx, c, sql)
		if err != nil {
			errs[key] = err.Error()
		}
		rows[key] = r
	}
	return spannerCatalogFromRows(dialect, rows, errs)
}

// spannerCatalogFromRows is the catalogue from each part's rows, as
// spannerCatalogSQL reads them, and the parts that could not be read.
// Every object a schema holds is named schema.name in a named schema, the
// default schema's first.
func spannerCatalogFromRows(dialect string, rows map[string][][]string, errs map[string]string) spannerCatalog {
	cat := spannerCatalog{Dialect: dialect, Errors: map[string]string{}}
	for k, v := range errs {
		cat.Errors[k] = v
	}
	part := func(key string) [][]string { return rows[key] }
	pg := dialect == "POSTGRESQL"
	// part's rows with the default schema's first (PostgreSQL's public
	// schema sorts among the named ones), the first column, the schema,
	// folded into the second, the name, as schema.name.
	qualified := func(key string) [][]string {
		rows := slices.Clone(part(key))
		sort.SliceStable(rows, func(i, j int) bool {
			return spannerQualified(pg, rows[i][0], "") == "" && spannerQualified(pg, rows[j][0], "") != ""
		})
		out := make([][]string, 0, len(rows))
		for _, r := range rows {
			out = append(out, append([]string{spannerQualified(pg, r[0], r[1])}, r[2:]...))
		}
		return out
	}
	index := map[string]int{}
	for _, r := range qualified("tables") {
		cat.Tables = append(cat.Tables, spannerCatalogTable{Name: r[0], Parent: r[1], Columns: [][2]string{}, Keys: []spannerKey{}})
		index[r[0]] = len(cat.Tables) - 1
	}
	for _, r := range qualified("columns") {
		if i, ok := index[r[0]]; ok {
			cat.Tables[i].Columns = append(cat.Tables[i].Columns, [2]string{r[1], r[2]})
		}
	}
	cat.Indexes = [][4]string{}
	for _, r := range part("indexes") {
		// a named schema's index is schema.index on schema.table
		cat.Indexes = append(cat.Indexes, [4]string{spannerQualified(pg, r[0], r[1]), spannerQualified(pg, r[0], r[2]), spannerYes(r[3]), r[4]})
	}
	sort.SliceStable(cat.Indexes, func(i, j int) bool {
		return !strings.Contains(cat.Indexes[i][0], ".") && strings.Contains(cat.Indexes[j][0], ".")
	})
	two := func(rows [][]string) [][2]string {
		out := [][2]string{}
		for _, r := range rows {
			out = append(out, [2]string{r[0], r[1]})
		}
		return out
	}
	cat.Views, cat.ChangeStreams, cat.Sequences = two(qualified("views")), two(qualified("changeStreams")), two(qualified("sequences"))
	for i := range cat.ChangeStreams {
		cat.ChangeStreams[i][1] = spannerYes(cat.ChangeStreams[i][1])
	}
	cat.Models = [][2]string{}
	if !pg {
		// a model is remote (IS_REMOTE), the only kind Spanner has
		cat.Models = two(qualified("models"))
		for i := range cat.Models {
			cat.Models[i][1] = spannerYes(cat.Models[i][1])
		}
	}
	cat.Roles = []string{}
	cat.Schemas = []string{}
	for _, r := range part("schemas") {
		cat.Schemas = append(cat.Schemas, r[0])
	}
	cat.Graphs = []spannerGraph{}
	if !pg {
		gs, err := spannerGraphsFromRows(part("graphs"))
		if err != nil {
			cat.Errors["graphs"] = err.Error()
		}
		cat.Graphs = gs
	}
	spannerTableKeys(&cat, pg, index, part("indexes"), part("indexColumns"), part("foreignKeys"), part("keyColumns"))
	cat.Placements = spannerPlacementsFromRows(part("placements"))
	if len(cat.Errors) == 0 {
		cat.Errors = nil
	}
	return cat
}

// spannerTableKeys fills each table's Indexes and keys: its primary key,
// then its secondary indexes (as the indexes part reads them, unique or
// not), then the foreign keys it declares, each with its key columns.
func spannerTableKeys(cat *spannerCatalog, pg bool, index map[string]int, indexes, indexColumns, foreignKeys, keyColumns [][]string) {
	// an index's key columns, by schema.table and index name
	cols := map[[2]string][]string{}
	for _, r := range indexColumns {
		k := [2]string{spannerQualified(pg, r[0], r[1]), r[2]}
		c := r[3]
		if strings.EqualFold(r[4], "DESC") {
			c += " DESC"
		}
		cols[k] = append(cols[k], c)
	}
	add := func(table string, key spannerKey) {
		if i, ok := index[table]; ok {
			cat.Tables[i].Keys = append(cat.Tables[i].Keys, key)
		}
	}
	for _, t := range cat.Tables {
		if c, ok := cols[[2]string{t.Name, "PRIMARY_KEY"}]; ok {
			add(t.Name, spannerKey{Name: "PRIMARY_KEY", Kind: "Primary key", Columns: strings.Join(c, ", ")})
		}
	}
	for _, r := range indexes {
		table := spannerQualified(pg, r[0], r[1])
		kind := "Index"
		if spannerYes(r[3]) == "Yes" {
			kind = "Unique index"
		}
		add(table, spannerKey{Name: spannerQualified(pg, r[0], r[2]), Kind: kind, Columns: strings.Join(cols[[2]string{table, r[2]}], ", ")})
	}
	// a constraint's columns, in order, and each one's position in the
	// constraint it references (a foreign key's)
	type keyCol struct {
		name string
		ref  int
	}
	constraint := map[[2]string][]keyCol{}
	for _, r := range keyColumns {
		k := [2]string{r[0], r[1]}
		ref, _ := strconv.Atoi(r[3])
		constraint[k] = append(constraint[k], keyCol{r[2], ref})
	}
	for _, r := range foreignKeys {
		own, refd := constraint[[2]string{r[2], r[3]}], constraint[[2]string{r[4], r[5]}]
		var from, to []string
		for _, c := range own {
			from = append(from, c.name)
			if c.ref >= 1 && c.ref <= len(refd) {
				to = append(to, refd[c.ref-1].name)
			}
		}
		var detail []string
		if strings.EqualFold(r[8], "CASCADE") {
			detail = append(detail, "ON DELETE CASCADE")
		}
		if strings.EqualFold(r[9], "NO") {
			detail = append(detail, "NOT ENFORCED")
		}
		add(spannerQualified(pg, r[0], r[1]), spannerKey{Name: spannerQualified(pg, r[2], r[3]), Kind: "Foreign key",
			Columns: strings.Join(from, ", "), References: spannerQualified(pg, r[6], r[7]) + " (" + strings.Join(to, ", ") + ")",
			Detail: strings.Join(detail, ", ")})
	}
}

// spannerPlacementsFromRows reads the placements part's rows (name, is
// default, option name, option value; a row per option), the default
// placement first.
func spannerPlacementsFromRows(rows [][]string) []spannerPlacement {
	out := []spannerPlacement{}
	at := map[string]int{}
	for _, r := range rows {
		i, ok := at[r[0]]
		if !ok {
			out = append(out, spannerPlacement{Name: r[0], Default: spannerYes(r[1]) == "Yes"})
			i = len(out) - 1
			at[r[0]] = i
		}
		switch strings.ToLower(r[2]) {
		case "instance_partition":
			out[i].InstancePartition = r[3]
		case "default_leader":
			out[i].DefaultLeader = r[3]
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Default && !out[j].Default })
	return out
}

// spannerRoleNames lists the database's roles for the Explorer's Roles
// node, as ListDatabaseRoles names them: those CREATE ROLE made, by name,
// then Spanner's system roles.
func spannerRoleNames(ctx context.Context, dbAdmin *database.DatabaseAdminClient, dbName string) ([]string, error) {
	var names []string
	it := dbAdmin.ListDatabaseRoles(ctx, &databasepb.ListDatabaseRolesRequest{Parent: dbName})
	for {
		r, err := it.Next()
		if errors.Is(err, iterator.Done) {
			break
		}
		if err != nil {
			return spannerSortRoles(names), fmt.Errorf("listing database roles: %w", err)
		}
		names = append(names, lastSegment(r.GetName()))
	}
	return spannerSortRoles(names), nil
}

// spannerSortRoles orders role names as the Explorer lists them: the
// user-defined roles, then the system roles, each by name (public,
// spanner_info_reader and spanner_sys_reader:
// <https://docs.cloud.google.com/spanner/docs/fgac-system-roles>).
func spannerSortRoles(names []string) []string {
	out := slices.Clone(names)
	if out == nil {
		out = []string{}
	}
	system := func(n string) bool {
		return n == "public" || n == "spanner_info_reader" || n == "spanner_sys_reader"
	}
	sort.SliceStable(out, func(i, j int) bool {
		if si, sj := system(out[i]), system(out[j]); si != sj {
			return sj
		}
		return out[i] < out[j]
	})
	return out
}

// spannerGraphsFromRows reads INFORMATION_SCHEMA.PROPERTY_GRAPHS rows
// (schema, name, metadata JSON), the default schema's graphs first, each
// graph's node and edge tables by name.
func spannerGraphsFromRows(rows [][]string) ([]spannerGraph, error) {
	out := []spannerGraph{}
	for _, r := range rows {
		var meta struct {
			NodeTables []struct {
				Name string `json:"name"`
			} `json:"nodeTables"`
			EdgeTables []struct {
				Name string `json:"name"`
			} `json:"edgeTables"`
		}
		if err := json.Unmarshal([]byte(r[2]), &meta); err != nil {
			return out, fmt.Errorf("reading property graph %s's metadata: %w", spannerQualified(false, r[0], r[1]), err)
		}
		g := spannerGraph{Name: spannerQualified(false, r[0], r[1]), Nodes: []string{}, Edges: []string{}}
		for _, n := range meta.NodeTables {
			g.Nodes = append(g.Nodes, n.Name)
		}
		for _, e := range meta.EdgeTables {
			g.Edges = append(g.Edges, e.Name)
		}
		// by name: the engine's metadata lists them in no documented order
		sort.Strings(g.Nodes)
		sort.Strings(g.Edges)
		out = append(out, g)
	}
	sort.SliceStable(out, func(i, j int) bool {
		return !strings.Contains(out[i].Name, ".") && strings.Contains(out[j].Name, ".")
	})
	return out, nil
}

// spannerYes renders a catalogue boolean, BOOL in GoogleSQL and YES/NO in
// PostgreSQL's information_schema, as the console's Yes or No.
func spannerYes(v string) string {
	switch strings.ToLower(v) {
	case "true", "yes":
		return "Yes"
	case "false", "no":
		return "No"
	}
	return orDash(v)
}

// spannerCatalogSections are a database page's Indexes, Views, Change
// streams and Sequences.
func spannerCatalogSections(cat spannerCatalog, unavailable string) []console.Section {
	sec := func(id, label, key, noun, nameCol string, cols []string, rows [][]string, note string) console.Section {
		l := console.Listing{Columns: cols, NameColumn: nameCol, Noun: noun}
		if unavailable != "" {
			l.Unavailable = unavailable
		} else if e := cat.Errors[key]; e != "" {
			l.Unavailable = "reading " + noun + ": " + e
		}
		for _, r := range rows {
			f := map[string]string{}
			for i, c := range cols {
				f[c] = orDash(r[i+1])
			}
			l.Items = append(l.Items, console.Resource{Name: r[0], Fields: f})
		}
		l.Total = len(l.Items)
		l.Note = note
		return console.Section{ID: id, Label: label, Listing: l}
	}
	var idx, views, streams, seqs [][]string
	for _, r := range cat.Indexes {
		idx = append(idx, []string{r[1], r[0], r[2], r[3]})
	}
	for _, r := range cat.Views {
		views = append(views, []string{r[0], r[1]})
	}
	for _, r := range cat.ChangeStreams {
		streams = append(streams, []string{r[0], r[1]})
	}
	for _, r := range cat.Sequences {
		seqs = append(seqs, []string{r[0], r[1]})
	}
	ddl := "Created with DDL: run CREATE %s in Spanner Studio."
	return []console.Section{
		sec("indexes", "Indexes", "indexes", "indexes", "Index name", []string{"Table", "Unique", "State"}, idx, fmt.Sprintf(ddl, "INDEX")),
		sec("views", "Views", "views", "views", "View name", []string{"Definition"}, views, fmt.Sprintf(ddl, "VIEW")),
		sec("change-streams", "Change streams", "changeStreams", "change streams", "Change stream name", []string{"Watches all tables"}, streams,
			fmt.Sprintf(ddl, "CHANGE STREAM")+" The emulator keeps a change stream's definition and serves its change records."),
		sec("sequences", "Sequences", "sequences", "sequences", "Sequence name", []string{"Data type"}, seqs, fmt.Sprintf(ddl, "SEQUENCE")),
	}
}

// spannerNotLocal is a page Google's console has that reads a service this
// instance does not run.
func spannerNotLocal(id, label, why string) console.Section {
	return console.Section{ID: id, Label: label, Unavailable: "Not available locally: " + why}
}

// --- Spanner Studio --------------------------------------------------------

type spannerStudioRequest struct {
	Instance string `json:"instance"`
	Database string `json:"database"`
	SQL      string `json:"sql"`
	// Write is set once the user confirmed a statement that changes data or
	// schema.
	Write bool `json:"write"`
	// Mode is Run's drop-down choice: "results" (Results only) runs a query
	// in NORMAL mode, with no plan; anything else runs it in PROFILE mode
	// (the results and the explanation). Explanation only is the explain
	// call.
	Mode string `json:"mode,omitempty"`
	// A saved query's id, name and region (savequery, deletequery), and
	// the Studio a Saved queries page row is of (deleteprojectquery).
	ID      string `json:"id,omitempty"`
	Name    string `json:"name,omitempty"`
	Region  string `json:"region,omitempty"`
	Product string `json:"product,omitempty"`
	// Role is the Current role (#2343): the database role run and explain
	// use, as Google's "Change database role" sets it; "" for the
	// database-level IAM permissions.
	Role string `json:"role,omitempty"`
}

type spannerStudioResult struct {
	Confirm  string            `json:"confirm,omitempty"`
	Kind     string            `json:"kind"`
	Columns  []string          `json:"columns,omitempty"`
	Rows     [][]string        `json:"rows,omitempty"`
	Message  string            `json:"message,omitempty"`
	Elapsed  string            `json:"elapsed,omitempty"`
	Plan     []spannerPlanNode `json:"plan,omitempty"`
	PlanNote string            `json:"planNote,omitempty"`
	// PlanJSON is the plan as the API returns it, for Download JSON.
	PlanJSON json.RawMessage `json:"planJson,omitempty"`
	// Stats is the query statistics, for the Explanation tab's Query
	// summary.
	Stats *spannerQueryStats `json:"stats,omitempty"`
}

// spannerQueryStats is ResultSetStats.query_stats.
type spannerQueryStats struct {
	RowsReturned string `json:"rowsReturned,omitempty"`
	ElapsedTime  string `json:"elapsedTime,omitempty"`
	CPUTime      string `json:"cpuTime,omitempty"`
	RowsScanned  string `json:"rowsScanned,omitempty"`
	PlanCreation string `json:"planCreation,omitempty"`
	// RemoteCalls is the Query summary's Remote calls: the first count of
	// remote_server_calls ("0/0").
	RemoteCalls string `json:"remoteCalls,omitempty"`
	// OptimizerVersion is optimizer_version, which the Explanation tab
	// shows as "Query optimizer version: 9" (Manage the query optimizer,
	// read 2026-12-01).
	OptimizerVersion string `json:"optimizerVersion,omitempty"`
}

// spannerPlan is a plan's nodes as the Explanation tab draws them.
func spannerPlan(plan *sppb.QueryPlan) []spannerPlanNode {
	var out []spannerPlanNode
	for _, n := range plan.GetPlanNodes() {
		node := spannerPlanNode{Index: n.GetIndex(), Name: n.GetDisplayName(), Kind: n.GetKind().String(),
			Desc: n.GetShortRepresentation().GetDescription(), Meta: map[string]string{}}
		for k, v := range n.GetMetadata().GetFields() {
			node.Meta[k] = v.GetStringValue()
		}
		for _, l := range n.GetChildLinks() {
			node.Links = append(node.Links, spannerPlanLink{Child: l.GetChildIndex(), Type: l.GetType(), Variable: l.GetVariable()})
		}
		if es := n.GetExecutionStats().GetFields(); es != nil {
			total := func(k string) string {
				v := es[k].GetStructValue().GetFields()
				if v == nil {
					return ""
				}
				return v["total"].GetStringValue()
			}
			node.Stats = &spannerNodeStats{Rows: total("rows"), CumLatency: total("latency"), CumCPU: total("cpu_time"),
				Scanned: total("scanned_rows"), RemoteCalls: total("remote_calls"), SeekCount: total("Seek Count"),
				Executions: es["execution_summary"].GetStructValue().GetFields()["num_executions"].GetStringValue()}
		}
		out = append(out, node)
	}
	ownTimes(out)
	return out
}

// ownTimes sets each operator's Latency and CPU time as the visualizer
// shows them. A plan's latency and cpu_time are cumulative, the operator's
// descendants' included (the plans Spanner returns, where a parent's never
// falls below its children's); the visualizer's Latency and CPU time are
// what the operator added, its Cumulative latency and Cumulative CPU time
// the plan's values; a distributed operator's are cumulative
// (query-operators-distributed: "latency numbers on distributed operators
// are cumulative, unlike most operators, which report how much latency
// that operator added").
func ownTimes(nodes []spannerPlanNode) {
	byIndex := map[int32]*spannerPlanNode{}
	for i := range nodes {
		byIndex[nodes[i].Index] = &nodes[i]
	}
	ms := func(v string) float64 {
		f, _ := strconv.ParseFloat(v, 64)
		return f
	}
	for i := range nodes {
		n := &nodes[i]
		if n.Stats == nil {
			continue
		}
		lat, cpu := ms(n.Stats.CumLatency), ms(n.Stats.CumCPU)
		if !strings.HasPrefix(n.Name, "Distributed ") {
			for _, l := range n.Links {
				c := byIndex[l.Child]
				if c == nil || c.Kind != "RELATIONAL" || c.Stats == nil {
					continue
				}
				lat -= ms(c.Stats.CumLatency)
				cpu -= ms(c.Stats.CumCPU)
			}
		}
		n.Stats.Latency = strconv.FormatFloat(max(lat, 0), 'f', 2, 64)
		n.Stats.CPU = strconv.FormatFloat(max(cpu, 0), 'f', 2, 64)
	}
}

func spannerPlanJSON(plan *sppb.QueryPlan) json.RawMessage {
	if plan == nil {
		return nil
	}
	b, err := protojson.Marshal(plan)
	if err != nil {
		return nil
	}
	return b
}

// spannerStats reads the query statistics, nil when there are none.
func spannerStats(m map[string]any) *spannerQueryStats {
	str := func(k string) string {
		if v, ok := m[k]; ok && v != nil {
			return fmt.Sprint(v)
		}
		return ""
	}
	st := &spannerQueryStats{RowsReturned: str("rows_returned"), ElapsedTime: str("elapsed_time"),
		CPUTime: str("cpu_time"), RowsScanned: str("rows_scanned"), PlanCreation: str("query_plan_creation_time"),
		OptimizerVersion: str("optimizer_version")}
	if rc := str("remote_server_calls"); rc != "" {
		st.RemoteCalls, _, _ = strings.Cut(rc, "/")
	}
	if *st == (spannerQueryStats{}) {
		return nil
	}
	return st
}

type spannerPlanNode struct {
	Index int32             `json:"index"`
	Name  string            `json:"name"`
	Kind  string            `json:"kind"`
	Desc  string            `json:"desc,omitempty"`
	Meta  map[string]string `json:"meta,omitempty"`
	Links []spannerPlanLink `json:"links,omitempty"`
	Stats *spannerNodeStats `json:"stats,omitempty"`
}

type spannerPlanLink struct {
	Child    int32  `json:"child"`
	Type     string `json:"type,omitempty"`
	Variable string `json:"variable,omitempty"`
}

// spannerNodeStats are an operator's execution statistics (PROFILE).
type spannerNodeStats struct {
	Rows string `json:"rows,omitempty"`
	// Latency and CPU are what the operator added (ownTimes), CumLatency
	// and CumCPU the plan's cumulative values.
	Latency     string `json:"latency,omitempty"`
	CPU         string `json:"cpu,omitempty"`
	CumLatency  string `json:"cumLatency,omitempty"`
	CumCPU      string `json:"cumCpu,omitempty"`
	Scanned     string `json:"scanned,omitempty"`
	RemoteCalls string `json:"remoteCalls,omitempty"`
	Executions  string `json:"executions,omitempty"`
	// SeekCount is a Scan's Seek count (query-operators-leaf: "The number
	// of look-ups or seeks performed by this Scan Operator"), Spanner's
	// "Seek Count" execution statistic.
	SeekCount string `json:"seekCount,omitempty"`
}

// StudioCall implements console.Studio for Spanner Studio.
func (p spannerProvider) StudioCall(ctx context.Context, project, call string, body json.RawMessage) (any, error) {
	if project == "" {
		return nil, errors.New("choose a project first")
	}
	var req spannerStudioRequest
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, fmt.Errorf("malformed request: %w", err)
	}
	// Saved queries are the project's and outlive their database: their
	// calls open none.
	if out, handled, err := p.spannerSavedCall(project, call, req, time.Now()); handled {
		return out, err
	}
	if !spannerIDRe.MatchString(req.Instance) || req.Database == "" || strings.ContainsAny(req.Database, "/ ") {
		return nil, errors.New("a Spanner Studio call names an instance and a database")
	}
	ctx, cancel := context.WithTimeout(ctx, 2*dbTimeout)
	defer cancel()
	dbName := fmt.Sprintf("projects/%s/instances/%s/databases/%s", project, req.Instance, req.Database)
	dbAdmin, err := database2AdminClient(ctx, p.endpoint)
	if err != nil {
		return nil, err
	}
	defer dbAdmin.Close()
	db, err := dbAdmin.GetDatabase(ctx, &databasepb.GetDatabaseRequest{Name: dbName})
	if err != nil {
		return nil, fmt.Errorf("cannot read the database: %w", err)
	}
	c, err := newConsoleSpannerClient(ctx, p.endpoint, dbName)
	if err != nil {
		return nil, fmt.Errorf("cannot open the database: %w", err)
	}
	defer c.Close()
	switch call {
	case "explorer":
		cat := readSpannerCatalog(ctx, c, db.GetDatabaseDialect().String())
		roles, err := spannerRoleNames(ctx, dbAdmin, dbName)
		if err != nil {
			if cat.Errors == nil {
				cat.Errors = map[string]string{}
			}
			cat.Errors["roles"] = err.Error()
		}
		cat.Roles = roles
		return cat, nil
	case "run", "explain":
		// a plan pasted after PROTO: is drawn, not run (#2029)
		if text, ok := spannerProtoText(req.SQL); ok {
			return spannerStudioProtoPlan(text)
		}
		if req.Role != "" {
			// Run and Explain as the Current role (#2343): a client whose
			// sessions carry it, refused what the role lacks.
			rc, err := newConsoleSpannerClientAs(ctx, p.endpoint, dbName, req.Role)
			if err != nil {
				return nil, fmt.Errorf("cannot open the database as the role %s: %w", req.Role, err)
			}
			defer rc.Close()
			c = rc
		}
		if call == "explain" {
			return spannerStudioExplain(ctx, c, req.SQL)
		}
		return p.spannerStudioRun(ctx, dbAdmin, c, dbName, req)
	}
	return nil, fmt.Errorf("unknown Spanner Studio call %q", call)
}

// spannerStudioRun runs the editor's text: a query in a read-only
// transaction, one DML statement in a read-write transaction, or DDL
// statements through UpdateDatabaseDdl. A change asks for confirmation
// first (Confirm), and is run when the request says Write.
func (p spannerProvider) spannerStudioRun(ctx context.Context, dbAdmin *database.DatabaseAdminClient, c *spanner.Client,
	dbName string, req spannerStudioRequest) (*spannerStudioResult, error) {
	sql := strings.TrimSpace(req.SQL)
	if sql == "" {
		return nil, errors.New("the editor is empty: write a statement to run")
	}
	st, err := classifySpannerStatement(sql)
	if err != nil || len(st.Kinds) == 0 {
		st = spannerStatement{Kinds: []spannerStatementKind{spannerQuery}, Keywords: []string{""}}
	}
	ddl, dml := 0, 0
	for _, k := range st.Kinds {
		switch k {
		case spannerDDL:
			ddl++
		case spannerDML:
			dml++
		}
	}
	short := lastSegment(dbName)
	start := time.Now()
	switch {
	case ddl > 0:
		if ddl != len(st.Kinds) {
			return nil, errors.New("DDL runs alone: run the schema statements and the other statements separately")
		}
		statements, err := splitSpannerDDL(sql)
		if err != nil {
			return nil, err
		}
		if !req.Write {
			return &spannerStudioResult{Kind: "ddl", Confirm: fmt.Sprintf(
				"Update the schema of database %s? %d statement(s) run in order with UpdateDatabaseDdl.", short, len(statements))}, nil
		}
		op, err := dbAdmin.UpdateDatabaseDdl(ctx, &databasepb.UpdateDatabaseDdlRequest{Database: dbName, Statements: statements})
		if err != nil {
			return nil, err
		}
		if err := op.Wait(ctx); err != nil {
			return nil, err
		}
		return &spannerStudioResult{Kind: "ddl", Message: fmt.Sprintf("Schema updated: %d statement(s) ran.", len(statements)),
			Elapsed: time.Since(start).Round(time.Millisecond).String()}, nil
	case dml > 0:
		one, err := writableSpanner(sql)
		if err != nil {
			return nil, err
		}
		if !req.Write {
			return &spannerStudioResult{Kind: "dml", Confirm: fmt.Sprintf(
				"Run this %s on database %s? It is committed in a read-write transaction.", st.Keywords[0], short)}, nil
		}
		var rows int64
		if _, err := c.ReadWriteTransaction(ctx, func(ctx context.Context, txn *spanner.ReadWriteTransaction) error {
			n, err := txn.Update(ctx, spanner.Statement{SQL: one})
			rows = n
			return err
		}); err != nil {
			return nil, err
		}
		return &spannerStudioResult{Kind: "dml", Message: fmt.Sprintf("%d row(s) affected.", rows),
			Elapsed: time.Since(start).Round(time.Millisecond).String()}, nil
	}
	if len(st.Kinds) > 1 {
		return nil, errors.New("Run runs one query at a time: select one statement, or remove everything after the first semicolon")
	}
	// PROFILE mode, as Google's Spanner Studio runs a query: the results,
	// the plan with its operators' statistics, and the query's. A query
	// whose plan the front does not build runs in WITH_STATS mode. The rows
	// past the first 1,000 are read and dropped, since the statistics come
	// at the end of the stream.
	text := strings.TrimRight(sql, "; \t\r\n")
	if req.Mode == "results" {
		res, err := spannerStudioQuery(ctx, c, text, sppb.ExecuteSqlRequest_NORMAL)
		if err != nil {
			return nil, err
		}
		res.Elapsed = time.Since(start).Round(time.Millisecond).String()
		return res, nil
	}
	res, err := spannerStudioQuery(ctx, c, text, sppb.ExecuteSqlRequest_PROFILE)
	if spanner.ErrCode(err) == codes.Unimplemented {
		note := spanner.ErrDesc(err)
		if res, err = spannerStudioQuery(ctx, c, text, sppb.ExecuteSqlRequest_WITH_STATS); err == nil {
			res.PlanNote = note
		}
	}
	if err != nil {
		return nil, err
	}
	res.Elapsed = time.Since(start).Round(time.Millisecond).String()
	return res, nil
}

// spannerStudioQuery runs a query in mode, keeping its first 1,000 rows.
func spannerStudioQuery(ctx context.Context, c *spanner.Client, sql string, mode sppb.ExecuteSqlRequest_QueryMode) (*spannerStudioResult, error) {
	it := c.Single().QueryWithOptions(ctx, spanner.Statement{SQL: sql}, spanner.QueryOptions{Mode: &mode})
	defer it.Stop()
	res := &spannerStudioResult{Kind: "query", Rows: [][]string{}}
	more := false
	for {
		row, err := it.Next()
		if errors.Is(err, iterator.Done) {
			break
		}
		if err != nil {
			return nil, err
		}
		if len(res.Rows) == 1000 {
			more = true
			continue
		}
		if res.Columns == nil {
			res.Columns = row.ColumnNames()
		}
		cells := make([]string, row.Size())
		for i := range cells {
			var v spanner.GenericColumnValue
			if err := row.Column(i, &v); err != nil {
				return nil, err
			}
			cells[i] = renderSpannerValue(v)
		}
		res.Rows = append(res.Rows, cells)
	}
	if res.Columns == nil && it.Metadata != nil {
		for _, f := range it.Metadata.GetRowType().GetFields() {
			res.Columns = append(res.Columns, f.GetName())
		}
	}
	if more {
		res.Message = "Showing the first 1,000 rows."
	}
	res.Stats = spannerStats(it.QueryStats)
	res.Plan, res.PlanJSON = spannerPlan(it.QueryPlan), spannerPlanJSON(it.QueryPlan)
	return res, nil
}

// spannerStudioExplain is Explain: AnalyzeQuery's plan (PLAN mode), or why
// there is none.
func spannerStudioExplain(ctx context.Context, c *spanner.Client, sql string) (*spannerStudioResult, error) {
	sql = strings.TrimRight(strings.TrimSpace(sql), "; \t\r\n")
	if sql == "" {
		return nil, errors.New("the editor is empty: write a query to explain")
	}
	if err := readOnlySpanner(sql); err != nil {
		return nil, fmt.Errorf("Explain shows a query's plan: %w", err)
	}
	plan, err := c.Single().AnalyzeQuery(ctx, spanner.Statement{SQL: sql})
	res := &spannerStudioResult{Kind: "explain"}
	if spanner.ErrCode(err) == codes.Unimplemented {
		res.PlanNote = spanner.ErrDesc(err)
		return res, nil
	}
	if err != nil {
		return nil, err
	}
	res.Plan, res.PlanJSON = spannerPlan(plan), spannerPlanJSON(plan)
	return res, nil
}

var spannerIDRe = regexp.MustCompile(`^[a-z][a-z0-9\-]{1,62}[a-z0-9]$`)

// --- Create database (the instance's Overview) ------------------------------

const spannerCreateDatabaseAction = "createdatabase"

// spannerDDLTemplates are the Create database page's schema templates:
// Google's page offers DDL templates to start the schema from.
var spannerDDLTemplates = []string{
	"CREATE TABLE Singers (\n  SingerId INT64 NOT NULL,\n  FirstName STRING(1024),\n  LastName STRING(1024),\n) PRIMARY KEY (SingerId);",
	"CREATE TABLE Albums (\n  SingerId INT64 NOT NULL,\n  AlbumId INT64 NOT NULL,\n  AlbumTitle STRING(MAX),\n) PRIMARY KEY (SingerId, AlbumId),\n  INTERLEAVE IN PARENT Singers ON DELETE CASCADE;",
	"CREATE INDEX AlbumsByAlbumTitle ON Albums(AlbumTitle);",
}

// spannerCreateDatabaseForm is Create database, on an instance's page.
func spannerCreateDatabaseForm() console.Action {
	return console.Action{ID: spannerCreateDatabaseAction, Label: "Create database", Fields: []console.Field{
		{Name: "database", Label: "Database name", Type: "text", Required: true, Pattern: `^[a-z][a-z0-9_\-]{0,28}[a-z0-9]$`,
			Section: "Name your database",
			Help:    "2 to 30 characters: lowercase letters, digits, underscores and hyphens, starting with a letter. It cannot be changed later."},
		{Name: "dialect", Label: "Select a database dialect", Type: "radio", Section: "Select a database dialect",
			Options: []string{"Google Standard SQL", "PostgreSQL"}, Default: "Google Standard SQL",
			Help: "The dialect cannot be changed once the database is created."},
		{Name: "ddl", Label: "Define your schema (optional)", Type: "textarea", Section: "Define your schema (optional)",
			Options: spannerDDLTemplates,
			Help:    "DDL statements separated by semicolons; leave it empty for an empty database. Show DDL templates inserts a starting point (GoogleSQL)."},
		{Name: "encryption", Label: "Encryption", Type: "radio", Section: "Show encryption options",
			Options: []string{"Google-managed encryption key", "Cloud KMS key"}, Default: "Google-managed encryption key"},
		spannerKMSKeyField(),
	}}
}

// spannerKMSKeyField is a form's Cloud KMS key (#1950), shown when the
// encryption choice is Cloud KMS key.
func spannerKMSKeyField() console.Field {
	return console.Field{Name: "kmsKey", Label: "Cloud KMS key", Type: "text", Required: true, ShowWhen: "encryption=Cloud KMS key",
		Pattern: `^projects/[^\/]+/locations/[^\/]+/keyRings/[^\/]+/cryptoKeys/[^\/]+$`,
		Help:    "projects/PROJECT/locations/LOCATION/keyRings/KEY_RING/cryptoKeys/KEY, in the instance configuration's region; the Spanner service agent needs roles/cloudkms.cryptoKeyEncrypterDecrypter on it."}
}

// spannerKMSKey is a form's Cloud KMS key when its encryption choice is
// Cloud KMS key, else "".
func spannerKMSKey(v map[string]string) (string, error) {
	if strings.TrimSpace(v["encryption"]) != "Cloud KMS key" {
		return "", nil
	}
	k := strings.TrimSpace(v["kmsKey"])
	if k == "" {
		return "", errors.New("a Cloud KMS key is required")
	}
	return k, nil
}

// spannerCreateDatabase is CreateDatabase in instanceID, waited on.
func (p spannerProvider) spannerCreateDatabase(ctx context.Context, project, instanceID string, v map[string]string) error {
	dbID := strings.TrimSpace(v["database"])
	if dbID == "" {
		return errors.New("a database name is required")
	}
	dbAdmin, err := database2AdminClient(ctx, p.endpoint)
	if err != nil {
		return err
	}
	defer dbAdmin.Close()
	req := &databasepb.CreateDatabaseRequest{
		Parent:          fmt.Sprintf("projects/%s/instances/%s", project, instanceID),
		CreateStatement: fmt.Sprintf("CREATE DATABASE `%s`", dbID),
	}
	pg := strings.EqualFold(strings.TrimSpace(v["dialect"]), "PostgreSQL")
	if pg {
		// A PostgreSQL database is created with its name double-quoted and
		// its schema applied after: CreateDatabase takes no extra
		// statements in that dialect.
		req.CreateStatement = fmt.Sprintf("CREATE DATABASE %q", dbID)
		req.DatabaseDialect = databasepb.DatabaseDialect_POSTGRESQL
	}
	key, err := spannerKMSKey(v)
	if err != nil {
		return err
	}
	if key != "" {
		req.EncryptionConfig = &databasepb.EncryptionConfig{KmsKeyName: key}
	}
	var statements []string
	if ddl := strings.TrimSpace(v["ddl"]); ddl != "" {
		if statements, err = splitSpannerDDL(ddl); err != nil {
			return err
		}
	}
	if !pg {
		req.ExtraStatements = statements
	}
	op, err := dbAdmin.CreateDatabase(ctx, req)
	if err != nil {
		return fmt.Errorf("creating the database: %w", err)
	}
	if _, err := op.Wait(ctx); err != nil {
		return fmt.Errorf("waiting for the database: %w", err)
	}
	if pg && len(statements) > 0 {
		uop, err := dbAdmin.UpdateDatabaseDdl(ctx, &databasepb.UpdateDatabaseDdlRequest{Database: req.Parent + "/databases/" + dbID, Statements: statements})
		if err == nil {
			err = uop.Wait(ctx)
		}
		if err != nil {
			return fmt.Errorf("the database was created, and its schema refused: %w", err)
		}
	}
	return nil
}

// --- a table's Data tab ------------------------------------------------------

// spannerColumn is one column of a table, as the Data tab edits it.
type spannerColumn struct {
	Name, Type string
	Nullable   bool
	Key        int64
	Generated  bool
}

func spannerTableColumns(ctx context.Context, c *spanner.Client, table string) ([]spannerColumn, error) {
	schema, name := spannerSplitName(false, table)
	it := c.Single().Query(ctx, spanner.Statement{
		SQL: `SELECT c.COLUMN_NAME, c.SPANNER_TYPE, c.IS_NULLABLE, IFNULL(k.ORDINAL_POSITION, 0), IFNULL(c.IS_GENERATED, 'NEVER')
		      FROM INFORMATION_SCHEMA.COLUMNS c
		      LEFT JOIN INFORMATION_SCHEMA.INDEX_COLUMNS k
		        ON k.TABLE_SCHEMA = c.TABLE_SCHEMA AND k.TABLE_NAME = c.TABLE_NAME AND k.COLUMN_NAME = c.COLUMN_NAME
		           AND k.INDEX_NAME = 'PRIMARY_KEY'
		      WHERE c.TABLE_SCHEMA = @schema AND c.TABLE_NAME = @table ORDER BY c.ORDINAL_POSITION`,
		Params: map[string]any{"schema": schema, "table": name}})
	defer it.Stop()
	var out []spannerColumn
	for {
		row, err := it.Next()
		if errors.Is(err, iterator.Done) {
			return out, nil
		}
		if err != nil {
			return nil, err
		}
		var col spannerColumn
		var nullable, generated string
		if err := row.Columns(&col.Name, &col.Type, &nullable, &col.Key, &generated); err != nil {
			return nil, err
		}
		col.Nullable, col.Generated = nullable == "YES", generated != "NEVER"
		out = append(out, col)
	}
}

// spannerCastExpr is the SQL that turns the string parameter name into a
// value of the column's type: Google's console takes each value as text.
func spannerCastExpr(t, name string) string {
	base := strings.ToUpper(t)
	if i := strings.IndexByte(base, '('); i >= 0 {
		base = base[:i]
	}
	switch base {
	case "STRING":
		return "@" + name
	case "JSON":
		return "PARSE_JSON(@" + name + ")"
	case "BYTES":
		return "FROM_BASE64(@" + name + ")"
	}
	return fmt.Sprintf("CAST(@%s AS %s)", name, base)
}

// spannerRowFields are Insert row's and Edit row's fields: one per column the
// form can write, prefilled with row when it is given. A key column cannot
// change on Edit row (Spanner has no key update: it is a delete and an
// insert).
//
// A PROTO column is its message's JSON, in a textarea, and an ENUM is
// chosen from its value names (consolespannerproto.go).
func spannerRowFields(ps spannerProtos, cols []spannerColumn, row map[string]string) []console.Field {
	var out []console.Field
	for _, col := range cols {
		if col.Generated || !ps.editable(col.Type) {
			continue
		}
		f := console.Field{Name: "col_" + col.Name, Label: col.Name, Type: "text", Required: !col.Nullable && col.Key == 0 || col.Key > 0,
			Help: col.Type}
		switch t := ps.columnType(col.Type); t.GetCode() {
		case sppb.TypeCode_ARRAY:
			f.Help += ": a JSON array, such as [1, 2] or [\"a\", null]"
			switch t.GetArrayElementType().GetCode() {
			case sppb.TypeCode_PROTO:
				f.Type = "textarea"
				f.Help = fmt.Sprintf("ARRAY<%s>: a JSON array of the messages' JSON, such as [{\"field\": 1}, null]", t.GetArrayElementType().GetProtoTypeFqn())
			case sppb.TypeCode_ENUM:
				f.Help = fmt.Sprintf("ARRAY<%s>: a JSON array of value names, such as [\"%s\"]; the values are %s",
					t.GetArrayElementType().GetProtoTypeFqn(), enumNames(ps.enum(t.GetArrayElementType().GetProtoTypeFqn()))[0],
					strings.Join(enumNames(ps.enum(t.GetArrayElementType().GetProtoTypeFqn())), ", "))
			}
		case sppb.TypeCode_PROTO:
			f.Type = "textarea"
			f.Help = t.GetProtoTypeFqn() + ": the message as JSON, such as {\"field\": \"value\"}"
		case sppb.TypeCode_ENUM:
			f.Type = "select"
			f.Help = t.GetProtoTypeFqn()
			f.Options = enumNames(ps.enum(t.GetProtoTypeFqn()))
			if col.Nullable {
				f.Options = append([]string{""}, f.Options...)
				f.OptionLabels = map[string]string{"": "NULL"}
			}
		}
		if col.Nullable {
			f.Help += ", nullable: left empty, the value is NULL"
		}
		if row != nil {
			if v := row[col.Name]; v != "—" {
				f.Default = v
			}
			f.Immutable = col.Key > 0
		}
		out = append(out, f)
	}
	return out
}

// spannerDataSection is a table's Data tab: up to 200 rows, each with Edit
// row and Delete row, as Google's table Data page has them.
func spannerDataSection(ctx context.Context, c *spanner.Client, d spannerDialect, ps spannerProtos, instanceID, dbID, table string, cols []spannerColumn) console.Section {
	sec := console.Section{ID: "data", Label: "Data"}
	l := console.Listing{Noun: "rows"}
	var keys []string
	for _, col := range cols {
		if col.Key > 0 {
			keys = append(keys, col.Name)
		}
	}
	sort.SliceStable(keys, func(i, j int) bool {
		return spannerKeyPos(cols, keys[i]) < spannerKeyPos(cols, keys[j])
	})
	var names []string
	for _, col := range cols {
		names = append(names, d.quote(col.Name))
	}
	if len(names) == 0 {
		sec.Listing = l
		return sec
	}
	order := ""
	if len(keys) > 0 {
		quoted := make([]string, len(keys))
		for i, k := range keys {
			quoted[i] = d.quote(k)
		}
		order = " ORDER BY " + strings.Join(quoted, ", ")
	}
	it := c.Single().Query(ctx, spanner.Statement{SQL: "SELECT " + strings.Join(names, ", ") + " FROM " + d.quoteName(table) + order + " LIMIT 200"})
	defer it.Stop()
	if len(keys) > 0 {
		l.NameColumn = keys[0]
	}
	for _, col := range cols {
		if len(keys) == 0 || col.Name != keys[0] {
			l.Columns = append(l.Columns, col.Name)
		}
	}
	for {
		row, err := it.Next()
		if errors.Is(err, iterator.Done) {
			break
		}
		if err != nil {
			l.Unavailable = "reading rows: " + err.Error()
			break
		}
		values := map[string]string{}
		for i, col := range cols {
			var v spanner.GenericColumnValue
			if err := row.Column(i, &v); err != nil {
				l.Unavailable = "decoding rows: " + err.Error()
				break
			}
			values[col.Name] = ps.render(v)
		}
		keyVals := make([]string, len(keys))
		for i, k := range keys {
			keyVals[i] = values[k]
		}
		keyJSON, _ := json.Marshal(keyVals)
		name := string(keyJSON)
		if len(keys) > 0 {
			name = values[keys[0]]
		}
		fields := map[string]string{}
		for k, v := range values {
			fields[k] = summarise(v)
		}
		res := console.Resource{Name: name, Fields: fields}
		if len(keys) > 0 {
			hidden := console.Field{Name: "key", Type: "hidden", Default: string(keyJSON)}
			res.ActsOn = []string{instanceID, dbID, table, "rows"}
			res.Actions = []console.Action{
				{ID: "editrow", Label: "Edit row", Fields: append([]console.Field{hidden}, spannerRowFields(ps, cols, values)...)},
				{ID: "deleterow", Label: "Delete row", Destructive: true, Fields: []console.Field{hidden}},
			}
		}
		l.Items = append(l.Items, res)
	}
	l.Total = len(l.Items)
	if len(l.Items) == detailLimit {
		l.Note = truncatedNote(len(l.Items), "rows")
	}
	sec.Listing = l
	if len(keys) == 0 {
		sec.Note = "This table has no primary key columns the console can address, so its rows are read-only here."
	}
	return sec
}

func spannerKeyPos(cols []spannerColumn, name string) int64 {
	for _, c := range cols {
		if c.Name == name {
			return c.Key
		}
	}
	return 0
}

// spannerRowAct is Insert row, Edit row and Delete row, as DML with every
// value a parameter cast to its column's type.
func (p spannerProvider) spannerRowAct(ctx context.Context, project string, path []string, action string, v map[string]string) error {
	dbName := fmt.Sprintf("projects/%s/instances/%s/databases/%s", project, path[0], path[1])
	c, err := newConsoleSpannerClient(ctx, p.endpoint, dbName)
	if err != nil {
		return fmt.Errorf("cannot open the database: %w", err)
	}
	defer c.Close()
	table := path[2]
	d := spannerDialectOfClient(ctx, c)
	cols, err := spannerTableColumnsIn(ctx, c, d, table)
	if err != nil {
		return err
	}
	if len(cols) == 0 {
		return fmt.Errorf("table %s not found", table)
	}
	ps := p.spannerProtosFor(ctx, dbName, cols)
	b := &spannerBinder{d: d, params: map[string]any{}}
	params := b.params
	// A typed parameter for an ARRAY and every PostgreSQL column; a string
	// cast to the column's type otherwise (spannerCastExpr).
	arg := func(col spannerColumn, pn, raw string) (string, error) {
		if !ps.typed(d, col.Type) {
			params[pn] = raw
			return spannerCastExpr(col.Type, pn), nil
		}
		v, err := ps.typedParam(col.Type, raw)
		if err != nil {
			return "", fmt.Errorf("%s: %w", col.Name, err)
		}
		return b.bind(pn, v), nil
	}
	var keys []spannerColumn
	for _, col := range cols {
		if col.Key > 0 {
			keys = append(keys, col)
		}
	}
	sort.SliceStable(keys, func(i, j int) bool { return keys[i].Key < keys[j].Key })
	where := func() (string, error) {
		var vals []string
		if err := json.Unmarshal([]byte(v["key"]), &vals); err != nil || len(vals) != len(keys) {
			return "", errors.New("the row's key is missing: reload the table")
		}
		var conds []string
		for i, k := range keys {
			e, err := arg(k, fmt.Sprintf("k%d", i), vals[i])
			if err != nil {
				return "", err
			}
			conds = append(conds, fmt.Sprintf("%s = %s", d.quote(k.Name), e))
		}
		return strings.Join(conds, " AND "), nil
	}
	value := func(col spannerColumn, pn string) (string, bool, error) {
		raw, ok := v["col_"+col.Name]
		if !ok {
			return "", false, nil
		}
		if raw == "" && col.Nullable {
			return "NULL", true, nil
		}
		e, err := arg(col, pn, raw)
		return e, err == nil, err
	}
	var sql string
	switch action {
	case "insertrow":
		var names, exprs []string
		for i, col := range cols {
			if col.Generated || !ps.editable(col.Type) {
				continue
			}
			e, ok, err := value(col, fmt.Sprintf("v%d", i))
			if err != nil {
				return err
			}
			if ok {
				names, exprs = append(names, d.quote(col.Name)), append(exprs, e)
			}
		}
		if len(names) == 0 {
			return errors.New("no values to insert")
		}
		sql = fmt.Sprintf("INSERT INTO %s (%s) VALUES (%s)", d.quoteName(table), strings.Join(names, ", "), strings.Join(exprs, ", "))
	case "editrow":
		cond, err := where()
		if err != nil {
			return err
		}
		var sets []string
		for i, col := range cols {
			if col.Key > 0 || col.Generated || !ps.editable(col.Type) {
				continue
			}
			e, ok, err := value(col, fmt.Sprintf("v%d", i))
			if err != nil {
				return err
			}
			if ok {
				sets = append(sets, fmt.Sprintf("%s = %s", d.quote(col.Name), e))
			}
		}
		if len(sets) == 0 {
			return errors.New("nothing to change: a key column cannot change")
		}
		sql = fmt.Sprintf("UPDATE %s SET %s WHERE %s", d.quoteName(table), strings.Join(sets, ", "), cond)
	case "deleterow":
		cond, err := where()
		if err != nil {
			return err
		}
		sql = fmt.Sprintf("DELETE FROM %s WHERE %s", d.quoteName(table), cond)
	default:
		return fmt.Errorf("unknown action %q", action)
	}
	var n int64
	_, err = c.ReadWriteTransaction(ctx, func(ctx context.Context, txn *spanner.ReadWriteTransaction) error {
		var err error
		n, err = txn.Update(ctx, spanner.Statement{SQL: sql, Params: params})
		return err
	})
	if err != nil {
		return err
	}
	if n == 0 && action != "insertrow" {
		return errors.New("no row has that key any more: reload the table")
	}
	return nil
}

// spannerDialectOf is a database's dialect, or GoogleSQL when it cannot be
// read.
func spannerDialectOf(db *databasepb.Database) string {
	if db.GetDatabaseDialect() == databasepb.DatabaseDialect_POSTGRESQL {
		return "PostgreSQL"
	}
	return "Google Standard SQL"
}

// spannerCapacity is an instance's compute capacity as Google's list shows
// it: nodes from 1000 processing units, processing units below.
func spannerCapacity(nodes, pu int32) string {
	if pu == 0 {
		pu = nodes * 1000
	}
	if pu >= 1000 && pu%1000 == 0 {
		n := pu / 1000
		unit := "nodes"
		if n == 1 {
			unit = "node"
		}
		return fmt.Sprintf("%d %s (%s processing units)", n, unit, strconv.FormatInt(int64(pu), 10))
	}
	return fmt.Sprintf("%d processing units", pu)
}

// spannerLabels renders labels key:value, sorted.
func spannerLabels(m map[string]string) string {
	var out []string
	for k, v := range m {
		out = append(out, k+": "+v)
	}
	sort.Strings(out)
	return strings.Join(out, ", ")
}

// spannerRestoreAction is a backup row's Restore on a database's
// Backup/Restore tab: a new database from the backup, as the backup's page
// has it.
func spannerRestoreAction() console.Action {
	return console.Action{ID: "restorebackup", Label: "Restore", Fields: []console.Field{
		{Name: "database", Label: "Database name", Type: "text", Required: true, Pattern: spannerIDPattern,
			Help: "A database that does not exist yet in this instance: it is created with the backup's schema and rows."},
	}}
}

// spannerCreateDatabaseBackupAction is Create backup on a database's
// Backup/Restore tab: the source database is the page's.
func spannerCreateDatabaseBackupAction() console.Action {
	return console.Action{ID: "createdbbackup", Label: "Create backup", Fields: []console.Field{
		{Name: "backup", Label: "Backup name", Type: "text", Required: true, Pattern: spannerIDPattern,
			Help: "Lowercase letters, digits, underscores and hyphens, starting with a letter; 2 to 30 characters."},
		spannerExpiryField("7"),
	}}
}

var _ console.Studio = spannerProvider{}
