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
// none of them (measured: GetDatabaseDdl omits them). The front passes
// CreateDatabase and UpdateDatabaseDdl to the emulator and keeps, per
// database, the role statements the emulator accepted: GetDatabaseDdl
// answers with them after the emulator's own, as Google's does,
// ListDatabaseRoles lists the roles with Google's system roles, and a backup
// carries them. Roles are not enforced, as the emulator does not enforce
// fine-grained access control (ADR-0006).
//
// The two calls' operations, which the emulator answers by name alone, are
// kept by name for ListDatabaseOperations.

var (
	roleStmt   = regexp.MustCompile(`(?is)^\s*(CREATE|DROP)\s+ROLE\s+([` + "`" + `"]?)(\w+)([` + "`" + `"]?)\s*$`)
	grantStmt  = regexp.MustCompile(`(?is)^\s*(GRANT|REVOKE)\s`)
	systemRole = []string{"public", "spanner_info_reader", "spanner_sys_reader"}
)

// trackRoles keeps the role statements of stmts, which the emulator
// accepted for database.
func (s *Instances) trackRoles(database string, stmts []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, st := range stmts {
		st = strings.TrimSpace(st)
		if m := roleStmt.FindStringSubmatch(st); m != nil {
			role := m[3]
			if strings.EqualFold(m[1], "CREATE") {
				s.roleStmts[database] = append(s.roleStmts[database], st)
				continue
			}
			// DROP ROLE: forget the role's CREATE and its grants.
			var kept []string
			for _, old := range s.roleStmts[database] {
				if c := roleStmt.FindStringSubmatch(old); c != nil && c[3] == role {
					continue
				}
				if grantStmt.MatchString(old) && regexp.MustCompile(`(?i)\bROLE\s+[`+"`"+`"]?`+regexp.QuoteMeta(role)+`\b`).MatchString(old) {
					continue
				}
				kept = append(kept, old)
			}
			s.roleStmts[database] = kept
			continue
		}
		if grantStmt.MatchString(st) {
			s.roleStmts[database] = append(s.roleStmts[database], st)
		}
	}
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
	s.dropOptimizer(database)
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

// createDatabaseRe is a CREATE DATABASE statement, and the database's ID.
var createDatabaseRe = regexp.MustCompile("(?is)^\\s*CREATE\\s+DATABASE\\s+[`\"]?([^`\"\\s]+)")

func (d databases) CreateDatabase(ctx context.Context, req *databasepb.CreateDatabaseRequest) (*longrunningpb.Operation, error) {
	if err := d.s.checkEditionDDL("CreateDatabase", req.GetParent(), req.GetExtraStatements()); err != nil {
		return nil, err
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
		d.s.trackRoles(req.GetParent()+"/databases/"+m[1], req.GetExtraStatements())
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
	d.s.trackEmuOp(op.GetName())
	if op.GetError() == nil {
		d.s.trackRoles(req.GetDatabase(), req.GetStatements())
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
	resp.Statements = append(resp.Statements, d.s.roleDDL(req.GetDatabase())...)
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
