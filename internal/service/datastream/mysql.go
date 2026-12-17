package datastream

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"database/sql"
	"errors"
	"fmt"
	"math/rand/v2"
	"net"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	pb "cloud.google.com/go/datastream/apiv1/datastreampb"
	gmysql "github.com/go-mysql-org/go-mysql/mysql"
	"github.com/go-mysql-org/go-mysql/replication"
	"github.com/go-sql-driver/mysql"
	shopdecimal "github.com/shopspring/decimal"
)

// MySQL read methods and change types (Datastream's event reference).
const (
	mysqlCDC      = "mysql-cdc-binlog"
	mysqlBackfill = "mysql-backfill-fulldump"
)

// mysqlDials are the open connections' dialers, by the address the
// driver is given: the driver dials through RegisterDialContext, once.
var (
	mysqlDials    sync.Map
	mysqlDialOnce sync.Once
	mysqlDialSeq  atomic.Int64
)

const mysqlNet = "cloudburrow-datastream"

type mysqlSource struct {
	e      endpoint
	db     *sql.DB
	dial   func(context.Context) (net.Conn, error)
	tlsCfg *tls.Config
	key    string
}

func mysqlTLS(c *pb.MysqlSslConfig) (*tls.Config, error) {
	if c == nil || (c.GetCaCertificate() == "" && c.GetClientCertificate() == "") {
		return nil, nil
	}
	cfg := &tls.Config{MinVersion: tls.VersionTLS12}
	if ca := c.GetCaCertificate(); ca != "" {
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM([]byte(ca)) {
			return nil, errors.New("the CA certificate is not PEM")
		}
		// Datastream verifies the server's certificate against the CA, not
		// its name (UNVERIFIED: the reference says only "the certificate
		// authority that signed the server's certificate").
		// Docs re-read 2026-12-16 (#3040), still unanswered.
		cfg.InsecureSkipVerify = true //nolint:gosec
		cfg.VerifyPeerCertificate = func(raw [][]byte, _ [][]*x509.Certificate) error {
			if len(raw) == 0 {
				return errors.New("the server sent no certificate")
			}
			cert, err := x509.ParseCertificate(raw[0])
			if err != nil {
				return err
			}
			_, err = cert.Verify(x509.VerifyOptions{Roots: pool})
			return err
		}
	} else {
		cfg.InsecureSkipVerify = true //nolint:gosec
	}
	if c.GetClientCertificate() != "" {
		pair, err := tls.X509KeyPair([]byte(c.GetClientCertificate()), []byte(c.GetClientKey()))
		if err != nil {
			return nil, fmt.Errorf("the client certificate and key: %w", err)
		}
		cfg.Certificates = []tls.Certificate{pair}
	}
	return cfg, nil
}

func openMySQL(ctx context.Context, e endpoint, dial func(context.Context) (net.Conn, error), ssl *pb.MysqlSslConfig) (source, error) {
	mysqlDialOnce.Do(func() {
		mysql.RegisterDialContext(mysqlNet, func(ctx context.Context, addr string) (net.Conn, error) {
			d, ok := mysqlDials.Load(addr)
			if !ok {
				return nil, fmt.Errorf("no dialer for %s", addr)
			}
			return d.(func(context.Context) (net.Conn, error))(ctx)
		})
	})
	tlsCfg, err := mysqlTLS(ssl)
	if err != nil {
		return nil, failedPrecondition("the MySQL profile's SSL configuration: %v", err)
	}
	key := "ds" + strconv.FormatInt(mysqlDialSeq.Add(1), 10)
	mysqlDials.Store(key, dial)
	cfg := mysql.NewConfig()
	cfg.User, cfg.Passwd, cfg.Net, cfg.Addr = e.user, e.password, mysqlNet, key
	cfg.Timeout, cfg.ReadTimeout = 20*time.Second, 5*time.Minute
	cfg.ParseTime, cfg.Loc = false, time.UTC
	cfg.AllowNativePasswords = true
	if tlsCfg != nil {
		name := "ds-tls-" + key
		if err := mysql.RegisterTLSConfig(name, tlsCfg); err != nil {
			return nil, err
		}
		cfg.TLSConfig = name
	} else {
		cfg.TLSConfig = "preferred"
	}
	db, err := sql.Open("mysql", cfg.FormatDSN())
	if err != nil {
		mysqlDials.Delete(key)
		return nil, err
	}
	db.SetMaxOpenConns(4)
	src := &mysqlSource{e: e, db: db, dial: dial, tlsCfg: tlsCfg, key: key}
	if err := src.ping(ctx); err != nil {
		src.close()
		return nil, connError("MySQL", e, err)
	}
	return src, nil
}

func (m *mysqlSource) close() {
	_ = m.db.Close()
	mysqlDials.Delete(m.key)
	if m.tlsCfg != nil {
		mysql.DeregisterTLSConfig("ds-tls-" + m.key)
	}
}

func (m *mysqlSource) ping(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	return m.db.PingContext(ctx)
}

func (m *mysqlSource) schemas(ctx context.Context) ([]string, error) {
	rows, err := m.db.QueryContext(ctx, "SELECT SCHEMA_NAME FROM information_schema.SCHEMATA ORDER BY SCHEMA_NAME")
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
		if !isSystemSchema(s) {
			out = append(out, s)
		}
	}
	return out, rows.Err()
}

func (m *mysqlSource) tables(ctx context.Context, schemas []string) ([]*table, error) {
	q := `SELECT c.TABLE_SCHEMA, c.TABLE_NAME, c.COLUMN_NAME, c.DATA_TYPE, c.COLUMN_TYPE,
		COALESCE(c.CHARACTER_MAXIMUM_LENGTH, 0), COALESCE(c.NUMERIC_PRECISION, 0), COALESCE(c.NUMERIC_SCALE, 0),
		COALESCE(c.COLLATION_NAME, ''), c.IS_NULLABLE, c.ORDINAL_POSITION, c.COLUMN_KEY
		FROM information_schema.COLUMNS c JOIN information_schema.TABLES t
		ON t.TABLE_SCHEMA = c.TABLE_SCHEMA AND t.TABLE_NAME = c.TABLE_NAME AND t.TABLE_TYPE = 'BASE TABLE'
		ORDER BY c.TABLE_SCHEMA, c.TABLE_NAME, c.ORDINAL_POSITION`
	rows, err := m.db.QueryContext(ctx, q)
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
		var sch, tbl, name, typ, full, collation, nullable, key string
		var length, prec, scale int64
		var ord int32
		if err := rows.Scan(&sch, &tbl, &name, &typ, &full, &length, &prec, &scale, &collation, &nullable, &ord, &key); err != nil {
			return nil, err
		}
		if isSystemSchema(sch) || (schemas != nil && !want[sch]) {
			continue
		}
		if cur == nil || cur.Schema != sch || cur.Name != tbl {
			cur = &table{Schema: sch, Name: tbl}
			out = append(out, cur)
		}
		if length > 1<<31-1 {
			length = 1<<31 - 1
		}
		cur.Columns = append(cur.Columns, column{Name: name, Type: strings.ToLower(typ), Full: strings.ToLower(full),
			Length: int32(length), Precision: int32(prec), Scale: int32(scale), Collation: collation,
			PK: key == "PRI", Nullable: nullable == "YES", Ordinal: ord})
	}
	return out, rows.Err()
}

func (m *mysqlSource) variable(ctx context.Context, name string) string {
	var v sql.NullString
	if err := m.db.QueryRowContext(ctx, "SELECT @@GLOBAL."+name).Scan(&v); err != nil {
		return ""
	}
	return v.String
}

// validate is Datastream's MySQL checks before a stream starts: the
// binary log on, in ROW format with FULL row images, the user's
// replication privileges, and GTID mode for the GTID method.
func (m *mysqlSource) validate(ctx context.Context, st *pb.Stream) []*pb.Validation {
	var out []*pb.Validation
	add := func(code, desc string, ok bool, msg string) {
		v := &pb.Validation{Code: code, Description: desc, State: pb.Validation_PASSED}
		if !ok {
			v.State = pb.Validation_FAILED
			v.Message = []*pb.ValidationMessage{{Message: msg, Level: pb.ValidationMessage_ERROR, Code: code}}
		}
		out = append(out, v)
	}
	logBin := m.variable(ctx, "log_bin")
	add("BINLOG_ENABLED", "Binary logging is enabled", logBin == "1" || strings.EqualFold(logBin, "ON"),
		"The binary log is not enabled on the source database.")
	format := m.variable(ctx, "binlog_format")
	add("BINLOG_FORMAT", "Binary log format configuration", strings.EqualFold(format, "ROW"),
		fmt.Sprintf("The binary log format is %s; Datastream requires ROW.", format))
	image := m.variable(ctx, "binlog_row_image")
	add("BINLOG_ROW_IMAGE", "Binary log row image configuration", strings.EqualFold(image, "FULL"),
		fmt.Sprintf("The binary log row image is %s; Datastream requires FULL.", image))
	grants := ""
	if rows, err := m.db.QueryContext(ctx, "SHOW GRANTS"); err == nil {
		for rows.Next() {
			var g string
			if rows.Scan(&g) == nil {
				grants += strings.ToUpper(g) + "\n"
			}
		}
		rows.Close()
	}
	repl := strings.Contains(grants, "ALL PRIVILEGES ON *.*") ||
		(strings.Contains(grants, "REPLICATION SLAVE") && strings.Contains(grants, "REPLICATION CLIENT"))
	add("REPLICATION_PRIVILEGES", "Replication permissions", repl,
		"The user lacks the REPLICATION SLAVE or REPLICATION CLIENT privilege.")
	if st.GetSourceConfig().GetMysqlSourceConfig().GetGtid() != nil {
		mode := m.variable(ctx, "gtid_mode")
		add("GTID_MODE", "GTID mode configuration", strings.EqualFold(mode, "ON"),
			fmt.Sprintf("gtid_mode is %s; GTID-based replication requires ON.", mode))
	}
	return out
}

// position is "file:pos", the binary log's current end.
func (m *mysqlSource) position(ctx context.Context) (string, error) {
	for _, q := range []string{"SHOW BINARY LOG STATUS", "SHOW MASTER STATUS"} {
		rows, err := m.db.QueryContext(ctx, q)
		if err != nil {
			continue
		}
		cols, _ := rows.Columns()
		vals := make([]sql.RawBytes, len(cols))
		ptrs := make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if !rows.Next() {
			rows.Close()
			return "", errors.New("the binary log is not enabled on the source database")
		}
		err = rows.Scan(ptrs...)
		file, pos := string(vals[0]), string(vals[1])
		rows.Close()
		if err != nil {
			return "", err
		}
		return file + ":" + pos, nil
	}
	return "", errors.New("the source's binary log position cannot be read: the user needs REPLICATION CLIENT")
}

func quoteMySQL(s string) string { return "`" + strings.ReplaceAll(s, "`", "``") + "`" }

func (m *mysqlSource) snapshot(ctx context.Context, t *table, where string, emit func(change) error) error {
	var cols []string
	for _, c := range t.Columns {
		cols = append(cols, quoteMySQL(c.Name))
	}
	q := "SELECT " + strings.Join(cols, ", ") + " FROM " + quoteMySQL(t.Schema) + "." + quoteMySQL(t.Name)
	if where != "" {
		q += " WHERE " + where
	}
	rows, err := m.db.QueryContext(ctx, q)
	if err != nil {
		return err
	}
	defer rows.Close()
	cols, _ = rows.Columns()
	now := time.Now()
	for rows.Next() {
		vals := make([]sql.RawBytes, len(cols))
		ptrs := make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			return err
		}
		v := map[string]any{}
		for i, name := range cols {
			if vals[i] == nil {
				v[name] = nil
				continue
			}
			v[name] = mysqlText(colOf(t, name), string(vals[i]))
		}
		if err := emit(change{table: t, readMethod: mysqlBackfill, changeType: "INSERT", values: v, sourceTime: now,
			meta: map[string]any{"log_file": "", "log_position": 0}, sortKeys: []any{now.UnixMilli(), "", 0}}); err != nil {
			return err
		}
	}
	return rows.Err()
}

func colOf(t *table, name string) column {
	for _, c := range t.Columns {
		if c.Name == name {
			return c
		}
	}
	return column{Name: name, Type: "varchar"}
}

// mysqlText is a column's text (the query protocol's) as a value.
func mysqlText(c column, s string) any {
	switch c.Type {
	case "tinyint", "smallint", "mediumint", "int", "integer", "bigint", "year":
		if strings.Contains(c.Full, "unsigned") {
			if n, err := strconv.ParseUint(s, 10, 64); err == nil {
				return n
			}
		}
		if n, err := strconv.ParseInt(s, 10, 64); err == nil {
			return n
		}
	case "float", "double", "real":
		if f, err := strconv.ParseFloat(s, 64); err == nil {
			return f
		}
	case "decimal", "numeric":
		return decimal(s)
	case "bit":
		var n uint64
		for _, b := range []byte(s) {
			n = n<<8 | uint64(b)
		}
		return int64(n)
	case "binary", "varbinary", "tinyblob", "blob", "mediumblob", "longblob":
		return []byte(s)
	case "datetime", "timestamp":
		if t, err := time.Parse("2006-01-02 15:04:05.999999", s); err == nil {
			return t
		}
	case "date":
		return s
	}
	return s
}

// stream reads the binary log from pos ("file:pos") through the
// replication protocol, as a replica with a random server ID.
func (m *mysqlSource) stream(ctx context.Context, pos string, lookup func(schema, name string, refresh bool) *table, emit func(change) error) error {
	file, off, ok := strings.Cut(pos, ":")
	if !ok {
		return fmt.Errorf("binary log position %q is not file:position", pos)
	}
	n, err := strconv.ParseUint(off, 10, 32)
	if err != nil {
		return fmt.Errorf("binary log position %q: %w", pos, err)
	}
	dial := m.dial
	cfg := replication.BinlogSyncerConfig{
		ServerID: 100000 + rand.Uint32N(1<<30), Flavor: gmysql.MySQLFlavor, Host: m.e.host, Port: uint16(m.e.port),
		User: m.e.user, Password: m.e.password, UseDecimal: true, RenderJSONAsMySQLText: true,
		HeartbeatPeriod: 10 * time.Second, ReadTimeout: 30 * time.Second, MaxReconnectAttempts: 3,
		TLSConfig: m.tlsCfg, Logger: discardLogger(),
		Dialer: func(ctx context.Context, _, _ string) (net.Conn, error) { return dial(ctx) },
	}
	syncer := replication.NewBinlogSyncer(cfg)
	defer syncer.Close()
	streamer, err := syncer.StartSync(gmysql.Position{Name: file, Pos: uint32(n)})
	if err != nil {
		return err
	}
	var pending []change
	gtid := ""
	for {
		ev, err := streamer.GetEvent(ctx)
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return err
		}
		switch e := ev.Event.(type) {
		case *replication.RotateEvent:
			file = string(e.NextLogName)
		case *replication.GTIDEvent:
			if next, err := e.GTIDNext(); err == nil {
				gtid = next.String()
			}
		case *replication.RowsEvent:
			t := lookup(string(e.Table.Schema), string(e.Table.Table), false)
			if t != nil && len(t.all()) != int(e.ColumnCount) {
				// The table's columns changed since they were read.
				t = lookup(string(e.Table.Schema), string(e.Table.Table), true)
			}
			if t == nil {
				continue
			}
			pending = append(pending, mysqlRows(t, ev.Header, e, file, gtid)...)
		case *replication.XIDEvent, *replication.QueryEvent:
			if len(pending) == 0 {
				continue
			}
			p := file + ":" + strconv.FormatUint(uint64(ev.Header.LogPos), 10)
			for i, c := range pending {
				if i == len(pending)-1 {
					c.position = p
				}
				if err := emit(c); err != nil {
					return err
				}
			}
			pending = pending[:0]
		}
	}
}

// mysqlRows are a rows event's changes. An UPDATE is UPDATE-INSERT, its
// new row; when it changed the primary key, an UPDATE-DELETE of the old
// key comes first (Datastream's change types for MySQL).
func mysqlRows(t *table, h *replication.EventHeader, e *replication.RowsEvent, file, gtid string) []change {
	when := time.Unix(int64(h.Timestamp), 0).UTC()
	meta := func() map[string]any {
		return map[string]any{"log_file": file, "log_position": int64(h.LogPos), "gtid": gtid}
	}
	keep := map[string]bool{}
	for _, c := range t.Columns {
		keep[c.Name] = true
	}
	row := func(vals []any) map[string]any {
		out := map[string]any{}
		for i, c := range t.all() {
			if i < len(vals) && keep[c.Name] {
				out[c.Name] = mysqlBinlogValue(c, vals[i])
			}
		}
		return out
	}
	mk := func(typ string, vals []any, deleted bool) change {
		return change{table: t, readMethod: mysqlCDC, changeType: typ, values: row(vals), sourceTime: when, meta: meta(),
			sortKeys: []any{when.UnixMilli(), file, int64(h.LogPos)}}
	}
	var out []change
	switch h.EventType {
	case replication.WRITE_ROWS_EVENTv0, replication.WRITE_ROWS_EVENTv1, replication.WRITE_ROWS_EVENTv2:
		for _, r := range e.Rows {
			out = append(out, mk("INSERT", r, false))
		}
	case replication.DELETE_ROWS_EVENTv0, replication.DELETE_ROWS_EVENTv1, replication.DELETE_ROWS_EVENTv2:
		for _, r := range e.Rows {
			out = append(out, mk("DELETE", r, true))
		}
	case replication.UPDATE_ROWS_EVENTv0, replication.UPDATE_ROWS_EVENTv1, replication.UPDATE_ROWS_EVENTv2, replication.PARTIAL_UPDATE_ROWS_EVENT:
		for i := 0; i+1 < len(e.Rows); i += 2 {
			before, after := mk("UPDATE-DELETE", e.Rows[i], true), mk("UPDATE-INSERT", e.Rows[i+1], false)
			if !samePK(t, before.values, after.values) {
				out = append(out, before)
			}
			out = append(out, after)
		}
	}
	return out
}

func samePK(t *table, a, b map[string]any) bool {
	for _, k := range t.primaryKeys() {
		if fmt.Sprint(a[k]) != fmt.Sprint(b[k]) {
			return false
		}
	}
	return true
}

// mysqlBinlogValue is a row event's value as the engine's: integers'
// signedness from the column type, ENUM and SET by their names.
func mysqlBinlogValue(c column, v any) any {
	if v == nil {
		return nil
	}
	unsigned := strings.Contains(c.Full, "unsigned")
	switch x := v.(type) {
	case int8:
		if unsigned {
			return uint64(uint8(x))
		}
		return int64(x)
	case int16:
		if unsigned {
			return uint64(uint16(x))
		}
		return int64(x)
	case int32:
		if unsigned {
			if c.Type == "mediumint" {
				return uint64(uint32(x) & 0xffffff)
			}
			return uint64(uint32(x))
		}
		return int64(x)
	case int64:
		switch {
		case c.Type == "enum":
			return enumName(c.Full, x)
		case c.Type == "set":
			return setNames(c.Full, x)
		case unsigned:
			return uint64(x)
		}
		return x
	case uint64:
		return x
	case float32:
		return float64(x)
	case float64:
		return x
	case shopdecimal.Decimal:
		return decimal(x.String())
	case []byte:
		switch c.Type {
		case "char", "varchar", "tinytext", "text", "mediumtext", "longtext", "json":
			return string(x)
		}
		return x
	case string:
		switch c.Type {
		case "datetime", "timestamp":
			if t, err := time.Parse("2006-01-02 15:04:05.999999", x); err == nil {
				return t
			}
		case "binary", "varbinary", "tinyblob", "blob", "mediumblob", "longblob":
			return []byte(x)
		case "decimal", "numeric":
			return decimal(x)
		}
		return x
	case time.Time:
		return x.UTC()
	}
	return fmt.Sprint(v)
}

// enumValues are an ENUM's or SET's members, from its COLUMN_TYPE.
func enumValues(full string) []string {
	i, j := strings.Index(full, "("), strings.LastIndex(full, ")")
	if i < 0 || j <= i {
		return nil
	}
	var out []string
	for _, p := range strings.Split(full[i+1:j], "','") {
		out = append(out, strings.ReplaceAll(strings.Trim(p, "'"), "''", "'"))
	}
	return out
}

func enumName(full string, n int64) any {
	vals := enumValues(full)
	if n >= 1 && int(n) <= len(vals) {
		return vals[n-1]
	}
	return ""
}

func setNames(full string, n int64) any {
	vals := enumValues(full)
	var out []string
	for i, v := range vals {
		if n&(1<<i) != 0 {
			out = append(out, v)
		}
	}
	return strings.Join(out, ",")
}

func (m *mysqlSource) ack(context.Context, string) error { return nil }
