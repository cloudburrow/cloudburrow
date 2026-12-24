package cluster

import (
	"context"
	"errors"
	"strings"
	"testing"
)

type metadataKube struct {
	out   string
	err   error
	calls []string
}

func (k *metadataKube) Run(_ context.Context, name string, args ...string) (string, error) {
	k.calls = append(k.calls, name+" "+strings.Join(args, " "))
	return k.out, k.err
}

// The metadata server's lookups (#3388) run kubectl against the instance's
// kubeconfig, in every namespace.
func TestMetadataLookups3388(t *testing.T) {
	ctx := context.Background()
	k := &metadataKube{out: `{"items":[{"metadata":{"name":"cloudburrow-sa-1","namespace":"default","annotations":{"a":"x@y"}},"spec":{"externalName":"cloudburrow-host"}}]}`}
	svcs, err := MetadataAliases(ctx, k, "/state/kubeconfig", "cloudburrow.dev/alias")
	if err != nil || len(svcs) != 1 || svcs[0].Name != "cloudburrow-sa-1" || svcs[0].Namespace != "default" ||
		svcs[0].Annotations["a"] != "x@y" || svcs[0].ExternalName != "cloudburrow-host" {
		t.Fatalf("MetadataAliases = %+v %v", svcs, err)
	}
	if want := "kubectl --kubeconfig /state/kubeconfig get services --all-namespaces -l cloudburrow.dev/alias=true -o json"; k.calls[0] != want {
		t.Errorf("list = %q, want %q", k.calls[0], want)
	}
	if err := SetExternalName(ctx, k, "/state/kubeconfig", "default", "cloudburrow-sa-1", "metadata.google.internal"); err != nil {
		t.Fatal(err)
	}
	if want := `kubectl --kubeconfig /state/kubeconfig -n default patch service cloudburrow-sa-1 --type merge -p {"spec":{"externalName":"metadata.google.internal"}}`; k.calls[1] != want {
		t.Errorf("patch = %q, want %q", k.calls[1], want)
	}
	if _, err := PodsWithIP(ctx, k, "/state/kubeconfig", "10.244.0.7"); err != nil {
		t.Fatal(err)
	}
	if want := "kubectl --kubeconfig /state/kubeconfig get pods --all-namespaces --field-selector status.podIP=10.244.0.7 -o json"; k.calls[2] != want {
		t.Errorf("pods = %q, want %q", k.calls[2], want)
	}

	if _, err := MetadataAliases(ctx, &metadataKube{out: "not json"}, "k", "l"); err == nil {
		t.Error("a malformed listing was accepted")
	}
	failing := &metadataKube{out: "forbidden", err: errors.New("exit 1")}
	if _, err := MetadataAliases(ctx, failing, "k", "l"); err == nil || !strings.Contains(err.Error(), "forbidden") {
		t.Errorf("list error = %v", err)
	}
	if err := SetExternalName(ctx, failing, "k", "ns", "n", "t"); err == nil || !strings.Contains(err.Error(), "forbidden") {
		t.Errorf("patch error = %v", err)
	}
}
