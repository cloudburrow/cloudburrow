package dns

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"reflect"
	"slices"
	"strconv"
	"strings"

	dnsv1 "google.golang.org/api/dns/v1"
)

// Handles is whether r is Cloud DNS's.
func Handles(r *http.Request) bool {
	return strings.HasPrefix(r.URL.Path, Prefix) || strings.HasPrefix(r.URL.Path, v2Prefix)
}

// v2Prefix is Cloud DNS v2's path: projects/P/locations/L/..., the
// global service at location global, as v1's paths, and a zonal service
// at a Google Cloud zone (zonal.go, #2350 round 7). gcloud beta dns
// managed-zones get-iam-policy and set-iam-policy call it, and gcloud's
// dns commands with --location. With the dns endpoint override pointing
// at /dns/v1/, gcloud joins the v2 path to it (/dns/v1/dns/v2/...), so
// that form is served too.
const v2Prefix = "/dns/v2/"

// V1Path is the v1 path of a v2 path below a location (global or a
// zone), false for any other path: the path IAM is checked on. A zonal
// path's resources are the zonal service's, which serve answers.
func V1Path(path string) (string, bool) {
	m := v2Path.FindStringSubmatch(path)
	if m == nil {
		return "", false
	}
	return Prefix + "projects/" + m[1] + "/" + m[3], true
}

// User names the caller of a request, for an operation's user; nil, or
// "" from it, leaves it out.
type User func(r *http.Request) string

// NewRESTHandler serves the v1 JSON API.
func NewRESTHandler(s *Server, user User) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := s.serve(w, r, user); err != nil {
			writeError(w, err)
		}
	})
}

func (s *Server) serve(w http.ResponseWriter, r *http.Request, user User) error {
	path := r.URL.EscapedPath()
	if m := v2Path.FindStringSubmatch(path); m != nil {
		path = Prefix + "projects/" + m[1] + "/" + m[3]
		if m[2] != "global" {
			zs, err := s.Zonal(m[2])
			if err != nil {
				return err
			}
			return zs.servePath(w, r, user, path)
		}
	} else if strings.HasPrefix(r.URL.Path, v2Prefix) || strings.HasPrefix(r.URL.Path, Prefix+"dns/v2/") {
		return errf(http.StatusNotFound, "notFound", "The requested URL %s was not found on this server.", r.URL.Path)
	}
	return s.servePath(w, r, user, path)
}

// servePath serves r as the v1 path path.
func (s *Server) servePath(w http.ResponseWriter, r *http.Request, user User, path string) error {
	rest := strings.TrimPrefix(path, Prefix)
	raw := strings.Split(rest, "/")
	parts := make([]string, len(raw))
	for i, p := range raw {
		u, err := url.PathUnescape(p)
		if err != nil {
			return invalidValue("path", p)
		}
		parts[i] = u
	}
	q := r.URL.Query()
	max := 0
	if v := q.Get("maxResults"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 {
			return invalidValue("parameters.maxResults", v)
		}
		max = n
	}
	tok := q.Get("pageToken")
	if len(parts) < 2 || parts[0] != "projects" || parts[1] == "" {
		return errf(http.StatusNotFound, "notFound", "The requested URL %s was not found on this server.", r.URL.Path)
	}
	project := parts[1]
	method := r.Method
	switch {
	case len(parts) == 2:
		if method != http.MethodGet {
			return methodNotAllowed(r)
		}
		writeJSON(w, s.Project(project))
		return nil
	case len(parts) >= 3 && parts[2] == "locations" && s.location == "":
		s.serveLocations(w, r, project, parts[3:])
		return nil
	case len(parts) >= 3 && parts[2] == "policies":
		return s.servePolicies(w, r, project, parts[3:], max, tok)
	case len(parts) >= 3 && parts[2] == "responsePolicies":
		return s.serveResponsePolicies(w, r, project, parts[3:], max, tok)
	case len(parts) >= 3 && parts[2] != "managedZones":
		return errf(http.StatusNotFound, "notFound", "The requested URL %s was not found on this server.", r.URL.Path)
	}
	if len(parts) == 3 {
		switch method {
		case http.MethodGet:
			out, err := s.ListZones(project, q.Get("dnsName"), max, tok)
			if err != nil {
				return err
			}
			writeJSON(w, out)
			return nil
		case http.MethodPost:
			var mz dnsv1.ManagedZone
			if _, err := decode(r, "managed_zone", &mz); err != nil {
				return err
			}
			out, err := s.CreateZone(project, &mz)
			if err != nil {
				return err
			}
			writeJSON(w, out)
			return nil
		}
		return methodNotAllowed(r)
	}
	zoneRef := parts[3]
	if i := strings.Index(zoneRef, ":"); i >= 0 && len(parts) == 4 {
		// getIamPolicy, setIamPolicy, testIamPermissions.
		return s.serveZoneIAM(w, r, project, zoneRef[:i], zoneRef[i+1:])
	}
	if len(parts) == 4 {
		switch method {
		case http.MethodGet:
			out, err := s.GetZone(project, zoneRef)
			if err != nil {
				return err
			}
			writeJSON(w, out)
			return nil
		case http.MethodDelete:
			if err := s.DeleteZone(project, zoneRef); err != nil {
				return err
			}
			w.WriteHeader(http.StatusNoContent)
			return nil
		case http.MethodPatch, http.MethodPut:
			var mz dnsv1.ManagedZone
			present, err := decode(r, "managed_zone", &mz)
			if err != nil {
				return err
			}
			u := ""
			if user != nil {
				u = user(r)
			}
			op, err := s.UpdateZone(project, zoneRef, &mz, present, method == http.MethodPut, u)
			if err != nil {
				return err
			}
			writeJSON(w, op)
			return nil
		}
		return methodNotAllowed(r)
	}
	switch parts[4] {
	case "changes":
		return s.serveChanges(w, r, project, zoneRef, parts[5:], max, tok)
	case "rrsets":
		return s.serveRecordSets(w, r, project, zoneRef, parts[5:], max, tok)
	case "operations":
		if method != http.MethodGet {
			return methodNotAllowed(r)
		}
		if len(parts) == 5 {
			if sb := q.Get("sortBy"); sb != "" && sb != "startTime" && sb != "id" {
				return invalidValue("parameters.sortBy", sb)
			}
			out, err := s.ListZoneOperations(project, zoneRef, max, tok)
			if err != nil {
				return err
			}
			writeJSON(w, out)
			return nil
		}
		if len(parts) == 6 {
			out, err := s.GetZoneOperation(project, zoneRef, parts[5])
			if err != nil {
				return err
			}
			writeJSON(w, out)
			return nil
		}
	case "dnsKeys":
		if method != http.MethodGet {
			return methodNotAllowed(r)
		}
		switch len(parts) {
		case 5:
			out, err := s.ListDNSKeys(project, zoneRef, q.Get("digestType"), max, tok)
			if err != nil {
				return err
			}
			writeJSON(w, out)
			return nil
		case 6:
			out, err := s.GetDNSKey(project, zoneRef, parts[5], q.Get("digestType"))
			if err != nil {
				return err
			}
			writeJSON(w, out)
			return nil
		}
	}
	return errf(http.StatusNotFound, "notFound", "The requested URL %s was not found on this server.", r.URL.Path)
}

func (s *Server) serveChanges(w http.ResponseWriter, r *http.Request, project, zoneRef string, rest []string, max int, tok string) error {
	q := r.URL.Query()
	switch {
	case len(rest) == 0 && r.Method == http.MethodGet:
		out, err := s.ListChanges(project, zoneRef, q.Get("sortBy"), q.Get("sortOrder"), max, tok)
		if err != nil {
			return err
		}
		writeJSON(w, out)
		return nil
	case len(rest) == 0 && r.Method == http.MethodPost:
		var ch dnsv1.Change
		if _, err := decode(r, "change", &ch); err != nil {
			return err
		}
		out, err := s.CreateChange(project, zoneRef, &ch)
		if err != nil {
			return err
		}
		writeJSON(w, out)
		return nil
	case len(rest) == 1 && r.Method == http.MethodGet:
		out, err := s.GetChange(project, zoneRef, rest[0])
		if err != nil {
			return err
		}
		writeJSON(w, out)
		return nil
	}
	return methodNotAllowed(r)
}

func (s *Server) serveRecordSets(w http.ResponseWriter, r *http.Request, project, zoneRef string, rest []string, max int, tok string) error {
	q := r.URL.Query()
	switch {
	case len(rest) == 0 && r.Method == http.MethodGet:
		out, err := s.ListRecordSets(project, zoneRef, q.Get("name"), q.Get("type"), q.Get("filter"), max, tok)
		if err != nil {
			return err
		}
		writeJSON(w, out)
		return nil
	case len(rest) == 0 && r.Method == http.MethodPost:
		var rr dnsv1.ResourceRecordSet
		if _, err := decode(r, "resource_record_set", &rr); err != nil {
			return err
		}
		out, err := s.CreateRecordSet(project, zoneRef, &rr)
		if err != nil {
			return err
		}
		writeJSON(w, out)
		return nil
	case len(rest) == 2:
		name, typ := rest[0], rest[1]
		switch r.Method {
		case http.MethodGet:
			out, err := s.GetRecordSet(project, zoneRef, name, typ)
			if err != nil {
				return err
			}
			writeJSON(w, out)
			return nil
		case http.MethodPatch:
			var rr dnsv1.ResourceRecordSet
			present, err := decode(r, "resource_record_set", &rr)
			if err != nil {
				return err
			}
			out, err := s.PatchRecordSet(project, zoneRef, name, typ, &rr, present)
			if err != nil {
				return err
			}
			writeJSON(w, out)
			return nil
		case http.MethodDelete:
			if err := s.DeleteRecordSet(project, zoneRef, name, typ); err != nil {
				return err
			}
			writeJSON(w, &dnsv1.ResourceRecordSetsDeleteResponse{})
			return nil
		}
	}
	return methodNotAllowed(r)
}

func (s *Server) servePolicies(w http.ResponseWriter, r *http.Request, project string, rest []string, max int, tok string) error {
	switch {
	case len(rest) == 0 && r.Method == http.MethodGet:
		out, err := s.ListPolicies(project, max, tok)
		if err != nil {
			return err
		}
		writeJSON(w, out)
		return nil
	case len(rest) == 0 && r.Method == http.MethodPost:
		var p dnsv1.Policy
		if _, err := decode(r, "policy", &p); err != nil {
			return err
		}
		out, err := s.CreatePolicy(project, &p)
		if err != nil {
			return err
		}
		writeJSON(w, out)
		return nil
	case len(rest) == 1:
		switch r.Method {
		case http.MethodGet:
			out, err := s.GetPolicy(project, rest[0])
			if err != nil {
				return err
			}
			writeJSON(w, out)
			return nil
		case http.MethodDelete:
			if err := s.DeletePolicy(project, rest[0]); err != nil {
				return err
			}
			w.WriteHeader(http.StatusNoContent)
			return nil
		case http.MethodPatch, http.MethodPut:
			var p dnsv1.Policy
			present, err := decode(r, "policy", &p)
			if err != nil {
				return err
			}
			out, err := s.UpdatePolicy(project, rest[0], &p, present, r.Method == http.MethodPut)
			if err != nil {
				return err
			}
			if r.Method == http.MethodPut {
				writeJSON(w, &dnsv1.PoliciesUpdateResponse{Policy: out})
			} else {
				writeJSON(w, &dnsv1.PoliciesPatchResponse{Policy: out})
			}
			return nil
		}
	}
	return methodNotAllowed(r)
}

func (s *Server) serveResponsePolicies(w http.ResponseWriter, r *http.Request, project string, rest []string, max int, tok string) error {
	switch {
	case len(rest) == 0 && r.Method == http.MethodGet:
		out, err := s.ListResponsePolicies(project, max, tok)
		if err != nil {
			return err
		}
		writeJSON(w, out)
		return nil
	case len(rest) == 0 && r.Method == http.MethodPost:
		var p dnsv1.ResponsePolicy
		if _, err := decode(r, "response_policy", &p); err != nil {
			return err
		}
		out, err := s.CreateResponsePolicy(project, &p)
		if err != nil {
			return err
		}
		writeJSON(w, out)
		return nil
	case len(rest) == 1:
		switch r.Method {
		case http.MethodGet:
			out, err := s.GetResponsePolicy(project, rest[0])
			if err != nil {
				return err
			}
			writeJSON(w, out)
			return nil
		case http.MethodDelete:
			if err := s.DeleteResponsePolicy(project, rest[0]); err != nil {
				return err
			}
			w.WriteHeader(http.StatusNoContent)
			return nil
		case http.MethodPatch, http.MethodPut:
			var p dnsv1.ResponsePolicy
			present, err := decode(r, "response_policy", &p)
			if err != nil {
				return err
			}
			out, err := s.UpdateResponsePolicy(project, rest[0], &p, present, r.Method == http.MethodPut)
			if err != nil {
				return err
			}
			if r.Method == http.MethodPut {
				writeJSON(w, &dnsv1.ResponsePoliciesUpdateResponse{ResponsePolicy: out})
			} else {
				writeJSON(w, &dnsv1.ResponsePoliciesPatchResponse{ResponsePolicy: out})
			}
			return nil
		}
	case len(rest) >= 2 && rest[1] == "rules":
		return s.serveRules(w, r, project, rest[0], rest[2:], max, tok)
	}
	return methodNotAllowed(r)
}

func (s *Server) serveRules(w http.ResponseWriter, r *http.Request, project, policy string, rest []string, max int, tok string) error {
	switch {
	case len(rest) == 0 && r.Method == http.MethodGet:
		out, err := s.ListRules(project, policy, max, tok)
		if err != nil {
			return err
		}
		writeJSON(w, out)
		return nil
	case len(rest) == 0 && r.Method == http.MethodPost:
		var rule dnsv1.ResponsePolicyRule
		if _, err := decode(r, "response_policy_rule", &rule); err != nil {
			return err
		}
		out, err := s.CreateRule(project, policy, &rule)
		if err != nil {
			return err
		}
		writeJSON(w, out)
		return nil
	case len(rest) == 1:
		switch r.Method {
		case http.MethodGet:
			out, err := s.GetRule(project, policy, rest[0])
			if err != nil {
				return err
			}
			writeJSON(w, out)
			return nil
		case http.MethodDelete:
			if err := s.DeleteRule(project, policy, rest[0]); err != nil {
				return err
			}
			w.WriteHeader(http.StatusNoContent)
			return nil
		case http.MethodPatch, http.MethodPut:
			var rule dnsv1.ResponsePolicyRule
			present, err := decode(r, "response_policy_rule", &rule)
			if err != nil {
				return err
			}
			out, err := s.UpdateRule(project, policy, rest[0], &rule, present, r.Method == http.MethodPut)
			if err != nil {
				return err
			}
			if r.Method == http.MethodPut {
				writeJSON(w, &dnsv1.ResponsePolicyRulesUpdateResponse{ResponsePolicyRule: out})
			} else {
				writeJSON(w, &dnsv1.ResponsePolicyRulesPatchResponse{ResponsePolicyRule: out})
			}
			return nil
		}
	}
	return methodNotAllowed(r)
}

func methodNotAllowed(r *http.Request) error {
	return errf(http.StatusNotFound, "notFound", "The requested URL %s was not found on this server.", r.URL.Path)
}

// decode reads r's JSON body into v, refusing a field v's schema does not
// have, as Google's front end does, and returns the top-level fields the
// body set, for a patch.
func decode(r *http.Request, schema string, v any) (map[string]bool, error) {
	b, err := io.ReadAll(io.LimitReader(r.Body, 32<<20))
	if err != nil {
		return nil, err
	}
	if len(strings.TrimSpace(string(b))) == 0 {
		b = []byte("{}")
	}
	var m map[string]any
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	if err := dec.Decode(&m); err != nil {
		return nil, errf(http.StatusBadRequest, "parseError", "Invalid JSON payload received. %v", err)
	}
	if err := checkFields(schema, reflect.TypeOf(v).Elem(), m); err != nil {
		return nil, err
	}
	// Google's JSON front end (proto3 JSON) takes an integer as a number
	// or a string either way, where the Go structs take a 64-bit one as a
	// string only: Terraform's provider sends a zone's id as a number.
	if b, err = json.Marshal(protoInts(reflect.TypeOf(v).Elem(), m)); err != nil {
		return nil, err
	}
	if err := json.Unmarshal(b, v); err != nil {
		return nil, errf(http.StatusBadRequest, "parseError", "Invalid JSON payload received. %v", err)
	}
	present := map[string]bool{}
	for k := range m {
		present[k] = true
	}
	return present, nil
}

// protoInts turns each integer of m into the form t's field takes: a
// string for a field tagged ",string" (64-bit), a number otherwise.
func protoInts(t reflect.Type, m map[string]any) map[string]any {
	for i := 0; i < t.NumField(); i++ {
		f := t.Field(i)
		parts := strings.Split(f.Tag.Get("json"), ",")
		v, ok := m[parts[0]]
		if !ok || parts[0] == "" || parts[0] == "-" {
			continue
		}
		m[parts[0]] = protoInt(f.Type, slices.Contains(parts[1:], "string"), v)
	}
	return m
}

func protoInt(t reflect.Type, quoted bool, v any) any {
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	switch t.Kind() {
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		switch x := v.(type) {
		case json.Number:
			if quoted {
				return x.String()
			}
		case string:
			if !quoted {
				if _, err := strconv.ParseFloat(x, 64); err == nil {
					return json.Number(x)
				}
			}
		}
	case reflect.Struct:
		if mm, ok := v.(map[string]any); ok {
			return protoInts(t, mm)
		}
	case reflect.Slice:
		if xs, ok := v.([]any); ok && t.Elem().Kind() != reflect.Uint8 {
			for i := range xs {
				xs[i] = protoInt(t.Elem(), quoted, xs[i])
			}
		}
	}
	return v
}

// checkFields refuses a key of m that t has no JSON field for.
func checkFields(at string, t reflect.Type, m map[string]any) error {
	fields := map[string]reflect.Type{}
	for i := 0; i < t.NumField(); i++ {
		f := t.Field(i)
		tag := strings.Split(f.Tag.Get("json"), ",")[0]
		if tag == "" || tag == "-" {
			continue
		}
		fields[tag] = f.Type
	}
	for k, v := range m {
		ft, ok := fields[k]
		if !ok {
			return errf(http.StatusBadRequest, "invalid", "Invalid JSON payload received. Unknown name %q at '%s': Cannot find field.", k, at)
		}
		for ft.Kind() == reflect.Ptr {
			ft = ft.Elem()
		}
		switch vv := v.(type) {
		case map[string]any:
			if ft.Kind() == reflect.Struct {
				if err := checkFields(at+"."+snake(k), ft, vv); err != nil {
					return err
				}
			}
		case []any:
			et := ft
			if et.Kind() == reflect.Slice {
				et = et.Elem()
			}
			for et.Kind() == reflect.Ptr {
				et = et.Elem()
			}
			for i, e := range vv {
				if em, ok := e.(map[string]any); ok && et.Kind() == reflect.Struct {
					if err := checkFields(fmt.Sprintf("%s.%s[%d]", at, snake(k), i), et, em); err != nil {
						return err
					}
				}
			}
		}
	}
	return nil
}

// snake is a JSON name in the proto field form Google's errors use.
func snake(s string) string {
	var b strings.Builder
	for _, c := range s {
		if c >= 'A' && c <= 'Z' {
			b.WriteByte('_')
			b.WriteRune(c - 'A' + 'a')
			continue
		}
		b.WriteRune(c)
	}
	return b.String()
}
