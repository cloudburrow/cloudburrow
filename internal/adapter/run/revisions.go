package run

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	longrunningpb "cloud.google.com/go/longrunning/autogen/longrunningpb"
	runpb "cloud.google.com/go/run/apiv2/runpb"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/cloudburrow/cloudburrow/internal/apierror"
	"github.com/cloudburrow/cloudburrow/internal/k8s"
	"github.com/cloudburrow/cloudburrow/internal/paging"
)

// Revisions (#299): google.cloud.run.v2.Revisions over Knative Revisions.
//
// Knative models revisions natively — every change to a Service's template
// creates an immutable Revision — so these map onto what the cluster already
// holds rather than onto anything CloudBurrow keeps. A revision's ID is
// Cloud Run's form of Knative's name (RevisionID, #1400); its service is the
// Cloud Run service it belongs to, named the way the caller named it.

// krev is the subset of a Knative Revision this reads.
type krev struct {
	Metadata struct {
		Name              string            `json:"name"`
		UID               string            `json:"uid"`
		Labels            map[string]string `json:"labels"`
		Annotations       map[string]string `json:"annotations"`
		CreationTimestamp time.Time         `json:"creationTimestamp"`
		Generation        int64             `json:"generation"`
	} `json:"metadata"`
	Spec struct {
		ContainerConcurrency int `json:"containerConcurrency"`
		Containers           []struct {
			Name  string `json:"name"`
			Image string `json:"image"`
			Env   []struct {
				Name  string `json:"name"`
				Value string `json:"value"`
			} `json:"env"`
			Ports []struct {
				ContainerPort int `json:"containerPort"`
			} `json:"ports"`
		} `json:"containers"`
	} `json:"spec"`
	Status struct {
		ObservedGeneration int64           `json:"observedGeneration"`
		Conditions         []ksvcCondition `json:"conditions"`
		// ContainerStatuses are the digests Knative resolved each
		// container's image to; a dev.local image, which Knative does not
		// resolve, has its reference here instead of a digest.
		ContainerStatuses []struct {
			Name        string `json:"name"`
			ImageDigest string `json:"imageDigest"`
		} `json:"containerStatuses"`
	} `json:"status"`
}

// Knative's labels for which Service and which generation of its
// configuration a revision belongs to.
const (
	labelService   = "serving.knative.dev/service"
	labelConfigGen = "serving.knative.dev/configurationGeneration"
	// labelKnativeRevision names a service revision on its pods.
	labelKnativeRevision = "serving.knative.dev/revision"
)

// Revisions lists a Service's revisions.
func (k *Knative) Revisions(ctx context.Context, service string) ([]krev, error) {
	out, err := k.Kube.List(ctx, "revisions", labelService+"="+service, "json")
	if err != nil {
		return nil, apierror.Internal(err, "list Knative Revisions of %s", service)
	}
	var list struct {
		Items []krev `json:"items"`
	}
	if err := json.Unmarshal([]byte(out), &list); err != nil {
		return nil, apierror.Internal(err, "decode Knative Revision list")
	}
	return list.Items, nil
}

// Revision reads one revision of a Service. A revision that exists but
// belongs to another Service is not found: it is not this Service's.
func (k *Knative) Revision(ctx context.Context, service, name string) (krev, error) {
	out, err := k.Kube.Get(ctx, "revision", name, "json")
	if err != nil {
		return krev{}, apierror.NotFound("revision %s not found", name)
	}
	var r krev
	if err := json.Unmarshal([]byte(out), &r); err != nil {
		return krev{}, apierror.Internal(err, "decode Knative Revision")
	}
	if r.Metadata.Labels[labelService] != service {
		return krev{}, apierror.NotFound("revision %s not found in service %s", name, service)
	}
	return r, nil
}

// DeleteRevision removes one Knative Revision.
func (k *Knative) DeleteRevision(ctx context.Context, name string) error {
	if err := k.Kube.Delete(ctx, "revision", name, false); err != nil {
		return apierror.Internal(err, "delete Knative Revision %s", name)
	}
	return nil
}

// servingRevisions is the set of revisions a Service routes traffic to.
func (s ksvc) servingRevisions() map[string]bool {
	out := map[string]bool{}
	for _, t := range s.Status.Traffic {
		// A tagged revision serves its tag URL even at 0%.
		if (t.percent() > 0 || t.Tag != "") && t.RevisionName != "" {
			out[t.RevisionName] = true
		}
	}
	return out
}

// parseRevisionName splits .../services/{svc}/revisions/{rev}.
func parseRevisionName(name string) (serviceName, service, revision string, err error) {
	i := strings.LastIndex(name, "/revisions/")
	if i < 0 {
		return "", "", "", apierror.InvalidArgument("%q is not a Cloud Run revision name", name)
	}
	serviceName, revision = name[:i], name[i+len("/revisions/"):]
	if revision == "" || strings.Contains(revision, "/") {
		return "", "", "", apierror.InvalidArgument("%q is not a Cloud Run revision name", name)
	}
	service, err = ServiceID(serviceName)
	return serviceName, service, revision, err
}

// FromKnativeRevision maps a Knative Revision onto run.v2.Revision.
func FromKnativeRevision(r krev, serviceName string) *runpb.Revision {
	out := &runpb.Revision{
		Name:               serviceName + "/revisions/" + RevisionID(serviceName, r.Metadata.Labels[labelService], r.Metadata.Name),
		Uid:                r.Metadata.UID,
		Service:            serviceName,
		CreateTime:         timestamppb.New(r.Metadata.CreationTimestamp),
		ObservedGeneration: r.Status.ObservedGeneration,
	}
	// The revision's generation is the generation of the Service's
	// configuration it was cut from — 1 for the first deploy, 2 for the
	// next — which is what Cloud Run reports, not the Revision object's own
	// metadata.generation, which is 1 for every revision.
	if g, err := strconv.ParseInt(r.Metadata.Labels[labelConfigGen], 10, 64); err == nil {
		out.Generation = g
	} else {
		out.Generation = r.Metadata.Generation
	}
	// A revision carries its template's annotations, so the injected
	// variables are left out here as they are from the service (#576).
	injected := injectedNames(r.Metadata.Annotations)
	deployed := deployedImages(r.Metadata.Annotations)
	for _, c := range r.Spec.Containers {
		if isCloudSQLProxy(c.Name, c.Image) {
			continue // the Cloud SQL volume's sidecar, not a caller's container
		}
		// The image as the caller deployed it, as on the service (#3327);
		// what it resolved to is v1's output-only imageDigest
		// (v1RevisionDigests), never the image.
		container := &runpb.Container{Image: deployed(c.Image)}
		for _, e := range c.Env {
			if injected[e.Name] {
				continue
			}
			container.Env = append(container.Env, &runpb.EnvVar{Name: e.Name, Values: &runpb.EnvVar_Value{Value: e.Value}})
		}
		for _, p := range c.Ports {
			container.Ports = append(container.Ports, &runpb.ContainerPort{ContainerPort: int32(p.ContainerPort)})
		}
		out.Containers = append(out.Containers, container)
	}
	pc := &runpb.RevisionTemplate{Containers: out.Containers}
	readPodConfig(r.Metadata.Annotations, pc)
	out.ServiceAccount, out.Volumes = pc.ServiceAccount, pc.Volumes
	out.VpcAccess, out.EncryptionKey = pc.VpcAccess, pc.EncryptionKey
	out.ExecutionEnvironment, out.SessionAffinity = pc.ExecutionEnvironment, pc.SessionAffinity
	if cc := r.Spec.ContainerConcurrency; cc > 0 {
		out.MaxInstanceRequestConcurrency = int32(cc)
	}
	out.Scaling = readRevisionScaling(r.Metadata.Annotations)
	reconciling := false
	for _, c := range r.Status.Conditions {
		cond := &runpb.Condition{Type: c.Type, Message: c.Message}
		switch c.Status {
		case "True":
			cond.State = runpb.Condition_CONDITION_SUCCEEDED
		case "False":
			cond.State = runpb.Condition_CONDITION_FAILED
		default:
			cond.State = runpb.Condition_CONDITION_PENDING
			if c.Type == "Ready" {
				reconciling = true
			}
		}
		out.Conditions = append(out.Conditions, cond)
	}
	out.Reconciling = reconciling
	return out
}

// revisionImageDigest is a container's v1 containerStatuses[].imageDigest:
// Cloud Run reports the image the revision runs by digest, in the
// repository the caller named (us-docker.pkg.dev/p/r/app@sha256:...). A
// digest Knative resolved, or the one a by-digest reference carries
// (deployed or as it runs), is that; a dev.local image that Knative left
// unresolved has none to report.
func revisionImageDigest(deployed, running, resolved string) string {
	for _, ref := range []string{resolved, running, deployed} {
		if _, d, ok := strings.Cut(ref, "@sha256:"); ok && d != "" {
			return untagged(strings.SplitN(deployed, "@", 2)[0]) + "@sha256:" + d
		}
	}
	return ""
}

// RevisionsServer serves google.cloud.run.v2.Revisions.
type RevisionsServer struct {
	runpb.UnimplementedRevisionsServer
	s *Server
}

// Revisions returns the Revisions service over the same adapter.
func (s *Server) Revisions() *RevisionsServer { return &RevisionsServer{s: s} }

// Register adds the Revisions service to a gRPC server or a JSON transcoder.
func (r *RevisionsServer) Register(g grpc.ServiceRegistrar) { runpb.RegisterRevisionsServer(g, r) }

func (r *RevisionsServer) GetRevision(ctx context.Context, req *runpb.GetRevisionRequest) (*runpb.Revision, error) {
	if isWorkerPoolPath(req.GetName()) {
		rev, _, _, _, err := r.s.workerPoolRevision(ctx, req.GetName())
		return rev, err
	}
	serviceName, service, revision, err := parseRevisionName(req.GetName())
	if err != nil {
		return nil, err
	}
	k, err := r.s.service(ctx, serviceName, service)
	if err != nil {
		return nil, apierror.NotFound("revision %s not found", req.GetName())
	}
	kname := k.Metadata.Name
	kr, err := r.s.kn.Revision(ctx, kname, kRevisionName(serviceName, kname, revision))
	if err != nil {
		return nil, apierror.NotFound("revision %s not found", req.GetName())
	}
	return FromKnativeRevision(kr, serviceName), nil
}

func (r *RevisionsServer) ListRevisions(ctx context.Context, req *runpb.ListRevisionsRequest) (*runpb.ListRevisionsResponse, error) {
	if isWorkerPoolPath(req.GetParent()) {
		return r.s.listWorkerPoolRevisions(ctx, req)
	}
	service, err := ServiceID(req.GetParent())
	if err != nil {
		return nil, err
	}
	// The service first: listing the revisions of a service that does not
	// exist is NOT_FOUND, not an empty page.
	k, err := r.s.service(ctx, req.GetParent(), service)
	if err != nil {
		return nil, err
	}
	items, err := r.s.kn.Revisions(ctx, k.Metadata.Name)
	if err != nil {
		return nil, err
	}
	// Newest first, as Cloud Run lists them. Paging sorts its keys
	// ascending, so the key is the generation counted down from a ceiling,
	// zero-padded so string order agrees with numeric order.
	byKey := map[string]*runpb.Revision{}
	keys := make([]string, 0, len(items))
	for _, kr := range items {
		rev := FromKnativeRevision(kr, req.GetParent())
		key := fmt.Sprintf("%019d/%s", math.MaxInt64-rev.GetGeneration(), rev.GetName())
		byKey[key] = rev
		keys = append(keys, key)
	}
	page, next, err := paging.Page("run-revisions:"+req.GetParent(), keys, req.GetPageToken(), int(req.GetPageSize()))
	if err != nil {
		return nil, apierror.InvalidArgument("%v", err)
	}
	resp := &runpb.ListRevisionsResponse{NextPageToken: next}
	for _, k := range page {
		resp.Revisions = append(resp.Revisions, byKey[k])
	}
	return resp, nil
}

// DeleteRevision removes a revision that is not serving traffic.
//
// A revision the service routes to is refused, as Cloud Run refuses it:
// deleting it would take the service down, and the way to retire it is to
// move traffic first.
func (r *RevisionsServer) DeleteRevision(ctx context.Context, req *runpb.DeleteRevisionRequest) (*longrunningpb.Operation, error) {
	if isWorkerPoolPath(req.GetName()) {
		return r.s.deleteWorkerPoolRevision(ctx, req)
	}
	serviceName, service, revision, err := parseRevisionName(req.GetName())
	if err != nil {
		return nil, err
	}
	k, err := r.s.service(ctx, serviceName, service)
	if err != nil {
		return nil, err
	}
	if k.Metadata.Labels[k8s.OwnedLabel] != k8s.OwnedValue {
		return nil, apierror.FailedPrecondition(
			"service %s was not created by CloudBurrow and its revisions will not be deleted", serviceName)
	}
	krevision := kRevisionName(serviceName, k.Metadata.Name, revision)
	kr, err := r.s.kn.Revision(ctx, k.Metadata.Name, krevision)
	if err != nil {
		return nil, apierror.NotFound("revision %s not found", req.GetName())
	}
	if k.servingRevisions()[krevision] || k.Status.LatestReadyRevisionName == krevision && len(k.Status.Traffic) == 0 {
		return nil, apierror.FailedPrecondition(
			"revision %s is serving traffic for %s and cannot be deleted; route its traffic to another revision first",
			revision, serviceName)
	}
	if req.GetValidateOnly() {
		op := r.s.ops.Create(serviceName, req.GetName())
		_ = r.s.ops.Succeed(op.Name, FromKnativeRevision(kr, serviceName))
		return r.s.toProtoOperation(op.Name)
	}
	if err := r.s.kn.DeleteRevision(ctx, krevision); err != nil {
		return nil, err
	}
	op := r.s.ops.Create(serviceName, req.GetName())
	_ = r.s.ops.Succeed(op.Name, FromKnativeRevision(kr, serviceName))
	return r.s.toProtoOperation(op.Name)
}
