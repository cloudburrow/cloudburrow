package datastream

import (
	"context"
	"strings"
	"time"

	pb "cloud.google.com/go/datastream/apiv1/datastreampb"
	longrunningpb "cloud.google.com/go/longrunning/autogen/longrunningpb"
	"google.golang.org/protobuf/proto"

	"github.com/cloudburrow/cloudburrow/internal/apierror"
)

// profileKind is a profile's type, by its oneof.
func profileKind(p *pb.ConnectionProfile) string {
	switch {
	case p.GetMysqlProfile() != nil:
		return "mysql"
	case p.GetPostgresqlProfile() != nil:
		return "postgresql"
	case p.GetGcsProfile() != nil:
		return "gcs"
	case p.GetBigqueryProfile() != nil:
		return "bigquery"
	case p.GetOracleProfile() != nil:
		return "oracle"
	case p.GetSqlServerProfile() != nil:
		return "sqlserver"
	case p.GetSalesforceProfile() != nil:
		return "salesforce"
	case p.GetMongodbProfile() != nil:
		return "mongodb"
	case p.GetSpannerProfile() != nil:
		return "spanner"
	}
	if p.GetProfile() != nil {
		return "other"
	}
	return ""
}

func isSourceProfile(p *pb.ConnectionProfile) bool {
	k := profileKind(p)
	return k == "mysql" || k == "postgresql"
}

// redact is a profile as the API answers it: passwords and private keys
// are input only.
func redact(p *pb.ConnectionProfile) *pb.ConnectionProfile {
	out := clone(p)
	if m := out.GetMysqlProfile(); m != nil {
		m.Password = ""
		if c := m.GetSslConfig(); c != nil {
			c.ClientKeySet, c.ClientCertificateSet, c.CaCertificateSet = c.GetClientKey() != "", c.GetClientCertificate() != "", c.GetCaCertificate() != ""
			c.ClientKey = ""
		}
	}
	if m := out.GetPostgresqlProfile(); m != nil {
		m.Password = ""
		if v := m.GetSslConfig().GetServerAndClientVerification(); v != nil {
			v.ClientKey = ""
		}
	}
	if f := out.GetForwardSshConnectivity(); f != nil {
		f.AuthenticationMethod = nil
	}
	return out
}

// checkProfile checks a profile's fields, as CreateConnectionProfile and
// UpdateConnectionProfile do.
func (s *Server) checkProfile(project, location string, p *pb.ConnectionProfile) error {
	switch profileKind(p) {
	case "":
		return apierror.InvalidArgument("connection_profile must set one of mysql_profile, postgresql_profile, gcs_profile or bigquery_profile")
	case "oracle", "sqlserver":
		return unimplemented("Oracle and SQL Server connection profiles",
			"their servers are licence-bound; they come as end-user opt-ins (#3040)")
	case "salesforce", "mongodb", "spanner", "other":
		return unimplemented(profileKind(p)+" connection profiles", "Datastream's MySQL and PostgreSQL sources are served (#3040)")
	case "mysql":
		m := p.GetMysqlProfile()
		if m.GetHostname() == "" {
			return apierror.InvalidArgument("mysql_profile.hostname is required")
		}
		if m.GetUsername() == "" {
			return apierror.InvalidArgument("mysql_profile.username is required")
		}
		if m.GetPort() < 0 || m.GetPort() > 65535 {
			return apierror.InvalidArgument("mysql_profile.port %d is not a port", m.GetPort())
		}
		if m.GetPassword() != "" && m.GetSecretManagerStoredPassword() != "" {
			return apierror.InvalidArgument("set either mysql_profile.password or mysql_profile.secret_manager_stored_password, not both")
		}
	case "postgresql":
		m := p.GetPostgresqlProfile()
		if m.GetHostname() == "" {
			return apierror.InvalidArgument("postgresql_profile.hostname is required")
		}
		if m.GetUsername() == "" {
			return apierror.InvalidArgument("postgresql_profile.username is required")
		}
		if m.GetDatabase() == "" {
			return apierror.InvalidArgument("postgresql_profile.database is required")
		}
		if m.GetPort() < 0 || m.GetPort() > 65535 {
			return apierror.InvalidArgument("postgresql_profile.port %d is not a port", m.GetPort())
		}
		if m.GetPassword() != "" && m.GetSecretManagerStoredPassword() != "" {
			return apierror.InvalidArgument("set either postgresql_profile.password or postgresql_profile.secret_manager_stored_password, not both")
		}
	case "gcs":
		if p.GetGcsProfile().GetBucket() == "" {
			return apierror.InvalidArgument("gcs_profile.bucket is required")
		}
	}
	if !isSourceProfile(p) && p.GetConnectivity() != nil {
		return apierror.InvalidArgument("a %s connection profile takes no connectivity", profileKind(p))
	}
	if pc := p.GetPrivateConnectivity(); pc != nil {
		m := privateRE.FindStringSubmatch(pc.GetPrivateConnection())
		if m == nil {
			return apierror.InvalidArgument("private_connectivity.private_connection %q must be projects/{project}/locations/{location}/privateConnections/{id}", pc.GetPrivateConnection())
		}
		if m[2] != location {
			return apierror.InvalidArgument("the private connection %s is not in %s, the connection profile's location", pc.GetPrivateConnection(), location)
		}
		c, ok := s.privates[pc.GetPrivateConnection()]
		if !ok {
			return apierror.NotFound("Resource '%s' was not found", pc.GetPrivateConnection())
		}
		if c.GetState() != pb.PrivateConnection_CREATED {
			return failedPrecondition("the private connection %s is %s, not CREATED", pc.GetPrivateConnection(), c.GetState())
		}
	}
	return nil
}

// testProfile is a profile's connection test: a source is signed in to,
// a bucket read.
func (s *Server) testProfile(ctx context.Context, p *pb.ConnectionProfile) error {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	switch {
	case isSourceProfile(p):
		src, err := s.openSource(ctx, p)
		if err != nil {
			return err
		}
		src.close()
	case p.GetGcsProfile() != nil:
		if s.opts.Storage == nil {
			return failedPrecondition("Cloud Storage is not served by this instance")
		}
		if err := s.opts.Storage.Bucket(ctx, p.GetGcsProfile().GetBucket()); err != nil {
			return failedPrecondition("Datastream cannot read the bucket %s: %v", p.GetGcsProfile().GetBucket(), err)
		}
	case p.GetBigqueryProfile() != nil:
		if s.opts.BigQuery == nil {
			return failedPrecondition("BigQuery is not served by this instance")
		}
	}
	return nil
}

func (s *Server) CreateConnectionProfile(ctx context.Context, req *pb.CreateConnectionProfileRequest) (*longrunningpb.Operation, error) {
	project, location, err := checkParent("parent", req.GetParent())
	if err != nil {
		return nil, err
	}
	if err := checkID("connection_profile", req.GetConnectionProfileId()); err != nil {
		return nil, err
	}
	if err := checkRequestID(req.GetRequestId()); err != nil {
		return nil, err
	}
	if req.GetConnectionProfile() == nil {
		return nil, apierror.InvalidArgument("connection_profile is required")
	}
	name := req.GetParent() + "/connectionProfiles/" + req.GetConnectionProfileId()
	p := clone(req.GetConnectionProfile())
	p.Name = name
	s.mu.Lock()
	if op, ok := s.replay(req.GetRequestId()); ok {
		s.mu.Unlock()
		return op, nil
	}
	if _, ok := s.profiles[name]; ok {
		s.mu.Unlock()
		return nil, apierror.AlreadyExists("Resource '%s' already exists", name)
	}
	err = s.checkProfile(project, location, p)
	s.mu.Unlock()
	if err != nil {
		return nil, err
	}
	if !req.GetForce() {
		if err := s.testProfile(ctx, p); err != nil {
			return nil, err
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if req.GetValidateOnly() {
		return s.done(req.GetParent(), "create", name, "", redact(p), nil)
	}
	if _, ok := s.profiles[name]; ok {
		return nil, apierror.AlreadyExists("Resource '%s' already exists", name)
	}
	now := ts(s.now())
	p.CreateTime, p.UpdateTime = now, now
	s.profiles[name] = p
	return s.done(req.GetParent(), "create", name, req.GetRequestId(), redact(p), nil)
}

func (s *Server) GetConnectionProfile(_ context.Context, req *pb.GetConnectionProfileRequest) (*pb.ConnectionProfile, error) {
	if profileRE.FindStringSubmatch(req.GetName()) == nil {
		return nil, apierror.InvalidArgument("name %q must be projects/{project}/locations/{location}/connectionProfiles/{id}", req.GetName())
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	p, ok := s.profiles[req.GetName()]
	if !ok {
		return nil, apierror.NotFound("Resource '%s' was not found", req.GetName())
	}
	return redact(p), nil
}

// pageSize is a list's page size: 50 by default, at most 1000.
func pageSize(n int32) int32 {
	switch {
	case n <= 0:
		return 50
	case n > 1000:
		return 1000
	}
	return n
}

func (s *Server) ListConnectionProfiles(_ context.Context, req *pb.ListConnectionProfilesRequest) (*pb.ListConnectionProfilesResponse, error) {
	if _, _, err := checkParent("parent", req.GetParent()); err != nil {
		return nil, err
	}
	s.mu.Lock()
	var all []*pb.ConnectionProfile
	for _, k := range sortedKeys(s.profiles, req.GetParent()+"/connectionProfiles/") {
		all = append(all, redact(s.profiles[k]))
	}
	s.mu.Unlock()
	out, next, err := listPage("datastream-profiles:"+req.GetParent(), req.GetFilter(), req.GetOrderBy(), all, req.GetPageToken(), pageSize(req.GetPageSize()))
	if err != nil {
		return nil, err
	}
	return &pb.ListConnectionProfilesResponse{ConnectionProfiles: out, NextPageToken: next}, nil
}

// profileFields are the update_mask paths UpdateConnectionProfile takes,
// with their sub-fields.
var profileFields = []string{"display_name", "labels", "mysql_profile", "postgresql_profile", "gcs_profile", "bigquery_profile",
	"static_service_ip_connectivity", "forward_ssh_connectivity", "private_connectivity"}

func (s *Server) UpdateConnectionProfile(ctx context.Context, req *pb.UpdateConnectionProfileRequest) (*longrunningpb.Operation, error) {
	in := req.GetConnectionProfile()
	m := profileRE.FindStringSubmatch(in.GetName())
	if m == nil {
		return nil, apierror.InvalidArgument("connection_profile.name %q must be projects/{project}/locations/{location}/connectionProfiles/{id}", in.GetName())
	}
	if err := checkRequestID(req.GetRequestId()); err != nil {
		return nil, err
	}
	s.mu.Lock()
	if op, ok := s.replay(req.GetRequestId()); ok {
		s.mu.Unlock()
		return op, nil
	}
	cur, ok := s.profiles[in.GetName()]
	if !ok {
		s.mu.Unlock()
		return nil, apierror.NotFound("Resource '%s' was not found", in.GetName())
	}
	next := clone(cur)
	paths := req.GetUpdateMask().GetPaths()
	if len(paths) == 0 {
		// No mask: every field the request sets.
		for _, f := range profileFields {
			if fieldSet(in, f) {
				paths = append(paths, f)
			}
		}
	}
	for _, p := range paths {
		if err := applyPath(next, in, p, profileFields); err != nil {
			s.mu.Unlock()
			return nil, err
		}
	}
	if profileKind(next) != profileKind(cur) {
		s.mu.Unlock()
		return nil, apierror.InvalidArgument("a connection profile's type cannot change")
	}
	// A password left out of a source profile's update is kept.
	keepSecrets(next, cur)
	err := s.checkProfile(m[1], m[2], next)
	s.mu.Unlock()
	if err != nil {
		return nil, err
	}
	if !req.GetForce() {
		if err := s.testProfile(ctx, next); err != nil {
			return nil, err
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if req.GetValidateOnly() {
		return s.done(parentOf(in.GetName()), "update", in.GetName(), "", redact(next), nil)
	}
	next.UpdateTime = ts(s.now())
	s.profiles[in.GetName()] = next
	return s.done(parentOf(in.GetName()), "update", in.GetName(), req.GetRequestId(), redact(next), nil)
}

func keepSecrets(next, cur *pb.ConnectionProfile) {
	if n, c := next.GetMysqlProfile(), cur.GetMysqlProfile(); n != nil && c != nil && n.GetPassword() == "" && n.GetSecretManagerStoredPassword() == "" {
		n.Password, n.SecretManagerStoredPassword = c.GetPassword(), c.GetSecretManagerStoredPassword()
	}
	if n, c := next.GetPostgresqlProfile(), cur.GetPostgresqlProfile(); n != nil && c != nil && n.GetPassword() == "" && n.GetSecretManagerStoredPassword() == "" {
		n.Password, n.SecretManagerStoredPassword = c.GetPassword(), c.GetSecretManagerStoredPassword()
	}
}

// parentOf is a resource's projects/P/locations/L.
func parentOf(name string) string {
	parts := strings.SplitN(name, "/", 5)
	if len(parts) < 4 {
		return name
	}
	return strings.Join(parts[:4], "/")
}

func (s *Server) DeleteConnectionProfile(_ context.Context, req *pb.DeleteConnectionProfileRequest) (*longrunningpb.Operation, error) {
	if profileRE.FindStringSubmatch(req.GetName()) == nil {
		return nil, apierror.InvalidArgument("name %q must be projects/{project}/locations/{location}/connectionProfiles/{id}", req.GetName())
	}
	if err := checkRequestID(req.GetRequestId()); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if op, ok := s.replay(req.GetRequestId()); ok {
		return op, nil
	}
	if _, ok := s.profiles[req.GetName()]; !ok {
		return nil, apierror.NotFound("Resource '%s' was not found", req.GetName())
	}
	for _, k := range sortedKeys(s.streams, "") {
		st := s.streams[k]
		if st.GetSourceConfig().GetSourceConnectionProfile() == req.GetName() || st.GetDestinationConfig().GetDestinationConnectionProfile() == req.GetName() {
			return nil, failedPrecondition("the connection profile %s is used by the stream %s; delete the stream first", req.GetName(), k)
		}
	}
	delete(s.profiles, req.GetName())
	return s.done(parentOf(req.GetName()), "delete", req.GetName(), req.GetRequestId(), nil, nil)
}

// DiscoverConnectionProfile reads a source's hierarchy: MySQL's
// databases, tables and columns, or PostgreSQL's schemas, tables and
// columns. Without an object, the current level is the databases or
// schemas; with one, the level below it. hierarchy_depth levels below the
// current one are filled in too, every level with full_hierarchy.
func (s *Server) DiscoverConnectionProfile(ctx context.Context, req *pb.DiscoverConnectionProfileRequest) (*pb.DiscoverConnectionProfileResponse, error) {
	project, location, err := checkParent("parent", req.GetParent())
	if err != nil {
		return nil, err
	}
	var p *pb.ConnectionProfile
	switch {
	case req.GetConnectionProfileName() != "":
		s.mu.Lock()
		cp, ok := s.profiles[req.GetConnectionProfileName()]
		s.mu.Unlock()
		if !ok {
			return nil, apierror.NotFound("Resource '%s' was not found", req.GetConnectionProfileName())
		}
		p = clone(cp)
	case req.GetConnectionProfile() != nil:
		p = clone(req.GetConnectionProfile())
		p.Name = req.GetParent() + "/connectionProfiles/discover"
		s.mu.Lock()
		err := s.checkProfile(project, location, p)
		s.mu.Unlock()
		if err != nil {
			return nil, err
		}
	default:
		return nil, apierror.InvalidArgument("connection_profile or connection_profile_name is required")
	}
	if !isSourceProfile(p) {
		return nil, apierror.InvalidArgument("only a source connection profile can be discovered")
	}
	depth := 0
	if req.GetFullHierarchy() {
		depth = 3
	} else if d, ok := req.GetHierarchy().(*pb.DiscoverConnectionProfileRequest_HierarchyDepth); ok {
		if d.HierarchyDepth < 0 {
			return nil, apierror.InvalidArgument("hierarchy_depth must not be negative")
		}
		depth = int(d.HierarchyDepth)
	}
	src, err := s.openSource(ctx, p)
	if err != nil {
		return nil, err
	}
	defer src.close()
	if p.GetMysqlProfile() != nil {
		r, err := discoverMySQL(ctx, src, req.GetMysqlRdbms(), depth)
		if err != nil {
			return nil, failedPrecondition("discover the source: %v", err)
		}
		return &pb.DiscoverConnectionProfileResponse{DataObject: &pb.DiscoverConnectionProfileResponse_MysqlRdbms{MysqlRdbms: r}}, nil
	}
	r, err := discoverPostgres(ctx, src, req.GetPostgresqlRdbms(), depth)
	if err != nil {
		return nil, failedPrecondition("discover the source: %v", err)
	}
	return &pb.DiscoverConnectionProfileResponse{DataObject: &pb.DiscoverConnectionProfileResponse_PostgresqlRdbms{PostgresqlRdbms: r}}, nil
}

// level is the hierarchy below a seed: 1 databases, 2 tables, 3 columns.
func discoverMySQL(ctx context.Context, src source, seed *pb.MysqlRdbms, depth int) (*pb.MysqlRdbms, error) {
	start, db, tbl := 1, "", ""
	if ds := seed.GetMysqlDatabases(); len(ds) > 0 {
		db, start = ds[0].GetDatabase(), 2
		if ts := ds[0].GetMysqlTables(); len(ts) > 0 {
			tbl, start = ts[0].GetTable(), 3
		}
	}
	last := min(start+depth, 3)
	out := &pb.MysqlRdbms{}
	if last == 1 {
		names, err := src.schemas(ctx)
		if err != nil {
			return nil, err
		}
		for _, n := range names {
			out.MysqlDatabases = append(out.MysqlDatabases, &pb.MysqlDatabase{Database: n})
		}
		return out, nil
	}
	var schemas []string
	if db != "" {
		schemas = []string{db}
	} else {
		var err error
		if schemas, err = src.schemas(ctx); err != nil {
			return nil, err
		}
	}
	tables, err := src.tables(ctx, schemas)
	if err != nil {
		return nil, err
	}
	byDB := map[string]*pb.MysqlDatabase{}
	for _, n := range schemas {
		d := &pb.MysqlDatabase{Database: n}
		byDB[n] = d
		out.MysqlDatabases = append(out.MysqlDatabases, d)
	}
	for _, t := range tables {
		if tbl != "" && t.Name != tbl {
			continue
		}
		mt := &pb.MysqlTable{Table: t.Name}
		if last == 3 {
			for _, c := range t.Columns {
				mt.MysqlColumns = append(mt.MysqlColumns, &pb.MysqlColumn{Column: c.Name, DataType: strings.ToUpper(c.Type), Length: c.Length,
					Collation: c.Collation, PrimaryKey: c.PK, Nullable: c.Nullable, OrdinalPosition: c.Ordinal, Precision: c.Precision, Scale: c.Scale})
			}
		}
		if d := byDB[t.Schema]; d != nil {
			d.MysqlTables = append(d.MysqlTables, mt)
		}
	}
	if tbl != "" && db != "" && len(byDB[db].GetMysqlTables()) == 0 {
		return nil, apierror.NotFound("the table %s.%s does not exist", db, tbl)
	}
	return out, nil
}

func discoverPostgres(ctx context.Context, src source, seed *pb.PostgresqlRdbms, depth int) (*pb.PostgresqlRdbms, error) {
	start, sch, tbl := 1, "", ""
	if ss := seed.GetPostgresqlSchemas(); len(ss) > 0 {
		sch, start = ss[0].GetSchema(), 2
		if ts := ss[0].GetPostgresqlTables(); len(ts) > 0 {
			tbl, start = ts[0].GetTable(), 3
		}
	}
	last := min(start+depth, 3)
	out := &pb.PostgresqlRdbms{}
	var schemas []string
	if sch != "" {
		schemas = []string{sch}
	} else {
		var err error
		if schemas, err = src.schemas(ctx); err != nil {
			return nil, err
		}
	}
	if last == 1 {
		for _, n := range schemas {
			out.PostgresqlSchemas = append(out.PostgresqlSchemas, &pb.PostgresqlSchema{Schema: n})
		}
		return out, nil
	}
	tables, err := src.tables(ctx, schemas)
	if err != nil {
		return nil, err
	}
	bySchema := map[string]*pb.PostgresqlSchema{}
	for _, n := range schemas {
		d := &pb.PostgresqlSchema{Schema: n}
		bySchema[n] = d
		out.PostgresqlSchemas = append(out.PostgresqlSchemas, d)
	}
	for _, t := range tables {
		if tbl != "" && t.Name != tbl {
			continue
		}
		pt := &pb.PostgresqlTable{Table: t.Name}
		if last == 3 {
			for _, c := range t.Columns {
				pt.PostgresqlColumns = append(pt.PostgresqlColumns, &pb.PostgresqlColumn{Column: c.Name, DataType: strings.ToUpper(c.Type),
					Length: c.Length, Precision: c.Precision, Scale: c.Scale, PrimaryKey: c.PK, Nullable: c.Nullable, OrdinalPosition: c.Ordinal})
			}
		}
		if d := bySchema[t.Schema]; d != nil {
			d.PostgresqlTables = append(d.PostgresqlTables, pt)
		}
	}
	if tbl != "" && sch != "" && len(bySchema[sch].GetPostgresqlTables()) == 0 {
		return nil, apierror.NotFound("the table %s.%s does not exist", sch, tbl)
	}
	return out, nil
}

// fieldSet is whether m sets its top-level field f (proto name).
func fieldSet(m proto.Message, f string) bool {
	r := m.ProtoReflect()
	fd := r.Descriptor().Fields().ByName(protoName(f))
	return fd != nil && r.Has(fd)
}
