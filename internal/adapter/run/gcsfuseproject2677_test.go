package run

import (
	"strings"
	"testing"

	runpb "cloud.google.com/go/run/apiv2/runpb"
	"google.golang.org/protobuf/encoding/protojson"
)

// Two projects' workloads that mount the same bucket with the same options
// get a Cloud Storage FUSE mounter each, its own node directory and claim,
// and its gcsfuse's spans in its own project, as each Cloud Run instance
// runs its own gcsfuse on Google Cloud (#2677). Before the fix they shared
// one pod, whose spans went to whichever project made it.
func TestEachProjectHasItsOwnGCSFuseMounter2677(t *testing.T) {
	t.Parallel()
	vol := func() *runpb.Volume {
		return &runpb.Volume{Name: "data", VolumeType: &runpb.Volume_Gcs{Gcs: &runpb.GCSVolumeSource{
			Bucket: "shared", MountOptions: []string{"trace-sampling-ratio=1"}}}}
	}
	type rendered struct{ name, service, pod string }
	var got []rendered
	for _, project := range []string{"proj-a", "proj-b"} {
		s := &runpb.Service{Name: "projects/" + project + "/locations/us-central1/services/app",
			Template: &runpb.RevisionTemplate{Volumes: []*runpb.Volume{vol()},
				Containers: []*runpb.Container{{Image: "gcr.io/p/app:v1",
					VolumeMounts: []*runpb.VolumeMount{{Name: "data", MountPath: "/mnt/data"}}}}}}
		m, err := ToKnative(s, "cloudburrow", "test", nil)
		if err != nil {
			t.Fatal(err)
		}
		pod, err := gcsFusePod("cloudburrow", "test", "http://s:1", project, "", vol().GetGcs(), testRelay)
		if err != nil {
			t.Fatal(err)
		}
		got = append(got, rendered{gcsMountName(project, "", vol().GetGcs()), m, pod})
	}
	a, b := got[0], got[1]
	if a.name == b.name {
		t.Fatalf("proj-a's and proj-b's mounts of one bucket share the mounter %s", a.name)
	}
	for i, r := range got {
		project, other := []string{"proj-a", "proj-b"}[i], got[1-i]
		for _, want := range []string{
			"claimName: " + r.name + "\n",
			"path: " + GCSFuseHostRoot + "/" + r.name + "\n",
		} {
			if !strings.Contains(r.service, want) {
				t.Errorf("%s's service lacks %q", project, want)
			}
		}
		if strings.Contains(r.service, other.name) {
			t.Errorf("%s's service names the other project's mounter %s", project, other.name)
		}
		for _, want := range []string{"name: " + r.name + "\n", `"--trace-project-id=` + project + `"`,
			annGCSProject + `: "` + project + `"`} {
			if !strings.Contains(r.pod, want) {
				t.Errorf("%s's mounter lacks %q:\n%s", project, want, r.pod)
			}
		}
	}

	// A stored job keeps its own project's mounter, never the other's.
	raw, err := protojson.Marshal(&runpb.Job{Name: "projects/proj-b/locations/l/jobs/j",
		Template: &runpb.ExecutionTemplate{Template: &runpb.TaskTemplate{Volumes: []*runpb.Volume{vol()}}}})
	if err != nil {
		t.Fatal(err)
	}
	refs := map[string]bool{}
	specVolumeRefs(string(raw), refs)
	if !refs[refMount+b.name] || refs[refMount+a.name] {
		t.Errorf("proj-b's stored job uses %v; want proj-b's mounter %s alone", refs, b.name)
	}
}
