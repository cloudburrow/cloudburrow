// Package workstations serves Cloud Workstations (workstations.googleapis.com
// v1, #3374): workstation clusters, workstation configurations and
// workstations, their operations, IAM policies and access tokens, and the
// gateway that serves each running workstation's ports at its host.
//
// A running workstation is a container of its configuration's image, run by
// a Backend (cmd/cloudburrow's pods in the instance's kind cluster), given
// its machine type's vCPUs and memory as requests and limits and pinned to
// that many cores; a start the host cannot satisfy fails as Compute Engine
// reports a stockout (ZONE_RESOURCE_POOL_EXHAUSTED) and never starts it
// smaller. Its persistent directory is a volume kept across stop and start
// and deleted with it unless its reclaim policy is RETAIN. Its idle and
// running timeouts stop it.
//
// Docs read 2026-12-23: the v1 REST reference
// (https://docs.cloud.google.com/workstations/docs/reference/rest/v1/projects.locations.workstationClusters,
// .../workstationConfigs, .../workstations, .../generateAccessToken), the
// available machine types, the authentication page and "Connect to HTTP
// servers running on a workstation".
package workstations

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	longrunningpb "cloud.google.com/go/longrunning/autogen/longrunningpb"
	pb "cloud.google.com/go/workstations/apiv1/workstationspb"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	spb "google.golang.org/genproto/googleapis/rpc/status"
	"google.golang.org/grpc/codes"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/anypb"
	"google.golang.org/protobuf/types/known/emptypb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/cloudburrow/cloudburrow/internal/aipfilter"
	"github.com/cloudburrow/cloudburrow/internal/apierror"
	"github.com/cloudburrow/cloudburrow/internal/iampolicy"
	"github.com/cloudburrow/cloudburrow/internal/locations"
)

// Package is the API's proto package.
const Package = "google.cloud.workstations.v1"

// HostDomain is the domain the workstations' hosts are under, as Google's
// are under cloudworkstations.dev: WORKSTATION.CLUSTER.cloudworkstations.localhost,
// which a browser, and the compat harness's tools container, resolve to this
// machine.
const HostDomain = "cloudworkstations.localhost"

// Spec is what a Backend runs for a workstation.
type Spec struct {
	// Key names the workstation's runtime objects; DiskKey its persistent
	// directory's volume ("" for none).
	Key, DiskKey string
	// Name is the workstation's resource name.
	Name string
	// Image, Command, Args, Env, WorkingDir and RunAsUser are the
	// configuration's container's, Env with the workstation's own merged
	// over it. RunAsUser 0 is the image's user.
	Image      string
	Command    []string
	Args       []string
	Env        map[string]string
	WorkingDir string
	RunAsUser  int32
	// Machine is the configuration's machine type; GPUs adds its
	// accelerators' count.
	Machine MachineType
	GPUs    int
	// MountPath and DiskGb are the persistent directory's; Ephemeral the
	// ephemeral directories' mount paths.
	MountPath string
	DiskGb    int32
	Ephemeral []string
	// Labels are the workstation's, configuration's and cluster's.
	Labels map[string]string
	// Readiness are the configuration's readiness checks: the workstation
	// is RUNNING once each answers 200.
	Readiness []Probe
}

// Probe is a readiness check: an HTTP GET of Path on Port.
type Probe struct {
	Path string
	Port int32
}

// ShortageError is a start the host cannot satisfy: too few free cores,
// memory or GPUs for the machine type. It is reported as Compute Engine
// reports a stockout.
type ShortageError struct {
	// Resource is what ran short ("cpu", "memory", "nvidia.com/gpu"), and
	// Detail the scheduler's words.
	Resource, Detail string
}

func (e *ShortageError) Error() string {
	if e.Detail != "" {
		return "not enough " + e.Resource + ": " + e.Detail
	}
	return "not enough " + e.Resource
}

// Backend runs workstations.
type Backend interface {
	// Start runs the workstation and returns once its container is ready,
	// or a *ShortageError when the host cannot give it its machine type.
	Start(ctx context.Context, spec Spec) error
	// Stop ends it; its persistent directory stays.
	Stop(ctx context.Context, key string) error
	// Running reports whether it runs (after CloudBurrow restarted).
	Running(ctx context.Context, key string) (bool, error)
	// DeleteDisk deletes a persistent directory's volume.
	DeleteDisk(ctx context.Context, diskKey string) error
	// Dial connects to the running workstation's port.
	Dial(ctx context.Context, key string, port int) (net.Conn, error)
}

// Options are the server's connections to the rest of the instance.
type Options struct {
	// Now is the clock; nil is time.Now.
	Now func() time.Time
	// Backend runs workstations; nil refuses start with FAILED_PRECONDITION.
	Backend Backend
	// Gateway is the host:port suffix workstations' hosts are served at,
	// "cloudworkstations.localhost:PORT"; nil or "" means the gateway is
	// not serving.
	Gateway func() string
	// AuthorizeURL is where a browser without an access token is sent
	// when its cluster names no workstation_authorization_url.
	AuthorizeURL func() string
	// Network checks a cluster's network and subnetwork exist; nil accepts
	// any.
	Network func(ctx context.Context, project, network, subnetwork string) error
}

// Server serves google.cloud.workstations.v1.Workstations.
type Server struct {
	pb.UnimplementedWorkstationsServer

	opts  Options
	state string

	mu           sync.Mutex
	clusters     map[string]*pb.WorkstationCluster
	configs      map[string]*pb.WorkstationConfig
	workstations map[string]*pb.Workstation
	ops          map[string]*longrunningpb.Operation
	policies     map[string]*iampolicy.Stored
	// disks are the workstations' persistent directories' volumes, by
	// workstation name; retained are those kept after their workstation was
	// deleted (RETAIN).
	disks    map[string]string
	retained []string
	// tokens are the access tokens generateAccessToken made.
	tokens map[string]accessToken
	// active is each running workstation's last user traffic.
	active map[string]time.Time
	// cancels end a running start.
	cancels map[string]context.CancelFunc
	work    sync.WaitGroup
	stopped chan struct{}
}

type accessToken struct {
	workstation string
	port        int32
	expires     time.Time
}

// NewServer loads the records in state ("" keeps them in memory).
func NewServer(state string, opts Options) (*Server, error) {
	s := &Server{opts: opts, state: state, stopped: make(chan struct{})}
	s.clear()
	if state != "" {
		if err := s.load(); err != nil {
			return nil, err
		}
	}
	return s, nil
}

func (s *Server) clear() {
	s.clusters = map[string]*pb.WorkstationCluster{}
	s.configs = map[string]*pb.WorkstationConfig{}
	s.workstations = map[string]*pb.Workstation{}
	s.ops = map[string]*longrunningpb.Operation{}
	s.policies = map[string]*iampolicy.Stored{}
	s.disks = map[string]string{}
	s.retained = nil
	s.tokens = map[string]accessToken{}
	s.active = map[string]time.Time{}
	s.cancels = map[string]context.CancelFunc{}
}

func (s *Server) now() time.Time {
	if s.opts.Now != nil {
		return s.opts.Now()
	}
	return time.Now()
}

var (
	projectRE  = regexp.MustCompile(`^projects/([^/]+)$`)
	parentRE   = regexp.MustCompile(`^projects/([^/]+)/locations/([^/]+)$`)
	clusterRE  = regexp.MustCompile(`^projects/([^/]+)/locations/([^/]+)/workstationClusters/([^/]+)$`)
	configRE   = regexp.MustCompile(`^projects/([^/]+)/locations/([^/]+)/workstationClusters/([^/]+)/workstationConfigs/([^/]+)$`)
	wsRE       = regexp.MustCompile(`^projects/([^/]+)/locations/([^/]+)/workstationClusters/([^/]+)/workstationConfigs/([^/]+)/workstations/([^/]+)$`)
	opRE       = regexp.MustCompile(`^projects/([^/]+)/locations/([^/]+)/operations/([^/]+)$`)
	wildConfig = regexp.MustCompile(`^projects/([^/]+)/locations/([^/]+)/workstationClusters/-$`)
	wildWS     = regexp.MustCompile(`^projects/([^/]+)/locations/([^/]+)/workstationClusters/([^/]+)/workstationConfigs/-$`)
	// idRE is a resource ID: Google's console asks for "lowercase letters,
	// numbers, and hyphens", starting with a letter and ending with a
	// letter or number, at most 63 characters (an RFC 1035 label: it is the
	// first label of the workstation's host). The reference states no rule
	// (UNVERIFIED, re-read 2026-12-23: https://docs.cloud.google.com/workstations/docs/reference/rest/v1 and
	// https://docs.cloud.google.com/workstations/docs/create-configuration).
	idRE = regexp.MustCompile(`^[a-z]([a-z0-9-]{0,61}[a-z0-9])?$`)
)

// Locations are the regions Cloud Workstations runs in.
func Locations() []string { return locations.ComputeRegions() }

func validLocation(loc string) bool { return locations.IsComputeRegion(loc) }

// checkParent is a location parent's project and location.
func checkParent(parent string) (string, string, error) {
	m := parentRE.FindStringSubmatch(parent)
	if m == nil {
		return "", "", apierror.InvalidArgument("parent %q must be projects/{project}/locations/{location}", parent)
	}
	if !validLocation(m[2]) {
		return "", "", apierror.InvalidArgument("location %q is not a Cloud Workstations location", m[2])
	}
	return m[1], m[2], nil
}

func checkID(field, id string) error {
	if id == "" {
		return apierror.InvalidArgument("%s is required", field)
	}
	if !idRE.MatchString(id) {
		return apierror.InvalidArgument("%s %q must be 1 to 63 lowercase letters, numbers or hyphens, starting with a letter and ending with a letter or number", field, id)
	}
	return nil
}

func randomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func newUUID() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	h := hex.EncodeToString(b)
	return h[0:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:]
}

// etagOf is a checksum of m with its own etag cleared.
func etagOf(m proto.Message) string {
	c := proto.Clone(m)
	r := c.ProtoReflect()
	if f := r.Descriptor().Fields().ByName("etag"); f != nil {
		r.Clear(f)
	}
	b, _ := proto.MarshalOptions{Deterministic: true}.Marshal(c)
	sum := sha256.Sum256(b)
	return "W/\"" + hex.EncodeToString(sum[:8]) + "\""
}

func checkEtag(want, have string) error {
	if want != "" && want != have {
		return &apierror.Error{Code: codes.Aborted, Message: "The etag " + want + " does not match the current etag " + have + "; read the resource again and retry.", Reason: "ABORTED"}
	}
	return nil
}

func clone[T proto.Message](m T) T { return proto.Clone(m).(T) }

func ts(t time.Time) *timestamppb.Timestamp { return timestamppb.New(t) }

// key is the runtime objects' name for a workstation: a Kubernetes name.
func key(name string) string {
	sum := sha256.Sum256([]byte(name))
	return "ws-" + hex.EncodeToString(sum[:10])
}

// clusterLabel is the cluster's label in its workstations' hosts, as
// Google's is cluster-HASH.
func clusterLabel(c *pb.WorkstationCluster) string {
	sum := sha256.Sum256([]byte(c.GetUid() + "|" + c.GetName()))
	return "cluster-" + hex.EncodeToString(sum[:])[:20]
}

// ---- operations ----

// startOp records a pending operation on target; the caller holds mu.
func (s *Server) startOp(project, location, verb, target string) *longrunningpb.Operation {
	md, _ := anypb.New(&pb.OperationMetadata{CreateTime: ts(s.now()), Target: target, Verb: verb, ApiVersion: "v1"})
	op := &longrunningpb.Operation{Name: "projects/" + project + "/locations/" + location + "/operations/operation-" + randomHex(16), Metadata: md}
	s.ops[op.Name] = op
	return op
}

// finishOp ends op with resp or err; the caller holds mu.
func (s *Server) finishOp(name string, resp proto.Message, err error) {
	op := s.ops[name]
	if op == nil {
		return
	}
	var md pb.OperationMetadata
	if op.GetMetadata() != nil && op.GetMetadata().UnmarshalTo(&md) == nil {
		md.EndTime = ts(s.now())
		if a, e := anypb.New(&md); e == nil {
			op.Metadata = a
		}
	}
	op.Done = true
	if err != nil {
		op.Result = &longrunningpb.Operation_Error{Error: statusOf(err)}
		return
	}
	if resp == nil {
		resp = &emptypb.Empty{}
	}
	if a, e := anypb.New(resp); e == nil {
		op.Result = &longrunningpb.Operation_Response{Response: a}
	}
}

// doneOp is a finished operation answering resp; the caller holds mu.
func (s *Server) doneOp(project, location, verb, target string, resp proto.Message) (*longrunningpb.Operation, error) {
	op := s.startOp(project, location, verb, target)
	s.finishOp(op.Name, resp, nil)
	if err := s.save(); err != nil {
		return nil, apierror.Wrap(err)
	}
	return clone(s.ops[op.Name]), nil
}

// previewOp is a validate_only request's answer: a done operation that is
// not kept.
func (s *Server) previewOp(project, location, verb, target string, resp proto.Message) *longrunningpb.Operation {
	md, _ := anypb.New(&pb.OperationMetadata{CreateTime: ts(s.now()), EndTime: ts(s.now()), Target: target, Verb: verb, ApiVersion: "v1"})
	op := &longrunningpb.Operation{Name: "projects/" + project + "/locations/" + location + "/operations/operation-" + randomHex(16), Metadata: md, Done: true}
	if resp == nil {
		resp = &emptypb.Empty{}
	}
	if a, e := anypb.New(resp); e == nil {
		op.Result = &longrunningpb.Operation_Response{Response: a}
	}
	return op
}

func statusOf(err error) *spb.Status {
	e := apierror.From(err)
	msg := e.Message
	if e.Code == codes.Internal && e.Cause != nil {
		msg = e.Cause.Error()
	}
	return &spb.Status{Code: int32(e.Code), Message: msg, Details: e.Details}
}

// stockout is Compute Engine's resource-availability error for zone
// (https://docs.cloud.google.com/compute/docs/troubleshooting/troubleshooting-resource-availability,
// read 2026-12-23: "The zone 'projects/PROJECT_ID/zones/ZONE' does not have
// enough resources available to fulfill the request. Try a different zone,
// or try again later.", ZONE_RESOURCE_POOL_EXHAUSTED), which a workstation's
// start meets when Compute Engine is out of its machine type (Cloud
// Workstations' known issues). The status code a workstation's operation
// carries is UNVERIFIED (re-read 2026-12-23:
// https://docs.cloud.google.com/compute/docs/troubleshooting/troubleshooting-resource-availability
// names the Compute Engine error, not the workstation operation's code):
// UNAVAILABLE, as the error is transient.
func stockout(project, zone string, short *ShortageError) error {
	e := &apierror.Error{Code: codes.Unavailable, Reason: "ZONE_RESOURCE_POOL_EXHAUSTED",
		Message: "The zone 'projects/" + project + "/zones/" + zone + "' does not have enough resources available to fulfill the request.  Try a different zone, or try again later."}
	info := &errdetails.ErrorInfo{Reason: "ZONE_RESOURCE_POOL_EXHAUSTED", Domain: "compute.googleapis.com",
		Metadata: map[string]string{"zone": zone, "resource": short.Resource}}
	if a, err := anypb.New(info); err == nil {
		e.Details = append(e.Details, a)
	}
	if short.Detail != "" {
		if a, err := anypb.New(&errdetails.DebugInfo{Detail: short.Detail}); err == nil {
			e.Details = append(e.Details, a)
		}
	}
	return e
}

func (s *Server) background(f func()) {
	s.work.Add(1)
	go func() {
		defer s.work.Done()
		f()
	}()
}

// Wait waits for the server's background work.
func (s *Server) Wait() { s.work.Wait() }

// Close stops the timeout sweeper and waits for background work; running
// workstations keep running.
func (s *Server) Close() {
	s.mu.Lock()
	select {
	case <-s.stopped:
	default:
		close(s.stopped)
	}
	for _, c := range s.cancels {
		c()
	}
	s.mu.Unlock()
	s.work.Wait()
}

func sortedKeys[V any](m map[string]V, prefix string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		if strings.HasPrefix(k, prefix) {
			out = append(out, k)
		}
	}
	sort.Strings(out)
	return out
}

func listPage[T proto.Message](scope, filter string, items []T, token string, size int32) ([]T, string, error) {
	if size < 0 {
		return nil, "", apierror.InvalidArgument("page_size must not be negative")
	}
	out, next, err := aipfilter.ListPage(scope, filter, "", items, token, int(size))
	if err != nil {
		return nil, "", apierror.InvalidArgument("%v", err)
	}
	return out, next, nil
}

func failedPrecondition(format string, a ...any) error {
	return &apierror.Error{Code: codes.FailedPrecondition, Message: fmt.Sprintf(format, a...), Reason: "FAILED_PRECONDITION"}
}

// ResetProject deletes project's records ("" everything), stopping its
// running workstations and deleting their volumes.
func (s *Server) ResetProject(ctx context.Context, project string) error {
	prefix := "projects/" + project + "/"
	if project == "" {
		prefix = ""
	}
	s.mu.Lock()
	var running, disks []string
	for _, k := range sortedKeys(s.workstations, prefix) {
		running = append(running, key(k))
		if d := s.disks[k]; d != "" {
			disks = append(disks, d)
		}
		if c := s.cancels[k]; c != nil {
			c()
		}
	}
	s.mu.Unlock()
	var errs []error
	if b := s.opts.Backend; b != nil {
		for _, k := range running {
			errs = append(errs, b.Stop(ctx, k))
		}
		for _, d := range disks {
			errs = append(errs, b.DeleteDisk(ctx, d))
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if project == "" {
		s.clear()
	} else {
		deletePrefix(s.clusters, prefix)
		deletePrefix(s.configs, prefix)
		deletePrefix(s.workstations, prefix)
		deletePrefix(s.ops, prefix)
		deletePrefix(s.policies, prefix)
		deletePrefix(s.disks, prefix)
		deletePrefix(s.active, prefix)
		for t, a := range s.tokens {
			if strings.HasPrefix(a.workstation, prefix) {
				delete(s.tokens, t)
			}
		}
	}
	errs = append(errs, s.save())
	return errors.Join(errs...)
}

func deletePrefix[V any](m map[string]V, prefix string) {
	for k := range m {
		if strings.HasPrefix(k, prefix) {
			delete(m, k)
		}
	}
}

// ---- state ----

type diskState struct {
	Clusters     []json.RawMessage           `json:"clusters,omitempty"`
	Configs      []json.RawMessage           `json:"configs,omitempty"`
	Workstations []json.RawMessage           `json:"workstations,omitempty"`
	Ops          []json.RawMessage           `json:"operations,omitempty"`
	Policies     map[string]iampolicy.Stored `json:"policies,omitempty"`
	Disks        map[string]string           `json:"disks,omitempty"`
	Retained     []string                    `json:"retainedDisks,omitempty"`
}

func marshalAll[T proto.Message](m map[string]T) ([]json.RawMessage, error) {
	var out []json.RawMessage
	for _, k := range sortedKeys(m, "") {
		b, err := protojson.Marshal(m[k])
		if err != nil {
			return nil, err
		}
		out = append(out, b)
	}
	return out, nil
}

func unmarshalAll[T proto.Message](raw []json.RawMessage, mk func() T, name func(T) string, into map[string]T) error {
	for _, b := range raw {
		m := mk()
		if err := (protojson.UnmarshalOptions{DiscardUnknown: true}).Unmarshal(b, m); err != nil {
			return err
		}
		into[name(m)] = m
	}
	return nil
}

// save writes the records; the caller holds mu. Access tokens are not
// kept: they end with the run that made them.
func (s *Server) save() error {
	if s.state == "" {
		return nil
	}
	var st diskState
	var err error
	if st.Clusters, err = marshalAll(s.clusters); err != nil {
		return err
	}
	if st.Configs, err = marshalAll(s.configs); err != nil {
		return err
	}
	if st.Workstations, err = marshalAll(s.workstations); err != nil {
		return err
	}
	if st.Ops, err = marshalAll(s.ops); err != nil {
		return err
	}
	st.Policies = map[string]iampolicy.Stored{}
	for k, p := range s.policies {
		st.Policies[k] = *p
	}
	st.Disks, st.Retained = s.disks, s.retained
	b, err := json.Marshal(st)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(s.state), 0o755); err != nil {
		return err
	}
	tmp := s.state + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, s.state)
}

func (s *Server) load() error {
	b, err := os.ReadFile(s.state)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var st diskState
	if err := json.Unmarshal(b, &st); err != nil {
		return fmt.Errorf("workstations: %s: %w", s.state, err)
	}
	if err := unmarshalAll(st.Clusters, func() *pb.WorkstationCluster { return &pb.WorkstationCluster{} },
		(*pb.WorkstationCluster).GetName, s.clusters); err != nil {
		return err
	}
	if err := unmarshalAll(st.Configs, func() *pb.WorkstationConfig { return &pb.WorkstationConfig{} },
		(*pb.WorkstationConfig).GetName, s.configs); err != nil {
		return err
	}
	if err := unmarshalAll(st.Workstations, func() *pb.Workstation { return &pb.Workstation{} },
		(*pb.Workstation).GetName, s.workstations); err != nil {
		return err
	}
	if err := unmarshalAll(st.Ops, func() *longrunningpb.Operation { return &longrunningpb.Operation{} },
		(*longrunningpb.Operation).GetName, s.ops); err != nil {
		return err
	}
	for k, p := range st.Policies {
		s.policies[k] = &p
	}
	if st.Disks != nil {
		s.disks = st.Disks
	}
	s.retained = st.Retained
	return nil
}
