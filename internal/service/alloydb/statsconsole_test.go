package alloydb

import (
	"bytes"
	"context"
	"encoding/binary"
	"strings"
	"testing"

	alloydbpb "cloud.google.com/go/alloydb/apiv1/alloydbpb"

	"github.com/cloudburrow/cloudburrow/internal/components"
	"github.com/cloudburrow/cloudburrow/internal/pgwire"
)

// sidesEngine is the fake engine with an address of its own for each
// pooler: server/direct and server/connectors.
type sidesEngine struct{ *fakeEngine }

func (e sidesEngine) PoolerAddr(server string, connectors bool) string {
	if e.fakeEngine.PoolerAddr(server, connectors) == "" {
		return ""
	}
	if connectors {
		return server + "/connectors"
	}
	return server + "/direct"
}

func startupFor(user, db string) []byte {
	body := binary.BigEndian.AppendUint32(nil, 196608)
	for _, kv := range [][2]string{{"user", user}, {"database", db}} {
		body = append(append(append(append(body, kv[0]...), 0), kv[1]...), 0)
	}
	body = append(body, 0)
	return append(binary.BigEndian.AppendUint32(nil, uint32(len(body)+4)), body...)
}

// TestStatsConsoleRoutesByPoolerID (#2386): the poolers' IDs are Google's,
// 1 to pooler_count on 6432's side and authproxy_pooler{n} on the
// connectors', pooler_count the poolers running (a read pool's nodes); a
// sign-in to alloydb_mcp_stats_{ID} reaches that pooler's console, as
// pgbouncer; another side's or an unknown ID's is the server's; the
// server's database pgbouncer is reached by the poolers' name for it, and
// CloudBurrow's metrics user is refused.
func TestStatsConsoleRoutesByPoolerID(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t, Options{})
	f.s.opts.Engine = sidesEngine{f.eng}
	f.cluster(t, false)
	pc := func() *alloydbpb.Instance_ConnectionPoolConfig {
		return &alloydbpb.Instance_ConnectionPoolConfig{Enabled: true, Flags: map[string]string{"stats_users": "alice"}}
	}
	op, err := f.s.CreateInstance(ctx, &alloydbpb.CreateInstanceRequest{Parent: cluster, InstanceId: "primary",
		Instance: &alloydbpb.Instance{InstanceType: alloydbpb.Instance_PRIMARY, MachineConfig: &alloydbpb.Instance_MachineConfig{CpuCount: 8},
			ConnectionPoolConfig: pc()}})
	wait(t, f.s, op, err)
	op, err = f.s.CreateInstance(ctx, &alloydbpb.CreateInstanceRequest{Parent: cluster, InstanceId: "pool",
		Instance: &alloydbpb.Instance{InstanceType: alloydbpb.Instance_READ_POOL, MachineConfig: &alloydbpb.Instance_MachineConfig{CpuCount: 2},
			ReadPoolConfig: &alloydbpb.Instance_ReadPoolConfig{NodeCount: 2}, ConnectionPoolConfig: pc()}})
	wait(t, f.s, op, err)
	for id, want := range map[string]int32{"primary": 1, "pool": 2} {
		in, err := f.s.GetInstance(ctx, &alloydbpb.GetInstanceRequest{Name: cluster + "/instances/" + id})
		if err != nil {
			t.Fatal(err)
		}
		if got := in.GetConnectionPoolConfig().GetPoolerCount(); got != want {
			t.Errorf("%s's pooler_count = %d, want %d (its running poolers)", id, got, want)
		}
	}
	pool := cluster + "/instances/pool"
	n0, n1 := nodeServer(pool, 0), nodeServer(pool, 1)

	for _, c := range []struct {
		name, user, db, at string
		to, console        string
		refused            string
		sent               string
	}{
		{name: "the other node's console", user: "alice", db: "alloydb_mcp_stats_2", at: n0 + "/direct", to: n1 + "/direct", console: "alloydb_mcp_stats_2"},
		{name: "its own console", user: "alice", db: "alloydb_mcp_stats_1", at: n0 + "/direct", to: n0 + "/direct", console: "alloydb_mcp_stats_1"},
		{name: "the Auth Proxy pooler's, through the connectors", user: "alice", db: "alloydb_mcp_stats_authproxy_pooler2", at: n0 + "/connectors",
			to: n1 + "/connectors", console: "alloydb_mcp_stats_authproxy_pooler2"},
		{name: "the Auth Proxy pooler's, on 6432", user: "alice", db: "alloydb_mcp_stats_authproxy_pooler1", at: n0 + "/direct", to: n0 + "/direct"},
		{name: "6432's, through the connectors", user: "alice", db: "alloydb_mcp_stats_1", at: n0 + "/connectors", to: n0 + "/connectors"},
		{name: "a pooler the instance does not run", user: "alice", db: "alloydb_mcp_stats_3", at: n0 + "/direct", to: n0 + "/direct"},
		{name: "an application database", user: "alice", db: "postgres", at: n0 + "/direct", to: n0 + "/direct"},
		{name: "the server's database pgbouncer", user: "alice", db: "pgbouncer", at: n0 + "/direct", to: n0 + "/direct",
			sent: components.AlloyDBPgBouncerAlias},
		{name: "the server's database pgbouncer, through the connectors", user: "alice", db: "pgbouncer", at: n0 + "/connectors",
			to: n0 + "/connectors", sent: components.AlloyDBPgBouncerAlias},
		{name: "the metrics user", user: components.PoolerStatsUser, db: "alloydb_mcp_stats_1", at: n0 + "/direct", refused: "08P01"},
		{name: "the server, not a pooler", user: "alice", db: "pgbouncer", at: "127.0.0.1:5432", to: "127.0.0.1:5432"},
	} {
		out, to, console, refusal := f.s.statsConsole(startupFor(c.user, c.db), c.at)
		if c.refused != "" {
			if refusal == nil || !bytes.Contains(refusal, []byte("C"+c.refused+"\x00")) {
				t.Errorf("%s: refusal %q, want SQLSTATE %s", c.name, refusal, c.refused)
			}
			continue
		}
		if refusal != nil {
			t.Errorf("%s: refused %q", c.name, refusal)
			continue
		}
		wantDB := c.db
		if c.console != "" {
			wantDB = "pgbouncer"
		}
		if c.sent != "" {
			wantDB = c.sent
		}
		if to != c.to || console != c.console || pgwire.StartupParams(out)["database"] != wantDB || pgwire.StartupParams(out)["user"] != c.user {
			t.Errorf("%s: to %s, console %q, startup %v; want to %s, console %q, database %s", c.name, to, console,
				pgwire.StartupParams(out), c.to, c.console, wantDB)
		}
	}
}

// TestConsoleRowsNameTheStatsDatabase (#2386): the console's rows name
// its database as the client did, in a result's database column and the
// name column beside one; the server's database pgbouncer, which the
// poolers know by components.AlloyDBPgBouncerAlias, is pgbouncer; a
// matched client's address and port are the address it connected from
// (a server's are left); and nothing else changes.
func TestConsoleRowsNameTheStatsDatabase(t *testing.T) {
	rowDesc := func(cols ...string) []byte {
		b := binary.BigEndian.AppendUint16(nil, uint16(len(cols)))
		for _, c := range cols {
			b = append(append(b, c...), 0)
			b = append(b, make([]byte, 18)...)
		}
		return pgwire.Msg('T', b)
	}
	dataRow := func(vals ...string) []byte {
		b := binary.BigEndian.AppendUint16(nil, uint16(len(vals)))
		for _, v := range vals {
			if v == "<null>" {
				b = binary.BigEndian.AppendUint32(b, 0xffffffff)
				continue
			}
			b = binary.BigEndian.AppendUint32(b, uint32(len(v)))
			b = append(b, v...)
		}
		return pgwire.Msg('D', b)
	}
	var in bytes.Buffer
	in.Write(pgwire.Auth(0, nil))
	in.Write(rowDesc("database", "user", "cl_active"))
	in.Write(dataRow("pgbouncer", "pgbouncer", "1"))
	in.Write(dataRow("postgres", "alice", "<null>"))
	in.Write(rowDesc("name", "host", "database"))
	in.Write(dataRow("pgbouncer", "<null>", "pgbouncer"))
	in.Write(dataRow(components.AlloyDBPgBouncerAlias, "127.0.0.1", "pgbouncer"))
	in.Write(rowDesc("name", "pool_size"))
	in.Write(dataRow("pgbouncer", "2"))
	in.Write(rowDesc("type", "user", "database", "addr", "port", "id"))
	in.Write(dataRow("C", "alice", "postgres", "127.0.0.1", "41000", "7"))
	in.Write(dataRow("C", "alice", components.AlloyDBPgBouncerAlias, "127.0.0.1", "41001", "8"))
	in.Write(dataRow("S", "alice", "postgres", "127.0.0.1", "5432", "7"))
	in.Write(dataRow("C", "bob", "postgres", "127.0.0.1", "41002", "9"))
	var want bytes.Buffer
	want.Write(pgwire.Auth(0, nil))
	want.Write(rowDesc("database", "user", "cl_active"))
	want.Write(dataRow("alloydb_mcp_stats_1", "pgbouncer", "1"))
	want.Write(dataRow("postgres", "alice", "<null>"))
	want.Write(rowDesc("name", "host", "database"))
	want.Write(dataRow("alloydb_mcp_stats_1", "<null>", "alloydb_mcp_stats_1"))
	want.Write(dataRow("pgbouncer", "127.0.0.1", "pgbouncer"))
	want.Write(rowDesc("name", "pool_size"))
	want.Write(dataRow("pgbouncer", "2"))
	want.Write(rowDesc("type", "user", "database", "addr", "port", "id"))
	want.Write(dataRow("C", "alice", "postgres", "192.0.2.10", "50001", "7"))
	want.Write(dataRow("C", "alice", "pgbouncer", "127.0.0.1", "41001", "8"))
	want.Write(dataRow("S", "alice", "postgres", "127.0.0.1", "5432", "7"))
	want.Write(dataRow("C", "bob", "postgres", "127.0.0.1", "41002", "9"))
	s := &Server{}
	s.clients.addrs = map[string]map[string]string{"pooler:1": {"7": "192.0.2.10:50001"}, "other:1": {"9": "192.0.2.11:50002"}}
	var out bytes.Buffer
	if err := s.consoleRows(&out, &in, "alloydb_mcp_stats_1", "pooler:1"); err == nil || !strings.Contains(err.Error(), "EOF") {
		t.Fatalf("consoleRows ended with %v, want EOF", err)
	}
	if !bytes.Equal(out.Bytes(), want.Bytes()) {
		t.Errorf("consoleRows:\n%q\nwant:\n%q", out.Bytes(), want.Bytes())
	}
}
