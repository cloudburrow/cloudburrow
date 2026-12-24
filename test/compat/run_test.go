//go:build compat

package compat

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	run "cloud.google.com/go/run/apiv2"
	runpb "cloud.google.com/go/run/apiv2/runpb"
	"google.golang.org/api/iterator"
	"google.golang.org/api/option"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/fieldmaskpb"

	"github.com/cloudburrow/cloudburrow/test/sampleimage"
)

// runClient returns the official Cloud Run client pointed at the local adapter.
//
// Like Cloud Tasks, Cloud Run has no emulator environment variable in any
// official client, so the endpoint and insecure credentials are explicit.
func runClient(t *testing.T, h *Harness) *run.ServicesClient {
	t.Helper()
	endpoint := h.Endpoint(EnvRun)
	c, err := run.NewServicesClient(h.Context(),
		option.WithEndpoint(endpoint),
		option.WithoutAuthentication(),
		option.WithGRPCDialOption(grpc.WithTransportCredentials(insecure.NewCredentials())),
		// A service naming a secret needs a credential this instance
		// issued (#3393), as a workload's client library presents.
		instanceCreds(t, h),
	)
	if err != nil {
		t.Fatalf("run.NewServicesClient: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

// runClientOptions are the options every Cloud Run client here uses.
func runClientOptions(h *Harness) []option.ClientOption {
	return []option.ClientOption{option.WithEndpoint(h.Endpoint(EnvRun)), option.WithoutAuthentication(), instanceGRPC(),
		option.WithGRPCDialOption(grpc.WithTransportCredentials(insecure.NewCredentials()))}
}

func runParent(h *Harness) string {
	return fmt.Sprintf("projects/%s/locations/us-central1", h.Project())
}

// covers: google.cloud.run.v2.Services/CreateService, google.cloud.run.v2.Services/GetService, google.cloud.run.v2.Services/ListServices, google.cloud.run.v2.Services/DeleteService
//
// TestRunServiceLifecycle deploys a real container through the Cloud Run API,
// waits for Knative to report it serving, and deletes it.
func TestRunServiceLifecycle(t *testing.T) {
	h := New(t)
	c := runClient(t, h)
	ctx := runWait(t)
	id := "compat-hello"
	name := runParent(h) + "/services/" + id

	op, err := c.CreateService(ctx, &runpb.CreateServiceRequest{
		Parent:    runParent(h),
		ServiceId: id,
		Service: &runpb.Service{
			Template: &runpb.RevisionTemplate{
				Containers: []*runpb.Container{{
					Image: sampleImage,
					Env: []*runpb.EnvVar{{
						Name:   "TARGET",
						Values: &runpb.EnvVar_Value{Value: "CloudBurrow"},
					}},
				}},
			},
		},
	})
	if err != nil {
		t.Fatalf("CreateService: %v", err)
	}
	t.Cleanup(func() {
		_, _ = c.DeleteService(h.Context(), &runpb.DeleteServiceRequest{Name: name})
	})

	// Cloud Run returns an operation, so the caller polls. Wait returns when
	// the revision is genuinely ready, not when the API accepted the request.
	svc, err := waitLRO(ctx, op)
	if err != nil {
		t.Fatalf("waiting for the service to become ready: %v", err)
	}
	if svc.GetUri() == "" {
		t.Error("ready service has no URI")
	}
	if svc.GetTerminalCondition().GetState() != runpb.Condition_CONDITION_SUCCEEDED {
		t.Errorf("terminal condition = %v, want SUCCEEDED", svc.GetTerminalCondition().GetState())
	}
	t.Logf("service ready at %s", svc.GetUri())

	got, err := c.GetService(ctx, &runpb.GetServiceRequest{Name: name})
	if err != nil {
		t.Fatalf("GetService: %v", err)
	}
	if got.GetName() != name {
		t.Errorf("name = %q, want %q", got.GetName(), name)
	}
	if len(got.GetTemplate().GetContainers()) == 0 {
		t.Fatal("service has no containers")
	}

	// The service must appear in a listing.
	it := c.ListServices(ctx, &runpb.ListServicesRequest{Parent: runParent(h)})
	found := false
	for {
		s, err := it.Next()
		if err == iterator.Done {
			break
		}
		if err != nil {
			t.Fatalf("ListServices: %v", err)
		}
		if s.GetName() == name {
			found = true
		}
	}
	if !found {
		t.Error("ListServices omitted the service just created")
	}

	// Delete, and wait for it: the service must then be gone.
	dop, err := c.DeleteService(ctx, &runpb.DeleteServiceRequest{Name: name})
	if err != nil {
		t.Fatalf("DeleteService: %v", err)
	}
	if _, err := waitLRO(ctx, dop); err != nil {
		t.Fatalf("waiting for the delete: %v", err)
	}
	if _, err := c.GetService(ctx, &runpb.GetServiceRequest{Name: name}); status.Code(err) != codes.NotFound {
		t.Errorf("GetService after DeleteService = %v, want NotFound", err)
	}
}

// covers: google.cloud.run.v2.Revisions/ListRevisions, google.cloud.run.v2.Revisions/GetRevision, google.cloud.run.v2.Revisions/DeleteRevision
//
// TestRunRevisions (#299): a deployed service has exactly one revision, of
// generation 1, belonging to it; GetRevision returns the same one; an unknown
// revision is NOT_FOUND; and the revision serving traffic cannot be deleted.
func TestRunRevisions(t *testing.T) {
	h := New(t)
	c := runClient(t, h)
	ctx := runWait(t)
	id := "compat-revs"
	name := runParent(h) + "/services/" + id
	op, err := c.CreateService(ctx, &runpb.CreateServiceRequest{
		Parent: runParent(h), ServiceId: id,
		Service: &runpb.Service{Template: &runpb.RevisionTemplate{
			Containers: []*runpb.Container{{Image: sampleImage}}}},
	})
	if err != nil {
		t.Fatalf("CreateService: %v", err)
	}
	t.Cleanup(func() { _, _ = c.DeleteService(h.Context(), &runpb.DeleteServiceRequest{Name: name}) })
	svc, err := waitLRO(ctx, op)
	if err != nil {
		t.Fatalf("waiting for the service: %v", err)
	}

	rc, err := run.NewRevisionsClient(ctx, runClientOptions(h)...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rc.Close() })
	var revs []*runpb.Revision
	it := rc.ListRevisions(ctx, &runpb.ListRevisionsRequest{Parent: name})
	for {
		r, err := it.Next()
		if err == iterator.Done {
			break
		}
		if err != nil {
			t.Fatalf("ListRevisions: %v", err)
		}
		revs = append(revs, r)
	}
	if len(revs) != 1 {
		t.Fatalf("ListRevisions returned %d revisions, want 1: %v", len(revs), revs)
	}
	r := revs[0]
	if r.GetService() != name || r.GetGeneration() != 1 {
		t.Errorf("revision service = %q, generation = %d; want %q, 1", r.GetService(), r.GetGeneration(), name)
	}
	if latest := svc.GetLatestReadyRevision(); latest != "" && r.GetName() != latest {
		t.Errorf("revision %s is not the service's latest ready revision %s", r.GetName(), latest)
	}
	if len(r.GetContainers()) != 1 || !strings.Contains(r.GetContainers()[0].GetImage(), "helloworld-go") {
		t.Errorf("revision containers = %v", r.GetContainers())
	}

	got, err := rc.GetRevision(ctx, &runpb.GetRevisionRequest{Name: r.GetName()})
	if err != nil || got.GetName() != r.GetName() || got.GetGeneration() != 1 || got.GetService() != name {
		t.Errorf("GetRevision = %v, %v; want the listed revision", got, err)
	}
	if _, err := rc.GetRevision(ctx, &runpb.GetRevisionRequest{Name: name + "/revisions/" + id + "-99999"}); status.Code(err) != codes.NotFound {
		t.Errorf("GetRevision(unknown) = %v, want NotFound", err)
	}
	if _, err := rc.DeleteRevision(ctx, &runpb.DeleteRevisionRequest{Name: r.GetName()}); status.Code(err) != codes.FailedPrecondition {
		t.Errorf("DeleteRevision(serving) = %v, want FailedPrecondition", err)
	}
	if _, err := rc.GetRevision(ctx, &runpb.GetRevisionRequest{Name: r.GetName()}); err != nil {
		t.Errorf("the serving revision is gone after a refused delete: %v", err)
	}
}

// helloDigest pins the same helloworld image by another digest, so an
// update that switches to it changes the image reference as a redeploy of
// a new build does. CI preloads it beside sampleImage (#2339).
const helloDigest = sampleimage.UpdateRef

// covers: google.cloud.run.v2.Services/UpdateService
//
// TestRunUpdateService (#300): changing the image and an environment
// variable through UpdateService cuts a new Knative revision; the operation
// completes when that revision is ready; the URL then serves it; ListRevisions
// returns both, newest first; and traffic that does not sum to 100 is
// refused.
func TestRunUpdateService(t *testing.T) {
	h := New(t)
	c := runClient(t, h)
	ctx := runWait(t)
	// The ingress is reached through the instance's own kubeconfig.
	if os.Getenv(envKubeconfig) == "" {
		if cli := os.Getenv(EnvCLI); cli != "" {
			t.Setenv(envKubeconfig, filepath.Join(instanceDirFrom(t, cliArgs()), "kubeconfig"))
		}
	}
	id := "compat-update"
	name := runParent(h) + "/services/" + id
	service := func(image, target string) *runpb.Service {
		return &runpb.Service{Name: name, Template: &runpb.RevisionTemplate{Containers: []*runpb.Container{{
			Image: image, Env: []*runpb.EnvVar{{Name: "TARGET", Values: &runpb.EnvVar_Value{Value: target}}}}}}}
	}
	op, err := c.CreateService(ctx, &runpb.CreateServiceRequest{Parent: runParent(h), ServiceId: id,
		Service: service(sampleImage, "first")})
	if err != nil {
		t.Fatalf("CreateService: %v", err)
	}
	t.Cleanup(func() { _, _ = c.DeleteService(h.Context(), &runpb.DeleteServiceRequest{Name: name}) })
	svc, err := waitLRO(ctx, op)
	if err != nil {
		t.Fatalf("waiting for the service: %v", err)
	}
	base, host := ingress(t), hostOf(t, svc.GetUri())
	if body, code := secretEnvGet(t, base, host); code != http.StatusOK || !strings.Contains(body, "Hello first") {
		t.Fatalf("before the update, GET / = %d %q; want Hello first", code, body)
	}

	uop, err := c.UpdateService(ctx, &runpb.UpdateServiceRequest{Service: service(helloDigest, "second")})
	if err != nil {
		t.Fatalf("UpdateService: %v", err)
	}
	updated, err := waitLRO(ctx, uop)
	if err != nil {
		t.Fatalf("waiting for the update: %v", err)
	}
	if got := updated.GetTemplate().GetContainers()[0].GetImage(); !strings.Contains(got, "@sha256:a97656c5") {
		t.Errorf("updated image = %q", got)
	}
	// Routing moves to the new revision once it is ready; allowed a short
	// settle, not the minutes a revision takes to start.
	var body string
	var code int
	for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(time.Second) {
		body, code = secretEnvGet(t, base, host)
		if (code == http.StatusOK && strings.Contains(body, "Hello second")) || time.Now().After(deadline) {
			break
		}
	}
	if code != http.StatusOK || !strings.Contains(body, "Hello second") {
		t.Errorf("after the update, GET / = %d %q; want Hello second", code, body)
	}

	rc, err := run.NewRevisionsClient(ctx, runClientOptions(h)...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rc.Close() })
	var gens []int64
	it := rc.ListRevisions(ctx, &runpb.ListRevisionsRequest{Parent: name})
	for {
		r, err := it.Next()
		if err == iterator.Done {
			break
		}
		if err != nil {
			t.Fatalf("ListRevisions: %v", err)
		}
		gens = append(gens, r.GetGeneration())
	}
	if len(gens) != 2 || gens[0] != 2 || gens[1] != 1 {
		t.Errorf("ListRevisions generations = %v, want [2 1]: both revisions, newest first", gens)
	}

	split := service(helloDigest, "second")
	split.Traffic = []*runpb.TrafficTarget{{Type: runpb.TrafficTargetAllocationType_TRAFFIC_TARGET_ALLOCATION_TYPE_LATEST, Percent: 50}}
	// Traffic is mapped (#1224, TestRunTrafficSplitAndTags); a split that
	// does not sum to 100 is the caller's mistake.
	if _, err := c.UpdateService(ctx, &runpb.UpdateServiceRequest{Service: split}); status.Code(err) != codes.InvalidArgument {
		t.Errorf("UpdateService with 50%% to latest = %v, want InvalidArgument", err)
	}
}

// covers: google.cloud.run.v2.Services/UpdateService
//
// TestRunUpdateServiceWithAMask (#1260): an update_mask names the fields
// to change and the rest of the service is kept, through the official
// client: a mask of labels sent with no template keeps the container, and a
// mask of template.containers keeps the labels the request also carried.
// A path that is no field of Service is INVALID_ARGUMENT.
func TestRunUpdateServiceWithAMask(t *testing.T) {
	h := New(t)
	c := runClient(t, h)
	ctx := runWait(t)
	id := "compat-mask"
	name := runParent(h) + "/services/" + id
	env := func(v string) []*runpb.EnvVar {
		return []*runpb.EnvVar{{Name: "TARGET", Values: &runpb.EnvVar_Value{Value: v}}}
	}
	op, err := c.CreateService(ctx, &runpb.CreateServiceRequest{Parent: runParent(h), ServiceId: id,
		Service: &runpb.Service{Labels: map[string]string{"team": "a"}, Template: &runpb.RevisionTemplate{
			Containers: []*runpb.Container{{Image: helloDigest, Env: env("first")}}}}})
	if err != nil {
		t.Fatalf("CreateService: %v", err)
	}
	t.Cleanup(func() { _, _ = c.DeleteService(h.Context(), &runpb.DeleteServiceRequest{Name: name}) })
	if _, err := waitLRO(ctx, op); err != nil {
		t.Fatalf("waiting for the service: %v", err)
	}
	update := func(svc *runpb.Service, paths ...string) *runpb.Service {
		t.Helper()
		svc.Name = name
		uop, err := c.UpdateService(ctx, &runpb.UpdateServiceRequest{Service: svc,
			UpdateMask: &fieldmaskpb.FieldMask{Paths: paths}})
		if err != nil {
			t.Fatalf("UpdateService mask %v: %v", paths, err)
		}
		got, err := waitLRO(ctx, uop)
		if err != nil {
			t.Fatalf("waiting for the update with mask %v: %v", paths, err)
		}
		return got
	}
	target := func(svc *runpb.Service) string {
		if cs := svc.GetTemplate().GetContainers(); len(cs) == 1 && len(cs[0].GetEnv()) == 1 {
			return cs[0].GetEnv()[0].GetValue()
		}
		return fmt.Sprintf("containers %v", svc.GetTemplate().GetContainers())
	}

	got := update(&runpb.Service{Labels: map[string]string{"team": "b"}}, "labels")
	if got.GetLabels()["team"] != "b" || target(got) != "first" ||
		!strings.Contains(got.GetTemplate().GetContainers()[0].GetImage(), "@sha256:a97656c5") {
		t.Errorf("after a labels mask: labels %v, TARGET %s, image %q; want team=b and the container kept",
			got.GetLabels(), target(got), got.GetTemplate().GetContainers()[0].GetImage())
	}

	got = update(&runpb.Service{Labels: map[string]string{"team": "z"}, Template: &runpb.RevisionTemplate{
		Containers: []*runpb.Container{{Image: helloDigest, Env: env("second")}}}}, "template.containers")
	if got.GetLabels()["team"] != "b" || target(got) != "second" {
		t.Errorf("after a template.containers mask: labels %v, TARGET %s; want team=b kept and TARGET second",
			got.GetLabels(), target(got))
	}
	read, err := c.GetService(ctx, &runpb.GetServiceRequest{Name: name})
	if err != nil {
		t.Fatalf("GetService: %v", err)
	}
	if read.GetLabels()["team"] != "b" || target(read) != "second" {
		t.Errorf("GetService: labels %v, TARGET %s", read.GetLabels(), target(read))
	}

	if _, err := c.UpdateService(ctx, &runpb.UpdateServiceRequest{Service: &runpb.Service{Name: name},
		UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"no_such_field"}}}); status.Code(err) != codes.InvalidArgument {
		t.Errorf("UpdateService with an unknown mask path = %v, want InvalidArgument", err)
	}
}

func TestRunMissingServiceIsNotFound(t *testing.T) {
	h := New(t)
	c := runClient(t, h)
	_, err := c.GetService(h.Context(), &runpb.GetServiceRequest{
		Name: runParent(h) + "/services/absent-service",
	})
	if status.Code(err) != codes.NotFound {
		t.Errorf("GetService(absent) = %v, want NotFound", status.Code(err))
	}
}

// Configuration the adapter does not map must be reported through the SDK, not
// silently dropped — a caller who set it would otherwise believe it applied.
func TestRunUnsupportedConfigurationIsReported(t *testing.T) {
	h := New(t)
	c := runClient(t, h)

	_, err := c.CreateService(h.Context(), &runpb.CreateServiceRequest{
		Parent:    runParent(h),
		ServiceId: "unsupported-svc",
		Service: &runpb.Service{
			Template: &runpb.RevisionTemplate{
				NodeSelector: &runpb.NodeSelector{Accelerator: "nvidia-l4"},
				Containers:   []*runpb.Container{{Image: "gcr.io/p/app:v1"}},
			},
		},
	})
	if status.Code(err) != codes.Unimplemented {
		t.Fatalf("nodeSelector = %v, want Unimplemented", status.Code(err))
	}
	if !strings.Contains(err.Error(), "nodeSelector") {
		t.Errorf("error should name the field, got: %v", err)
	}
}

// An untagged image is a mutable target and must be refused.
func TestRunUntaggedImageIsRefused(t *testing.T) {
	h := New(t)
	c := runClient(t, h)
	_, err := c.CreateService(h.Context(), &runpb.CreateServiceRequest{
		Parent:    runParent(h),
		ServiceId: "untagged-svc",
		Service: &runpb.Service{
			Template: &runpb.RevisionTemplate{
				Containers: []*runpb.Container{{Image: "someimage"}},
			},
		},
	})
	if status.Code(err) != codes.InvalidArgument {
		t.Errorf("untagged image = %v, want InvalidArgument", status.Code(err))
	}
}

// TestRunServiceFieldsAreMappedOrRefused (#581): through the official client,
// a startup probe, labels, annotations, a description and a working
// directory reach Knative and read back as set, with an etag, create time and
// uid; ingress other than ALL is UNIMPLEMENTED naming it; validate_only
// creates and deletes nothing; a stale etag on delete is ABORTED.
func TestRunServiceFieldsAreMappedOrRefused(t *testing.T) {
	h := New(t)
	c := runClient(t, h)
	ctx := runWait(t)
	id := "compat-fields"
	name := runParent(h) + "/services/" + id
	service := func() *runpb.Service {
		return &runpb.Service{
			Description: "mapped fields",
			Labels:      map[string]string{"team": "compat"},
			Annotations: map[string]string{"example.com/owner": "ci"},
			Template: &runpb.RevisionTemplate{
				Labels: map[string]string{"rev": "one"},
				Containers: []*runpb.Container{{
					Image:      sampleImage,
					WorkingDir: "/",
					StartupProbe: &runpb.Probe{PeriodSeconds: 2, FailureThreshold: 30,
						ProbeType: &runpb.Probe_HttpGet{HttpGet: &runpb.HTTPGetAction{Path: "/"}}},
				}},
			},
		}
	}

	internal := service()
	internal.Ingress = runpb.IngressTraffic_INGRESS_TRAFFIC_INTERNAL_ONLY
	if _, err := c.CreateService(ctx, &runpb.CreateServiceRequest{Parent: runParent(h), ServiceId: id, Service: internal}); status.Code(err) != codes.Unimplemented || !strings.Contains(err.Error(), "ingress") {
		t.Fatalf("CreateService with internal-only ingress = %v; want Unimplemented naming ingress", err)
	}

	op, err := c.CreateService(ctx, &runpb.CreateServiceRequest{Parent: runParent(h), ServiceId: id, Service: service(), ValidateOnly: true})
	if err != nil {
		t.Fatalf("validate-only CreateService: %v", err)
	}
	if !op.Done() {
		t.Error("a validate-only create returned an operation that is not done")
	}
	if _, err := c.GetService(ctx, &runpb.GetServiceRequest{Name: name}); status.Code(err) != codes.NotFound {
		t.Fatalf("after a validate-only create GetService = %v; want NotFound", err)
	}

	op, err = c.CreateService(ctx, &runpb.CreateServiceRequest{Parent: runParent(h), ServiceId: id, Service: service()})
	if err != nil {
		t.Fatalf("CreateService: %v", err)
	}
	t.Cleanup(func() { _, _ = c.DeleteService(h.Context(), &runpb.DeleteServiceRequest{Name: name}) })
	if _, err := waitLRO(ctx, op); err != nil {
		t.Fatalf("waiting for the service: %v", err)
	}
	got, err := c.GetService(ctx, &runpb.GetServiceRequest{Name: name})
	if err != nil {
		t.Fatal(err)
	}
	if got.GetEtag() == "" || got.GetUid() == "" || got.GetCreateTime() == nil {
		t.Errorf("etag %q uid %q create_time %v; want all set", got.GetEtag(), got.GetUid(), got.GetCreateTime())
	}
	if got.GetDescription() != "mapped fields" || got.GetLabels()["team"] != "compat" || got.GetAnnotations()["example.com/owner"] != "ci" ||
		got.GetTemplate().GetLabels()["rev"] != "one" {
		t.Errorf("metadata read back as %q %v %v %v", got.GetDescription(), got.GetLabels(), got.GetAnnotations(), got.GetTemplate().GetLabels())
	}
	ctr := got.GetTemplate().GetContainers()[0]
	if ctr.GetWorkingDir() != "/" || ctr.GetStartupProbe().GetHttpGet().GetPath() != "/" || ctr.GetStartupProbe().GetFailureThreshold() != 30 {
		t.Errorf("container read back as %v", ctr)
	}
	// On the Knative object itself, not only in the adapter's answer.
	if ksvc, err := kubectlGet(t, "ksvc", id); err != nil {
		t.Error(err)
	} else if !strings.Contains(ksvc, "startupProbe:") || !strings.Contains(ksvc, "failureThreshold: 30") {
		t.Errorf("the Knative Service has no startup probe:\n%s", ksvc)
	}

	if _, err := c.DeleteService(ctx, &runpb.DeleteServiceRequest{Name: name, ValidateOnly: true}); err != nil {
		t.Fatalf("validate-only DeleteService: %v", err)
	}
	if _, err := c.GetService(ctx, &runpb.GetServiceRequest{Name: name}); err != nil {
		t.Errorf("after a validate-only delete GetService = %v; want the service", err)
	}
	if _, err := c.DeleteService(ctx, &runpb.DeleteServiceRequest{Name: name, Etag: `"stale"`}); status.Code(err) != codes.Aborted {
		t.Errorf("DeleteService with a stale etag = %v; want Aborted", err)
	}
}
