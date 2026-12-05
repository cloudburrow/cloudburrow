package alloydb

// Read pool autoscaling (#2278). Google's REST API has
// ReadPoolConfig.autoScalingConfig in v1, v1beta and v1alpha (the
// discovery documents, revision 20261026: AutoScalingConfig, Policy,
// CpuUtilization, ConnectionsCount, Schedule), which the published protos
// (googleapis master, cloud.google.com/go/alloydb v1.33.1) do not have
// yet: so it is served on the JSON API, where google.golang.org/api's
// alloydb client and gcloud send it, and kept beside the instance's
// record; a gRPC client, whose messages have no such field, neither sends
// nor reads it. As Google documents it
// (docs.cloud.google.com/alloydb/docs/instance-read-pool-scale, read
// 2026-11-29):
//
//   - three policies, which combine: CPU utilization ("scales the number
//     of nodes based on a target CPU utilization"), connections ("based
//     on a target number of connections") and schedules ("scales the
//     number of nodes to a minimum count during a specified time
//     window"); "the autoscaler evaluates each policy and chooses the one
//     that recommends the highest number of nodes";
//   - the read pool's node_count is the fewest nodes the autoscaler keeps
//     and policy.maxNodeCount the most; a cluster's read pools have at
//     most 20 nodes between them;
//   - coolDownPeriodSec (300 by default) is how long after a node is added
//     before its usage counts;
//   - it scales in "until either your autoscaling schedule is inactive, or
//     your CPU utilization or connections count is less than your target
//     for 10 minutes";
//   - turning it off "resets the read pool to its original node count";
//   - the nodes it scaled to are the instance's nodes (System insights'
//     Active node count; gcloud describe --format="yaml(nodes)"), and
//     instance/postgres/autoscaler_total_connections is the connections it
//     reads.
//
// UNVERIFIED (re-read 2026-11-29:
// docs.cloud.google.com/alloydb/docs/instance-read-pool-scale documents
// none of these): how often the autoscaler evaluates (every
// autoscaleEvery here), a recommendation's arithmetic (CPU: the nodes
// times the mean utilization over the target, rounded up; connections:
// the instance's connections over the target, rounded up), that a
// scale-out adds every node recommended at once, that the cool-down holds
// further scaling after a scale-out, the bounds checked and their
// messages, and that node_count is left as set while the instance's nodes
// are what the autoscaler scaled to.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strconv"
	"strings"
	"time"

	alloydbpb "cloud.google.com/go/alloydb/apiv1/alloydbpb"
	"github.com/robfig/cron/v3"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/cloudburrow/cloudburrow/internal/apierror"
)

// i64 is a JSON int64: written as a string, read from a string or a number.
type i64 int64

func (v i64) MarshalJSON() ([]byte, error) { return json.Marshal(strconv.FormatInt(int64(v), 10)) }

func (v *i64) UnmarshalJSON(b []byte) error {
	s := strings.Trim(string(b), `"`)
	if s == "" || s == "null" {
		*v = 0
		return nil
	}
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return fmt.Errorf("%s is not an int64", b)
	}
	*v = i64(n)
	return nil
}

// AutoScalingConfig is ReadPoolConfig.autoScalingConfig.
type AutoScalingConfig struct {
	Policy    *AutoScalingPolicy    `json:"policy,omitempty"`
	Schedules []AutoScalingSchedule `json:"schedules,omitempty"`
}

// AutoScalingPolicy is AutoScalingConfig.policy.
type AutoScalingPolicy struct {
	Enabled           bool `json:"enabled,omitempty"`
	MaxNodeCount      i64  `json:"maxNodeCount,omitempty"`
	CoolDownPeriodSec *i64 `json:"coolDownPeriodSec,omitempty"`
	CPUUtilization    *struct {
		UtilizationTarget float64 `json:"utilizationTarget,omitempty"`
	} `json:"cpuUtilization,omitempty"`
	ConnectionsCount *struct {
		TargetCount i64 `json:"targetCount,omitempty"`
	} `json:"connectionsCount,omitempty"`
}

// AutoScalingSchedule is one of AutoScalingConfig.schedules.
type AutoScalingSchedule struct {
	Name           string `json:"name,omitempty"`
	Description    string `json:"description,omitempty"`
	CronExpression string `json:"cronExpression,omitempty"`
	DurationSec    i64    `json:"durationSec,omitempty"`
	MinNodeCount   i64    `json:"minNodeCount,omitempty"`
	TimeZone       string `json:"timeZone,omitempty"`
	Disabled       bool   `json:"disabled,omitempty"`
}

// defaultCoolDown is coolDownPeriodSec's default ("--autoscaler-cool-down-period-seconds
// ... defaults to 300").
const defaultCoolDown = 300 * time.Second

// scaleInAfter is how long below target before the autoscaler scales in.
const scaleInAfter = 10 * time.Minute

// autoscaleEvery is how often the autoscaler evaluates. UNVERIFIED
// (re-read 2026-11-29: docs.cloud.google.com/alloydb/docs/instance-read-pool-scale
// gives no evaluation interval, only scale-in's 10 minutes below target).
var autoscaleEvery = 15 * time.Second

func (c *AutoScalingConfig) enabled() bool { return c != nil && c.Policy != nil && c.Policy.Enabled }

func (c *AutoScalingConfig) coolDown() time.Duration {
	if c.Policy != nil && c.Policy.CoolDownPeriodSec != nil {
		return time.Duration(*c.Policy.CoolDownPeriodSec) * time.Second
	}
	return defaultCoolDown
}

var cronParser = cron.NewParser(cron.Minute | cron.Hour | cron.Dom | cron.Month | cron.Dow | cron.Descriptor)

// Check is check, for a caller outside the package (the console).
func (c *AutoScalingConfig) Check(nodes int32) error { return c.check(nodes) }

// check refuses a configuration Google's fields do not allow, for a read
// pool of nodes (its node_count).
func (c *AutoScalingConfig) check(nodes int32) error {
	if c == nil {
		return nil
	}
	if c.Policy != nil {
		p := c.Policy
		if p.MaxNodeCount != 0 && (p.MaxNodeCount < 1 || p.MaxNodeCount > maxReadPoolNodes) {
			return apierror.InvalidArgument("read_pool_config.auto_scaling_config.policy.max_node_count must be between 1 and %d", maxReadPoolNodes)
		}
		if p.Enabled && p.MaxNodeCount == 0 {
			return apierror.InvalidArgument("read_pool_config.auto_scaling_config.policy.max_node_count is required to enable autoscaling")
		}
		if p.Enabled && int64(p.MaxNodeCount) < int64(nodes) {
			return apierror.InvalidArgument("read_pool_config.auto_scaling_config.policy.max_node_count (%d) must be at least read_pool_config.node_count (%d)", p.MaxNodeCount, nodes)
		}
		if u := p.CPUUtilization; u != nil && (u.UtilizationTarget <= 0 || u.UtilizationTarget > 1) {
			return apierror.InvalidArgument("read_pool_config.auto_scaling_config.policy.cpu_utilization.utilization_target must be greater than 0 and at most 1")
		}
		if cc := p.ConnectionsCount; cc != nil && cc.TargetCount < 1 {
			return apierror.InvalidArgument("read_pool_config.auto_scaling_config.policy.connections_count.target_count must be positive")
		}
		if p.CoolDownPeriodSec != nil && *p.CoolDownPeriodSec < 0 {
			return apierror.InvalidArgument("read_pool_config.auto_scaling_config.policy.cool_down_period_sec must not be negative")
		}
	}
	seen := map[string]bool{}
	for _, sc := range c.Schedules {
		if sc.Name == "" {
			return apierror.InvalidArgument("read_pool_config.auto_scaling_config.schedules: every schedule needs a name")
		}
		if seen[sc.Name] {
			return apierror.InvalidArgument("read_pool_config.auto_scaling_config.schedules: two schedules are named %q", sc.Name)
		}
		seen[sc.Name] = true
		if _, err := cronParser.Parse(sc.CronExpression); err != nil {
			return apierror.InvalidArgument("schedule %q: cron_expression %q: %v", sc.Name, sc.CronExpression, err)
		}
		if sc.DurationSec < 1 {
			return apierror.InvalidArgument("schedule %q: duration_sec must be positive", sc.Name)
		}
		if sc.MinNodeCount < 1 || sc.MinNodeCount > maxReadPoolNodes {
			return apierror.InvalidArgument("schedule %q: min_node_count must be between 1 and %d", sc.Name, maxReadPoolNodes)
		}
		if c.Policy != nil && c.Policy.MaxNodeCount != 0 && sc.MinNodeCount > c.Policy.MaxNodeCount {
			return apierror.InvalidArgument("schedule %q: min_node_count (%d) is more than policy.max_node_count (%d)", sc.Name, sc.MinNodeCount, c.Policy.MaxNodeCount)
		}
		if sc.TimeZone != "" {
			if _, err := time.LoadLocation(sc.TimeZone); err != nil {
				return apierror.InvalidArgument("schedule %q: time_zone %q is not an IANA time zone", sc.Name, sc.TimeZone)
			}
		}
	}
	return nil
}

// active is whether sc's window holds now: a trigger of its cron
// expression, in its time zone (UTC by default), at most durationSec ago.
func (sc AutoScalingSchedule) active(now time.Time) bool {
	if sc.Disabled {
		return false
	}
	sched, err := cronParser.Parse(sc.CronExpression)
	if err != nil {
		return false
	}
	loc := time.UTC
	if sc.TimeZone != "" {
		if l, err := time.LoadLocation(sc.TimeZone); err == nil {
			loc = l
		}
	}
	dur := time.Duration(sc.DurationSec) * time.Second
	// The first trigger after the window's start, a second earlier (cron's
	// Next is strictly after).
	t := sched.Next(now.In(loc).Add(-dur - time.Second))
	return !t.IsZero() && !t.After(now)
}

// autoscaleState is one read pool's autoscaler.
type autoscaleState struct {
	Config *AutoScalingConfig `json:"config,omitempty"`
	// Nodes is the node count the autoscaler set, 0 for node_count.
	Nodes int32 `json:"nodes,omitempty"`
	// LastScaleOut is when it last added nodes; LowSince since when every
	// policy has recommended fewer nodes than it has.
	LastScaleOut time.Time `json:"lastScaleOut,omitempty"`
	LowSince     time.Time `json:"lowSince,omitempty"`
}

// GetConfig is st's configuration, nil for none.
func (st *autoscaleState) GetConfig() *AutoScalingConfig {
	if st == nil {
		return nil
	}
	return st.Config
}

// AutoscaleSignals are a read pool's readings the autoscaler acts on:
// its nodes' mean CPU utilization (0 to 1) and its connections across
// its serving nodes; ok is false when they were not read.
type AutoscaleSignals func(instance string) (cpu float64, connections int64, ok bool)

// SetAutoscaleSignals installs the readings the autoscaler acts on.
func (s *Server) SetAutoscaleSignals(f AutoscaleSignals) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.signals = f
}

// AutoScaling is instance name's autoscaling configuration, nil for none.
func (s *Server) AutoScaling(name string) *AutoScalingConfig {
	s.mu.Lock()
	defer s.mu.Unlock()
	if st := s.autoscale[name]; st != nil {
		return st.Config
	}
	return nil
}

// Autoscaled is whether instance name's autoscaler is on.
func (s *Server) Autoscaled(name string) bool { return s.AutoScaling(name).enabled() }

// autoNodes is the node count in's autoscaler set, 0 for node_count; the
// caller holds mu.
func (s *Server) autoNodes(in *alloydbpb.Instance) int32 {
	if st := s.autoscale[in.GetName()]; st != nil && st.Config.enabled() && st.Nodes > in.GetReadPoolConfig().GetNodeCount() {
		return st.Nodes
	}
	return 0
}

// setAutoScaling records name's configuration as the JSON API set it;
// turned off (or removed), the pool goes back to its node_count. The
// caller holds mu.
func (s *Server) setAutoScaling(name string, c *AutoScalingConfig) {
	if s.autoscale == nil {
		s.autoscale = map[string]*autoscaleState{}
	}
	st := s.autoscale[name]
	if c == nil {
		if st != nil && st.Nodes > 0 {
			st.Config = nil
			s.scaleLocked(name, 0)
		}
		delete(s.autoscale, name)
		return
	}
	if st == nil {
		st = &autoscaleState{}
		s.autoscale[name] = st
	}
	st.Config = c
	if !c.enabled() && st.Nodes > 0 {
		s.scaleLocked(name, 0)
	}
}

// SetAutoScaling sets read pool name's autoscaling configuration as an
// update of readPoolConfig.autoScalingConfig on the JSON API does (the
// console's Edit, which reaches the server in process); nil removes it.
func (s *Server) SetAutoScaling(name string, c *AutoScalingConfig) error {
	s.mu.Lock()
	in := s.instances[name]
	s.mu.Unlock()
	if in == nil {
		return apierror.NotFound("Resource '%s' was not found", name)
	}
	if c != nil {
		if in.GetInstanceType() != alloydbpb.Instance_READ_POOL {
			return apierror.InvalidArgument("read_pool_config.auto_scaling_config is for read pool instances")
		}
		if err := c.check(in.GetReadPoolConfig().GetNodeCount()); err != nil {
			return err
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.setAutoScaling(name, c)
	return s.save()
}

// NewAutoScalingPolicy is a policy of at most maxNodes nodes, with a CPU
// utilization target (0 for none), a connections target (0 for none) and
// a cool-down (negative for the default).
func NewAutoScalingPolicy(enabled bool, maxNodes int64, cpuTarget float64, connTarget int64, coolDownSec int64) *AutoScalingPolicy {
	p := &AutoScalingPolicy{Enabled: enabled, MaxNodeCount: i64(maxNodes)}
	if cpuTarget > 0 {
		p.CPUUtilization = &struct {
			UtilizationTarget float64 `json:"utilizationTarget,omitempty"`
		}{cpuTarget}
	}
	if connTarget > 0 {
		p.ConnectionsCount = &struct {
			TargetCount i64 `json:"targetCount,omitempty"`
		}{i64(connTarget)}
	}
	if coolDownSec >= 0 {
		v := i64(coolDownSec)
		p.CoolDownPeriodSec = &v
	}
	return p
}

// NewAutoScalingSchedule is a schedule of AutoScalingConfig.
func NewAutoScalingSchedule(name, cronExpr string, durationSec, minNodes int64, timeZone string) AutoScalingSchedule {
	return AutoScalingSchedule{Name: name, CronExpression: cronExpr, DurationSec: i64(durationSec), MinNodeCount: i64(minNodes), TimeZone: timeZone}
}

// RunAutoscaler evaluates every autoscaled read pool until stop closes.
func (s *Server) RunAutoscaler(stop <-chan struct{}) {
	t := time.NewTicker(autoscaleEvery)
	defer t.Stop()
	for {
		select {
		case <-stop:
			return
		case <-t.C:
			s.autoscaleTick(s.now())
		}
	}
}

// autoscaleTick evaluates each autoscaled read pool once.
func (s *Server) autoscaleTick(now time.Time) {
	s.mu.Lock()
	signals := s.signals
	var names []string
	for _, k := range sortedKeys(s.autoscale, "") {
		if s.autoscale[k].Config.enabled() {
			names = append(names, k)
		}
	}
	s.mu.Unlock()
	for _, name := range names {
		cpu, conns, ok := 0.0, int64(0), false
		if signals != nil {
			cpu, conns, ok = signals(name)
		}
		s.mu.Lock()
		s.evaluateLocked(name, now, cpu, conns, ok)
		s.mu.Unlock()
	}
}

// recommend is the node count c's policies recommend for a pool of n
// nodes, min node_count, at now, with its readings (ok whether read).
func (c *AutoScalingConfig) recommend(n, min int32, now time.Time, cpu float64, conns int64, ok bool) int32 {
	rec := min
	if p := c.Policy; p != nil && ok {
		if u := p.CPUUtilization; u != nil && u.UtilizationTarget > 0 {
			rec = max(rec, int32(math.Ceil(float64(n)*cpu/u.UtilizationTarget-1e-9)))
		}
		if cc := p.ConnectionsCount; cc != nil && cc.TargetCount > 0 {
			rec = max(rec, int32((conns+int64(cc.TargetCount)-1)/int64(cc.TargetCount)))
		}
	}
	for _, sc := range c.Schedules {
		if sc.active(now) {
			rec = max(rec, int32(sc.MinNodeCount))
		}
	}
	if m := int32(c.Policy.MaxNodeCount); m > 0 && rec > m {
		rec = m
	}
	return rec
}

// evaluateLocked scales name to what its policies recommend; the caller
// holds mu.
func (s *Server) evaluateLocked(name string, now time.Time, cpu float64, conns int64, ok bool) {
	st := s.autoscale[name]
	in := s.instances[name]
	if st == nil || in == nil || !st.Config.enabled() || in.GetState() != alloydbpb.Instance_READY || in.GetReconciling() ||
		in.GetActivationPolicy() == alloydbpb.Instance_NEVER {
		return
	}
	min := max(in.GetReadPoolConfig().GetNodeCount(), 1)
	n := int32(nodeCount(in))
	rec := st.Config.recommend(n, min, now, cpu, conns, ok)
	// The cluster's other read pools' nodes bound it too.
	m := instanceRE.FindStringSubmatch(name)
	others := int32(0)
	for _, k := range sortedKeys(s.instances, m[1]+"/instances/") {
		if o := s.instances[k]; k != name && o.GetInstanceType() == alloydbpb.Instance_READ_POOL {
			others += int32(nodeCount(o))
		}
	}
	rec = max(min, minInt32(rec, maxClusterPoolNodes-others))
	switch {
	case rec > n:
		if !st.LastScaleOut.IsZero() && now.Sub(st.LastScaleOut) < st.Config.coolDown() {
			// The nodes just added do not count yet.
			return
		}
		st.LowSince, st.LastScaleOut = time.Time{}, now
		s.scaleLocked(name, rec)
	case rec < n:
		if st.LowSince.IsZero() {
			st.LowSince = now
		}
		if now.Sub(st.LowSince) >= scaleInAfter {
			st.LowSince = time.Time{}
			s.scaleLocked(name, rec)
		}
	default:
		st.LowSince = time.Time{}
	}
}

func minInt32(a, b int32) int32 {
	if a < b {
		return a
	}
	return b
}

// scaleLocked scales read pool name to n nodes (0: its node_count): the
// added nodes' servers start and the removed ones' are deleted while the
// others serve, the pool READY and reconciling meanwhile, as an update of
// node_count scales it. The caller holds mu.
func (s *Server) scaleLocked(name string, n int32) {
	in := s.instances[name]
	if in == nil {
		return
	}
	if st := s.autoscale[name]; st != nil {
		st.Nodes = n
		if n <= in.GetReadPoolConfig().GetNodeCount() {
			st.Nodes = 0
		}
	}
	was := nodeCount(in)
	next := clone(in)
	m := instanceRE.FindStringSubmatch(name)
	s.stampAddresses(next, s.clusters[m[1]])
	now := nodeCount(next)
	if was == now {
		s.instances[name] = next
		_ = s.save()
		return
	}
	if s.opts.Logf != nil {
		s.opts.Logf("AlloyDB: autoscaling %s from %d to %d nodes", name, was, now)
	}
	next.Reconciling = true
	next.UpdateTime = timestamppb.New(s.now())
	s.instances[name] = next
	_ = s.save()
	specs, err := s.nodeSpecs(next)
	if err != nil {
		return
	}
	var removed []string
	for i := now; i < was; i++ {
		removed = append(removed, nodeServer(name, i))
	}
	added := specs[min(was, now):]
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
	run := &scaleRun{cancel: cancel, done: make(chan struct{}), removed: removed}
	if s.scales == nil {
		s.scales = map[*scaleRun]string{}
	}
	s.scales[run] = name
	go func() {
		defer close(run.done)
		defer cancel()
		var err error
		if s.opts.Engine != nil {
			if err = s.startNodes(ctx, added); err == nil {
				err = s.removeNodes(ctx, removed)
			}
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		delete(s.scales, run)
		if in, ok := s.instances[name]; ok {
			in.Reconciling = false
		}
		if err != nil && s.opts.Logf != nil {
			s.opts.Logf("AlloyDB: autoscaling %s to %d nodes: %v", name, now, err)
		}
		_ = s.save()
	}()
}

// scaleRun is an autoscaler resize running in the background (#2405).
type scaleRun struct {
	cancel context.CancelFunc
	// done closes when it returns.
	done chan struct{}
	// removed are the servers of the nodes it removes.
	removed []string
}

// ---- the JSON API's autoScalingConfig ----

var (
	instancesPathRE = regexp.MustCompile(`^/v1(?:beta|alpha)?/(projects/[^/]+/locations/[^/]+/clusters/[^/]+)/instances$`)
	instancePathRE  = regexp.MustCompile(`^/v1(?:beta|alpha)?/(projects/[^/]+/locations/[^/]+/clusters/[^/]+/instances/[^/:]+)$`)
)

// isAutoScalingPath is whether an update mask path names the field.
func isAutoScalingPath(p string) bool {
	p = strings.TrimSpace(p)
	return strings.HasPrefix(p, "readPoolConfig.autoScalingConfig") || strings.HasPrefix(p, "read_pool_config.auto_scaling_config")
}

// autoScalingREST serves autoScalingConfig on the JSON API in front of h:
// a create's or patch's is taken out of the body (and its paths out of
// the update mask) before h reads it and recorded once h accepts the
// request; every answer naming an instance has its configuration put
// back in its readPoolConfig.
func autoScalingREST(s *Server, h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var (
			name   string
			cfg    *AutoScalingConfig
			set    bool
			reqErr error
		)
		if r.Body != nil && (r.Method == http.MethodPost && instancesPathRE.MatchString(r.URL.Path) ||
			r.Method == http.MethodPatch && instancePathRE.MatchString(r.URL.Path)) {
			body, _ := io.ReadAll(r.Body)
			_ = r.Body.Close()
			var inst map[string]json.RawMessage
			if json.Unmarshal(body, &inst) == nil {
				rpcKey := "readPoolConfig"
				if _, ok := inst[rpcKey]; !ok {
					if _, ok := inst["read_pool_config"]; ok {
						rpcKey = "read_pool_config"
					}
				}
				var rpc map[string]json.RawMessage
				if raw, ok := inst[rpcKey]; ok && json.Unmarshal(raw, &rpc) == nil {
					for _, k := range []string{"autoScalingConfig", "auto_scaling_config"} {
						if raw, ok := rpc[k]; ok {
							set = true
							if string(raw) != "null" {
								cfg = &AutoScalingConfig{}
								if err := json.Unmarshal(raw, cfg); err != nil {
									reqErr = apierror.InvalidArgument("read_pool_config.auto_scaling_config: %v", err)
								}
							}
							delete(rpc, k)
						}
					}
					if set {
						b, _ := json.Marshal(rpc)
						inst[rpcKey] = b
						body, _ = json.Marshal(inst)
					}
				}
			}
			q := r.URL.Query()
			if r.Method == http.MethodPost {
				m := instancesPathRE.FindStringSubmatch(r.URL.Path)
				name = m[1] + "/instances/" + q.Get("instanceId")
			} else {
				name = instancePathRE.FindStringSubmatch(r.URL.Path)[1]
				if mask := q.Get("updateMask"); mask != "" {
					var keep []string
					named := false
					for _, p := range strings.Split(mask, ",") {
						if isAutoScalingPath(p) {
							named = true
						} else {
							keep = append(keep, p)
						}
					}
					if named && !set {
						// The mask names the field the body leaves out: it is
						// cleared.
						set = true
					}
					if named && len(keep) == 0 {
						// Only autoscaling changes: the update changes nothing
						// else (node_count to itself).
						keep = []string{"readPoolConfig.nodeCount"}
						s.mu.Lock()
						cur := s.instances[name]
						var n int32
						if cur != nil {
							n = cur.GetReadPoolConfig().GetNodeCount()
						}
						s.mu.Unlock()
						var inst map[string]any
						_ = json.Unmarshal(body, &inst)
						if inst == nil {
							inst = map[string]any{}
						}
						rpc, _ := inst["readPoolConfig"].(map[string]any)
						if rpc == nil {
							rpc = map[string]any{}
						}
						rpc["nodeCount"] = n
						inst["readPoolConfig"] = rpc
						body, _ = json.Marshal(inst)
					}
					if named || set {
						q.Set("updateMask", strings.Join(keep, ","))
						r.URL.RawQuery = q.Encode()
					}
				} else if set && cfg == nil {
					set = true
				}
			}
			if set && reqErr == nil {
				reqErr = s.checkAutoScaling(name, body, cfg, r.Method == http.MethodPost)
			}
			r.Body = io.NopCloser(bytes.NewReader(body))
			r.ContentLength = int64(len(body))
		}
		if reqErr != nil {
			apierror.WriteJSON(w, reqErr)
			return
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		res := rec.Result()
		out := rec.Body.Bytes()
		if set && res.StatusCode == http.StatusOK && r.URL.Query().Get("validateOnly") != "true" {
			s.mu.Lock()
			s.setAutoScaling(name, cfg)
			_ = s.save()
			s.mu.Unlock()
		}
		if strings.HasPrefix(res.Header.Get("Content-Type"), "application/json") && bytes.Contains(out, []byte("/instances/")) {
			if b, ok := s.injectAutoScaling(out); ok {
				out = b
			}
		}
		for k, v := range res.Header {
			w.Header()[k] = v
		}
		w.Header().Del("Content-Length")
		w.WriteHeader(res.StatusCode)
		_, _ = w.Write(out)
	})
}

// checkAutoScaling refuses cfg for instance name (body its JSON, the
// instance a create or patch makes): only a read pool is autoscaled, and
// within its node_count and Google's bounds.
func (s *Server) checkAutoScaling(name string, body []byte, cfg *AutoScalingConfig, create bool) error {
	if cfg == nil {
		return nil
	}
	var in struct {
		InstanceType   string `json:"instanceType"`
		ReadPoolConfig struct {
			NodeCount int32 `json:"nodeCount"`
		} `json:"readPoolConfig"`
	}
	_ = json.Unmarshal(body, &in)
	typ, nodes := in.InstanceType, in.ReadPoolConfig.NodeCount
	if !create {
		s.mu.Lock()
		cur := s.instances[name]
		s.mu.Unlock()
		if cur == nil {
			return nil
		}
		typ = cur.GetInstanceType().String()
		if nodes == 0 {
			nodes = cur.GetReadPoolConfig().GetNodeCount()
		}
	}
	if typ != alloydbpb.Instance_READ_POOL.String() {
		return apierror.InvalidArgument("read_pool_config.auto_scaling_config is for read pool instances")
	}
	return cfg.check(nodes)
}

// injectAutoScaling puts each recorded instance's configuration in its
// readPoolConfig wherever b, a JSON answer, has the instance.
func (s *Server) injectAutoScaling(b []byte) ([]byte, bool) {
	s.mu.Lock()
	have := len(s.autoscale) > 0
	s.mu.Unlock()
	if !have {
		return nil, false
	}
	var v any
	if err := json.Unmarshal(b, &v); err != nil {
		return nil, false
	}
	changed := false
	var walk func(x any)
	walk = func(x any) {
		switch t := x.(type) {
		case map[string]any:
			if n, ok := t["name"].(string); ok && instanceRE.MatchString(n) {
				if c := s.AutoScaling(n); c != nil {
					rpc, _ := t["readPoolConfig"].(map[string]any)
					if rpc == nil {
						rpc = map[string]any{}
						t["readPoolConfig"] = rpc
					}
					cb, _ := json.Marshal(c)
					var cv any
					_ = json.Unmarshal(cb, &cv)
					rpc["autoScalingConfig"] = cv
					changed = true
				}
			}
			for _, e := range t {
				walk(e)
			}
		case []any:
			for _, e := range t {
				walk(e)
			}
		}
	}
	walk(v)
	if !changed {
		return nil, false
	}
	out, err := json.Marshal(v)
	return out, err == nil
}
