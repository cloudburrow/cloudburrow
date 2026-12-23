//go:build compat

package compat

import (
	"fmt"
	"hash/crc32"
	"strings"
	"testing"

	secretmanager "cloud.google.com/go/secretmanager/apiv1"
	secretmanagerpb "cloud.google.com/go/secretmanager/apiv1/secretmanagerpb"
	"google.golang.org/api/iterator"
	"google.golang.org/api/option"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/fieldmaskpb"
)

// EnvSecrets points at the local Secret Manager endpoint.
const EnvSecrets = "CLOUDBURROW_TEST_SECRETS"

// secretsClient returns the official client pointed at the local adapter.
//
// Secret Manager has no emulator environment variable in any official client,
// so the endpoint and insecure credentials are explicit. It presents the
// instance's own access token, from its metadata server: a payload is
// served only to a credential the instance issued (#3385).
func secretsClient(t *testing.T, h *Harness) *secretmanager.Client {
	t.Helper()
	endpoint := h.Endpoint(EnvSecrets)
	c, err := secretmanager.NewClient(h.Context(),
		option.WithEndpoint(endpoint),
		option.WithoutAuthentication(),
		option.WithGRPCDialOption(grpc.WithTransportCredentials(insecure.NewCredentials())),
		instanceCreds(t, h),
	)
	if err != nil {
		t.Fatalf("secretmanager.NewClient: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

func secretsParent(h *Harness) string { return "projects/" + h.Project() }

// TestSecretLifecycle drives create, read, list, update and delete through
// the official SDK.
// covers: google.cloud.secretmanager.v1.SecretManagerService/CreateSecret, google.cloud.secretmanager.v1.SecretManagerService/GetSecret, google.cloud.secretmanager.v1.SecretManagerService/ListSecrets, google.cloud.secretmanager.v1.SecretManagerService/DeleteSecret
func TestSecretLifecycle(t *testing.T) {
	h := New(t)
	c := secretsClient(t, h)
	ctx := h.Context()
	id := "compat-secret"
	name := secretsParent(h) + "/secrets/" + id

	created, err := c.CreateSecret(ctx, &secretmanagerpb.CreateSecretRequest{
		Parent:   secretsParent(h),
		SecretId: id,
		Secret: &secretmanagerpb.Secret{
			Replication: &secretmanagerpb.Replication{
				Replication: &secretmanagerpb.Replication_Automatic_{
					Automatic: &secretmanagerpb.Replication_Automatic{},
				},
			},
			Labels: map[string]string{"env": "dev"},
		},
	})
	if err != nil {
		t.Fatalf("CreateSecret: %v", err)
	}
	t.Cleanup(func() {
		_ = c.DeleteSecret(h.Context(), &secretmanagerpb.DeleteSecretRequest{Name: name})
	})
	if created.GetName() != name {
		t.Errorf("name = %q, want %q", created.GetName(), name)
	}
	if created.GetCreateTime() == nil {
		t.Error("no create time was reported")
	}

	got, err := c.GetSecret(ctx, &secretmanagerpb.GetSecretRequest{Name: name})
	if err != nil {
		t.Fatalf("GetSecret: %v", err)
	}
	if got.GetLabels()["env"] != "dev" {
		t.Errorf("labels = %v", got.GetLabels())
	}

	it := c.ListSecrets(ctx, &secretmanagerpb.ListSecretsRequest{Parent: secretsParent(h)})
	found := false
	for {
		s, err := it.Next()
		if err == iterator.Done {
			break
		}
		if err != nil {
			t.Fatalf("ListSecrets: %v", err)
		}
		if s.GetName() == name {
			found = true
		}
	}
	if !found {
		t.Error("ListSecrets omitted the secret just created")
	}

	if err := c.DeleteSecret(ctx, &secretmanagerpb.DeleteSecretRequest{Name: name}); err != nil {
		t.Fatalf("DeleteSecret: %v", err)
	}
	_, err = c.GetSecret(ctx, &secretmanagerpb.GetSecretRequest{Name: name})
	if status.Code(err) != codes.NotFound {
		t.Errorf("after deletion GetSecret returned %v, want NotFound", err)
	}
}

// TestSecretVersionLifecycle is the operation applications actually depend
// on: write a payload, read it back, and control its state.
// covers: google.cloud.secretmanager.v1.SecretManagerService/AddSecretVersion, google.cloud.secretmanager.v1.SecretManagerService/AccessSecretVersion, google.cloud.secretmanager.v1.SecretManagerService/GetSecretVersion, google.cloud.secretmanager.v1.SecretManagerService/ListSecretVersions, google.cloud.secretmanager.v1.SecretManagerService/DisableSecretVersion, google.cloud.secretmanager.v1.SecretManagerService/EnableSecretVersion, google.cloud.secretmanager.v1.SecretManagerService/DestroySecretVersion
func TestSecretVersionLifecycle(t *testing.T) {
	h := New(t)
	c := secretsClient(t, h)
	ctx := h.Context()
	id := "compat-versions"
	name := secretsParent(h) + "/secrets/" + id

	if _, err := c.CreateSecret(ctx, &secretmanagerpb.CreateSecretRequest{
		Parent:   secretsParent(h),
		SecretId: id,
		Secret: &secretmanagerpb.Secret{Replication: &secretmanagerpb.Replication{
			Replication: &secretmanagerpb.Replication_Automatic_{
				Automatic: &secretmanagerpb.Replication_Automatic{},
			},
		}},
	}); err != nil {
		t.Fatalf("CreateSecret: %v", err)
	}
	t.Cleanup(func() {
		_ = c.DeleteSecret(h.Context(), &secretmanagerpb.DeleteSecretRequest{Name: name})
	})

	for i, payload := range []string{"first", "second"} {
		v, err := c.AddSecretVersion(ctx, &secretmanagerpb.AddSecretVersionRequest{
			Parent:  name,
			Payload: &secretmanagerpb.SecretPayload{Data: []byte(payload)},
		})
		if err != nil {
			t.Fatalf("AddSecretVersion(%s): %v", payload, err)
		}
		want := fmt.Sprintf("%s/versions/%d", name, i+1)
		if v.GetName() != want {
			t.Errorf("version name = %q, want %q", v.GetName(), want)
		}
	}

	// "latest" is the most recently created version, per the contract.
	accessed, err := c.AccessSecretVersion(ctx, &secretmanagerpb.AccessSecretVersionRequest{
		Name: name + "/versions/latest",
	})
	if err != nil {
		t.Fatalf("AccessSecretVersion(latest): %v", err)
	}
	if string(accessed.GetPayload().GetData()) != "second" {
		t.Errorf("latest = %q, want the most recently created version", accessed.GetPayload().GetData())
	}
	if !strings.HasSuffix(accessed.GetName(), "/versions/2") {
		t.Errorf("access returned %q, want the concrete version name", accessed.GetName())
	}

	// An earlier version stays readable by number.
	first, err := c.AccessSecretVersion(ctx, &secretmanagerpb.AccessSecretVersionRequest{
		Name: name + "/versions/1",
	})
	if err != nil {
		t.Fatalf("AccessSecretVersion(1): %v", err)
	}
	if string(first.GetPayload().GetData()) != "first" {
		t.Errorf("version 1 = %q", first.GetPayload().GetData())
	}

	// Disable, and the payload must become inaccessible without the version
	// disappearing.
	if _, err := c.DisableSecretVersion(ctx, &secretmanagerpb.DisableSecretVersionRequest{
		Name: name + "/versions/1",
	}); err != nil {
		t.Fatalf("DisableSecretVersion: %v", err)
	}
	_, err = c.AccessSecretVersion(ctx, &secretmanagerpb.AccessSecretVersionRequest{
		Name: name + "/versions/1",
	})
	if status.Code(err) != codes.FailedPrecondition {
		t.Errorf("accessing a disabled version returned %v, want FailedPrecondition", err)
	}
	meta, err := c.GetSecretVersion(ctx, &secretmanagerpb.GetSecretVersionRequest{
		Name: name + "/versions/1",
	})
	if err != nil {
		t.Fatalf("GetSecretVersion on a disabled version: %v", err)
	}
	if meta.GetState() != secretmanagerpb.SecretVersion_DISABLED {
		t.Errorf("state = %v, want DISABLED", meta.GetState())
	}

	if _, err := c.EnableSecretVersion(ctx, &secretmanagerpb.EnableSecretVersionRequest{
		Name: name + "/versions/1",
	}); err != nil {
		t.Fatalf("EnableSecretVersion: %v", err)
	}
	if _, err := c.AccessSecretVersion(ctx, &secretmanagerpb.AccessSecretVersionRequest{
		Name: name + "/versions/1",
	}); err != nil {
		t.Errorf("a re-enabled version is inaccessible: %v", err)
	}

	// Destroy is terminal.
	destroyed, err := c.DestroySecretVersion(ctx, &secretmanagerpb.DestroySecretVersionRequest{
		Name: name + "/versions/1",
	})
	if err != nil {
		t.Fatalf("DestroySecretVersion: %v", err)
	}
	if destroyed.GetState() != secretmanagerpb.SecretVersion_DESTROYED {
		t.Errorf("state = %v, want DESTROYED", destroyed.GetState())
	}
	if destroyed.GetDestroyTime() == nil {
		t.Error("no destroy time was reported")
	}
	_, err = c.EnableSecretVersion(ctx, &secretmanagerpb.EnableSecretVersionRequest{
		Name: name + "/versions/1",
	})
	if status.Code(err) != codes.FailedPrecondition {
		t.Errorf("re-enabling a destroyed version returned %v, want FailedPrecondition", err)
	}

	// Every version must appear in a listing, including the destroyed one.
	vit := c.ListSecretVersions(ctx, &secretmanagerpb.ListSecretVersionsRequest{Parent: name})
	count := 0
	for {
		if _, err := vit.Next(); err == iterator.Done {
			break
		} else if err != nil {
			t.Fatalf("ListSecretVersions: %v", err)
		}
		count++
	}
	if count != 2 {
		t.Errorf("ListSecretVersions returned %d versions, want 2", count)
	}
}

func TestSecretErrorsUseGoogleCodes(t *testing.T) {
	h := New(t)
	c := secretsClient(t, h)
	ctx := h.Context()
	id := "compat-errors"
	name := secretsParent(h) + "/secrets/" + id

	_, err := c.GetSecret(ctx, &secretmanagerpb.GetSecretRequest{Name: name})
	if status.Code(err) != codes.NotFound {
		t.Errorf("missing secret returned %v, want NotFound", err)
	}

	create := &secretmanagerpb.CreateSecretRequest{
		Parent:   secretsParent(h),
		SecretId: id,
		Secret: &secretmanagerpb.Secret{Replication: &secretmanagerpb.Replication{
			Replication: &secretmanagerpb.Replication_Automatic_{
				Automatic: &secretmanagerpb.Replication_Automatic{},
			},
		}},
	}
	if _, err := c.CreateSecret(ctx, create); err != nil {
		t.Fatalf("CreateSecret: %v", err)
	}
	t.Cleanup(func() {
		_ = c.DeleteSecret(h.Context(), &secretmanagerpb.DeleteSecretRequest{Name: name})
	})

	if _, err := c.CreateSecret(ctx, create); status.Code(err) != codes.AlreadyExists {
		t.Errorf("duplicate secret returned %v, want AlreadyExists", err)
	}

	_, err = c.AddSecretVersion(ctx, &secretmanagerpb.AddSecretVersionRequest{
		Parent:  name,
		Payload: &secretmanagerpb.SecretPayload{Data: nil},
	})
	if status.Code(err) != codes.InvalidArgument {
		t.Errorf("empty payload returned %v, want InvalidArgument", err)
	}

	_, err = c.AccessSecretVersion(ctx, &secretmanagerpb.AccessSecretVersionRequest{
		Name: name + "/versions/latest",
	})
	if status.Code(err) != codes.NotFound {
		t.Errorf("latest on a secret with no versions returned %v, want NotFound", err)
	}
}

// TestSecretManagerRefusesWhatItWouldDrop: through the official client, a
// version_aliases on CreateSecret naming a version the new secret cannot
// have is INVALID_ARGUMENT (#1961; topics
// are served since #1259, TestSecretManagerTopicNotifications, rotation
// since #1278, TestSecretManagerRotationAndDelayedDestroy),
// user-managed replication with no replicas is INVALID_ARGUMENT, a stale
// etag is FAILED_PRECONDITION and the current one succeeds, and an access
// carries the payload's CRC32C, which Google's samples verify (#580).
func TestSecretManagerRefusesWhatItWouldDrop(t *testing.T) {
	h := New(t)
	c := secretsClient(t, h)
	ctx := h.Context()
	auto := &secretmanagerpb.Replication{Replication: &secretmanagerpb.Replication_Automatic_{Automatic: &secretmanagerpb.Replication_Automatic{}}}
	// version_aliases at creation are served since #1961 with UpdateSecret's
	// validation: a new secret has no versions, so an alias naming one is
	// INVALID_ARGUMENT (TestSecretManagerVersionAliases covers the rest).
	_, err := c.CreateSecret(ctx, &secretmanagerpb.CreateSecretRequest{Parent: secretsParent(h), SecretId: "refused-version-aliases",
		Secret: &secretmanagerpb.Secret{Replication: auto, VersionAliases: map[string]int64{"current": 1}}})
	if status.Code(err) != codes.InvalidArgument || !strings.Contains(err.Error(), "current") {
		t.Errorf("CreateSecret with an alias of a version that does not exist = %v; want InvalidArgument naming the alias", err)
	}
	_, err = c.CreateSecret(ctx, &secretmanagerpb.CreateSecretRequest{Parent: secretsParent(h), SecretId: "no-replicas", Secret: &secretmanagerpb.Secret{
		Replication: &secretmanagerpb.Replication{Replication: &secretmanagerpb.Replication_UserManaged_{UserManaged: &secretmanagerpb.Replication_UserManaged{}}}}})
	if status.Code(err) != codes.InvalidArgument {
		t.Errorf("user-managed replication with no replicas = %v; want InvalidArgument", err)
	}

	id := "compat-fidelity"
	name := secretsParent(h) + "/secrets/" + id
	if _, err := c.CreateSecret(ctx, &secretmanagerpb.CreateSecretRequest{Parent: secretsParent(h), SecretId: id, Secret: &secretmanagerpb.Secret{Replication: auto}}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.DeleteSecret(ctx, &secretmanagerpb.DeleteSecretRequest{Name: name}) })
	payload := []byte("s3cret")
	crc := int64(crc32.Checksum(payload, crc32.MakeTable(crc32.Castagnoli)))
	v, err := c.AddSecretVersion(ctx, &secretmanagerpb.AddSecretVersionRequest{Parent: name, Payload: &secretmanagerpb.SecretPayload{Data: payload, DataCrc32C: &crc}})
	if err != nil {
		t.Fatalf("AddSecretVersion with the right checksum: %v", err)
	}
	wrong := crc + 1
	if _, err := c.AddSecretVersion(ctx, &secretmanagerpb.AddSecretVersionRequest{Parent: name, Payload: &secretmanagerpb.SecretPayload{Data: payload, DataCrc32C: &wrong}}); status.Code(err) != codes.InvalidArgument {
		t.Errorf("AddSecretVersion with a wrong checksum = %v; want InvalidArgument", err)
	}
	got, err := c.AccessSecretVersion(ctx, &secretmanagerpb.AccessSecretVersionRequest{Name: v.GetName()})
	if err != nil {
		t.Fatal(err)
	}
	if got.GetPayload().DataCrc32C == nil || got.GetPayload().GetDataCrc32C() != crc {
		t.Errorf("AccessSecretVersion data_crc32c = %v; want %d", got.GetPayload().DataCrc32C, crc)
	}
	if _, err := c.DisableSecretVersion(ctx, &secretmanagerpb.DisableSecretVersionRequest{Name: v.GetName(), Etag: `"stale"`}); status.Code(err) != codes.FailedPrecondition {
		t.Errorf("DisableSecretVersion with a stale etag = %v; want FailedPrecondition", err)
	}
	if _, err := c.DisableSecretVersion(ctx, &secretmanagerpb.DisableSecretVersionRequest{Name: v.GetName(), Etag: v.GetEtag()}); err != nil {
		t.Errorf("DisableSecretVersion with the current etag: %v", err)
	}
}

// TestSecretUpdateAppliesOnlyTheMask: UpdateSecret replaces the fields its
// mask names and no other, reads back through GetSecret with a new etag, and
// refuses an empty mask (which would clear every label), a path it cannot
// change, a stale etag (FAILED_PRECONDITION) and a missing secret.
// covers: google.cloud.secretmanager.v1.SecretManagerService/UpdateSecret
func TestSecretUpdateAppliesOnlyTheMask(t *testing.T) {
	h := New(t)
	c := secretsClient(t, h)
	ctx := h.Context()
	id := "compat-update"
	name := secretsParent(h) + "/secrets/" + id
	created, err := c.CreateSecret(ctx, &secretmanagerpb.CreateSecretRequest{Parent: secretsParent(h), SecretId: id, Secret: &secretmanagerpb.Secret{
		Replication: &secretmanagerpb.Replication{Replication: &secretmanagerpb.Replication_Automatic_{Automatic: &secretmanagerpb.Replication_Automatic{}}},
		Labels:      map[string]string{"env": "dev"},
		Annotations: map[string]string{"owner": "compat"},
	}})
	if err != nil {
		t.Fatalf("CreateSecret: %v", err)
	}
	t.Cleanup(func() { _ = c.DeleteSecret(h.Context(), &secretmanagerpb.DeleteSecretRequest{Name: name}) })
	update := func(sec *secretmanagerpb.Secret, paths ...string) (*secretmanagerpb.Secret, error) {
		sec.Name = name
		return c.UpdateSecret(ctx, &secretmanagerpb.UpdateSecretRequest{Secret: sec, UpdateMask: &fieldmaskpb.FieldMask{Paths: paths}})
	}

	// The mask names labels, so the annotations in the request are ignored.
	updated, err := update(&secretmanagerpb.Secret{Labels: map[string]string{"team": "a"}, Annotations: map[string]string{"dropped": "yes"}, Etag: created.GetEtag()}, "labels")
	if err != nil {
		t.Fatalf("UpdateSecret with the current etag: %v", err)
	}
	if updated.GetEtag() == "" || updated.GetEtag() == created.GetEtag() {
		t.Errorf("etag after update = %q; want a new one (was %q)", updated.GetEtag(), created.GetEtag())
	}
	got, err := c.GetSecret(ctx, &secretmanagerpb.GetSecretRequest{Name: name})
	if err != nil {
		t.Fatal(err)
	}
	if l := got.GetLabels(); len(l) != 1 || l["team"] != "a" {
		t.Errorf("labels after update = %v; want only team=a", l)
	}
	if a := got.GetAnnotations(); len(a) != 1 || a["owner"] != "compat" {
		t.Errorf("annotations after a labels-only update = %v; want them unchanged", a)
	}
	if !got.GetCreateTime().AsTime().Equal(created.GetCreateTime().AsTime()) {
		t.Errorf("create time moved on update: %v, was %v", got.GetCreateTime(), created.GetCreateTime())
	}

	if _, err := update(&secretmanagerpb.Secret{Labels: map[string]string{"x": "y"}, Etag: created.GetEtag()}, "labels"); status.Code(err) != codes.FailedPrecondition {
		t.Errorf("UpdateSecret with a stale etag = %v; want FailedPrecondition", err)
	}
	if _, err := update(&secretmanagerpb.Secret{}); status.Code(err) != codes.InvalidArgument {
		t.Errorf("UpdateSecret with an empty mask = %v; want InvalidArgument", err)
	}
	if _, err := update(&secretmanagerpb.Secret{}, "replication"); status.Code(err) != codes.InvalidArgument {
		t.Errorf("UpdateSecret of replication = %v; want InvalidArgument", err)
	}
	if got, err := c.GetSecret(ctx, &secretmanagerpb.GetSecretRequest{Name: name}); err != nil || got.GetLabels()["team"] != "a" || got.GetEtag() != updated.GetEtag() {
		t.Errorf("a refused update changed the secret: %v, %v", got, err)
	}

	cleared, err := update(&secretmanagerpb.Secret{}, "annotations")
	if err != nil || len(cleared.GetAnnotations()) != 0 || cleared.GetLabels()["team"] != "a" {
		t.Errorf("clearing annotations = %v, %v; want no annotations and the labels kept", cleared, err)
	}
	if _, err := c.UpdateSecret(ctx, &secretmanagerpb.UpdateSecretRequest{Secret: &secretmanagerpb.Secret{Name: secretsParent(h) + "/secrets/no-such-secret"},
		UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"labels"}}}); status.Code(err) != codes.NotFound {
		t.Errorf("UpdateSecret on a missing secret = %v; want NotFound", err)
	}
}
