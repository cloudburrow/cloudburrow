package bigqueryfront

import (
	"bytes"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
)

// A view's privacy policy in its tables.get resource (#1589), as the v2
// resource documents it (ViewDefinition.privacyPolicy, "Specifies the
// privacy policy for the view"; PrivacyPolicy, DifferentialPrivacyPolicy;
// https://cloud.google.com/bigquery/docs/reference/rest/v2/tables and the
// discovery document, revision 20261117, read 2026-11-29):
//
//   - A policy set by CREATE VIEW or ALTER VIEW ... SET OPTIONS
//     (privacy_policy = '...'), which the front keeps (tableoptions.go), is
//     the view's view.privacyPolicy, its keys in the resource's camel case
//     and its int64 fields (threshold, maxGroupsContributed) strings, as the
//     resource's JSON writes an int64. The DDL's option and the resource's
//     field are documented as the same policy of the view; that the one
//     reads back as the other is UNVERIFIED (docs re-read 2026-11-29: neither
//     page says so in words:
//     https://docs.cloud.google.com/bigquery/docs/reference/standard-sql/data-definition-language).
//   - A differentialPrivacyPolicy with an epsilonBudget or deltaBudget has
//     the output-only epsilonBudgetRemaining and deltaBudgetRemaining: the
//     budget less what the view's queries spent (dpBudgetStore), never
//     below 0. The resource documents them only with a budget to remain of;
//     without one the field is left out (UNVERIFIED, docs re-read 2026-11-29:
//     https://docs.cloud.google.com/bigquery/docs/reference/rest/v2/tables).
//     A value the client sends for either is not kept: they are output
//     only.

// withPrivacyPolicy sets meta's view.privacyPolicy from the policy the
// front keeps, and its differential privacy budget remaining; changed
// reports whether meta was changed.
func (f front) withPrivacyPolicy(dataset, table string, meta map[string]any) (changed bool) {
	view, _ := meta["view"].(map[string]any)
	if view == nil || f.tables == nil {
		return false
	}
	project := projectOf(f.base)
	text := f.privacyOf(project, dataset, table, meta)
	if text == "" {
		return false
	}
	pp, _ := view["privacyPolicy"].(map[string]any)
	if len(pp) == 0 {
		var raw any
		if json.Unmarshal([]byte(text), &raw) != nil {
			return false
		}
		m, ok := resourcePolicy(raw).(map[string]any)
		if !ok || len(m) == 0 {
			return false
		}
		pp, view["privacyPolicy"], changed = m, m, true
	}
	dp, _ := pp["differentialPrivacyPolicy"].(map[string]any)
	if dp == nil {
		return changed
	}
	pol, why := parsePrivacyPolicy(text)
	if why != "" || !pol.dp {
		return changed
	}
	key := streamKey(project, dataset, table) + "\x00" + str(meta, "creationTime") + "\x00" + text
	b := f.dpBudgets()
	b.mu.Lock()
	spent := b.spent[key]
	b.mu.Unlock()
	left := func(budget, used float64) float64 {
		if r := budget - used; r > 0 {
			return r
		}
		return 0
	}
	delete(dp, "epsilonBudgetRemaining")
	delete(dp, "deltaBudgetRemaining")
	if pol.dpPolicy.hasEpsBudget {
		dp["epsilonBudgetRemaining"] = left(pol.dpPolicy.epsBudget, spent[0])
	}
	if pol.dpPolicy.hasDeltaBg {
		dp["deltaBudgetRemaining"] = left(pol.dpPolicy.deltaBudget, spent[1])
	}
	return true
}

// resourcePolicy is v, a privacy_policy's JSON, as the REST resource's:
// each key in camel case, an int64 field's number a string.
func resourcePolicy(v any) any {
	switch x := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, e := range x {
			k = camelCase(k)
			e = resourcePolicy(e)
			if n, ok := e.(float64); ok && (k == "threshold" || k == "maxGroupsContributed") {
				e = strconv.FormatInt(int64(n), 10)
			}
			out[k] = e
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, e := range x {
			out[i] = resourcePolicy(e)
		}
		return out
	}
	return v
}

// camelCase is snake_case's inverse: join_allowed_columns,
// joinAllowedColumns; a name already in camel case is kept.
func camelCase(s string) string {
	parts := strings.Split(s, "_")
	for i := 1; i < len(parts); i++ {
		if parts[i] != "" {
			parts[i] = strings.ToUpper(parts[i][:1]) + parts[i][1:]
		}
	}
	return strings.Join(parts, "")
}

// getTablePrivacy is getTable with the view's privacy policy (above).
func (f front) getTablePrivacy(w http.ResponseWriter, r *http.Request, dataset, table string) {
	rec := newRecorder()
	f.getTable(rec, r, dataset, table)
	var meta map[string]any
	if (rec.status != 0 && rec.status != http.StatusOK) || json.Unmarshal(rec.body.Bytes(), &meta) != nil || meta == nil {
		rec.copyTo(w)
		return
	}
	if f.withPrivacyPolicy(dataset, table, meta) {
		writeRecorded(w, rec, meta)
		return
	}
	rec.copyTo(w)
}

// withoutBudgetRemaining sends r, whose body b is a Table resource
// (tables.insert, update, patch), without its view's output-only
// epsilonBudgetRemaining and deltaBudgetRemaining, which the client may
// send back from a tables.get, and returns the body now sent: kept, they
// would be part of the policy, and a policy changed is a budget reset.
func withoutBudgetRemaining(r *http.Request, b []byte) []byte {
	if !bytes.Contains(b, []byte("BudgetRemaining")) {
		return b
	}
	table, ok := decodeMap(b)
	if !ok {
		return b
	}
	view, _ := table["view"].(map[string]any)
	pp, _ := view["privacyPolicy"].(map[string]any)
	dp, _ := pp["differentialPrivacyPolicy"].(map[string]any)
	if dp == nil {
		return b
	}
	_, e := dp["epsilonBudgetRemaining"]
	_, d := dp["deltaBudgetRemaining"]
	if !e && !d {
		return b
	}
	delete(dp, "epsilonBudgetRemaining")
	delete(dp, "deltaBudgetRemaining")
	out, err := json.Marshal(table)
	if err != nil {
		return b
	}
	setBody(r, out)
	return out
}
