package managedkafka

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"cloud.google.com/go/iam/apiv1/iampb"
	"cloud.google.com/go/kms/apiv1/kmspb"
	mkpb "cloud.google.com/go/managedkafka/apiv1/managedkafkapb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/fieldmaskpb"

	"github.com/cloudburrow/cloudburrow/internal/cmek"
	"github.com/cloudburrow/cloudburrow/internal/iamcheck"
)

// fakeKMS is one ENCRYPT_DECRYPT key whose primary version can be
// disabled.
type fakeKMS struct {
	mu       sync.Mutex
	disabled bool
}

func (f *fakeKMS) Encrypt(_ context.Context, in *kmspb.EncryptRequest) (*kmspb.EncryptResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.disabled {
		return nil, status.Error(codes.FailedPrecondition, "the primary version is DISABLED")
	}
	return &kmspb.EncryptResponse{Name: in.GetName() + "/cryptoKeyVersions/1", Ciphertext: append([]byte("w:"), in.GetPlaintext()...)}, nil
}

func (f *fakeKMS) Decrypt(_ context.Context, in *kmspb.DecryptRequest) (*kmspb.DecryptResponse, error) {
	return &kmspb.DecryptResponse{Plaintext: in.GetCiphertext()[2:]}, nil
}

func (f *fakeKMS) GetCryptoKey(_ context.Context, in *kmspb.GetCryptoKeyRequest) (*kmspb.CryptoKey, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	st := kmspb.CryptoKeyVersion_ENABLED
	if f.disabled {
		st = kmspb.CryptoKeyVersion_DISABLED
	}
	return &kmspb.CryptoKey{Name: in.GetName(), Purpose: kmspb.CryptoKey_ENCRYPT_DECRYPT,
		Primary: &kmspb.CryptoKeyVersion{Name: in.GetName() + "/cryptoKeyVersions/1", State: st}}, nil
}

func (f *fakeKMS) GetIamPolicy(context.Context, *iampb.GetIamPolicyRequest) (*iampb.Policy, error) {
	return &iampb.Policy{}, nil
}

func (f *fakeKMS) set(disabled bool) {
	f.mu.Lock()
	f.disabled = disabled
	f.mu.Unlock()
}

// TestCMEK: a key the service agent may not use is refused with Google's
// text; a cluster with a usable key starts with its data key wrapped by
// the primary version; the cluster is blocked while the primary version
// is disabled and serves again once it is enabled; a resize's restart
// fails while it is disabled.
func TestCMEK(t *testing.T) {
	t.Parallel()
	kms := &fakeKMS{}
	var allowMu sync.Mutex
	allow := false
	keys := &cmek.Keys{KMS: func() cmek.KMS { return kms }, Check: func(_ context.Context, r iamcheck.Request) (iamcheck.Decision, error) {
		allowMu.Lock()
		defer allowMu.Unlock()
		if allow {
			return iamcheck.Decision{Held: r.Permissions}, nil
		}
		return iamcheck.Decision{}, nil
	}}
	s, err := NewServer(Options{Provisioner: &fakeProvisioner{addrs: []string{"127.0.0.1:1", "127.0.0.1:2", "127.0.0.1:3"}},
		Keys: keys, KeyCheck: 50 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	s.fakeBrokers = true
	t.Cleanup(s.Close)
	key := "projects/p/locations/us-central1/keyRings/r/cryptoKeys/k"
	req := func(id string) *mkpb.CreateClusterRequest {
		c := testCluster("p")
		c.GetGcpConfig().KmsKey = key
		return &mkpb.CreateClusterRequest{Parent: "projects/p/locations/us-central1", ClusterId: id, Cluster: c}
	}
	_, err = s.CreateCluster(context.Background(), req("denied"))
	want := "Service agent " + serviceAgent("p") + " has not been granted the required role cloudkms.cryptoKeyEncrypterDecrypter to encrypt data using the KMS key."
	if status.Code(err) != codes.FailedPrecondition || status.Convert(err).Message() != want {
		t.Fatalf("without the role: %v, want %q", err, want)
	}
	allowMu.Lock()
	allow = true
	allowMu.Unlock()
	op, err := s.CreateCluster(context.Background(), req("c"))
	if err != nil {
		t.Fatalf("CreateCluster with the key: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	s.WaitDone(ctx, op.GetName())
	name := "projects/p/locations/us-central1/clusters/c"
	s.mu.Lock()
	spec := s.clusters[name].Spec
	s.mu.Unlock()
	if spec.KMSKey != key || spec.KMSKeyVersion != key+"/cryptoKeyVersions/1" || len(spec.WrappedKey) == 0 {
		t.Fatalf("the cluster's key: %q %q %d bytes", spec.KMSKey, spec.KMSKeyVersion, len(spec.WrappedKey))
	}
	wait := func(blocked bool) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for s.KeyBlocked(name) != blocked {
			if time.Now().After(deadline) {
				t.Fatalf("KeyBlocked = %v, want %v", !blocked, blocked)
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
	kms.set(true)
	wait(true)
	// "broker restarts will fail": a resize's rolling restart.
	if err := s.roll(context.Background(), name, spec, spec.Count(), false); err == nil || !strings.Contains(err.Error(), "cannot be used") {
		t.Errorf("a restart with the key disabled: %v", err)
	}
	kms.set(false)
	wait(false)
	// The key is immutable.
	_, err = s.UpdateCluster(context.Background(), &mkpb.UpdateClusterRequest{Cluster: &mkpb.Cluster{Name: name,
		PlatformConfig: &mkpb.Cluster_GcpConfig{GcpConfig: &mkpb.GcpConfig{KmsKey: key + "2"}}},
		UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"gcp_config.kms_key"}}})
	if status.Code(err) != codes.InvalidArgument {
		t.Errorf("changing the key: %v", err)
	}
}
