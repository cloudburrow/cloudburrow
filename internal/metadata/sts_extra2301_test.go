package metadata

import (
	"net"
	"net/url"
	"strings"
	"testing"

	"github.com/cloudburrow/cloudburrow/internal/wif"
	"github.com/cloudburrow/cloudburrow/internal/wif/oidctest"
)

// TestSTSWorkforceExtraAttributes (#2301): a workforce OIDC provider's
// extraAttributesOauth2Client puts the user's groups from the IdP's
// Graph API (by its oid) in assertion.groups, replacing the token's.
func TestSTSWorkforceExtraAttributes(t *testing.T) {
	c, _ := testCreds(t)
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	idp, err := oidctest.New(l)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(idp.Close)
	idp.ClientID, idp.GraphClientID, idp.GraphClientSecret = "wf-client", "graph-client", "graph-secret"
	idp.Claims = map[string]any{"sub": "erin", "oid": "oid-1", "groups": []string{"from-token"}}
	idp.Groups = []oidctest.Group{{ID: "g-1", Mail: "eng@example.test", DisplayName: "Eng"}}
	f := &fakeFederation{live: true, sets: map[string][]string{}, p: wif.Provider{Pool: "staff", ID: "oidc", Workforce: true,
		Kind: wif.KindOIDC, IssuerURI: idp.URL, ClientID: idp.ClientID, AllowedAudiences: []string{idp.ClientID},
		Mapping: map[string]string{"google.subject": "assertion.sub", "google.groups": "assertion.groups"},
		Extra:   &wif.ExtraAttributes{IssuerURI: idp.URL, ClientID: "graph-client", ClientSecret: "graph-secret", AttributesType: wif.AzureADGroupsID}}}
	c.SetFederation(f)
	srv := serve(t, c)
	form := url.Values{"grant_type": {stsGrantType}, "requested_token_type": {stsAccessTokenType}, "subject_token_type": {stsIDTokenType},
		"audience": {f.p.Name()}, "scope": {"https://www.googleapis.com/auth/cloud-platform"}, "subject_token": {idp.IDToken("")}}
	code, out := exchange(t, srv.URL, form)
	if code != 200 {
		t.Fatalf("exchange = %d %v", code, out)
	}
	sets := strings.Join(f.sets[wif.WorkforcePrincipal("staff", "erin")], " ")
	if !strings.Contains(sets, "/group/g-1") || strings.Contains(sets, "from-token") {
		t.Errorf("sets = %s", sets)
	}
	f.p.Extra.ClientSecret = "wrong"
	if code, out := exchange(t, srv.URL, form); code != 400 || !strings.Contains(out["error_description"].(string), "Extra attributes") {
		t.Errorf("a wrong extra attributes secret = %d %v", code, out)
	}
}
