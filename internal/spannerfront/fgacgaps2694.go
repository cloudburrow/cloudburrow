package spannerfront

// Fine-grained access control's remaining gaps after #2343 (#2694), as
// Google documents them (re-read 2026-12-13):
//
//   - GRANT and REVOKE (GoogleSQL data definition language, GRANT, Notes):
//     ON ALL TABLES (VIEWS, CHANGE STREAMS, SEQUENCES) IN SCHEMA "performs a
//     one-time bulk grant for a role to all those database objects that use
//     the schema", "not to future objects that use the schema"; and each
//     object a GRANT or REVOKE names is "the name of an existing" table,
//     view, change stream, sequence, read function, schema or role
//     (Parameters), in "the case that was specified when the object was
//     created".
//   - GetDatabaseDdl prints the privileges as they stand, in both dialects
//     (pgroles2343.go's printer, GoogleSQL's form: TO ROLE, GRANT ROLE).
//   - INFORMATION_SCHEMA (information-schema, "Row filtering in
//     information_schema views"): a principal with database-level IAM
//     permissions, or a role that is spanner_info_reader or one of its
//     members, sees every row; another role sees only the rows of TABLES,
//     COLUMNS, KEY_COLUMN_USAGE, COLUMN_OPTIONS, INDEXES, INDEX_COLUMNS,
//     VIEWS, the CHANGE_STREAM* views, ROUTINES, ROUTINE_OPTIONS, PARAMETERS,
//     PROPERTY_GRAPHS, SEQUENCES and SEQUENCE_OPTIONS that its privileges
//     reach (filterInfoSchema). ROLE_COLUMN_GRANTS "includes the SELECT,
//     INSERT, and UPDATE privileges that the column inherits from the table
//     or view" (fgacinfo.go).
//   - A graph query (Spanner Graph, "Create a graph from a SQL view",
//     "Enforce fine-grained graph data access control"): a role reads a
//     graph through its element tables, so a role granted SELECT on a
//     definer's rights view an element table is defined on "can see only
//     the rows filtered by the view". The front checks a graph query as the
//     SQL query that reads the same rows (plangraph.go): SELECT on each
//     element table column it reads (authorizeGraph).

import (
	"context"
	"regexp"
	"sort"
	"strings"

	"cloud.google.com/go/spanner/apiv1/spannerpb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

// --- The schema's objects -------------------------------------------------------

// roleCatalog is what GRANT and REVOKE are checked against: the database's
// objects by schema-qualified name (the default schema's unqualified), in
// the case they were created in. A nil map is a kind the engine could not
// list, which is not checked.
type roleCatalog struct {
	pg                                      bool
	tables, views, changeStreams, sequences map[string]bool
	schemas, models                         map[string]bool
	columns                                 map[string][]string // by table or view
}

// newRoleCatalog is an empty database's catalog: every kind known, none
// there (a database being created).
func newRoleCatalog(pg bool) *roleCatalog {
	return &roleCatalog{pg: pg, tables: map[string]bool{}, views: map[string]bool{}, changeStreams: map[string]bool{},
		sequences: map[string]bool{}, schemas: map[string]bool{}, models: map[string]bool{}, columns: map[string][]string{}}
}

// catalogName is schema.name, or name in the default schema.
func catalogName(schema, name string, pg bool) string {
	if schema == "" || (pg && schema == "public") {
		return name
	}
	return schema + "." + name
}

// userSchema is whether a schema is one of the user's (not Spanner's own).
func userSchema(schema string) bool { return !isSystemSchema(schema) }

// loadRoleCatalog reads database's objects from INFORMATION_SCHEMA, on a
// session of its own (no role).
func (s *Instances) loadRoleCatalog(ctx context.Context, database string, pg bool) *roleCatalog {
	sess, err := s.data.CreateSession(ctx, &spannerpb.CreateSessionRequest{Database: database})
	if err != nil {
		return nil
	}
	defer func() {
		_, _ = s.data.DeleteSession(context.WithoutCancel(ctx), &spannerpb.DeleteSessionRequest{Name: sess.GetName()})
	}()
	return s.roleCatalogOn(ctx, sess.GetName(), pg)
}

// roleCatalogOn is loadRoleCatalog on an open session.
func (s *Instances) roleCatalogOn(ctx context.Context, session string, pg bool) *roleCatalog {
	c := &roleCatalog{pg: pg}
	q := func(gsql, pgsql string) [][]string {
		sql := gsql
		if pg {
			sql = pgsql
		}
		rows, err := s.infoRows(ctx, session, sql)
		if err != nil {
			return nil
		}
		if rows == nil {
			rows = [][]string{}
		}
		return rows
	}
	if rows := q("SELECT TABLE_SCHEMA, TABLE_NAME, TABLE_TYPE FROM INFORMATION_SCHEMA.TABLES",
		"SELECT table_schema, table_name, table_type FROM information_schema.tables"); rows != nil {
		c.tables, c.views = map[string]bool{}, map[string]bool{}
		for _, r := range rows {
			if !userSchema(r[0]) {
				continue
			}
			if strings.EqualFold(r[2], "VIEW") {
				c.views[catalogName(r[0], r[1], pg)] = true
			} else {
				c.tables[catalogName(r[0], r[1], pg)] = true
			}
		}
	}
	if rows := q("SELECT TABLE_SCHEMA, TABLE_NAME, COLUMN_NAME FROM INFORMATION_SCHEMA.COLUMNS ORDER BY ORDINAL_POSITION",
		"SELECT table_schema, table_name, column_name FROM information_schema.columns ORDER BY ordinal_position"); rows != nil {
		c.columns = map[string][]string{}
		for _, r := range rows {
			if userSchema(r[0]) {
				n := catalogName(r[0], r[1], pg)
				c.columns[n] = append(c.columns[n], r[2])
			}
		}
	}
	if rows := q("SELECT CHANGE_STREAM_SCHEMA, CHANGE_STREAM_NAME FROM INFORMATION_SCHEMA.CHANGE_STREAMS",
		"SELECT change_stream_schema, change_stream_name FROM information_schema.change_streams"); rows != nil {
		c.changeStreams = map[string]bool{}
		for _, r := range rows {
			c.changeStreams[catalogName(r[0], r[1], pg)] = true
		}
	}
	if rows := q("SELECT SCHEMA, NAME FROM INFORMATION_SCHEMA.SEQUENCES",
		"SELECT sequence_schema, sequence_name FROM information_schema.sequences"); rows != nil {
		c.sequences = map[string]bool{}
		for _, r := range rows {
			c.sequences[catalogName(r[0], r[1], pg)] = true
		}
	}
	if rows := q("SELECT SCHEMA_NAME FROM INFORMATION_SCHEMA.SCHEMATA",
		"SELECT schema_name FROM information_schema.schemata"); rows != nil {
		c.schemas = map[string]bool{}
		for _, r := range rows {
			if userSchema(r[0]) && r[0] != "" && !(pg && r[0] == "public") {
				c.schemas[r[0]] = true
			}
		}
	}
	if !pg {
		if rows := q("SELECT MODEL_SCHEMA, MODEL_NAME FROM INFORMATION_SCHEMA.MODELS", ""); rows != nil {
			c.models = map[string]bool{}
			for _, r := range rows {
				c.models[catalogName(r[0], r[1], pg)] = true
			}
		}
	}
	return c
}

// ddlObject is a CREATE or DROP of an object a GRANT can name.
var ddlObject = regexp.MustCompile("(?is)^\\s*(CREATE|DROP)\\s+(?:OR\\s+REPLACE\\s+)?(TABLE|VIEW|CHANGE\\s+STREAM|SEQUENCE|SCHEMA|MODEL)\\s+(?:IF\\s+(?:NOT\\s+)?EXISTS\\s+)?((?:[`\"]?\\w+[`\"]?\\.)?[`\"]?\\w+[`\"]?)")

// objName is a possibly schema-qualified name as the database keeps it.
func objName(n string, pg bool) string {
	if a, b, ok := strings.Cut(n, "."); ok {
		return catalogName(roleIdent(a, pg), roleIdent(b, pg), pg)
	}
	return roleIdent(n, pg)
}

// apply follows a CREATE or DROP statement in the catalog.
func (c *roleCatalog) apply(st string) {
	m := ddlObject.FindStringSubmatch(st)
	if m == nil {
		return
	}
	name := objName(m[3], c.pg)
	set := func(mp map[string]bool) {
		if mp != nil {
			mp[name] = strings.EqualFold(m[1], "CREATE")
			if !mp[name] {
				delete(mp, name)
			}
		}
	}
	switch strings.ToUpper(spaces.ReplaceAllString(m[2], " ")) {
	case "TABLE":
		set(c.tables)
		if c.columns != nil && strings.EqualFold(m[1], "CREATE") {
			c.columns[name] = createdColumns(st, c.pg)
		}
	case "VIEW":
		set(c.views)
	case "CHANGE STREAM":
		set(c.changeStreams)
	case "SEQUENCE":
		set(c.sequences)
	case "SCHEMA":
		set(c.schemas)
	case "MODEL":
		set(c.models)
	}
}

// createdColumns are the columns a CREATE TABLE statement defines.
func createdColumns(st string, pg bool) []string {
	open := strings.Index(st, "(")
	if open < 0 {
		return nil
	}
	depth, end := 0, -1
	for i := open; i < len(st) && end < 0; i++ {
		switch st[i] {
		case '(':
			depth++
		case ')':
			depth--
			if depth == 0 {
				end = i
			}
		}
	}
	if end < 0 {
		return nil
	}
	var cols []string
	for _, def := range splitCommas(st[open+1 : end]) {
		f := strings.Fields(def)
		if len(f) < 2 {
			continue
		}
		switch strings.ToUpper(f[0]) {
		case "CONSTRAINT", "PRIMARY", "FOREIGN", "CHECK", "UNIQUE", "SYNONYM":
			continue
		}
		cols = append(cols, roleIdent(f[0], pg))
	}
	return cols
}

// inSchema are the catalog's names of mp in schema ("" the default).
func inSchema(mp map[string]bool, schema string) []string {
	var out []string
	for n := range mp {
		sc, _ := splitSchema(n, false)
		if sc == schema {
			out = append(out, n)
		}
	}
	sort.Strings(out)
	return out
}

// --- GRANT and REVOKE against the schema; ALL ... IN SCHEMA -----------------------

// schemaGrantKind is ALL <kind> IN SCHEMA: what kind of object it names
// one at a time, and which of the catalog's objects it covers.
func (c *roleCatalog) schemaGrantObjects(all, schema string) (kind string, objs []string) {
	switch {
	case strings.Contains(all, "VIEWS"):
		return "VIEW", inSchema(c.views, schema)
	case strings.Contains(all, "TABLES"):
		objs = inSchema(c.tables, schema)
		if c.pg {
			// UNVERIFIED (re-read 2026-12-13): PostgreSQL's ALL TABLES covers views
			// too (PostgreSQL's GRANT); Spanner's PostgreSQL page does not
			// say otherwise.
			objs = append(objs, inSchema(c.views, schema)...)
		}
		return "TABLE", objs
	case strings.Contains(all, "SEQUENCES"):
		return "SEQUENCE", inSchema(c.sequences, schema)
	case strings.Contains(all, "CHANGE STREAMS"):
		return "CHANGE STREAM", inSchema(c.changeStreams, schema)
	case strings.Contains(all, "FUNCTIONS"), strings.Contains(all, "ROUTINES"):
		// UNVERIFIED (re-read 2026-12-13): the functions a role can be granted are
		// the change streams' read functions, so ALL FUNCTIONS IN SCHEMA
		// covers those of the schema's change streams.
		for _, cs := range inSchema(c.changeStreams, schema) {
			sc, n := splitSchema(cs, false)
			if c.pg {
				fn := "spanner.read_json_" + n
				if sc != "" {
					fn = sc + ".read_json_" + n
				}
				objs = append(objs, fn)
			}
		}
		return "FUNCTION", objs
	}
	return "", nil
}

// quoteName is a catalog name as a statement names it.
func quoteName(n string, pg bool) string {
	if pg {
		return pgQuote(n)
	}
	parts := strings.Split(n, ".")
	if len(parts) == 1 {
		return gsqlQuote(n)
	}
	return n
}

// expandSchemaGrants checks stmts' GRANTs and REVOKEs against the schema
// (c, with the objects stmts create before them), and writes each ON ALL
// ... IN SCHEMA as the objects it covers now: the statements kept for the
// database's roles. A GRANT on no object is dropped ("").
func expandSchemaGrants(c *roleCatalog, stmts []string, pg bool) ([]string, error) {
	each, err := expandSchemaGrantsEach(c, stmts, pg)
	if err != nil {
		return nil, err
	}
	var flat []string
	for _, e := range each {
		if len(e) == 0 {
			e = []string{""}
		}
		flat = append(flat, e...)
	}
	return flat, nil
}

// expandSchemaGrantsEach is expandSchemaGrants statement by statement: the
// statements each of stmts is kept as (none for a GRANT on no object).
func expandSchemaGrantsEach(c *roleCatalog, stmts []string, pg bool) ([][]string, error) {
	out := append([]string(nil), stmts...)
	for i, st := range stmts {
		st = strings.TrimSpace(st)
		if !grantStmt.MatchString(st) {
			if c != nil {
				c.apply(st)
			}
			continue
		}
		if c == nil {
			continue
		}
		m := privilegeGrant.FindStringSubmatch(st)
		if m == nil {
			continue
		}
		k := objectKind.FindStringSubmatch(m[3])
		if k == nil {
			continue
		}
		kind := strings.ToUpper(spaces.ReplaceAllString(k[1], " "))
		objs := splitCommas(m[3][len(k[0]):])
		if err := c.checkTargets(kind, objs); err != nil {
			return nil, err
		}
		if !strings.HasPrefix(kind, "ALL ") {
			continue
		}
		byKind := map[string][]string{}
		var order []string
		for _, o := range objs {
			schema := roleIdent(o, pg)
			if strings.EqualFold(schema, "DEFAULT") || (pg && schema == "public") {
				schema = ""
			}
			one, names := c.schemaGrantObjects(kind, schema)
			if byKind[one] == nil {
				order = append(order, one)
			}
			for _, n := range names {
				byKind[one] = append(byKind[one], quoteName(n, pg))
			}
		}
		var parts []string
		dir := map[bool]string{true: " TO ", false: " FROM "}[strings.EqualFold(m[1], "GRANT")]
		for _, one := range order {
			if len(byKind[one]) == 0 || one == "" {
				continue
			}
			parts = append(parts, strings.ToUpper(m[1])+" "+m[2]+" ON "+one+" "+strings.Join(byKind[one], ", ")+dir+m[4])
		}
		out[i] = strings.Join(parts, "\x00")
	}
	// a statement split per kind of object is kept as several
	each := make([][]string, len(out))
	for i, st := range out {
		if st != "" {
			each[i] = strings.Split(st, "\x00")
		}
	}
	return each, nil
}

// gsqlForEmulator are a GoogleSQL batch's statements as the emulator takes
// them: its parser refuses GRANT and REVOKE ON SCHEMA and ON ALL ... IN
// SCHEMA ("Encountered 'SCHEMA' while parsing: target_type", measured
// 2026-12-13 on 1.5.58-cb.57392b206887), which Google's GoogleSQL data
// definition language documents, so the emulator is given each as the
// statements it was expanded to (expanded, from expandSchemaGrantsEach), or,
// for USAGE ON SCHEMA and a grant on no object, a membership in public,
// which every role has. The emulator keeps no role statement (roles.go):
// the front keeps them as written. nil when no statement changes.
func gsqlForEmulator(stmts []string, expanded [][]string) []string {
	var out []string
	changed := false
	for i, st := range stmts {
		m := privilegeGrant.FindStringSubmatch(st)
		k := []string(nil)
		if m != nil {
			k = objectKind.FindStringSubmatch(m[3])
		}
		if k == nil {
			out = append(out, st)
			continue
		}
		kind := strings.ToUpper(spaces.ReplaceAllString(k[1], " "))
		if kind != "SCHEMA" && !strings.HasPrefix(kind, "ALL ") {
			out = append(out, st)
			continue
		}
		changed = true
		var repl []string
		if kind != "SCHEMA" && i < len(expanded) {
			repl = expanded[i]
		}
		if len(repl) == 0 {
			to := grantees(m[4], false)
			g := "public"
			if len(to) > 0 {
				g = to[0]
			}
			repl = []string{"GRANT ROLE public TO ROLE " + gsqlQuote(g)}
		}
		out = append(out, repl...)
	}
	if !changed {
		return nil
	}
	return out
}

// checkTargets refuses a GRANT or REVOKE on a change stream, sequence,
// read function, schema or model the database does not have (tables, views
// and columns: checkRoleObjects). UNVERIFIED (re-read 2026-12-13): Google documents
// that each must exist, not the code or message of the refusal, which
// follow the emulator's "Table not found: T" (NOT_FOUND).
func (c *roleCatalog) checkTargets(kind string, objs []string) error {
	for _, o := range objs {
		name := objName(o, c.pg)
		switch {
		case strings.HasPrefix(kind, "ALL "):
			schema := roleIdent(o, c.pg)
			if c.schemas != nil && schema != "" && !strings.EqualFold(schema, "DEFAULT") && !(c.pg && schema == "public") && !c.schemas[schema] {
				return status.Errorf(codes.NotFound, "Schema not found: %s", schema)
			}
		case kind == "CHANGE STREAM":
			if c.changeStreams != nil && !c.changeStreams[name] {
				return status.Errorf(codes.NotFound, "Change stream not found: %s", name)
			}
		case kind == "SEQUENCE":
			if c.sequences != nil && !c.sequences[name] {
				return status.Errorf(codes.NotFound, "Sequence not found: %s", name)
			}
		case kind == "SCHEMA":
			if c.schemas != nil && !strings.EqualFold(name, "DEFAULT") && !(c.pg && name == "public") && !c.schemas[name] {
				return status.Errorf(codes.NotFound, "Schema not found: %s", name)
			}
		case kind == "MODEL":
			if c.models != nil && !c.models[name] {
				return status.Errorf(codes.NotFound, "Model not found: %s", name)
			}
		case kind == "TABLE FUNCTION", kind == "FUNCTION", kind == "ROUTINE":
			if c.changeStreams != nil && !c.readFunction(name) {
				return status.Errorf(codes.NotFound, "Function not found: %s", name)
			}
		}
	}
	return nil
}

// readFunction is whether fn is a change stream's read function:
// GoogleSQL's READ_<stream> ("the prefix and the change stream name" in
// their case), PostgreSQL's spanner.read_json_<stream>.
func (c *roleCatalog) readFunction(fn string) bool {
	schema, name := splitSchema(fn, c.pg)
	if c.pg {
		for _, p := range []string{"read_json_", "read_proto_bytes_"} {
			if rest, ok := strings.CutPrefix(name, p); ok && c.changeStreams[catalogName(schema, rest, true)] {
				return true
			}
		}
		return false
	}
	rest, ok := strings.CutPrefix(name, "READ_")
	return ok && c.changeStreams[catalogName(schema, rest, false)]
}

// --- GoogleSQL's GetDatabaseDdl -------------------------------------------------------

// gsqlPlain is an identifier GoogleSQL reads back unquoted.
var gsqlPlain = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// gsqlReserved are GoogleSQL's reserved keywords (lexical structure).
var gsqlReserved = map[string]bool{}

func init() {
	for _, w := range strings.Fields(`ALL AND ANY ARRAY AS ASC ASSERT_ROWS_MODIFIED AT BETWEEN BY CASE CAST COLLATE
		CONTAINS CREATE CROSS CUBE CURRENT DEFAULT DEFINE DESC DISTINCT ELSE END ENUM ESCAPE EXCEPT EXCLUDE EXISTS
		EXTRACT FALSE FETCH FOLLOWING FOR FROM FULL GROUP GROUPING GROUPS HASH HAVING IF IGNORE IN INNER INTERSECT
		INTERVAL INTO IS JOIN LATERAL LEFT LIKE LIMIT LOOKUP MERGE NATURAL NEW NO NOT NULL NULLS OF ON OR ORDER
		OUTER OVER PARTITION PRECEDING PROTO RANGE RECURSIVE RESPECT RIGHT ROLLUP ROWS SELECT SET SOME STRUCT
		TABLESAMPLE THEN TO TREAT TRUE UNBOUNDED UNION UNNEST USING WHEN WHERE WINDOW WITH WITHIN`) {
		gsqlReserved[w] = true
	}
}

// gsqlQuote is a GoogleSQL name as GetDatabaseDdl prints it: in
// backticks only when it is not a plain identifier or is reserved.
// UNVERIFIED (re-read 2026-12-13): Google does not document GetDatabaseDdl's text
// for roles; the documented GoogleSQL forms are used ("GRANT SELECT ON
// TABLE employees TO ROLE hr_analyst", "GRANT ROLE r1 TO ROLE r2").
func gsqlQuote(name string) string {
	parts := strings.Split(name, ".")
	for i, p := range parts {
		if !gsqlPlain.MatchString(p) || gsqlReserved[strings.ToUpper(p)] {
			parts[i] = "`" + p + "`"
		}
	}
	return strings.Join(parts, ".")
}

// --- INFORMATION_SCHEMA's row filter ----------------------------------------------------

// infoFilter is one row-filtered view: the columns its rows are keyed by,
// in each dialect.
type infoFilter struct{ gsql, pg []string }

var tableKey = infoFilter{[]string{"TABLE_SCHEMA", "TABLE_NAME"}, []string{"table_schema", "table_name"}}
var columnKey = infoFilter{[]string{"TABLE_SCHEMA", "TABLE_NAME", "COLUMN_NAME"}, []string{"table_schema", "table_name", "column_name"}}
var indexKey = infoFilter{[]string{"TABLE_SCHEMA", "TABLE_NAME", "INDEX_NAME"}, []string{"table_schema", "table_name", "index_name"}}
var streamKey = infoFilter{[]string{"CHANGE_STREAM_SCHEMA", "CHANGE_STREAM_NAME"}, []string{"change_stream_schema", "change_stream_name"}}
var routineKey = infoFilter{[]string{"SPECIFIC_SCHEMA", "SPECIFIC_NAME"}, []string{"specific_schema", "specific_name"}}
var graphKey = infoFilter{[]string{"PROPERTY_GRAPH_SCHEMA", "PROPERTY_GRAPH_NAME"}, []string{"property_graph_schema", "property_graph_name"}}
var sequenceKey = infoFilter{[]string{"SCHEMA", "NAME"}, []string{"sequence_schema", "sequence_name"}}

// rowFiltered are the views information-schema lists as row-filtered, by
// lower-case name (the access-control views are fgacinfo.go's).
var rowFiltered = map[string]infoFilter{
	"tables": tableKey, "views": tableKey,
	"columns": columnKey, "column_options": columnKey, "key_column_usage": columnKey,
	"indexes": indexKey, "index_columns": indexKey,
	"change_streams": streamKey, "change_stream_tables": streamKey, "change_stream_columns": streamKey, "change_stream_options": streamKey,
	"routines": routineKey, "routine_options": routineKey, "parameters": routineKey,
	"property_graphs": graphKey,
	"sequences":       sequenceKey, "sequence_options": sequenceKey,
}

// infoViewRefs matches a reference to any row-filtered view.
var infoViewRefs = regexp.MustCompile(`(?i)\binformation_schema\s*\.\s*(tables|views|columns|column_options|key_column_usage|indexes|index_columns|change_streams|change_stream_tables|change_stream_columns|change_stream_options|routines|routine_options|parameters|property_graphs|sequences|sequence_options)\b(\s+(?:AS\s+)?\w+)?`)

// aliasFollows are the words after a FROM item that are not its alias.
var aliasFollows = map[string]bool{"WHERE": true, "ORDER": true, "GROUP": true, "HAVING": true, "LIMIT": true, "JOIN": true,
	"INNER": true, "LEFT": true, "RIGHT": true, "FULL": true, "CROSS": true, "ON": true, "USING": true, "UNION": true,
	"EXCEPT": true, "INTERSECT": true, "OFFSET": true, "WINDOW": true, "QUALIFY": true, "TABLESAMPLE": true, "FOR": true}

// filterInfoSchema is req with each row-filtered INFORMATION_SCHEMA view
// it reads replaced by the rows its session's role may see, when the
// session has a role that is not a member of spanner_info_reader.
func (s *Instances) filterInfoSchema(ctx context.Context, req *spannerpb.ExecuteSqlRequest) *spannerpb.ExecuteSqlRequest {
	sql := req.GetSql()
	if !infoViewRefs.MatchString(sql) || s.sessionRole(req.GetSession()) == "" {
		return req
	}
	p, err := s.sessionPrivileges(ctx, req.GetSession())
	if err != nil || p == nil || p.infoReader() {
		return req
	}
	conds := map[string]string{}
	out := rewriteInfoViews(sql, func(view string) string {
		cond, ok := conds[view]
		if !ok {
			cond = s.infoCondition(ctx, req.GetSession(), p, view)
			conds[view] = cond
		}
		return cond
	})
	if out == sql {
		return req
	}
	r := cloneSQLRequest(req)
	r.Sql = out
	return r
}

// rewriteInfoViews is sql with each reference to a row-filtered view
// replaced by a subquery of the rows cond (of the lower-case view name)
// selects, under the alias the query gave it or else the view's own name.
func rewriteInfoViews(sql string, cond func(view string) string) string {
	return infoViewRefs.ReplaceAllStringFunc(sql, func(ref string) string {
		m := infoViewRefs.FindStringSubmatch(ref)
		inner := ref[:len(ref)-len(m[2])]
		alias := m[2]
		if alias == "" || aliasFollows[strings.ToUpper(strings.TrimSpace(alias))] {
			alias = " AS " + m[1] + alias
		}
		return "(SELECT * FROM " + inner + " WHERE " + cond(strings.ToLower(m[1])) + ")" + alias
	})
}

// infoCondition is the WHERE condition of view's rows p may see.
func (s *Instances) infoCondition(ctx context.Context, session string, p *rolePrivileges, view string) string {
	f := rowFiltered[view]
	cols := f.gsql
	if p.pg {
		cols = f.pg
	}
	keys, ok := s.visibleKeys(ctx, session, p, view)
	if !ok {
		return "FALSE"
	}
	var parts []string
	for _, c := range cols {
		parts = append(parts, "COALESCE("+c+", '')")
	}
	expr := "CONCAT(" + strings.Join(parts, ", '\x1f', ") + ")"
	if p.pg {
		expr = "(" + strings.Join(parts, " || '\x1f' || ") + ")"
	}
	// Spanner's own objects (INFORMATION_SCHEMA's, SPANNER_SYS's) stay listed:
	// UNVERIFIED (re-read 2026-12-13), the page filters by the privileges on the
	// user's objects and names none for Spanner's.
	schemaCol := cols[0]
	system := schemaCol + " IN ('INFORMATION_SCHEMA', 'SPANNER_SYS')"
	if p.pg {
		system = schemaCol + " IN ('information_schema', 'spanner_sys', 'pg_catalog')"
	}
	if len(keys) == 0 {
		return "(" + system + ")"
	}
	var lits []string
	for _, k := range keys {
		lits = append(lits, sqlString(k, p.pg))
	}
	return "(" + system + " OR " + expr + " IN (" + strings.Join(lits, ", ") + "))"
}

// visibleKeys are the keys (joined by \x1f) of view's rows p may see.
func (s *Instances) visibleKeys(ctx context.Context, session string, p *rolePrivileges, view string) ([]string, bool) {
	pg := p.pg
	rows := func(gsql, pgsql string) ([][]string, bool) {
		q := gsql
		if pg {
			q = pgsql
		}
		r, err := s.infoRows(ctx, session, q)
		return r, err == nil
	}
	key := func(parts ...string) string { return strings.Join(parts, "\x1f") }
	obj := func(schema, name string) string { return catalogName(schema, name, pg) }
	// a table (view) is visible with SELECT, INSERT, UPDATE or DELETE on it
	// or one of its columns
	tableVisible := func(t string, del bool) bool {
		for _, priv := range []string{"SELECT", "INSERT", "UPDATE", "DELETE"} {
			if (priv != "DELETE" || del) && p.has(priv, "TABLE", t, "") {
				return true
			}
		}
		return false
	}
	columnVisible := func(t, c string) bool {
		for _, priv := range []string{"SELECT", "INSERT", "UPDATE"} {
			if p.has(priv, "TABLE", t, c) {
				return true
			}
		}
		return false
	}
	var out []string
	switch view {
	case "tables", "views":
		rs, ok := rows("SELECT TABLE_SCHEMA, TABLE_NAME, TABLE_TYPE FROM INFORMATION_SCHEMA.TABLES",
			"SELECT table_schema, table_name, table_type FROM information_schema.tables")
		if !ok {
			return nil, false
		}
		for _, r := range rs {
			t := obj(r[0], r[1])
			vis := tableVisible(t, true)
			if view == "views" {
				vis = p.has("SELECT", "TABLE", t, "")
			}
			if vis {
				out = append(out, key(r[0], r[1]))
			}
		}
	case "columns", "column_options", "key_column_usage":
		rs, ok := rows("SELECT TABLE_SCHEMA, TABLE_NAME, COLUMN_NAME FROM INFORMATION_SCHEMA.COLUMNS",
			"SELECT table_schema, table_name, column_name FROM information_schema.columns")
		if !ok {
			return nil, false
		}
		for _, r := range rs {
			if columnVisible(obj(r[0], r[1]), r[2]) {
				out = append(out, key(r[0], r[1], r[2]))
			}
		}
	case "indexes", "index_columns":
		rs, ok := rows("SELECT TABLE_SCHEMA, TABLE_NAME, INDEX_NAME, COLUMN_NAME FROM INFORMATION_SCHEMA.INDEX_COLUMNS",
			"SELECT table_schema, table_name, index_name, column_name FROM information_schema.index_columns")
		if !ok {
			return nil, false
		}
		// an index is visible with the privileges on all its columns (or the
		// table, which covers them)
		all := map[string]bool{}
		var order []string
		for _, r := range rs {
			k := key(r[0], r[1], r[2])
			if _, seen := all[k]; !seen {
				all[k] = true
				order = append(order, k)
			}
			if !columnVisible(obj(r[0], r[1]), r[3]) {
				all[k] = false
			}
		}
		for _, k := range order {
			if all[k] {
				out = append(out, k)
			}
		}
	case "change_streams", "change_stream_tables", "change_stream_columns", "change_stream_options":
		rs, ok := rows("SELECT CHANGE_STREAM_SCHEMA, CHANGE_STREAM_NAME FROM INFORMATION_SCHEMA.CHANGE_STREAMS",
			"SELECT change_stream_schema, change_stream_name FROM information_schema.change_streams")
		if !ok {
			return nil, false
		}
		for _, r := range rs {
			if p.has("SELECT", "CHANGE STREAM", obj(r[0], r[1]), "") {
				out = append(out, key(r[0], r[1]))
			}
		}
	case "routines", "routine_options", "parameters":
		rs, ok := rows("SELECT SPECIFIC_SCHEMA, SPECIFIC_NAME, ROUTINE_NAME FROM INFORMATION_SCHEMA.ROUTINES",
			"SELECT specific_schema, specific_name, routine_name FROM information_schema.routines")
		if !ok {
			return nil, false
		}
		for _, r := range rs {
			fn := obj(r[0], r[2])
			lower := strings.ToLower(r[2])
			read := strings.HasPrefix(lower, "read_")
			// "Visible when the user has EXECUTE on the change stream read
			// function"; UNVERIFIED (re-read 2026-12-13): a GoogleSQL user-defined
			// function, which no GRANT names, stays visible.
			if !read || p.has("EXECUTE", "TABLE FUNCTION", fn, "") || p.has("EXECUTE", "FUNCTION", fn, "") || p.has("EXECUTE", "ROUTINE", fn, "") {
				out = append(out, key(r[0], r[1]))
			}
		}
	case "property_graphs":
		graphs, err := s.readGraphs(ctx, session)
		if err != nil {
			return nil, false
		}
		rs, ok := rows("SELECT PROPERTY_GRAPH_SCHEMA, PROPERTY_GRAPH_NAME FROM INFORMATION_SCHEMA.PROPERTY_GRAPHS", "")
		if !ok {
			return nil, false
		}
		// "Visible only if the user can see all tables used to define the graph"
		for _, r := range rs {
			g := graphs[strings.ToLower(qualified(false, r[0], r[1]))]
			vis := g != nil
			for _, e := range g.elements() {
				if !tableVisible(e.BaseTableName, true) {
					vis = false
				}
			}
			if vis {
				out = append(out, key(r[0], r[1]))
			}
		}
	case "sequences", "sequence_options":
		rs, ok := rows("SELECT SCHEMA, NAME FROM INFORMATION_SCHEMA.SEQUENCES",
			"SELECT sequence_schema, sequence_name FROM information_schema.sequences")
		if !ok {
			return nil, false
		}
		// UNVERIFIED (re-read 2026-12-13): "you can only view sequences that you have
		// privileges to view"; either of a sequence's privileges is taken.
		for _, r := range rs {
			sq := obj(r[0], r[1])
			if p.has("SELECT", "SEQUENCE", sq, "") || p.has("UPDATE", "SEQUENCE", sq, "") {
				out = append(out, key(r[0], r[1]))
			}
		}
	}
	return out, true
}

// elements are a graph's node and edge tables (none for a nil graph).
func (g *graphMeta) elements() []graphElement {
	if g == nil {
		return nil
	}
	return append(append([]graphElement(nil), g.NodeTables...), g.EdgeTables...)
}

// --- Graph queries --------------------------------------------------------------------------

// authorizeGraph is acc with a graph query's GRAPH accesses replaced by
// what the query reads of the graph's element tables: as the
// SQL query that reads the same rows (plangraph.go), whose accesses need
// their privileges; when the front cannot write that query, SELECT on each
// element table's keys and on each column a property is defined on, of
// each graph the query reads. UNVERIFIED (re-read 2026-12-13): Google's pages show
// a graph read through its element tables' privileges (a definer's rights
// view granted SELECT), not what a query of part of a graph needs.
func (s *Instances) authorizeGraph(ctx context.Context, session, sql string, acc []sqlAccess) ([]sqlAccess, error) {
	var rest []sqlAccess
	var graphNames []string
	for _, a := range acc {
		if a.kind == "GRAPH" {
			graphNames = append(graphNames, a.object)
			continue
		}
		rest = append(rest, a)
	}
	if len(graphNames) == 0 {
		return acc, nil
	}
	graphs, err := s.readGraphs(ctx, session)
	if err != nil {
		return nil, err
	}
	if q, err := graphToSQL(sql, graphs); err == nil && q != sql {
		if sub, err := s.describe(ctx, session, q, nil, nil); err == nil {
			for _, a := range sub {
				if a.kind != "GRAPH" {
					rest = append(rest, a)
				}
			}
			return rest, nil
		}
	}
	return append(rest, graphFallback(graphNames, graphs)...), nil
}

// graphFallback is what a query of graphs (by name) reads when the front
// cannot write it as SQL: each element table's keys and the columns its
// properties are defined on.
func graphFallback(names []string, graphs map[string]*graphMeta) []sqlAccess {
	var out []sqlAccess
	for _, name := range names {
		g := graphs[strings.ToLower(name)]
		if g == nil {
			continue
		}
		for _, e := range g.elements() {
			cols := append([]string(nil), e.KeyColumns...)
			for _, d := range e.PropertyDefs {
				if isPlainName(d.SQL) {
					cols = append(cols, d.SQL)
				}
			}
			for _, c := range cols {
				out = append(out, sqlAccess{kind: "TABLE", object: e.BaseTableName, column: c, privilege: "SELECT"})
			}
		}
	}
	return out
}

// cloneSQLRequest is a copy of req that can take a new SQL text.
func cloneSQLRequest(req *spannerpb.ExecuteSqlRequest) *spannerpb.ExecuteSqlRequest {
	return proto.Clone(req).(*spannerpb.ExecuteSqlRequest)
}
