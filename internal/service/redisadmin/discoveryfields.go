package redisadmin

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	redispb "cloud.google.com/go/redis/apiv1/redispb"
	clusterpb "cloud.google.com/go/redis/cluster/apiv1/clusterpb"

	"github.com/cloudburrow/cloudburrow/internal/apierror"
	"github.com/cloudburrow/cloudburrow/internal/transport/rest"
)

// Fields Google's discovery documents for redis.googleapis.com v1 and
// v1beta1 (revision 20261016, google.golang.org/api v0.314.0) list and no
// published proto has (#2435): cloud.google.com/go/redis v1.29.0's
// cluster/apiv1 Cluster, v1 Instance and v1beta1 Instance lack them. gcloud
// and the discovery-based REST clients send and read them by these JSON
// names, so DiscoveryFields serves them on the JSON API: it takes them out
// of a create or update body (the transcoder would refuse them), hands the
// inputs to the handlers through the request's context, and puts the
// outputs in every Cluster and Instance the JSON API answers, operations'
// among them.
//
// Cluster (v1 and v1beta1):
//   - maintenanceVersion: "used to trigger self service update"; kept as
//     asked and answered (maintenanceversion.go);
//   - effectiveMaintenanceVersion, availableMaintenanceVersions (output):
//     the release the cluster runs and the newer ones;
//   - simulateMaintenanceEvent, ondemandMaintenance (input only; the
//     second deprecated): a maintenance event now, as
//     RescheduleClusterMaintenance IMMEDIATE runs one (clustermaintenance.go);
//   - allowFewerZonesDeployment (deprecated, immutable): kept and answered;
//   - aclPolicyInSync (output, deprecated): true while an ACL policy is
//     attached, whose rules CloudBurrow applies to the nodes as it attaches
//     them;
//   - satisfiesPzi, satisfiesPzs (output, "Reserved for future use"):
//     false, which JSON leaves out, as Google's does.
//
// Instance (v1 and v1beta1): tags (input only, immutable) are checked and
// bound in Resource Manager on create (tags.go, #2457), refused on update; satisfiesPzi and satisfiesPzs as
// a cluster's. v1beta1's Instance also has v1's maintenanceVersion,
// availableMaintenanceVersions, customerManagedKey and suspensionReasons,
// which v1beta1's proto lacks: they are read from and answered as v1's.
//
// Over gRPC the published protos cannot carry these fields, so gRPC
// answers as the protos define them (v1's Instance has the maintenance
// fields of its own), and an update_mask path naming a cluster's field
// is refused there as before: not an updatable field of Cluster.
// Output-only fields a body sets are ignored, as Google ignores them.

// discoveryExtras are the inputs DiscoveryFields took out of a body.
type discoveryExtras struct {
	maintenanceVersion *string
	customerManagedKey *string
	allowFewerZones    *bool
	simulate, ondemand bool
	tags               map[string]string
}

type discoveryKey struct{}

// extrasOf is ctx's extras, nil when the call came another way (gRPC).
func extrasOf(ctx context.Context) *discoveryExtras {
	e, _ := ctx.Value(discoveryKey{}).(*discoveryExtras)
	return e
}

// tagKeyRE and tagValueRE are a tag's key, {parent ID}/{short name} or
// tagKeys/{ID}, and value, a short name or tagValues/{ID}, as Resource
// Manager names them (docs.cloud.google.com/resource-manager/docs/tags).
var (
	tagKeyRE   = regexp.MustCompile(`^([a-z0-9][a-z0-9-]{0,62}/[A-Za-z0-9]([A-Za-z0-9._-]{0,61}[A-Za-z0-9])?|tagKeys/[0-9]+)$`)
	tagValueRE = regexp.MustCompile(`^([A-Za-z0-9]([A-Za-z0-9._-]{0,61}[A-Za-z0-9])?|tagValues/[0-9]+)$`)
)

// applyInstance copies the v1beta1 inputs into in, v1's Instance, and
// checks the tags: they are immutable, so given only on create.
func (e *discoveryExtras) applyInstance(in *redispb.Instance, create bool) error {
	if e == nil {
		return nil
	}
	if e.maintenanceVersion != nil && in.GetMaintenanceVersion() == "" {
		in.MaintenanceVersion = *e.maintenanceVersion
	}
	if e.customerManagedKey != nil && in.GetCustomerManagedKey() == "" {
		in.CustomerManagedKey = *e.customerManagedKey
	}
	if e.tags != nil {
		if !create {
			return apierror.InvalidArgument("tags are immutable: they are set only when an instance is created")
		}
		if err := checkTags(e.tags); err != nil {
			return err
		}
	}
	return nil
}

func checkTags(tags map[string]string) error {
	for k, v := range tags {
		if !tagKeyRE.MatchString(k) {
			return apierror.InvalidArgument("tags: key %q is not a tag key: {parent ID}/{short name} or tagKeys/{ID}", k)
		}
		if !tagValueRE.MatchString(v) {
			return apierror.InvalidArgument("tags: value %q of %q is not a tag value: a short name or tagValues/{ID}", v, k)
		}
	}
	return nil
}

// The JSON names DiscoveryFields takes out of a body, by resource.
var (
	clusterOutputs  = []string{"effectiveMaintenanceVersion", "availableMaintenanceVersions", "aclPolicyInSync", "satisfiesPzi", "satisfiesPzs"}
	instanceOutputs = []string{"satisfiesPzi", "satisfiesPzs"}
	// v1beta1's Instance lacks v1's; availableMaintenanceVersions and
	// suspensionReasons are answers, which a body's are not.
	instanceV1Beta1Outputs = []string{"availableMaintenanceVersions", "suspensionReasons"}
)

var (
	collectionPathRE = regexp.MustCompile(`^/(v1|v1beta1)/projects/[^/]+/locations/[^/]+/(clusters|instances)(/[^/:]+)?$`)
)

// DiscoveryFields wraps the JSON API next (redis.googleapis.com's).
func (s *Server) DiscoveryFields(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		m := collectionPathRE.FindStringSubmatch(r.URL.Path)
		if m != nil && (r.Method == http.MethodPost && m[3] == "" || r.Method == http.MethodPatch && m[3] != "") {
			e, body, err := takeExtras(r, m[1], m[2])
			if err != nil {
				rest.WriteError(w, err)
				return
			}
			r.Body = io.NopCloser(bytes.NewReader(body))
			r.ContentLength = int64(len(body))
			r = r.WithContext(context.WithValue(r.Context(), discoveryKey{}, e))
		}
		version := "v1"
		if strings.HasPrefix(r.URL.Path, "/v1beta1/") {
			version = "v1beta1"
		}
		if !strings.Contains(r.URL.Path, "/clusters") && !strings.Contains(r.URL.Path, "/instances") && !strings.Contains(r.URL.Path, "/operations") &&
			!strings.Contains(r.URL.Path, "/backupCollections") && !strings.Contains(r.URL.Path, "/aclPolicies") {
			next.ServeHTTP(w, r)
			return
		}
		rec := &bufferedResponse{header: http.Header{}, code: http.StatusOK}
		next.ServeHTTP(rec, r)
		out := rec.body.Bytes()
		if rec.code/100 == 2 {
			var v any
			if json.Unmarshal(out, &v) == nil && s.injectDiscovery(r.Context(), v, version) {
				if b, err := json.Marshal(v); err == nil {
					out = b
				}
			}
		}
		for k, vs := range rec.header {
			w.Header()[k] = vs
		}
		w.Header().Del("Content-Length")
		w.WriteHeader(rec.code)
		_, _ = w.Write(out)
	})
}

// takeExtras takes the discovery-only fields out of r's body.
func takeExtras(r *http.Request, version, kind string) (*discoveryExtras, []byte, error) {
	body, err := io.ReadAll(io.LimitReader(r.Body, 4<<20))
	if err != nil {
		return nil, nil, apierror.InvalidArgument("read the request body: %v", err)
	}
	e := &discoveryExtras{}
	var fields map[string]json.RawMessage
	if json.Unmarshal(body, &fields) != nil {
		return e, body, nil // the transcoder answers a malformed body
	}
	changed := false
	take := func(name string, dst any) error {
		raw, ok := fields[name]
		if !ok {
			return nil
		}
		delete(fields, name)
		changed = true
		if dst == nil || string(raw) == "null" {
			return nil
		}
		if err := json.Unmarshal(raw, dst); err != nil {
			return apierror.InvalidArgument("Invalid value at '%s.%s' (%s): %v", strings.TrimSuffix(kind, "s"), name, raw, err)
		}
		return nil
	}
	str := func(name string) (*string, error) {
		if _, ok := fields[name]; !ok {
			return nil, nil
		}
		var v string
		return &v, take(name, &v)
	}
	var outputs []string
	switch kind {
	case "clusters":
		if e.maintenanceVersion, err = str("maintenanceVersion"); err != nil {
			return nil, nil, err
		}
		if _, ok := fields["allowFewerZonesDeployment"]; ok {
			var b bool
			if err := take("allowFewerZonesDeployment", &b); err != nil {
				return nil, nil, err
			}
			e.allowFewerZones = &b
		}
		if err := take("simulateMaintenanceEvent", &e.simulate); err != nil {
			return nil, nil, err
		}
		if err := take("ondemandMaintenance", &e.ondemand); err != nil {
			return nil, nil, err
		}
		// The nested output fields no published proto has (#2446), which a
		// read-modify-write sends back: gcloud redis clusters update GETs
		// the cluster and PATCHes all of it (#2458).
		if stripNestedClusterOutputs(fields) {
			changed = true
		}
		outputs = clusterOutputs
	case "instances":
		if _, ok := fields["tags"]; ok {
			e.tags = map[string]string{}
			if err := take("tags", &e.tags); err != nil {
				return nil, nil, err
			}
		}
		outputs = instanceOutputs
		if version == "v1beta1" {
			if e.maintenanceVersion, err = str("maintenanceVersion"); err != nil {
				return nil, nil, err
			}
			if e.customerManagedKey, err = str("customerManagedKey"); err != nil {
				return nil, nil, err
			}
			outputs = append(append([]string(nil), outputs...), instanceV1Beta1Outputs...)
		}
	}
	for _, name := range outputs {
		_ = take(name, nil)
	}
	if !changed {
		return e, body, nil
	}
	b, err := json.Marshal(fields)
	if err != nil {
		return nil, nil, apierror.Internal(err, "encode the request body")
	}
	return e, b, nil
}

// injectDiscovery puts the output fields in every Cluster and Instance in
// v, and reports whether it changed any.
func (s *Server) injectDiscovery(ctx context.Context, v any, version string) bool {
	changed := false
	switch t := v.(type) {
	case map[string]any:
		if name, ok := t["name"].(string); ok {
			if _, isCluster := t["shardCount"]; isCluster && clusterRE.MatchString(name) {
				changed = s.injectCluster(name, t) || changed
			} else if collectionRE.MatchString(name) {
				changed = s.injectCollection(name, t) || changed
			} else if _, isPolicy := t["rules"]; isPolicy && aclPolicyRE.MatchString(name) {
				changed = s.injectAclPolicy(name, t) || changed
			} else if _, isInstance := t["tier"]; isInstance && version == "v1beta1" && instanceRE.MatchString(name) {
				changed = s.injectInstance(ctx, name, t) || changed
			}
		}
		for _, e := range t {
			changed = s.injectDiscovery(ctx, e, version) || changed
		}
	case []any:
		for _, e := range t {
			changed = s.injectDiscovery(ctx, e, version) || changed
		}
	}
	return changed
}

func (s *Server) injectCluster(name string, t map[string]any) bool {
	c := s.clusters
	if c == nil {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	cr, ok := c.byName[name]
	if !ok {
		return false
	}
	effective := releaseOf(clusterLine, cr.Release)
	t["effectiveMaintenanceVersion"] = effective
	if cr.MaintenanceVersion != "" {
		t["maintenanceVersion"] = cr.MaintenanceVersion
	}
	if av := availableReleases(clusterLine, effective); len(av) > 0 {
		t["availableMaintenanceVersions"] = av
	}
	if cr.AllowFewerZones {
		t["allowFewerZonesDeployment"] = true
	}
	if cr.AclPolicy != "" && cr.state == clusterpb.Cluster_ACTIVE {
		t["aclPolicyInSync"] = true
	}
	injectPscPorts(t)
	if cr.pendingNodeType != "" {
		if si, ok := t["stateInfo"].(map[string]any); ok {
			if ui, ok := si["updateInfo"].(map[string]any); ok {
				ui["targetNodeType"] = cr.pendingNodeType
			}
		}
	}
	return true
}

// stripNestedClusterOutputs drops the output-only fields injectCluster
// nests in a cluster: each PscConnection's port, in pscConnections and in
// clusterEndpoints[].connections[].pscConnection, and
// stateInfo.updateInfo.targetNodeType. It reports whether it dropped any.
func stripNestedClusterOutputs(fields map[string]json.RawMessage) bool {
	changed := false
	edit := func(name string, f func(v any) bool) {
		raw, ok := fields[name]
		if !ok {
			return
		}
		var v any
		if json.Unmarshal(raw, &v) != nil || !f(v) {
			return
		}
		if b, err := json.Marshal(v); err == nil {
			fields[name], changed = b, true
		}
	}
	drop := func(c any, key string) bool {
		if m, ok := c.(map[string]any); ok {
			if _, has := m[key]; has {
				delete(m, key)
				return true
			}
		}
		return false
	}
	edit("pscConnections", func(v any) bool {
		did := false
		pcs, _ := v.([]any)
		for _, c := range pcs {
			did = drop(c, "port") || did
		}
		return did
	})
	edit("clusterEndpoints", func(v any) bool {
		did := false
		eps, _ := v.([]any)
		for _, e := range eps {
			em, _ := e.(map[string]any)
			conns, _ := em["connections"].([]any)
			for _, c := range conns {
				if cm, ok := c.(map[string]any); ok {
					did = drop(cm["pscConnection"], "port") || did
				}
			}
		}
		return did
	})
	edit("stateInfo", func(v any) bool {
		si, _ := v.(map[string]any)
		return drop(si["updateInfo"], "targetNodeType")
	})
	return changed
}

// portedConnection are the connection types whose PscConnection has a
// port.
var portedConnection = map[string]bool{
	"CONNECTION_TYPE_DISCOVERY": true,
	"CONNECTION_TYPE_PRIMARY":   true,
	"CONNECTION_TYPE_READER":    true,
}

// injectPscPorts sets each Private Service Connect connection's port
// (#2446), which Google sets "only ... for Primary/Reader or Discovery
// endpoint" connections (the discovery document's PscConnection.port): a
// cluster's discovery connections, automatically or user registered, get
// the discovery endpoint's port, and a user-registered connection to the
// internal service attachment, which has no connection type, gets none
// (#2458).
func injectPscPorts(t map[string]any) {
	des, _ := t["discoveryEndpoints"].([]any)
	if len(des) == 0 {
		return
	}
	de, _ := des[0].(map[string]any)
	port, ok := de["port"].(float64)
	if !ok {
		return
	}
	set := func(c any) {
		if m, ok := c.(map[string]any); ok && portedConnection[asString(m["connectionType"])] {
			if _, has := m["port"]; !has {
				m["port"] = port
			}
		}
	}
	pcs, _ := t["pscConnections"].([]any)
	for _, c := range pcs {
		set(c)
	}
	eps, _ := t["clusterEndpoints"].([]any)
	for _, e := range eps {
		em, _ := e.(map[string]any)
		conns, _ := em["connections"].([]any)
		for _, c := range conns {
			if cm, ok := c.(map[string]any); ok {
				set(cm["pscConnection"])
			}
		}
	}
}

// injectCollection answers a backup collection's createTime,
// lastBackupTime, totalBackupCount and totalBackupSizeBytes (#2446),
// which no published proto has, from its backups.
func (s *Server) injectCollection(name string, t map[string]any) bool {
	c := s.clusters
	if c == nil {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.loadBackups()
	col := c.collections[name]
	if col == nil {
		return false
	}
	t["createTime"] = col.Created.UTC().Format(time.RFC3339Nano)
	var count, size int64
	var last time.Time
	for _, b := range c.backups {
		if b.creating || !strings.HasPrefix(b.Name, name+"/backups/") {
			continue
		}
		count++
		for _, f := range b.Files {
			size += f.Size
		}
		if b.Created.After(last) {
			last = b.Created
		}
	}
	// int64s are strings in JSON, as the discovery document's
	// "format": "int64" has them; zero is left out, as Google's are.
	if count > 0 {
		t["totalBackupCount"] = strconv.FormatInt(count, 10)
		t["lastBackupTime"] = last.UTC().Format(time.RFC3339Nano)
	}
	if size > 0 {
		t["totalBackupSizeBytes"] = strconv.FormatInt(size, 10)
	}
	return true
}

// injectAclPolicy answers an ACL policy's deprecated version (#2446),
// "used in drift resolution": its latest revision's number, which every
// update advances.
func (s *Server) injectAclPolicy(name string, t map[string]any) bool {
	c := s.clusters
	if c == nil {
		return false
	}
	p := c.acl()
	p.pmu.Lock()
	defer p.pmu.Unlock()
	r := p.byName[name]
	if r == nil || len(r.Revisions) == 0 {
		return false
	}
	t["version"] = strconv.FormatInt(r.Revisions[len(r.Revisions)-1].Number, 10)
	return true
}

// injectInstance answers v1's fields v1beta1's proto lacks.
func (s *Server) injectInstance(ctx context.Context, name string, t map[string]any) bool {
	c := s.created
	if c == nil {
		return false
	}
	c.mu.Lock()
	r, ok := c.byID[name]
	var inst *redispb.Instance
	if ok {
		inst = c.render(r)
	}
	c.mu.Unlock()
	if inst == nil {
		return false
	}
	t["maintenanceVersion"] = inst.GetMaintenanceVersion()
	if av := inst.GetAvailableMaintenanceVersions(); len(av) > 0 {
		t["availableMaintenanceVersions"] = av
	}
	if k := inst.GetCustomerManagedKey(); k != "" {
		t["customerManagedKey"] = k
	}
	if rs := inst.GetSuspensionReasons(); len(rs) > 0 {
		names := make([]string, len(rs))
		for i, x := range rs {
			names[i] = x.String()
		}
		t["suspensionReasons"] = names
	}
	return true
}

// snakePath is a mask path in snake_case.
func snakePath(p string) string {
	var b strings.Builder
	for _, r := range p {
		if r >= 'A' && r <= 'Z' {
			b.WriteByte('_')
			r += 'a' - 'A'
		}
		b.WriteRune(r)
	}
	return b.String()
}

// clusterExtrasCreate sets a new cluster's discovery-only inputs.
func clusterExtrasCreate(e *discoveryExtras, r *clusterRecord) error {
	release, err := createRelease(clusterLine, "")
	if e != nil && e.maintenanceVersion != nil {
		release, err = createRelease(clusterLine, *e.maintenanceVersion)
	}
	if err != nil {
		return err
	}
	r.Release = release
	if e == nil {
		return nil
	}
	if e.allowFewerZones != nil {
		r.AllowFewerZones = *e.allowFewerZones
	}
	if e.simulate || e.ondemand {
		return apierror.InvalidArgument("simulate_maintenance_event and ondemand_maintenance apply to an existing cluster's update, not to its creation")
	}
	return nil
}

// clusterExtrasUpdate applies an update's discovery-only fields, which set
// names (snake_case), to next, and reports whether a maintenance event is
// to run now.
func clusterExtrasUpdate(e *discoveryExtras, set map[string]bool, r, next *clusterRecord) (bool, error) {
	if e == nil {
		return false, nil
	}
	if set["allow_fewer_zones_deployment"] {
		if e.allowFewerZones == nil || *e.allowFewerZones != r.AllowFewerZones {
			return false, apierror.InvalidArgument("allow_fewer_zones_deployment is immutable: it is set only when a cluster is created")
		}
	}
	if set["maintenance_version"] {
		want := ""
		if e.maintenanceVersion != nil {
			want = *e.maintenanceVersion
		}
		current := releaseOf(clusterLine, r.Release)
		mv, err := moveRelease(clusterLine, current, want)
		if err != nil {
			return false, err
		}
		next.Release, next.MaintenanceVersion = mv, want
		if mv != current {
			// Another image (#2446): every node is replaced by one of it,
			// shard by shard, create-before-destroy, as a maintenance
			// event does, so the data is kept.
			return true, nil
		}
	}
	now := set["simulate_maintenance_event"] && e.simulate || set["ondemand_maintenance"] && e.ondemand
	return now, nil
}

// maintainNow runs a maintenance event on name now: one scheduled at this
// moment, which the maintenance loop applies at once.
func (c *clusters) maintainNow(name string) {
	_, _ = c.scheduleMaintenance(name, c.now().UTC())
}

// asString is v when it is a string, and "" otherwise.
func asString(v any) string {
	s, _ := v.(string)
	return s
}
