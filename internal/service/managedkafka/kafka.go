package managedkafka

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	mkpb "cloud.google.com/go/managedkafka/apiv1/managedkafkapb"
	"github.com/twmb/franz-go/pkg/kadm"
	"github.com/twmb/franz-go/pkg/kerr"
	"github.com/twmb/franz-go/pkg/kgo"
	"github.com/twmb/franz-go/pkg/kmsg"
	"github.com/twmb/franz-go/pkg/sasl/plain"
	"google.golang.org/grpc/codes"
	"google.golang.org/protobuf/types/known/emptypb"

	"github.com/cloudburrow/cloudburrow/internal/aipfilter"
	"github.com/cloudburrow/cloudburrow/internal/apierror"
	"github.com/cloudburrow/cloudburrow/internal/components"
)

// Topics and consumer groups are the brokers' own: every call reads or
// changes them through the Kafka protocol (the admin client below, on the
// brokers' client listeners through their tunnels), so what a client does
// through Kafka and what the API does are the same state.

// admin is a cluster's Kafka admin client.
type admin struct {
	cl  *kgo.Client
	adm *kadm.Client

	mu      sync.Mutex
	created map[string]time.Time // topics this admin created, by when
}

// fresh reports whether topic was created in the last 30 seconds: each
// broker learns of a topic from the controller's metadata log, and under
// load one may not have it yet when the next call reaches it.
func (a *admin) fresh(topic string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	t, ok := a.created[topic]
	return ok && time.Since(t) < 30*time.Second
}

// missingFresh reports whether a topic this admin created in the last 30
// seconds is missing from details.
func (a *admin) missingFresh(details kadm.TopicDetails) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	for t, at := range a.created {
		if _, ok := details[t]; !ok && time.Since(at) < 30*time.Second {
			return true
		}
	}
	return false
}

// retryFresh runs op, again every 200ms for up to thirty seconds while it
// fails with an unknown topic and the topic is fresh.
func (a *admin) retryFresh(ctx context.Context, topic string, op func() error) error {
	for attempt := 0; ; attempt++ {
		err := op()
		if attempt >= 150 || !a.fresh(topic) || !(errors.Is(err, kerr.UnknownTopicOrPartition) || errors.Is(err, kerr.UnknownTopicID)) {
			return err
		}
		select {
		case <-ctx.Done():
			return err
		case <-time.After(200 * time.Millisecond):
		}
	}
}

// newAdmin is an admin client of the brokers at addrs (their host
// addresses, in broker order). The brokers advertise their client
// listeners at broker-N.Domain, which the host need not resolve: the
// client dials the tunnel of the broker a name is.
func newAdmin(spec Spec, addrs []string) *admin {
	byHost := map[string]string{"bootstrap." + spec.Domain: addrs[0]}
	for i, a := range addrs {
		byHost[spec.BrokerHost(i)] = a
	}
	d := &net.Dialer{Timeout: 10 * time.Second}
	cl, err := kgo.NewClient(kgo.SeedBrokers(addrs[0]), kgo.ClientID("cloudburrow-managedkafka"),
		kgo.SASL(plain.Auth{User: components.KafkaAdminUser, Pass: spec.AdminSecret}.AsMechanism()),
		kgo.Dialer(func(ctx context.Context, network, host string) (net.Conn, error) {
			if h, _, err := net.SplitHostPort(host); err == nil {
				if a, ok := byHost[h]; ok {
					host = a
				}
			}
			return d.DialContext(ctx, network, host)
		}),
		kgo.RetryTimeout(20*time.Second))
	if err != nil {
		// Only a bad option fails NewClient.
		panic(err)
	}
	return &admin{cl: cl, adm: kadm.NewClient(cl)}
}

func (a *admin) close() { a.cl.Close() }

// upsertSCRAM sets user's SCRAM-SHA-512 password, which the brokers apply
// through their metadata log, and waits until they know it.
func (a *admin) upsertSCRAM(ctx context.Context, user, password string) error {
	deadline := time.Now().Add(90 * time.Second)
	for {
		rs, err := a.adm.AlterUserSCRAMs(ctx, nil, []kadm.UpsertSCRAM{{User: user, Mechanism: kadm.ScramSha512,
			Iterations: scramIterations, Password: password}})
		if err == nil {
			err = rs.Error()
		}
		if err == nil {
			ds, derr := a.adm.DescribeUserSCRAMs(ctx, user)
			if derr == nil && ds[user].Err == nil && len(ds[user].CredInfos) > 0 {
				return nil
			}
			err = derr
		}
		if time.Now().After(deadline) || ctx.Err() != nil {
			if err == nil {
				err = errors.New("the brokers do not list the login yet")
			}
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
	}
}

// scramIterations is Kafka's least for SCRAM-SHA-512.
const scramIterations = 4096

var (
	topicRE = regexp.MustCompile(`^(projects/[^/]+/locations/[^/]+/clusters/[^/]+)/topics/([^/]+)$`)
	groupRE = regexp.MustCompile(`^(projects/[^/]+/locations/[^/]+/clusters/[^/]+)/consumerGroups/([^/]+)$`)
	// Kafka's legal topic names (org.apache.kafka.common.internals.Topic).
	topicIDRE = regexp.MustCompile(`^[a-zA-Z0-9._-]{1,249}$`)
)

// adminOf is the admin client of a cluster whose brokers serve.
// UNVERIFIED wording for a cluster that is not ACTIVE.
// Docs re-read 2026-12-02, still unanswered: https://docs.cloud.google.com/managed-service-for-apache-kafka/docs/create-cluster.
func (s *Server) adminOf(cluster string) (*admin, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, err := s.clusterLocked(cluster)
	if err != nil {
		return nil, err
	}
	switch {
	case r.C.GetState() == mkpb.Cluster_CREATING || r.C.GetState() == mkpb.Cluster_DELETING:
		return nil, apierror.FailedPrecondition("Cluster %s is %s, not ACTIVE", cluster, r.C.GetState())
	case r.admin == nil && r.startErr != "":
		return nil, &apierror.Error{Code: codes.Unavailable, Message: "the cluster's brokers did not start: " + r.startErr}
	case r.admin == nil:
		return nil, &apierror.Error{Code: codes.Unavailable, Message: "the cluster's brokers are starting; retry shortly"}
	}
	return r.admin, nil
}

// kafkaErr maps a Kafka error to the API's.
func kafkaErr(err error, name string) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, kerr.TopicAlreadyExists):
		return apierror.AlreadyExists("Resource '%s' already exists", name)
	case errors.Is(err, kerr.UnknownTopicOrPartition), errors.Is(err, kerr.UnknownTopicID), errors.Is(err, kerr.GroupIDNotFound):
		return apierror.NotFound("Resource '%s' was not found", name)
	case errors.Is(err, kerr.InvalidPartitions), errors.Is(err, kerr.InvalidReplicationFactor), errors.Is(err, kerr.InvalidConfig),
		errors.Is(err, kerr.InvalidTopicException), errors.Is(err, kerr.PolicyViolation), errors.Is(err, kerr.InvalidReplicaAssignment),
		errors.Is(err, kerr.InvalidRequest):
		return apierror.InvalidArgument("%s: %v", name, err)
	case errors.Is(err, kerr.NonEmptyGroup):
		return apierror.FailedPrecondition("Consumer group %s has active members", name)
	}
	var ke *kerr.Error
	if errors.As(err, &ke) {
		return apierror.Internal(err, "%s: %v", name, err)
	}
	return &apierror.Error{Code: codes.Unavailable, Message: "the cluster's brokers did not answer: " + err.Error(), Cause: err}
}

// topicIDs splits a topic name.
func splitTopic(name string) (cluster, topic string, err error) {
	m := topicRE.FindStringSubmatch(name)
	if m == nil || clusterRE.FindStringSubmatch(m[1]) == nil {
		return "", "", apierror.InvalidArgument("name %q must be projects/{project}/locations/{location}/clusters/{cluster}/topics/{topic}", name)
	}
	return m[1], m[2], nil
}

func splitGroup(name string) (cluster, group string, err error) {
	m := groupRE.FindStringSubmatch(name)
	if m == nil || clusterRE.FindStringSubmatch(m[1]) == nil {
		return "", "", apierror.InvalidArgument("name %q must be projects/{project}/locations/{location}/clusters/{cluster}/consumerGroups/{consumer_group}", name)
	}
	return m[1], m[2], nil
}

// overrides are a topic's configs set on it, not the cluster's defaults.
func (a *admin) overrides(ctx context.Context, topics ...string) (map[string]map[string]string, error) {
	out := map[string]map[string]string{}
	if len(topics) == 0 {
		return out, nil
	}
	rcs, err := a.adm.DescribeTopicConfigs(ctx, topics...)
	// A topic just created may be unknown to the broker asked (fresh);
	// with several topics, any one of them may be.
	for attempt := 0; attempt < 50 && anyFresh(a, topics); attempt++ {
		if err == nil && !anyUnknown(rcs) {
			break
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(200 * time.Millisecond):
		}
		rcs, err = a.adm.DescribeTopicConfigs(ctx, topics...)
	}
	if err != nil {
		return nil, err
	}
	for _, rc := range rcs {
		if rc.Err != nil && len(topics) > 1 && errors.Is(rc.Err, kerr.UnknownTopicOrPartition) {
			continue // deleted since it was listed
		}
		if rc.Err != nil {
			// Listed a moment ago and gone now: deleted in between, so
			// it is left out rather than failing the whole call.
			if len(topics) > 1 && errors.Is(rc.Err, kerr.UnknownTopicOrPartition) {
				continue
			}
			return nil, rc.Err
		}
		m := map[string]string{}
		for _, c := range rc.Configs {
			if c.Source == kmsg.ConfigSourceDynamicTopicConfig && c.Value != nil {
				m[c.Key] = *c.Value
			}
		}
		if len(m) > 0 {
			out[rc.Name] = m
		}
	}
	return out, nil
}

func anyFresh(a *admin, topics []string) bool {
	for _, t := range topics {
		if a.fresh(t) {
			return true
		}
	}
	return false
}

func anyUnknown(rcs kadm.ResourceConfigs) bool {
	for _, rc := range rcs {
		if errors.Is(rc.Err, kerr.UnknownTopicOrPartition) {
			return true
		}
	}
	return len(rcs) == 0
}

func topicOf(cluster string, d kadm.TopicDetail, configs map[string]string) *mkpb.Topic {
	t := &mkpb.Topic{Name: cluster + "/topics/" + d.Topic, PartitionCount: int32(len(d.Partitions)), Configs: configs}
	for _, p := range d.Partitions {
		t.ReplicationFactor = int32(len(p.Replicas))
		break
	}
	return t
}

// ListTopics lists a cluster's topics, its internal ones aside, by name.
func (s *Server) ListTopics(ctx context.Context, req *mkpb.ListTopicsRequest) (*mkpb.ListTopicsResponse, error) {
	if req.GetPageSize() < 0 {
		return nil, apierror.InvalidArgument("page_size must not be negative")
	}
	a, err := s.adminOf(req.GetParent())
	if err != nil {
		return nil, err
	}
	details, err := a.adm.ListTopics(ctx)
	// A broker that has not yet learnt of a topic this admin just created
	// lists without it: ask again, for up to thirty seconds, until every
	// fresh topic is listed (#2358 round 3: seen on a loaded machine).
	for attempt := 0; err == nil && attempt < 150 && a.missingFresh(details); attempt++ {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(200 * time.Millisecond):
		}
		details, err = a.adm.ListTopics(ctx)
	}
	if err != nil {
		return nil, kafkaErr(err, req.GetParent())
	}
	names := details.Names()
	sort.Strings(names)
	size := int(req.GetPageSize())
	if size == 0 {
		// "If unset or zero, all topics for the parent is returned."
		size = len(names) + 1
	}
	page, next, err := aipfilter.Page("mk-topics:"+req.GetParent(), names, req.GetPageToken(), size)
	if err != nil {
		return nil, err
	}
	cfgs, err := a.overrides(ctx, page...)
	if err != nil {
		return nil, kafkaErr(err, req.GetParent())
	}
	out := &mkpb.ListTopicsResponse{NextPageToken: next}
	for _, n := range page {
		out.Topics = append(out.Topics, topicOf(req.GetParent(), details[n], cfgs[n]))
	}
	return out, nil
}

// GetTopic describes a topic.
func (s *Server) GetTopic(ctx context.Context, req *mkpb.GetTopicRequest) (*mkpb.Topic, error) {
	cluster, topic, err := splitTopic(req.GetName())
	if err != nil {
		return nil, err
	}
	a, err := s.adminOf(cluster)
	if err != nil {
		return nil, err
	}
	return a.topic(ctx, cluster, topic, req.GetName())
}

func (a *admin) topic(ctx context.Context, cluster, topic, name string) (*mkpb.Topic, error) {
	var d kadm.TopicDetail
	for attempt := 0; ; attempt++ {
		details, err := a.adm.ListTopics(ctx, topic)
		if err != nil {
			return nil, kafkaErr(err, name)
		}
		var ok bool
		d, ok = details[topic]
		missing := !ok || errors.Is(d.Err, kerr.UnknownTopicOrPartition)
		if missing && attempt < 150 && a.fresh(topic) {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(200 * time.Millisecond):
			}
			continue
		}
		if !ok {
			return nil, apierror.NotFound("Resource '%s' was not found", name)
		}
		break
	}
	if d.Err != nil {
		return nil, kafkaErr(d.Err, name)
	}
	cfgs, err := a.overrides(ctx, topic)
	if err != nil {
		return nil, kafkaErr(err, name)
	}
	return topicOf(cluster, d, cfgs[topic]), nil
}

// CreateTopic creates a topic on the brokers.
// UNVERIFIED wording of the argument errors. Docs re-read 2026-12-02,
// still unanswered: https://docs.cloud.google.com/managed-service-for-apache-kafka/docs/create-topic.
func (s *Server) CreateTopic(ctx context.Context, req *mkpb.CreateTopicRequest) (*mkpb.Topic, error) {
	id := req.GetTopicId()
	if !topicIDRE.MatchString(id) || id == "." || id == ".." {
		return nil, apierror.InvalidArgument("topic_id %q must be 1 to 249 characters of ASCII letters, digits, '.', '_' and '-', and not '.' or '..'", id)
	}
	t := req.GetTopic()
	if t == nil {
		return nil, apierror.InvalidArgument("topic is required")
	}
	if t.GetPartitionCount() <= 0 {
		return nil, apierror.InvalidArgument("topic.partition_count must be positive, not %d", t.GetPartitionCount())
	}
	if t.GetReplicationFactor() <= 0 || t.GetReplicationFactor() > 32767 {
		return nil, apierror.InvalidArgument("topic.replication_factor must be positive, not %d", t.GetReplicationFactor())
	}
	a, err := s.adminOf(req.GetParent())
	if err != nil {
		return nil, err
	}
	name := req.GetParent() + "/topics/" + id
	cfg := map[string]*string{}
	for k, v := range t.GetConfigs() {
		cfg[k] = kadm.StringPtr(v)
	}
	if _, err := a.adm.CreateTopic(ctx, t.GetPartitionCount(), int16(t.GetReplicationFactor()), cfg, id); err != nil {
		return nil, kafkaErr(err, name)
	}
	// The controller answers before every broker's metadata has the
	// topic; Google's CreateTopic returns a topic the next call finds.
	a.mu.Lock()
	if a.created == nil {
		a.created = map[string]time.Time{}
	}
	a.created[id] = time.Now()
	a.mu.Unlock()
	a.waitTopic(ctx, id)
	configs := t.GetConfigs()
	if len(configs) == 0 {
		configs = nil
	}
	return &mkpb.Topic{Name: name, PartitionCount: t.GetPartitionCount(), ReplicationFactor: t.GetReplicationFactor(), Configs: configs}, nil
}

// configKeyRE is a mask path naming one config: configs["k"] or configs.k.
var configKeyRE = regexp.MustCompile(`^configs(?:\["([^"]+)"\]|\.(.+))$`)

// UpdateTopic increases a topic's partitions and sets its configs.
// update_mask "configs" replaces every config set on the topic with the
// request's; configs["KEY"] (as gcloud sends) sets or, absent from the
// request, unsets that one.
func (s *Server) UpdateTopic(ctx context.Context, req *mkpb.UpdateTopicRequest) (*mkpb.Topic, error) {
	in := req.GetTopic()
	if in == nil {
		return nil, apierror.InvalidArgument("topic is required")
	}
	cluster, topic, err := splitTopic(in.GetName())
	if err != nil {
		return nil, err
	}
	paths := req.GetUpdateMask().GetPaths()
	if raw := queryMask(ctx); raw != nil {
		paths = raw
	}
	if len(paths) == 0 {
		return nil, apierror.InvalidArgument("update_mask is required")
	}
	var setPartitions, replaceConfigs bool
	keys := map[string]bool{}
	for _, p := range paths {
		switch sp := snake(p); {
		case sp == "*":
			setPartitions, replaceConfigs = true, true
		case sp == "partition_count":
			setPartitions = true
		case sp == "configs":
			replaceConfigs = true
		case sp == "replication_factor":
			return nil, apierror.InvalidArgument("replication_factor is immutable")
		default:
			if m := configKeyRE.FindStringSubmatch(p); m != nil {
				keys[m[1]+m[2]] = true
				continue
			}
			return nil, apierror.InvalidArgument("update_mask path %q cannot be updated", p)
		}
	}
	a, err := s.adminOf(cluster)
	if err != nil {
		return nil, err
	}
	cur, err := a.topic(ctx, cluster, topic, in.GetName())
	if err != nil {
		return nil, err
	}
	if setPartitions {
		switch n := in.GetPartitionCount(); {
		case n < cur.GetPartitionCount():
			return nil, apierror.InvalidArgument("topic.partition_count can only be increased, not from %d to %d", cur.GetPartitionCount(), n)
		case n > cur.GetPartitionCount():
			err := a.retryFresh(ctx, topic, func() error {
				rs, err := a.adm.UpdatePartitions(ctx, int(n), topic)
				if err == nil {
					err = rs.Error()
				}
				return err
			})
			if err != nil {
				return nil, kafkaErr(err, in.GetName())
			}
		}
	}
	var alter []kadm.AlterConfig
	if replaceConfigs {
		for k := range cur.GetConfigs() {
			if _, keep := in.GetConfigs()[k]; !keep {
				alter = append(alter, kadm.AlterConfig{Op: kadm.DeleteConfig, Name: k})
			}
		}
		for k, v := range in.GetConfigs() {
			alter = append(alter, kadm.AlterConfig{Op: kadm.SetConfig, Name: k, Value: kadm.StringPtr(v)})
		}
	} else {
		for k := range keys {
			if v, ok := in.GetConfigs()[k]; ok {
				alter = append(alter, kadm.AlterConfig{Op: kadm.SetConfig, Name: k, Value: kadm.StringPtr(v)})
			} else {
				alter = append(alter, kadm.AlterConfig{Op: kadm.DeleteConfig, Name: k})
			}
		}
	}
	if len(alter) > 0 {
		err := a.retryFresh(ctx, topic, func() error {
			rs, err := a.adm.AlterTopicConfigs(ctx, alter, topic)
			if err == nil {
				for _, r := range rs {
					if r.Err != nil {
						return r.Err
					}
				}
			}
			return err
		})
		if err != nil {
			return nil, kafkaErr(err, in.GetName())
		}
	}
	// The configs the update leaves.
	want := map[string]string{}
	if replaceConfigs {
		maps.Copy(want, in.GetConfigs())
	} else {
		maps.Copy(want, cur.GetConfigs())
		for k := range keys {
			if v, ok := in.GetConfigs()[k]; ok {
				want[k] = v
			} else {
				delete(want, k)
			}
		}
	}
	// The brokers apply new partitions and configs shortly after they
	// answer, each broker on its own; read until they show.
	deadline := time.Now().Add(10 * time.Second)
	for {
		t, err := a.topic(ctx, cluster, topic, in.GetName())
		if err != nil {
			return nil, err
		}
		if ((!setPartitions || in.GetPartitionCount() <= t.GetPartitionCount()) && configsShow(t, alter)) || time.Now().After(deadline) {
			return t, nil
		}
		select {
		case <-ctx.Done():
			return t, nil
		case <-time.After(200 * time.Millisecond):
		}
	}
}

// configsShow reports whether topic t shows every change of alter: a set
// config with its new value, a deleted one gone. A broker answers
// AlterConfigs before every broker serves the new values, so a read right
// after can show the old ones (main CI 46863935392's managedkafka 3/4).
func configsShow(t *mkpb.Topic, alter []kadm.AlterConfig) bool {
	for _, c := range alter {
		v, ok := t.GetConfigs()[c.Name]
		switch c.Op {
		case kadm.SetConfig:
			if !ok || c.Value == nil || v != *c.Value {
				return false
			}
		case kadm.DeleteConfig:
			if ok {
				return false
			}
		}
	}
	return true
}

// DeleteTopic deletes a topic and its messages.
func (s *Server) DeleteTopic(ctx context.Context, req *mkpb.DeleteTopicRequest) (*emptypb.Empty, error) {
	cluster, topic, err := splitTopic(req.GetName())
	if err != nil {
		return nil, err
	}
	a, err := s.adminOf(cluster)
	if err != nil {
		return nil, err
	}
	r, err := a.adm.DeleteTopic(ctx, topic)
	if err == nil {
		err = r.Err
	}
	if err != nil {
		return nil, kafkaErr(err, req.GetName())
	}
	a.mu.Lock()
	delete(a.created, topic)
	a.mu.Unlock()
	return &emptypb.Empty{}, nil
}

// groupOf reads a group's committed offsets.
func (a *admin) groupOf(ctx context.Context, cluster, group string) (*mkpb.ConsumerGroup, error) {
	name := cluster + "/consumerGroups/" + group
	offs, err := a.adm.FetchOffsets(ctx, group)
	if err != nil {
		return nil, kafkaErr(err, name)
	}
	g := &mkpb.ConsumerGroup{Name: name}
	for topic, ps := range offs {
		tm := &mkpb.ConsumerTopicMetadata{Partitions: map[int32]*mkpb.ConsumerPartitionMetadata{}}
		for p, o := range ps {
			if o.Err != nil {
				continue
			}
			tm.Partitions[p] = &mkpb.ConsumerPartitionMetadata{Offset: o.At, Metadata: o.Metadata}
		}
		if len(tm.Partitions) == 0 {
			continue
		}
		if g.Topics == nil {
			g.Topics = map[string]*mkpb.ConsumerTopicMetadata{}
		}
		g.Topics[cluster+"/topics/"+topic] = tm
	}
	return g, nil
}

// described is a group as the coordinator describes it; ok is false for
// a group that does not exist (state Dead).
func (a *admin) described(ctx context.Context, group, name string) (kadm.DescribedGroup, bool, error) {
	dgs, err := a.adm.DescribeGroups(ctx, group)
	if err != nil {
		return kadm.DescribedGroup{}, false, kafkaErr(err, name)
	}
	d, ok := dgs[group]
	if !ok || d.State == "Dead" || errors.Is(d.Err, kerr.GroupIDNotFound) {
		return d, false, nil
	}
	if d.Err != nil {
		return d, false, kafkaErr(d.Err, name)
	}
	return d, true, nil
}

// ListConsumerGroups lists a cluster's consumer groups, by name.
func (s *Server) ListConsumerGroups(ctx context.Context, req *mkpb.ListConsumerGroupsRequest) (*mkpb.ListConsumerGroupsResponse, error) {
	if req.GetPageSize() < 0 {
		return nil, apierror.InvalidArgument("page_size must not be negative")
	}
	a, err := s.adminOf(req.GetParent())
	if err != nil {
		return nil, err
	}
	gs, err := a.adm.ListGroups(ctx)
	if err != nil {
		return nil, kafkaErr(err, req.GetParent())
	}
	names := gs.Groups()
	sort.Strings(names)
	size := int(req.GetPageSize())
	if size == 0 {
		size = len(names) + 1
	}
	page, next, err := aipfilter.Page("mk-groups:"+req.GetParent(), names, req.GetPageToken(), size)
	if err != nil {
		return nil, err
	}
	out := &mkpb.ListConsumerGroupsResponse{NextPageToken: next}
	for _, n := range page {
		g, err := a.groupOf(ctx, req.GetParent(), n)
		if err != nil {
			return nil, err
		}
		out.ConsumerGroups = append(out.ConsumerGroups, g)
	}
	return out, nil
}

// GetConsumerGroup describes a consumer group: its committed offsets.
func (s *Server) GetConsumerGroup(ctx context.Context, req *mkpb.GetConsumerGroupRequest) (*mkpb.ConsumerGroup, error) {
	cluster, group, err := splitGroup(req.GetName())
	if err != nil {
		return nil, err
	}
	a, err := s.adminOf(cluster)
	if err != nil {
		return nil, err
	}
	if _, ok, err := a.described(ctx, group, req.GetName()); err != nil {
		return nil, err
	} else if !ok {
		return nil, apierror.NotFound("Resource '%s' was not found", req.GetName())
	}
	return a.groupOf(ctx, cluster, group)
}

// UpdateConsumerGroup commits a consumer group's offsets (update_mask
// "topics"), which Kafka takes only while the group has no members.
// UNVERIFIED: whether Google also removes the offsets of partitions the
// request leaves out; this commits the ones given and keeps the rest.
// Docs re-read 2026-12-02, still unanswered: https://docs.cloud.google.com/managed-service-for-apache-kafka/docs/edit-consumer-group.
func (s *Server) UpdateConsumerGroup(ctx context.Context, req *mkpb.UpdateConsumerGroupRequest) (*mkpb.ConsumerGroup, error) {
	in := req.GetConsumerGroup()
	if in == nil {
		return nil, apierror.InvalidArgument("consumer_group is required")
	}
	cluster, group, err := splitGroup(in.GetName())
	if err != nil {
		return nil, err
	}
	paths := req.GetUpdateMask().GetPaths()
	if len(paths) == 0 {
		return nil, apierror.InvalidArgument("update_mask is required")
	}
	for _, p := range paths {
		if p != "topics" && p != "*" {
			return nil, apierror.InvalidArgument("update_mask path %q cannot be updated", p)
		}
	}
	a, err := s.adminOf(cluster)
	if err != nil {
		return nil, err
	}
	d, ok, err := a.described(ctx, group, in.GetName())
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, apierror.NotFound("Resource '%s' was not found", in.GetName())
	}
	if len(d.Members) > 0 {
		return nil, apierror.FailedPrecondition("Consumer group %s has %d active members: stop its consumers before changing its offsets", in.GetName(), len(d.Members))
	}
	offs := kadm.Offsets{}
	for key, tm := range in.GetTopics() {
		topic := key
		if strings.Contains(key, "/") {
			c, t, err := splitTopic(key)
			if err != nil || c != cluster {
				return nil, apierror.InvalidArgument("consumer_group.topics key %q is not a topic of %s", key, cluster)
			}
			topic = t
		}
		for p, pm := range tm.GetPartitions() {
			if pm.GetOffset() < 0 {
				return nil, apierror.InvalidArgument("consumer_group.topics[%q].partitions[%d].offset must not be negative", key, p)
			}
			offs.Add(kadm.Offset{Topic: topic, Partition: p, At: pm.GetOffset(), LeaderEpoch: -1, Metadata: pm.GetMetadata()})
		}
	}
	if len(offs) > 0 {
		rs, err := a.adm.CommitOffsets(ctx, group, offs)
		if err == nil {
			err = rs.Error()
		}
		if err != nil {
			return nil, kafkaErr(err, in.GetName())
		}
	}
	return a.groupOf(ctx, cluster, group)
}

// DeleteConsumerGroup deletes a consumer group without members.
func (s *Server) DeleteConsumerGroup(ctx context.Context, req *mkpb.DeleteConsumerGroupRequest) (*emptypb.Empty, error) {
	cluster, group, err := splitGroup(req.GetName())
	if err != nil {
		return nil, err
	}
	a, err := s.adminOf(cluster)
	if err != nil {
		return nil, err
	}
	if _, ok, err := a.described(ctx, group, req.GetName()); err != nil {
		return nil, err
	} else if !ok {
		return nil, apierror.NotFound("Resource '%s' was not found", req.GetName())
	}
	r, err := a.adm.DeleteGroup(ctx, group)
	if err == nil {
		err = r.Err
	}
	if err != nil {
		return nil, kafkaErr(err, req.GetName())
	}
	return &emptypb.Empty{}, nil
}

// waitInSync waits until every partition, the internal topics' too, has
// all its replicas in sync: a restarted broker has caught up.
func (a *admin) waitInSync(ctx context.Context) error {
	deadline := time.Now().Add(5 * time.Minute)
	var last error
	for {
		details, err := a.adm.ListTopicsWithInternal(ctx)
		if err == nil {
			err = details.Error()
		}
		if err == nil {
			behind := 0
			for _, t := range details {
				for _, p := range t.Partitions {
					if len(p.ISR) < len(p.Replicas) || p.Leader < 0 {
						behind++
					}
				}
			}
			if behind == 0 {
				return nil
			}
			err = fmt.Errorf("%d partitions are under-replicated", behind)
		}
		last = err
		if time.Now().After(deadline) {
			return last
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Second):
		}
	}
}

// waitBrokers waits, up to five minutes, until the cluster's metadata
// lists n brokers: a broker a resize adds holds no partition yet, so
// waitInSync does not wait for it, and a client that asks for the brokers
// as the operation ends must see every one (main CI 46951818774's
// TestManagedKafkaResize saw 2 of 3). Each broker answers Metadata from
// its own copy of the controller's metadata log, which can lag the others
// (main CI 47412096122 saw 2 of 3 again after one broker had listed 3), so
// every broker must list all n before the operation ends.
//
// They must go on listing all n for longer than the brokers' session
// with the controller (brokerSettle). A roll restarts broker 0, the KRaft
// controller, last: once it is back it counts each broker as unfenced
// from its log, and fences one that has not heartbeated within the
// session timeout. The other brokers reach it through broker 0's
// Service, which has no endpoint until broker 0's client listener is
// ready; under load that comes later than the timeout, and the brokers
// it fences drop out of the metadata until they rejoin (main CI
// 47593152474: three brokers listed, then "45 vCPUs: 1 brokers, want 3",
// and a topic's new config unseen for over ten seconds).
func (a *admin) waitBrokers(ctx context.Context, n int) error {
	deadline := time.Now().Add(5 * time.Minute)
	var since time.Time // since when every broker has listed n
	for {
		m, err := a.adm.BrokerMetadata(ctx)
		if err == nil && len(m.Brokers) >= n {
			err = a.everyBrokerLists(ctx, m.Brokers, n)
		} else if err == nil {
			err = fmt.Errorf("%d of %d brokers in the metadata", len(m.Brokers), n)
		}
		switch {
		case err != nil:
			since = time.Time{}
		case since.IsZero():
			since = time.Now()
		}
		if err == nil && time.Since(since) >= brokerSettle {
			return nil
		}
		if time.Now().After(deadline) {
			if err == nil {
				return nil
			}
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Second):
		}
	}
}

// brokerSettle is how long every broker must list every broker before a
// roll ends: Kafka's broker.session.timeout.ms (9 s by default, which the
// brokers keep), and a margin for the controller's fencing to run.
const brokerSettle = 9*time.Second + 4*time.Second

// everyBrokerLists asks each of brokers, directly, for the brokers it
// knows, and reports the first that lists fewer than n.
func (a *admin) everyBrokerLists(ctx context.Context, brokers kadm.BrokerDetails, n int) error {
	for _, b := range brokers {
		req := kmsg.NewPtrMetadataRequest()
		req.Topics = []kmsg.MetadataRequestTopic{}
		resp, err := a.cl.Broker(int(b.NodeID)).Request(ctx, req)
		if err != nil {
			return fmt.Errorf("broker %d: %w", b.NodeID, err)
		}
		if got := len(resp.(*kmsg.MetadataResponse).Brokers); got < n {
			return fmt.Errorf("broker %d lists %d of %d brokers", b.NodeID, got, n)
		}
	}
	return nil
}

// rebalance spreads every topic's partitions over brokers 0..n-1, each
// partition's replicas on consecutive brokers from a rotating start, as
// Google rebalances a cluster scaled up with AUTO_REBALANCE_ON_SCALE_UP.
func (a *admin) rebalance(ctx context.Context, n int) error {
	details, err := a.adm.ListTopics(ctx)
	if err != nil {
		return err
	}
	req := kadm.AlterPartitionAssignmentsReq{}
	next := 0
	for _, topic := range details.Names() {
		d := details[topic]
		for p := int32(0); p < int32(len(d.Partitions)); p++ {
			rf := len(d.Partitions[p].Replicas)
			if rf == 0 || rf > n {
				continue
			}
			replicas := make([]int32, rf)
			for i := range replicas {
				replicas[i] = int32((next + i) % n)
			}
			next++
			req.Assign(topic, p, replicas)
		}
	}
	if len(req) == 0 {
		return nil
	}
	rs, err := a.adm.AlterPartitionAssignments(ctx, req)
	if err != nil {
		return err
	}
	return rs.Error()
}

// waitTopic waits, at most thirty seconds, until every broker's metadata lists
// topic with a leader for every partition.
func (a *admin) waitTopic(ctx context.Context, topic string) {
	// Every broker, not one: a call that follows may reach any of them, and
	// on a loaded machine one can learn of the topic seconds after another
	// (#2358 round 3).
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		if a.everyBrokerHas(ctx, topic) {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(200 * time.Millisecond):
		}
	}
}

// everyBrokerHas reports whether every broker's metadata has topic with a
// leader for each partition.
func (a *admin) everyBrokerHas(ctx context.Context, topic string) bool {
	brokers := a.cl.DiscoveredBrokers()
	if len(brokers) == 0 {
		return false
	}
	for _, b := range brokers {
		req := kmsg.NewPtrMetadataRequest()
		rt := kmsg.NewMetadataRequestTopic()
		rt.Topic = kmsg.StringPtr(topic)
		req.Topics = append(req.Topics, rt)
		rctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		resp, err := b.Request(rctx, req)
		cancel()
		if err != nil {
			return false
		}
		md, ok := resp.(*kmsg.MetadataResponse)
		if !ok || len(md.Topics) != 1 || md.Topics[0].ErrorCode != 0 || len(md.Topics[0].Partitions) == 0 {
			return false
		}
		for _, p := range md.Topics[0].Partitions {
			if p.Leader < 0 || p.ErrorCode != 0 {
				return false
			}
		}
	}
	return true
}
