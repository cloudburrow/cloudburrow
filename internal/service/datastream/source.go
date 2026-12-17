package datastream

import (
	"context"
	"fmt"
	"net"
	"strings"
	"time"

	pb "cloud.google.com/go/datastream/apiv1/datastreampb"

	"github.com/cloudburrow/cloudburrow/internal/apierror"
)

// column is one source column, as discovery and the engine read it.
type column struct {
	Name      string
	Type      string // the source's data type, lower case: int, varchar, numeric, timestamp with time zone
	Full      string // MySQL's COLUMN_TYPE (enum('a','b'), int unsigned)
	Length    int32
	Precision int32
	Scale     int32
	Collation string
	PK        bool
	Nullable  bool
	Ordinal   int32
}

// table is one source table.
type table struct {
	Schema  string // MySQL's database, PostgreSQL's schema
	Name    string
	Columns []column
	// All are every column of the source table, Columns those the
	// stream keeps; nil is Columns.
	All []column
}

func (t *table) all() []column {
	if t.All != nil {
		return t.All
	}
	return t.Columns
}

func (t *table) key() string { return t.Schema + "." + t.Name }

func (t *table) primaryKeys() []string {
	out := []string{}
	for _, c := range t.Columns {
		if c.PK {
			out = append(out, c.Name)
		}
	}
	return out
}

// change is one row event a source reads.
type change struct {
	table      *table
	readMethod string
	changeType string
	// values are the row's columns: nil, int64, uint64, float64, bool,
	// string, decimal (a number's text), []byte or time.Time.
	values     map[string]any
	sourceTime time.Time
	// meta is the source-specific source_metadata (log_file,
	// log_position; lsn, tx_id).
	meta     map[string]any
	sortKeys []any
	// position is the CDC position to resume from once this change is
	// written; "" for a backfill's rows.
	position string
}

// decimal is a NUMERIC/DECIMAL value's text, written as a number.
type decimal string

// source is a connection to a source database.
type source interface {
	// ping signs in.
	ping(ctx context.Context) error
	// tables are the source's tables with their columns; schemas narrows
	// them to those named (nil is every one).
	tables(ctx context.Context, schemas []string) ([]*table, error)
	// schemas are the source's databases (MySQL) or schemas (PostgreSQL).
	schemas(ctx context.Context) ([]string, error)
	// validate checks the source's configuration for CDC.
	validate(ctx context.Context, st *pb.Stream) []*pb.Validation
	// position is where CDC starts now.
	position(ctx context.Context) (string, error)
	// snapshot reads t's rows, the backfill, those where (an SQL WHERE
	// clause, a backfill's event filter) selects when it is set.
	snapshot(ctx context.Context, t *table, where string, emit func(change) error) error
	// stream reads changes from pos until ctx ends, calling emit for each;
	// lookup finds a table in the stream (refresh reads the source's
	// tables again first, after a schema change).
	stream(ctx context.Context, pos string, lookup func(schema, name string, refresh bool) *table, emit func(change) error) error
	// ack says changes up to pos are written (PostgreSQL advances its
	// slot).
	ack(ctx context.Context, pos string) error
	close()
}

// endpoint is a source profile's address and credentials.
type endpoint struct {
	project, location, private string
	host                       string
	port                       int
	user, password, database   string
}

// dialer is the server's Dial for e.
func (s *Server) dialer(e endpoint) func(ctx context.Context) (net.Conn, error) {
	return func(ctx context.Context) (net.Conn, error) {
		if s.opts.Dial == nil {
			var d net.Dialer
			return d.DialContext(ctx, "tcp", net.JoinHostPort(e.host, fmt.Sprint(e.port)))
		}
		return s.opts.Dial(ctx, e.project, e.location, e.private, e.host, e.port)
	}
}

// endpointOf is a source profile's endpoint, its secret read.
func (s *Server) endpointOf(ctx context.Context, p *pb.ConnectionProfile) (endpoint, error) {
	m := profileRE.FindStringSubmatch(p.GetName())
	e := endpoint{}
	if m != nil {
		e.project, e.location = m[1], m[2]
	}
	e.private = p.GetPrivateConnectivity().GetPrivateConnection()
	secret := ""
	switch {
	case p.GetMysqlProfile() != nil:
		mp := p.GetMysqlProfile()
		e.host, e.port, e.user, e.password, secret = mp.GetHostname(), int(mp.GetPort()), mp.GetUsername(), mp.GetPassword(), mp.GetSecretManagerStoredPassword()
		if e.port == 0 {
			e.port = 3306
		}
	case p.GetPostgresqlProfile() != nil:
		pp := p.GetPostgresqlProfile()
		e.host, e.port, e.user, e.password, e.database, secret = pp.GetHostname(), int(pp.GetPort()), pp.GetUsername(), pp.GetPassword(),
			pp.GetDatabase(), pp.GetSecretManagerStoredPassword()
		if e.port == 0 {
			e.port = 5432
		}
	default:
		return e, apierror.InvalidArgument("connection profile %s is not a MySQL or PostgreSQL source", p.GetName())
	}
	if secret != "" {
		if s.opts.Secret == nil {
			return e, failedPrecondition("Secret Manager is not served by this instance, so the password %s cannot be read", secret)
		}
		pw, err := s.opts.Secret(ctx, secret)
		if err != nil {
			return e, failedPrecondition("the password's secret %s cannot be read: %v", secret, err)
		}
		e.password = pw
	}
	return e, nil
}

// openSource connects to a source profile.
func (s *Server) openSource(ctx context.Context, p *pb.ConnectionProfile) (source, error) {
	e, err := s.endpointOf(ctx, p)
	if err != nil {
		return nil, err
	}
	if p.GetForwardSshConnectivity() != nil {
		return nil, unimplemented("Forward SSH tunnel connectivity", "a stream reaches its source directly, by IP allowlisting, or through a private connection (#3040)")
	}
	if pc := e.private; pc != "" {
		s.mu.Lock()
		c, ok := s.privates[pc]
		s.mu.Unlock()
		if !ok {
			return nil, failedPrecondition("the private connection %s does not exist", pc)
		}
		if c.GetState() != pb.PrivateConnection_CREATED {
			return nil, failedPrecondition("the private connection %s is %s, not CREATED", pc, c.GetState())
		}
	}
	var src source
	if p.GetMysqlProfile() != nil {
		src, err = openMySQL(ctx, e, s.dialer(e), p.GetMysqlProfile().GetSslConfig())
	} else {
		src, err = openPostgres(ctx, e, s.dialer(e), p.GetPostgresqlProfile().GetSslConfig())
	}
	if err != nil {
		return nil, err
	}
	return src, nil
}

// connError is a source's refusal, as a profile's test reports it.
func connError(engine string, e endpoint, err error) error {
	msg := err.Error()
	if i := strings.Index(msg, "dial tcp"); i >= 0 || strings.Contains(msg, "connection refused") || strings.Contains(msg, "i/o timeout") {
		return failedPrecondition("Datastream cannot connect to the %s source at %s:%d: %v", engine, e.host, e.port, err)
	}
	return failedPrecondition("Datastream cannot sign in to the %s source at %s:%d as %s: %v", engine, e.host, e.port, e.user, err)
}

// systemSchemas are the schemas discovery and a stream never include.
var systemSchemas = map[string]bool{"mysql": true, "information_schema": true, "performance_schema": true, "sys": true,
	"pg_catalog": true, "pg_toast": true}

func isSystemSchema(s string) bool {
	return systemSchemas[s] || strings.HasPrefix(s, "pg_temp") || strings.HasPrefix(s, "pg_toast_temp")
}
