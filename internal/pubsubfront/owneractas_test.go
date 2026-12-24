package pubsubfront

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"cloud.google.com/go/pubsub/v2/apiv1/pubsubpb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/fieldmaskpb"

	"github.com/cloudburrow/cloudburrow/internal/apiauth"
	"github.com/cloudburrow/cloudburrow/internal/iamcheck"
)

const (
	testOwner      = "cloudburrow-local@front-test.iam.gserviceaccount.com"
	testOwnerToken = "cbl_owner-token"
)

// ownerHost is a host answering iamcheck.ActAsPath as `up`'s does: any
// account but testOwner, which only testOwnerToken may name.
func ownerHost(t *testing.T) *iamcheck.Credentials {
	t.Helper()
	h := httptest.NewServer(iamcheck.ActAsHandler(func(bearer, account string) bool {
		return !strings.EqualFold(account, testOwner) || bearer == testOwnerToken
	}))
	t.Cleanup(h.Close)
	return &iamcheck.Credentials{Base: h.URL}
}

// TestPushAccountOfTheOwnerNeedsTheOwner (#3386): attaching the instance's
// own account as a push subscription's OIDC token account, by
// CreateSubscription, UpdateSubscription or ModifyPushConfig, over gRPC
// and REST, is PERMISSION_DENIED without the owner's credential, whatever
// IAM enforcement; the owner's token attaches it; another account is
// attached as before; and with no host to ask, no account is.
func TestPushAccountOfTheOwnerNeedsTheOwner(t *testing.T) {
	fx := newFixtureWith(t, true)
	host := newTokenHost(t)
	fx.front.UsePushTokens(host.srv.URL, testPushKey)
	topic := fx.topic(t, "t")
	endpoint := newPushTarget(t, http.StatusOK).srv.URL + "/push"
	push := func(account string) *pubsubpb.PushConfig {
		return &pubsubpb.PushConfig{PushEndpoint: endpoint, AuthenticationMethod: &pubsubpb.PushConfig_OidcToken_{
			OidcToken: &pubsubpb.PushConfig_OidcToken{ServiceAccountEmail: account}}}
	}
	ctx := context.Background()
	// Both are tokens the instance issued (#3413): the owner's, and
	// another account's.
	apiauth.AlsoAccept(testOwnerToken)
	apiauth.AlsoAccept("cbl_someone-else")
	asOwner := metadata.AppendToOutgoingContext(ctx, "authorization", "Bearer "+testOwnerToken)
	asOther := metadata.AppendToOutgoingContext(ctx, "authorization", "Bearer cbl_someone-else")
	admin := fx.client.SubscriptionAdminClient

	for _, c := range []context.Context{ctx, asOther} {
		_, err := admin.CreateSubscription(c, &pubsubpb.Subscription{Name: subName("owner"), Topic: topic, PushConfig: push(testOwner)})
		if status.Code(err) != codes.PermissionDenied {
			t.Fatalf("CreateSubscription naming the owner without its credential = %v; want PERMISSION_DENIED", err)
		}
	}
	if _, err := admin.CreateSubscription(asOwner, &pubsubpb.Subscription{Name: subName("owner"), Topic: topic, PushConfig: push(testOwner)}); err != nil {
		t.Fatalf("CreateSubscription naming the owner with its credential: %v", err)
	}
	if _, err := admin.CreateSubscription(ctx, &pubsubpb.Subscription{Name: subName("other"), Topic: topic,
		PushConfig: push("pusher@front-test.iam.gserviceaccount.com")}); err != nil {
		t.Fatalf("CreateSubscription naming another account: %v", err)
	}
	err := admin.ModifyPushConfig(ctx, &pubsubpb.ModifyPushConfigRequest{Subscription: subName("other"), PushConfig: push(testOwner)})
	if status.Code(err) != codes.PermissionDenied {
		t.Errorf("ModifyPushConfig to the owner without its credential = %v; want PERMISSION_DENIED", err)
	}
	_, err = admin.UpdateSubscription(ctx, &pubsubpb.UpdateSubscriptionRequest{
		Subscription: &pubsubpb.Subscription{Name: subName("other"), PushConfig: push(testOwner)},
		UpdateMask:   &fieldmaskpb.FieldMask{Paths: []string{"push_config"}}})
	if status.Code(err) != codes.PermissionDenied {
		t.Errorf("UpdateSubscription to the owner without its credential = %v; want PERMISSION_DENIED", err)
	}
	// The test's emulator does not serve ModifyPushConfig: the check is
	// passed when the call reaches it.
	if err := admin.ModifyPushConfig(asOwner, &pubsubpb.ModifyPushConfigRequest{Subscription: subName("other"), PushConfig: push(testOwner)}); status.Code(err) == codes.PermissionDenied {
		t.Errorf("ModifyPushConfig to the owner with its credential: %v", err)
	}

	fx.front.UseOwnerCheck(nil)
	_, err = admin.CreateSubscription(ctx, &pubsubpb.Subscription{Name: subName("nohost"), Topic: topic,
		PushConfig: push("pusher@front-test.iam.gserviceaccount.com")})
	if status.Code(err) != codes.PermissionDenied {
		t.Errorf("CreateSubscription with an account and no host = %v; want PERMISSION_DENIED", err)
	}
}

// TestRESTPushAccountOfTheOwnerNeedsTheOwner is the REST side.
func TestRESTPushAccountOfTheOwnerNeedsTheOwner(t *testing.T) {
	fx := newFixtureWith(t, true)
	host := newTokenHost(t)
	fx.front.UsePushTokens(host.srv.URL, testPushKey)
	topic := fx.topic(t, "t")
	body := `{"topic":"` + topic + `","pushConfig":{"pushEndpoint":"http://127.0.0.1:1/push","oidcToken":{"serviceAccountEmail":"` + testOwner + `"}}}`
	do := func(auth string) error {
		r := httptest.NewRequest(http.MethodPut, "/v1/"+subName("rest"), strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		if auth != "" {
			r.Header.Set("Authorization", auth)
		}
		return fx.front.restAuthorize(r)
	}
	if err := do(""); status.Code(err) != codes.PermissionDenied {
		t.Errorf("REST create naming the owner without a credential = %v; want PERMISSION_DENIED", err)
	}
	if err := do("Bearer " + testOwnerToken); err != nil {
		t.Errorf("REST create naming the owner with its credential = %v; want allowed", err)
	}
}
