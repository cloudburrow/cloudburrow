package main

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"cloud.google.com/go/iap/apiv1/iappb"

	"github.com/cloudburrow/cloudburrow/internal/console"
	"github.com/cloudburrow/cloudburrow/internal/service/iap"
)

// TestConsoleIAPAttributePropagation1868 (#1868): an HTTPS resource's
// Settings has Google's Attribute propagation (Enable attribute
// propagation, SAML Attributes, Credential types to pass). Save checks the
// expression with ValidateIapAttributeExpression before it writes
// IapSettings: a list of names becomes the documented filter over them, a
// custom expression is kept as it is, and an invalid expression, one over
// the 45-attribute limit, an empty one or no credential type is refused and
// nothing is written. The panel shows the saved settings again, the names
// as they were typed.
func TestConsoleIAPAttributePropagation1868(t *testing.T) {
	ctx := context.Background()
	screen, project := lb2160Fixture(t)
	ia, err := iap.New(iap.Options{})
	if err != nil {
		t.Fatal(err)
	}
	rest := iap.NewRESTHandler(ia)
	screen.svc.iap = ia
	screen.svc.handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if iap.Handles(r.URL.Path) {
			rest.ServeHTTP(w, r)
			return
		}
		screen.svc.api.ServeHTTP(w, r)
	})
	p := iapProvider{screen}
	path := []string{"global", "shop-backend-service"}
	res := "projects/" + project + "/iap_web/compute/services/shop-backend-service"
	settings := func() *iappb.AttributePropagationSettings {
		t.Helper()
		st, err := ia.GetIapSettings(ctx, &iappb.GetIapSettingsRequest{Name: res})
		if err != nil {
			t.Fatal(err)
		}
		return st.GetApplicationSettings().GetAttributePropagationSettings()
	}
	field := func(fs []console.Field, name string) *console.Field {
		for i := range fs {
			if fs[i].Name == name {
				return &fs[i]
			}
		}
		return nil
	}
	panel := func() []console.Field {
		t.Helper()
		for _, a := range p.DetailActions(ctx, project, path) {
			if a.ID == "settings" {
				return a.Fields
			}
		}
		t.Fatal("no Settings action")
		return nil
	}

	fs := panel()
	for _, want := range []struct{ name, label, section, subsection string }{
		{"attrEnable", "Enable attribute propagation", "Attribute propagation", ""},
		{"attrSaml", "SAML Attributes", "Attribute propagation", ""},
		{"credHeader", "Header", "Attribute propagation", "Credential types to pass"},
		{"credJWT", "JWT", "Attribute propagation", "Credential types to pass"},
		{"credRCToken", "RCToken", "Attribute propagation", "Credential types to pass"},
	} {
		f := field(fs, want.name)
		if f == nil || f.Label != want.label || f.Section != want.section || f.Subsection != want.subsection {
			t.Errorf("%s = %+v", want.name, f)
		}
	}
	if f := field(fs, "attrEnable"); f.Default != "false" {
		t.Errorf("a resource never set is enabled: %+v", f)
	}

	// Refused before anything is written.
	for name, v := range map[string]map[string]string{
		"an unbalanced expression": {"attrEnable": "true", "attrSaml": "attributes.saml_attributes.filter(", "credHeader": "true"},
		"no attributes":            {"attrEnable": "true", "attrSaml": " ", "credHeader": "true"},
		"no credential type":       {"attrEnable": "true", "attrSaml": "department"},
		"46 attributes":            {"attrEnable": "true", "attrSaml": strings.Repeat("a, ", 45) + "a", "credJWT": "true"},
	} {
		if err := p.ActAt(ctx, project, path, "settings", v); err == nil {
			t.Errorf("Save with %s is accepted", name)
		}
		if ap := settings(); ap.GetEnable() || ap.GetExpression() != "" {
			t.Fatalf("after Save with %s the settings hold %v", name, ap)
		}
	}

	// A list of names.
	if err := p.ActAt(ctx, project, path, "settings", map[string]string{"attrEnable": "true", "attrSaml": "department, cost center",
		"credHeader": "true", "credJWT": "true"}); err != nil {
		t.Fatal(err)
	}
	ap := settings()
	want := `attributes.saml_attributes.filter(attribute, attribute.name in ["department", "cost center"])`
	if !ap.GetEnable() || ap.GetExpression() != want || len(ap.GetOutputCredentials()) != 2 ||
		ap.GetOutputCredentials()[0] != iappb.AttributePropagationSettings_HEADER || ap.GetOutputCredentials()[1] != iappb.AttributePropagationSettings_JWT {
		t.Fatalf("the settings = %v", ap)
	}
	fs = panel()
	if f := field(fs, "attrSaml"); f.Default != "department, cost center" {
		t.Errorf("SAML Attributes shows %q", f.Default)
	}
	for name, want := range map[string]string{"attrEnable": "true", "credHeader": "true", "credJWT": "true", "credRCToken": "false"} {
		if f := field(fs, name); f.Default != want {
			t.Errorf("%s shows %q, want %q", name, f.Default, want)
		}
	}

	// A custom expression, as it is; then turned off, the expression kept.
	custom := `attributes.iap_attributes.filter(attribute, attribute.name in ["email"])`
	if err := p.ActAt(ctx, project, path, "settings", map[string]string{"attrEnable": "true", "attrSaml": custom, "credRCToken": "true"}); err != nil {
		t.Fatal(err)
	}
	if ap := settings(); ap.GetExpression() != custom || len(ap.GetOutputCredentials()) != 1 || ap.GetOutputCredentials()[0] != iappb.AttributePropagationSettings_RCTOKEN {
		t.Fatalf("the custom expression's settings = %v", ap)
	}
	if f := field(panel(), "attrSaml"); f.Default != custom {
		t.Errorf("SAML Attributes shows %q for a custom expression", f.Default)
	}
	if err := p.ActAt(ctx, project, path, "settings", map[string]string{"attrSaml": custom, "credRCToken": "true"}); err != nil {
		t.Fatal(err)
	}
	if ap := settings(); ap.GetEnable() || ap.GetExpression() != custom {
		t.Fatalf("after turning attribute propagation off: %v", ap)
	}
	// The list row's Settings opens on what is saved too.
	l, _ := p.List(ctx, project)
	r := vpcRow(l, "shop-backend-service")
	if r == nil {
		t.Fatalf("no row: %+v", l.Items)
	}
	for _, a := range r.Actions {
		if a.ID == "settings" {
			if f := field(a.Fields, "attrSaml"); f == nil || f.Default != custom {
				t.Errorf("the row's Settings shows SAML Attributes %+v", f)
			}
			if f := field(a.Fields, "credRCToken"); f == nil || f.Default != "true" {
				t.Errorf("the row's Settings shows RCToken %+v", f)
			}
		}
	}
}
