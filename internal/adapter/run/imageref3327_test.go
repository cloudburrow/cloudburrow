package run

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	runpb "cloud.google.com/go/run/apiv2/runpb"
	runv1 "google.golang.org/api/run/v1"

	"github.com/cloudburrow/cloudburrow/internal/k8s"
)

// #3327: Cloud Run's API reports a container's image exactly as the client
// sent it (v2 Container.image; v1 spec.containers[].image), whatever the
// cluster runs it as. A service created with a bare local name, an
// Artifact Registry URI (tagged or not), another registry's reference, an
// explicit dev.local name, a digest, or an image SubmitBuild built reads
// back on Get and List as sent, while the Knative side still runs the
// localised reference; and an update that sends back what Get returned
// renders the same template (a Terraform plan with no diff).
func TestServiceImageIsTheCallersReference3327(t *testing.T) {
	ctx := context.Background()
	store := &ksvcStore{applied: map[string]string{}}
	s := NewServer(&Knative{Kube: k8s.NewWith(store, "k", "", "default")}, "inst", time.Minute)

	// The build path: SubmitBuild loads the image as dev.local/<uri>.
	b := &fakeBuilder{got: make(chan BuildSpec, 1)}
	bs := s.Builds(fakeFetcher{objects: map[string]string{"b/src.tgz": "archive"}}, b)
	const built = "us-central1-docker.pkg.dev/proj-3327/cloud-run-source-deploy/built3327:v1"
	resp, err := bs.SubmitBuild(ctx, submit(built))
	if err != nil {
		t.Fatalf("SubmitBuild: %v", err)
	}
	<-b.got
	waitOp(t, s, resp.GetBuildOperation().GetName())

	digest := "@sha256:" + strings.Repeat("c", 64)
	for i, tc := range []struct{ image, runs string }{
		{"myapp:v1", "dev.local/myapp:v1"},
		{"myapp" + digest, "dev.local/myapp" + digest},
		{"team/myapp:v2", "dev.local/team/myapp:v2"},
		{"us-central1-docker.pkg.dev/proj-3327/repo/app:v1", "us-central1-docker.pkg.dev/proj-3327/repo/app:v1"},
		{"us-central1-docker.pkg.dev/proj-3327/repo/app", "us-central1-docker.pkg.dev/proj-3327/repo/app:latest"},
		{"gcr.io/proj-3327/app:v1", "gcr.io/proj-3327/app:v1"},
		{"dev.local/explicit:v1", "dev.local/explicit:v1"},
		{built, "dev.local/" + built},
	} {
		t.Run(tc.image, func(t *testing.T) {
			id := fmt.Sprintf("svc%d", i)
			name := parent + "/services/" + id
			op, err := s.CreateService(ctx, &runpb.CreateServiceRequest{Parent: parent, ServiceId: id, Service: service3297(tc.image)})
			if err != nil || op.GetError() != nil {
				t.Fatalf("CreateService: %v %v", err, op.GetError())
			}
			kname := serviceKName(name)
			running, ann := ksvcTemplate(t, store, kname)
			if running != tc.runs {
				t.Errorf("Knative runs %q; want %q", running, tc.runs)
			}
			got, err := s.GetService(ctx, &runpb.GetServiceRequest{Name: name})
			if err != nil {
				t.Fatalf("GetService: %v", err)
			}
			if im := got.GetTemplate().GetContainers()[0].GetImage(); im != tc.image {
				t.Errorf("GetService image = %q; want %q, as sent", im, tc.image)
			}
			list, err := s.ListServices(ctx, &runpb.ListServicesRequest{Parent: parent})
			if err != nil {
				t.Fatalf("ListServices: %v", err)
			}
			for _, l := range list.GetServices() {
				if l.GetName() == name {
					if im := l.GetTemplate().GetContainers()[0].GetImage(); im != tc.image {
						t.Errorf("ListServices image = %q; want %q", im, tc.image)
					}
				}
			}
			// The revision Knative cuts carries the template's annotations.
			kr := krev{}
			kr.Metadata.Name = kname + "-00001"
			kr.Metadata.Annotations = ann
			kr.Spec.Containers = append(kr.Spec.Containers, struct {
				Name  string `json:"name"`
				Image string `json:"image"`
				Env   []struct {
					Name  string `json:"name"`
					Value string `json:"value"`
				} `json:"env"`
				Ports []struct {
					ContainerPort int `json:"containerPort"`
				} `json:"ports"`
			}{Image: running})
			rev := FromKnativeRevision(kr, name)
			if im := rev.GetContainers()[0].GetImage(); im != tc.image {
				t.Errorf("revision image = %q; want %q", im, tc.image)
			}
			if v1 := toV1Revision(rev, kr); v1.Spec.Containers[0].Image != tc.image {
				t.Errorf("v1 revision image = %q; want %q", v1.Spec.Containers[0].Image, tc.image)
			}

			// Sending back what Get returned changes nothing Knative runs.
			upd, err := s.UpdateService(ctx, &runpb.UpdateServiceRequest{Service: got})
			if err != nil || upd.GetError() != nil {
				t.Fatalf("UpdateService: %v %v", err, upd.GetError())
			}
			again, annAgain := ksvcTemplate(t, store, kname)
			if again != running || fmt.Sprint(annAgain) != fmt.Sprint(ann) {
				t.Errorf("an update with the same image re-rendered %q %v; was %q %v", again, annAgain, running, ann)
			}
			after, err := s.GetService(ctx, &runpb.GetServiceRequest{Name: name})
			if err != nil {
				t.Fatalf("GetService: %v", err)
			}
			if im := after.GetTemplate().GetContainers()[0].GetImage(); im != tc.image {
				t.Errorf("after update image = %q; want %q", im, tc.image)
			}
		})
	}
}

// ksvcTemplate is the first container's image and the template's
// annotations of the Knative Service the fake cluster holds.
func ksvcTemplate(t *testing.T, store *ksvcStore, kname string) (string, map[string]string) {
	t.Helper()
	store.mu.Lock()
	raw := store.applied[kname]
	store.mu.Unlock()
	var k ksvc
	if err := json.Unmarshal([]byte(raw), &k); err != nil {
		t.Fatalf("Knative Service %s: %v", kname, err)
	}
	if len(k.Spec.Template.Spec.Containers) == 0 {
		t.Fatalf("Knative Service %s has no containers", kname)
	}
	return k.Spec.Template.Spec.Containers[0].Image, k.Spec.Template.Metadata.Annotations
}

// A Knative object written before every rewrite was recorded keeps its
// build fallback; one with a record is read from it alone, so an image
// the caller deployed as dev.local/... reads back as that.
func TestDeployedImage3327(t *testing.T) {
	const uri = "us-central1-docker.pkg.dev/p/cloud-run-source-deploy/deployed3327:latest"
	localBuilds.record(uri, "dev.local/"+uri)
	rec := map[string]string{annBuiltImages: `{"dev.local/myapp:v1":"myapp:v1"}`}
	for _, tc := range []struct {
		ann         map[string]string
		image, want string
	}{
		{rec, "dev.local/myapp:v1", "myapp:v1"},
		{rec, "gcr.io/p/app:v1", "gcr.io/p/app:v1"},
		{rec, "dev.local/" + uri, "dev.local/" + uri}, // deployed as dev.local/...
		{nil, "dev.local/" + uri, uri},                // rendered before the record
		{nil, "dev.local/myapp:v1", "dev.local/myapp:v1"},
	} {
		if got := DeployedImage(tc.ann, tc.image); got != tc.want {
			t.Errorf("DeployedImage(%v, %q) = %q; want %q", tc.ann, tc.image, got, tc.want)
		}
	}
}

// The v1 API (gcloud, the Knative-shaped surface) reads the service and its
// revisions with the reference deployed; the digest Knative resolved is
// the revision's output-only imageDigest, in the caller's repository.
func TestV1ImageIsTheCallersReference3327(t *testing.T) {
	sha := "sha256:" + strings.Repeat("d", 64)
	ann := `"annotations":{"cloudburrow.dev/built-images":"{\"dev.local/myapp:v1\":\"myapp:v1\"}"}`
	svc := `{"metadata":{"name":"hello","uid":"u1","resourceVersion":"7","generation":1,
	  "labels":{"cloudburrow.dev/owned":"true"},
	  "annotations":{"cloudburrow.dev/cloud-run-name":"projects/demo-project/locations/us-central1/services/hello"}},
	 "spec":{"template":{"metadata":{` + ann + `},"spec":{"containers":[{"image":"dev.local/myapp:v1"},{"name":"side","image":"gcr.io/p/side:v1"}]}}},
	 "status":{"latestReadyRevisionName":"hello-00001","latestCreatedRevisionName":"hello-00001"}}`
	rev := `{"metadata":{"name":"hello-00001","uid":"r1","creationTimestamp":"2026-12-21T10:00:00Z","generation":1,` + ann + `,
	  "labels":{"serving.knative.dev/service":"hello","serving.knative.dev/configurationGeneration":"1"}},
	 "spec":{"containers":[{"image":"dev.local/myapp:v1"},{"name":"side","image":"gcr.io/p/side:v1"}]},
	 "status":{"containerStatuses":[{"name":"user-container","imageDigest":"dev.local/myapp:v1"},{"name":"side","imageDigest":"gcr.io/p/side@` + sha + `"}]}}`
	r := &scriptedRunner{answers: map[string]string{
		"get ksvc hello":           svc,
		"get ksvc -l":              `{"items":[` + svc + `]}`,
		"get revisions -l":         `{"items":[` + rev + `]}`,
		"get revision hello-00001": rev,
	}}
	s := NewServer(&Knative{Kube: k8s.NewWith(r, "k", "", "default")}, "inst", time.Second)
	srv := httptest.NewServer(s.V1Handler(http.NotFoundHandler()))
	t.Cleanup(srv.Close)

	images := func(body map[string]any, path ...string) []string {
		var m any = body
		for _, p := range path {
			m = m.(map[string]any)[p]
		}
		var out []string
		for _, c := range m.(map[string]any)["containers"].([]any) {
			out = append(out, c.(map[string]any)["image"].(string))
		}
		return out
	}
	want := "[myapp:v1 gcr.io/p/side:v1]"
	code, body := call(t, srv, http.MethodGet, "/apis/serving.knative.dev/v1/namespaces/demo-project/services/hello", "")
	if code != 200 || fmt.Sprint(images(body, "spec", "template", "spec")) != want {
		t.Errorf("v1 service = %d %v; want images %s", code, body, want)
	}
	code, body = call(t, srv, http.MethodGet, "/apis/serving.knative.dev/v1/namespaces/demo-project/revisions/hello-00001", "")
	if code != 200 || fmt.Sprint(images(body, "spec")) != want {
		t.Fatalf("v1 revision = %d %v; want images %s", code, body, want)
	}
	raw, _ := json.Marshal(body["status"])
	var st runv1.RevisionStatus
	if err := json.Unmarshal(raw, &st); err != nil {
		t.Fatal(err)
	}
	// The local image Knative did not resolve has no digest to report.
	if st.ImageDigest != "gcr.io/p/side@"+sha || len(st.ContainerStatuses) != 1 ||
		st.ContainerStatuses[0].Name != "side" || st.ContainerStatuses[0].ImageDigest != "gcr.io/p/side@"+sha {
		t.Errorf("v1 revision status digests = %q %v", st.ImageDigest, st.ContainerStatuses)
	}

	// v2 reads the same.
	got, err := s.Revisions().GetRevision(context.Background(), &runpb.GetRevisionRequest{
		Name: "projects/demo-project/locations/us-central1/services/hello/revisions/hello-00001"})
	if err != nil {
		t.Fatalf("GetRevision: %v", err)
	}
	var v2 []string
	for _, c := range got.GetContainers() {
		v2 = append(v2, c.GetImage())
	}
	if fmt.Sprint(v2) != want {
		t.Errorf("v2 revision images = %v; want %s", v2, want)
	}
}

// An image resolved to a digest reports it in the repository the caller
// named, never the cluster's dev.local or registry-mirror reference.
func TestRevisionImageDigest3327(t *testing.T) {
	sha := "@sha256:" + strings.Repeat("e", 64)
	for _, tc := range []struct{ deployed, running, resolved, want string }{
		{"gcr.io/p/app:v1", "gcr.io/p/app:v1", "gcr.io/p/app" + sha, "gcr.io/p/app" + sha},
		{"us-docker.pkg.dev/p/r/app:v1", "localhost:5000/p/r/app" + sha, "", "us-docker.pkg.dev/p/r/app" + sha},
		{"myapp" + sha, "dev.local/myapp" + sha, "dev.local/myapp" + sha, "myapp" + sha},
		{"myapp:v1", "dev.local/myapp:v1", "dev.local/myapp:v1", ""},
		{"host:5000/app:v1", "host:5000/app:v1", "", ""},
	} {
		if got := revisionImageDigest(tc.deployed, tc.running, tc.resolved); got != tc.want {
			t.Errorf("revisionImageDigest(%q, %q, %q) = %q; want %q", tc.deployed, tc.running, tc.resolved, got, tc.want)
		}
	}
}
