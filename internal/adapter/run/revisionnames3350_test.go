package run

import (
	"context"
	"encoding/json"
	"regexp"
	"strings"
	"testing"
	"time"

	runpb "cloud.google.com/go/run/apiv2/runpb"

	"github.com/cloudburrow/cloudburrow/internal/k8s"
)

// fullRevisionRE is a Cloud Run v2 revision resource name.
var fullRevisionRE = regexp.MustCompile(`^projects/[^/]+/locations/[^/]+/services/[^/]+/revisions/[^/]+$`)

// settleKsvc gives a fake Knative Service the status Knative reports once
// its revision krev is ready and serving all traffic.
func settleKsvc(t *testing.T, store *ksvcStore, kname, krev string) {
	t.Helper()
	store.mu.Lock()
	defer store.mu.Unlock()
	var obj map[string]any
	if err := json.Unmarshal([]byte(store.applied[kname]), &obj); err != nil {
		t.Fatalf("Knative Service %s: %v", kname, err)
	}
	meta, _ := obj["metadata"].(map[string]any)
	obj["status"] = map[string]any{
		"observedGeneration": meta["generation"], "url": "http://" + kname + ".default.example.com",
		"latestReadyRevisionName": krev, "latestCreatedRevisionName": krev,
		"conditions": []any{map[string]any{"type": "Ready", "status": "True"}},
		"traffic":    []any{map[string]any{"revisionName": krev, "percent": 100, "latestRevision": true}},
	}
	b, err := json.Marshal(obj)
	if err != nil {
		t.Fatal(err)
	}
	store.applied[kname] = string(b)
}

// TestServiceLatestRevisionsAreFullNames (#3350): a v2 Service's
// latest_ready_revision and latest_created_revision are full revision
// names, projects/{p}/locations/{l}/services/{s}/revisions/{r}, as Google
// returns them, on GetService, ListServices and UpdateService's result;
// traffic statuses keep naming the revision by its ID; the v1 API keeps
// Knative's bare latestReadyRevisionName.
func TestServiceLatestRevisionsAreFullNames(t *testing.T) {
	ctx := context.Background()
	store := &ksvcStore{applied: map[string]string{}}
	s := NewServer(&Knative{Kube: k8s.NewWith(store, "k", "", "default")}, "inst", time.Second)
	const parent = "projects/proj-a/locations/us-central1"
	name := parent + "/services/x"
	tmpl := &runpb.RevisionTemplate{Containers: []*runpb.Container{{Image: "example.com/app:v1"}}}
	if _, err := s.CreateService(ctx, &runpb.CreateServiceRequest{Parent: parent, ServiceId: "x",
		Service: &runpb.Service{Template: tmpl}}); err != nil {
		t.Fatalf("CreateService: %v", err)
	}
	kname := serviceKName(name)
	settleKsvc(t, store, kname, kname+"-00001")
	wantID := RevisionID(name, kname, kname+"-00001")
	if !strings.HasPrefix(wantID, "x-00001-") {
		t.Fatalf("revision ID = %q, want x-00001-<suffix>", wantID)
	}
	want := name + "/revisions/" + wantID

	check := func(how string, svc *runpb.Service) {
		t.Helper()
		if svc.GetLatestReadyRevision() != want || svc.GetLatestCreatedRevision() != want {
			t.Errorf("%s: latest ready %q, latest created %q; want %q", how,
				svc.GetLatestReadyRevision(), svc.GetLatestCreatedRevision(), want)
		}
		if !fullRevisionRE.MatchString(svc.GetLatestReadyRevision()) {
			t.Errorf("%s: latest ready revision %q is not a full revision name", how, svc.GetLatestReadyRevision())
		}
		st := svc.GetTrafficStatuses()
		if len(st) != 1 || st[0].GetRevision() != wantID {
			t.Errorf("%s: traffic statuses = %v; want the revision ID %q", how, st, wantID)
		}
	}

	got, err := s.GetService(ctx, &runpb.GetServiceRequest{Name: name})
	if err != nil {
		t.Fatalf("GetService: %v", err)
	}
	check("GetService", got)
	list, err := s.ListServices(ctx, &runpb.ListServicesRequest{Parent: parent})
	if err != nil || len(list.GetServices()) != 1 {
		t.Fatalf("ListServices = %v, %v", list, err)
	}
	check("ListServices", list.GetServices()[0])

	// The v1 (Knative) API names revisions by their ID.
	k, err := s.kn.Get(ctx, kname)
	if err != nil {
		t.Fatal(err)
	}
	v1 := toV1Service(got, k)
	if v1.Status.LatestReadyRevisionName != wantID || v1.Status.LatestCreatedRevisionName != wantID {
		t.Errorf("v1 status names %q, %q; want the revision ID %q",
			v1.Status.LatestReadyRevisionName, v1.Status.LatestCreatedRevisionName, wantID)
	}
	if c := toV1Configuration(got, k); c.Status.LatestReadyRevisionName != wantID || c.Status.LatestCreatedRevisionName != wantID {
		t.Errorf("v1 configuration names %q, %q; want %q", c.Status.LatestReadyRevisionName, c.Status.LatestCreatedRevisionName, wantID)
	}
}

// TestFromKnativeRevisionNames3350: no revision yet reads back empty, not
// a name ending in "/revisions/"; a service an older version created under
// its ID alone gets full names too.
func TestFromKnativeRevisionNames3350(t *testing.T) {
	var k ksvc
	k.Metadata.Name = "hello"
	if svc := FromKnative(k, "projects/p/locations/us-central1"); svc.GetLatestReadyRevision() != "" || svc.GetLatestCreatedRevision() != "" {
		t.Errorf("no revision: latest ready %q, latest created %q; want empty", svc.GetLatestReadyRevision(), svc.GetLatestCreatedRevision())
	}
	k.Status.LatestCreatedRevisionName = "hello-00002"
	k.Status.LatestReadyRevisionName = "hello-00001"
	svc := FromKnative(k, "projects/p/locations/us-central1")
	const base = "projects/p/locations/us-central1/services/hello/revisions/"
	if svc.GetLatestReadyRevision() != base+"hello-00001" || svc.GetLatestCreatedRevision() != base+"hello-00002" {
		t.Errorf("latest ready %q, latest created %q; want %s{hello-00001,hello-00002}",
			svc.GetLatestReadyRevision(), svc.GetLatestCreatedRevision(), base)
	}
}

// TestGetRevisionOfLatestReadyRevision (#3350, the TestRunServiceFromLocalImage3297
// failure): the service's latest_ready_revision is a name GetRevision accepts.
func TestGetRevisionOfLatestReadyRevision(t *testing.T) {
	r := &scriptedRunner{answers: map[string]string{
		"get ksvc hello":           svcJSON,
		"get revision hello-00002": revJSON("hello-00002", "2", "True"),
	}}
	s := NewServer(&Knative{Kube: k8s.NewWith(r, "k", "", "default")}, "inst", time.Second)
	ctx := context.Background()
	svc, err := s.GetService(ctx, &runpb.GetServiceRequest{Name: svcParent})
	if err != nil {
		t.Fatalf("GetService: %v", err)
	}
	if svc.GetLatestReadyRevision() != svcParent+"/revisions/hello-00002" {
		t.Fatalf("latest ready revision = %q", svc.GetLatestReadyRevision())
	}
	rev, err := s.Revisions().GetRevision(ctx, &runpb.GetRevisionRequest{Name: svc.GetLatestReadyRevision()})
	if err != nil || rev.GetName() != svc.GetLatestReadyRevision() {
		t.Errorf("GetRevision(%s) = %v, %v", svc.GetLatestReadyRevision(), rev.GetName(), err)
	}
}
