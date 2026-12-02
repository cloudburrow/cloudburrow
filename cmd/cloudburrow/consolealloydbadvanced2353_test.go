package main

import (
	"context"
	"fmt"
	"math"
	"strings"
	"testing"
	"time"

	alloydbpb "cloud.google.com/go/alloydb/apiv1/alloydbpb"
	"google.golang.org/protobuf/proto"

	"github.com/cloudburrow/cloudburrow/internal/service/alloydb"
)

// TestConsoleAlloyDBAdvancedEdit2353: with Enable advanced query insights
// features for AlloyDB checked, Edit's settings are Google's, in Google's
// order; turning it on asks "Changes require restart" on PostgreSQL 17 or
// earlier only; a secondary cluster cannot.
func TestConsoleAlloyDBAdvancedEdit2353(t *testing.T) {
	in := &alloydbpb.Instance{Name: "projects/p/locations/l/clusters/c/instances/primary", InstanceType: alloydbpb.Instance_PRIMARY}
	a := alloyDBEditInsightsAction(&alloydbpb.Cluster{DatabaseVersion: alloydbpb.DatabaseVersion_POSTGRES_16}, in)
	var labels []string
	var adv struct{ confirm, title, button, value string }
	for _, f := range a.Fields[1:] {
		if strings.HasPrefix(f.ShowWhen, "!advanced") {
			continue
		}
		labels = append(labels, f.Label)
		if f.Name == "advanced" {
			adv.confirm, adv.title, adv.button, adv.value = f.Confirm, f.ConfirmTitle, f.ConfirmButton, f.ConfirmValue
		}
	}
	want := "Enable advanced query insights features for AlloyDB|Wait event analysis|Active query analysis|Store query comments|" +
		"Store client IP addresses|Store application tags|Query plan sampling|Maximum sampling rate|Query lengths|" +
		"Enable index advisor|Enable recommendations|Refresh frequency (hours)"
	if got := strings.Join(labels, "|"); got != want {
		t.Errorf("advanced fields = %s\nwant %s", got, want)
	}
	if adv.title != "Changes require restart" || adv.button != "Confirm and restart" || adv.value != "true" || adv.confirm == "" {
		t.Errorf("PostgreSQL 16's restart prompt = %+v", adv)
	}
	for _, f := range alloyDBAdvancedFields(&alloydbpb.Cluster{DatabaseVersion: alloydbpb.DatabaseVersion_POSTGRES_18}, in) {
		if f.Name == "advanced" && f.Confirm != "" {
			t.Errorf("PostgreSQL 18 asks for a restart: %+v", f)
		}
	}
	on := &alloydbpb.Instance{Name: in.GetName(), ObservabilityConfig: &alloydbpb.Instance_ObservabilityInstanceConfig{Enabled: proto.Bool(true),
		TrackActiveQueries: proto.Bool(true), MaxQueryStringLength: proto.Int32(20000), QueryPlansPerMinute: proto.Int32(0)}}
	for _, f := range alloyDBAdvancedFields(&alloydbpb.Cluster{DatabaseVersion: alloydbpb.DatabaseVersion_POSTGRES_16}, on) {
		switch f.Name {
		case "advanced":
			if f.Default != "true" || f.Confirm != "" {
				t.Errorf("an instance with it on: %+v", f)
			}
		case "trackActiveQueries", "trackWaitEvents":
			if f.Default != "true" {
				t.Errorf("%s = %q, want true", f.Name, f.Default)
			}
		case "advQueryStringLength":
			if f.Default != "20000" {
				t.Errorf("Query lengths = %q", f.Default)
			}
		case "advPlanSampling":
			if f.Default != "false" {
				t.Errorf("Query plan sampling with 0 plans = %q", f.Default)
			}
		}
	}
	for _, f := range alloyDBAdvancedFields(&alloydbpb.Cluster{ClusterType: alloydbpb.Cluster_SECONDARY}, in) {
		if f.Name == "advanced" && f.Unavailable == "" {
			t.Error("a secondary cluster's instance can turn advanced query insights on")
		}
	}
}

// TestConsoleAlloyDBAdvancedConfig2353: Edit's values as the API's
// observability_config, within Google's bounds.
func TestConsoleAlloyDBAdvancedConfig2353(t *testing.T) {
	if o, err := alloyDBAdvancedConfig(map[string]string{"advanced": "false"}); o != nil || err != nil {
		t.Errorf("off: %v, %v", o, err)
	}
	o, err := alloyDBAdvancedConfig(map[string]string{"advanced": "true", "trackWaitEvents": "true", "trackActiveQueries": "true",
		"preserveComments": "false", "advRecordApplicationTags": "true", "advPlanSampling": "true", "advQueryPlansPerMinute": "150",
		"advQueryStringLength": "4096"})
	if err != nil {
		t.Fatal(err)
	}
	want := &alloydbpb.Instance_ObservabilityInstanceConfig{Enabled: proto.Bool(true), TrackWaitEvents: proto.Bool(true),
		TrackActiveQueries: proto.Bool(true), PreserveComments: proto.Bool(false), RecordApplicationTags: proto.Bool(true),
		QueryPlansPerMinute: proto.Int32(150), MaxQueryStringLength: proto.Int32(4096)}
	if !proto.Equal(o, want) {
		t.Errorf("config = %v, want %v", o, want)
	}
	o, _ = alloyDBAdvancedConfig(map[string]string{"advanced": "true", "advQueryStringLength": "10240"})
	if o.GetQueryPlansPerMinute() != 0 || o.QueryPlansPerMinute == nil {
		t.Errorf("plan sampling off: %v", o)
	}
	for _, bad := range []map[string]string{{"advanced": "true", "advQueryStringLength": "1000"},
		{"advanced": "true", "advQueryStringLength": "100001"},
		{"advanced": "true", "advQueryStringLength": "2048", "advPlanSampling": "true", "advQueryPlansPerMinute": "201"}} {
		if _, err := alloyDBAdvancedConfig(bad); err == nil {
			t.Errorf("%v was taken", bad)
		}
	}
}

// TestConsoleAlloyDBLoadChart2353: the Database load chart's top ten, or
// nine and Others, each value's seconds of work a second, with the CPU
// capacity; the table's ranking by load.
func TestConsoleAlloyDBLoadChart2353(t *testing.T) {
	now := time.Date(2026, 12, 1, 10, 30, 30, 0, time.UTC)
	minute := now.Truncate(time.Minute).Add(-time.Minute)
	var load []alloydb.LoadSample
	for i := 0; i < 12; i++ {
		load = append(load, alloydb.LoadSample{Minute: minute, LoadKey: alloydb.LoadKey{Database: fmt.Sprintf("db%02d", i), User: "u",
			QueryID: int64(i + 1), WaitEventType: "CPU", WaitEvent: "CPU"}, LoadValue: alloydb.LoadValue{Us: float64(12-i) * 6e6}})
	}
	series := alloyDBLoadChart("database", load, func(k string) string { return k }, 4, now, alloyDBLoadRanges[0])
	if len(series) != 11 || series[0].Label != "CPU capacity" || series[1].Label != "db00" || series[10].Label != "Others" {
		var names []string
		for _, s := range series {
			names = append(names, s.Label)
		}
		t.Fatalf("series = %v", names)
	}
	at := minute.Format(time.RFC3339)
	value := func(s int) float64 {
		for _, p := range series[s].Points {
			if p.At == at && p.Value != nil {
				return *p.Value
			}
		}
		return -1
	}
	// db00: 72 s of work in a minute, 1.2 a second; Others: db09 to db11,
	// (3 + 2 + 1) * 6 s.
	if value(0) != 4 || value(1) != 1.2 || value(10) != 0.6 {
		t.Errorf("values: capacity %v, db00 %v, Others %v", value(0), value(1), value(10))
	}
	keys, us, _, total := alloyDBRankLoad("queries", load)
	if keys[0] != "1" || us["1"] != 72e6 || total != 468e6 {
		t.Errorf("rank = %v %v %v", keys[:2], us["1"], total)
	}
	if got := alloyDBLoadShare(us["1"], total); got != "15.4%" {
		t.Errorf("share = %s", got)
	}
	// Ten values or fewer: no Others.
	if s := alloyDBLoadChart("wait-events", load, func(k string) string { return k }, 4, now, alloyDBLoadRanges[0]); len(s) != 2 || s[1].Label != "CPU (CPU)" {
		t.Errorf("one wait event: %+v", s)
	}
}

// TestConsoleAlloyDBLoadRanges2353: the dashboard's longer time ranges:
// 6 hours and a day read the minutes (5- and 15-minute points), 7 and 30
// days the hours (1- and 6-hour points); load before the range is left
// out; an unknown range is the hour; the picker names Google's choices.
func TestConsoleAlloyDBLoadRanges2353(t *testing.T) {
	now := time.Date(2026, 12, 1, 10, 30, 30, 0, time.UTC)
	key := alloydb.LoadKey{Database: "d", User: "u", QueryID: 1, WaitEventType: "CPU", WaitEvent: "CPU"}
	minutes := []alloydb.LoadSample{
		{Minute: now.Truncate(time.Minute).Add(-5 * time.Hour), LoadKey: key, LoadValue: alloydb.LoadValue{Us: 300e6}},
		{Minute: now.Truncate(time.Minute).Add(-2 * time.Hour), LoadKey: key, LoadValue: alloydb.LoadValue{Us: 60e6}},
	}
	hours := []alloydb.LoadSample{
		{Minute: now.Truncate(time.Hour).Add(-5 * 24 * time.Hour), LoadKey: key, LoadValue: alloydb.LoadValue{Us: 3600e6}},
		{Minute: now.Truncate(time.Hour).Add(-20 * 24 * time.Hour), LoadKey: key, LoadValue: alloydb.LoadValue{Us: 7200e6}},
	}
	sum := func(r alloyDBLoadRange) (float64, int) {
		var us float64
		in := alloyDBInRange(minutes, hours, r, now)
		for _, l := range in {
			us += l.Us
		}
		return us, len(in)
	}
	for _, tc := range []struct {
		id     string
		us     float64
		points int
	}{{"1h", 0, 60}, {"6h", 360e6, 72}, {"1d", 360e6, 96}, {"7d", 3600e6, 168}, {"30d", 10800e6, 120}} {
		r, err := alloyDBRangeOf(tc.id, now)
		if err != nil || r.ID != tc.id {
			t.Fatalf("range %q = %+v", tc.id, r)
		}
		if us, _ := sum(r); us != tc.us {
			t.Errorf("%s: load %v, want %v", tc.id, us, tc.us)
		}
		series := alloyDBLoadChart("database", alloyDBInRange(minutes, hours, r, now), func(k string) string { return k }, 2, now, r)
		if len(series[0].Points) != tc.points {
			t.Errorf("%s: %d points, want %d", tc.id, len(series[0].Points), tc.points)
		}
		if tc.us > 0 {
			var total float64
			for _, p := range series[1].Points {
				total += *p.Value * r.Step.Seconds()
			}
			if math.Abs(total-tc.us/1e6) > 1e-6 {
				t.Errorf("%s: the chart's seconds of work %v, want %v", tc.id, total, tc.us/1e6)
			}
		}
	}
	// 7 days: the 5-day-old hour is one point, an hour of work over the
	// hour's step: 1 session.
	r, _ := alloyDBRangeOf("7d", now)
	series := alloyDBLoadChart("database", alloyDBInRange(minutes, hours, r, now), func(k string) string { return k }, 2, now, r)
	at := now.Truncate(time.Hour).Add(-5 * 24 * time.Hour).Format(time.RFC3339)
	for _, p := range series[1].Points {
		if p.At == at && *p.Value != 1 {
			t.Errorf("7 days at %s = %v, want 1", at, *p.Value)
		}
	}
	if r, err := alloyDBRangeOf("2y", now); err == nil || r.ID != "1h" {
		t.Errorf("an unknown range: %+v, %v", r, err)
	}
	if r, err := alloyDBRangeOf("", now); err != nil || r.ID != "1h" {
		t.Errorf("no range: %+v, %v", r, err)
	}
	seven, _ := alloyDBRangeOf("7d", now)
	sc := alloyDBRangePicker("qi-primary-range", seven)
	var labels []string
	for _, o := range sc.Options {
		labels = append(labels, o.Label)
	}
	if sc.Selected != "7d" || sc.Default != "1h" || sc.Label != "Time range" || !sc.Custom ||
		strings.Join(labels, ",") != "1 hour,6 hours,1 day,7 days,30 days,Custom range" {
		t.Errorf("picker = %+v", sc)
	}

	// A custom range: its own start and end, the step by its span, the
	// hours past a day back, held within the 30 days kept and now.
	for _, tc := range []struct {
		v          string
		step       time.Duration
		hours      bool
		points     int
		start, end time.Time
		us         float64
	}{
		// 6 to 1 hours ago: the minutes, 5-minute steps; the 5-hour-old
		// minute is in it, the 2-hour-old one too.
		{"custom:2026-12-01T04:30:30Z/2026-12-01T09:30:30Z", 5 * time.Minute, false, 61,
			time.Date(2026, 12, 1, 4, 30, 30, 0, time.UTC), time.Date(2026, 12, 1, 9, 30, 30, 0, time.UTC), 360e6},
		// 21 to 4 days ago: the hours, 6-hour steps; the 20- and 5-day-old
		// hours.
		{"custom:2026-11-10T10:00:00Z/2026-11-27T10:00:00Z", 6 * time.Hour, true, 69,
			time.Date(2026, 11, 10, 10, 0, 0, 0, time.UTC), time.Date(2026, 11, 27, 10, 0, 0, 0, time.UTC), 10800e6},
		// 10 to 4 days ago: only the 5-day-old hour.
		{"custom:2026-11-21T10:00:00Z/2026-11-27T10:00:00Z", time.Hour, true, 145,
			time.Date(2026, 11, 21, 10, 0, 0, 0, time.UTC), time.Date(2026, 11, 27, 10, 0, 0, 0, time.UTC), 3600e6},
		// Past now and past the 30 days: held to them.
		{"custom:2025-01-01T00:00:00Z/2027-01-01T00:00:00Z", 6 * time.Hour, true, 121,
			now.Add(-30 * 24 * time.Hour), now, 10800e6},
	} {
		r, err := alloyDBRangeOf(tc.v, now)
		if err != nil || r.ID != "custom" || r.Step != tc.step || r.Hours != tc.hours || !r.Start.Equal(tc.start) || !r.End.Equal(tc.end) {
			t.Errorf("%s: %+v, %v", tc.v, r, err)
			continue
		}
		in := alloyDBInRange(minutes, hours, r, now)
		var us float64
		for _, l := range in {
			us += l.Us
		}
		if us != tc.us {
			t.Errorf("%s: load %v, want %v", tc.v, us, tc.us)
		}
		series := alloyDBLoadChart("database", in, func(k string) string { return k }, 2, now, r)
		if len(series[0].Points) != tc.points {
			t.Errorf("%s: %d points, want %d", tc.v, len(series[0].Points), tc.points)
		}
		if sc := alloyDBRangePicker("k", r); sc.Selected != "custom:"+tc.start.Format(time.RFC3339)+"/"+tc.end.Format(time.RFC3339) {
			t.Errorf("%s: the picker's selection %q", tc.v, sc.Selected)
		}
	}
	for _, bad := range []string{"custom:", "custom:2026-12-01T10:00:00Z", "custom:2026-12-01T10:00:00Z/2026-12-01T09:00:00Z",
		"custom:yesterday/today", "custom:2020-01-01T00:00:00Z/2020-01-02T00:00:00Z"} {
		if r, err := alloyDBRangeOf(bad, now); err == nil || r.ID != "1h" {
			t.Errorf("%q: %+v, %v; want refused, the hour", bad, r, err)
		}
	}
}

// TestConsoleAlloyDBTerminateAction2353: an Active queries row's
// Terminate connection, addressed as [cluster, "active", instance, node,
// pid], asks with Google's title and Confirm.
func TestConsoleAlloyDBTerminateAction2353(t *testing.T) {
	p := alloyDBProvider{}
	acts := p.DetailActions(context.Background(), "p", []string{"projects/p/locations/l/clusters/c", "active", "primary", "node-1", "4242"})
	if len(acts) != 1 || acts[0].ID != "terminate-connection" || acts[0].Label != "Terminate connection" || acts[0].ConfirmTitle != "Terminate connection" ||
		acts[0].Submit != "Confirm" || !acts[0].Destructive || !strings.Contains(acts[0].Confirm, "4242") {
		t.Errorf("DetailActions = %+v", acts)
	}
	if acts := p.DetailActions(context.Background(), "p", []string{"c", "active", "primary", "node-1", "x"}); acts != nil {
		t.Errorf("a bad process ID: %+v", acts)
	}
}
