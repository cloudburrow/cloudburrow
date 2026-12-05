package redisadmin

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"strings"
)

// Fields Google's discovery documents for memorystore.googleapis.com v1 and
// v1beta list and the published protos (cloud.google.com/go/memorystore
// v1.7.0, apiv1 and apiv1beta) lack (#2473), both output only and
// deprecated:
//   - Instance.aclPolicyInSync, "Whether the ACL rules applied to the
//     instance are in sync": true while an attached policy's latest
//     revision is the one applied and the instance is ACTIVE;
//   - AclPolicy.version (int64), "Used in drift resolution": the policy's
//     latest revision number, which every update advances, as Redis
//     Cluster's (discoveryfields.go); a revision's snapshot has its own
//     revision's number.
//
// gcloud reads them, and its instances and acl-policies update commands
// (read_modify_update) send what they read back: Google ignores output
// fields in a request, so they are taken out of a create or update body
// before the transcoder, which knows only the protos' fields, reads it.
// Over gRPC the protos cannot carry them.

// memorystoreBodyRE is a create (POST to the collection) or update (PATCH
// of the resource) path of an instance or ACL policy under /memorystore.
var memorystoreBodyRE = regexp.MustCompile(`^/memorystore/v1(beta)?/projects/[^/]+/locations/[^/]+/(instances|aclPolicies)(/[^/:]+)?$`)

// memorystoreOutputOnly are the discovery-only output fields a body may
// carry back.
var memorystoreOutputOnly = map[string][]string{"instances": {"aclPolicyInSync"}, "aclPolicies": {"version"}}

// MemorystoreDiscoveryFields serves the discovery-only fields on
// Memorystore for Valkey's JSON API, v1 and v1beta.
func (s *Server) MemorystoreDiscoveryFields(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if m := memorystoreBodyRE.FindStringSubmatch(r.URL.Path); m != nil &&
			(r.Method == http.MethodPost && m[3] == "" || r.Method == http.MethodPatch && m[3] != "") {
			body, err := io.ReadAll(io.LimitReader(r.Body, 4<<20))
			if err == nil {
				var fields map[string]json.RawMessage
				if json.Unmarshal(body, &fields) == nil {
					changed := false
					for _, f := range memorystoreOutputOnly[m[2]] {
						if _, ok := fields[f]; ok {
							delete(fields, f)
							changed = true
						}
					}
					if changed {
						if b, err := json.Marshal(fields); err == nil {
							body = b
						}
					}
				}
			}
			r.Body = io.NopCloser(bytes.NewReader(body))
			r.ContentLength = int64(len(body))
		}
		if !strings.Contains(r.URL.Path, "/instances") && !strings.Contains(r.URL.Path, "/aclPolicies") && !strings.Contains(r.URL.Path, "/operations") {
			next.ServeHTTP(w, r)
			return
		}
		rec := &bufferedResponse{header: http.Header{}, code: http.StatusOK}
		next.ServeHTTP(rec, r)
		out := rec.body.Bytes()
		if rec.code/100 == 2 {
			var v any
			if json.Unmarshal(out, &v) == nil && s.injectMemorystore(v) {
				if b, err := json.Marshal(v); err == nil {
					out = b
				}
			}
		}
		for k, vs := range rec.header {
			w.Header()[k] = vs
		}
		w.Header().Del("Content-Length")
		w.WriteHeader(rec.code)
		_, _ = w.Write(out)
	})
}

// latestValkeyRevision is the latest revision number of a Valkey ACL
// policy, 0 when there is none.
func (s *Server) latestValkeyRevision(name string) int64 {
	c := s.valkey
	if c == nil {
		return 0
	}
	p := c.acl()
	p.pmu.Lock()
	defer p.pmu.Unlock()
	r := p.byName[name]
	if r == nil || len(r.Revisions) == 0 {
		return 0
	}
	return r.Revisions[len(r.Revisions)-1].Number
}

// injectMemorystore adds the discovery-only fields to every Instance and
// AclPolicy in v, an answer of the JSON API.
func (s *Server) injectMemorystore(v any) bool {
	changed := false
	switch t := v.(type) {
	case map[string]any:
		name, _ := t["name"].(string)
		if snap, ok := t["snapshot"].(map[string]any); ok && aclRevisionRE.MatchString(name) {
			// An AclPolicyRevision: its snapshot is the policy at that revision.
			if n, ok := t["revisionNumber"].(string); ok && n != "" {
				snap["version"] = n
				changed = true
			}
		} else if _, isPolicy := t["rules"]; isPolicy && aclPolicyRE.MatchString(name) {
			if n := s.latestValkeyRevision(name); n > 0 {
				t["version"] = strconv.FormatInt(n, 10)
				changed = true
			}
		} else if policy, _ := t["aclPolicy"].(string); policy != "" && instanceRE.MatchString(name) {
			info, _ := t["aclPolicyInfo"].(map[string]any)
			applied, _ := info["appliedAclPolicyRevisionNumber"].(string)
			if t["state"] == "ACTIVE" && applied != "" && applied == strconv.FormatInt(s.latestValkeyRevision(policy), 10) {
				t["aclPolicyInSync"] = true
				changed = true
			}
		}
		for k, e := range t {
			if k == "snapshot" {
				continue
			}
			changed = s.injectMemorystore(e) || changed
		}
	case []any:
		for _, e := range t {
			changed = s.injectMemorystore(e) || changed
		}
	}
	return changed
}
