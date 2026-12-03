package spannerfront

import (
	"context"
	"fmt"
	"strings"

	"cloud.google.com/go/spanner/apiv1/spannerpb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/structpb"
)

// Fine-grained access control (#2343). Google documents it in
// fgac-about, fgac-privileges, fgac-system-roles, configure-fgac and
// access-with-fgac (re-read 2026-12-02): a session created with a database
// role (Session.creator_role; the client libraries' DatabaseRole, gcloud's
// --database-role) reads and writes only what that role's privileges allow,
// and "If an SDK request names a role and the FGAC check fails, Spanner
// does not fall back to database-level IAM". A session without a role is
// governed by IAM alone, as before.
//
// The front keeps the roles and their privileges (roles.go) and enforces
// them on every data call of a session with a role:
//   - SQL (ExecuteSql, ExecuteStreamingSql, ExecuteBatchDml, PartitionQuery):
//     the patched emulator (patch 0006) analyzes the statement, never runs
//     it, and lists what it reads and writes, down to the columns. Each
//     access needs its privilege: SELECT on each table or view column read
//     ("COUNT(*) needs SELECT on at least one column"), INSERT on each
//     inserted column, UPDATE on each column set and SELECT on each column
//     queried (WHERE included), DELETE on the table; SELECT on a view, and,
//     for a view with SQL SECURITY INVOKER, on what its definition reads;
//     EXECUTE on a user-defined function and on a model; SELECT on a change
//     stream and EXECUTE on its read function; SELECT (GET_INTERNAL_SEQUENCE_
//     STATE) or UPDATE or SELECT (GET_NEXT_SEQUENCE_VALUE, nextval) on a
//     sequence; USAGE on a named schema an object is in.
//   - Read, StreamingRead and PartitionRead: SELECT on each column read.
//   - Commit's and BatchWrite's mutations: INSERT on an insert's columns,
//     UPDATE on an update's columns but its key, both for insert_or_update,
//     INSERT and DELETE for replace, DELETE for delete.
//
// A role has its own privileges, those of the roles granted to it
// (transitively: "Child roles inherit the parent's privileges"), and
// public's, which every role inherits. The system roles: public;
// spanner_info_reader, whose members read INFORMATION_SCHEMA unfiltered;
// spanner_sys_reader, whose members read SPANNER_SYS.

// describeAccessKey is the gRPC metadata key with which the patched
// emulator describes a statement's accesses instead of running it.
const describeAccessKey = "x-cloudburrow-describe-access"

// sqlAccess is one access a statement makes: its kind (TABLE, VIEW,
// FUNCTION, TABLE_FUNCTION, SEQUENCE, MODEL, GRAPH), the object, the column
// ("" for the object as a whole) and the privilege it needs (a sequence's:
// the function that reads it).
type sqlAccess struct {
	kind, object, column, privilege string
}

// fgacGrant is a privilege a role holds.
type fgacGrant struct {
	priv   string   // SELECT, INSERT, UPDATE, DELETE, EXECUTE, USAGE
	kind   string   // TABLE (tables and views), CHANGE STREAM, TABLE FUNCTION, FUNCTION, ROUTINE, SEQUENCE, SCHEMA, MODEL, ALL TABLES IN SCHEMA, ...
	object string   // as the database keeps it
	cols   []string // the column list; nil for the whole object
}

// rolePrivileges are what a session's role may do.
type rolePrivileges struct {
	role   string
	pg     bool
	roles  map[string]bool // the role, the roles it inherits from, public
	grants []fgacGrant
}

// infoReader is whether the role is spanner_info_reader or a member.
func (p *rolePrivileges) infoReader() bool { return p.roles["spanner_info_reader"] }

// sysReader is whether the role is spanner_sys_reader or a member.
func (p *rolePrivileges) sysReader() bool { return p.roles["spanner_sys_reader"] }

// parsePriv splits SELECT(a,b) into SELECT and its columns.
func parsePriv(p string) (string, []string) {
	name, rest, ok := strings.Cut(p, "(")
	if !ok {
		return p, nil
	}
	rest = strings.TrimSuffix(strings.TrimSpace(rest), ")")
	var cols []string
	for _, c := range splitCommas(rest) {
		if c != "" {
			cols = append(cols, c)
		}
	}
	return strings.TrimSpace(name), cols
}

// privilegesOf are role's privileges in database, or NOT_FOUND if the
// database has no such role.
func (s *Instances) privilegesOf(database, role string, pg bool) (*rolePrivileges, error) {
	var found string
	for r := range s.roles(database) {
		if r == role || (!pg && strings.EqualFold(r, role)) {
			found = r
		}
	}
	if found == "" {
		// UNVERIFIED (re-read 2026-12-02): Google documents no code or message for
		// a session whose role the database does not have.
		return nil, status.Errorf(codes.NotFound, "Role not found: %s.", role)
	}
	facts := liveFacts(s.roleDDL(database), pg)
	key := func(r string) string {
		if pg {
			return r
		}
		return strings.ToLower(r)
	}
	p := &rolePrivileges{role: found, pg: pg, roles: map[string]bool{key(found): true, "public": true}}
	for changed := true; changed; {
		changed = false
		for f := range facts {
			m, ok := strings.CutPrefix(f, "member:")
			if !ok {
				continue
			}
			parent, child, _ := strings.Cut(m, "|")
			if p.roles[key(child)] && !p.roles[key(parent)] {
				p.roles[key(parent)] = true
				changed = true
			}
		}
	}
	for f := range facts {
		if strings.HasPrefix(f, "member:") {
			continue
		}
		parts := strings.SplitN(f, "|", 3)
		if len(parts) != 3 || !p.roles[key(parts[2])] {
			continue
		}
		kind, obj, _ := strings.Cut(parts[1], ":")
		priv, cols := parsePriv(parts[0])
		p.grants = append(p.grants, fgacGrant{priv: priv, kind: kind, object: obj, cols: cols})
	}
	return p, nil
}

// splitSchema splits a schema-qualified name; the default schema (GoogleSQL
// "", PostgreSQL public) is "".
func splitSchema(name string, pg bool) (schema, object string) {
	if i := strings.LastIndex(name, "."); i >= 0 {
		schema, object = name[:i], name[i+1:]
	} else {
		object = name
	}
	// public is PostgreSQL's default schema; spanner holds Spanner's own
	// functions (spanner.read_json_<stream>), which the emulator names
	// without it
	if pg && (strings.EqualFold(schema, "public") || strings.EqualFold(schema, "spanner")) {
		schema = ""
	}
	return schema, object
}

// sameObject is whether a grant's object names name.
func sameObject(grant, name string, pg bool) bool {
	gs, go_ := splitSchema(grant, pg)
	ns, no := splitSchema(name, pg)
	return strings.EqualFold(gs, ns) && strings.EqualFold(go_, no)
}

// has is whether the role holds priv on the object of kind (TABLE covers
// tables and views), for col ("" for any column).
func (p *rolePrivileges) has(priv, kind, object, col string) bool {
	schema, _ := splitSchema(object, p.pg)
	for _, g := range p.grants {
		if g.priv != priv && g.priv != "ALL" && g.priv != "ALLPRIVILEGES" {
			continue
		}
		switch {
		case g.kind == kind && sameObject(g.object, object, p.pg):
		case strings.HasPrefix(g.kind, "ALL ") && strings.HasSuffix(g.kind, " IN SCHEMA") && allKindCovers(g.kind, kind) &&
			strings.EqualFold(fgacSchema(roleIdent(g.object, p.pg), p.pg), schema):
		default:
			continue
		}
		if col == "" || g.cols == nil {
			return true
		}
		for _, c := range g.cols {
			if strings.EqualFold(c, col) {
				return true
			}
		}
	}
	return false
}

// fgacSchema is "" for the default schema's name.
func fgacSchema(name string, pg bool) string {
	if pg && strings.EqualFold(name, "public") {
		return ""
	}
	return name
}

// allKindCovers is whether ALL <x> IN SCHEMA covers objects of kind.
func allKindCovers(all, kind string) bool {
	switch {
	case strings.Contains(all, "TABLES"):
		return kind == "TABLE"
	case strings.Contains(all, "SEQUENCES"):
		return kind == "SEQUENCE"
	case strings.Contains(all, "FUNCTIONS"), strings.Contains(all, "ROUTINES"):
		return kind == "FUNCTION" || kind == "ROUTINE"
	case strings.Contains(all, "CHANGE STREAMS"):
		return kind == "CHANGE STREAM"
	}
	return false
}

// denied is Spanner's refusal of an access the role lacks a privilege for.
// UNVERIFIED (re-read 2026-12-02): Google's fgac-queues page says Spanner "returns
// an error stating that the role does not have required privileges on
// table function RECEIVE_..." and "on queue ..."; the code
// (PERMISSION_DENIED) and the rest of the wording are CloudBurrow's.
func (p *rolePrivileges) denied(what, object string) error {
	return status.Errorf(codes.PermissionDenied, "Role %s does not have required privileges on %s %s.", p.role, what, object)
}

// needSchema checks USAGE on the named schema an object is in.
func (p *rolePrivileges) needSchema(object string) error {
	schema, _ := splitSchema(object, p.pg)
	if schema == "" || isSystemSchema(schema) || p.has("USAGE", "SCHEMA", schema, "") {
		return nil
	}
	return p.denied("schema", schema)
}

// isSystemSchema is whether schema is one of Spanner's own.
func isSystemSchema(schema string) bool {
	switch strings.ToUpper(schema) {
	case "INFORMATION_SCHEMA", "PG_INFORMATION_SCHEMA", "SPANNER_SYS", "PG_CATALOG", "SPANNER":
		return true
	}
	return false
}

// sessionRole is the database role session was created with, or "".
func (s *Instances) sessionRole(session string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.sessionRoles[session]
}

// fgacOn is whether any session has a database role.
func (s *Instances) fgacOn() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.sessionRoles) > 0
}

// hasRoles is whether any database has a role (CREATE ROLE kept).
func (s *Instances) hasRoles() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, stmts := range s.roleStmts {
		if len(stmts) > 0 {
			return true
		}
	}
	return false
}

// SessionRole is sessionRole for the call front's IAM gate.
func (s *Instances) SessionRole(session string) string { return s.sessionRole(session) }

// sessionPrivileges are the privileges of session's role, nil for a
// session without one.
func (s *Instances) sessionPrivileges(ctx context.Context, session string) (*rolePrivileges, error) {
	role := s.sessionRole(session)
	if role == "" {
		return nil, nil
	}
	db := databaseOfSession(session)
	return s.privilegesOf(db, role, s.isPG(ctx, db))
}

// --- Sessions ---------------------------------------------------------------

// checkCreatorRole refuses a session whose role the database lacks.
func (s *Instances) checkCreatorRole(ctx context.Context, database, role string) error {
	if role == "" {
		return nil
	}
	_, err := s.privilegesOf(database, role, s.isPG(ctx, database))
	return err
}

func (s *Instances) keepSessionRole(name, role string) {
	if role == "" || name == "" {
		return
	}
	s.mu.Lock()
	s.sessionRoles[name] = role
	s.mu.Unlock()
}

func (s *Instances) forgetSession(name string) {
	s.mu.Lock()
	delete(s.sessionRoles, name)
	s.mu.Unlock()
}

// withRole sets a session's creator_role, which the emulator does not keep.
func (s *Instances) withRole(sess *spannerpb.Session) *spannerpb.Session {
	if sess != nil && sess.GetCreatorRole() == "" {
		sess.CreatorRole = s.sessionRole(sess.GetName())
	}
	return sess
}

// --- SQL ----------------------------------------------------------------------

// describe is what a statement accesses, as the patched emulator analyzes
// it. The request is single-use read-only in PLAN mode, so that an
// emulator without patch 0006 runs nothing; one that answers it some other
// way is UNIMPLEMENTED.
func (s *Instances) describe(ctx context.Context, session, sql string, params *structpb.Struct, types map[string]*spannerpb.Type) ([]sqlAccess, error) {
	ctx = metadata.AppendToOutgoingContext(ctx, describeAccessKey, "1")
	rs, err := s.data.ExecuteSql(ctx, &spannerpb.ExecuteSqlRequest{
		Session: session, Sql: sql, Params: params, ParamTypes: types,
		QueryMode: spannerpb.ExecuteSqlRequest_PLAN,
		Transaction: &spannerpb.TransactionSelector{Selector: &spannerpb.TransactionSelector_SingleUse{
			SingleUse: &spannerpb.TransactionOptions{Mode: &spannerpb.TransactionOptions_ReadOnly_{
				ReadOnly: &spannerpb.TransactionOptions_ReadOnly{TimestampBound: &spannerpb.TransactionOptions_ReadOnly_Strong{Strong: true}}}}}},
	})
	if err != nil {
		return nil, err
	}
	f := rs.GetMetadata().GetRowType().GetFields()
	if len(f) != 4 || f[0].GetName() != "kind" || f[3].GetName() != "privilege" {
		return nil, status.Error(codes.Unimplemented, "fine-grained access control needs CloudBurrow's Spanner emulator with patch 0006 (#2343), which describes a statement's accesses; this one does not")
	}
	var out []sqlAccess
	for _, row := range rs.GetRows() {
		v := row.GetValues()
		if len(v) != 4 {
			continue
		}
		out = append(out, sqlAccess{v[0].GetStringValue(), v[1].GetStringValue(), v[2].GetStringValue(), v[3].GetStringValue()})
	}
	return out, nil
}

// authorizeSQL checks a statement of a session with a role.
func (s *Instances) authorizeSQL(ctx context.Context, session, sql string, params *structpb.Struct, types map[string]*spannerpb.Type) error {
	p, err := s.sessionPrivileges(ctx, session)
	if err != nil || p == nil {
		return err
	}
	acc, err := s.describe(ctx, session, sql, params, types)
	// A view the emulator lacks (infoschema.go, fgacinfo.go) is described
	// as the query runs it.
	for i, r := 0, (&spannerpb.ExecuteSqlRequest{Session: session, Sql: sql}); err != nil && i < maxInfoSchemaRewrites; i++ {
		next, ok := s.withInfoSchemaColumns(ctx, r, err)
		if !ok {
			break
		}
		r = next
		acc, err = s.describe(ctx, session, r.GetSql(), params, types)
	}
	if err != nil {
		return err
	}
	return s.checkAccesses(ctx, session, p, acc, 0)
}

// checkAccesses checks each access against the role's privileges; depth
// counts the invoker's rights views being expanded.
func (s *Instances) checkAccesses(ctx context.Context, session string, p *rolePrivileges, acc []sqlAccess, depth int) error {
	var cat *fgacCatalog
	catalog := func() (*fgacCatalog, error) {
		if cat != nil {
			return cat, nil
		}
		c, err := s.loadFGACCatalog(ctx, session, p.pg)
		cat = c
		return c, err
	}
	// a table read with no column (COUNT(*)) needs SELECT on one column
	for _, a := range acc {
		switch a.kind {
		case "TABLE", "VIEW":
			if err := s.checkTableAccess(p, a); err != nil {
				return err
			}
			if a.kind == "VIEW" {
				c, err := catalog()
				if err != nil {
					return err
				}
				if err := s.checkInvokerView(ctx, session, p, c, a.object, depth); err != nil {
					return err
				}
			}
		case "FUNCTION":
			if !p.pg {
				// UNVERIFIED (re-read 2026-12-02): GoogleSQL's GRANT has no form for a
				// user-defined function (data-definition-language: EXECUTE
				// only ON TABLE FUNCTION), and the privileges page names
				// none, so a role calls one with what its body reads
				// checked as the statement's own.
				continue
			}
			if err := p.needSchema(a.object); err != nil {
				return err
			}
			if !p.has("EXECUTE", "FUNCTION", a.object, "") && !p.has("EXECUTE", "ROUTINE", a.object, "") {
				return p.denied("function", a.object)
			}
		case "MODEL":
			if !p.has("EXECUTE", "MODEL", a.object, "") {
				return p.denied("model", a.object)
			}
		case "SEQUENCE":
			if err := p.needSchema(a.object); err != nil {
				return err
			}
			// "UPDATE ... allows the role to call the get-next-sequence-value
			// function on the sequence"; SELECT views it (fgac-privileges,
			// re-read 2026-12-02).
			ok := p.has("SELECT", "SEQUENCE", a.object, "")
			if strings.EqualFold(a.privilege, "get_next_sequence_value") || strings.EqualFold(a.privilege, "nextval") {
				ok = p.has("UPDATE", "SEQUENCE", a.object, "")
			}
			if !ok {
				return p.denied("sequence", a.object)
			}
		case "TABLE_FUNCTION":
			c, err := catalog()
			if err != nil {
				return err
			}
			cs := c.changeStreamOf(a.object, p.pg)
			if cs == "" {
				continue // a built-in table-valued function
			}
			fn := a.object
			if p.pg {
				if !p.has("EXECUTE", "FUNCTION", fn, "") && !p.has("EXECUTE", "ROUTINE", fn, "") {
					return p.denied("function", fn)
				}
			} else if !p.has("EXECUTE", "TABLE FUNCTION", fn, "") {
				return p.denied("table function", fn)
			}
			if !p.has("SELECT", "CHANGE STREAM", cs, "") {
				return p.denied("change stream", cs)
			}
		case "GRAPH":
			// UNVERIFIED (re-read 2026-12-02): Google's fine-grained access control
			// pages do not say what a graph query needs.
			return status.Errorf(codes.Unimplemented, "fine-grained access control of a graph query (%s) is not built yet in CloudBurrow (#2343): run it without a database role", a.object)
		}
	}
	return nil
}

// checkTableAccess checks one table or view access.
func (s *Instances) checkTableAccess(p *rolePrivileges, a sqlAccess) error {
	schema, _ := splitSchema(a.object, p.pg)
	switch strings.ToUpper(schema) {
	case "INFORMATION_SCHEMA", "PG_INFORMATION_SCHEMA", "PG_CATALOG":
		// Every role reads INFORMATION_SCHEMA; Google filters its rows
		// for a role that is not spanner_info_reader (gaps.md).
		return nil
	case "SPANNER_SYS":
		if p.sysReader() {
			return nil
		}
		return p.denied("table", a.object)
	}
	if strings.HasPrefix(a.privilege, "INSERT_MODE:") {
		return nil
	}
	if err := p.needSchema(a.object); err != nil {
		return err
	}
	what := "table"
	if a.kind == "VIEW" {
		what = "view"
	}
	if !p.has(a.privilege, "TABLE", a.object, a.column) {
		return p.denied(what, a.object)
	}
	return nil
}

// checkInvokerView checks, for a view with SQL SECURITY INVOKER, what its
// definition reads: "querying needs SELECT on the view and SELECT on every
// referenced column or on the whole underlying table". A definer's rights
// view needs SELECT on the view alone.
func (s *Instances) checkInvokerView(ctx context.Context, session string, p *rolePrivileges, c *fgacCatalog, view string, depth int) error {
	v, ok := c.views[strings.ToLower(normalName(view, p.pg))]
	if !ok || !strings.EqualFold(v.security, "INVOKER") {
		return nil
	}
	if depth > 16 {
		return status.Errorf(codes.FailedPrecondition, "view %s nests views too deeply", view)
	}
	acc, err := s.describe(ctx, session, v.body, nil, nil)
	if err != nil {
		return err
	}
	return s.checkAccesses(ctx, session, p, acc, depth+1)
}

// normalName drops PostgreSQL's default schema.
func normalName(name string, pg bool) string {
	schema, obj := splitSchema(name, pg)
	if schema == "" {
		return obj
	}
	return schema + "." + obj
}

// fgacCatalog is what checking needs of the schema: the views'
// definitions and security, the change streams.
type fgacCatalog struct {
	views         map[string]fgacView // by lower-case schema-qualified name
	changeStreams map[string]string   // lower-case name -> name
}

type fgacView struct{ security, body string }

// changeStreamOf is the change stream fn reads (READ_<name>, PostgreSQL's
// spanner.read_json_<name>, spanner.read_proto_bytes_<name>), or "".
func (c *fgacCatalog) changeStreamOf(fn string, pg bool) string {
	_, name := splitSchema(fn, pg)
	l := strings.ToLower(name)
	for _, prefix := range []string{"read_json_", "read_proto_bytes_", "read_"} {
		if rest, ok := strings.CutPrefix(l, prefix); ok {
			schema, _ := splitSchema(fn, pg)
			key := rest
			if schema != "" && !strings.EqualFold(schema, "spanner") {
				key = strings.ToLower(schema) + "." + rest
			}
			if cs, ok := c.changeStreams[key]; ok {
				return cs
			}
		}
	}
	return ""
}

// loadFGACCatalog reads the views and change streams from
// INFORMATION_SCHEMA, through the session, in a single-use read-only
// transaction.
func (s *Instances) loadFGACCatalog(ctx context.Context, session string, pg bool) (*fgacCatalog, error) {
	c := &fgacCatalog{views: map[string]fgacView{}, changeStreams: map[string]string{}}
	q := "SELECT TABLE_SCHEMA, TABLE_NAME, VIEW_DEFINITION, SECURITY_TYPE FROM INFORMATION_SCHEMA.VIEWS"
	if pg {
		q = "SELECT table_schema, table_name, view_definition, security_type FROM information_schema.views"
	}
	rows, err := s.infoRows(ctx, session, q)
	if err != nil {
		return nil, err
	}
	for _, r := range rows {
		name := r[1]
		if sc := fgacSchema(r[0], pg); sc != "" && !isSystemSchema(sc) {
			name = sc + "." + name
		}
		c.views[strings.ToLower(name)] = fgacView{security: r[3], body: r[2]}
	}
	q = "SELECT CHANGE_STREAM_SCHEMA, CHANGE_STREAM_NAME FROM INFORMATION_SCHEMA.CHANGE_STREAMS"
	if pg {
		q = "SELECT change_stream_schema, change_stream_name FROM information_schema.change_streams"
	}
	if rows, err = s.infoRows(ctx, session, q); err != nil {
		return nil, err
	}
	for _, r := range rows {
		name := r[1]
		if sc := fgacSchema(r[0], pg); sc != "" {
			name = sc + "." + name
		}
		c.changeStreams[strings.ToLower(name)] = name
	}
	return c, nil
}

// infoRows runs q through session in a single-use read-only transaction,
// each value as a string ("" for NULL).
func (s *Instances) infoRows(ctx context.Context, session, q string) ([][]string, error) {
	rs, err := s.data.ExecuteSql(ctx, &spannerpb.ExecuteSqlRequest{Session: session, Sql: q,
		Transaction: &spannerpb.TransactionSelector{Selector: &spannerpb.TransactionSelector_SingleUse{
			SingleUse: &spannerpb.TransactionOptions{Mode: &spannerpb.TransactionOptions_ReadOnly_{
				ReadOnly: &spannerpb.TransactionOptions_ReadOnly{TimestampBound: &spannerpb.TransactionOptions_ReadOnly_Strong{Strong: true}}}}}}})
	if err != nil {
		return nil, fmt.Errorf("reading the schema for fine-grained access control: %w", err)
	}
	var out [][]string
	for _, row := range rs.GetRows() {
		var r []string
		for _, v := range row.GetValues() {
			r = append(r, v.GetStringValue())
		}
		out = append(out, r)
	}
	return out, nil
}

// --- Reads and mutations ------------------------------------------------------

// authorizeRead checks a Read's columns: SELECT on each.
func (s *Instances) authorizeRead(ctx context.Context, session, table string, columns []string) error {
	p, err := s.sessionPrivileges(ctx, session)
	if err != nil || p == nil {
		return err
	}
	if len(columns) == 0 {
		columns = []string{""}
	}
	for _, c := range columns {
		if err := s.checkTableAccess(p, sqlAccess{kind: "TABLE", object: table, column: c, privilege: "SELECT"}); err != nil {
			return err
		}
	}
	return nil
}

// authorizeMutations checks mutations, as their DML would be: an insert
// INSERT on its columns, an update UPDATE on its columns but the key (which
// names the row), an insert_or_update both, a replace INSERT and DELETE, a
// delete DELETE. UNVERIFIED (re-read 2026-12-02): Google's pages describe the
// privileges of DML, not of mutations, which this maps them to.
func (s *Instances) authorizeMutations(ctx context.Context, session string, ms []*spannerpb.Mutation) error {
	p, err := s.sessionPrivileges(ctx, session)
	if err != nil || p == nil || len(ms) == 0 {
		return err
	}
	keys := map[string]map[string]bool{}
	keyOf := func(table string) (map[string]bool, error) {
		if k, ok := keys[table]; ok {
			return k, nil
		}
		k, err := s.keyColumns(ctx, session, table, p.pg)
		keys[table] = k
		return k, err
	}
	need := func(priv, table string, cols []string) error {
		if len(cols) == 0 {
			cols = []string{""}
		}
		for _, c := range cols {
			if err := s.checkTableAccess(p, sqlAccess{kind: "TABLE", object: table, column: c, privilege: priv}); err != nil {
				return err
			}
		}
		return nil
	}
	nonKey := func(table string, cols []string) ([]string, error) {
		k, err := keyOf(table)
		if err != nil {
			return nil, err
		}
		var out []string
		for _, c := range cols {
			if !k[strings.ToLower(c)] {
				out = append(out, c)
			}
		}
		if len(out) == 0 {
			out = []string{""}
		}
		return out, nil
	}
	for _, m := range ms {
		switch op := m.GetOperation().(type) {
		case *spannerpb.Mutation_Insert:
			err = need("INSERT", op.Insert.GetTable(), op.Insert.GetColumns())
		case *spannerpb.Mutation_Update:
			var cols []string
			if cols, err = nonKey(op.Update.GetTable(), op.Update.GetColumns()); err == nil {
				err = need("UPDATE", op.Update.GetTable(), cols)
			}
		case *spannerpb.Mutation_InsertOrUpdate:
			if err = need("INSERT", op.InsertOrUpdate.GetTable(), op.InsertOrUpdate.GetColumns()); err == nil {
				var cols []string
				if cols, err = nonKey(op.InsertOrUpdate.GetTable(), op.InsertOrUpdate.GetColumns()); err == nil {
					err = need("UPDATE", op.InsertOrUpdate.GetTable(), cols)
				}
			}
		case *spannerpb.Mutation_Replace:
			if err = need("INSERT", op.Replace.GetTable(), op.Replace.GetColumns()); err == nil {
				err = need("DELETE", op.Replace.GetTable(), nil)
			}
		case *spannerpb.Mutation_Delete_:
			err = need("DELETE", op.Delete.GetTable(), nil)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// keyColumns are a table's primary key columns, lower case.
func (s *Instances) keyColumns(ctx context.Context, session, table string, pg bool) (map[string]bool, error) {
	schema, name := splitSchema(table, pg)
	q := fmt.Sprintf("SELECT COLUMN_NAME FROM INFORMATION_SCHEMA.INDEX_COLUMNS WHERE INDEX_NAME = 'PRIMARY_KEY' AND TABLE_SCHEMA = %s AND TABLE_NAME = %s",
		sqlString(schema, false), sqlString(name, false))
	if pg {
		if schema == "" {
			schema = "public"
		}
		q = fmt.Sprintf("SELECT column_name FROM information_schema.index_columns WHERE index_name = 'PRIMARY_KEY' AND table_schema = %s AND table_name = %s",
			sqlString(schema, true), sqlString(name, true))
	}
	rows, err := s.infoRows(ctx, session, q)
	if err != nil {
		return nil, err
	}
	out := map[string]bool{}
	for _, r := range rows {
		if len(r) > 0 {
			out[strings.ToLower(r[0])] = true
		}
	}
	return out, nil
}
