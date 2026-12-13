package spannerfront

import (
	"context"
	"regexp"
	"strings"

	"cloud.google.com/go/longrunning/autogen/longrunningpb"
	"cloud.google.com/go/spanner/admin/database/apiv1/databasepb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/cloudburrow/cloudburrow/internal/orgpolicy"
)

// Database roles and the database operations (#1498).
//
// The emulator accepts CREATE ROLE, DROP ROLE, GRANT and REVOKE and keeps
// none of them (measured: GetDatabaseDdl omits them). Since CloudBurrow's
// emulator patch 0005 (#2343) it accepts them in a PostgreSQL-dialect
// database too, which Google documents (CREATE ROLE, GRANT, REVOKE in the
// PostgreSQL data definition language). The front passes CreateDatabase and
// UpdateDatabaseDdl to the emulator and keeps, per database, the role
// statements the emulator accepted: GetDatabaseDdl answers with them after
// the emulator's own, as Google's does, ListDatabaseRoles lists the roles
// with Google's system roles, and a backup carries them. The front
// enforces them on the sessions created with a role (fgac.go, #2343).
//
// The privileges are kept as Google describes them: a REVOKE takes back
// what a GRANT gave, so a GRANT whose privileges were all revoked is no
// longer in the DDL, nor the REVOKE that emptied it; "You can't drop a
// database role if it has any privileges granted to it", and "Dropping a
// role automatically revokes its membership in other roles" (DROP ROLE).
//
// The two calls' operations, which the emulator answers by name alone, are
// kept by name for ListDatabaseOperations.

var (
	roleStmt   = regexp.MustCompile(`(?is)^\s*(CREATE|DROP)\s+ROLE\s+([` + "`" + `"]?)(\w+)([` + "`" + `"]?)\s*$`)
	grantStmt  = regexp.MustCompile(`(?is)^\s*(GRANT|REVOKE)\s`)
	systemRole = []string{"public", "spanner_info_reader", "spanner_sys_reader"}
	// privilegeGrant is GRANT privileges ON objects TO grantees (REVOKE ...
	// FROM); membershipGrant is GRANT [ROLE] roles TO [ROLE] grantees.
	privilegeGrant  = regexp.MustCompile(`(?is)^\s*(GRANT|REVOKE)\s+(.*?)\s+ON\s+(.*)\s+(?:TO|FROM)\s+(.*?)\s*;?\s*$`)
	membershipGrant = regexp.MustCompile(`(?is)^\s*(GRANT|REVOKE)\s+(.*)\s+(?:TO|FROM)\s+(.*?)\s*;?\s*$`)
	// objectKind is the kind of object a privilege is on, which the
	// object list starts with.
	objectKind = regexp.MustCompile(`(?is)^\s*(ALL\s+(?:TABLES|VIEWS|SEQUENCES|FUNCTIONS|ROUTINES|CHANGE\s+STREAMS)\s+IN\s+SCHEMA|TABLE\s+FUNCTION|CHANGE\s+STREAM|TABLE|VIEW|SEQUENCE|SCHEMA|FUNCTION|ROUTINE|MODEL)\s+`)
	spaces     = regexp.MustCompile(`\s+`)
)

// roleIdent is a role or object name as the database keeps it: quotes are
// removed, and PostgreSQL folds an unquoted name to lower case.
func roleIdent(name string, pg bool) string {
	name = strings.TrimSpace(name)
	if len(name) >= 2 && (name[0] == '"' || name[0] == '`') && name[len(name)-1] == name[0] {
		return name[1 : len(name)-1]
	}
	if pg {
		return strings.ToLower(name)
	}
	return name
}

// splitCommas splits s at the commas outside parentheses.
func splitCommas(s string) []string {
	var out []string
	depth, from := 0, 0
	for i, c := range s {
		switch c {
		case '(':
			depth++
		case ')':
			depth--
		case ',':
			if depth == 0 {
				out = append(out, strings.TrimSpace(s[from:i]))
				from = i + 1
			}
		}
	}
	return append(out, strings.TrimSpace(s[from:]))
}

// grantees are the roles a GRANT's TO (a REVOKE's FROM) list names.
func grantees(list string, pg bool) []string {
	var out []string
	for _, g := range splitCommas(list) {
		g = regexp.MustCompile(`(?i)^(ROLE|GROUP)\s+`).ReplaceAllString(g, "")
		if g != "" {
			out = append(out, roleIdent(g, pg))
		}
	}
	return out
}

// grantFacts are the privileges (privilege|kind:object|grantee) or
// memberships (member:role|grantee) a GRANT or REVOKE statement names, its
// grantees, and whether it is a GRANT.
func grantFacts(st string, pg bool) (facts []string, to []string, grant bool, ok bool) {
	if m := privilegeGrant.FindStringSubmatch(st); m != nil {
		kind := ""
		objs := m[3]
		if k := objectKind.FindStringSubmatch(objs); k != nil {
			kind = strings.ToUpper(spaces.ReplaceAllString(k[1], " "))
			objs = objs[len(k[0]):]
		}
		if kind == "" || kind == "VIEW" {
			kind = "TABLE"
		}
		to = grantees(m[4], pg)
		for _, priv := range splitCommas(m[2]) {
			// a column list's privilege is one per column, so that a
			// REVOKE of some columns keeps the others (fgac.go, #2343)
			var privs []string
			if name, cols, ok := strings.Cut(priv, "("); ok {
				name = strings.ToUpper(strings.TrimSpace(name))
				for _, c := range splitCommas(strings.TrimSuffix(strings.TrimSpace(cols), ")")) {
					if c != "" {
						privs = append(privs, name+"("+roleIdent(c, pg)+")")
					}
				}
			} else {
				privs = []string{strings.ToUpper(spaces.ReplaceAllString(priv, ""))}
			}
			for _, priv := range privs {
				for _, obj := range splitCommas(objs) {
					for _, g := range to {
						facts = append(facts, priv+"|"+kind+":"+roleIdent(obj, pg)+"|"+g)
					}
				}
			}
		}
		return facts, to, strings.EqualFold(m[1], "GRANT"), true
	}
	if m := membershipGrant.FindStringSubmatch(st); m != nil {
		to = grantees(m[3], pg)
		for _, r := range grantees(m[2], pg) {
			for _, g := range to {
				facts = append(facts, "member:"+r+"|"+g)
			}
		}
		return facts, to, strings.EqualFold(m[1], "GRANT"), true
	}
	return nil, nil, false, false
}

// normalRole is a CREATE or DROP ROLE statement with its role's name as the
// database keeps it (PostgreSQL folds an unquoted name to lower case), and
// the name.
func normalRole(st string, pg bool) (string, string) {
	m := roleStmt.FindStringSubmatch(st)
	if m == nil {
		return st, ""
	}
	if pg && m[2] == "" {
		name := strings.ToLower(m[3])
		return strings.ToUpper(m[1]) + " ROLE " + name, name
	}
	return st, m[3]
}

// applyRoles is stmts, role statements, applied to kept: the statements
// kept after them, or the refusal of a DROP ROLE whose role still has
// privileges.
func applyRoles(kept, stmts []string, pg bool) ([]string, error) {
	kept = append([]string(nil), kept...)
	for _, st := range stmts {
		st = strings.TrimSpace(st)
		if roleStmt.MatchString(st) {
			norm, role := normalRole(st, pg)
			if strings.EqualFold(roleStmt.FindStringSubmatch(st)[1], "CREATE") {
				kept = append(kept, norm)
				continue
			}
			// DROP ROLE: refused while the role has privileges; its CREATE
			// and its memberships go.
			for fact := range liveFacts(kept, pg) {
				if !strings.HasPrefix(fact, "member:") && strings.HasSuffix(fact, "|"+role) {
					// UNVERIFIED (re-read 2026-11-30,
					// https://docs.cloud.google.com/spanner/docs/configure-fgac):
					// Google documents the refusal, not its code or message.
					return nil, status.Errorf(codes.FailedPrecondition,
						"Role %s can't be dropped because it has privileges granted to it. Revoke them first.", role)
				}
			}
			var out []string
			for _, old := range kept {
				if _, r := normalRole(old, pg); r == role && roleStmt.MatchString(old) {
					continue
				}
				if facts, _, _, ok := grantFacts(old, pg); ok && len(facts) > 0 && strings.HasPrefix(facts[0], "member:") {
					mentions := false
					for _, f := range facts {
						if strings.HasPrefix(f, "member:"+role+"|") || strings.HasSuffix(f, "|"+role) {
							mentions = true
						}
					}
					if mentions {
						continue
					}
				}
				out = append(out, old)
			}
			kept = out
			continue
		}
		if grantStmt.MatchString(st) {
			kept = append(kept, st)
		}
	}
	return pruneRevoked(kept, pg), nil
}

// liveFacts are the privileges and memberships kept grants give.
func liveFacts(kept []string, pg bool) map[string]bool {
	live := map[string]bool{}
	for _, st := range kept {
		facts, _, grant, ok := grantFacts(st, pg)
		if !ok {
			continue
		}
		for _, f := range facts {
			if grant {
				live[f] = true
			} else {
				delete(live, f)
			}
		}
	}
	return live
}

// pruneRevoked drops from kept each GRANT none of whose privileges is left
// and each REVOKE that revoked only from those.
func pruneRevoked(kept []string, pg bool) []string {
	live := liveFacts(kept, pg)
	shown := map[string]bool{} // facts of the GRANTs kept
	keep := make([]bool, len(kept))
	for i, st := range kept {
		facts, _, grant, ok := grantFacts(st, pg)
		if !ok || !grantStmt.MatchString(st) {
			keep[i] = true
			continue
		}
		if grant {
			for _, f := range facts {
				if live[f] {
					keep[i] = true
				}
			}
			if keep[i] {
				for _, f := range facts {
					shown[f] = true
				}
			}
		}
	}
	for i, st := range kept {
		facts, _, grant, ok := grantFacts(st, pg)
		if !ok || grant || !grantStmt.MatchString(st) {
			continue
		}
		for _, f := range facts {
			if shown[f] {
				keep[i] = true
			}
		}
	}
	var out []string
	for i, st := range kept {
		if keep[i] {
			out = append(out, st)
		}
	}
	return out
}

// checkRoles refuses stmts if a role statement in them breaks one of
// Google's rules (rolerules2343.go) or a DROP ROLE in them is refused.
func (s *Instances) checkRoles(database string, stmts []string, pg bool) error {
	if err := checkRoleRules(s.roleDDL(database), stmts, pg); err != nil {
		return err
	}
	_, err := applyRoles(s.roleDDL(database), stmts, pg)
	return err
}

// trackRoles keeps the role statements of stmts, which the emulator
// accepted for database.
func (s *Instances) trackRoles(database string, stmts []string, pg bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if kept, err := applyRoles(s.roleStmts[database], stmts, pg); err == nil {
		s.roleStmts[database] = kept
	}
}

// isPG is whether database is a PostgreSQL-dialect database.
func (s *Instances) isPG(ctx context.Context, database string) bool {
	db, err := s.emuDB.GetDatabase(ctx, &databasepb.GetDatabaseRequest{Name: database})
	return err == nil && db.GetDatabaseDialect() == databasepb.DatabaseDialect_POSTGRESQL
}

// roleDDL is database's role statements, in the order they were run.
func (s *Instances) roleDDL(database string) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.roleStmts[database]...)
}

func (s *Instances) dropRoles(database string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for name := range s.roleStmts {
		if name == database || strings.HasPrefix(name, database+"/") {
			delete(s.roleStmts, name)
		}
	}
	for name := range s.sessionRoles {
		if strings.HasPrefix(name, database+"/") {
			delete(s.sessionRoles, name)
		}
	}
	s.dropOptimizer(database)
	s.stats.drop(database)
	s.forgetSchema(database)
	s.dropLeasesLocked(database)
}

// roles are database's roles: Google's system roles and those created.
func (s *Instances) roles(database string) map[string]bool {
	out := map[string]bool{}
	for _, r := range systemRole {
		out[r] = true
	}
	for _, st := range s.roleDDL(database) {
		if m := roleStmt.FindStringSubmatch(st); m != nil {
			out[m[3]] = true
		}
	}
	return out
}

// flattenEach is expandSchemaGrantsEach's statements, in order.
func flattenEach(each [][]string) []string {
	var out []string
	for _, e := range each {
		out = append(out, e...)
	}
	return out
}

// gsqlForEmulatorIf is gsqlForEmulator in a GoogleSQL database, else nil.
func gsqlForEmulatorIf(gsql bool, stmts []string, each [][]string) []string {
	if !gsql {
		return nil
	}
	return gsqlForEmulator(stmts, each)
}

// hasPrivilegeGrant is whether stmts grant or revoke a privilege.
func hasPrivilegeGrant(stmts []string) bool {
	for _, st := range stmts {
		if privilegeGrant.MatchString(st) {
			return true
		}
	}
	return false
}

// createDatabaseRe is a CREATE DATABASE statement, and the database's ID.
var createDatabaseRe = regexp.MustCompile("(?is)^\\s*CREATE\\s+DATABASE\\s+[`\"]?([^`\"\\s]+)")

// columnPrivilege is a privilege's column list in a GRANT or REVOKE.
var columnPrivilege = regexp.MustCompile(`\s*\([^)]*\)`)

// forEmulator are stmts as the emulator takes them: Google's emulator
// refuses a GoogleSQL GRANT or REVOKE with a column list ("Emulator does
// not yet support column level access controls"), which Google serves
// (#2343), so the emulator is given the statement on the whole table (it
// keeps no grant: roles.go keeps the statement as written, and fgac.go
// enforces the columns). nil when no statement changes.
func forEmulator(stmts []string, pg bool) []string {
	if pg {
		return nil
	}
	var out []string
	for i, st := range stmts {
		m := privilegeGrant.FindStringSubmatch(st)
		if m == nil || !strings.Contains(m[2], "(") {
			continue
		}
		if out == nil {
			out = append([]string(nil), stmts...)
		}
		seen := map[string]bool{}
		var privs []string
		for _, p := range splitCommas(columnPrivilege.ReplaceAllString(m[2], "")) {
			if k := strings.ToUpper(strings.TrimSpace(p)); !seen[k] {
				seen[k] = true
				privs = append(privs, strings.TrimSpace(p))
			}
		}
		out[i] = m[1] + " " + strings.Join(privs, ", ") + " ON " + m[3] + map[bool]string{true: " TO ", false: " FROM "}[strings.EqualFold(m[1], "GRANT")] + m[4]
	}
	return out
}

func (d databases) CreateDatabase(ctx context.Context, req *databasepb.CreateDatabaseRequest) (*longrunningpb.Operation, error) {
	if err := d.s.checkEditionDDL("CreateDatabase", req.GetParent(), req.GetExtraStatements()); err != nil {
		return nil, err
	}
	if err := d.s.checkPlacementDDL(ctx, "CreateDatabase", req.GetParent(), req.GetExtraStatements()); err != nil {
		return nil, err
	}
	// geo-partitioning's limits and read_lease_regions (placements2346.go)
	if err := d.s.checkPlacementRules("CreateDatabase", req.GetParent(), nil, req.GetExtraStatements()); err != nil {
		return nil, err
	}
	if err := d.s.checkLeases(ctx, "CreateDatabase", req.GetParent(), req.GetExtraStatements()); err != nil {
		return nil, err
	}
	allExtra := req.GetExtraStatements()
	if fwd, leases := takeLeases(allExtra); leases != nil {
		req = proto.Clone(req).(*databasepb.CreateDatabaseRequest)
		req.ExtraStatements = fwd
		defer func() {
			if m := createDatabaseRe.FindStringSubmatch(req.GetCreateStatement()); m != nil {
				d.s.keepLeases(context.WithoutCancel(ctx), req.GetParent()+"/databases/"+m[1], leases, nil)
			}
		}()
	}
	if m := createDatabaseRe.FindStringSubmatch(req.GetCreateStatement()); m != nil {
		db := &databasepb.Database{Name: req.GetParent() + "/databases/" + m[1]}
		if customViolation(ctx, db.GetName(), orgpolicy.TypeSpannerDatabase, orgpolicy.MethodCreate, db) != nil {
			return nil, status.Error(codes.PermissionDenied, databaseDenied)
		}
	}
	// A customer-managed key (cmek.go, #1950) is checked and wraps the
	// database's data key before the emulator creates it; the emulator is
	// not given the config.
	var record *dbKey
	if c := req.GetEncryptionConfig(); c != nil {
		m := createDatabaseRe.FindStringSubmatch(req.GetCreateStatement())
		if m == nil {
			return nil, status.Error(codes.InvalidArgument, "Invalid CreateDatabase request: create_statement must be CREATE DATABASE.")
		}
		keys, err := keyNames("CreateDatabase", c.GetKmsKeyName(), c.GetKmsKeyNames())
		if err != nil {
			return nil, err
		}
		if err := d.s.checkKeyLocations(ctx, "CreateDatabase", req.GetParent(), keys); err != nil {
			return nil, err
		}
		if record, err = d.s.databaseKeyRecord(ctx, "CreateDatabase", req.GetParent()+"/databases/"+m[1], keys); err != nil {
			return nil, err
		}
		req = proto.Clone(req).(*databasepb.CreateDatabaseRequest)
		req.EncryptionConfig = nil
	}
	// optimizer options and statistics statements among the extra
	// statements (optimizer2369.go) are the front's
	var optActs [][]optDDL
	if hasOptimizerDDL(req.GetExtraStatements()) {
		fwd, _, acts, err := splitDDL(req.GetExtraStatements(), req.GetDatabaseDialect() == databasepb.DatabaseDialect_POSTGRESQL)
		if err != nil {
			return nil, err
		}
		optActs = acts
		req = proto.Clone(req).(*databasepb.CreateDatabaseRequest)
		req.ExtraStatements = fwd
	}
	// Google's rules for the role statements among the extra statements
	// (rolerules2343.go): the database is new, so it has no role yet
	if err := checkRoleRules(nil, req.GetExtraStatements(), req.GetDatabaseDialect() == databasepb.DatabaseDialect_POSTGRESQL); err != nil {
		return nil, err
	}
	if _, err := applyRoles(nil, req.GetExtraStatements(), req.GetDatabaseDialect() == databasepb.DatabaseDialect_POSTGRESQL); err != nil {
		return nil, err
	}
	if err := checkRoleObjects(nil, req.GetExtraStatements(), req.GetDatabaseDialect() == databasepb.DatabaseDialect_POSTGRESQL); err != nil {
		return nil, err
	}
	// ON ALL ... IN SCHEMA is one-time, and every object a GRANT names
	// exists (fgacgaps2694.go): the database is new, with only what its
	// extra statements create
	pgDB := req.GetDatabaseDialect() == databasepb.DatabaseDialect_POSTGRESQL
	each, err := expandSchemaGrantsEach(newRoleCatalog(pgDB), req.GetExtraStatements(), pgDB)
	if err != nil {
		return nil, err
	}
	asWritten := flattenEach(each)
	if fwd := gsqlForEmulatorIf(!pgDB, req.GetExtraStatements(), each); fwd != nil {
		req = proto.Clone(req).(*databasepb.CreateDatabaseRequest)
		req.ExtraStatements = fwd
	}
	if fwd := forEmulator(req.GetExtraStatements(), req.GetDatabaseDialect() == databasepb.DatabaseDialect_POSTGRESQL); fwd != nil {
		req = proto.Clone(req).(*databasepb.CreateDatabaseRequest)
		req.ExtraStatements = fwd
	}
	op, err := d.s.emuDB.CreateDatabase(ctx, req)
	if err != nil {
		return nil, err
	}
	if record != nil && op.GetError() == nil {
		m := createDatabaseRe.FindStringSubmatch(req.GetCreateStatement())
		d.s.mu.Lock()
		d.s.dbKeys[req.GetParent()+"/databases/"+m[1]] = record
		d.s.mu.Unlock()
	}
	d.s.trackEmuOp(op.GetName())
	if m := createDatabaseRe.FindStringSubmatch(req.GetCreateStatement()); m != nil {
		d.s.dropRoles(req.GetParent() + "/databases/" + m[1])
		d.s.trackRoles(req.GetParent()+"/databases/"+m[1], asWritten, req.GetDatabaseDialect() == databasepb.DatabaseDialect_POSTGRESQL)
		// AUTOMATIC's default backup schedule (editions.go, #1949).
		if op.GetError() == nil {
			name := req.GetParent() + "/databases/" + m[1]
			d.s.addDefaultSchedule(name)
			d.s.newOptimizer(name)
			if optActs != nil {
				o, err := d.s.applyOptimizerDDL(name, req.GetDatabaseDialect() == databasepb.DatabaseDialect_POSTGRESQL, optActs, d.s.now(), false)
				if err != nil {
					_, _ = d.s.emuDB.DropDatabase(context.WithoutCancel(ctx), &databasepb.DropDatabaseRequest{Database: name})
					d.s.dropRoles(name)
					return nil, err
				}
				d.s.mu.Lock()
				d.s.optimizers[name] = o
				d.s.mu.Unlock()
			}
		}
	}
	return op, nil
}

func (d databases) UpdateDatabaseDdl(ctx context.Context, req *databasepb.UpdateDatabaseDdlRequest) (*longrunningpb.Operation, error) {
	if m := databaseNameRe.FindStringSubmatch(req.GetDatabase()); m != nil {
		if err := d.s.checkEditionDDL("UpdateDatabaseDdl", m[1], req.GetStatements()); err != nil {
			return nil, err
		}
		if err := d.s.checkPlacementDDL(ctx, "UpdateDatabaseDdl", m[1], req.GetStatements()); err != nil {
			return nil, err
		}
		// geo-partitioning's limits and read_lease_regions (placements2346.go)
		if placementRelevant(req.GetStatements()) {
			existing, err := d.s.emuDB.GetDatabaseDdl(ctx, &databasepb.GetDatabaseDdlRequest{Database: req.GetDatabase()})
			if err != nil {
				return nil, err
			}
			if err := d.s.checkPlacementRules("UpdateDatabaseDdl", req.GetDatabase(), existing.GetStatements(), req.GetStatements()); err != nil {
				return nil, err
			}
			if err := d.s.checkLeases(ctx, "UpdateDatabaseDdl", m[1], req.GetStatements()); err != nil {
				return nil, err
			}
		}
	}
	d.s.placementTables.forget(req.GetDatabase())
	defer d.s.placementTables.forget(req.GetDatabase())
	all := req.GetStatements()
	if fwd, leases := takeLeases(all); leases != nil || hasDropPlacement(all) {
		if leases != nil {
			req = proto.Clone(req).(*databasepb.UpdateDatabaseDdlRequest)
			req.Statements = fwd
		}
		defer func() { d.s.keepLeases(context.WithoutCancel(ctx), req.GetDatabase(), leases, all) }()
	}
	pg := d.s.isPG(ctx, req.GetDatabase())
	if err := d.s.checkRoles(req.GetDatabase(), req.GetStatements(), pg); err != nil {
		return nil, err
	}
	if err := d.s.checkGrantObjects(ctx, req.GetDatabase(), req.GetStatements(), pg); err != nil {
		return nil, err
	}
	asWritten := req.GetStatements()
	if hasPrivilegeGrant(asWritten) {
		// ON ALL ... IN SCHEMA is one-time, and every object a GRANT names
		// exists (fgacgaps2694.go)
		each, err := expandSchemaGrantsEach(d.s.loadRoleCatalog(ctx, req.GetDatabase(), pg), asWritten, pg)
		if err != nil {
			return nil, err
		}
		asWritten = flattenEach(each)
		if fwd := gsqlForEmulatorIf(!pg, req.GetStatements(), each); fwd != nil {
			req = proto.Clone(req).(*databasepb.UpdateDatabaseDdlRequest)
			req.Statements = fwd
		}
	}
	if fwd := forEmulator(req.GetStatements(), pg); fwd != nil {
		req = proto.Clone(req).(*databasepb.UpdateDatabaseDdlRequest)
		req.Statements = fwd
	}
	// optimizer options and statistics statements (optimizer2369.go)
	if hasOptimizerDDL(req.GetStatements()) {
		if op, handled, err := d.updateOptimizerDDL(ctx, req); handled {
			return op, err
		}
	}
	op, err := d.s.emuDB.UpdateDatabaseDdl(ctx, req)
	if err != nil {
		return nil, err
	}
	// the schema the statistics name read columns by (sysstatsrecord2388.go)
	d.s.forgetSchema(req.GetDatabase())
	d.s.trackEmuOp(op.GetName())
	if op.GetError() == nil {
		d.s.trackRoles(req.GetDatabase(), asWritten, pg)
	}
	return op, nil
}

func (d databases) GetDatabaseDdl(ctx context.Context, req *databasepb.GetDatabaseDdlRequest) (*databasepb.GetDatabaseDdlResponse, error) {
	resp, err := d.s.emuDB.GetDatabaseDdl(ctx, req)
	if err != nil {
		return nil, err
	}
	if o := d.s.optimizerOf(req.GetDatabase(), false); o != nil && (o.Version != 0 || o.Package != "") {
		resp.Statements = optimizerDDL(req.GetDatabase(), d.s.isPGDatabase(ctx, req.GetDatabase()), o, resp.Statements)
	}
	resp.Statements = d.s.withLeases(req.GetDatabase(), d.s.isPGDatabase(ctx, req.GetDatabase()), resp.Statements)
	roles := d.s.roleDDL(req.GetDatabase())
	if len(roles) > 0 {
		// the privileges as they are, in the database's dialect
		// (pgroles2343.go; GoogleSQL's since #2694)
		if d.s.isPGDatabase(ctx, req.GetDatabase()) {
			roles = pgRoleDDL(roles)
		} else {
			var views map[string]string
			if sc := d.s.schemaOf(ctx, req.GetDatabase()); sc != nil {
				views = sc.views
			}
			roles = roleDDLAsItStands(roles, false, func(o string) bool { _, ok := views[strings.ToLower(o)]; return ok })
		}
	}
	resp.Statements = append(resp.Statements, roles...)
	return resp, nil
}

func (d databases) ListDatabaseRoles(ctx context.Context, req *databasepb.ListDatabaseRolesRequest) (*databasepb.ListDatabaseRolesResponse, error) {
	if _, err := d.s.emuDB.GetDatabase(ctx, &databasepb.GetDatabaseRequest{Name: req.GetParent()}); err != nil {
		return nil, err
	}
	byName := map[string]bool{}
	for r := range d.s.roles(req.GetParent()) {
		byName[req.GetParent()+"/databaseRoles/"+r] = true
	}
	page, next, err := pageOf("roles:"+req.GetParent(), byName, req.GetPageToken(), req.GetPageSize())
	if err != nil {
		return nil, err
	}
	resp := &databasepb.ListDatabaseRolesResponse{NextPageToken: next}
	for _, n := range page {
		resp.DatabaseRoles = append(resp.DatabaseRoles, &databasepb.DatabaseRole{Name: n})
	}
	return resp, nil
}

// roleExists checks that the database role named name exists.
func (s *Instances) roleExists(ctx context.Context, name string) error {
	i := strings.Index(name, "/databaseRoles/")
	db, role := name[:i], name[i+len("/databaseRoles/"):]
	if _, err := s.emuDB.GetDatabase(ctx, &databasepb.GetDatabaseRequest{Name: db}); err != nil {
		return err
	}
	if !s.roles(db)[role] {
		return status.Errorf(codes.NotFound, "Database role not found: %s", name)
	}
	return nil
}
