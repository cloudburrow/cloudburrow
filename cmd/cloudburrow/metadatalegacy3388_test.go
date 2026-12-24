package main

import (
	"context"
	"strings"
	"testing"

	runadapter "github.com/cloudburrow/cloudburrow/internal/adapter/run"
	"github.com/cloudburrow/cloudburrow/internal/config"
	"github.com/cloudburrow/cloudburrow/internal/metadata"
)

// aliasKubectl answers the alias listings with a fixed list per label, and
// records every call.
type aliasKubectl struct {
	lists map[string]string
	calls []string
}

func (k *aliasKubectl) Run(_ context.Context, name string, args ...string) (string, error) {
	call := name + " " + strings.Join(args, " ")
	k.calls = append(k.calls, call)
	for label, list := range k.lists {
		if strings.Contains(call, "get services --all-namespaces -l "+label+"=true") {
			return list, nil
		}
	}
	if strings.Contains(call, " get services ") {
		return `{"items":[]}`, nil
	}
	return "", nil
}

// up migrates an earlier release's account hosts (#3388): each alias
// Service whose name is its account's legacy label is pointed at the node
// relay and registered, so a pod of the revision that carries it is told
// its account with no redeploy; a current (keyed) alias, a name that is
// not its account's legacy label, and an alias already migrated are left
// as they are. The revision is not touched.
func TestMigrateLegacyAccountHosts3388(t *testing.T) {
	const run, kafka = "runner@demo.iam.gserviceaccount.com", "service-1@gcp-sa-managedkafka.iam.gserviceaccount.com"
	item := func(name, ns, ann, email, target string) string {
		return `{"metadata":{"name":"` + name + `","namespace":"` + ns + `","annotations":{"` + ann + `":"` + email + `"}},"spec":{"externalName":"` + target + `"}}`
	}
	legacyRun, legacyKafka := metadata.LegacyAccountHostLabel(run), metadata.LegacyAccountHostLabel(kafka)
	k := &aliasKubectl{lists: map[string]string{
		runadapter.MetadataAliasLabel: `{"items":[` + strings.Join([]string{
			item(legacyRun, "default", runadapter.MetadataAccountAnnotation, run, "cloudburrow-host.cloudburrow.svc.cluster.local"),
			item(metadata.AccountHostLabel(run), "default", runadapter.MetadataAccountAnnotation, run, "cloudburrow-host.cloudburrow.svc.cluster.local"),
			item("cloudburrow-sa-0123456789abcdef", "default", runadapter.MetadataAccountAnnotation, run, "cloudburrow-host.cloudburrow.svc.cluster.local"),
		}, ",") + `]}`,
		labelManagedKafkaAgent: `{"items":[` + item(legacyKafka, "cloudburrow", annManagedKafkaAgent, kafka, "metadata.google.internal") + `]}`,
	}}
	found, err := migrateLegacyAccountHosts(context.Background(), k, "/state/kubeconfig")
	if err != nil || found != 2 {
		t.Fatalf("migrate = %d %v, want 2", found, err)
	}
	var patches []string
	for _, c := range k.calls {
		if !strings.Contains(c, "--kubeconfig /state/kubeconfig") {
			t.Errorf("not the instance's kubeconfig: %s", c)
		}
		if strings.Contains(c, " patch ") {
			patches = append(patches, c)
		}
		for _, verb := range []string{" delete ", " apply ", "revision", "ksvc", "deployment"} {
			if strings.Contains(c, verb) {
				t.Errorf("the migration touched a workload: %s", c)
			}
		}
	}
	if len(patches) != 1 || !strings.Contains(patches[0], "-n default patch service "+legacyRun+" --type merge -p {\"spec\":{\"externalName\":\"metadata.google.internal\"}}") {
		t.Errorf("patches = %q, want the legacy Cloud Run alias alone", patches)
	}
	for label, want := range map[string]string{legacyRun: run, legacyKafka: kafka} {
		if got, ok := metadata.LegacyAccountHost(label); !ok || got != want {
			t.Errorf("%s registered as %q %v, want %s", label, got, ok, want)
		}
	}
	if _, ok := metadata.LegacyAccountHost("cloudburrow-sa-0123456789abcdef"); ok {
		t.Error("a label that is not its account's legacy one was registered")
	}

	// The pod resolver up builds names a pod of the old revision by its
	// legacy label.
	p := newMetadataPods(config.Default(), func(string) (string, bool) { return "", false })
	list := `{"items":[{"spec":{"containers":[{"env":[{"name":"GCE_METADATA_HOST","value":"` + legacyRun + `.default.svc.cluster.local:9005"}]}]},"status":{"phase":"Running"}}]}`
	if got, ok := podAccountFromList(list, p.label); !ok || got != run {
		t.Errorf("the old revision's pod = %q %v, want %s", got, ok, run)
	}
}
