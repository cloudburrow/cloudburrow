package main

import (
	"context"
	"strings"
	"testing"
)

// instanceKeyKMS is Cloud KMS for one key whose primary version is 1.
type instanceKeyKMS struct{}

func (instanceKeyKMS) Encrypt(_ context.Context, key string, pt []byte) ([]byte, string, error) {
	return append([]byte{1}, pt...), key + "/cryptoKeyVersions/1", nil
}

func (instanceKeyKMS) Decrypt(_ context.Context, _ string, ct []byte) ([]byte, error) {
	return ct[1:], nil
}

// TestConsoleInstanceEncryptionKey2568: Create an instance's Security pane
// takes a Cloud KMS key for suspended data, sent as instanceEncryptionKey,
// and the instance's Details page shows the key (or Google-managed).
func TestConsoleInstanceEncryptionKey2568(t *testing.T) {
	ctx := context.Background()
	s := computeVMConsoleFixture(t)
	s.svc.api.UseKMS(instanceKeyKMS{})
	const project, key = "ik", "projects/ik/locations/us-central1/keyRings/r/cryptoKeys/vm"
	vms := computeInstancesProvider{s}
	_, fields := vms.CreateForm()
	if f := vpcField(fields, "instanceKmsKey"); f == nil || f.Section != "Security" {
		t.Fatalf("the key field = %+v", f)
	}
	for name, k := range map[string]string{"keyed": key, "plain": ""} {
		if _, err := vms.Create(ctx, project, map[string]string{"name": name, "zone": "us-central1-a", "machineType": "e2-small", "instanceKmsKey": k}); err != nil {
			t.Fatal(err)
		}
	}
	settle(t, s, project)
	for name, want := range map[string]string{"keyed": "Suspended data encryption=Customer-managed: " + key + "/cryptoKeyVersions/1",
		"plain": "Suspended data encryption=Google-managed"} {
		d, err := vms.Detail(ctx, project, []string{"us-central1-a", name})
		if err != nil {
			t.Fatal(err)
		}
		if p := c2139Props(d); !strings.Contains(p, want) {
			t.Errorf("%s: no %q in %s", name, want, p)
		}
	}
}
