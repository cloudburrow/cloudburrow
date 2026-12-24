//go:build compat

package compat

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	lroauto "cloud.google.com/go/longrunning/autogen"
	"cloud.google.com/go/longrunning/autogen/longrunningpb"
	runpb "cloud.google.com/go/run/apiv2/runpb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/cloudburrow/cloudburrow/test/sampleimage"
)

// nfsServerImage is the NFS server Kubernetes' own e2e volume tests run
// (kubernetes/kubernetes test/images/volume/nfs), pinned by digest: kernel
// nfsd in a privileged pod, exporting /exports read-write as the NFSv4
// root, which a client mounts as "/". It is in test/sampleimage's
// workloads group, which CI stores outside the egress block and the block
// imports into the node that asks for it (#2390).
const nfsServerImage = sampleimage.NFSServer

// nfsNamespace holds the test's NFS server, apart from the adapter's objects.
const nfsNamespace = "compat-nfs"

// runNFSServer starts an NFS server in the instance's cluster and returns
// its address, which the node's kubelet mounts: an instance has no
// Filestore, so a Cloud Run NFS volume names any server the node reaches.
func runNFSServer(t *testing.T) (server string, kubectl func(args ...string) (string, error)) {
	t.Helper()
	kubeconfig := strings.TrimSpace(os.Getenv(envKubeconfig))
	if kubeconfig == "" {
		t.Skipf("%s is not set: the NFS server runs in the instance's cluster", envKubeconfig)
	}
	kubectl = func(args ...string) (string, error) {
		raw, err := exec.Command("kubectl", append([]string{"--kubeconfig", kubeconfig, "-n", nfsNamespace}, args...)...).CombinedOutput()
		if err != nil {
			return string(raw), fmt.Errorf("kubectl %s: %w\n%s", strings.Join(args, " "), err, raw)
		}
		return string(raw), nil
	}
	manifest := fmt.Sprintf(`apiVersion: v1
kind: Namespace
metadata:
  name: %[1]s
---
apiVersion: v1
kind: Pod
metadata:
  name: nfs
  namespace: %[1]s
spec:
  containers:
    - name: nfs
      image: %[2]s
      args: ["/exports"]
      securityContext:
        privileged: true
      ports:
        - containerPort: 2049
`, nfsNamespace, nfsServerImage)
	// An earlier test's server namespace, still terminating, would refuse
	// the pod.
	_ = exec.Command("kubectl", "--kubeconfig", kubeconfig, "wait", "--for=delete", "namespace/"+nfsNamespace, "--timeout=180s").Run()
	apply := exec.Command("kubectl", "--kubeconfig", kubeconfig, "apply", "-f", "-")
	apply.Stdin = strings.NewReader(manifest)
	if raw, err := apply.CombinedOutput(); err != nil {
		t.Fatalf("start the NFS server: %v\n%s", err, raw)
	}
	// The server outlives every pod that mounts it: registered first, this
	// cleanup runs after the test's own (which delete its services and
	// jobs), waits for their pods to be gone, and only then deletes the
	// server and waits for it. A pod whose NFS server went first is left
	// with a hard mount nothing answers, and the node with it could not
	// stop: run 4/29's TestConsoleRunNFSVolume (main run 49221467433's
	// retry and Landings 213 and 215) and crossservice 23/36's
	// TestGcloudRunDeployNFSVolume (main run 49268166348) each passed
	// within 30 s of the part's `cloudburrow stop`, whose `docker stop` of
	// the node never saw it exit.
	//
	// A pod still mounting it after the wait has already failed the test;
	// it is then killed, at once and on its node, before the server goes,
	// so a failing run cannot leave the node wedged on a dead mount as
	// #2955's did (cloudburrow-wl223, which only a Docker restart freed).
	var ip string
	t.Cleanup(func() {
		if ip != "" {
			if left := waitNFSClientsGone(t, kubeconfig, ip, 3*time.Minute); len(left) > 0 {
				killNFSClients(t, kubeconfig, ip, left)
			}
		}
		if raw, err := exec.Command("kubectl", "--kubeconfig", kubeconfig, "delete", "namespace", nfsNamespace, "--wait=true", "--timeout=180s").CombinedOutput(); err != nil {
			t.Errorf("deleting the NFS server: %v\n%s", err, raw)
		}
	})
	if _, err := kubectl("wait", "--for=condition=Ready", "pod/nfs", "--timeout=180s"); err != nil {
		t.Fatal(err)
	}
	ip, err := kubectl("get", "pod", "nfs", "-o", "jsonpath={.status.podIP}")
	if err != nil || ip == "" {
		t.Fatalf("NFS server address: %q, %v", ip, err)
	}
	// The server logs "NFS started" once nfsd is serving.
	for deadline := time.Now().Add(time.Minute); ; time.Sleep(2 * time.Second) {
		if out, err := kubectl("logs", "nfs"); err == nil && strings.Contains(out, "NFS started") {
			break
		} else if time.Now().After(deadline) {
			t.Fatalf("nfsd did not start: %s %v", out, err)
		}
	}
	return ip, kubectl
}

// waitNFSClientsGone waits, up to d, until no pod in the cluster that has
// not finished mounts an export of server, inline or through a claim on
// a PersistentVolume of it (a Cloud Run service's, internal/adapter/run's
// nfsClaims), and fails the test if one is still there, which it returns
// (namespace/name).
func waitNFSClientsGone(t *testing.T, kubeconfig, server string, d time.Duration) []string {
	t.Helper()
	get := func(kind string) ([]byte, error) {
		return exec.Command("kubectl", "--kubeconfig", kubeconfig, "get", kind, "-A", "-o", "json").Output()
	}
	var (
		left []string
		err  error
	)
	for deadline := time.Now().Add(d); ; time.Sleep(2 * time.Second) {
		var pvs, pods []byte
		if pvs, err = exec.Command("kubectl", "--kubeconfig", kubeconfig, "get", "pv", "-o", "json").Output(); err == nil {
			if pods, err = get("pods"); err == nil {
				if left, err = nfsClients(pvs, pods, server); err == nil && len(left) == 0 {
					return nil
				}
			}
		}
		if time.Now().After(deadline) {
			t.Errorf("pods still mount the NFS server %s %s after their services and jobs were deleted: %v %v", server, d, left, err)
			return left
		}
	}
}

// killNFSClients is a failed run's last resort, once waitNFSClientsGone
// has failed the test: it deletes each pod of pods (namespace/name) with no
// grace, kills its containers at once on its kind node (the kubelet, mid-way
// through a stop begun with a longer grace, would not), and waits for the
// node to unmount server, so the server can go without leaving a hard mount
// nothing answers. It never touches the demo instance's node.
func killNFSClients(t *testing.T, kubeconfig, server string, pods []string) {
	t.Helper()
	nodes := map[string]bool{}
	for _, nn := range pods {
		ns, name, ok := strings.Cut(nn, "/")
		if !ok {
			continue
		}
		raw, err := nfsCall(false, "kubectl", "--kubeconfig", kubeconfig, "-n", ns, "get", "pod", name,
			"-o", "jsonpath={.spec.nodeName} {.metadata.uid}")
		node, uid, _ := strings.Cut(strings.TrimSpace(string(raw)), " ")
		if out, derr := nfsCall(true, "kubectl", "--kubeconfig", kubeconfig, "-n", ns, "delete", "pod", name,
			"--force", "--grace-period=0", "--wait=false", "--ignore-not-found"); derr != nil {
			t.Logf("force-deleting %s: %v\n%s", nn, derr, out)
		}
		if err != nil || node == "" || uid == "" || !strings.HasPrefix(node, "cloudburrow-") || strings.HasPrefix(node, "cloudburrow-demo-") {
			t.Logf("%s's containers not killed on its node %q: %v", nn, node, err)
			continue
		}
		nodes[node] = true
		if out, err := nfsCall(true, "docker", "exec", node, "sh", "-c",
			`for id in $(crictl ps -q --label "io.kubernetes.pod.uid=$1"); do crictl stop --timeout 0 "$id"; done`,
			"sh", uid); err != nil {
			t.Logf("killing %s's containers on %s: %v\n%s", nn, node, err, out)
		}
	}
	for node := range nodes {
		for deadline := time.Now().Add(2 * time.Minute); ; time.Sleep(2 * time.Second) {
			out, err := nfsCall(false, "docker", "exec", node, "awk", "-v", "s="+server+":", `index($1, s) == 1`, "/proc/mounts")
			if err == nil && strings.TrimSpace(string(out)) == "" {
				break
			}
			if time.Now().After(deadline) {
				t.Errorf("node %s still mounts the NFS server %s after its clients were killed: %s %v", node, server, out, err)
				break
			}
		}
	}
}

// nfsCallTimeout bounds each of killNFSClients' calls: a node wedged on a
// dead mount must not hang the cleanup.
const nfsCallTimeout = 30 * time.Second

// nfsCall runs one of killNFSClients' commands within nfsCallTimeout,
// returning its stdout, or its stdout and stderr when combined.
func nfsCall(combined bool, name string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), nfsCallTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.WaitDelay = 5 * time.Second
	if combined {
		return cmd.CombinedOutput()
	}
	return cmd.Output()
}

// nfsClients names the pods of a `kubectl get pods -A -o json` list that
// have not finished (a Succeeded or Failed pod's volumes are unmounted) and
// mount an export of server: an inline nfs volume, or a claim bound to one
// of the `kubectl get pv -o json` list's NFS PersistentVolumes of it.
func nfsClients(pvList, podList []byte, server string) ([]string, error) {
	var pvs struct {
		Items []struct {
			Spec struct {
				NFS      *struct{ Server string } `json:"nfs"`
				ClaimRef *struct{ Namespace, Name string }
			}
		}
	}
	if err := json.Unmarshal(pvList, &pvs); err != nil {
		return nil, err
	}
	claims := map[string]bool{}
	for _, pv := range pvs.Items {
		if pv.Spec.NFS != nil && pv.Spec.NFS.Server == server && pv.Spec.ClaimRef != nil {
			claims[pv.Spec.ClaimRef.Namespace+"/"+pv.Spec.ClaimRef.Name] = true
		}
	}
	var pods struct {
		Items []struct {
			Metadata struct{ Namespace, Name string }
			Spec     struct {
				Volumes []struct {
					NFS                   *struct{ Server string }    `json:"nfs"`
					PersistentVolumeClaim *struct{ ClaimName string } `json:"persistentVolumeClaim"`
				}
			}
			Status struct{ Phase string }
		}
	}
	if err := json.Unmarshal(podList, &pods); err != nil {
		return nil, err
	}
	var out []string
	for _, p := range pods.Items {
		if p.Status.Phase == "Succeeded" || p.Status.Phase == "Failed" {
			continue
		}
		for _, v := range p.Spec.Volumes {
			if (v.NFS != nil && v.NFS.Server == server) ||
				(v.PersistentVolumeClaim != nil && claims[p.Metadata.Namespace+"/"+v.PersistentVolumeClaim.ClaimName]) {
				out = append(out, p.Metadata.Namespace+"/"+p.Metadata.Name)
				break
			}
		}
	}
	return out, nil
}

func nfsVolume(name, server, path string, readOnly bool) *runpb.Volume {
	return &runpb.Volume{Name: name, VolumeType: &runpb.Volume_Nfs{Nfs: &runpb.NFSVolumeSource{Server: server, Path: path, ReadOnly: readOnly}}}
}

// covers: google.cloud.run.v2.Jobs/CreateJob, google.cloud.run.v2.Jobs/RunJob, google.cloud.run.v2.Services/CreateService, google.cloud.run.v2.Services/GetService
//
// TestRunNFSVolumesAndCloudRunEnv (#1448), with the official run/apiv2
// clients and an NFS server in the instance's cluster:
//
//   - a job's task mounts the export read-write and writes into it the
//     Cloud Run variables it sees, CLOUD_RUN_TASK_ATTEMPT 0 on its first
//     attempt among them;
//   - a service mounts the same export read-write and a second time
//     read-only, with no path (Cloud Run's default, the server's root), reads what the job wrote, writes a file the NFS server
//     then holds, is refused a write to the read-only mount, and serves its
//     K_SERVICE, K_CONFIGURATION and K_REVISION, which are the service ID
//     and the revision ID the API reports, not the Knative names;
//   - the volumes read back as set, and an NFS volume with no server is
//     refused INVALID_ARGUMENT.
func TestRunNFSVolumesAndCloudRunEnv(t *testing.T) {
	h := New(t)
	h.Endpoint(EnvRun)
	server, kubectl := runNFSServer(t)
	jc, _ := runJobClients(t, h)
	c := runClient(t, h)
	ctx := runWait(t)

	jobID := "compat-nfs-job"
	jobName := runParent(h) + "/jobs/" + jobID
	job := shellJob(`echo "$CLOUD_RUN_JOB $CLOUD_RUN_EXECUTION $CLOUD_RUN_TASK_INDEX $CLOUD_RUN_TASK_ATTEMPT $CLOUD_RUN_TASK_COUNT" > /mnt/share/job-env`, 1, nil)
	job.Template.Template.Volumes = []*runpb.Volume{nfsVolume("share", server, "/", false)}
	job.Template.Template.Containers[0].VolumeMounts = []*runpb.VolumeMount{{Name: "share", MountPath: "/mnt/share"}}
	jop, err := jc.CreateJob(ctx, &runpb.CreateJobRequest{Parent: runParent(h), JobId: jobID, Job: job})
	if err != nil {
		t.Fatalf("CreateJob: %v", err)
	}
	t.Cleanup(func() { _, _ = jc.DeleteJob(h.Context(), &runpb.DeleteJobRequest{Name: jobName}) })
	if _, err := waitLRO(ctx, jop); err != nil {
		t.Fatal(err)
	}
	rop, err := jc.RunJob(ctx, &runpb.RunJobRequest{Name: jobName})
	if err != nil {
		t.Fatalf("RunJob: %v", err)
	}
	ex, err := waitLRO(ctx, rop)
	if err != nil {
		t.Fatalf("the task did not write to its NFS volume: %v", err)
	}
	execID := ex.GetName()[strings.LastIndex(ex.GetName(), "/")+1:]
	if out, err := kubectl("exec", "nfs", "--", "cat", "/exports/job-env"); err != nil ||
		strings.TrimSpace(out) != jobID+" "+execID+" 0 0 1" {
		t.Errorf("the job wrote %q (%v) to the export; want %q", out, err, jobID+" "+execID+" 0 0 1")
	}

	id := "compat-nfs-svc"
	name := runParent(h) + "/services/" + id
	script := `mkdir -p /www && echo from-service > /mnt/share/from-service &&
if echo x > /mnt/ro/refused 2>/dev/null; then ro=writable; else ro=read-only; fi &&
echo "$K_SERVICE $K_CONFIGURATION $K_REVISION $ro $(cat /mnt/ro/job-env)" > /www/index.html &&
exec httpd -f -p 8080 -h /www`
	op, err := c.CreateService(ctx, &runpb.CreateServiceRequest{Parent: runParent(h), ServiceId: id, Service: &runpb.Service{
		Template: &runpb.RevisionTemplate{
			Volumes: []*runpb.Volume{nfsVolume("share", server, "/", false), nfsVolume("ro", server, "", true)},
			Containers: []*runpb.Container{{Image: serviceBusybox, Command: []string{"sh", "-c"}, Args: []string{script},
				VolumeMounts: []*runpb.VolumeMount{{Name: "share", MountPath: "/mnt/share"}, {Name: "ro", MountPath: "/mnt/ro"}}}},
		}}})
	if err != nil {
		t.Fatalf("CreateService: %v", err)
	}
	t.Cleanup(func() { _, _ = c.DeleteService(h.Context(), &runpb.DeleteServiceRequest{Name: name}) })
	svc, err := waitLRO(ctx, op)
	if err != nil {
		t.Fatalf("waiting for the service: %v", err)
	}
	rev := svc.GetLatestReadyRevision()[strings.LastIndex(svc.GetLatestReadyRevision(), "/")+1:]
	if !strings.HasPrefix(rev, id+"-00001-") {
		t.Errorf("latest ready revision = %q; want Cloud Run's form %s-00001-xxx", rev, id)
	}
	want := fmt.Sprintf("%s %s %s read-only %s %s 0 0 1", id, id, rev, jobID, execID)
	base, host := ingress(t), hostOf(t, svc.GetUri())
	var code int
	var body string
	for deadline := time.Now().Add(2 * time.Minute); time.Now().Before(deadline); time.Sleep(2 * time.Second) {
		if code, body = httpGet(t, base, host, "/"); code == http.StatusOK {
			break
		}
	}
	if code != http.StatusOK || strings.TrimSpace(body) != want {
		t.Errorf("the service served %d %q; want %q", code, body, want)
	}
	if out, err := kubectl("exec", "nfs", "--", "cat", "/exports/from-service"); err != nil || strings.TrimSpace(out) != "from-service" {
		t.Errorf("the export holds %q (%v); want what the service wrote", out, err)
	}
	got, err := c.GetService(ctx, &runpb.GetServiceRequest{Name: name})
	if err != nil {
		t.Fatalf("GetService: %v", err)
	}
	if v := got.GetTemplate().GetVolumes(); len(v) != 2 || v[0].GetNfs().GetServer() != server ||
		v[0].GetNfs().GetPath() != "/" || !v[1].GetNfs().GetReadOnly() {
		t.Errorf("volumes read back as %v", v)
	}

	_, err = c.CreateService(ctx, &runpb.CreateServiceRequest{Parent: runParent(h), ServiceId: "compat-nfs-noserver",
		Service: &runpb.Service{Template: &runpb.RevisionTemplate{
			Volumes:    []*runpb.Volume{nfsVolume("share", "", "/exports", false)},
			Containers: []*runpb.Container{{Image: helloDigest}}}}})
	if status.Code(err) != codes.InvalidArgument || !strings.Contains(err.Error(), "nfs.server") {
		t.Errorf("an NFS volume with no server = %v; want INVALID_ARGUMENT", err)
	}
}

// TestRunCancelOperationAsGoogle (#1448): Cloud Run's Operations mixin
// (run_v2.yaml) binds get, list, wait and delete, and no cancel, so the
// official run clients have no CancelOperation. Through Google's
// longrunning OperationsClient on the Cloud Run port it is UNIMPLEMENTED,
// as google.longrunning documents for a server without the method, and the
// operation it named is left as it was; REST's :cancel is a path Google does
// not bind, 404. It names no covers: line, as CancelOperation is not a
// method of Cloud Run's surface.
func TestRunCancelOperationAsGoogle(t *testing.T) {
	h := New(t)
	ctx := runWait(t)
	jc, _ := runJobClients(t, h)
	oc, err := lroauto.NewOperationsClient(ctx, runClientOptions(h)...)
	if err != nil {
		t.Fatalf("NewOperationsClient: %v", err)
	}
	t.Cleanup(func() { _ = oc.Close() })
	id := "compat-cancel-op"
	name := runParent(h) + "/jobs/" + id
	op, err := jc.CreateJob(ctx, &runpb.CreateJobRequest{Parent: runParent(h), JobId: id, Job: shellJob("true", 1, nil)})
	if err != nil {
		t.Fatalf("CreateJob: %v", err)
	}
	t.Cleanup(func() { _, _ = jc.DeleteJob(h.Context(), &runpb.DeleteJobRequest{Name: name}) })
	if err := oc.CancelOperation(ctx, &longrunningpb.CancelOperationRequest{Name: op.Name()}); status.Code(err) != codes.Unimplemented {
		t.Errorf("CancelOperation = %v; want UNIMPLEMENTED", err)
	}
	if _, err := waitLRO(ctx, op); err != nil {
		t.Errorf("the operation after a refused cancel: %v", err)
	}
	resp, err := instanceHTTP.Post("http://"+h.Endpoint(EnvRun)+"/v2/"+op.Name()+":cancel", "application/json", strings.NewReader(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("POST :cancel = %d; want 404, a path Cloud Run does not bind", resp.StatusCode)
	}
}
