package alloydb

// Advanced query insights (#2353): an instance's observability_config, as
// Google documents it (docs re-read 2026-12-01:
// https://docs.cloud.google.com/alloydb/docs/using-advanced-query-insights,
// https://docs.cloud.google.com/alloydb/docs/monitor-active-queries):
//
//   - enabled turns it on. Saving it restarts an instance of a cluster
//     compatible with PostgreSQL 17 or earlier ("A restart is not required
//     for clusters compatible with PostgreSQL 18 or later"), as does a new
//     max_query_string_length while it is on; the dashboard resets.
//   - track_wait_events (Wait event analysis, on by default),
//     track_active_queries (Active query analysis, off), preserve_comments
//     (Store query comments, off), record_application_tags (Store
//     application tags, off), query_plans_per_minute (Query plan sampling,
//     20 by default, 0 to 200, 0 off) and max_query_string_length (Query
//     lengths, 10240 bytes by default, 1024 to 100000);
//     track_wait_event_types is output only, on.
//   - It cannot be enabled on a secondary cluster.
//
// While it is on, the instance's Query insights follow these settings in
// place of query_insights_config's query_string_length,
// query_plans_per_minute and record_application_tags, its dashboard
// breaks the database load down by query, wait event type, wait event,
// database and user (the collector's pg_stat_activity samples, every
// second), and, with track_active_queries, its Active queries view lists
// the running transactions (ActiveQueries) and terminates their
// connections (TerminateConnection). Its metrics stay the standard Query
// insights' ("Standard query insights metrics remain available in Metrics
// Explorer").

import (
	"context"
	"sort"
	"strings"

	alloydbpb "cloud.google.com/go/alloydb/apiv1/alloydbpb"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"

	"github.com/cloudburrow/cloudburrow/internal/apierror"
)

// Advanced query insights' defaults and bounds.
const (
	ObservabilityDefaultQueryLength = 10240
	ObservabilityMinQueryLength     = 1024
	ObservabilityMaxQueryLength     = 100000
	ObservabilityDefaultPlans       = 20
	ObservabilityMaxPlans           = 200
	// MaxActiveTransactions is the Active queries view's Longest running
	// transactions: its top 50.
	MaxActiveTransactions = 50
	// activeDependencyDepth is how deep a process's blocked dependencies
	// are listed: "up to three levels deep".
	activeDependencyDepth = 3
)

// checkObservability holds observability_config to Google's bounds: a
// query length of 1024 to 100000 bytes and 0 to 200 query plans a minute,
// and no advanced query insights on a secondary cluster ("you can't
// enable advanced query insights on secondary clusters").
// UNVERIFIED (docs re-read 2026-12-01): Google's messages and codes.
// https://docs.cloud.google.com/alloydb/docs/using-advanced-query-insights
func checkObservability(in *alloydbpb.Instance, c *alloydbpb.Cluster) error {
	o := in.GetObservabilityConfig()
	if o == nil {
		return nil
	}
	if o.MaxQueryStringLength != nil {
		if n := o.GetMaxQueryStringLength(); n < ObservabilityMinQueryLength || n > ObservabilityMaxQueryLength {
			return apierror.InvalidArgument("observability_config.max_query_string_length must be between %d and %d, got %d",
				ObservabilityMinQueryLength, ObservabilityMaxQueryLength, n)
		}
	}
	if o.QueryPlansPerMinute != nil {
		if n := o.GetQueryPlansPerMinute(); n < 0 || n > ObservabilityMaxPlans {
			return apierror.InvalidArgument("observability_config.query_plans_per_minute must be between 0 and %d, got %d", ObservabilityMaxPlans, n)
		}
	}
	if o.GetEnabled() && (in.GetInstanceType() == alloydbpb.Instance_SECONDARY || c.GetClusterType() == alloydbpb.Cluster_SECONDARY) {
		return apierror.FailedPrecondition("advanced query insights cannot be enabled on a secondary cluster's instance: enable them on the primary cluster")
	}
	return nil
}

// stampObservability gives an instance's observability_config Google's
// defaults for what it leaves unset, and its output-only
// track_wait_event_types. An instance without one is left without one.
// UNVERIFIED (docs re-read 2026-12-01): whether Google returns the config
// for an instance that never set it.
func stampObservability(in *alloydbpb.Instance) {
	o := in.GetObservabilityConfig()
	if o == nil {
		return
	}
	if o.Enabled == nil {
		o.Enabled = proto.Bool(false)
	}
	if o.PreserveComments == nil {
		o.PreserveComments = proto.Bool(false)
	}
	if o.TrackWaitEvents == nil {
		o.TrackWaitEvents = proto.Bool(true)
	}
	o.TrackWaitEventTypes = proto.Bool(true)
	if o.MaxQueryStringLength == nil {
		o.MaxQueryStringLength = proto.Int32(ObservabilityDefaultQueryLength)
	}
	if o.RecordApplicationTags == nil {
		o.RecordApplicationTags = proto.Bool(false)
	}
	if o.QueryPlansPerMinute == nil {
		o.QueryPlansPerMinute = proto.Int32(ObservabilityDefaultPlans)
	}
	if o.TrackActiveQueries == nil {
		o.TrackActiveQueries = proto.Bool(false)
	}
}

// setObservabilityField applies one update_mask path under
// observability_config (observability_config.enabled): src's value of the
// field, or none when src leaves it unset, keeping dst's others.
func setObservabilityField(dst, src *alloydbpb.Instance, field string) error {
	if dst.ObservabilityConfig == nil {
		dst.ObservabilityConfig = &alloydbpb.Instance_ObservabilityInstanceConfig{}
	}
	d := dst.ObservabilityConfig.ProtoReflect()
	fd := d.Descriptor().Fields().ByName(protoreflect.Name(field))
	if num, ok := betaObservabilityFields[field]; ok && fd == nil {
		// v1beta's own (track_client_address, assistive_experiences_enabled):
		// unknown fields of v1's message, copied by number.
		v, set := BetaObservabilityBool(src.GetObservabilityConfig(), num)
		var p *bool
		if set {
			p = &v
		}
		SetBetaObservabilityBool(dst.ObservabilityConfig, num, p)
		return nil
	}
	if fd == nil || strings.Contains(field, ".") {
		return apierror.InvalidArgument("update_mask path %q is not a field of observability_config", "observability_config."+field)
	}
	if s := src.GetObservabilityConfig(); s != nil && s.ProtoReflect().Has(fd) {
		d.Set(fd, s.ProtoReflect().Get(fd))
	} else {
		d.Clear(fd)
	}
	return nil
}

// observabilityRestarts is whether an update from cur to next restarts the
// instance: advanced query insights turned on or off, or their query
// length changed while on, on a cluster compatible with PostgreSQL 17 or
// earlier.
func observabilityRestarts(cur, next *alloydbpb.Instance, version alloydbpb.DatabaseVersion) bool {
	if version >= alloydbpb.DatabaseVersion_POSTGRES_18 {
		return false
	}
	was, now := cur.GetObservabilityConfig(), next.GetObservabilityConfig()
	if was.GetEnabled() != now.GetEnabled() {
		return true
	}
	return now.GetEnabled() && observabilityLength(was) != observabilityLength(now)
}

func observabilityLength(o *alloydbpb.Instance_ObservabilityInstanceConfig) int {
	if o == nil || o.MaxQueryStringLength == nil {
		return ObservabilityDefaultQueryLength
	}
	return int(o.GetMaxQueryStringLength())
}

// Advanced is whether in has advanced query insights on.
func Advanced(in *alloydbpb.Instance) bool { return in.GetObservabilityConfig().GetEnabled() }

// EffectiveInsights is the Query insights configuration in's readings
// follow: query_insights_config, or, with advanced query insights on,
// observability_config's query length, plan sampling and application
// tags in its place, and its client address tracking (v1beta's
// track_client_address, "Enable to track client IP addresses and analyze
// that data") when it is set; unset, Store client IP addresses stays
// query_insights_config's.
func EffectiveInsights(in *alloydbpb.Instance) *alloydbpb.Instance_QueryInsightsInstanceConfig {
	return effectiveInsights(in.GetQueryInsightsConfig(), in.GetObservabilityConfig())
}

func effectiveInsights(q *alloydbpb.Instance_QueryInsightsInstanceConfig, o *alloydbpb.Instance_ObservabilityInstanceConfig) *alloydbpb.Instance_QueryInsightsInstanceConfig {
	if q == nil {
		// Query insights' documented defaults (query-insights-overview).
		q = &alloydbpb.Instance_QueryInsightsInstanceConfig{RecordApplicationTags: proto.Bool(true),
			RecordClientAddress: proto.Bool(true), QueryStringLength: 1024, QueryPlansPerMinute: proto.Uint32(5)}
	} else {
		q = clone(q)
	}
	if !o.GetEnabled() {
		return q
	}
	q.QueryStringLength = uint32(observabilityLength(o))
	plans := int32(ObservabilityDefaultPlans)
	if o.QueryPlansPerMinute != nil {
		plans = o.GetQueryPlansPerMinute()
	}
	q.QueryPlansPerMinute = proto.Uint32(uint32(plans))
	q.RecordApplicationTags = proto.Bool(o.GetRecordApplicationTags())
	if v, ok := BetaObservabilityBool(o, ObservabilityTrackClientAddress); ok {
		q.RecordClientAddress = proto.Bool(v)
	}
	return q
}

// v1beta's ObservabilityInstanceConfig fields v1's lacks, by field number
// (google/cloud/alloydb/v1beta/resources.proto). A v1beta request's are
// kept as unknown fields of v1's message (register.go's bridge), written
// back to v1beta's answers, and saved beside the instance (diskState).
//
//   - track_client_address (9) records each client's address in Query
//     insights while advanced query insights are on (EffectiveInsights).
//   - assistive_experiences_enabled (10) is kept as given: "enables
//     assistive experiences to collect enhanced telemetry for monitoring
//     and troubleshooting", that is Gemini Cloud Assist's, a hosted model
//     CloudBurrow does not call (local only; gaps.md, 2026-12-02).
const (
	ObservabilityTrackClientAddress protowire.Number = 9
	ObservabilityAssistive          protowire.Number = 10
)

var betaObservabilityFields = map[string]protowire.Number{
	"track_client_address":          ObservabilityTrackClientAddress,
	"assistive_experiences_enabled": ObservabilityAssistive,
}

// BetaObservabilityBool is v1beta's boolean field num of o, and whether
// it is set.
func BetaObservabilityBool(o *alloydbpb.Instance_ObservabilityInstanceConfig, num protowire.Number) (bool, bool) {
	if o == nil {
		return false, false
	}
	b := o.ProtoReflect().GetUnknown()
	val, set := false, false
	for len(b) > 0 {
		n, typ, l := protowire.ConsumeTag(b)
		if l < 0 {
			return false, false
		}
		b = b[l:]
		if n == num && typ == protowire.VarintType {
			v, m := protowire.ConsumeVarint(b)
			if m < 0 {
				return false, false
			}
			val, set = v != 0, true
			b = b[m:]
			continue
		}
		m := protowire.ConsumeFieldValue(n, typ, b)
		if m < 0 {
			return false, false
		}
		b = b[m:]
	}
	return val, set
}

// SetBetaObservabilityBool sets (or, for nil, clears) v1beta's boolean
// field num of o, keeping its other unknown fields.
func SetBetaObservabilityBool(o *alloydbpb.Instance_ObservabilityInstanceConfig, num protowire.Number, v *bool) {
	if o == nil {
		return
	}
	b := o.ProtoReflect().GetUnknown()
	var out []byte
	for len(b) > 0 {
		n, typ, l := protowire.ConsumeTag(b)
		if l < 0 {
			break
		}
		m := protowire.ConsumeFieldValue(n, typ, b[l:])
		if m < 0 {
			break
		}
		if n != num {
			out = append(out, b[:l+m]...)
		}
		b = b[l+m:]
	}
	if v != nil {
		out = protowire.AppendTag(out, num, protowire.VarintType)
		out = protowire.AppendVarint(out, protowire.EncodeBool(*v))
	}
	o.ProtoReflect().SetUnknown(out)
}

// SetTrackClientAddress sets o's v1beta track_client_address.
func SetTrackClientAddress(o *alloydbpb.Instance_ObservabilityInstanceConfig, v bool) {
	SetBetaObservabilityBool(o, ObservabilityTrackClientAddress, &v)
}

// ActivityQuerySize is the server setting track_activity_query_size an
// instance's server runs with: its advanced query insights' query length,
// so the Active queries view's texts are as long as Google's; 0 (the
// server's default, 1024) without them.
func ActivityQuerySize(in *alloydbpb.Instance) int {
	if !Advanced(in) {
		return 0
	}
	return observabilityLength(in.GetObservabilityConfig())
}

// ---- query texts ----

// StripComments is q without its comments (/* */, nested, and -- to the
// end of a line) outside quoted strings and identifiers: Store query
// comments off.
func StripComments(q string) string {
	var b strings.Builder
	for i := 0; i < len(q); {
		switch {
		case q[i] == '\'' || q[i] == '"':
			j := quotedEnd(q, i)
			b.WriteString(q[i:j])
			i = j
		case strings.HasPrefix(q[i:], "--"):
			j := strings.IndexByte(q[i:], '\n')
			if j < 0 {
				i = len(q)
			} else {
				i += j
			}
		case strings.HasPrefix(q[i:], "/*"):
			depth := 0
			for i < len(q) {
				if strings.HasPrefix(q[i:], "/*") {
					depth++
					i += 2
				} else if strings.HasPrefix(q[i:], "*/") {
					depth--
					i += 2
					if depth == 0 {
						break
					}
				} else {
					i++
				}
			}
			if b.Len() > 0 && i < len(q) {
				if last := b.String()[b.Len()-1]; isSpace(last) {
					// "a /*c*/ b" leaves one space, not two.
					for i < len(q) && (q[i] == ' ' || q[i] == '\t') {
						i++
					}
				} else if !isSpace(q[i]) {
					b.WriteByte(' ')
				}
			}
		default:
			b.WriteByte(q[i])
			i++
		}
	}
	return strings.TrimSpace(b.String())
}

// quotedEnd is the index after the quoted string or identifier starting
// at q[i] (” and "" escape their quote).
func quotedEnd(q string, i int) int { return quotedEndEscaped(q, i, false) }

// quotedEndEscaped is quotedEnd, with a backslash escaping the next
// character too when backslash is set (an E” string).
func quotedEndEscaped(q string, i int, backslash bool) int {
	quote := q[i]
	for j := i + 1; j < len(q); j++ {
		if backslash && q[j] == '\\' {
			j++
			continue
		}
		if q[j] == quote {
			if j+1 < len(q) && q[j+1] == quote {
				j++
				continue
			}
			return j + 1
		}
	}
	return len(q)
}

func isSpace(c byte) bool { return c == ' ' || c == '\t' || c == '\n' || c == '\r' }

func isIdent(c byte) bool {
	return c == '_' || c == '$' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c >= 0x80
}

// NormalizeQuery is q with its constants replaced by $1, $2, ..., as
// pg_stat_statements normalizes a query ("Normalization strips WHERE-clause
// values, so queries differing only in those values share a digest"):
// quoted strings (with an E, B or X prefix) and numbers that are not part
// of an identifier. Comments are kept; parameters already numbered keep
// theirs, and the constants are numbered after the highest.
func NormalizeQuery(q string) string {
	next := 1
	for i := 0; i+1 < len(q); i++ {
		if q[i] == '$' && q[i+1] >= '0' && q[i+1] <= '9' && (i == 0 || !isIdent(q[i-1])) {
			n, j := 0, i+1
			for j < len(q) && q[j] >= '0' && q[j] <= '9' {
				n = n*10 + int(q[j]-'0')
				j++
			}
			if n >= next {
				next = n + 1
			}
		}
	}
	var b strings.Builder
	param := func() {
		b.WriteByte('$')
		b.WriteString(itoa(next))
		next++
	}
	for i := 0; i < len(q); {
		c := q[i]
		switch {
		case c == '"':
			j := quotedEnd(q, i)
			b.WriteString(q[i:j])
			i = j
		case c == '\'':
			i = quotedEnd(q, i)
			param()
		case (c == 'E' || c == 'e' || c == 'B' || c == 'b' || c == 'X' || c == 'x') && i+1 < len(q) && q[i+1] == '\'' && (i == 0 || !isIdent(q[i-1])):
			i = quotedEndEscaped(q, i+1, c == 'E' || c == 'e')
			param()
		case strings.HasPrefix(q[i:], "--"):
			j := strings.IndexByte(q[i:], '\n')
			if j < 0 {
				j = len(q) - i
			}
			b.WriteString(q[i : i+j])
			i += j
		case strings.HasPrefix(q[i:], "/*"):
			j := strings.Index(q[i:], "*/")
			if j < 0 {
				j = len(q) - i
			} else {
				j += 2
			}
			b.WriteString(q[i : i+j])
			i += j
		case c == '$' && i+1 < len(q) && q[i+1] >= '0' && q[i+1] <= '9' && (i == 0 || !isIdent(q[i-1])):
			j := i + 1
			for j < len(q) && q[j] >= '0' && q[j] <= '9' {
				j++
			}
			b.WriteString(q[i:j])
			i = j
		case (c >= '0' && c <= '9' || c == '.' && i+1 < len(q) && q[i+1] >= '0' && q[i+1] <= '9') && (i == 0 || !isIdent(q[i-1]) && q[i-1] != '.'):
			j := i
			for j < len(q) && (q[j] >= '0' && q[j] <= '9' || q[j] == '.' || q[j] == '_' ||
				(q[j] == 'e' || q[j] == 'E') && j+1 < len(q) && (q[j+1] >= '0' && q[j+1] <= '9' || q[j+1] == '-' || q[j+1] == '+') ||
				(q[j] == '-' || q[j] == '+') && j > i && (q[j-1] == 'e' || q[j-1] == 'E')) {
				j++
			}
			if j < len(q) && isIdent(q[j]) {
				// Part of a name, such as 1abc: kept.
				for j < len(q) && isIdent(q[j]) {
					j++
				}
				b.WriteString(q[i:j])
			} else {
				param()
			}
			i = j
		case isIdent(c):
			j := i
			for j < len(q) && isIdent(q[j]) {
				j++
			}
			b.WriteString(q[i:j])
			i = j
		default:
			b.WriteByte(c)
			i++
		}
	}
	return b.String()
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var d []byte
	for n > 0 {
		d = append([]byte{byte('0' + n%10)}, d...)
		n /= 10
	}
	return string(d)
}

// ShownQuery is a query's text as an instance's Query insights keep it:
// without its comments unless Store query comments is on (advanced query
// insights), cut at its query length.
func ShownQuery(in *alloydbpb.Instance, q string) string {
	if Advanced(in) && !in.GetObservabilityConfig().GetPreserveComments() {
		q = StripComments(q)
	}
	n := int(EffectiveInsights(in).GetQueryStringLength())
	if n <= 0 {
		n = 1024
	}
	return truncateBytes(q, n)
}

// truncateBytes is q's first n bytes, without splitting a character.
func truncateBytes(q string, n int) string {
	if len(q) <= n {
		return q
	}
	for n > 0 && q[n]&0xC0 == 0x80 {
		n--
	}
	return q[:n]
}

// ---- Active queries ----

// ActiveProcess is one client connection on one of an instance's nodes,
// as the Active queries view shows it.
type ActiveProcess struct {
	PID    int32
	NodeID string
	// Query is the connection's query, normalized: its running one, or
	// for one idle in its transaction its last.
	Query string
	// State is pg_stat_activity's: active, idle, idle in transaction ...
	State string
	// SessionSeconds, TransactionSeconds and QuerySeconds are the
	// session's, its transaction's and its running query's durations
	// (QuerySeconds 0 unless active: "For idle in transaction connections,
	// query duration is 0").
	SessionSeconds, TransactionSeconds, QuerySeconds float64
	WaitEventType, WaitEvent                         string
	Database, Application, User, Client              string
	// BlockedBy are the processes it waits on (pg_blocking_pids), and
	// Blocking those waiting on it.
	BlockedBy, Blocking []int32
}

// InTransaction is whether p is in the Longest running transactions
// table's states, active and idle in transaction.
func (p ActiveProcess) InTransaction() bool {
	return p.State == "active" || p.State == "idle in transaction"
}

// ActiveQueriesView is the Active queries view of an instance now.
type ActiveQueriesView struct {
	// ByState are the client connections by state; ByWaitEventType those
	// waiting, by wait event type (CPU for an active one not waiting).
	ByState, ByWaitEventType map[string]int64
	// TransactionDurations are the transactions not idle (active and
	// idle in transaction) by duration, TransactionBuckets' labels.
	TransactionDurations map[string]int64
	// Transactions are the top 50 longest running transactions, active
	// and idle in transaction, longest first.
	Transactions []ActiveProcess
	// Processes are every client connection, by node ID and process ID,
	// for the blocked dependencies.
	Processes map[string]map[int32]ActiveProcess
	// Total is the transactions before the top 50 were kept.
	Total int
}

// TransactionBuckets are the Transaction durations scorecard's buckets.
// UNVERIFIED (docs re-read 2026-12-01): Google publishes no bucket bounds
// for it (https://docs.cloud.google.com/alloydb/docs/monitor-active-queries).
var TransactionBuckets = []struct {
	Label string
	Below float64
}{{"< 1 s", 1}, {"1 s - 10 s", 10}, {"10 s - 1 min", 60}, {"1 min - 10 min", 600}, {"> 10 min", -1}}

// TransactionBucket is the bucket of a transaction of seconds.
func TransactionBucket(seconds float64) string {
	for _, b := range TransactionBuckets {
		if b.Below < 0 || seconds < b.Below {
			return b.Label
		}
	}
	return TransactionBuckets[len(TransactionBuckets)-1].Label
}

// activeFor checks that instance name has Active query analysis on and is
// serving, and returns it.
func (s *Server) activeFor(name string) (*alloydbpb.Instance, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	in, ok := s.instances[name]
	if !ok {
		return nil, apierror.NotFound("Resource '%s' was not found", name)
	}
	if o := in.GetObservabilityConfig(); !o.GetEnabled() || !o.GetTrackActiveQueries() {
		return nil, apierror.FailedPrecondition("instance %s does not have Active query analysis on: enable advanced query insights with track_active_queries", name)
	}
	if in.GetState() != alloydbpb.Instance_READY || in.GetActivationPolicy() == alloydbpb.Instance_NEVER {
		return nil, apierror.FailedPrecondition("instance %s is %s", name, in.GetState())
	}
	return clone(in), nil
}

// ActiveQueries reads instance name's client connections on each of its
// nodes now (pg_stat_activity and pg_blocking_pids), for the Active
// queries view. CloudBurrow's own sessions are left out, as Google's view
// leaves out AlloyDB's.
func (s *Server) ActiveQueries(ctx context.Context, name string) (ActiveQueriesView, error) {
	in, err := s.activeFor(name)
	if err != nil {
		return ActiveQueriesView{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, insightsTimeout)
	defer cancel()
	ids := NodeIDs(in)
	view := ActiveQueriesView{ByState: map[string]int64{}, ByWaitEventType: map[string]int64{}, TransactionDurations: map[string]int64{},
		Processes: map[string]map[int32]ActiveProcess{}}
	var all []ActiveProcess
	for i, server := range serversOf(in) {
		node := ""
		if i < len(ids) {
			node = ids[i]
		}
		procs, err := s.readActive(ctx, server, node)
		if err != nil {
			return ActiveQueriesView{}, err
		}
		byPID := map[int32]ActiveProcess{}
		for _, p := range procs {
			p.Query = ShownQuery(in, NormalizeQuery(p.Query))
			byPID[p.PID] = p
		}
		for _, p := range procs {
			for _, b := range p.BlockedBy {
				if q, ok := byPID[b]; ok {
					q.Blocking = append(q.Blocking, p.PID)
					byPID[b] = q
				}
			}
		}
		view.Processes[node] = byPID
		for _, p := range byPID {
			all = append(all, p)
		}
	}
	for _, p := range all {
		view.ByState[p.State]++
		switch {
		case p.WaitEventType != "":
			view.ByWaitEventType[p.WaitEventType]++
		case p.State == "active":
			view.ByWaitEventType["CPU"]++
		}
		if p.InTransaction() {
			view.TransactionDurations[TransactionBucket(p.TransactionSeconds)]++
			view.Transactions = append(view.Transactions, p)
		}
	}
	sort.Slice(view.Transactions, func(i, j int) bool {
		a, b := view.Transactions[i], view.Transactions[j]
		if a.TransactionSeconds != b.TransactionSeconds {
			return a.TransactionSeconds > b.TransactionSeconds
		}
		if a.NodeID != b.NodeID {
			return a.NodeID < b.NodeID
		}
		return a.PID < b.PID
	})
	view.Total = len(view.Transactions)
	if len(view.Transactions) > MaxActiveTransactions {
		view.Transactions = view.Transactions[:MaxActiveTransactions]
	}
	return view, nil
}

// Dependencies are the processes waiting on p, directly or through
// others, up to three levels deep, each with its level (1 waits on p).
func (v ActiveQueriesView) Dependencies(p ActiveProcess) []struct {
	Level   int
	Process ActiveProcess
} {
	var out []struct {
		Level   int
		Process ActiveProcess
	}
	seen := map[int32]bool{p.PID: true}
	var walk func(q ActiveProcess, level int)
	walk = func(q ActiveProcess, level int) {
		if level > activeDependencyDepth {
			return
		}
		for _, pid := range q.Blocking {
			d, ok := v.Processes[p.NodeID][pid]
			if !ok || seen[pid] {
				continue
			}
			seen[pid] = true
			out = append(out, struct {
				Level   int
				Process ActiveProcess
			}{level, d})
			walk(d, level+1)
		}
	}
	walk(p, 1)
	return out
}

// readActive reads one server's client connections.
func (s *Server) readActive(ctx context.Context, server, node string) ([]ActiveProcess, error) {
	c, err := s.insightsConn(ctx, server, "postgres")
	if err != nil {
		return nil, err
	}
	defer c.Close(context.Background())
	rows, err := c.Query(ctx, `SELECT /* `+insightsMarker+` */ pid, COALESCE(state, ''), COALESCE(wait_event_type, ''),
		COALESCE(wait_event, ''), COALESCE(datname, ''), COALESCE(usename, ''), COALESCE(application_name, ''),
		COALESCE(host(client_addr), ''), COALESCE(query, ''),
		COALESCE(extract(epoch FROM now() - backend_start), 0)::float8,
		COALESCE(extract(epoch FROM now() - xact_start), 0)::float8,
		CASE WHEN state = 'active' THEN COALESCE(extract(epoch FROM now() - query_start), 0) ELSE 0 END::float8,
		pg_blocking_pids(pid)
		FROM pg_stat_activity WHERE backend_type = 'client backend' AND pid <> pg_backend_pid()
		AND COALESCE(usename, '') <> $1 AND COALESCE(application_name, '') <> $2 ORDER BY pid`, s.opts.AdminUser, insightsMarker)
	if err != nil {
		return nil, pgError(err)
	}
	defer rows.Close()
	var out []ActiveProcess
	for rows.Next() {
		p := ActiveProcess{NodeID: node}
		if err := rows.Scan(&p.PID, &p.State, &p.WaitEventType, &p.WaitEvent, &p.Database, &p.User, &p.Application, &p.Client, &p.Query,
			&p.SessionSeconds, &p.TransactionSeconds, &p.QuerySeconds, &p.BlockedBy); err != nil {
			return nil, apierror.Internal(err, "reading pg_stat_activity")
		}
		out = append(out, p)
	}
	return out, pgErrorOrNil(rows.Err())
}

// TerminateConnection ends process pid's connection on node of instance
// name (pg_terminate_backend), as the Active queries view's Terminate
// connection does. As Google's, a failure is silent: a process that is
// gone, or not a client connection, is left as it is ("A query that still
// appears after termination was not terminated").
func (s *Server) TerminateConnection(ctx context.Context, name, node string, pid int32) error {
	in, err := s.activeFor(name)
	if err != nil {
		return err
	}
	server := ""
	ids := NodeIDs(in)
	for i, srv := range serversOf(in) {
		if i < len(ids) && ids[i] == node || node == "" && i == 0 {
			server = srv
		}
	}
	if server == "" {
		return apierror.NotFound("instance %s has no node %q", name, node)
	}
	ctx, cancel := context.WithTimeout(ctx, insightsTimeout)
	defer cancel()
	c, err := s.insightsConn(ctx, server, "postgres")
	if err != nil {
		return err
	}
	defer c.Close(context.Background())
	_, _ = c.Exec(ctx, `SELECT /* `+insightsMarker+` */ pg_terminate_backend(pid) FROM pg_stat_activity
		WHERE pid = $1 AND backend_type = 'client backend' AND COALESCE(usename, '') <> $2`, pid, s.opts.AdminUser)
	return nil
}
