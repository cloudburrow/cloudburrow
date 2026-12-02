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

// LoadSample is one minute's load of one key.
type LoadSample struct {
	Minute time.Time
	LoadKey
	LoadValue
}

// loadWindow is how many minutes of load are kept: the dashboard's hour.
const loadWindow = 60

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
	minute := now.Truncate(time.Minute).Unix()
	m := st.load[minute]
	if m == nil {
		m = map[LoadKey]*LoadValue{}
		st.load[minute] = m
		for t := range st.load {
			if t <= minute-loadWindow*60 {
				delete(st.load, t)
			}
		}
	}
	v := m[k]
	if v == nil {
		if len(m) >= maxLatencyKeys {
			return
		}
		v = &LoadValue{}
		m[k] = v
	}
	v.Us += float64(us)
	if r.WaitType != "" && k.WaitEventType != "" && st.lastWait[r.PID] != [2]string{r.WaitType, r.WaitName} {
		v.Waits++
	}
}

// loadSamples are the load kept, oldest minute first. The caller holds
// st.mu.
func (st *telemetryState) loadSamples() []LoadSample {
	var out []LoadSample
	for t, m := range st.load {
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
