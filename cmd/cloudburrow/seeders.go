package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	apiv1 "cloud.google.com/go/pubsub/v2/apiv1"
	pubsubpb "cloud.google.com/go/pubsub/v2/apiv1/pubsubpb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/durationpb"

	"github.com/cloudburrow/cloudburrow/internal/apierror"
	"github.com/cloudburrow/cloudburrow/internal/netfwd"
	"github.com/cloudburrow/cloudburrow/internal/pubsubfront"
)

// Seeders for Cloud Storage, Pub/Sub and Secret Manager (#275).
//
// Each creates resources through the service's own API — the JSON API a
// storage client uses, the Pub/Sub admin API, the Secret Manager store the gRPC
// server calls — so a seeded resource is one an application could have made,
// and a seed cannot reach a state the API itself would refuse.
//
// Every seeder validates its whole document before the admin API seeds
// anything. Unknown fields are refused: a misspelt field that was silently
// ignored would seed something other than what was asked for. So is any field
// the backend is not known to honour, by name, for the same reason.
//
// Re-seeding a resource that exists is ALREADY_EXISTS, so a seed cannot quietly
// merge into state left from an earlier run. `ifNotExists: true` skips existing
// resources instead, which makes a seed safe to repeat.

// strictDecode decodes a component's document, refusing unknown fields and
// trailing data.
func strictDecode(spec json.RawMessage, into any) error {
	dec := json.NewDecoder(bytes.NewReader(spec))
	dec.DisallowUnknownFields()
	if err := dec.Decode(into); err != nil {
		return err
	}
	if dec.More() {
		return errors.New("unexpected data after the document")
	}
	return nil
}

// refuse reports fields that were set but that the backend is not known to
// honour. Accepting them would claim behaviour nothing here provides.
func refuse(where string, fields map[string]bool) error {
	var set []string
	for name, isSet := range fields {
		if isSet {
			set = append(set, name)
		}
	}
	if len(set) == 0 {
		return nil
	}
	sort.Strings(set)
	return fmt.Errorf("%s: %s not supported: the emulator is not known to honour it, "+
		"so seeding it would create a resource that silently ignores it", where, strings.Join(set, ", "))
}

// ---------------------------------------------------------------- storage

type storageSeed struct {
	IfNotExists bool         `json:"ifNotExists"`
	Buckets     []bucketSeed `json:"buckets"`
}

type bucketSeed struct {
	Name    string       `json:"name"`
	Objects []objectSeed `json:"objects,omitempty"`

	// Kept by the storage server (#503).
	Location     string            `json:"location,omitempty"`
	StorageClass string            `json:"storageClass,omitempty"`
	Labels       map[string]string `json:"labels,omitempty"`
}

type objectSeed struct {
	Name string `json:"name"`
	// Exactly one of Content and ContentBase64 may be set; neither is an
	// empty object.
	Content       *string           `json:"content,omitempty"`
	ContentBase64 *string           `json:"contentBase64,omitempty"`
	ContentType   string            `json:"contentType,omitempty"`
	Metadata      map[string]string `json:"metadata,omitempty"`
}

func (o objectSeed) bytes() ([]byte, error) {
	switch {
	case o.Content != nil && o.ContentBase64 != nil:
		return nil, errors.New("content and contentBase64 are exclusive")
	case o.ContentBase64 != nil:
		b, err := base64.StdEncoding.DecodeString(*o.ContentBase64)
		if err != nil {
			return nil, fmt.Errorf("contentBase64: %w", err)
		}
		return b, nil
	case o.Content != nil:
		return []byte(*o.Content), nil
	default:
		return nil, nil
	}
}

// bucketName is Cloud Storage's naming rule, less the dotted-name and
// IP-address refinements a local bucket does not need.
var bucketName = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{1,61}[a-z0-9]$`)

type storageSeeder struct {
	// addr is the storage endpoint clients use, so a seeded upload is seen
	// by the server, notifications included, exactly as a client's is.
	addr    func() string
	project string
}

func (s *storageSeeder) Name() string { return "storage" }

func (s *storageSeeder) parse(spec json.RawMessage) (storageSeed, error) {
	var doc storageSeed
	if err := strictDecode(spec, &doc); err != nil {
		return doc, err
	}
	seen := map[string]bool{}
	for i, b := range doc.Buckets {
		where := fmt.Sprintf("buckets[%d]", i)
		if !bucketName.MatchString(b.Name) {
			return doc, fmt.Errorf("%s.name %q is not a valid bucket name", where, b.Name)
		}
		if seen[b.Name] {
			return doc, fmt.Errorf("%s.name %q appears twice", where, b.Name)
		}
		seen[b.Name] = true
		objects := map[string]bool{}
		for j, o := range b.Objects {
			where := fmt.Sprintf("%s.objects[%d]", where, j)
			if o.Name == "" {
				return doc, fmt.Errorf("%s.name is required", where)
			}
			if objects[o.Name] {
				return doc, fmt.Errorf("%s.name %q appears twice", where, o.Name)
			}
			objects[o.Name] = true
			if _, err := o.bytes(); err != nil {
				return doc, fmt.Errorf("%s: %w", where, err)
			}
		}
	}
	return doc, nil
}

func (s *storageSeeder) Validate(spec json.RawMessage) error {
	_, err := s.parse(spec)
	return err
}

func (s *storageSeeder) Seed(ctx context.Context, spec json.RawMessage) error {
	doc, err := s.parse(spec)
	if err != nil {
		return apierror.InvalidArgument("%v", err)
	}
	addr := s.addr()
	if addr == "" {
		return errors.New("Cloud Storage is not running")
	}
	base := "http://" + addr
	c := ownerHTTPWith(&http.Client{Timeout: 60 * time.Second})

	for _, b := range doc.Buckets {
		fields := map[string]any{"name": b.Name}
		if len(b.Labels) > 0 {
			fields["labels"] = b.Labels
		}
		if b.Location != "" {
			fields["location"] = b.Location
		}
		if b.StorageClass != "" {
			fields["storageClass"] = b.StorageClass
		}
		body, _ := json.Marshal(fields)
		code, msg, err := gcsCall(ctx, c, http.MethodPost,
			base+"/storage/v1/b?project="+url.QueryEscape(s.project), "application/json", body)
		if err != nil {
			return fmt.Errorf("create bucket %s: %w", b.Name, err)
		}
		switch {
		case code == http.StatusConflict && doc.IfNotExists:
		case code == http.StatusConflict:
			return apierror.AlreadyExists("bucket %s already exists; set ifNotExists to skip it", b.Name)
		case code/100 != 2:
			return fmt.Errorf("create bucket %s: %d %s", b.Name, code, msg)
		}

		for _, o := range b.Objects {
			if err := s.upload(ctx, c, base, b.Name, o, doc.IfNotExists); err != nil {
				return err
			}
		}
	}
	return nil
}

// upload writes one object with its metadata in a single multipart request,
// conditional on the object not existing (ifGenerationMatch=0). The condition
// is what makes a repeated seed fail, or skip, rather than overwrite.
func (s *storageSeeder) upload(ctx context.Context, c *http.Client, base, bucket string, o objectSeed, ifNotExists bool) error {
	content, _ := o.bytes()
	contentType := o.ContentType
	if contentType == "" {
		contentType = "application/octet-stream"
	}
	meta, _ := json.Marshal(map[string]any{
		"name": o.Name, "contentType": contentType, "metadata": o.Metadata,
	})

	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	part, _ := mw.CreatePart(textproto.MIMEHeader{"Content-Type": {"application/json; charset=UTF-8"}})
	_, _ = part.Write(meta)
	part, _ = mw.CreatePart(textproto.MIMEHeader{"Content-Type": {contentType}})
	_, _ = part.Write(content)
	_ = mw.Close()

	u := base + "/upload/storage/v1/b/" + url.PathEscape(bucket) + "/o?uploadType=multipart&ifGenerationMatch=0"
	code, msg, err := gcsCall(ctx, c, http.MethodPost, u, "multipart/related; boundary="+mw.Boundary(), buf.Bytes())
	if err != nil {
		return fmt.Errorf("upload gs://%s/%s: %w", bucket, o.Name, err)
	}
	switch {
	case code == http.StatusPreconditionFailed && ifNotExists:
		return nil
	case code == http.StatusPreconditionFailed:
		return apierror.AlreadyExists("object gs://%s/%s already exists; set ifNotExists to skip it", bucket, o.Name)
	case code/100 != 2:
		return fmt.Errorf("upload gs://%s/%s: %d %s", bucket, o.Name, code, msg)
	}
	return nil
}

func gcsCall(ctx context.Context, c *http.Client, method, u, contentType string, body []byte) (int, string, error) {
	req, err := http.NewRequestWithContext(ctx, method, u, bytes.NewReader(body))
	if err != nil {
		return 0, "", err
	}
	req.Header.Set("Content-Type", contentType)
	resp, err := c.Do(req)
	if err != nil {
		return 0, "", err
	}
	defer func() { _ = resp.Body.Close() }()
	msg, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<10))
	return resp.StatusCode, strings.TrimSpace(string(msg)), nil
}

// ----------------------------------------------------------------- pubsub

type pubsubSeed struct {
	IfNotExists   bool               `json:"ifNotExists"`
	Schemas       []schemaSeed       `json:"schemas"`
	Topics        []topicSeed        `json:"topics"`
	Subscriptions []subscriptionSeed `json:"subscriptions"`
}

// schemaSeed is a schema of one revision (#890). The emulator validates a
// topic's messages against it (TestPubSubSchemaService,
// TestConsolePubSubCreateOptions); it refuses Protocol Buffer schemas as
// UNIMPLEMENTED, so AVRO is the only type taken.
type schemaSeed struct {
	Name       string `json:"name"`
	Type       string `json:"type"`
	Definition string `json:"definition"`
}

type topicSeed struct {
	Name                     string            `json:"name"`
	Labels                   map[string]string `json:"labels,omitempty"`
	MessageRetentionDuration string            `json:"messageRetentionDuration,omitempty"`
	// SchemaSettings binds the topic to a schema, which the seed or an
	// earlier one created (#890).
	SchemaSettings *struct {
		Schema   string `json:"schema"`
		Encoding string `json:"encoding"`
	} `json:"schemaSettings,omitempty"`

	// Refused by name; see refuse.
	KmsKeyName string `json:"kmsKeyName,omitempty"`
}

type subscriptionSeed struct {
	Name                  string            `json:"name"`
	Topic                 string            `json:"topic"`
	AckDeadlineSeconds    int32             `json:"ackDeadlineSeconds,omitempty"`
	Filter                string            `json:"filter,omitempty"`
	Labels                map[string]string `json:"labels,omitempty"`
	EnableMessageOrdering bool              `json:"enableMessageOrdering,omitempty"`
	// EnableExactlyOnceDelivery the emulator implements (#873,
	// TestPubSubExactlyOnceDelivery); pull subscriptions only (#880).
	EnableExactlyOnceDelivery bool `json:"enableExactlyOnceDelivery,omitempty"`
	PushConfig                *struct {
		PushEndpoint string            `json:"pushEndpoint"`
		Attributes   map[string]string `json:"attributes,omitempty"`
	} `json:"pushConfig,omitempty"`
	DeadLetterPolicy *struct {
		DeadLetterTopic     string `json:"deadLetterTopic"`
		MaxDeliveryAttempts int32  `json:"maxDeliveryAttempts,omitempty"`
	} `json:"deadLetterPolicy,omitempty"`
	RetryPolicy *struct {
		MinimumBackoff string `json:"minimumBackoff,omitempty"`
		MaximumBackoff string `json:"maximumBackoff,omitempty"`
	} `json:"retryPolicy,omitempty"`
	// MessageRetentionDuration and RetainAckedMessages the emulator keeps
	// (TestConsolePubSubCreateOptions); ExpirationPolicy CloudBurrow's
	// front checks and enforces (#873). All three since #899.
	MessageRetentionDuration string `json:"messageRetentionDuration,omitempty"`
	RetainAckedMessages      bool   `json:"retainAckedMessages,omitempty"`
	// ExpirationPolicy is {"ttl": "86400s"}, or {} for a subscription that
	// never expires; absent, Google's 31-day default.
	ExpirationPolicy *struct {
		TTL string `json:"ttl,omitempty"`
	} `json:"expirationPolicy,omitempty"`

	// Refused by name; see refuse.
	BigqueryConfig     json.RawMessage `json:"bigqueryConfig,omitempty"`
	CloudStorageConfig json.RawMessage `json:"cloudStorageConfig,omitempty"`
}

var (
	topicName        = regexp.MustCompile(`^projects/([a-z][a-z0-9-]{4,28}[a-z0-9])/topics/([A-Za-z][A-Za-z0-9._~+%-]{2,254})$`)
	subscriptionName = regexp.MustCompile(`^projects/([a-z][a-z0-9-]{4,28}[a-z0-9])/subscriptions/([A-Za-z][A-Za-z0-9._~+%-]{2,254})$`)
	schemaName       = regexp.MustCompile(`^projects/([a-z][a-z0-9-]{4,28}[a-z0-9])/schemas/([A-Za-z][A-Za-z0-9._~+%-]{2,254})$`)
)

// pubsubPlan is a parsed Pub/Sub seed: what is created, in order.
type pubsubPlan struct {
	doc     pubsubSeed
	schemas []*pubsubpb.Schema
	topics  []*pubsubpb.Topic
	subs    []*pubsubpb.Subscription
}

// protoDuration parses the JSON form of a protobuf Duration, such as "600s"
// or "3.5s".
func protoDuration(s string) (*durationpb.Duration, error) {
	if s == "" {
		return nil, nil
	}
	secs, err := strconv.ParseFloat(strings.TrimSuffix(s, "s"), 64)
	if err != nil || !strings.HasSuffix(s, "s") || secs < 0 {
		return nil, fmt.Errorf("%q is not a duration such as \"600s\"", s)
	}
	return durationpb.New(time.Duration(secs * float64(time.Second))), nil
}

type pubsubSeeder struct{ tunnel *netfwd.Forwarder }

func (p *pubsubSeeder) Name() string { return "pubsub" }

func (p *pubsubSeeder) parse(spec json.RawMessage) (plan pubsubPlan, err error) {
	doc := &plan.doc
	if err := strictDecode(spec, doc); err != nil {
		return plan, err
	}
	seen := map[string]bool{}
	for i, s := range doc.Schemas {
		where := fmt.Sprintf("schemas[%d]", i)
		if !schemaName.MatchString(s.Name) {
			return plan, fmt.Errorf("%s.name %q is not projects/{project}/schemas/{schema}", where, s.Name)
		}
		if seen[s.Name] {
			return plan, fmt.Errorf("%s.name %q appears twice", where, s.Name)
		}
		seen[s.Name] = true
		// The emulator refuses Protocol Buffer schemas; CloudBurrow's
		// Pub/Sub front, which the seed goes through, serves them (#1406,
		// #1446).
		typ, ok := map[string]pubsubpb.Schema_Type{"AVRO": pubsubpb.Schema_AVRO, "PROTOCOL_BUFFER": pubsubpb.Schema_PROTOCOL_BUFFER}[s.Type]
		if !ok {
			return plan, fmt.Errorf("%s.type %q is not AVRO or PROTOCOL_BUFFER", where, s.Type)
		}
		if strings.TrimSpace(s.Definition) == "" {
			return plan, fmt.Errorf("%s.definition is required", where)
		}
		plan.schemas = append(plan.schemas, &pubsubpb.Schema{Name: s.Name, Type: typ, Definition: s.Definition})
	}

	seen = map[string]bool{}
	for i, t := range doc.Topics {
		where := fmt.Sprintf("topics[%d]", i)
		if !topicName.MatchString(t.Name) {
			return plan, fmt.Errorf("%s.name %q is not projects/{project}/topics/{topic}", where, t.Name)
		}
		if seen[t.Name] {
			return plan, fmt.Errorf("%s.name %q appears twice", where, t.Name)
		}
		seen[t.Name] = true
		if err := refuse(where, map[string]bool{"kmsKeyName": t.KmsKeyName != ""}); err != nil {
			return plan, err
		}
		retention, err := protoDuration(t.MessageRetentionDuration)
		if err != nil {
			return plan, fmt.Errorf("%s.messageRetentionDuration: %w", where, err)
		}
		topic := &pubsubpb.Topic{Name: t.Name, Labels: t.Labels, MessageRetentionDuration: retention}
		if ss := t.SchemaSettings; ss != nil {
			if !schemaName.MatchString(ss.Schema) {
				return plan, fmt.Errorf("%s.schemaSettings.schema %q is not projects/{project}/schemas/{schema}", where, ss.Schema)
			}
			enc, ok := map[string]pubsubpb.Encoding{"JSON": pubsubpb.Encoding_JSON, "BINARY": pubsubpb.Encoding_BINARY}[ss.Encoding]
			if !ok {
				return plan, fmt.Errorf("%s.schemaSettings.encoding %q is not JSON or BINARY", where, ss.Encoding)
			}
			topic.SchemaSettings = &pubsubpb.SchemaSettings{Schema: ss.Schema, Encoding: enc}
		}
		plan.topics = append(plan.topics, topic)
	}

	seen = map[string]bool{}
	for i, s := range doc.Subscriptions {
		where := fmt.Sprintf("subscriptions[%d]", i)
		if !subscriptionName.MatchString(s.Name) {
			return plan, fmt.Errorf("%s.name %q is not projects/{project}/subscriptions/{subscription}", where, s.Name)
		}
		if seen[s.Name] {
			return plan, fmt.Errorf("%s.name %q appears twice", where, s.Name)
		}
		seen[s.Name] = true
		if !topicName.MatchString(s.Topic) {
			return plan, fmt.Errorf("%s.topic %q is not projects/{project}/topics/{topic}", where, s.Topic)
		}
		if err := refuse(where, map[string]bool{
			"bigqueryConfig":     len(s.BigqueryConfig) > 0,
			"cloudStorageConfig": len(s.CloudStorageConfig) > 0,
		}); err != nil {
			return plan, err
		}
		if s.AckDeadlineSeconds != 0 && (s.AckDeadlineSeconds < 10 || s.AckDeadlineSeconds > 600) {
			return plan, fmt.Errorf("%s.ackDeadlineSeconds must be between 10 and 600", where)
		}
		sub := &pubsubpb.Subscription{
			Name: s.Name, Topic: s.Topic, AckDeadlineSeconds: s.AckDeadlineSeconds,
			Filter: s.Filter, Labels: s.Labels, EnableMessageOrdering: s.EnableMessageOrdering,
			EnableExactlyOnceDelivery: s.EnableExactlyOnceDelivery,
		}
		if s.PushConfig != nil {
			if u, err := url.Parse(s.PushConfig.PushEndpoint); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
				return plan, fmt.Errorf("%s.pushConfig.pushEndpoint %q is not an http(s) URL", where, s.PushConfig.PushEndpoint)
			}
			sub.PushConfig = &pubsubpb.PushConfig{PushEndpoint: s.PushConfig.PushEndpoint, Attributes: s.PushConfig.Attributes}
			if s.EnableExactlyOnceDelivery {
				// As the front refuses it (internal/pubsubfront), before
				// anything is created.
				return plan, fmt.Errorf("%s: enableExactlyOnceDelivery is for pull subscriptions only; "+
					"push and export subscriptions don't support exactly-once delivery", where)
			}
		}
		if d := s.DeadLetterPolicy; d != nil {
			if !topicName.MatchString(d.DeadLetterTopic) {
				return plan, fmt.Errorf("%s.deadLetterPolicy.deadLetterTopic %q is not projects/{project}/topics/{topic}", where, d.DeadLetterTopic)
			}
			if d.MaxDeliveryAttempts != 0 && (d.MaxDeliveryAttempts < 5 || d.MaxDeliveryAttempts > 100) {
				return plan, fmt.Errorf("%s.deadLetterPolicy.maxDeliveryAttempts must be between 5 and 100", where)
			}
			sub.DeadLetterPolicy = &pubsubpb.DeadLetterPolicy{DeadLetterTopic: d.DeadLetterTopic, MaxDeliveryAttempts: d.MaxDeliveryAttempts}
		}
		if r := s.RetryPolicy; r != nil {
			minB, err := protoDuration(r.MinimumBackoff)
			if err != nil {
				return plan, fmt.Errorf("%s.retryPolicy.minimumBackoff: %w", where, err)
			}
			maxB, err := protoDuration(r.MaximumBackoff)
			if err != nil {
				return plan, fmt.Errorf("%s.retryPolicy.maximumBackoff: %w", where, err)
			}
			sub.RetryPolicy = &pubsubpb.RetryPolicy{MinimumBackoff: minB, MaximumBackoff: maxB}
		}
		retention, err := protoDuration(s.MessageRetentionDuration)
		if err != nil {
			return plan, fmt.Errorf("%s.messageRetentionDuration: %w", where, err)
		}
		// "Cannot be more than 31 days or less than 10 minutes."
		// (Subscription.message_retention_duration, google/pubsub/v1/pubsub.proto)
		if d := retention.AsDuration(); retention != nil && (d < 10*time.Minute || d > 31*24*time.Hour) {
			return plan, fmt.Errorf("%s.messageRetentionDuration must be between 600s (10 minutes) and 2678400s (31 days), got %s",
				where, s.MessageRetentionDuration)
		}
		sub.MessageRetentionDuration = retention
		sub.RetainAckedMessages = s.RetainAckedMessages
		if e := s.ExpirationPolicy; e != nil {
			ttl, err := protoDuration(e.TTL)
			if err != nil {
				return plan, fmt.Errorf("%s.expirationPolicy.ttl: %w", where, err)
			}
			sub.ExpirationPolicy = &pubsubpb.ExpirationPolicy{Ttl: ttl}
			// As the front refuses it, before anything is created.
			if err := pubsubfront.CheckExpirationPolicy(sub.ExpirationPolicy, retention); err != nil {
				return plan, fmt.Errorf("%s.expirationPolicy: %s", where, status.Convert(err).Message())
			}
		}
		plan.subs = append(plan.subs, sub)
	}
	return plan, nil
}

func (p *pubsubSeeder) Validate(spec json.RawMessage) error {
	_, err := p.parse(spec)
	return err
}

func (p *pubsubSeeder) Seed(ctx context.Context, spec json.RawMessage) error {
	plan, err := p.parse(spec)
	if err != nil {
		return apierror.InvalidArgument("%v", err)
	}
	doc := plan.doc
	// The project a client is built for only supplies defaults; every name
	// here is fully qualified, so one client serves them all.
	c, err := pubsubAdmin(ctx, p.tunnel, "cloudburrow-seed")
	if err != nil {
		return err
	}
	defer func() { _ = c.Close() }()
	var sc *apiv1.SchemaClient
	if len(plan.schemas) > 0 {
		if sc, err = pubsubSchemas(ctx, p.tunnel); err != nil {
			return err
		}
		defer func() { _ = sc.Close() }()
		// Every definition is checked, as the API checks it, before
		// anything is created: a malformed one seeds nothing.
		for i, s := range plan.schemas {
			parent, _, _ := strings.Cut(s.Name, "/schemas/")
			_, err := sc.ValidateSchema(ctx, &pubsubpb.ValidateSchemaRequest{Parent: parent,
				Schema: &pubsubpb.Schema{Type: s.Type, Definition: s.Definition}})
			if status.Code(err) == codes.InvalidArgument {
				return apierror.InvalidArgument("schemas[%d].definition: %s", i, status.Convert(err).Message())
			}
			if err != nil {
				return fmt.Errorf("validate schema %s: %w", s.Name, err)
			}
		}
	}

	exists := func(what, name string, err error) error {
		if status.Code(err) == codes.AlreadyExists {
			if doc.IfNotExists {
				return nil
			}
			return apierror.AlreadyExists("%s %s already exists; set ifNotExists to skip it", what, name)
		}
		if err != nil {
			return fmt.Errorf("create %s %s: %w", what, name, err)
		}
		return nil
	}
	// Schemas first, which topics name; then topics, which a subscription,
	// and a dead-letter policy, name.
	for _, s := range plan.schemas {
		parent, id, _ := strings.Cut(s.Name, "/schemas/")
		_, err := sc.CreateSchema(ctx, &pubsubpb.CreateSchemaRequest{Parent: parent, SchemaId: id,
			Schema: &pubsubpb.Schema{Type: s.Type, Definition: s.Definition}})
		if err := exists("schema", s.Name, err); err != nil {
			return err
		}
	}
	for _, t := range plan.topics {
		_, err := c.TopicAdminClient.CreateTopic(ctx, t)
		if err := exists("topic", t.Name, err); err != nil {
			return err
		}
	}
	for _, s := range plan.subs {
		_, err := c.SubscriptionAdminClient.CreateSubscription(ctx, s)
		if err := exists("subscription", s.Name, err); err != nil {
			return err
		}
	}
	return nil
}

// ---------------------------------------------------------- secretmanager

type secretsSeed struct {
	IfNotExists bool         `json:"ifNotExists"`
	Secrets     []secretSeed `json:"secrets"`
}

type secretSeed struct {
	Name        string            `json:"name"`
	Labels      map[string]string `json:"labels,omitempty"`
	Annotations map[string]string `json:"annotations,omitempty"`
	// Versions are added in order, so the last is "latest".
	Versions []versionSeed `json:"versions,omitempty"`
}

type versionSeed struct {
	Data       *string `json:"data,omitempty"`
	DataBase64 *string `json:"dataBase64,omitempty"`
}

func (v versionSeed) bytes() ([]byte, error) {
	switch {
	case v.Data != nil && v.DataBase64 != nil:
		return nil, errors.New("data and dataBase64 are exclusive")
	case v.DataBase64 != nil:
		b, err := base64.StdEncoding.DecodeString(*v.DataBase64)
		if err != nil {
			return nil, fmt.Errorf("dataBase64: %w", err)
		}
		return b, nil
	case v.Data != nil:
		return []byte(*v.Data), nil
	default:
		return nil, errors.New("one of data or dataBase64 is required")
	}
}

var secretName = regexp.MustCompile(`^projects/([^/]+)/secrets/([A-Za-z0-9_-]{1,255})$`)

type secretsSeeder struct{ svc *secretsService }

func (s *secretsSeeder) Name() string { return "secretmanager" }

func (s *secretsSeeder) parse(spec json.RawMessage) (secretsSeed, error) {
	var doc secretsSeed
	if err := strictDecode(spec, &doc); err != nil {
		return doc, err
	}
	seen := map[string]bool{}
	for i, sec := range doc.Secrets {
		where := fmt.Sprintf("secrets[%d]", i)
		if !secretName.MatchString(sec.Name) {
			return doc, fmt.Errorf("%s.name %q is not projects/{project}/secrets/{secret}", where, sec.Name)
		}
		if seen[sec.Name] {
			return doc, fmt.Errorf("%s.name %q appears twice", where, sec.Name)
		}
		seen[sec.Name] = true
		for j, v := range sec.Versions {
			if _, err := v.bytes(); err != nil {
				return doc, fmt.Errorf("%s.versions[%d]: %w", where, j, err)
			}
		}
	}
	return doc, nil
}

func (s *secretsSeeder) Validate(spec json.RawMessage) error {
	_, err := s.parse(spec)
	return err
}

// Seed creates each secret and adds its versions.
//
// With ifNotExists, a secret that exists is skipped whole, versions included.
// Versions have no names to match against, so adding them to an existing
// secret would duplicate them on every repeat, which is what ifNotExists
// promises not to do.
func (s *secretsSeeder) Seed(_ context.Context, spec json.RawMessage) error {
	doc, err := s.parse(spec)
	if err != nil {
		return apierror.InvalidArgument("%v", err)
	}
	st := s.svc.Store()
	if st == nil {
		return errors.New("Secret Manager is not running")
	}
	for _, sec := range doc.Secrets {
		m := secretName.FindStringSubmatch(sec.Name)
		project, id := m[1], m[2]
		_, err := st.CreateSecret(project, id, sec.Labels, sec.Annotations, "")
		if status.Code(err) == codes.AlreadyExists {
			if doc.IfNotExists {
				continue
			}
			return apierror.AlreadyExists("secret %s already exists; set ifNotExists to skip it", sec.Name)
		}
		if err != nil {
			return fmt.Errorf("create secret %s: %w", sec.Name, err)
		}
		for _, v := range sec.Versions {
			data, _ := v.bytes()
			if _, err := st.AddVersion(project, id, data); err != nil {
				return fmt.Errorf("add a version to %s: %w", sec.Name, err)
			}
		}
	}
	return nil
}
