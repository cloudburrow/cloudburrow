package iapattr

import (
	"reflect"
	"strings"
	"testing"
)

func eval(t *testing.T, expr string, in Input) []Attribute {
	t.Helper()
	p, err := Compile(expr)
	if err != nil {
		t.Fatalf("Compile(%s): %v", expr, err)
	}
	out, err := p.Eval(in)
	if err != nil {
		t.Fatalf("Eval(%s): %v", expr, err)
	}
	return out
}

func TestDocumentedExpressions(t *testing.T) {
	saml, err := SAMLAttributes(map[string][]string{"my_saml_attr_1": {"value_1", "value_2"}, "my_saml_attr_2": {"b"}, "other": {"x"}})
	if err != nil {
		t.Fatal(err)
	}
	in := Input{SAML: saml, IAP: IAPAttributes("email@domain.com", "", "2026-11-29T00:00:00Z")}

	got := eval(t, `attributes.saml_attributes.filter(attribute, attribute.name in ["my_saml_attr_1", "my_saml_attr_2"])`, in)
	if len(got) != 2 || got[0].Name != "my_saml_attr_1" || !reflect.DeepEqual(got[0].Values, []string{"value_1", "value_2"}) || got[1].Name != "my_saml_attr_2" {
		t.Errorf("filter: %+v", got)
	}
	got = eval(t, `attributes.saml_attributes.selectByName("my_saml_attr_1")`, in)
	if len(got) != 1 || got[0].Name != "my_saml_attr_1" {
		t.Errorf("selectByName: %+v", got)
	}
	got = eval(t, `attributes.saml_attributes.filter(x, x.name in ["my_saml_attr_1"]).append(attributes.saml_attributes.selectByName("my_saml_attr_2")).append(attributes.iap_attributes.selectByName("user_email"))`, in)
	if len(got) != 3 || got[1].Name != "my_saml_attr_2" || got[2].Values[0] != "email@domain.com" {
		t.Errorf("chained append: %+v", got)
	}
	for _, e := range []string{`attributes.iap_attributes.selectByName("user_email").emitAs("SM_USER").strict()`,
		`attributes.iap_attributes.selectByName("user_email").strict().emitAs("SM_USER")`} {
		got = eval(t, e, in)
		if len(got) != 1 || got[0].OutName() != "SM_USER" || !got[0].Strict {
			t.Fatalf("%s: %+v", e, got)
		}
		if n, v := HeaderField(got[0]); n != "SM_USER" || v != "email%40domain.com" {
			t.Errorf("%s header: %s: %s", e, n, v)
		}
	}
	if got = eval(t, `attributes.saml_attributes.selectByName("missing")`, in); len(got) != 0 {
		t.Errorf("a missing attribute: %+v", got)
	}
	if got = eval(t, `attributes.iap_attributes`, in); len(got) != 2 || got[1].Name != "timestamp" {
		t.Errorf("iap_attributes without a device: %+v", got)
	}
}

func TestHeaderEncoding(t *testing.T) {
	// The doc's examples.
	n, v := HeaderField(Attribute{Name: "my_saml_attr_1", Values: []string{"value&1", "value$2", "value,3"}})
	if n != "x-goog-iap-attr-my_saml_attr_1" || v != "value%261,value%242,value%2C3" {
		t.Errorf("%s: %s", n, v)
	}
	n, v = HeaderField(Attribute{Name: "iap,test,3", Values: []string{"iap_test3_value1", "iap_test3_value2"}})
	if !strings.EqualFold(n, "X-Goog-IAP-Attr-iap%2Ctest%2C3") || v != "iap_test3_value1,iap_test3_value2" {
		t.Errorf("%s: %s", n, v)
	}
	c := Claims([]Attribute{{Name: "my_saml_attr_1", Values: []string{"value_1", "value_2"}}})
	if !reflect.DeepEqual(c, map[string]any{"my_saml_attr_1": []any{"value_1", "value_2"}}) {
		t.Errorf("claims: %v", c)
	}
}

func TestLimits(t *testing.T) {
	if _, err := Compile(`attributes.saml_attributes.filter(a, a.name in ["` + strings.Repeat("a", 1000) + `"])`); err == nil {
		t.Error("an expression over 1000 characters compiled")
	}
	if _, err := Compile(`attributes.saml_attributes.filter(`); err == nil {
		t.Error("a broken expression compiled")
	}
	if _, err := Compile(`attributes.saml_attributes.nosuch()`); err == nil {
		t.Error("an unknown function compiled")
	}
	many := map[string][]string{}
	for i := 0; i < 46; i++ {
		many[string(rune('a'+i%26))+strings.Repeat("x", i/26)] = []string{"v"}
	}
	saml, err := SAMLAttributes(many)
	if err != nil {
		t.Fatal(err)
	}
	p, _ := Compile(`attributes.saml_attributes.filter(a, true)`)
	if _, err := p.Eval(Input{SAML: saml}); err == nil {
		t.Error("46 selected attributes were accepted")
	}
	if _, err := SAMLAttributes(map[string][]string{"big": {strings.Repeat("v", 2050)}}); err == nil {
		t.Error("over 2 KB of SAML attributes were accepted")
	}
	if _, err := SAMLAttributes(map[string][]string{"name": {"café"}}); err == nil {
		t.Error("a non-low-ASCII value was accepted")
	}
	if s := OutputSize([]Attribute{{Name: "ab", Values: []string{"c", "d"}}}, 3); s != (2+3)*3 {
		t.Errorf("OutputSize = %d", s)
	}
	if _, err := Compile(`"x"`); err != nil {
		t.Fatal(err)
	}
	p, _ = Compile(`"x"`)
	if _, err := p.Eval(Input{}); err == nil {
		t.Error("a string result was accepted")
	}
}
