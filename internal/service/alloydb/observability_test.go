package alloydb

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	alloydbpb "cloud.google.com/go/alloydb/apiv1/alloydbpb"
	betapb "cloud.google.com/go/alloydb/apiv1beta/alloydbpb"
	"google.golang.org/grpc/codes"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/fieldmaskpb"
)

// TestCheckObservability2353: Google's bounds (1024 to 100000 bytes, 0 to
// 200 plans a minute), and none on a secondary cluster.
func TestCheckObservability2353(t *testing.T) {
	obs := func(o *alloydbpb.Instance_ObservabilityInstanceConfig) *alloydbpb.Instance {
		return &alloydbpb.Instance{InstanceType: alloydbpb.Instance_PRIMARY, ObservabilityConfig: o}
	}
	primary := &alloydbpb.Cluster{ClusterType: alloydbpb.Cluster_PRIMARY}
	for _, tc := range []struct {
		in   *alloydbpb.Instance
		c    *alloydbpb.Cluster
		want codes.Code
	}{
		{&alloydbpb.Instance{}, primary, codes.OK},
		{obs(&alloydbpb.Instance_ObservabilityInstanceConfig{Enabled: proto.Bool(true)}), primary, codes.OK},
		{obs(&alloydbpb.Instance_ObservabilityInstanceConfig{MaxQueryStringLength: proto.Int32(1024)}), primary, codes.OK},
		{obs(&alloydbpb.Instance_ObservabilityInstanceConfig{MaxQueryStringLength: proto.Int32(100000)}), primary, codes.OK},
		{obs(&alloydbpb.Instance_ObservabilityInstanceConfig{MaxQueryStringLength: proto.Int32(1023)}), primary, codes.InvalidArgument},
		{obs(&alloydbpb.Instance_ObservabilityInstanceConfig{MaxQueryStringLength: proto.Int32(100001)}), primary, codes.InvalidArgument},
		{obs(&alloydbpb.Instance_ObservabilityInstanceConfig{QueryPlansPerMinute: proto.Int32(0)}), primary, codes.OK},
		{obs(&alloydbpb.Instance_ObservabilityInstanceConfig{QueryPlansPerMinute: proto.Int32(200)}), primary, codes.OK},
		{obs(&alloydbpb.Instance_ObservabilityInstanceConfig{QueryPlansPerMinute: proto.Int32(201)}), primary, codes.InvalidArgument},
		{obs(&alloydbpb.Instance_ObservabilityInstanceConfig{QueryPlansPerMinute: proto.Int32(-1)}), primary, codes.InvalidArgument},
		{obs(&alloydbpb.Instance_ObservabilityInstanceConfig{Enabled: proto.Bool(true)}), &alloydbpb.Cluster{ClusterType: alloydbpb.Cluster_SECONDARY},
			codes.FailedPrecondition},
		{obs(&alloydbpb.Instance_ObservabilityInstanceConfig{Enabled: proto.Bool(false)}), &alloydbpb.Cluster{ClusterType: alloydbpb.Cluster_SECONDARY},
			codes.OK},
	} {
		if got := code(checkObservability(tc.in, tc.c)); got != tc.want {
			t.Errorf("checkObservability(%v, %v) = %v, want %v", tc.in.GetObservabilityConfig(), tc.c.GetClusterType(), got, tc.want)
		}
	}
}

// TestStampObservability2353: Google's defaults for what a config leaves
// unset, track_wait_event_types output only, and no config made up.
func TestStampObservability2353(t *testing.T) {
	in := &alloydbpb.Instance{}
	stampObservability(in)
	if in.ObservabilityConfig != nil {
		t.Errorf("an instance without observability_config got %v", in.ObservabilityConfig)
	}
	in = &alloydbpb.Instance{ObservabilityConfig: &alloydbpb.Instance_ObservabilityInstanceConfig{Enabled: proto.Bool(true),
		TrackWaitEventTypes: proto.Bool(false), QueryPlansPerMinute: proto.Int32(0), PreserveComments: proto.Bool(true)}}
	stampObservability(in)
	want := &alloydbpb.Instance_ObservabilityInstanceConfig{Enabled: proto.Bool(true), PreserveComments: proto.Bool(true),
		TrackWaitEvents: proto.Bool(true), TrackWaitEventTypes: proto.Bool(true), MaxQueryStringLength: proto.Int32(10240),
		RecordApplicationTags: proto.Bool(false), QueryPlansPerMinute: proto.Int32(0), TrackActiveQueries: proto.Bool(false)}
	if !proto.Equal(in.ObservabilityConfig, want) {
		t.Errorf("stamped = %v, want %v", in.ObservabilityConfig, want)
	}
}

// TestEffectiveInsights2353: with advanced query insights on, their query
// length, plan sampling and tags replace Query insights'.
func TestEffectiveInsights2353(t *testing.T) {
	std := &alloydbpb.Instance_QueryInsightsInstanceConfig{QueryStringLength: 2048, QueryPlansPerMinute: proto.Uint32(7),
		RecordApplicationTags: proto.Bool(true), RecordClientAddress: proto.Bool(true)}
	in := &alloydbpb.Instance{QueryInsightsConfig: std}
	if got := EffectiveInsights(in); !proto.Equal(got, std) {
		t.Errorf("without advanced: %v", got)
	}
	in.ObservabilityConfig = &alloydbpb.Instance_ObservabilityInstanceConfig{Enabled: proto.Bool(true)}
	got := EffectiveInsights(in)
	if got.GetQueryStringLength() != 10240 || got.GetQueryPlansPerMinute() != 20 || got.GetRecordApplicationTags() || !got.GetRecordClientAddress() {
		t.Errorf("advanced defaults: %v", got)
	}
	in.ObservabilityConfig.MaxQueryStringLength, in.ObservabilityConfig.QueryPlansPerMinute = proto.Int32(50000), proto.Int32(150)
	in.ObservabilityConfig.RecordApplicationTags = proto.Bool(true)
	if got := EffectiveInsights(in); got.GetQueryStringLength() != 50000 || got.GetQueryPlansPerMinute() != 150 || !got.GetRecordApplicationTags() {
		t.Errorf("advanced settings: %v", got)
	}
	if std.GetQueryStringLength() != 2048 {
		t.Errorf("EffectiveInsights changed the instance's own config: %v", std)
	}
	if ActivityQuerySize(in) != 50000 || ActivityQuerySize(&alloydbpb.Instance{}) != 0 {
		t.Errorf("ActivityQuerySize = %d, %d", ActivityQuerySize(in), ActivityQuerySize(&alloydbpb.Instance{}))
	}
}

// TestObservabilityRestarts2353: on PostgreSQL 17 or earlier, turning it
// on or off, or its query length changed while on, restarts; PostgreSQL 18
// never does.
func TestObservabilityRestarts2353(t *testing.T) {
	cfg := func(on bool, length int32) *alloydbpb.Instance {
		return &alloydbpb.Instance{ObservabilityConfig: &alloydbpb.Instance_ObservabilityInstanceConfig{Enabled: proto.Bool(on),
			MaxQueryStringLength: proto.Int32(length)}}
	}
	for _, tc := range []struct {
		cur, next *alloydbpb.Instance
		v         alloydbpb.DatabaseVersion
		want      bool
	}{
		{&alloydbpb.Instance{}, cfg(true, 10240), alloydbpb.DatabaseVersion_POSTGRES_16, true},
		{cfg(true, 10240), cfg(false, 10240), alloydbpb.DatabaseVersion_POSTGRES_17, true},
		{cfg(true, 10240), cfg(true, 20000), alloydbpb.DatabaseVersion_POSTGRES_15, true},
		{cfg(false, 10240), cfg(false, 20000), alloydbpb.DatabaseVersion_POSTGRES_15, false},
		{cfg(true, 10240), cfg(true, 10240), alloydbpb.DatabaseVersion_POSTGRES_16, false},
		{&alloydbpb.Instance{}, cfg(true, 10240), alloydbpb.DatabaseVersion_POSTGRES_18, false},
		{cfg(true, 10240), cfg(true, 20000), alloydbpb.DatabaseVersion_POSTGRES_18, false},
	} {
		if got := observabilityRestarts(tc.cur, tc.next, tc.v); got != tc.want {
			t.Errorf("observabilityRestarts(%v -> %v, %v) = %v, want %v", tc.cur.GetObservabilityConfig(), tc.next.GetObservabilityConfig(), tc.v, got, tc.want)
		}
	}
}

// TestUpdateObservability2353, through the API on the fake engine: the
// update_mask path observability_config.enabled keeps the other settings,
// stamps the defaults and restarts a PostgreSQL 16 instance's server with
// the query length as track_activity_query_size; a bad length is refused.
func TestUpdateObservability2353(t *testing.T) {
	f := newFixture(t, Options{})
	ctx := context.Background()
	op, err := f.s.CreateCluster(ctx, &alloydbpb.CreateClusterRequest{Parent: loc, ClusterId: "c1", Cluster: &alloydbpb.Cluster{
		NetworkConfig: &alloydbpb.Cluster_NetworkConfig{Network: network}, DatabaseVersion: alloydbpb.DatabaseVersion_POSTGRES_16,
		InitialUser:            &alloydbpb.UserPassword{User: "postgres", Password: "pw"},
		ContinuousBackupConfig: &alloydbpb.ContinuousBackupConfig{Enabled: proto.Bool(false)}}})
	wait(t, f.s, op, err)
	op, err = f.s.CreateInstance(ctx, &alloydbpb.CreateInstanceRequest{Parent: cluster, InstanceId: "primary",
		Instance: &alloydbpb.Instance{InstanceType: alloydbpb.Instance_PRIMARY, MachineConfig: &alloydbpb.Instance_MachineConfig{CpuCount: 2},
			ObservabilityConfig: &alloydbpb.Instance_ObservabilityInstanceConfig{TrackActiveQueries: proto.Bool(true)}}})
	wait(t, f.s, op, err)
	name := cluster + "/instances/primary"
	server := serverName(name)
	f.eng.mu.Lock()
	f.eng.calls = nil
	f.eng.mu.Unlock()
	if _, err := f.s.UpdateInstance(ctx, &alloydbpb.UpdateInstanceRequest{Instance: &alloydbpb.Instance{Name: name,
		ObservabilityConfig: &alloydbpb.Instance_ObservabilityInstanceConfig{MaxQueryStringLength: proto.Int32(500)}},
		UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"observabilityConfig.maxQueryStringLength"}}}); code(err) != codes.InvalidArgument {
		t.Errorf("max_query_string_length 500: %v, want INVALID_ARGUMENT", err)
	}
	op, err = f.s.UpdateInstance(ctx, &alloydbpb.UpdateInstanceRequest{Instance: &alloydbpb.Instance{Name: name,
		ObservabilityConfig: &alloydbpb.Instance_ObservabilityInstanceConfig{Enabled: proto.Bool(true)}},
		UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"observability_config.enabled"}}})
	wait(t, f.s, op, err)
	in, err := f.s.GetInstance(ctx, &alloydbpb.GetInstanceRequest{Name: name})
	if err != nil {
		t.Fatal(err)
	}
	o := in.GetObservabilityConfig()
	if !o.GetEnabled() || !o.GetTrackActiveQueries() || !o.GetTrackWaitEvents() || o.GetMaxQueryStringLength() != 10240 || o.GetQueryPlansPerMinute() != 20 {
		t.Errorf("after enabling: %v", o)
	}
	if !f.eng.called("start " + server) {
		t.Errorf("enabling advanced query insights did not restart the PostgreSQL 16 server: %v", f.eng.calls)
	}
	f.eng.mu.Lock()
	size := f.eng.running[server].ActivityQuerySize
	f.eng.mu.Unlock()
	if size != 10240 {
		t.Errorf("the server's track_activity_query_size = %d, want 10240", size)
	}
	// Another setting alone does not restart.
	f.eng.mu.Lock()
	f.eng.calls = nil
	f.eng.mu.Unlock()
	op, err = f.s.UpdateInstance(ctx, &alloydbpb.UpdateInstanceRequest{Instance: &alloydbpb.Instance{Name: name,
		ObservabilityConfig: &alloydbpb.Instance_ObservabilityInstanceConfig{PreserveComments: proto.Bool(true)}},
		UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"observability_config.preserve_comments"}}})
	wait(t, f.s, op, err)
	if f.eng.called("start ") {
		t.Errorf("preserve_comments restarted the server: %v", f.eng.calls)
	}
	in, _ = f.s.GetInstance(ctx, &alloydbpb.GetInstanceRequest{Name: name})
	if !in.GetObservabilityConfig().GetPreserveComments() || !in.GetObservabilityConfig().GetEnabled() {
		t.Errorf("after preserve_comments: %v", in.GetObservabilityConfig())
	}
	if !Advanced(in) {
		t.Error("Advanced = false")
	}
	// v1beta's track_client_address by its update_mask path, kept across
	// a restart of the service.
	src := &alloydbpb.Instance{Name: name, ObservabilityConfig: &alloydbpb.Instance_ObservabilityInstanceConfig{}}
	SetTrackClientAddress(src.ObservabilityConfig, true)
	op, err = f.s.UpdateInstance(ctx, &alloydbpb.UpdateInstanceRequest{Instance: src,
		UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"observabilityConfig.trackClientAddress"}}})
	wait(t, f.s, op, err)
	if f.eng.called("start ") {
		t.Errorf("track_client_address restarted the server: %v", f.eng.calls)
	}
	again, err := NewServer(filepath.Join(f.dir, "alloydb.json"), filepath.Join(f.dir, "ca.json"), Options{Engine: f.eng,
		BackupsDir: filepath.Join(f.dir, "backups"), ConnectorHost: "127.0.0.1"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(again.Wait)
	in, err = again.GetInstance(ctx, &alloydbpb.GetInstanceRequest{Name: name})
	if v, ok := BetaObservabilityBool(in.GetObservabilityConfig(), ObservabilityTrackClientAddress); err != nil || !ok || !v ||
		!in.GetObservabilityConfig().GetPreserveComments() {
		t.Errorf("after a restart: %v %v (%v)", in.GetObservabilityConfig(), v, err)
	}
}

// TestStripComments2353: Store query comments off.
func TestStripComments2353(t *testing.T) {
	for q, want := range map[string]string{
		"SELECT 1 /* app='x' */":                  "SELECT 1",
		"SELECT /* a /* nested */ b */ 1":         "SELECT 1",
		"SELECT '/* not */' -- tail\nFROM t":      "SELECT '/* not */' \nFROM t",
		`SELECT "a--b" FROM t -- c`:               `SELECT "a--b" FROM t`,
		"/*action='list'*/SELECT name FROM items": "SELECT name FROM items",
		"SELECT 'it''s /* x */' /*c*/":            "SELECT 'it''s /* x */'",
		"UPDATE t SET a = 1/*x*/WHERE b = 2":      "UPDATE t SET a = 1 WHERE b = 2",
		"SELECT 1":                                "SELECT 1",
	} {
		if got := StripComments(q); got != want {
			t.Errorf("StripComments(%q) = %q, want %q", q, got, want)
		}
	}
}

// TestNormalizeQuery2353: constants become $n, after the parameters a
// query already has; names, quoted identifiers and comments stay.
func TestNormalizeQuery2353(t *testing.T) {
	for q, want := range map[string]string{
		"SELECT * FROM t WHERE id = 42 AND name = 'x'":       "SELECT * FROM t WHERE id = $1 AND name = $2",
		"SELECT * FROM t1 WHERE a = $1 AND b = 3.5e-2":       "SELECT * FROM t1 WHERE a = $1 AND b = $2",
		`SELECT "col 1" FROM t WHERE c = E'a\'b' AND d = -7`: `SELECT "col 1" FROM t WHERE c = $1 AND d = -$2`,
		"SELECT pg_sleep(600) /* app='x', n=5 */":            "SELECT pg_sleep($1) /* app='x', n=5 */",
		"INSERT INTO t2 VALUES (1, 'it''s'), (2, 'b')":       "INSERT INTO t2 VALUES ($1, $2), ($3, $4)",
		"SELECT a FROM t WHERE x IN ($2, 10) LIMIT 5":        "SELECT a FROM t WHERE x IN ($2, $3) LIMIT $4",
		"BEGIN": "BEGIN",
	} {
		if got := NormalizeQuery(q); got != want {
			t.Errorf("NormalizeQuery(%q) = %q, want %q", q, got, want)
		}
	}
}

// TestShownQuery2353: comments stripped with Store query comments off,
// and the text cut at the query length.
func TestShownQuery2353(t *testing.T) {
	in := &alloydbpb.Instance{ObservabilityConfig: &alloydbpb.Instance_ObservabilityInstanceConfig{Enabled: proto.Bool(true),
		MaxQueryStringLength: proto.Int32(1024)}}
	long := "SELECT /*c*/ " + strings.Repeat("x", 2000)
	got := ShownQuery(in, long)
	if len(got) != 1024 || strings.Contains(got, "/*c*/") {
		t.Errorf("ShownQuery = %d bytes %q...", len(got), got[:20])
	}
	in.ObservabilityConfig.PreserveComments = proto.Bool(true)
	if got := ShownQuery(in, "SELECT 1 /*c*/"); got != "SELECT 1 /*c*/" {
		t.Errorf("with Store query comments: %q", got)
	}
	// Standard Query insights keep the text as it is.
	if got := ShownQuery(&alloydbpb.Instance{}, "SELECT 1 /*c*/"); got != "SELECT 1 /*c*/" {
		t.Errorf("standard: %q", got)
	}
	if got := truncateBytes("aé", 2); got != "a" {
		t.Errorf("truncateBytes split a character: %q", got)
	}
}

// TestActiveDependencies2353: a process's blocked dependencies, up to
// three levels deep; the buckets of the Transaction durations scorecard.
func TestActiveDependencies2353(t *testing.T) {
	procs := map[int32]ActiveProcess{
		1: {PID: 1, Blocking: []int32{2}}, 2: {PID: 2, BlockedBy: []int32{1}, Blocking: []int32{3}},
		3: {PID: 3, BlockedBy: []int32{2}, Blocking: []int32{4}}, 4: {PID: 4, BlockedBy: []int32{3}, Blocking: []int32{5}},
		5: {PID: 5, BlockedBy: []int32{4}},
	}
	v := ActiveQueriesView{Processes: map[string]map[int32]ActiveProcess{"n": procs}}
	for _, p := range procs {
		p.NodeID = "n"
	}
	root := procs[1]
	root.NodeID = "n"
	deps := v.Dependencies(root)
	var got []string
	for _, d := range deps {
		got = append(got, itoa(d.Level)+":"+itoa(int(d.Process.PID)))
	}
	if strings.Join(got, " ") != "1:2 2:3 3:4" {
		t.Errorf("Dependencies = %v, want 1:2 2:3 3:4", got)
	}
	for s, want := range map[float64]string{0.5: "< 1 s", 1: "1 s - 10 s", 59: "10 s - 1 min", 300: "1 min - 10 min", 3600: "> 10 min"} {
		if got := TransactionBucket(s); got != want {
			t.Errorf("TransactionBucket(%v) = %q, want %q", s, got, want)
		}
	}
	if !(ActiveProcess{State: "idle in transaction"}).InTransaction() || (ActiveProcess{State: "idle"}).InTransaction() {
		t.Error("InTransaction")
	}
}

// TestObserveLoad2353: an active client backend's second is charged to
// its database, user, query and wait event (CPU when it waits on none); a
// wait is counted once while it lasts; without Wait event analysis the
// wait events are not kept; minutes over an hour old are dropped.
func TestObserveLoad2353(t *testing.T) {
	mi := MetricInstance{Name: "i", Observability: &alloydbpb.Instance_ObservabilityInstanceConfig{Enabled: proto.Bool(true),
		TrackWaitEvents: proto.Bool(true)}}
	st := newTelemetryState(mi)
	t0 := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	rows := []activityRow{
		{PID: 1, Backend: "client backend", State: "active", Database: "d", User: "u", QueryID: 7},
		{PID: 2, Backend: "client backend", State: "active", Database: "d", User: "u", QueryID: 8, WaitType: "Lock", WaitName: "transactionid"},
		{PID: 3, Backend: "client backend", State: "idle", Database: "d", User: "u", WaitType: "Client", WaitName: "ClientRead"},
		{PID: 4, Backend: "autovacuum worker", State: "active", WaitType: "LWLock", WaitName: "x"},
	}
	for i := 0; i < 3; i++ {
		st.observeActivity(rows, t0.Add(time.Duration(i)*time.Second))
	}
	load := st.loadSamples()
	if len(load) != 2 {
		t.Fatalf("load = %+v, want 2 keys", load)
	}
	for _, l := range load {
		switch l.QueryID {
		case 7:
			if l.WaitEventType != "CPU" || l.WaitEvent != "CPU" || l.Us != 3e6 || l.Waits != 0 {
				t.Errorf("CPU load = %+v", l)
			}
		case 8:
			if l.WaitEventType != "Lock" || l.WaitEvent != "transactionid" || l.Us != 3e6 || l.Waits != 1 {
				t.Errorf("Lock load = %+v", l)
			}
		}
	}
	// Past the hour the minutes are kept (a day), and the hours (30 days).
	st.observeActivity(rows, t0.Add(61*time.Minute))
	kept := false
	for _, l := range st.loadSamples() {
		kept = kept || l.Minute.Equal(t0)
	}
	if !kept {
		t.Error("a minute an hour old is not kept")
	}
	st.observeActivity(rows, t0.Add(24*time.Hour+time.Minute))
	for _, l := range st.loadSamples() {
		if l.Minute.Equal(t0) {
			t.Errorf("a minute over a day old is kept by minute: %+v", l)
		}
	}
	var hourUs float64
	for _, l := range st.loadHourSamples() {
		if l.Minute.Equal(t0) {
			hourUs += l.Us
		}
	}
	if hourUs < 6e6 {
		t.Errorf("the hour of t0 holds %v µs", hourUs)
	}
	st.observeActivity(rows, t0.Add(31*24*time.Hour))
	for _, l := range st.loadHourSamples() {
		if l.Minute.Equal(t0) {
			t.Errorf("an hour over 30 days old is kept: %+v", l)
		}
	}
	mi.Observability.TrackWaitEvents = proto.Bool(false)
	st = newTelemetryState(mi)
	st.observeActivity(rows, t0)
	for _, l := range st.loadSamples() {
		if l.WaitEventType != "" || l.WaitEvent != "" {
			t.Errorf("without Wait event analysis: %+v", l)
		}
	}
	// Standard Query insights keep no load.
	st = newTelemetryState(MetricInstance{Name: "i"})
	st.observeActivity(rows, t0)
	if len(st.loadSamples()) != 0 {
		t.Errorf("standard Query insights kept load: %+v", st.loadSamples())
	}
}

// TestBetaObservabilityFields2353: v1beta's track_client_address and
// assistive_experiences_enabled, unknown fields of v1's message, read,
// set and cleared by number; track_client_address set decides Store
// client IP addresses while advanced query insights are on.
func TestBetaObservabilityFields2353(t *testing.T) {
	o := &alloydbpb.Instance_ObservabilityInstanceConfig{Enabled: proto.Bool(true)}
	if _, ok := BetaObservabilityBool(o, ObservabilityTrackClientAddress); ok {
		t.Error("unset track_client_address reads as set")
	}
	SetTrackClientAddress(o, false)
	tr := true
	SetBetaObservabilityBool(o, ObservabilityAssistive, &tr)
	if v, ok := BetaObservabilityBool(o, ObservabilityTrackClientAddress); !ok || v {
		t.Errorf("track_client_address = %v %v, want false set", v, ok)
	}
	in := &alloydbpb.Instance{QueryInsightsConfig: &alloydbpb.Instance_QueryInsightsInstanceConfig{RecordClientAddress: proto.Bool(true)},
		ObservabilityConfig: o}
	if EffectiveInsights(in).GetRecordClientAddress() {
		t.Error("track_client_address false: client addresses still recorded")
	}
	SetTrackClientAddress(o, true)
	in.QueryInsightsConfig.RecordClientAddress = proto.Bool(false)
	if !EffectiveInsights(in).GetRecordClientAddress() {
		t.Error("track_client_address true: client addresses not recorded")
	}
	o.Enabled = proto.Bool(false)
	if EffectiveInsights(in).GetRecordClientAddress() {
		t.Error("advanced off: track_client_address followed")
	}
	if v, ok := BetaObservabilityBool(o, ObservabilityAssistive); !ok || !v {
		t.Errorf("assistive_experiences_enabled = %v %v", v, ok)
	}
	// Through v1beta's own message: the same bytes.
	b, err := proto.Marshal(o)
	if err != nil {
		t.Fatal(err)
	}
	beta := &betapb.Instance_ObservabilityInstanceConfig{}
	if err := proto.Unmarshal(b, beta); err != nil || !beta.GetTrackClientAddress() || !beta.GetAssistiveExperiencesEnabled() || beta.TrackClientAddress == nil {
		t.Errorf("v1beta reads %v (%v)", beta, err)
	}
	// An update_mask path of v1beta's.
	dst := &alloydbpb.Instance{ObservabilityConfig: &alloydbpb.Instance_ObservabilityInstanceConfig{Enabled: proto.Bool(true)}}
	if err := setObservabilityField(dst, in, "track_client_address"); err != nil {
		t.Fatal(err)
	}
	if v, ok := BetaObservabilityBool(dst.GetObservabilityConfig(), ObservabilityTrackClientAddress); !ok || !v {
		t.Errorf("after the path: %v %v", v, ok)
	}
	if _, ok := BetaObservabilityBool(dst.GetObservabilityConfig(), ObservabilityAssistive); ok {
		t.Error("the path copied another field")
	}
	if err := setObservabilityField(dst, &alloydbpb.Instance{}, "track_client_address"); err != nil {
		t.Fatal(err)
	}
	if _, ok := BetaObservabilityBool(dst.GetObservabilityConfig(), ObservabilityTrackClientAddress); ok {
		t.Error("the path with no value did not clear it")
	}
}
