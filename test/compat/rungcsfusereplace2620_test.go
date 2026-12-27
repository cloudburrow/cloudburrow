//go:build compat

package compat

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"

	run "cloud.google.com/go/run/apiv2"
	runpb "cloud.google.com/go/run/apiv2/runpb"
)

// TestRunCloudStorageMounterOfAnOlderVersionIsReplaced2620 (#2620), with
// the official run/apiv2 WorkerPoolsClient and Storage client: a Cloud
// Storage FUSE mounter's pod outlives the CloudBurrow version that made it
// (the cluster is kept across a stop), and one made before #2620 runs
// gcsfuse with Google's Cloud Trace exporter, which finds the project at
// the instance's metadata server and dials cloudtrace.googleapis.com. A
// worker pool runs on such a pod; writing another workload that mounts the
// bucket replaces it with the current spec (the relay's exporter, in the
// project), and the running pool, its pod started again by its controller
// on the new mount, keeps writing through it, nothing it wrote lost.
// Behind the kind nodes' egress block no node looked up or dialed Google's
// Cloud Trace meanwhile.
//
// The older pod is the one CloudBurrow rendered before #2620, but sealed:
// its host aliases send Google's Cloud Trace names to 127.0.0.1, so this
// test itself never makes the traffic it guards against. Its spec version
// (none) is what the replacement goes by.
// covers: google.cloud.run.v2.WorkerPools/CreateWorkerPool
func TestRunCloudStorageMounterOfAnOlderVersionIsReplaced2620(t *testing.T) {
	h := New(t)
	shardEndpoint(h, "CLOUDBURROW_TEST_RUN_STORAGE", EnvStorage)
	h.Endpoint(EnvRun)
	kc := strings.TrimSpace(os.Getenv(envKubeconfig))
	cluster := strings.TrimSpace(os.Getenv("CLOUDBURROW_TEST_CLUSTER"))
	if kc == "" || cluster == "" {
		t.Skipf("%s and CLOUDBURROW_TEST_CLUSTER name the instance's cluster; unset", envKubeconfig)
	}
	since := time.Now().Unix()
	sc := storageClient(t, h)
	c, err := run.NewWorkerPoolsClient(h.Context(), runClientOptions(h)...)
	if err != nil {
		t.Fatalf("run.NewWorkerPoolsClient: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })
	ctx, cancel := context.WithTimeout(context.Background(), 7*time.Minute)
	defer cancel()
	kubectl := func(stdin string, args ...string) (string, error) {
		cmd := exec.CommandContext(ctx, "kubectl", append([]string{"--kubeconfig", kc}, args...)...)
		if stdin != "" {
			cmd.Stdin = strings.NewReader(stdin)
		}
		out, err := cmd.CombinedOutput()
		return strings.TrimSpace(string(out)), err
	}

	bucket := fuseBucket(t, h, sc, "compat-fuse-old")
	if err := writeObject(h, sc, bucket, "in.txt", "kept"); err != nil {
		t.Fatalf("write object: %v", err)
	}
	vol := gcsVolume("data", bucket, false, "trace-sampling-ratio=1")
	pool := func(id string, script string) {
		t.Helper()
		name := runParent(h) + "/workerPools/" + id
		t.Cleanup(func() {
			dctx, dcancel := context.WithTimeout(context.Background(), 2*time.Minute)
			defer dcancel()
			if op, err := c.DeleteWorkerPool(dctx, &runpb.DeleteWorkerPoolRequest{Name: name}); err == nil {
				_, _ = op.Wait(dctx)
			}
		})
		one := int32(1)
		op, err := c.CreateWorkerPool(ctx, &runpb.CreateWorkerPoolRequest{Parent: runParent(h), WorkerPoolId: id,
			WorkerPool: &runpb.WorkerPool{
				Template: &runpb.WorkerPoolRevisionTemplate{
					Volumes: []*runpb.Volume{vol},
					Containers: []*runpb.Container{{Image: jobImage, Command: []string{"sh", "-c"}, Args: []string{script},
						VolumeMounts: []*runpb.VolumeMount{{Name: "data", MountPath: "/mnt/data"}}}}},
				Scaling: &runpb.WorkerPoolScaling{ManualInstanceCount: &one}}})
		if err != nil {
			t.Fatalf("CreateWorkerPool(%s): %v", id, err)
		}
		if _, err := op.Wait(ctx); err != nil {
			t.Fatalf("waiting for the worker pool %s: %v", id, err)
		}
	}
	// The pool beats: a counter, written afresh to the bucket every second
	// through its mount, and a line appended to a log.
	pool("compat-fuse-old", `i=0; while :; do i=$((i+1)); echo $i > /mnt/data/beat.txt; echo "beat $i" >> /mnt/data/log.txt; sleep 1; done`)
	beat := func() int {
		got, err := fuseObject(ctx, sc, bucket, "beat.txt")
		if err != nil {
			return 0
		}
		n, _ := strconv.Atoi(strings.TrimSpace(got))
		return n
	}
	beats := func(what string, after int) int {
		t.Helper()
		for deadline := time.Now().Add(90 * time.Second); time.Now().Before(deadline); time.Sleep(time.Second) {
			if n := beat(); n > after+1 {
				return n
			}
		}
		t.Fatalf("%s: the pool's beat did not pass %d through its mount", what, after)
		return 0
	}
	beats("on the current mounter", 0)

	// The pool's pod, as its controller runs it: restarted by the
	// hand-off, its mount being the old one's.
	poolPod := func() (ns, name string) {
		out, err := kubectl("", "get", "pods", "-A", "-o", "jsonpath={range .items[*]}{.metadata.namespace} {.metadata.name} {.metadata.deletionTimestamp}{\"\\n\"}{end}")
		if err != nil {
			t.Fatalf("list pods: %v: %s", err, out)
		}
		for _, l := range strings.Split(out, "\n") {
			if f := strings.Fields(l); len(f) == 2 && strings.Contains(f[1], "compat-fuse-old-") && !strings.Contains(f[1], "compat-fuse-old2") {
				ns, name = f[0], f[1]
			}
		}
		if name == "" {
			t.Fatal("the worker pool's pod is not in the cluster")
		}
		return ns, name
	}
	ns, first := poolPod()

	// The mounter becomes the older version's.
	raw, err := kubectl("", "get", "pods", "-n", ns, "-l", "cloudburrow.dev/gcsfuse", "-o", "json")
	if err != nil {
		t.Fatalf("read the mounter: %v: %s", err, raw)
	}
	var list struct {
		Items []map[string]any `json:"items"`
	}
	if err := json.Unmarshal([]byte(raw), &list); err != nil {
		t.Fatalf("the mounters: %v", err)
	}
	// This bucket's mounter: another test's may still be being collected.
	var mine []map[string]any
	for _, it := range list.Items {
		if ann, _ := it["metadata"].(map[string]any)["annotations"].(map[string]any); ann["cloudburrow.dev/gcs-bucket"] == bucket {
			mine = append(mine, it)
		}
	}
	if len(mine) != 1 {
		t.Fatalf("the mounters of %s: %d pods of %d; want 1", bucket, len(mine), len(list.Items))
	}
	mounter := mine[0]["metadata"].(map[string]any)["name"].(string)
	old, err := olderMounter2620(mine[0], h.Project())
	if err != nil {
		t.Fatal(err)
	}
	if out, err := kubectl("", "delete", "pod", "-n", ns, mounter, "--wait=true", "--timeout=2m"); err != nil {
		t.Fatalf("delete the mounter: %v: %s", err, out)
	}
	// What a restarted node would have done: its dead mount gone.
	if out, err := exec.CommandContext(ctx, "docker", "exec", cluster+"-control-plane", "umount", "-l",
		"/var/lib/cloudburrow/gcsfuse/"+mounter).CombinedOutput(); err != nil {
		t.Fatalf("unmount the node's dead mount: %v: %s", err, out)
	}
	if out, err := kubectl(old, "apply", "-f", "-"); err != nil {
		t.Fatalf("apply the older mounter: %v: %s", err, out)
	}
	// As a restarted node starts it again: on the older mounter's mount.
	if out, err := kubectl("", "delete", "pod", "-n", ns, first, "--wait=true", "--timeout=2m"); err != nil {
		t.Fatalf("restart the pool's pod: %v: %s", err, out)
	}
	n := beats("on the older mounter", beat())
	_, onOld := poolPod()
	if spec, _ := kubectl("", "get", "pod", "-n", ns, mounter, "-o", "jsonpath={.metadata.labels.cloudburrow\\.dev/gcsfuse-spec}"); spec != "" {
		t.Fatalf("the older mounter has spec version %q", spec)
	}

	// Another workload that mounts the bucket is written: the older
	// mounter is replaced.
	pool("compat-fuse-old2", "exec sleep 3600")
	got, err := kubectl("", "get", "pod", "-n", ns, mounter, "-o",
		"jsonpath={.metadata.labels.cloudburrow\\.dev/gcsfuse-spec} {.metadata.annotations.cloudburrow\\.dev/gcs-project} {.spec.hostAliases[0].ip} {.spec.containers[0].args}")
	if err != nil {
		t.Fatalf("read the replacement: %v: %s", err, got)
	}
	f := strings.Fields(got)
	if len(f) < 3 || f[0] != gcsFuseSpecCompat || f[1] != h.Project() || f[2] == "127.0.0.1" || !strings.Contains(got, "--trace-project-id="+h.Project()) {
		t.Errorf("the mounter after the write = %s; want spec %s, in %s, the relay's exporter", got, gcsFuseSpecCompat, h.Project())
	}
	// The pool, started again by its controller, beats on through the new
	// mount.
	n = beats("after the hand-off", n)
	if _, now := poolPod(); now == onOld {
		t.Errorf("the pool's pod %s, on the older mounter's mount, was not restarted", now)
	}
	if got, err := fuseObject(ctx, sc, bucket, "in.txt"); err != nil || got != "kept" {
		t.Errorf("in.txt = %q, %v; want the bucket's object kept", got, err)
	}
	// What the pool appended before the hand-off is in the bucket.
	if got, err := fuseObject(ctx, sc, bucket, "log.txt"); err != nil || !strings.Contains(got, "beat 1\nbeat 2\n") {
		t.Errorf("log.txt = %q, %v; want the pool's lines from before the hand-off", firstN(strings.Split(got, "\n"), 4), err)
	}
	t.Logf("the pool's beat reached %d through the replaced mounter", n)
	noCloudTraceEgress(t, since)
}

// olderMounter2620 is pod, a current mounter, as CloudBurrow rendered it
// before #2620: no spec version, no project, relay or stdout exporter
// flags, Google's Cloud Trace exporter by default; sealed, its host
// aliases sending Google's Cloud Trace names to 127.0.0.1.
func olderMounter2620(pod map[string]any, project string) (string, error) {
	md := pod["metadata"].(map[string]any)
	labels := md["labels"].(map[string]any)
	delete(labels, "cloudburrow.dev/gcsfuse-spec")
	// Its account's annotation and the metadata server's alias stay: a
	// mounter reads the bucket as its workload's service account (#3413),
	// and one with neither gets no token, whatever its spec version.
	ann := map[string]any{}
	for _, k := range []string{"cloudburrow.dev/gcs-bucket", "cloudburrow.dev/gcs-service-account"} {
		if v, ok := md["annotations"].(map[string]any)[k]; ok {
			ann[k] = v
		}
	}
	md["annotations"] = ann
	for _, k := range []string{"uid", "resourceVersion", "creationTimestamp", "managedFields", "generation"} {
		delete(md, k)
	}
	delete(pod, "status")
	spec := pod["spec"].(map[string]any)
	aliases := []any{map[string]any{"ip": "127.0.0.1",
		"hostnames": []any{"cloudtrace.googleapis.com", "telemetry.googleapis.com"}}}
	if was, _ := spec["hostAliases"].([]any); was != nil {
		for _, a := range was {
			if a.(map[string]any)["ip"] == "169.254.169.254" {
				aliases = append(aliases, a)
			}
		}
	}
	spec["hostAliases"] = aliases
	var vols []any
	for _, v := range spec["volumes"].([]any) {
		if v.(map[string]any)["name"] != "trace-ca" {
			vols = append(vols, v)
		}
	}
	spec["volumes"] = vols
	for _, ci := range spec["containers"].([]any) {
		c := ci.(map[string]any)
		var args []any
		for _, a := range c["args"].([]any) {
			if s := a.(string); s != "--trace-project-id="+project && !strings.HasPrefix(s, "--trace-exporters") {
				args = append(args, a)
			}
		}
		c["args"] = args
		var env []any
		for _, e := range c["env"].([]any) {
			if e.(map[string]any)["name"] != "SSL_CERT_FILE" {
				env = append(env, e)
			}
		}
		c["env"] = env
		var mounts []any
		for _, m := range c["volumeMounts"].([]any) {
			if name := m.(map[string]any)["name"]; name != "trace-ca" && !strings.HasPrefix(name.(string), "kube-api-access") {
				mounts = append(mounts, m)
			}
		}
		c["volumeMounts"] = mounts
	}
	delete(spec, "nodeName")
	// No older version's mounter waited for the metadata server (#3452).
	delete(spec, "initContainers")
	var keep []any
	for _, v := range vols {
		if !strings.HasPrefix(v.(map[string]any)["name"].(string), "kube-api-access") {
			keep = append(keep, v)
		}
	}
	spec["volumes"] = keep
	b, err := json.Marshal(pod)
	return string(b), err
}
