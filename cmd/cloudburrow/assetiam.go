package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"strings"

	"github.com/cloudburrow/cloudburrow/internal/iameval"
)

// Cloud Asset Inventory's own permissions (#2366), checked as the caller
// when IAM enforcement is on: each method's, as
// https://docs.cloud.google.com/asset-inventory/docs/access-control lists
// them (read 2026-12-01), on the request's parent or scope. Where the page
// lists several for a method ("all of"), each is checked; where it lists
// one by content type, the request's content type picks it. The page's
// "All Cloud Asset Inventory calls require the serviceusage.services.use
// permission" is on the quota project, which CloudBurrow does not bill,
// so it is not checked; nor are a long-running operation's reads, which
// the page lists no permission for.

// assetContentPermission is a content type's permission among a verb's:
// list, export or query.
func assetContentPermission(verb, ct string) string {
	switch ct {
	case "IAM_POLICY":
		return "cloudasset.assets." + verb + "IamPolicy"
	case "ORG_POLICY":
		if verb == "query" {
			return "cloudasset.assets.queryResource"
		}
		return "cloudasset.assets." + verb + "OrgPolicy"
	case "ACCESS_POLICY":
		return "cloudasset.assets." + verb + "AccessPolicy"
	case "OS_INVENTORY":
		return "cloudasset.assets." + verb + "OSInventories"
	}
	return "cloudasset.assets." + verb + "Resource"
}

// assetPermissions are the permissions a Cloud Asset request needs and
// the resource they are checked on ("" when it needs none).
func assetPermissions(r *http.Request, p string, body []byte) (perms []string, resource string) {
	q := r.URL.Query()
	var b map[string]any
	if len(body) > 0 {
		_ = json.Unmarshal(body, &b)
	}
	ct := q.Get("contentType")
	if v, ok := b["contentType"].(string); ok && ct == "" {
		ct = v
	}
	cut := func(suffix string) (string, bool) {
		if strings.HasSuffix(p, suffix) {
			return strings.TrimSuffix(p, suffix), true
		}
		return "", false
	}
	analysis := []string{"cloudasset.assets.analyzeIamPolicy", "cloudasset.assets.searchAllIamPolicies", "cloudasset.assets.searchAllResources"}
	if x, ok := cut(listAssetsSuffix); ok && strings.Count(x, "/") == 1 {
		return []string{assetContentPermission("list", ct)}, x
	}
	for _, s := range []string{historySuffix, exportSuffix} {
		if x, ok := cut(s); ok {
			return []string{assetContentPermission("export", ct)}, x
		}
	}
	if x, ok := cut(searchSuffix); ok {
		return []string{"cloudasset.assets.searchAllResources"}, x
	}
	if x, ok := cut(searchIAMSuffix); ok {
		return []string{"cloudasset.assets.searchAllIamPolicies"}, x
	}
	if x, ok := cut(querySuffix); ok {
		perms := []string{"cloudasset.assets.queryResource"}
		if stmt, _ := b["statement"].(string); stmt != "" {
			if used, _ := queryTables(stmt, map[string]bool{"IAM_POLICY": true}, "", ""); used["IAM_POLICY"] {
				perms = []string{"cloudasset.assets.queryIamPolicy"}
			}
		}
		return perms, x
	}
	for _, s := range []string{analyzeSuffix, longrunningSuffix, effectiveIAMSuffix} {
		if x, ok := cut(s); ok {
			return analysis, x
		}
	}
	if x, ok := cut(analyzeMoveSuffix); ok {
		return []string{"cloudasset.assets.analyzeMove"}, x
	}
	for _, s := range []string{analyzeOrgSuffix, governedContainersSufx} {
		if x, ok := cut(s); ok {
			return []string{"cloudasset.assets.analyzeOrgPolicy", "cloudasset.assets.searchAllResources"}, x
		}
	}
	if x, ok := cut(governedAssetsSuffix); ok {
		return []string{"cloudasset.assets.analyzeOrgPolicy", "cloudasset.assets.searchAllIamPolicies", "cloudasset.assets.searchAllResources"}, x
	}
	for _, coll := range []struct{ part, perm string }{{feedsPart, "cloudasset.feeds."}, {savedQueriesPart, "cloudasset.savedqueries."}} {
		i := strings.Index(p, coll.part)
		if i <= 0 {
			continue
		}
		parent, rest := p[:i], p[i+len(coll.part):]
		one := strings.HasPrefix(rest, "/") && len(rest) > 1
		var verb string
		switch {
		case r.Method == http.MethodPost && !one:
			verb = "create"
		case r.Method == http.MethodGet && !one:
			verb = "list"
		case r.Method == http.MethodGet:
			verb = "get"
		case r.Method == http.MethodPatch:
			verb = "update"
		case r.Method == http.MethodDelete:
			verb = "delete"
		default:
			return nil, ""
		}
		perms := []string{coll.perm + verb}
		if coll.part == feedsPart && (verb == "create" || verb == "update") {
			// A feed's content type picks the export permission it needs
			// as well.
			fct := ""
			if f, ok := b["feed"].(map[string]any); ok {
				fct, _ = f["contentType"].(string)
			}
			if fct == "IAM_POLICY" {
				perms = append(perms, "cloudasset.assets.exportIamPolicy")
			} else {
				perms = append(perms, "cloudasset.assets.exportResource")
			}
		}
		return perms, parent
	}
	return nil, ""
}

// authorizeAsset checks a Cloud Asset request's permissions, nil when it
// needs none or enforcement is off. The request's body is read and put
// back.
func (a iamAnalysis) authorizeAsset(r *http.Request, p string) error {
	if a.e == nil || a.e.On == nil || !a.e.On() {
		return nil
	}
	var body []byte
	if r.Body != nil && r.Method != http.MethodGet {
		body, _ = io.ReadAll(io.LimitReader(r.Body, 4<<20))
		r.Body = io.NopCloser(bytes.NewReader(body))
	}
	perms, res := assetPermissions(r, p, body)
	if len(perms) == 0 || res == "" {
		return nil
	}
	// A project is checked by its ID, as the hierarchy keeps its policy.
	if id, ok := strings.CutPrefix(res, "projects/"); ok && !strings.Contains(id, "/") {
		res = "projects/" + registrySource{reg: a.reg}.projectID(a.registry(), id)
	}
	bearer := iameval.Bearer(r.Header.Get("Authorization"))
	for _, perm := range perms {
		if err := a.e.Authorize(r.Context(), iameval.CloudAsset, bearer, perm, res); err != nil {
			return err
		}
	}
	return nil
}
