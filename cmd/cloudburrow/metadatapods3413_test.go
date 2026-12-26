package main

import (
	"testing"

	runadapter "github.com/cloudburrow/cloudburrow/internal/adapter/run"
	"github.com/cloudburrow/cloudburrow/internal/metadata"
)

// A Cloud Storage FUSE mounter (#3413) names its project's metadata host in
// GCE_METADATA_HOST and its account's host in GCSFuseAccountHostEnv: it is
// told that account, as a pod is told its own through Workload Identity.
// An unkeyed label there names nobody, as in GCE_METADATA_HOST.
func TestMetadataPodsResolveAGCSFuseMounter3413(t *testing.T) {
	const sa = "reader@proj-a.iam.gserviceaccount.com"
	label := metadata.AccountHostLabel(sa)
	known := func(l string) (string, bool) { return sa, l == label }
	mounter := func(accountHost string) string {
		return `{"items":[{"spec":{"containers":[{"env":[` +
			`{"name":"GCE_METADATA_HOST","value":"cloudburrow-project-proj-a.metadata.google.internal"},` +
			`{"name":"` + runadapter.GCSFuseAccountHostEnv + `","value":"` + accountHost + `"}]}]},"status":{"phase":"Running"}}]}`
	}
	if got, ok := podAccountFromList(mounter(label+".cloudburrow-run.svc.cluster.local"), known); !ok || got != sa {
		t.Errorf("a mounter of %s = %q %v", sa, got, ok)
	}
	if got, ok := podAccountFromList(mounter("cloudburrow-sa-0123456789abcdef.cloudburrow-run.svc.cluster.local"), known); ok {
		t.Errorf("a mounter with an unkeyed label = %q", got)
	}
}
