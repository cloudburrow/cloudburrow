package managedkafka

// Kafka ACLs (#2358 round 2), as Google serves them
// (docs.cloud.google.com/managed-service-for-apache-kafka/docs/
// access-control-kafka-acls and reference/rest/v1/
// projects.locations.clusters.acls, read 2026-12-02).
//
// The ACLs are the brokers' own: StandardAuthorizer keeps them in the
// cluster's KRaft metadata and enforces them on every client, as Google's
// brokers do, with allow.everyone.if.no.acl.found set to true. The API
// reads and changes them through the Kafka protocol, so ACLs made with
// Kafka's own tools are listed too. One Acl resource is one resource
// pattern: its ID names the pattern, its entries are the bindings on it.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"regexp"
	"sort"
	"strings"
	"time"

	mkpb "cloud.google.com/go/managedkafka/apiv1/managedkafkapb"
	"github.com/twmb/franz-go/pkg/kerr"
	"github.com/twmb/franz-go/pkg/kgo"
	"github.com/twmb/franz-go/pkg/kmsg"
	"google.golang.org/grpc/codes"
	"google.golang.org/protobuf/types/known/emptypb"

	"github.com/cloudburrow/cloudburrow/internal/aipfilter"
	"github.com/cloudburrow/cloudburrow/internal/apierror"
)

// maxAclEntries is AclEntries' documented maximum ("The maximum number of
// allowed entries 100", the REST reference and Terraform's; the create
// guide says 1000). Past it a read is truncated and its etag ends in T.
const maxAclEntries = 100

var aclRE = regexp.MustCompile(`^(projects/[^/]+/locations/[^/]+/clusters/[^/]+)/acls/(.+)$`)

// pattern is a Kafka resource pattern.
type pattern struct {
	typ  kmsg.ACLResourceType
	name string
	pat  kmsg.ACLResourcePatternType
}

// aclKinds are the acl ID's resource kinds: literal and prefixed forms and
// the "all" form, with the API's resource_type.
var aclKinds = []struct {
	literal, prefixed, all, apiType string
	typ                             kmsg.ACLResourceType
}{
	{"topic", "topicPrefixed", "allTopics", "TOPIC", kmsg.ACLResourceTypeTopic},
	{"consumerGroup", "consumerGroupPrefixed", "allConsumerGroups", "GROUP", kmsg.ACLResourceTypeGroup},
	{"transactionalId", "transactionalIdPrefixed", "allTransactionalIds", "TRANSACTIONAL_ID", kmsg.ACLResourceTypeTransactionalId},
}

// parseAclID is the pattern an acl ID names.
// UNVERIFIED wording. Docs re-read 2026-12-02, still unanswered: https://docs.cloud.google.com/managed-service-for-apache-kafka/docs/reference/rest/v1/projects.locations.clusters.acls.
func parseAclID(id string) (pattern, error) {
	if id == "cluster" {
		return pattern{kmsg.ACLResourceTypeCluster, "kafka-cluster", kmsg.ACLResourcePatternTypeLiteral}, nil
	}
	for _, k := range aclKinds {
		if id == k.all {
			return pattern{k.typ, "*", kmsg.ACLResourcePatternTypeLiteral}, nil
		}
		kind, name, ok := strings.Cut(id, "/")
		if !ok || name == "" {
			continue
		}
		switch {
		case kind == k.literal && name != "*":
			return pattern{k.typ, name, kmsg.ACLResourcePatternTypeLiteral}, nil
		case kind == k.prefixed:
			return pattern{k.typ, name, kmsg.ACLResourcePatternTypePrefixed}, nil
		}
	}
	return pattern{}, apierror.InvalidArgument("acl_id %q must be cluster, topic/{name}, consumerGroup/{name}, transactionalId/{name}, "+
		"topicPrefixed/{prefix}, consumerGroupPrefixed/{prefix}, transactionalIdPrefixed/{prefix}, allTopics, allConsumerGroups or allTransactionalIds", id)
}

// aclID is a pattern's acl ID, or "" for one the API does not name.
func (p pattern) aclID() string {
	if p.typ == kmsg.ACLResourceTypeCluster && p.pat == kmsg.ACLResourcePatternTypeLiteral && p.name == "kafka-cluster" {
		return "cluster"
	}
	for _, k := range aclKinds {
		if k.typ != p.typ {
			continue
		}
		switch {
		case p.pat == kmsg.ACLResourcePatternTypeLiteral && p.name == "*":
			return k.all
		case p.pat == kmsg.ACLResourcePatternTypeLiteral:
			return k.literal + "/" + p.name
		case p.pat == kmsg.ACLResourcePatternTypePrefixed:
			return k.prefixed + "/" + p.name
		}
	}
	return ""
}

func (p pattern) apiType() string {
	if p.typ == kmsg.ACLResourceTypeCluster {
		return "CLUSTER"
	}
	for _, k := range aclKinds {
		if k.typ == p.typ {
			return k.apiType
		}
	}
	return ""
}

// aclOps are AclEntry.operation's values.
var aclOps = map[string]kmsg.ACLOperation{
	"ALL": kmsg.ACLOperationAll, "READ": kmsg.ACLOperationRead, "WRITE": kmsg.ACLOperationWrite,
	"CREATE": kmsg.ACLOperationCreate, "DELETE": kmsg.ACLOperationDelete, "ALTER": kmsg.ACLOperationAlter,
	"DESCRIBE": kmsg.ACLOperationDescribe, "CLUSTER_ACTION": kmsg.ACLOperationClusterAction,
	"DESCRIBE_CONFIGS": kmsg.ACLOperationDescribeConfigs, "ALTER_CONFIGS": kmsg.ACLOperationAlterConfigs,
	"IDEMPOTENT_WRITE": kmsg.ACLOperationIdempotentWrite,
}

var aclPerms = map[string]kmsg.ACLPermissionType{"ALLOW": kmsg.ACLPermissionTypeAllow, "DENY": kmsg.ACLPermissionTypeDeny}

func opName(o kmsg.ACLOperation) string {
	for n, v := range aclOps {
		if v == o {
			return n
		}
	}
	return ""
}

func permName(p kmsg.ACLPermissionType) string {
	for n, v := range aclPerms {
		if v == p {
			return n
		}
	}
	return ""
}

// binding is one entry, as Kafka keeps it.
type binding struct {
	principal string
	perm      kmsg.ACLPermissionType
	op        kmsg.ACLOperation
	host      string
}

func (b binding) entry() *mkpb.AclEntry {
	return &mkpb.AclEntry{Principal: b.principal, PermissionType: permName(b.perm), Operation: opName(b.op), Host: b.host}
}

func (b binding) key() string {
	return b.principal + "\x00" + permName(b.perm) + "\x00" + opName(b.op) + "\x00" + b.host
}

// checkEntry reads an AclEntry: values case insensitive, the principal
// "User:" and a Google account (or "User:*"), the host "*".
// UNVERIFIED wording. Docs re-read 2026-12-02, still unanswered: https://docs.cloud.google.com/managed-service-for-apache-kafka/docs/access-control-kafka-acls.
func checkEntry(e *mkpb.AclEntry, i int) (binding, error) {
	if e == nil {
		return binding{}, apierror.InvalidArgument("acl_entries[%d] is required", i)
	}
	p := e.GetPrincipal()
	if !strings.HasPrefix(p, "User:") || len(p) == len("User:") {
		return binding{}, apierror.InvalidArgument("acl_entries[%d].principal %q must be User: and a Google Cloud account, such as User:client@project.iam.gserviceaccount.com, or User:*", i, p)
	}
	perm := strings.ToUpper(e.GetPermissionType())
	if perm == "" {
		perm = "ALLOW"
	}
	pt, ok := aclPerms[perm]
	if !ok {
		return binding{}, apierror.InvalidArgument("acl_entries[%d].permission_type %q must be ALLOW or DENY", i, e.GetPermissionType())
	}
	op, ok := aclOps[strings.ToUpper(e.GetOperation())]
	if !ok {
		return binding{}, apierror.InvalidArgument("acl_entries[%d].operation %q must be ALL, READ, WRITE, CREATE, DELETE, ALTER, DESCRIBE, CLUSTER_ACTION, DESCRIBE_CONFIGS, ALTER_CONFIGS or IDEMPOTENT_WRITE", i, e.GetOperation())
	}
	if e.GetHost() != "*" {
		return binding{}, apierror.InvalidArgument("acl_entries[%d].host %q must be \"*\" for Managed Service for Apache Kafka", i, e.GetHost())
	}
	return binding{principal: p, perm: pt, op: op, host: "*"}, nil
}

func checkEntries(es []*mkpb.AclEntry) ([]binding, error) {
	if len(es) == 0 {
		return nil, apierror.InvalidArgument("acl.acl_entries must not be empty")
	}
	if len(es) > maxAclEntries {
		return nil, apierror.InvalidArgument("acl.acl_entries has %d entries; the maximum is %d", len(es), maxAclEntries)
	}
	seen := map[string]bool{}
	var out []binding
	for i, e := range es {
		b, err := checkEntry(e, i)
		if err != nil {
			return nil, err
		}
		if !seen[b.key()] {
			seen[b.key()] = true
			out = append(out, b)
		}
	}
	return out, nil
}

func sortBindings(bs []binding) {
	sort.Slice(bs, func(i, j int) bool { return bs[i].key() < bs[j].key() })
}

// etag is a digest of the entries; "T" ends a truncated one.
func etag(bs []binding, truncated bool) string {
	h := sha256.New()
	for _, b := range bs {
		h.Write([]byte(b.key() + "\x01"))
	}
	t := "W/" + hex.EncodeToString(h.Sum(nil)[:4])
	if truncated {
		t += "T"
	}
	return t
}

// aclOf is the Acl resource of a pattern's bindings.
func aclOf(cluster string, p pattern, bs []binding) *mkpb.Acl {
	sortBindings(bs)
	truncated := len(bs) > maxAclEntries
	shown := bs
	if truncated {
		shown = bs[:maxAclEntries]
	}
	a := &mkpb.Acl{Name: cluster + "/acls/" + p.aclID(), Etag: etag(bs, truncated), ResourceType: p.apiType(),
		ResourceName: p.name, PatternType: strings.ToUpper(p.pat.String())}
	for _, b := range shown {
		a.AclEntries = append(a.AclEntries, b.entry())
	}
	return a
}

func splitAcl(name string) (cluster string, p pattern, err error) {
	m := aclRE.FindStringSubmatch(name)
	if m == nil || clusterRE.FindStringSubmatch(m[1]) == nil {
		return "", pattern{}, apierror.InvalidArgument("name %q must be projects/{project}/locations/{location}/clusters/{cluster}/acls/{acl_id}", name)
	}
	p, err = parseAclID(m[2])
	return m[1], p, err
}

// describe reads the bindings of one pattern, or of every pattern (p nil).
// It asks broker 0, the controller's: each broker applies the controller's
// ACL records on its own, so asking whichever broker is at hand could read
// a write back stale after settle saw it.
func (a *admin) describe(ctx context.Context, p *pattern) (map[pattern][]binding, error) {
	return a.describeOn(ctx, a.cl.Broker(0), p)
}

// describeOn reads the bindings of p (every pattern when nil) as broker br
// has applied them.
func (a *admin) describeOn(ctx context.Context, br *kgo.Broker, p *pattern) (map[pattern][]binding, error) {
	req := kmsg.NewPtrDescribeACLsRequest()
	req.ResourceType = kmsg.ACLResourceTypeAny
	req.ResourcePatternType = kmsg.ACLResourcePatternTypeAny
	req.Operation = kmsg.ACLOperationAny
	req.PermissionType = kmsg.ACLPermissionTypeAny
	if p != nil {
		req.ResourceType, req.ResourcePatternType = p.typ, p.pat
		req.ResourceName = kmsg.StringPtr(p.name)
	}
	resp, err := req.RequestWith(ctx, br)
	if err != nil {
		return nil, err
	}
	if err := kerr.ErrorForCode(resp.ErrorCode); err != nil {
		return nil, err
	}
	out := map[pattern][]binding{}
	for _, r := range resp.Resources {
		pk := pattern{r.ResourceType, r.ResourceName, r.ResourcePatternType}
		if pk.aclID() == "" {
			continue
		}
		for _, x := range r.ACLs {
			out[pk] = append(out[pk], binding{principal: x.Principal, perm: x.PermissionType, op: x.Operation, host: x.Host})
		}
	}
	return out, nil
}

// create adds bindings on p.
func (a *admin) create(ctx context.Context, p pattern, bs []binding) error {
	if len(bs) == 0 {
		return nil
	}
	req := kmsg.NewPtrCreateACLsRequest()
	for _, b := range bs {
		c := kmsg.NewCreateACLsRequestCreation()
		c.ResourceType, c.ResourceName, c.ResourcePatternType = p.typ, p.name, p.pat
		c.Principal, c.Host, c.Operation, c.PermissionType = b.principal, b.host, b.op, b.perm
		req.Creations = append(req.Creations, c)
	}
	resp, err := req.RequestWith(ctx, a.cl)
	if err != nil {
		return err
	}
	for _, r := range resp.Results {
		if err := kerr.ErrorForCode(r.ErrorCode); err != nil {
			return err
		}
	}
	return nil
}

// remove deletes bindings on p.
func (a *admin) remove(ctx context.Context, p pattern, bs []binding) error {
	if len(bs) == 0 {
		return nil
	}
	req := kmsg.NewPtrDeleteACLsRequest()
	for _, b := range bs {
		f := kmsg.NewDeleteACLsRequestFilter()
		f.ResourceType, f.ResourceName, f.ResourcePatternType = p.typ, kmsg.StringPtr(p.name), p.pat
		f.Principal, f.Host, f.Operation, f.PermissionType = kmsg.StringPtr(b.principal), kmsg.StringPtr(b.host), b.op, b.perm
		req.Filters = append(req.Filters, f)
	}
	resp, err := req.RequestWith(ctx, a.cl)
	if err != nil {
		return err
	}
	for _, r := range resp.Results {
		if err := kerr.ErrorForCode(r.ErrorCode); err != nil {
			return err
		}
	}
	return nil
}

// aclSettleTimeout bounds how long an ACL write waits for every broker to
// apply it. Google documents no propagation delay for Kafka ACLs: neither
// https://docs.cloud.google.com/managed-service-for-apache-kafka/docs/access-control-kafka-acls
// nor .../docs/kafka-acls/update-kafka-acls nor the REST reference's
// removeAclEntry (read 2026-12-14) mentions one, so a change is in force
// on the whole cluster when the call returns.
const aclSettleTimeout = 30 * time.Second

// settle waits until every broker reads p as want, and returns broker 0's
// read. Each broker applies the controller's ACL records from its own copy
// of the metadata log, and a request is authorized by the broker it
// reaches (a produce by its partition's leader), so a write is in force
// only once all of them have it. Before #2970 settle asked broker 0 alone:
// RemoveAclEntry deleted a topic's last entry, and the partition leader
// still refused bob's produce.
func (a *admin) settle(ctx context.Context, p pattern, want []binding) []binding {
	wantKey := etag(want, false)
	deadline := time.Now().Add(aclSettleTimeout)
	last := want
	for {
		bs, read, done := a.settledOnEvery(ctx, p, wantKey)
		if read {
			last = bs
		}
		if done || time.Now().After(deadline) {
			return last
		}
		select {
		case <-ctx.Done():
			return last
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// settledOnEvery reads p on every live broker. read says broker 0 (the
// lowest ID) answered, with bs its bindings; done, that every broker's
// bindings make wantKey.
func (a *admin) settledOnEvery(ctx context.Context, p pattern, wantKey string) (bs []binding, read, done bool) {
	md, err := a.adm.BrokerMetadata(ctx)
	if err != nil || len(md.Brokers) == 0 {
		return nil, false, false
	}
	done = true
	for i, b := range md.Brokers {
		got, err := a.describeOn(ctx, a.cl.Broker(int(b.NodeID)), &p)
		if err != nil {
			return bs, read, false
		}
		mine := got[p]
		sortBindings(mine)
		if i == 0 {
			bs, read = mine, true
		}
		if etag(mine, false) != wantKey {
			done = false
		}
	}
	return bs, read, done
}

func aclErr(err error, name string) error {
	if err == nil {
		return nil
	}
	if e, ok := err.(*apierror.Error); ok {
		return e
	}
	return kafkaErr(err, name)
}

// ListAcls lists a cluster's ACLs, one per resource pattern, by name.
func (s *Server) ListAcls(ctx context.Context, req *mkpb.ListAclsRequest) (*mkpb.ListAclsResponse, error) {
	if req.GetPageSize() < 0 {
		return nil, apierror.InvalidArgument("page_size must not be negative")
	}
	a, err := s.adminOf(req.GetParent())
	if err != nil {
		return nil, err
	}
	all, err := a.describe(ctx, nil)
	if err != nil {
		return nil, aclErr(err, req.GetParent())
	}
	var out []*mkpb.Acl
	for p, bs := range all {
		out = append(out, aclOf(req.GetParent(), p, bs))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].GetName() < out[j].GetName() })
	page, next, err := aipfilter.Page("mk-acls:"+req.GetParent(), out, req.GetPageToken(), pageSize(req.GetPageSize()))
	if err != nil {
		return nil, err
	}
	return &mkpb.ListAclsResponse{Acls: page, NextPageToken: next}, nil
}

// GetAcl describes the ACL of one resource pattern.
func (s *Server) GetAcl(ctx context.Context, req *mkpb.GetAclRequest) (*mkpb.Acl, error) {
	cluster, p, err := splitAcl(req.GetName())
	if err != nil {
		return nil, err
	}
	a, err := s.adminOf(cluster)
	if err != nil {
		return nil, err
	}
	got, err := a.describe(ctx, &p)
	if err != nil {
		return nil, aclErr(err, req.GetName())
	}
	if len(got[p]) == 0 {
		return nil, apierror.NotFound("Resource '%s' was not found", req.GetName())
	}
	return aclOf(cluster, p, got[p]), nil
}

// CreateAcl creates the ACL of a resource pattern that has none.
// UNVERIFIED (re-read 2026-12-02): the code for a pattern that already has bindings (Google
// documents none; ALREADY_EXISTS as for every resource). Docs re-read
// 2026-12-02, still unanswered: https://docs.cloud.google.com/managed-service-for-apache-kafka/docs/kafka-acls/create-kafka-acls.
func (s *Server) CreateAcl(ctx context.Context, req *mkpb.CreateAclRequest) (*mkpb.Acl, error) {
	p, err := parseAclID(req.GetAclId())
	if err != nil {
		return nil, err
	}
	bs, err := checkEntries(req.GetAcl().GetAclEntries())
	if err != nil {
		return nil, err
	}
	name := req.GetParent() + "/acls/" + req.GetAclId()
	a, err := s.adminOf(req.GetParent())
	if err != nil {
		return nil, err
	}
	got, err := a.describe(ctx, &p)
	if err != nil {
		return nil, aclErr(err, name)
	}
	if len(got[p]) > 0 {
		return nil, apierror.AlreadyExists("Resource '%s' already exists", name)
	}
	if err := a.create(ctx, p, bs); err != nil {
		return nil, aclErr(err, name)
	}
	return aclOf(req.GetParent(), p, a.settle(ctx, p, bs)), nil
}

// UpdateAcl replaces an ACL's entries, given its current etag ("Callers
// are required to put that etag in the request"); acl_entries must not be
// empty ("to remove all acl entries for an acl, use DeleteAcl").
// UNVERIFIED: ABORTED for a stale etag (AIP-154; Google documents no
// code). Docs re-read 2026-12-02, still unanswered: https://docs.cloud.google.com/managed-service-for-apache-kafka/docs/kafka-acls/update-kafka-acls.
func (s *Server) UpdateAcl(ctx context.Context, req *mkpb.UpdateAclRequest) (*mkpb.Acl, error) {
	in := req.GetAcl()
	cluster, p, err := splitAcl(in.GetName())
	if err != nil {
		return nil, err
	}
	for _, path := range req.GetUpdateMask().GetPaths() {
		// gcloud's acls update sends etag in the mask beside acl_entries:
		// the etag is the update's precondition, checked below.
		if sp := snake(path); sp != "acl_entries" && sp != "etag" && sp != "*" {
			return nil, apierror.InvalidArgument("update_mask path %q cannot be updated", path)
		}
	}
	if in.GetEtag() == "" {
		return nil, apierror.InvalidArgument("acl.etag is required: read the acl with GetAcl and send its etag")
	}
	want, err := checkEntries(in.GetAclEntries())
	if err != nil {
		return nil, err
	}
	a, err := s.adminOf(cluster)
	if err != nil {
		return nil, err
	}
	got, err := a.describe(ctx, &p)
	if err != nil {
		return nil, aclErr(err, in.GetName())
	}
	cur := got[p]
	if len(cur) == 0 {
		return nil, apierror.NotFound("Resource '%s' was not found", in.GetName())
	}
	sortBindings(cur)
	curTag := etag(cur, len(cur) > maxAclEntries)
	if strings.HasSuffix(curTag, "T") {
		return nil, apierror.FailedPrecondition("acl %s has more than %d entries: update it with Apache Kafka's own tools", in.GetName(), maxAclEntries)
	}
	if in.GetEtag() != curTag {
		return nil, &apierror.Error{Code: codes.Aborted, Message: "the acl's etag " + in.GetEtag() + " is stale: it was changed since it was read; read it again"}
	}
	have := map[string]bool{}
	for _, b := range cur {
		have[b.key()] = true
	}
	keep := map[string]bool{}
	var add, drop []binding
	for _, b := range want {
		keep[b.key()] = true
		if !have[b.key()] {
			add = append(add, b)
		}
	}
	for _, b := range cur {
		if !keep[b.key()] {
			drop = append(drop, b)
		}
	}
	if err := a.create(ctx, p, add); err != nil {
		return nil, aclErr(err, in.GetName())
	}
	if err := a.remove(ctx, p, drop); err != nil {
		return nil, aclErr(err, in.GetName())
	}
	return aclOf(cluster, p, a.settle(ctx, p, want)), nil
}

// DeleteAcl deletes every entry of an ACL: the pattern's resources fall
// back to "all authenticated principals" unless another pattern matches.
func (s *Server) DeleteAcl(ctx context.Context, req *mkpb.DeleteAclRequest) (*emptypb.Empty, error) {
	cluster, p, err := splitAcl(req.GetName())
	if err != nil {
		return nil, err
	}
	a, err := s.adminOf(cluster)
	if err != nil {
		return nil, err
	}
	got, err := a.describe(ctx, &p)
	if err != nil {
		return nil, aclErr(err, req.GetName())
	}
	if len(got[p]) == 0 {
		return nil, apierror.NotFound("Resource '%s' was not found", req.GetName())
	}
	if err := a.remove(ctx, p, got[p]); err != nil {
		return nil, aclErr(err, req.GetName())
	}
	a.settle(ctx, p, nil)
	return &emptypb.Empty{}, nil
}

// AddAclEntry adds an entry to an ACL, creating the ACL if it does not
// exist yet; it takes no etag.
// UNVERIFIED: ALREADY_EXISTS for an entry the ACL has (Google documents no
// code). Docs re-read 2026-12-02, still unanswered: https://docs.cloud.google.com/managed-service-for-apache-kafka/docs/kafka-acls/update-kafka-acls.
func (s *Server) AddAclEntry(ctx context.Context, req *mkpb.AddAclEntryRequest) (*mkpb.AddAclEntryResponse, error) {
	cluster, p, err := splitAcl(req.GetAcl())
	if err != nil {
		return nil, err
	}
	b, err := checkEntry(req.GetAclEntry(), 0)
	if err != nil {
		return nil, err
	}
	a, err := s.adminOf(cluster)
	if err != nil {
		return nil, err
	}
	got, err := a.describe(ctx, &p)
	if err != nil {
		return nil, aclErr(err, req.GetAcl())
	}
	cur := got[p]
	for _, c := range cur {
		if c.key() == b.key() {
			return nil, apierror.AlreadyExists("acl %s already has the entry %s %s %s", req.GetAcl(), b.principal, permName(b.perm), opName(b.op))
		}
	}
	if len(cur) >= maxAclEntries {
		return nil, apierror.InvalidArgument("acl %s has %d entries; the maximum is %d", req.GetAcl(), len(cur), maxAclEntries)
	}
	if err := a.create(ctx, p, []binding{b}); err != nil {
		return nil, aclErr(err, req.GetAcl())
	}
	want := append(append([]binding(nil), cur...), b)
	return &mkpb.AddAclEntryResponse{Acl: aclOf(cluster, p, a.settle(ctx, p, want)), AclCreated: len(cur) == 0}, nil
}

// RemoveAclEntry removes an entry from an ACL, deleting the ACL with its
// last entry ("acl_deleted").
// UNVERIFIED: NOT_FOUND for an entry the ACL lacks (Google documents no
// code). Docs re-read 2026-12-02, still unanswered: https://docs.cloud.google.com/managed-service-for-apache-kafka/docs/kafka-acls/update-kafka-acls.
func (s *Server) RemoveAclEntry(ctx context.Context, req *mkpb.RemoveAclEntryRequest) (*mkpb.RemoveAclEntryResponse, error) {
	cluster, p, err := splitAcl(req.GetAcl())
	if err != nil {
		return nil, err
	}
	b, err := checkEntry(req.GetAclEntry(), 0)
	if err != nil {
		return nil, err
	}
	a, err := s.adminOf(cluster)
	if err != nil {
		return nil, err
	}
	got, err := a.describe(ctx, &p)
	if err != nil {
		return nil, aclErr(err, req.GetAcl())
	}
	cur := got[p]
	if len(cur) == 0 {
		return nil, apierror.NotFound("Resource '%s' was not found", req.GetAcl())
	}
	var rest []binding
	found := false
	for _, c := range cur {
		if c.key() == b.key() {
			found = true
			continue
		}
		rest = append(rest, c)
	}
	if !found {
		return nil, apierror.NotFound("acl %s has no entry %s %s %s", req.GetAcl(), b.principal, permName(b.perm), opName(b.op))
	}
	if err := a.remove(ctx, p, []binding{b}); err != nil {
		return nil, aclErr(err, req.GetAcl())
	}
	left := a.settle(ctx, p, rest)
	if len(rest) == 0 {
		return &mkpb.RemoveAclEntryResponse{Result: &mkpb.RemoveAclEntryResponse_AclDeleted{AclDeleted: true}}, nil
	}
	return &mkpb.RemoveAclEntryResponse{Result: &mkpb.RemoveAclEntryResponse_Acl{Acl: aclOf(cluster, p, left)}}, nil
}
