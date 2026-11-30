package main

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strconv"
	"strings"

	"github.com/cloudburrow/cloudburrow/internal/console"
)

// Identity-Aware Proxy's page (#2160), as Google's console has it
// (iap/docs/enabling-compute-howto, read 2026-11-22): Security ›
// Identity-Aware Proxy, its HTTPS resources (the load balancers' backend
// services) each with its IAP switch — Turn on IAP asks to confirm with
// Turn On — and, for the resource whose checkbox is selected, the side
// panel's principals, where Add principal grants IAP-secured Web App User
// (roles/iap.httpsResourceAccessor) and Save keeps it; and a resource's
// settings (iap.googleapis.com's IapSettings). The table's columns are
// UNVERIFIED (re-read 2026-11-22: the docs name none). The switch patches
// the backend service's iap.enabled through the Compute Engine API; the
// policy and settings are IAP's v1 API, served on the Compute port.

type iapProvider struct{ computeScreen }

func (iapProvider) ID() string    { return "security-iap" }
func (iapProvider) Title() string { return "Identity-Aware Proxy" }

const iapNote = "IAP is enforced by the load balancers' proxy on this machine: a request through a backend service with IAP on needs an identity token this instance issued " +
	"(gcloud auth print-identity-token, the metadata server, or IAM Credentials' generateIdToken) in Authorization or Proxy-Authorization, of a principal with IAP-secured Web App User on the resource; " +
	"the backend then gets Google's x-goog-iap-jwt-assertion and x-goog-authenticated-user-email headers. " +
	"A browser without IAP's session is sent to this instance's sign-in page (Google's is accounts.google.com), never to Google. " +
	"With Workforce Identity Federation in the resource's IAP settings (identitySources, set with gcloud iap settings set as on Google), a browser signs in through the workforce pool's SAML or OIDC provider instead (OIDC: the code or implicit flow its webSsoConfig names, with extra attributes' groups). " +
	"Settings' Attribute propagation passes the attributes it selects (the SAML attributes of a workforce sign-in, and user_email and timestamp) to the backend as x-goog-iap-attr-* headers, in the signed header's additional_claims and in the RCToken (Ingress-Authorization, with csmSettings' audience); " +
	"a Google account's sign-in on this machine carries no SAML attributes."

// iapResource is a backend service's IAP resource name: projects/P/iap_web/
// compute/services/S, or compute-REGION for a regional one.
func iapResource(project string, path []string) string {
	kind := "compute"
	if path[0] != "global" {
		kind = "compute-" + path[0]
	}
	return "projects/" + project + "/iap_web/" + kind + "/services/" + path[1]
}

// iapCandidates are the backend services an Application Load Balancer can
// put behind IAP: HTTP, HTTPS or HTTP/2, external or internal managed.
func (p iapProvider) iapCandidates(project string) []map[string]any {
	var out []map[string]any
	for _, o := range p.lbAll(project, "backendServices", true, true) {
		switch vpcOr(vpcStr(o, "protocol"), "HTTP") {
		case "HTTP", "HTTPS", "HTTP2", "H2C":
		default:
			continue
		}
		if s := vpcStr(o, "loadBalancingScheme"); s == "INTERNAL" || s == "INTERNAL_SELF_MANAGED" {
			continue
		}
		out = append(out, o)
	}
	return out
}

func iapOn(o map[string]any) bool { return vmMap(o, "iap")["enabled"] == true }

func (p iapProvider) List(ctx context.Context, project string) (console.Listing, error) {
	listing := console.Listing{Columns: []string{"Type", "Scope", "IAP", "Status"}, NameColumn: "Resource", Noun: "HTTPS resources", Note: iapNote}
	if p.api() == nil {
		return listing, errors.New(computeNotStarted)
	}
	if project == "" {
		listing.Prompt = "HTTPS resources are listed per project. Choose one in the toolbar."
		return listing, nil
	}
	for _, o := range p.iapCandidates(project) {
		path := lbScopePath(o)
		on := iapOn(o)
		status := "OK"
		if len(vpcStrs(o, "usedBy")) == 0 {
			status = "No load balancer uses this backend service"
		}
		listing.Items = append(listing.Items, console.Resource{Name: path[1], Target: path, Selectable: true,
			Fields:  map[string]string{"Type": "Backend service", "Scope": lbScopeText(path[0]), "IAP": map[bool]string{true: "On", false: "Off"}[on], "Status": status},
			Actions: p.rowActions(o, p.settings(ctx, project, path)), Info: []console.InfoTab{{ID: "permissions", Label: "Principals", Permissions: true}}})
	}
	listing.Total = len(listing.Items)
	return listing, nil
}

// settings are a resource's IapSettings, nil when they cannot be read:
// the Settings panel opens on what is saved, as Google's does (#1868).
func (p iapProvider) settings(ctx context.Context, project string, path []string) map[string]any {
	s, err := p.v1(ctx, "GET", "/v1/"+iapResource(project, path)+":iapSettings", nil)
	if err != nil {
		return nil
	}
	return s
}

func (p iapProvider) rowActions(o, settings map[string]any) []console.Action {
	toggle := console.Action{ID: "turnon", Label: "Turn on IAP", Title: "Turn on IAP", Submit: "Turn On", Button: true, ConfirmStyle: console.DeleteConfirmClick,
		Confirm: "Requests to " + vpcStr(o, "name") + " then need an identity of a principal with IAP-secured Web App User; others are refused."}
	if iapOn(o) {
		toggle = console.Action{ID: "turnoff", Label: "Turn off IAP", Title: "Turn off IAP", Submit: "Turn Off", Button: true, ConfirmStyle: console.DeleteConfirmClick,
			Confirm: "Anyone who can reach the load balancer can then reach " + vpcStr(o, "name") + "."}
	}
	return []console.Action{toggle, {ID: "settings", Label: "Settings", Title: "IAP settings", Submit: "Save", Fields: iapSettingsFields(settings)}}
}

func iapSettingsFields(s map[string]any) []console.Field {
	acc := vmMap(s, "accessSettings")
	cors := vmMap(acc, "corsSettings")
	dom := vmMap(acc, "allowedDomainsSettings")
	app := vmMap(s, "applicationSettings")
	return append([]console.Field{
		{Name: "allowHttpOptions", Label: "Allow HTTP OPTIONS requests (CORS preflight)", Type: "checkbox", Default: fmt.Sprint(cors["allowHttpOptions"] == true), Section: "Access settings"},
		{Name: "allowedDomainsEnable", Label: "Restrict to allowed domains", Type: "checkbox", Default: fmt.Sprint(dom["enable"] == true), Section: "Access settings"},
		{Name: "allowedDomains", Label: "Allowed domains", Type: "text", Default: strings.Join(vpcStrs(dom, "domains"), ", "), Section: "Access settings",
			VisibleWhen: map[string]string{"allowedDomainsEnable": "true"}, Help: "Comma separated; a principal's email must be in one."},
		{Name: "cookieDomain", Label: "Cookie domain", Type: "text", Default: vpcStr(app, "cookieDomain"), Section: "Application settings"},
	}, iapAttributeFields(vmMap(app, "attributePropagationSettings"))...)
}

// iapCredentialTypes are attribute propagation's output credentials, in
// the API's order (iap/docs/saml-attribute-propagation, read 2026-11-29:
// "For Credential types to pass, select at least one"): the field name,
// the API's value and the box's label. The labels are
// UNVERIFIED (re-read 2026-11-29, iap/docs/saml-attribute-propagation):
// the docs name only the enum values.
var iapCredentialTypes = []struct{ field, value, label string }{
	{"credHeader", "HEADER", "Header"},
	{"credJWT", "JWT", "JWT"},
	{"credRCToken", "RCTOKEN", "RCToken"},
}

// iapAttributeFields are the settings panel's Attribute propagation
// (iap/docs/saml-attribute-propagation, read 2026-11-29): Enable attribute
// propagation; the SAML Attributes, "attribute1, attribute2, attribute3"
// or a custom expression; and the Credential types to pass.
func iapAttributeFields(ap map[string]any) []console.Field {
	on := map[string]string{"attrEnable": "true"}
	creds := vpcStrs(ap, "outputCredentials")
	fields := []console.Field{
		{Name: "attrEnable", Label: "Enable attribute propagation", Type: "checkbox", Default: fmt.Sprint(ap["enable"] == true), Section: "Attribute propagation"},
		{Name: "attrSaml", Label: "SAML Attributes", Type: "text", Default: iapAttributeText(vpcStr(ap, "expression")), Section: "Attribute propagation",
			VisibleWhen: on, Help: "The attributes to propagate: attribute1, attribute2, attribute3; or a custom expression, such as " +
				`attributes.saml_attributes.filter(attribute, attribute.name in ["attribute1", "attribute2"]). At most 45 attributes and 1,000 characters.`},
	}
	for _, c := range iapCredentialTypes {
		fields = append(fields, console.Field{Name: c.field, Label: c.label, Type: "checkbox", Section: "Attribute propagation",
			Subsection: "Credential types to pass", VisibleWhen: on, Default: fmt.Sprint(hasStrIn(creds, c.value))})
	}
	return fields
}

func hasStrIn(l []string, s string) bool {
	for _, v := range l {
		if v == s {
			return true
		}
	}
	return false
}

// iapAttributeListRE is the expression the SAML Attributes field makes of
// a list of names, whose names the field shows again.
var iapAttributeListRE = regexp.MustCompile(`^attributes\.saml_attributes\.filter\(attribute, attribute\.name in \[((?:"[^"]*"(?:, )?)*)\]\)$`)

// iapAttributeText is the SAML Attributes field's text for an expression:
// the names, when it is the filter the field makes of them, or the
// expression itself.
func iapAttributeText(expr string) string {
	m := iapAttributeListRE.FindStringSubmatch(expr)
	if m == nil {
		return expr
	}
	var names []string
	for _, q := range strings.Split(m[1], ", ") {
		if n, err := strconv.Unquote(q); err == nil {
			names = append(names, n)
		}
	}
	return strings.Join(names, ", ")
}

// iapAttributeExpression is the expression for the SAML Attributes
// field's text: a custom expression as it is (it names attributes.), or
// the documented filter over the listed names.
func iapAttributeExpression(text string) string {
	text = strings.TrimSpace(text)
	if text == "" || strings.Contains(text, "attributes.") {
		return text
	}
	var quoted []string
	for _, n := range strings.Split(text, ",") {
		if n = strings.TrimSpace(n); n != "" {
			quoted = append(quoted, strconv.Quote(n))
		}
	}
	return "attributes.saml_attributes.filter(attribute, attribute.name in [" + strings.Join(quoted, ", ") + "])"
}

func (p iapProvider) backend(project string, path []string) (map[string]any, error) {
	if len(path) != 2 {
		return nil, fmt.Errorf("an HTTPS resource is addressed by its scope and name, not %v", path)
	}
	return p.call("GET", project, lbScopeColl(path[0], "backendServices")+"/"+path[1], nil, nil)
}

func (p iapProvider) DetailActions(ctx context.Context, project string, path []string) []console.Action {
	if p.api() == nil {
		return nil
	}
	o, err := p.backend(project, path)
	if err != nil {
		return nil
	}
	return p.rowActions(o, p.settings(ctx, project, path))
}

func (p iapProvider) ActAt(ctx context.Context, project string, path []string, action string, v map[string]string) error {
	if _, err := p.backend(project, path); err != nil {
		return err
	}
	switch action {
	case "turnon", "turnoff":
		_, err := p.call("PATCH", project, lbScopeColl(path[0], "backendServices")+"/"+path[1], nil,
			map[string]any{"iap": map[string]any{"enabled": action == "turnon"}})
		return err
	case "settings":
		var domains []any
		for _, d := range vpcList(v["allowedDomains"]) {
			domains = append(domains, d)
		}
		ap, err := p.attributePropagation(ctx, project, path, v)
		if err != nil {
			return err
		}
		body := map[string]any{"name": iapResource(project, path),
			"accessSettings": map[string]any{"corsSettings": map[string]any{"allowHttpOptions": v["allowHttpOptions"] == "true"},
				"allowedDomainsSettings": map[string]any{"enable": v["allowedDomainsEnable"] == "true", "domains": domains}},
			"applicationSettings": map[string]any{"cookieDomain": strings.TrimSpace(v["cookieDomain"]), "attributePropagationSettings": ap}}
		mask := "accessSettings.corsSettings.allowHttpOptions,accessSettings.allowedDomainsSettings,applicationSettings.cookieDomain," +
			"applicationSettings.attributePropagationSettings"
		_, err = p.v1(ctx, "PATCH", "/v1/"+iapResource(project, path)+":iapSettings?updateMask="+url.QueryEscape(mask), body)
		return err
	}
	return fmt.Errorf("%s is not available here", action)
}

// attributePropagation is the settings' attributePropagationSettings from
// the panel's Attribute propagation: when it is enabled, the expression is
// checked first with ValidateIapAttributeExpression, as Google's panel
// checks it before it saves, and a credential type is required ("select
// at least one").
func (p iapProvider) attributePropagation(ctx context.Context, project string, path []string, v map[string]string) (map[string]any, error) {
	on := v["attrEnable"] == "true"
	expr := iapAttributeExpression(v["attrSaml"])
	var creds []any
	for _, c := range iapCredentialTypes {
		if v[c.field] == "true" {
			creds = append(creds, c.value)
		}
	}
	if !on {
		ap := map[string]any{"enable": false}
		if expr != "" {
			ap["expression"] = expr
		}
		if len(creds) > 0 {
			ap["outputCredentials"] = creds
		}
		return ap, nil
	}
	if expr == "" {
		return nil, errors.New("SAML Attributes: enter the attributes to propagate, or a custom expression")
	}
	if len(creds) == 0 {
		return nil, errors.New("Credential types to pass: select at least one")
	}
	if _, err := p.v1(ctx, "POST", "/v1/"+iapResource(project, path)+":validateAttributeExpression?expression="+url.QueryEscape(expr), nil); err != nil {
		return nil, err
	}
	return map[string]any{"enable": true, "expression": expr, "outputCredentials": creds}, nil
}

// PolicyOn implements console.PolicyEditor: each HTTPS resource's IAP
// policy, which the proxy enforces.
func (p iapProvider) PolicyOn(ctx context.Context, path []string) *console.PolicyTarget {
	if len(path) != 2 {
		return nil
	}
	return &console.PolicyTarget{RoleHelp: "A role, such as roles/iap.httpsResourceAccessor (IAP-secured Web App User).", Conditions: true,
		Enforced: "IAP checks iap.webServiceVersions.accessViaIAP, which IAP-secured Web App User (roles/iap.httpsResourceAccessor) holds, on every request through the load balancer, " +
			"for the principal named by the request's identity token, with each binding's condition."}
}

func (p iapProvider) GetPolicy(ctx context.Context, project string, path []string) (console.Policy, error) {
	return iapGetPolicy(ctx, p.computeScreen, iapResource(project, path))
}

func (p iapProvider) SetPolicy(ctx context.Context, project string, path []string, pol console.Policy) error {
	return iapSetPolicy(ctx, p.computeScreen, iapResource(project, path), pol)
}

func (p iapProvider) TestPermissions(ctx context.Context, project string, path []string, perms []string) ([]string, error) {
	return iapTestPermissions(ctx, p.computeScreen, iapResource(project, path), perms)
}

// iapGetPolicy is an IAP resource's policy, through IAP's v1 API.
func iapGetPolicy(ctx context.Context, p computeScreen, res string) (console.Policy, error) {
	m, err := p.v1(ctx, "POST", "/v1/"+res+":getIamPolicy", map[string]any{"options": map[string]any{"requestedPolicyVersion": 3}})
	if err != nil {
		return console.Policy{}, err
	}
	out := console.Policy{Etag: vpcStr(m, "etag"), Bindings: []console.Binding{}}
	for _, b := range vmMaps(m, "bindings") {
		cb := console.Binding{Role: vpcStr(b, "role"), Members: vpcStrs(b, "members")}
		if cond := vmMap(b, "condition"); len(cond) > 0 {
			cb.Conditional = &console.Condition{Title: vpcStr(cond, "title"), Description: vpcStr(cond, "description"), Expression: vpcStr(cond, "expression")}
			cb.Condition = cb.Conditional.Expression
			if cb.Conditional.Title != "" {
				cb.Condition = cb.Conditional.Title + ": " + cb.Condition
			}
		}
		out.Bindings = append(out.Bindings, cb)
	}
	return out, nil
}

// iapSetPolicy writes an IAP resource's policy.
func iapSetPolicy(ctx context.Context, p computeScreen, res string, pol console.Policy) error {
	version := 1
	bindings := []any{}
	for _, b := range pol.Bindings {
		pb := map[string]any{"role": b.Role, "members": append([]string(nil), b.Members...)}
		switch {
		case b.Conditional != nil:
			pb["condition"] = map[string]any{"title": b.Conditional.Title, "description": b.Conditional.Description, "expression": b.Conditional.Expression}
			version = 3
		case b.Condition != "":
			return fmt.Errorf("the binding for %s has a condition, which the console cannot write back", b.Role)
		}
		bindings = append(bindings, pb)
	}
	policy := map[string]any{"version": version, "bindings": bindings}
	if pol.Etag != "" {
		policy["etag"] = pol.Etag
	}
	_, err := p.v1(ctx, "POST", "/v1/"+res+":setIamPolicy", map[string]any{"policy": policy})
	return err
}

func iapTestPermissions(ctx context.Context, p computeScreen, res string, perms []string) ([]string, error) {
	m, err := p.v1(ctx, "POST", "/v1/"+res+":testIamPermissions", map[string]any{"permissions": perms})
	if err != nil {
		return nil, err
	}
	return vpcStrs(m, "permissions"), nil
}

// PolicyResource implements console.PolicyResourcer.
func (p iapProvider) PolicyResource(ctx context.Context, project string, path []string) string {
	if len(path) != 2 {
		return ""
	}
	return "//iap.googleapis.com/" + iapResource(project, path)
}
