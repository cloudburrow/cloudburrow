package datastream

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"strconv"
	"strings"
	"time"

	pb "cloud.google.com/go/datastream/apiv1/datastreampb"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

// PostgreSQL read methods (Datastream's event reference).
const (
	pgCDC      = "postgres-cdc-wal"
	pgBackfill = "postgresql-backfill"
)

func discardLogger() *slog.Logger { return slog.New(slog.DiscardHandler) }

type pgSource struct {
	e    endpoint
	conn *pgx.Conn
	// slot and publication are the stream's (PostgresqlSourceConfig).
	slot, publication string
	// relations are pgoutput's relation messages, by OID.
	relations map[uint32]*pgRelation
}

type pgRelation struct {
	schema, name string
	cols         []string
	types        []uint32
}

func pgTLS(c *pb.PostgresqlSslConfig, host string) (*tls.Config, error) {
	if c == nil {
		return nil, nil
	}
	ca, cert, key := "", "", ""
	switch {
	case c.GetServerVerification() != nil:
		ca = c.GetServerVerification().GetCaCertificate()
	case c.GetServerAndClientVerification() != nil:
		v := c.GetServerAndClientVerification()
		ca, cert, key = v.GetCaCertificate(), v.GetClientCertificate(), v.GetClientKey()
	default:
		return nil, nil
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM([]byte(ca)) {
		return nil, errors.New("the CA certificate is not PEM")
	}
	cfg := &tls.Config{MinVersion: tls.VersionTLS12, InsecureSkipVerify: true, //nolint:gosec // verified below, without the name
		VerifyPeerCertificate: func(raw [][]byte, _ [][]*x509.Certificate) error {
			if len(raw) == 0 {
				return errors.New("the server sent no certificate")
			}
			crt, err := x509.ParseCertificate(raw[0])
			if err != nil {
				return err
			}
			_, err = crt.Verify(x509.VerifyOptions{Roots: pool})
			return err
		}}
	if cert != "" {
		pair, err := tls.X509KeyPair([]byte(cert), []byte(key))
		if err != nil {
			return nil, fmt.Errorf("the client certificate and key: %w", err)
		}
		cfg.Certificates = []tls.Certificate{pair}
	}
	_ = host
	return cfg, nil
}

func openPostgres(ctx context.Context, e endpoint, dial func(context.Context) (net.Conn, error), ssl *pb.PostgresqlSslConfig) (source, error) {
	db := e.database
	if db == "" {
		db = "postgres"
	}
	cfg, err := pgx.ParseConfig("sslmode=disable")
	if err != nil {
		return nil, err
	}
	cfg.Host, cfg.Port, cfg.User, cfg.Password, cfg.Database = e.host, uint16(e.port), e.user, e.password, db
	cfg.ConnectTimeout = 20 * time.Second
	cfg.DialFunc = func(ctx context.Context, _, _ string) (net.Conn, error) { return dial(ctx) }
	cfg.LookupFunc = func(_ context.Context, host string) ([]string, error) { return []string{host}, nil }
	tlsCfg, err := pgTLS(ssl, e.host)
	if err != nil {
		return nil, failedPrecondition("the PostgreSQL profile's SSL configuration: %v", err)
	}
	cfg.TLSConfig = tlsCfg
	cfg.Fallbacks = nil
	conn, err := pgx.ConnectConfig(ctx, cfg)
	if err != nil {
		return nil, connError("PostgreSQL", e, err)
	}
	return &pgSource{e: e, conn: conn, relations: map[uint32]*pgRelation{}}, nil
}

func (p *pgSource) close() { _ = p.conn.Close(context.Background()) }

func (p *pgSource) ping(ctx context.Context) error { return p.conn.Ping(ctx) }

func (p *pgSource) schemas(ctx context.Context) ([]string, error) {
	rows, err := p.conn.Query(ctx, "SELECT schema_name FROM information_schema.schemata ORDER BY schema_name")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			return nil, err
		}
		if !isSystemSchema(s) && s != "information_schema" {
			out = append(out, s)
		}
	}
	return out, rows.Err()
}

func (p *pgSource) tables(ctx context.Context, schemas []string) ([]*table, error) {
	q := `SELECT c.table_schema, c.table_name, c.column_name,
		CASE WHEN c.data_type = 'USER-DEFINED' THEN c.udt_name WHEN c.data_type = 'ARRAY' THEN 'array' ELSE c.data_type END,
		COALESCE(c.character_maximum_length, 0), COALESCE(c.numeric_precision, 0), COALESCE(c.numeric_scale, 0),
		c.is_nullable = 'YES', c.ordinal_position,
		EXISTS (SELECT 1 FROM information_schema.table_constraints tc JOIN information_schema.key_column_usage k
			ON k.constraint_name = tc.constraint_name AND k.table_schema = tc.table_schema AND k.table_name = tc.table_name
			WHERE tc.constraint_type = 'PRIMARY KEY' AND tc.table_schema = c.table_schema AND tc.table_name = c.table_name
			AND k.column_name = c.column_name)
		FROM information_schema.columns c JOIN information_schema.tables t
		ON t.table_schema = c.table_schema AND t.table_name = c.table_name AND t.table_type = 'BASE TABLE'
		ORDER BY c.table_schema, c.table_name, c.ordinal_position`
	rows, err := p.conn.Query(ctx, q)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	want := map[string]bool{}
	for _, s := range schemas {
		want[s] = true
	}
	var out []*table
	var cur *table
	for rows.Next() {
		var sch, tbl, name, typ string
		var length, prec, scale int64
		var nullable, pk bool
		var ord int32
		if err := rows.Scan(&sch, &tbl, &name, &typ, &length, &prec, &scale, &nullable, &ord, &pk); err != nil {
			return nil, err
		}
		if isSystemSchema(sch) || sch == "information_schema" || (schemas != nil && !want[sch]) {
			continue
		}
		if cur == nil || cur.Schema != sch || cur.Name != tbl {
			cur = &table{Schema: sch, Name: tbl}
			out = append(out, cur)
		}
		if length > 1<<31-1 {
			length = 1<<31 - 1
		}
		cur.Columns = append(cur.Columns, column{Name: name, Type: strings.ToLower(typ), Length: int32(length),
			Precision: int32(prec), Scale: int32(scale), PK: pk, Nullable: nullable, Ordinal: ord})
	}
	return out, rows.Err()
}

// validate is Datastream's PostgreSQL checks: logical decoding on, the
// replication slot (pgoutput) and the publication there, and the
// stream's tables in the publication.
func (p *pgSource) validate(ctx context.Context, st *pb.Stream) []*pb.Validation {
	cfg := st.GetSourceConfig().GetPostgresqlSourceConfig()
	var out []*pb.Validation
	add := func(code, desc string, ok bool, msg string) {
		v := &pb.Validation{Code: code, Description: desc, State: pb.Validation_PASSED}
		if !ok {
			v.State = pb.Validation_FAILED
			v.Message = []*pb.ValidationMessage{{Message: msg, Level: pb.ValidationMessage_ERROR, Code: code}}
		}
		out = append(out, v)
	}
	add("POSTGRES_CONNECTIVITY", "Connectivity to PostgreSQL database", p.ping(ctx) == nil, "Datastream cannot reach the PostgreSQL database.")
	var wal string
	_ = p.conn.QueryRow(ctx, "SHOW wal_level").Scan(&wal)
	add("LOGICAL_DECODING", "Logical decoding is enabled", wal == "logical",
		fmt.Sprintf("wal_level is %s; Datastream requires logical (on Cloud SQL, the cloudsql.logical_decoding flag; on AlloyDB, alloydb.logical_decoding).", wal))
	var plugin string
	var active bool
	err := p.conn.QueryRow(ctx, "SELECT plugin, active FROM pg_replication_slots WHERE slot_name = $1 AND slot_type = 'logical'", cfg.GetReplicationSlot()).Scan(&plugin, &active)
	switch {
	case err != nil:
		add("REPLICATION_SLOT", "Replication slot configuration", false,
			fmt.Sprintf("The replication slot %s does not exist: create it with SELECT PG_CREATE_LOGICAL_REPLICATION_SLOT('%s', 'pgoutput').", cfg.GetReplicationSlot(), cfg.GetReplicationSlot()))
	case plugin != "pgoutput":
		add("REPLICATION_SLOT", "Replication slot configuration", false,
			fmt.Sprintf("The replication slot %s uses the %s plugin; Datastream requires pgoutput.", cfg.GetReplicationSlot(), plugin))
	default:
		add("REPLICATION_SLOT", "Replication slot configuration", true, "")
	}
	var pubs int
	_ = p.conn.QueryRow(ctx, "SELECT count(*) FROM pg_publication WHERE pubname = $1", cfg.GetPublication()).Scan(&pubs)
	add("PUBLICATION", "Publication configuration", pubs == 1,
		fmt.Sprintf("The publication %s does not exist: create it with CREATE PUBLICATION.", cfg.GetPublication()))
	var repl, super bool
	_ = p.conn.QueryRow(ctx, "SELECT rolreplication, rolsuper FROM pg_roles WHERE rolname = current_user").Scan(&repl, &super)
	add("REPLICATION_PRIVILEGES", "Replication permissions", repl || super, "The user lacks the REPLICATION attribute: ALTER USER ... WITH REPLICATION.")
	return out
}

// published are the tables in the stream's publication.
func (p *pgSource) published(ctx context.Context) (map[string]bool, error) {
	rows, err := p.conn.Query(ctx, "SELECT schemaname, tablename FROM pg_publication_tables WHERE pubname = $1", p.publication)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]bool{}
	for rows.Next() {
		var s, t string
		if err := rows.Scan(&s, &t); err != nil {
			return nil, err
		}
		out[s+"."+t] = true
	}
	return out, rows.Err()
}

// position is the slot's confirmed position (the next change it gives).
func (p *pgSource) position(ctx context.Context) (string, error) {
	var lsn *string
	if err := p.conn.QueryRow(ctx, "SELECT confirmed_flush_lsn::text FROM pg_replication_slots WHERE slot_name = $1", p.slot).Scan(&lsn); err != nil {
		return "", fmt.Errorf("the replication slot %s: %w", p.slot, err)
	}
	if lsn == nil {
		return "0/0", nil
	}
	return *lsn, nil
}

func quotePG(s string) string { return `"` + strings.ReplaceAll(s, `"`, `""`) + `"` }

func (p *pgSource) snapshot(ctx context.Context, t *table, where string, emit func(change) error) error {
	var cols []string
	for _, c := range t.Columns {
		cols = append(cols, quotePG(c.Name))
	}
	q := "SELECT " + strings.Join(cols, ", ") + " FROM " + quotePG(t.Schema) + "." + quotePG(t.Name)
	if where != "" {
		q += " WHERE " + where
	}
	rows, err := p.conn.Query(ctx, q, pgx.QueryResultFormats{pgx.TextFormatCode})
	if err != nil {
		return err
	}
	type row map[string]any
	var all []row
	fds := rows.FieldDescriptions()
	for rows.Next() {
		raw := rows.RawValues()
		v := row{}
		for i, fd := range fds {
			if raw[i] == nil {
				v[fd.Name] = nil
				continue
			}
			v[fd.Name] = pgText(fd.DataTypeOID, string(raw[i]))
		}
		all = append(all, v)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	now := time.Now()
	for _, v := range all {
		if err := emit(change{table: t, readMethod: pgBackfill, changeType: "INSERT", values: v, sourceTime: now,
			meta: map[string]any{"tx_id": nil, "lsn": nil}, sortKeys: []any{now.UnixMilli(), ""}}); err != nil {
			return err
		}
	}
	return nil
}

// pgText is a value's text form as the engine's value, by its type's OID.
func pgText(oid uint32, s string) any {
	switch oid {
	case pgtype.BoolOID:
		return s == "t" || s == "true"
	case pgtype.Int2OID, pgtype.Int4OID, pgtype.Int8OID, pgtype.OIDOID:
		if n, err := strconv.ParseInt(s, 10, 64); err == nil {
			return n
		}
	case pgtype.Float4OID, pgtype.Float8OID:
		if f, err := strconv.ParseFloat(s, 64); err == nil {
			return f
		}
	case pgtype.NumericOID:
		if s == "NaN" || strings.Contains(s, "Infinity") {
			return s
		}
		return decimal(s)
	case pgtype.ByteaOID:
		if b, err := hex.DecodeString(strings.TrimPrefix(s, `\x`)); err == nil {
			return b
		}
	case pgtype.TimestamptzOID:
		for _, l := range []string{"2006-01-02 15:04:05.999999-07", "2006-01-02 15:04:05.999999-07:00", "2006-01-02 15:04:05.999999-07:00:00"} {
			if t, err := time.Parse(l, s); err == nil {
				return t.UTC()
			}
		}
	case pgtype.TimestampOID:
		if t, err := time.Parse("2006-01-02 15:04:05.999999", s); err == nil {
			return t
		}
	}
	return s
}

// stream reads the slot's changes from pos through
// pg_logical_slot_peek_binary_changes with pgoutput, every poll, and
// advances the slot as ack says they are written.
func (p *pgSource) stream(ctx context.Context, pos string, lookup func(schema, name string, refresh bool) *table, emit func(change) error) error {
	pubs := p.publication
	after := parseLSN(pos)
	poll := time.Second
	if d, ok := ctx.Value(pollKey{}).(time.Duration); ok && d > 0 {
		poll = d
	}
	for {
		rows, err := p.conn.Query(ctx, `SELECT lsn::text, xid::text, data FROM pg_logical_slot_peek_binary_changes($1, NULL, 10000,
			'proto_version', '1', 'publication_names', $2)`, p.slot, pubs)
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return err
		}
		type msg struct {
			lsn, xid string
			data     []byte
		}
		var msgs []msg
		for rows.Next() {
			var m msg
			if err := rows.Scan(&m.lsn, &m.xid, &m.data); err != nil {
				rows.Close()
				return err
			}
			msgs = append(msgs, m)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return err
		}
		var commitTime time.Time
		var pending []change
		for _, m := range msgs {
			if len(m.data) == 0 {
				continue
			}
			switch m.data[0] {
			case 'B':
				if len(m.data) >= 17 {
					commitTime = pgEpoch.Add(time.Duration(int64(binary.BigEndian.Uint64(m.data[9:17]))) * time.Microsecond)
				}
				pending = pending[:0]
			case 'R':
				if r := p.relation(m.data[1:]); r != nil {
					// A relation message comes before a table's first change
					// and after its columns change: read them again then.
					if t := lookup(r.schema, r.name, false); t != nil && len(t.all()) != len(r.cols) {
						lookup(r.schema, r.name, true)
					}
				}
			case 'I', 'U', 'D':
				cs, err := p.rowChange(m.data, m.lsn, m.xid, commitTime, lookup)
				if err != nil {
					return err
				}
				pending = append(pending, cs...)
			case 'C':
				if parseLSN(m.lsn) <= after {
					// Read in an earlier poll and not yet written.
					pending = pending[:0]
					continue
				}
				after = parseLSN(m.lsn)
				for i, c := range pending {
					if i == len(pending)-1 {
						c.position = m.lsn
					}
					if err := emit(c); err != nil {
						return err
					}
				}
				if len(pending) == 0 {
					// A transaction with nothing in the stream still moves
					// the slot on.
					if err := emit(change{position: m.lsn}); err != nil {
						return err
					}
				}
				pending = pending[:0]
			}
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(poll):
		}
	}
}

type pollKey struct{}

// parseLSN is an LSN's position, "X/Y" in hexadecimal.
func parseLSN(s string) uint64 {
	hi, lo, ok := strings.Cut(s, "/")
	if !ok {
		return 0
	}
	h, err1 := strconv.ParseUint(hi, 16, 32)
	l, err2 := strconv.ParseUint(lo, 16, 32)
	if err1 != nil || err2 != nil {
		return 0
	}
	return h<<32 | l
}

var pgEpoch = time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)

func (p *pgSource) ack(ctx context.Context, pos string) error {
	if pos == "" {
		return nil
	}
	_, err := p.conn.Exec(ctx, "SELECT pg_replication_slot_advance($1, $2::pg_lsn)", p.slot, pos)
	return err
}

// relation reads a pgoutput Relation message.
func (p *pgSource) relation(b []byte) *pgRelation {
	r := &pgRelation{}
	if len(b) < 4 {
		return nil
	}
	oid := binary.BigEndian.Uint32(b)
	b = b[4:]
	var ok bool
	if r.schema, b, ok = cstring(b); !ok {
		return nil
	}
	if r.name, b, ok = cstring(b); !ok {
		return nil
	}
	if len(b) < 3 {
		return nil
	}
	n := int(binary.BigEndian.Uint16(b[1:3]))
	b = b[3:]
	for range n {
		if len(b) < 1 {
			return nil
		}
		var name string
		if name, b, ok = cstring(b[1:]); !ok || len(b) < 8 {
			return nil
		}
		r.cols = append(r.cols, name)
		r.types = append(r.types, binary.BigEndian.Uint32(b))
		b = b[8:]
	}
	p.relations[oid] = r
	return r
}

func cstring(b []byte) (string, []byte, bool) {
	for i, c := range b {
		if c == 0 {
			return string(b[:i]), b[i+1:], true
		}
	}
	return "", nil, false
}

// tuple reads a TupleData: the row's values, and which were unchanged
// TOAST values the message leaves out.
func (p *pgSource) tuple(r *pgRelation, b []byte) (map[string]any, []byte, error) {
	if len(b) < 2 {
		return nil, nil, errors.New("short tuple")
	}
	n := int(binary.BigEndian.Uint16(b))
	b = b[2:]
	out := map[string]any{}
	for i := range n {
		if len(b) < 1 {
			return nil, nil, errors.New("short tuple")
		}
		kind := b[0]
		b = b[1:]
		name := ""
		var typ uint32
		if i < len(r.cols) {
			name, typ = r.cols[i], r.types[i]
		}
		switch kind {
		case 'n':
			out[name] = nil
		case 'u':
			// An unchanged TOAST value: not in the message.
		case 't', 'b':
			if len(b) < 4 {
				return nil, nil, errors.New("short tuple")
			}
			l := int(binary.BigEndian.Uint32(b))
			if len(b) < 4+l {
				return nil, nil, errors.New("short tuple")
			}
			out[name] = pgText(typ, string(b[4:4+l]))
			b = b[4+l:]
		}
	}
	return out, b, nil
}

// rowChange reads an Insert, Update or Delete message. A primary key
// change is a DELETE of the old key, then an INSERT (Datastream's
// PostgreSQL events).
func (p *pgSource) rowChange(b []byte, lsn, xid string, when time.Time, lookup func(schema, name string, refresh bool) *table) ([]change, error) {
	kind := b[0]
	if len(b) < 5 {
		return nil, errors.New("short message")
	}
	r := p.relations[binary.BigEndian.Uint32(b[1:5])]
	if r == nil {
		return nil, fmt.Errorf("pgoutput: no relation for %d", binary.BigEndian.Uint32(b[1:5]))
	}
	t := lookup(r.schema, r.name, false)
	if t == nil {
		return nil, nil
	}
	b = b[5:]
	mk := func(typ string, v map[string]any) change {
		return change{table: t, readMethod: pgCDC, changeType: typ, values: v, sourceTime: when,
			meta: map[string]any{"tx_id": xid, "lsn": lsn}, sortKeys: []any{when.UnixMilli(), lsn}}
	}
	var old map[string]any
	var err error
	if (kind == 'U' || kind == 'D') && len(b) > 0 && (b[0] == 'K' || b[0] == 'O') {
		if old, b, err = p.tuple(r, b[1:]); err != nil {
			return nil, err
		}
	}
	if kind == 'D' {
		return []change{mk("DELETE", old)}, nil
	}
	if len(b) == 0 || b[0] != 'N' {
		return nil, errors.New("pgoutput: no new tuple")
	}
	nw, _, err := p.tuple(r, b[1:])
	if err != nil {
		return nil, err
	}
	if kind == 'I' {
		return []change{mk("INSERT", nw)}, nil
	}
	if old != nil && !samePK(t, old, nw) {
		return []change{mk("DELETE", old), mk("INSERT", nw)}, nil
	}
	return []change{mk("UPDATE", nw)}, nil
}
