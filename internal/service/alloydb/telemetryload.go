package alloydb

// Advanced query insights' database load (#2353): each pg_stat_activity
// sample (every second, telemetry.go) charges the time since the last one
// to each active client backend's database, user, query, and wait event
// type and wait event (CPU for one not waiting, as Google's Database load
// counts "CPU seconds of work", its scheduler wait included). The
// dashboard's Database load by Query, Wait event type, Wait event,
// Database or User sums them; its Wait event types and Wait events tables
// count a wait once per process from the sample it is first seen at. With
// Wait event analysis (track_wait_events) off the wait events are not
// recorded.
//
// The load is kept by minute for a day and by hour for 30 days, so the
// dashboard's time ranges past the hour (6 hours, 1 day, 7 days and 30
// days) have it: the minutes for the ranges up to a day, the hours past
// it. Both are the collector's, in memory, since the dashboard was reset.

import (
	"sort"
	"time"
)

// LoadKey is one dimension set of the database load.
type LoadKey struct {
	Database, User string
	QueryID        int64
	// WaitEventType and WaitEvent are the process's, CPU for none; both
	// empty with Wait event analysis off.
	WaitEventType, WaitEvent string
}

// LoadValue is a key's load in one minute: microseconds of work and the
// waits that began.
type LoadValue struct {
	Us    float64
	Waits int64
}

// LoadSample is one minute's (or, in Telemetry.LoadHours, one hour's)
// load of one key.
type LoadSample struct {
	// Minute is the minute's (or hour's) start.
	Minute time.Time
	LoadKey
	LoadValue
}

// loadWindow is how many minutes of load are kept by minute (a day), and
// loadHourWindow how many hours by hour (30 days).
const (
	loadWindow     = 24 * 60
	loadHourWindow = 30 * 24
	// maxLoadEntries bounds the keys kept across every minute or hour.
	maxLoadEntries = 200000
)

// observeLoad charges us microseconds to an active client backend r. The
// caller holds st.mu.
func (st *telemetryState) observeLoad(r activityRow, now time.Time, us int64) {
	k := LoadKey{Database: r.Database, User: r.User, QueryID: r.QueryID}
	if st.instance.Observability.GetTrackWaitEvents() {
		k.WaitEventType, k.WaitEvent = r.WaitType, r.WaitName
		if k.WaitEventType == "" {
			k.WaitEventType, k.WaitEvent = "CPU", "CPU"
		}
	}
	waits := int64(0)
	if r.WaitType != "" && k.WaitEventType != "" && st.lastWait[r.PID] != [2]string{r.WaitType, r.WaitName} {
		waits = 1
	}
	if st.loadHours == nil {
		st.loadHours = map[int64]map[LoadKey]*LoadValue{}
	}
	st.loadEntries += chargeLoad(st.load, now.Truncate(time.Minute).Unix(), 60, loadWindow, k, us, waits, st.loadEntries)
	st.loadEntries += chargeLoad(st.loadHours, now.Truncate(time.Hour).Unix(), 3600, loadHourWindow, k, us, waits, st.loadEntries)
}

// chargeLoad adds us and waits to key k of bucket at in by (buckets step
// seconds long, window of them kept), dropping the buckets past the
// window when a new one starts; it returns the change in keys kept.
func chargeLoad(by map[int64]map[LoadKey]*LoadValue, at, step int64, window int, k LoadKey, us, waits int64, entries int) int {
	delta := 0
	m := by[at]
	if m == nil {
		m = map[LoadKey]*LoadValue{}
		by[at] = m
		for t, old := range by {
			if t <= at-int64(window)*step {
				delta -= len(old)
				delete(by, t)
			}
		}
	}
	v := m[k]
	if v == nil {
		if len(m) >= maxLatencyKeys || entries+delta >= maxLoadEntries {
			return delta
		}
		v = &LoadValue{}
		m[k] = v
		delta++
	}
	v.Us += float64(us)
	v.Waits += waits
	return delta
}

// loadSamples are the load kept by minute, oldest minute first, and
// loadHourSamples by hour. The caller holds st.mu.
func (st *telemetryState) loadSamples() []LoadSample { return samplesOf(st.load) }

func (st *telemetryState) loadHourSamples() []LoadSample { return samplesOf(st.loadHours) }

func samplesOf(by map[int64]map[LoadKey]*LoadValue) []LoadSample {
	var out []LoadSample
	for t, m := range by {
		for k, v := range m {
			out = append(out, LoadSample{Minute: time.Unix(t, 0).UTC(), LoadKey: k, LoadValue: *v})
		}
	}
	sort.Slice(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if !a.Minute.Equal(b.Minute) {
			return a.Minute.Before(b.Minute)
		}
		if a.Database != b.Database {
			return a.Database < b.Database
		}
		if a.User != b.User {
			return a.User < b.User
		}
		if a.QueryID != b.QueryID {
			return a.QueryID < b.QueryID
		}
		if a.WaitEventType != b.WaitEventType {
			return a.WaitEventType < b.WaitEventType
		}
		return a.WaitEvent < b.WaitEvent
	})
	return out
}
