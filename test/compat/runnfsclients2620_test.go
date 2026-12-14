//go:build compat

package compat

import (
	"reflect"
	"testing"
)

// TestNFSClientsNamesInlineAndClaimMounts (main runs 49221467433 and
// 49268166348): the NFS server's cleanup waits for every pod that mounts
// it, a Cloud Run service's through its claim on a PersistentVolume of the
// export as well as a job's inline volume, and not for a finished pod or
// another server's.
func TestNFSClientsNamesInlineAndClaimMounts(t *testing.T) {
	const server = "10.244.0.9"
	pvs := []byte(`{"items":[
	  {"spec":{"nfs":{"server":"10.244.0.9","path":"/"},"claimRef":{"namespace":"ci-local","name":"run-nfs-abc"}}},
	  {"spec":{"nfs":{"server":"10.244.0.7","path":"/"},"claimRef":{"namespace":"ci-local","name":"run-nfs-other"}}},
	  {"spec":{"hostPath":{"path":"/x"},"claimRef":{"namespace":"ci-local","name":"data"}}}]}`)
	pods := []byte(`{"items":[
	  {"metadata":{"namespace":"ci-local","name":"svc-00001-deployment-x"},"spec":{"volumes":[{"name":"share","persistentVolumeClaim":{"claimName":"run-nfs-abc"}}]},"status":{"phase":"Running"}},
	  {"metadata":{"namespace":"other","name":"same-claim-name"},"spec":{"volumes":[{"name":"share","persistentVolumeClaim":{"claimName":"run-nfs-abc"}}]},"status":{"phase":"Running"}},
	  {"metadata":{"namespace":"ci-local","name":"job-task-0"},"spec":{"volumes":[{"name":"share","nfs":{"server":"10.244.0.9","path":"/"}}]},"status":{"phase":"Pending"}},
	  {"metadata":{"namespace":"ci-local","name":"job-task-done"},"spec":{"volumes":[{"name":"share","nfs":{"server":"10.244.0.9","path":"/"}}]},"status":{"phase":"Succeeded"}},
	  {"metadata":{"namespace":"ci-local","name":"other-server"},"spec":{"volumes":[{"name":"share","persistentVolumeClaim":{"claimName":"run-nfs-other"}}]},"status":{"phase":"Running"}},
	  {"metadata":{"namespace":"compat-nfs","name":"nfs"},"spec":{"volumes":[{"name":"token","projected":{}}]},"status":{"phase":"Running"}}]}`)
	got, err := nfsClients(pvs, pods, server)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"ci-local/svc-00001-deployment-x", "ci-local/job-task-0"}; !reflect.DeepEqual(got, want) {
		t.Errorf("nfsClients = %v; want %v", got, want)
	}
	if got, err := nfsClients([]byte(`{"items":[]}`), []byte(`{"items":[]}`), server); err != nil || len(got) != 0 {
		t.Errorf("an empty cluster: %v, %v", got, err)
	}
	if _, err := nfsClients([]byte(`not json`), pods, server); err == nil {
		t.Error("an unreadable PersistentVolume list was taken for none")
	}
}
